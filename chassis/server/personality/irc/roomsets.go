package irc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"go.uber.org/zap"

	kvstore "github.com/loremlabs/thanks-computer/chassis/kv"
)

// A room's sets as hashes (version 3). A version-2 record holds the room's
// members, invitations, links and bans itself, so every JOIN reads all of
// them and every change rewrites all of them: its people are capped at
// limits.recordPeople. A version-3 record is the room alone, its head:
// owner, mode, topic, generation. Each set is a hash of its own in setsNS,
// keyed by the room and a random id the head names (Sets):
//
//	<chanID>.<sets>.m  members, by account
//	<chanID>.<sets>.i  invitations, by account
//	<chanID>.<sets>.l  open links, by their tokens' hashes
//	<chanID>.<sets>.b  bans, by account
//
// So a JOIN reads the head and the joiner's own fields, and a change
// writes one field. A room's people are capped at limits.people.
//
// The hashes count only once a head names their id: a room is made, or
// converted, by writing its hashes first, under a new id, then the head,
// by compare-and-set. Whoever loses that drops its own hashes, so two
// nodes converting at once, or a conversion racing a version-2 change,
// leave the hashes of exactly the record that won.
//
// What one record ordered, the hashes don't, so each change re-checks what
// it raced: a join or an invitation, once written, reads the head and the
// ban again, and takes itself back if the room is gone or the account was
// banned meanwhile; a ban writes the ban before it removes the member.
//
// A node reads and writes both shapes. One that converts (roomSets) makes
// its rooms version 3, and converts a version-2 record when it reads it.
// The release that first reads version 3 converts nothing, so that by the
// release that does, every node can read what any node writes.

const (
	setsNS    = "_txc.irc.room" // a room's sets; chassis-reserved, as clusterNS
	roomSetsV = 3               // a roomDoc's V whose sets are hashes

	setMembers = "m"
	setInvited = "i"
	setLinks   = "l"
	setBans    = "b"

	// readChunk is how many accounts one read of a room's sets names: three
	// fields each, and three lengths, inside kvstore.MaxBatchItems. Links
	// take what is left.
	readChunk = 60
)

// convertRooms is whether a node makes its rooms version 3, and converts
// version-2 records as it reads them (settings.roomSets).
const convertRooms = false

// errSetsMoved is a version-2 change finding the record converted: it is
// made again on the hashes.
var errSetsMoved = errors.New("irc: the room's sets moved to hashes")

// strictReads makes a read of what a room's sets say about an account
// that wasn't read for it panic (tests); otherwise it answers as if absent.
var strictReads = false

func (d *roomDoc) hashed() bool { return d.V >= roomSetsV }

// setKey is the key of one of the room d's hashes.
func setKey(d roomDoc, set string) string { return chanID(d.Name) + "." + d.Sets + "." + set }

func newSetsID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// peopleCap is how many people the room d may have: members, invitations
// and open links.
func (s *server) peopleCap(d roomDoc) int {
	if d.hashed() {
		return s.cfg.limits.people
	}
	return s.cfg.limits.recordPeople
}

// newPeopleCap is peopleCap for a room this node is about to make.
func (s *server) newPeopleCap() int {
	if s.cfg.roomSets {
		return s.cfg.limits.people
	}
	return s.cfg.limits.recordPeople
}

// checkRead is strictReads' check that account was read.
func (d *roomDoc) checkRead(account string) {
	if strictReads && d.hashed() && d.partial && !d.read[account] {
		panic("irc: a room's sets asked of " + account + ", who wasn't read")
	}
}

// ---- reading

// roomHead reads a room's record as it is stored, and the bytes of it.
func (n *network) roomHead(ctx context.Context, folded string) (roomDoc, json.RawMessage, bool, error) {
	raw, found, err := n.srv.kv.Get(ctx, n.tenant, clusterNS, roomKey(folded))
	if err != nil || !found {
		return roomDoc{}, nil, false, err
	}
	var d roomDoc
	if err := json.Unmarshal(raw, &d); err != nil {
		return roomDoc{}, nil, false, errors.New("irc: a room's record is unreadable")
	}
	return d, raw, true, nil
}

// head reads a room's record, converted first if this node converts and it
// is a live version-2 one; of a version-3 one, nothing of its sets.
func (n *network) head(ctx context.Context, folded string) (roomDoc, bool, error) {
	d, raw, found, err := n.roomHead(ctx, folded)
	if err != nil || !found || d.hashed() || !d.live() || !n.srv.cfg.roomSets {
		return d, found, err
	}
	return n.convert(ctx, folded, d, raw)
}

// room reads a room's record: of a version-3 one, what its sets say of
// accounts (as a version-2 one says of everyone), and how many people it
// has.
func (n *network) room(ctx context.Context, folded string, accounts ...string) (roomDoc, bool, error) {
	return n.roomRead(ctx, folded, accounts, nil)
}

// roomRead is room, and the links named by their hashes.
func (n *network) roomRead(ctx context.Context, folded string, accounts, links []string) (roomDoc, bool, error) {
	d, found, err := n.head(ctx, folded)
	if err != nil || !found || !d.hashed() || !d.live() {
		return d, found, err
	}
	return d, true, n.loadSets(ctx, &d, accounts, links)
}

// loadSets reads, into d, what its sets say of accounts and of links, and
// their sizes.
func (n *network) loadSets(ctx context.Context, d *roomDoc, accounts, links []string) error {
	accounts, links = distinct(accounts), distinct(links)
	d.partial, d.read = true, map[string]bool{}
	d.Members, d.Invited = map[string]roomMember{}, map[string]roomInvite{}
	d.Banned, d.Links = map[string]roomBan{}, map[string]roomLink{}
	first := true
	for len(accounts) > 0 || len(links) > 0 || first {
		take := min(len(accounts), readChunk)
		chunk := accounts[:take]
		accounts = accounts[take:]
		ltake := min(len(links), kvstore.MaxBatchItems-3-3*len(chunk))
		lchunk := links[:ltake]
		links = links[ltake:]
		var fields []kvstore.HField
		for _, a := range chunk {
			fields = append(fields,
				kvstore.HField{Key: setKey(*d, setMembers), Field: a},
				kvstore.HField{Key: setKey(*d, setInvited), Field: a},
				kvstore.HField{Key: setKey(*d, setBans), Field: a})
		}
		for _, h := range lchunk {
			fields = append(fields, kvstore.HField{Key: setKey(*d, setLinks), Field: h})
		}
		var lens []string
		if first {
			lens = []string{setKey(*d, setMembers), setKey(*d, setInvited), setKey(*d, setLinks)}
		}
		vals, ns, err := n.srv.kv.HRead(ctx, n.tenant, setsNS, fields, lens)
		if err != nil {
			return err
		}
		if first {
			d.nMembers, d.nInvited, d.nLinks = ns[0], ns[1], ns[2]
			first = false
		}
		for i, a := range chunk {
			d.read[a] = true
			if v := vals[3*i]; v != nil {
				var m roomMember
				_ = json.Unmarshal(v, &m)
				d.Members[a] = m
			}
			if v := vals[3*i+1]; v != nil {
				var iv roomInvite
				_ = json.Unmarshal(v, &iv)
				d.Invited[a] = iv
			}
			if v := vals[3*i+2]; v != nil {
				var b roomBan
				_ = json.Unmarshal(v, &b)
				d.Banned[a] = b
			}
		}
		for i, h := range lchunk {
			if v := vals[3*len(chunk)+i]; v != nil {
				var l roomLink
				_ = json.Unmarshal(v, &l)
				d.Links[h] = l
			}
		}
	}
	return nil
}

// distinct is xs without "" and without repeats, in order.
func distinct(xs []string) []string {
	var out []string
	seen := map[string]bool{"": true}
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// loadAll reads every entry of d's sets into it, but links expired.
func (n *network) loadAll(ctx context.Context, d *roomDoc) error {
	now := n.srv.now()
	d.partial, d.read = false, nil
	d.Members, d.Invited = map[string]roomMember{}, map[string]roomInvite{}
	d.Banned, d.Links = map[string]roomBan{}, map[string]roomLink{}
	for _, set := range []string{setMembers, setInvited, setLinks, setBans} {
		err := n.scanSet(ctx, *d, set, func(field string, v json.RawMessage) {
			switch set {
			case setMembers:
				var m roomMember
				_ = json.Unmarshal(v, &m)
				d.Members[field] = m
			case setInvited:
				var iv roomInvite
				_ = json.Unmarshal(v, &iv)
				d.Invited[field] = iv
			case setLinks:
				var l roomLink
				if json.Unmarshal(v, &l) == nil && now.Before(l.Expires) {
					d.Links[field] = l // open links, as a version-2 record keeps
				}
			case setBans:
				var b roomBan
				_ = json.Unmarshal(v, &b)
				d.Banned[field] = b
			}
		})
		if err != nil {
			return err
		}
	}
	d.nMembers, d.nInvited, d.nLinks = len(d.Members), len(d.Invited), len(d.Links)
	return nil
}

// scanSet calls fn for each entry of one of d's sets.
func (n *network) scanSet(ctx context.Context, d roomDoc, set string, fn func(field string, v json.RawMessage)) error {
	cursor := ""
	for {
		page, next, err := n.srv.kv.HScan(ctx, n.tenant, setsNS, setKey(d, set), cursor, 0)
		if err != nil {
			return err
		}
		for _, p := range page {
			fn(p.Key, p.Value)
		}
		if next == "" {
			return nil
		}
		cursor = next
	}
}

// memberList is the room d's members, in order, read whole if d didn't
// have them all.
func (n *network) memberList(ctx context.Context, d roomDoc) ([]string, error) {
	if d.hashed() && d.partial {
		if err := n.loadAll(ctx, &d); err != nil {
			return nil, err
		}
	}
	return d.memberNames(), nil
}

// ---- making and converting

// claimSets makes a version-3 room: its sets, filled, under a new id, then
// its head, which only the first to write it gets (errNameTaken for anyone
// after, whose sets are dropped).
func (n *network) claimSets(ctx context.Context, doc roomDoc) (roomDoc, error) {
	id, err := newSetsID()
	if err != nil {
		return roomDoc{}, err
	}
	doc.V, doc.Sets = roomSetsV, id
	if err := n.writeSets(ctx, doc); err != nil {
		n.dropSets(ctx, doc)
		return roomDoc{}, err
	}
	head := doc.headOnly()
	if err := n.claimRoom(ctx, head); err != nil {
		if errors.Is(err, errNameTaken) { // otherwise the head may be written
			n.dropSets(ctx, doc)
		}
		return roomDoc{}, err
	}
	doc.nMembers, doc.nInvited, doc.nLinks = len(doc.Members), len(doc.Invited), len(doc.Links)
	return doc, nil
}

// writeSets writes doc's sets, as its maps have them, into its hashes.
func (n *network) writeSets(ctx context.Context, doc roomDoc) error {
	put := func(set string, entries map[string]json.RawMessage) error {
		if len(entries) == 0 {
			return nil
		}
		return n.srv.kv.HSet(ctx, n.tenant, setsNS, setKey(doc, set), entries)
	}
	enc := func(m map[string]any) map[string]json.RawMessage {
		out := make(map[string]json.RawMessage, len(m))
		for k, v := range m {
			out[k], _ = json.Marshal(v)
		}
		return out
	}
	members, invited, links, bans := map[string]any{}, map[string]any{}, map[string]any{}, map[string]any{}
	for a, m := range doc.Members {
		members[a] = m
	}
	for a, iv := range doc.Invited {
		invited[a] = iv
	}
	now := n.srv.now()
	for h, l := range doc.Links {
		if now.Before(l.Expires) {
			links[h] = l
		}
	}
	for a, b := range doc.Banned {
		bans[a] = b
	}
	for _, s := range []struct {
		set     string
		entries map[string]any
	}{{setMembers, members}, {setInvited, invited}, {setLinks, links}, {setBans, bans}} {
		if err := put(s.set, enc(s.entries)); err != nil {
			return err
		}
	}
	return nil
}

// dropSets removes the room d's hashes; a failure is only logged, as they
// are found by no head.
func (n *network) dropSets(ctx context.Context, d roomDoc) {
	err := n.srv.kv.HDrop(ctx, n.tenant, setsNS,
		setKey(d, setMembers), setKey(d, setInvited), setKey(d, setLinks), setKey(d, setBans))
	if err != nil {
		n.srv.log.Warn("irc: dropping a room's sets", zap.String("err", err.Error()))
	}
}

// headOnly is d without its sets, as a version-3 record is stored.
func (d roomDoc) headOnly() roomDoc {
	d.Members, d.Invited, d.Banned, d.Links = nil, nil, nil, nil
	return d
}

// convert makes the version-2 record raw (d) version 3: its sets into new
// hashes, then the head, by compare-and-set against raw. Losing that, it
// drops its hashes and starts again from what is there now, which may be
// converted already, or gone.
func (n *network) convert(ctx context.Context, folded string, d roomDoc, raw json.RawMessage) (roomDoc, bool, error) {
	for range 5 {
		id, err := newSetsID()
		if err != nil {
			return roomDoc{}, false, err
		}
		c := d
		c.V, c.Sets = roomSetsV, id
		if err := n.writeSets(ctx, c); err != nil {
			n.dropSets(ctx, c)
			return roomDoc{}, false, err
		}
		next, _ := json.Marshal(c.headOnly())
		swapped, cur, err := n.srv.kv.CAS(ctx, n.tenant, clusterNS, roomKey(folded), false, raw, next, 0)
		if err != nil {
			return roomDoc{}, false, err // the head may be written: its sets stay
		}
		if swapped {
			n.srv.log.Info("irc: a room's sets moved to hashes", zap.String("room", folded),
				zap.Int("members", len(d.Members)))
			return c.headOnly(), true, nil
		}
		n.dropSets(ctx, c)
		if cur == nil {
			return roomDoc{}, false, nil // deleted meanwhile
		}
		raw, d = cur, roomDoc{}
		if err := json.Unmarshal(cur, &d); err != nil {
			return roomDoc{}, false, errors.New("irc: a room's record is unreadable")
		}
		if d.hashed() || !d.live() {
			return d, true, nil
		}
	}
	return roomDoc{}, false, errContention
}

// ---- changing one entry

// field reads entries of one account (or link) from d's sets, in one round
// trip: a value per set named, nil where absent.
func (n *network) fields(ctx context.Context, d roomDoc, key string, sets ...string) ([]json.RawMessage, error) {
	fs := make([]kvstore.HField, len(sets))
	for i, s := range sets {
		fs[i] = kvstore.HField{Key: setKey(d, s), Field: key}
	}
	vals, _, err := n.srv.kv.HRead(ctx, n.tenant, setsNS, fs, nil)
	return vals, err
}

// addPerson adds account to d's set (members or invitations), under the
// cap on its people, and then re-checks what that raced (recheck). added
// is false when it was there. Expired links count until they are dropped,
// so a full room drops them, once, and tries again.
func (n *network) addPerson(ctx context.Context, d roomDoc, set, account string, v any) (added bool, err error) {
	b, _ := json.Marshal(v)
	others := []string{setKey(d, setInvited), setKey(d, setLinks)}
	if set == setInvited {
		others = []string{setKey(d, setMembers), setKey(d, setLinks)}
	}
	for try := range 2 {
		added, err = n.srv.kv.HAdd(ctx, n.tenant, setsNS, setKey(d, set), account, b, n.srv.peopleCap(d), others...)
		if !errors.Is(err, kvstore.ErrHashFull) {
			break
		}
		if try == 1 {
			return false, errRoomFull
		}
		if _, err := n.openLinksOf(ctx, &d); err != nil {
			return false, err
		}
	}
	if err != nil || !added {
		return false, err
	}
	return true, n.recheck(ctx, d, set, account)
}

// recheck follows a join, an invitation or a link written to d's set: a
// room deleted meanwhile (or remade) is errRoomGone, and an account banned
// meanwhile errBanned (a link's hash never is), and either way the entry is
// taken back. So is it when this can't be read: it may have raced either.
func (n *network) recheck(ctx context.Context, d roomDoc, set, account string) error {
	undo := func(why error) error {
		if _, err := n.srv.kv.HDel(ctx, n.tenant, setsNS, setKey(d, set), account); err != nil {
			n.srv.log.Warn("irc: taking back an entry in a room", zap.String("err", err.Error()))
		}
		return why
	}
	cur, _, found, err := n.roomHead(ctx, d.Name)
	if err != nil {
		return undo(err)
	}
	if !found || !cur.live() || cur.Gen != d.Gen || cur.Sets != d.Sets {
		return undo(errRoomGone)
	}
	vals, err := n.fields(ctx, d, account, setBans)
	if err != nil {
		return undo(err)
	}
	if vals[0] != nil {
		return undo(errBanned)
	}
	return nil
}

// enterSets is enter on a version-3 room d: a member already, nothing; an
// invitation becomes a membership; or, to a public room, under the cap.
func (n *network) enterSets(ctx context.Context, d roomDoc, account string, since int64, now time.Time) error {
	vals, err := n.fields(ctx, d, account, setMembers, setInvited, setBans)
	if err != nil {
		return err
	}
	switch {
	case vals[0] != nil:
		return nil
	case vals[2] != nil:
		return errBanned
	}
	m := roomMember{Since: since, At: now}
	if vals[1] != nil {
		var inv roomInvite
		_ = json.Unmarshal(vals[1], &inv)
		m.By = inv.By
		b, _ := json.Marshal(m)
		moved, err := n.srv.kv.HMove(ctx, n.tenant, setsNS, setKey(d, setInvited), account, setKey(d, setMembers), account, b)
		if err != nil {
			return err
		}
		if moved {
			return n.recheck(ctx, d, setMembers, account)
		}
		m.By = "" // withdrawn meanwhile: as if never invited
	}
	if d.private() {
		return errNotInvited
	}
	_, err = n.addPerson(ctx, d, setMembers, account, m)
	return err
}

// openLinksOf is how many of the room d's links are open, and of a
// version-3 one drops those expired from its set, and counts what is left.
func (n *network) openLinksOf(ctx context.Context, d *roomDoc) (int, error) {
	now := n.srv.now()
	if !d.hashed() {
		return d.openLinks(now), nil
	}
	open := 0
	var expired []string
	err := n.scanSet(ctx, *d, setLinks, func(h string, v json.RawMessage) {
		var l roomLink
		if json.Unmarshal(v, &l) == nil && now.Before(l.Expires) {
			open++
			return
		}
		expired = append(expired, h)
	})
	if err != nil {
		return 0, err
	}
	for len(expired) > 0 {
		chunk := expired[:min(len(expired), kvstore.MaxBatchItems)]
		expired = expired[len(chunk):]
		if _, err := n.srv.kv.HDel(ctx, n.tenant, setsNS, setKey(*d, setLinks), chunk...); err != nil {
			return 0, err
		}
	}
	d.nLinks = open
	return open, nil
}

// full is whether the room d has as many people as it may. A version-3
// room's sizes count its expired links until they are dropped, so at the
// cap it drops them and counts again. Unable to, it answers no: the write
// that follows keeps to the cap itself.
func (n *network) full(ctx context.Context, d *roomDoc) bool {
	if d.people() < n.srv.peopleCap(*d) {
		return false
	}
	if !d.hashed() || d.nLinks == 0 {
		return true
	}
	if _, err := n.openLinksOf(ctx, d); err != nil {
		n.srv.log.Warn("irc: reading a room's links", zap.String("err", err.Error()))
		return false
	}
	return d.people() >= n.srv.peopleCap(*d)
}
