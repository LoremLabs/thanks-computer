package irc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	kvstore "github.com/loremlabs/thanks-computer/chassis/kv"
	"github.com/loremlabs/thanks-computer/chassis/notebook"
)

// Rooms: channels people make, whose members the
// server keeps. There is one namespace: a room's name is the one its
// owner claimed (#book-club), first come, first served. A room is public,
// which anyone may join and LIST shows, or private, which only the people
// invited may join; its owner can switch it (MODE +i, -i). Anyone can
// tell a name is taken. Only a room's members see who is in it, its topic
// or what is said in it, and a member sees what was said from when they
// joined, so a room made public doesn't show its private past.
//
// The records are in the tenant's KV, in the chassis's own namespace,
// which no rule can write (clusterNS):
//
//	room.<chanID>  the room: its owner and mode, its topic, its members
//	               (each with the first seq of the log they may read),
//	               its invitations and bans, and its log's generation;
//	               or, at version 3, the room alone, and its sets in
//	               hashes of their own (roomsets.go)
//	rooms.<acct>   an account's rooms and invitations, for ROOM LIST
//	directory      the public rooms, for LIST
//	link.<hash>    an invitation link: the room it is to, by the SHA-256
//	               of its token, which is kept nowhere
//
// The room's record is the truth. An account's index is kept a superset
// of it — an entry goes in before the record changes, and comes out
// after — and is mended against the records when read; so is the
// directory.
//
// A room's log is a channel's (chan/<chanID>), made with the room and
// empty, its generation in the record. Every write to it names that
// generation (notebook.AppendReq.IfGeneration), so a node that missed the
// room's deletion can't write into it, or into a room made since with the
// same name: its write fails, and it ends the room there (lostRoom). Its
// sequencer ends it too, on seeing another generation (seqr.gone).
//
// An invitation link (ROOM LINK) is a code, its maker's nick and three
// random words (invitecode.go), said once to whoever asked for it (one
// made before codes is a token of 128 random bits), that brings in anyone
// who has it:
// redeemed (ROOM REDEEM), they are invited as if by whoever made it, and
// it stays open. A link is open for 30 days, unless revoked, and counts
// as one among the room's people meanwhile. The record keeps each open
// link by its token's hash, and link.<hash> finds the room from a token,
// for the 30 days; the record is the truth.
//
// A link also lets someone without an account sign in for the first time
// (pause docs/0026): their client sends its token as PASS, the sign-in's
// LOGIN run is told they are invited, and by whom, and once their nick is
// bound they are invited to the room as a ROOM REDEEM would. Whoever made
// it is kept in their account's record (acctDoc.By).
//
// A group (pause docs/0031) is a private room with no name of its own and
// no owner: core names it (#_ and 16 base32 characters, which no room's
// name can be), and everyone in it is equal. Anyone in it adds people,
// who are members at once, not invited; anyone may leave, and the last
// to leave deletes it. It has no modes. Someone who has muted the one
// adding them is only invited, which they never see (people.go).
//
// The stack decides policy: who may make a room, invite, remove or ban
// people, make links, set a topic, switch a room's mode or delete it, and
// how many rooms, people and links there may be: the runs' facts say how
// many there are (owned, rooms, members, links). Each of those runs must
// return allow. Membership the server enforces itself, and its own caps
// (limits) are only failsafes, far past any network's policy.

const (
	modePublic  = "public"
	modePrivate = "private"
	kindGroup   = "group" // a roomDoc's Kind, and what ROOM LIST says of it

	linkTTL = 30 * 24 * time.Hour // how long a link stays open
	kickLen = 255                 // KICKLEN

	// mendAfter is how old an index entry must be before a read may drop
	// it for want of a record: it is written first, and its record may
	// be a moment behind.
	mendAfter = time.Minute

	directoryKey = "directory" // no dot: no account's key can be it
)

var (
	errRoomGone   = errors.New("irc: the room is gone")
	errNameTaken  = errors.New("irc: the name is taken")
	errNotMember  = errors.New("irc: not a member of the room")
	errNotInvited = errors.New("irc: not invited to the room")
	errBanned     = errors.New("irc: banned from the room")
	errRoomFull   = errors.New("irc: the room is full")
	errUnchanged  = errors.New("irc: nothing to change")
	errContention = errors.New("irc: a record kept changing")
	errBadLink    = errors.New("irc: the link was revoked or has expired")
	errManyLinks  = errors.New("irc: the room has as many open links as it can")
	errManyBans   = errors.New("irc: the room has as many bans as it can")
	errGroupMode  = errors.New("irc: a group has no modes")
)

// Room roles, as an index and ROOM LIST name them.
const (
	roleOwner   = "owner"
	roleMember  = "member"
	roleInvited = "invited"
)

type roomMember struct {
	Since int64     `json:"since"` // the first seq of the log they may read
	At    time.Time `json:"at"`
	By    string    `json:"by,omitempty"` // who invited them
}

type roomInvite struct {
	By string    `json:"by"`
	At time.Time `json:"at"`
}

type roomBan struct {
	By string    `json:"by"`
	At time.Time `json:"at"`
}

// roomLink is an open invitation link, kept by its token's hash.
type roomLink struct {
	By      string    `json:"by"`
	At      time.Time `json:"at"`
	Expires time.Time `json:"expires"`
}

// linkDoc is link.<hash>: the room an invitation link is to; or, for an
// account's own link (invitations.go), no room, and whose it is.
type linkDoc struct {
	Room string `json:"room"` // folded
	Gen  int64  `json:"gen"`
	By   string `json:"by,omitempty"`
}

type roomDoc struct {
	V       int                   `json:"v"`
	Name    string                `json:"name"` // folded, as claimed
	Owner   string                `json:"owner"`
	Created time.Time             `json:"created"`
	Gen     int64                 `json:"gen"`            // the log's generation
	Mode    string                `json:"mode"`           // public or private
	Kind    string                `json:"kind,omitempty"` // "group", or a room
	Topic   *topicDoc             `json:"topic,omitempty"`
	Sets    string                `json:"sets,omitempty"` // version 3: the id of its sets' hashes
	Members map[string]roomMember `json:"members,omitempty"`
	Invited map[string]roomInvite `json:"invited,omitempty"`
	Banned  map[string]roomBan    `json:"banned,omitempty"`
	Links   map[string]roomLink   `json:"links,omitempty"`   // open links, by their tokens' hashes
	Deleted *time.Time            `json:"deleted,omitempty"` // a tombstone, while it is purged

	// Read from a version-3 record's sets: partial, the maps above hold
	// only what was read, of the accounts in read; and how many entries
	// each set has.
	partial                    bool
	read                       map[string]bool
	nMembers, nInvited, nLinks int
}

func (d *roomDoc) live() bool { return d.Name != "" && d.Deleted == nil }

// private reports whether only the people invited may join: anything but
// public is.
func (d *roomDoc) private() bool { return d.Mode != modePublic }

func (d *roomDoc) mode() string {
	if d.private() {
		return modePrivate
	}
	return modePublic
}

// group reports whether the room is a group: private, without an owner.
func (d *roomDoc) group() bool { return d.Kind == kindGroup }

// listed is what ROOM LIST and the like say of the room: group, public or
// private.
func (d *roomDoc) listed() string {
	if d.group() {
		return kindGroup
	}
	return d.mode()
}

// byFor is who a member of the room is there by: its owner, or in a
// group, whoever added them (themselves, if they started it).
func (d *roomDoc) byFor(account string) string {
	if !d.group() {
		return d.Owner
	}
	if by := d.Members[account].By; by != "" {
		return by
	}
	return account
}

// memberNames are the room's members' accounts, in order: of a version-3
// room, only once read whole (memberList).
func (d *roomDoc) memberNames() []string {
	if strictReads && d.hashed() && d.partial {
		panic("irc: a room's members listed from a partial read")
	}
	out := make([]string, 0, len(d.Members))
	for a := range d.Members {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

func (d *roomDoc) member(account string) bool {
	d.checkRead(account)
	_, ok := d.Members[account]
	return d.live() && ok
}

func (d *roomDoc) invited(account string) bool {
	d.checkRead(account)
	_, ok := d.Invited[account]
	return d.live() && ok
}

func (d *roomDoc) banned(account string) bool {
	d.checkRead(account)
	_, ok := d.Banned[account]
	return ok
}

func (d *roomDoc) topic() topicDoc {
	if d.Topic == nil {
		return topicDoc{}
	}
	return *d.Topic
}

// people is how many the room has room for less: its members, its
// invitations and its open links (of a version-3 room, links not yet
// found expired too).
func (d *roomDoc) people() int {
	if d.hashed() {
		return d.nMembers + d.nInvited + d.nLinks
	}
	return len(d.Members) + len(d.Invited) + len(d.Links)
}

// memberCount is how many members the room has.
func (d *roomDoc) memberCount() int {
	if d.hashed() {
		return d.nMembers
	}
	return len(d.Members)
}

// openLinks is how many of the room's links are open at now.
func (d *roomDoc) openLinks(now time.Time) int {
	n := 0
	for _, l := range d.Links {
		if now.Before(l.Expires) {
			n++
		}
	}
	return n
}

// limits are the server's own caps on rooms. They are failsafes, not
// policy, which is the stack's: each is far past what a network would
// allow, and bounds what one record holds (a member is about 100 bytes, a
// link about 180), or what one command reads.
type limits struct {
	rooms        int // rooms an account owns or is in; CHANLIMIT is one more, for #lobby
	people       int // a room's members, invitations and open links, in hashes (roomsets.go)
	recordPeople int // the same, of a version-2 room, whose record holds them all
	links        int // a room's open invitation links
	bans         int // a room's bans
	invited      int // pending invitations an account's index keeps; past it, the oldest go
	directory    int // public rooms, which LIST reads every record of
}

var defaultLimits = limits{rooms: 1000, people: 10000, recordPeople: 2000, links: 1000, bans: 2000, invited: 1000, directory: 1000}

// channels is how many channels a connection may be in (CHANLIMIT): its
// rooms, and #lobby.
func (l limits) channels() int { return l.rooms + 1 }

type roomEntry struct {
	R  string    `json:"r"` // owner, member or invited
	At time.Time `json:"at"`
}

type roomsDoc struct {
	Rooms map[string]roomEntry `json:"rooms"` // by folded name
}

type directoryDoc struct {
	Rooms map[string]time.Time `json:"rooms"` // folded name → when listed
}

// addDoc is an add entry in a group's log: Account added by By, a member
// at once. Its members hear it as an INVITE (invite-notify).
type addDoc struct {
	Account string `json:"account"`
	By      string `json:"by"`
}

// kickDoc is a kick entry in a room's log: Account removed by By. By the
// account itself, it left.
type kickDoc struct {
	Account string `json:"account"`
	By      string `json:"by"`
	Reason  string `json:"reason,omitempty"`
}

// endDoc is the last entry of a deleted room's log.
type endDoc struct {
	By string `json:"by"`
}

// modeDoc is a mode entry in a room's log: By made it private (+i) or
// public (-i), or banned (+b) or unbanned (-b) Target.
type modeDoc struct {
	By     string `json:"by"`
	Mode   string `json:"mode"`
	Target string `json:"target,omitempty"`
}

func roomKey(folded string) string   { return "room." + chanID(folded) }
func roomsKey(account string) string { return "rooms." + account }
func linkKey(hash string) string     { return "link." + hash }

// linkToken is what a token is: 128 bits in lowercase base32, without
// padding. An invitation was one before codes (validInvitation); a resume
// or a surface's ticket is one still.
var linkToken = regexp.MustCompile(`^[a-z2-7]{26}$`)

// newLinkToken makes a token, and its hash.
func newLinkToken() (token, hash string, err error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	token = strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
	return token, linkHash(token), nil
}

// linkHash is how a token is kept: its SHA-256, in hex.
func linkHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// roomName is what a room's name must be: # and a letter or digit, then
// lowercase letters, digits, - _ and ., without spaces, 40 characters in
// all (#book-club). Names are shown to strangers, so nothing else: no
// lookalikes, nothing invisible.
var roomName = regexp.MustCompile(`^#[a-z0-9][a-z0-9_.-]{0,38}$`)

func validRoomName(folded string) bool { return roomName.MatchString(folded) }

// ---- records

// editJSON changes the JSON document at key in clusterNS with fn, by
// check-and-set, and returns it as written. fn returning errUnchanged
// writes nothing; any other error is returned as is.
func editJSON[T any](ctx context.Context, n *network, key string, ttl time.Duration, fn func(d *T, found bool) error) (T, error) {
	var zero T
	for range 5 {
		raw, found, err := n.srv.kv.Get(ctx, n.tenant, clusterNS, key)
		if err != nil {
			return zero, err
		}
		var d T
		if found && json.Unmarshal(raw, &d) != nil {
			return zero, errors.New("irc: a record is unreadable: " + key)
		}
		if err := fn(&d, found); err != nil {
			if errors.Is(err, errUnchanged) {
				return d, nil
			}
			return d, err
		}
		next, _ := json.Marshal(d)
		swapped, _, err := n.srv.kv.CAS(ctx, n.tenant, clusterNS, key, !found, raw, next, ttl)
		if err != nil {
			return zero, err
		}
		if swapped {
			return d, nil
		}
	}
	return zero, errContention
}

// editRoom changes a live room's record with fn and returns it as
// written, its expired links dropped. A room deleted, never made, or
// (gen, when not 0) at another generation is errRoomGone.
func (n *network) editRoom(ctx context.Context, folded string, gen int64, ttl time.Duration, fn func(d *roomDoc) error) (roomDoc, error) {
	now := n.srv.now()
	return editJSON(ctx, n, roomKey(folded), ttl, func(d *roomDoc, found bool) error {
		if !found || !d.live() || (gen != 0 && d.Gen != gen) {
			return errRoomGone
		}
		for h, l := range d.Links {
			if !now.Before(l.Expires) {
				delete(d.Links, h)
			}
		}
		if d.Links == nil {
			d.Links = map[string]roomLink{}
		}
		if d.Members == nil {
			d.Members = map[string]roomMember{}
		}
		if d.Invited == nil {
			d.Invited = map[string]roomInvite{}
		}
		if d.Banned == nil {
			d.Banned = map[string]roomBan{}
		}
		return fn(d)
	})
}

// editSets is editRoom for a change to a version-2 record's sets:
// errSetsMoved if it is version 3, whose sets are hashes.
func (n *network) editSets(ctx context.Context, folded string, gen int64, fn func(d *roomDoc) error) (roomDoc, error) {
	return n.editRoom(ctx, folded, gen, 0, func(d *roomDoc) error {
		if d.hashed() {
			return errSetsMoved
		}
		return fn(d)
	})
}

// editRooms changes an account's index of rooms with fn.
func (n *network) editRooms(ctx context.Context, account string, fn func(d *roomsDoc) error) error {
	_, err := editJSON(ctx, n, roomsKey(account), 0, func(d *roomsDoc, _ bool) error {
		if d.Rooms == nil {
			d.Rooms = map[string]roomEntry{}
		}
		return fn(d)
	})
	return err
}

// setRoomEntry puts a room in an account's index with a role; for an
// invitation, past maxInvited, the oldest invitation goes from the index
// (not from its room).
func (n *network) setRoomEntry(ctx context.Context, account, folded, role string) error {
	now := n.srv.now().UTC()
	return n.editRooms(ctx, account, func(d *roomsDoc) error {
		if e, ok := d.Rooms[folded]; ok && e.R == role {
			return errUnchanged
		}
		d.Rooms[folded] = roomEntry{R: role, At: now}
		if role != roleInvited {
			return nil
		}
		var inv []string
		for f, e := range d.Rooms {
			if e.R == roleInvited {
				inv = append(inv, f)
			}
		}
		if max := n.srv.cfg.limits.invited; len(inv) > max {
			sort.Slice(inv, func(i, j int) bool { return d.Rooms[inv[i]].At.Before(d.Rooms[inv[j]].At) })
			for _, f := range inv[:len(inv)-max] {
				delete(d.Rooms, f)
			}
		}
		return nil
	})
}

// dropRoomEntry takes a room out of an account's index.
func (n *network) dropRoomEntry(ctx context.Context, account, folded string) error {
	return n.editRooms(ctx, account, func(d *roomsDoc) error {
		if _, ok := d.Rooms[folded]; !ok {
			return errUnchanged
		}
		delete(d.Rooms, folded)
		return nil
	})
}

// list puts a room in the directory of public rooms, or takes it out.
func (n *network) list(ctx context.Context, folded string, public bool) {
	now := n.srv.now().UTC()
	_, err := editJSON(ctx, n, directoryKey, 0, func(d *directoryDoc, _ bool) error {
		if d.Rooms == nil {
			d.Rooms = map[string]time.Time{}
		}
		_, ok := d.Rooms[folded]
		switch {
		case public == ok:
			return errUnchanged
		case !public:
			delete(d.Rooms, folded)
		case len(d.Rooms) >= n.srv.cfg.limits.directory:
			return errRoomFull
		default:
			d.Rooms[folded] = now
		}
		return nil
	})
	if err != nil {
		n.srv.log.Warn("irc: updating the directory of rooms", zap.String("err", err.Error()))
	}
}

// publicRooms reads the directory: the public rooms, by name, as their
// records have them. What the records don't confirm is passed over.
func (n *network) publicRooms(ctx context.Context) ([]roomDoc, error) {
	raw, found, err := n.srv.kv.Get(ctx, n.tenant, clusterNS, directoryKey)
	if err != nil || !found {
		return nil, err
	}
	var dir directoryDoc
	if json.Unmarshal(raw, &dir) != nil {
		return nil, errors.New("irc: the directory of rooms is unreadable")
	}
	docs, err := n.rooms(ctx, dir.Rooms, "", true)
	if err != nil {
		return nil, err
	}
	var out []roomDoc
	for _, d := range docs {
		if d.live() && !d.private() {
			out = append(out, d)
		}
	}
	return out, nil
}

// rooms reads the records of the rooms named (by folded name), in name
// order, as many at a time as the KV reads at once; a record missing or
// unreadable is a zero roomDoc. Of a version-3 room it reads what its sets
// say of account (none: nothing), and with counts how many members it has.
func (n *network) rooms(ctx context.Context, names map[string]time.Time, account string, counts bool) ([]roomDoc, error) {
	sorted := make([]string, 0, len(names))
	for f := range names {
		sorted = append(sorted, f)
	}
	sort.Strings(sorted)
	out := make([]roomDoc, len(sorted))
	for start := 0; start < len(sorted); start += kvstore.MaxBatchItems {
		chunk := sorted[start:min(start+kvstore.MaxBatchItems, len(sorted))]
		refs := make([]kvstore.Ref, len(chunk))
		for i, f := range chunk {
			refs[i] = kvstore.Ref{Namespace: clusterNS, Key: roomKey(f)}
		}
		hits, err := n.srv.kv.GetMany(ctx, n.tenant, refs)
		if err != nil {
			return nil, err
		}
		for i, f := range chunk {
			var d roomDoc
			// A version-2 record is read as it is: a list converts
			// nothing, as it changes nothing.
			if hits[i].Found && json.Unmarshal(hits[i].Value, &d) == nil && d.Name == f {
				out[start+i] = d
			}
		}
	}
	return out, n.loadMany(ctx, out, account, counts)
}

// loadMany reads, into each live version-3 room of docs, what its sets say
// of account, and with counts how many members it has, as few reads as the
// KV allows.
func (n *network) loadMany(ctx context.Context, docs []roomDoc, account string, counts bool) error {
	per := 0
	if account != "" {
		per += 2
	}
	if counts {
		per++
	}
	if per == 0 {
		return nil
	}
	var todo []int
	for i := range docs {
		if docs[i].hashed() && docs[i].live() {
			todo = append(todo, i)
		}
	}
	for len(todo) > 0 {
		chunk := todo[:min(len(todo), kvstore.MaxBatchItems/per)]
		todo = todo[len(chunk):]
		var fields []kvstore.HField
		var lens []string
		for _, i := range chunk {
			d := docs[i]
			if account != "" {
				fields = append(fields,
					kvstore.HField{Key: setKey(d, setMembers), Field: account},
					kvstore.HField{Key: setKey(d, setInvited), Field: account})
			}
			if counts {
				lens = append(lens, setKey(d, setMembers))
			}
		}
		vals, ns, err := n.srv.kv.HRead(ctx, n.tenant, setsNS, fields, lens)
		if err != nil {
			return err
		}
		for j, i := range chunk {
			d := &docs[i]
			d.partial, d.read = true, map[string]bool{}
			d.Members, d.Invited = map[string]roomMember{}, map[string]roomInvite{}
			if account != "" {
				d.read[account] = true
				if v := vals[2*j]; v != nil {
					var m roomMember
					_ = json.Unmarshal(v, &m)
					d.Members[account] = m
				}
				if v := vals[2*j+1]; v != nil {
					var iv roomInvite
					_ = json.Unmarshal(v, &iv)
					d.Invited[account] = iv
				}
			}
			if counts {
				d.nMembers = ns[j]
			}
		}
	}
	return nil
}

// roomView is one of an account's rooms as its record has it.
type roomView struct {
	role string // owner, member or invited
	by   string // the owner; for an invitation, who invited
	doc  roomDoc
}

// myRooms lists an account's rooms and invitations, owned first, then
// joined, then invitations, each by name. Its index is mended on the way:
// what the records don't confirm is dropped.
func (n *network) myRooms(ctx context.Context, account string) ([]roomView, error) {
	raw, found, err := n.srv.kv.Get(ctx, n.tenant, clusterNS, roomsKey(account))
	if err != nil || !found {
		return nil, err
	}
	var idx roomsDoc
	if json.Unmarshal(raw, &idx) != nil {
		return nil, errors.New("irc: an index of rooms is unreadable")
	}
	at := make(map[string]time.Time, len(idx.Rooms))
	for f, e := range idx.Rooms {
		at[f] = e.At
	}
	docs, err := n.rooms(ctx, at, account, false)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(at))
	for f := range at {
		names = append(names, f)
	}
	sort.Strings(names)
	now := n.srv.now()
	var out []roomView
	drop, fix := map[string]bool{}, map[string]string{}
	for i, f := range names {
		doc := docs[i]
		v := roomView{doc: doc}
		switch {
		case doc.member(account) && doc.Owner == account:
			v.role, v.by = roleOwner, account
		case doc.member(account):
			v.role, v.by = roleMember, doc.byFor(account)
		case doc.invited(account):
			v.role, v.by = roleInvited, doc.Invited[account].By
		}
		if v.role == "" {
			if now.Sub(idx.Rooms[f].At) > mendAfter {
				drop[f] = true
			}
			continue
		}
		if idx.Rooms[f].R != v.role {
			fix[f] = v.role
		}
		out = append(out, v)
	}
	if len(drop)+len(fix) > 0 {
		err := n.editRooms(ctx, account, func(d *roomsDoc) error {
			for f := range drop {
				delete(d.Rooms, f)
			}
			for f, r := range fix {
				if e, ok := d.Rooms[f]; ok {
					e.R = r
					d.Rooms[f] = e
				}
			}
			return nil
		})
		if err != nil {
			n.srv.log.Warn("irc: mending an index of rooms", zap.String("err", err.Error()))
		}
	}
	rank := map[string]int{roleOwner: 0, roleMember: 1, roleInvited: 2}
	sort.SliceStable(out, func(i, j int) bool { return rank[out[i].role] < rank[out[j].role] })
	return out, nil
}

// counts are how many rooms an account owns, and owns or is in.
func roomCounts(views []roomView) (owned, rooms int) {
	for _, v := range views {
		switch v.role {
		case roleOwner:
			owned++
			rooms++
		case roleMember:
			rooms++
		}
	}
	return owned, rooms
}

// nameTaken reports whether a name can't be claimed: a room has it, or
// a channel's log with something in it does (#lobby).
func (n *network) nameTaken(ctx context.Context, folded string) (bool, error) {
	if _, found, err := n.room(ctx, folded); err != nil || found {
		return found, err
	}
	head, ok, err := n.srv.logs.Stat(ctx, chanRef(n.tenant, chanID(folded)))
	return ok && head.HighSeq > 0, err
}

// ---- changes

// createRoom claims a name for a room owned by owner: its index entry,
// its log (empty, at a new generation), then its record, which only the
// first to write it gets.
func (n *network) createRoom(ctx context.Context, owner, folded, mode string) (roomDoc, error) {
	if taken, err := n.nameTaken(ctx, folded); err != nil || taken {
		if err == nil {
			err = errNameTaken
		}
		return roomDoc{}, err
	}
	if err := n.setRoomEntry(ctx, owner, folded, roleOwner); err != nil {
		return roomDoc{}, err
	}
	gen, err := n.newRoomLog(ctx, folded)
	if err != nil {
		return roomDoc{}, err
	}
	now := n.srv.now().UTC()
	doc := roomDoc{
		V: 2, Name: folded, Owner: owner, Created: now, Gen: gen, Mode: mode,
		Members: map[string]roomMember{owner: {Since: 1, At: now}},
	}
	if n.srv.cfg.roomSets {
		doc, err = n.claimSets(ctx, doc)
	} else {
		err = n.claimRoom(ctx, doc)
	}
	if err != nil {
		return roomDoc{}, err // the owner's entry, if not theirs, is mended away
	}
	if mode == modePublic {
		n.list(ctx, folded, true)
	}
	return doc, nil
}

// newRoomLog makes a room's log, empty, and returns its generation.
func (n *network) newRoomLog(ctx context.Context, folded string) (int64, error) {
	ref := chanRef(n.tenant, chanID(folded))
	if err := n.srv.logs.SetTTL(ctx, ref, n.srv.cfg.historyTTL); err != nil {
		return 0, err
	}
	head, ok, err := n.srv.logs.Stat(ctx, ref)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, errors.New("irc: a room's log wasn't made")
	}
	if head.HighSeq > 0 {
		return 0, errNameTaken // a channel spoke there first
	}
	return head.Generation, nil
}

// claimRoom writes a new room's record, which only the first to write it
// gets: errNameTaken for anyone after.
func (n *network) claimRoom(ctx context.Context, doc roomDoc) error {
	b, _ := json.Marshal(doc)
	swapped, _, err := n.srv.kv.CAS(ctx, n.tenant, clusterNS, roomKey(doc.Name), true, nil, b, 0)
	if err != nil {
		return err
	}
	if !swapped {
		return errNameTaken
	}
	return nil
}

// newGroupName names a group: #_ and 80 random bits in lowercase base32,
// which no room's name can be (roomName starts with a letter or digit).
func newGroupName() (string, error) {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "#_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)), nil
}

// createGroup starts a group, named folded (newGroupName), of by and
// people, each a member from its first line; those in invite (who have
// muted by) are only invited. The index entries go first, then the log,
// then the record.
func (n *network) createGroup(ctx context.Context, folded, by string, people []string, invite map[string]bool) (roomDoc, error) {
	now := n.srv.now().UTC()
	doc := roomDoc{
		V: 2, Name: folded, Created: now, Mode: modePrivate, Kind: kindGroup,
		Members: map[string]roomMember{by: {Since: 1, At: now, By: by}},
		Invited: map[string]roomInvite{},
	}
	for _, p := range people {
		if invite[p] {
			doc.Invited[p] = roomInvite{By: by, At: now}
		} else {
			doc.Members[p] = roomMember{Since: 1, At: now, By: by}
		}
	}
	for a := range doc.Members {
		if err := n.setRoomEntry(ctx, a, folded, roleMember); err != nil {
			return roomDoc{}, err
		}
	}
	for a := range doc.Invited {
		if err := n.setRoomEntry(ctx, a, folded, roleInvited); err != nil {
			return roomDoc{}, err
		}
	}
	gen, err := n.newRoomLog(ctx, folded)
	if err != nil {
		return roomDoc{}, err
	}
	doc.Gen = gen
	if n.srv.cfg.roomSets {
		return n.claimSets(ctx, doc)
	}
	if err := n.claimRoom(ctx, doc); err != nil {
		return roomDoc{}, err
	}
	return doc, nil
}

// addToGroup makes account a member of the group at generation gen, by
// by, reading from what comes next; its members hear it from the log.
// Already a member, nothing happens (added is false).
func (n *network) addToGroup(ctx context.Context, folded, account, by string, gen int64) (added bool, err error) {
	head, ok, err := n.srv.logs.Stat(ctx, chanRef(n.tenant, chanID(folded)))
	if err != nil {
		return false, err
	}
	if !ok || head.Generation != gen {
		return false, errRoomGone
	}
	if err := n.setRoomEntry(ctx, account, folded, roleMember); err != nil {
		return false, err
	}
	now := n.srv.now().UTC()
	m := roomMember{Since: head.HighSeq + 1, At: now, By: by}
	for range 2 {
		d, found, err := n.head(ctx, folded)
		if err != nil {
			return false, err
		}
		if !found || !d.live() || d.Gen != gen || !d.group() {
			return false, errRoomGone
		}
		if d.hashed() {
			if added, err = n.addToGroupSets(ctx, d, account, m); err != nil || !added {
				return false, err
			}
			return true, n.appendRoom(ctx, d, typeAdd, addDoc{Account: account, By: by})
		}
		doc, err := n.editSets(ctx, folded, gen, func(d *roomDoc) error {
			added = false // a retry starts again
			_, invited := d.Invited[account]
			switch {
			case !d.group():
				return errRoomGone
			case d.member(account):
				return errUnchanged
			case !invited && d.people() >= n.srv.cfg.limits.recordPeople:
				return errRoomFull
			}
			delete(d.Invited, account)
			d.Members[account] = m
			added = true
			return nil
		})
		if errors.Is(err, errSetsMoved) {
			continue
		}
		if err != nil || !added {
			return false, err
		}
		return true, n.appendRoom(ctx, doc, typeAdd, addDoc{Account: account, By: by})
	}
	return false, errContention
}

// addToGroupSets is addToGroup on a version-3 group d: an invitation (from
// someone they had muted) becomes a membership, or a membership is added.
func (n *network) addToGroupSets(ctx context.Context, d roomDoc, account string, m roomMember) (bool, error) {
	vals, err := n.fields(ctx, d, account, setMembers, setInvited)
	if err != nil || vals[0] != nil {
		return false, err
	}
	if vals[1] != nil {
		b, _ := json.Marshal(m)
		moved, err := n.srv.kv.HMove(ctx, n.tenant, setsNS, setKey(d, setInvited), account, setKey(d, setMembers), account, b)
		if err != nil {
			return false, err
		}
		if moved {
			return true, n.recheck(ctx, d, setMembers, account)
		}
	}
	return n.addPerson(ctx, d, setMembers, account, m)
}

// endIfEmpty deletes the group folded once nobody is in it: its last
// member left.
func (n *network) endIfEmpty(ctx context.Context, folded, by string) {
	doc, found, err := n.room(ctx, folded)
	if err != nil {
		n.srv.log.Warn("irc: reading a group", zap.String("err", err.Error()))
		return
	}
	if !found || !doc.live() || !doc.group() || doc.memberCount() > 0 {
		return
	}
	if _, err := n.deleteRoom(ctx, folded, by); err != nil && !errors.Is(err, errRoomGone) {
		n.srv.log.Warn("irc: ending an empty group", zap.String("err", err.Error()))
	}
}

// enter makes account a member of the room at generation gen, which
// they may read from what comes next: in a public room, unless banned;
// in a private one, only if invited.
func (n *network) enter(ctx context.Context, folded, account string, gen int64) error {
	head, ok, err := n.srv.logs.Stat(ctx, chanRef(n.tenant, chanID(folded)))
	if err != nil {
		return err
	}
	if !ok || head.Generation != gen {
		return errRoomGone
	}
	if err := n.setRoomEntry(ctx, account, folded, roleMember); err != nil {
		return err
	}
	now := n.srv.now().UTC()
	for range 2 {
		d, found, err := n.head(ctx, folded)
		if err != nil {
			return err
		}
		if !found || !d.live() || d.Gen != gen {
			return errRoomGone
		}
		if d.hashed() {
			return n.enterSets(ctx, d, account, head.HighSeq+1, now)
		}
		_, err = n.editSets(ctx, folded, gen, func(d *roomDoc) error {
			if _, ok := d.Members[account]; ok {
				return errUnchanged
			}
			inv, invited := d.Invited[account]
			switch {
			case d.banned(account):
				return errBanned
			case d.private() && !invited:
				return errNotInvited
			case !invited && d.people() >= n.srv.cfg.limits.recordPeople:
				return errRoomFull
			}
			delete(d.Invited, account)
			d.Members[account] = roomMember{Since: head.HighSeq + 1, At: now, By: inv.By}
			return nil
		})
		if !errors.Is(err, errSetsMoved) {
			return err
		}
	}
	return errContention
}

// invite records an invitation: the invitee's index, then the record.
func (n *network) invite(ctx context.Context, folded, account, by string, gen int64) error {
	if err := n.setRoomEntry(ctx, account, folded, roleInvited); err != nil {
		return err
	}
	now := n.srv.now().UTC()
	for range 2 {
		d, found, err := n.head(ctx, folded)
		if err != nil {
			return err
		}
		if !found || !d.live() || (gen != 0 && d.Gen != gen) {
			return errRoomGone
		}
		if d.hashed() {
			vals, err := n.fields(ctx, d, account, setMembers, setInvited, setBans)
			switch {
			case err != nil:
				return err
			case vals[0] != nil, vals[1] != nil:
				return nil
			case vals[2] != nil:
				return errBanned
			}
			_, err = n.addPerson(ctx, d, setInvited, account, roomInvite{By: by, At: now})
			return err
		}
		_, err = n.editSets(ctx, folded, gen, func(d *roomDoc) error {
			switch {
			case d.member(account), d.invited(account):
				return errUnchanged
			case d.banned(account):
				return errBanned
			case d.people() >= n.srv.cfg.limits.recordPeople:
				return errRoomFull
			}
			d.Invited[account] = roomInvite{By: by, At: now}
			return nil
		})
		if !errors.Is(err, errSetsMoved) {
			return err
		}
	}
	return errContention
}

// withdraw drops an invitation: the record, then the index.
func (n *network) withdraw(ctx context.Context, folded, account string) error {
	err := n.dropEntry(ctx, folded, setInvited, account, errNotInvited, func(d *roomDoc) bool {
		if _, ok := d.Invited[account]; !ok {
			return false
		}
		delete(d.Invited, account)
		return true
	})
	if err != nil {
		return err
	}
	n.forget(ctx, account, folded, false)
	return nil
}

// dropEntry takes field out of one of a live room's sets, at whatever
// generation: of a version-2 record by fn, which reports whether it was
// there. Not there is absent.
func (n *network) dropEntry(ctx context.Context, folded, set, field string, absent error, fn func(d *roomDoc) bool) error {
	for range 2 {
		d, found, err := n.head(ctx, folded)
		if err != nil {
			return err
		}
		if !found || !d.live() {
			return errRoomGone
		}
		if d.hashed() {
			gone, err := n.srv.kv.HDel(ctx, n.tenant, setsNS, setKey(d, set), field)
			if err == nil && gone == 0 {
				err = absent
			}
			return err
		}
		_, err = n.editSets(ctx, folded, 0, func(d *roomDoc) error {
			if !fn(d) {
				return absent
			}
			return nil
		})
		if !errors.Is(err, errSetsMoved) {
			return err
		}
	}
	return errContention
}

// forget takes a room out of an account's index, and for a member its
// read marker; failures are only logged, as a read mends the index.
func (n *network) forget(ctx context.Context, account, folded string, member bool) {
	if err := n.dropRoomEntry(ctx, account, folded); err != nil {
		n.srv.log.Warn("irc: updating an index of rooms", zap.String("err", err.Error()))
	}
	if !member {
		return
	}
	if err := n.srv.kv.Delete(ctx, n.tenant, nsRead, readKey(account, chanID(folded))); err != nil {
		n.srv.log.Warn("irc: deleting a read marker", zap.String("err", err.Error()))
	}
}

// removeMember takes account out of a room — by itself, it left — then
// out of its index. Then a kick in the room's log tells every node, in
// order, to take its connections out.
func (n *network) removeMember(ctx context.Context, folded, account, by, reason string) error {
	err := n.dropEntry(ctx, folded, setMembers, account, errNotMember, func(d *roomDoc) bool {
		if _, ok := d.Members[account]; !ok {
			return false
		}
		delete(d.Members, account)
		return true
	})
	if err != nil {
		return err
	}
	// The record is what says who is in a room: from here the account
	// isn't, whether or not the kick below reaches the log.
	n.srv.surfaceLeft(n.tenant, folded, account)
	n.forget(ctx, account, folded, true)
	doc, found, err := n.head(ctx, folded)
	if err != nil {
		return err
	}
	if !found || !doc.live() {
		return errRoomGone
	}
	return n.appendRoom(ctx, doc, typeKick, kickDoc{Account: account, By: by, Reason: reason})
}

// setMode makes the room at generation gen public or private, and tells
// its members; already so, nothing happens.
func (n *network) setMode(ctx context.Context, folded, by, mode string, gen int64) error {
	var changed bool
	doc, err := n.editRoom(ctx, folded, gen, 0, func(d *roomDoc) error {
		changed = false // a retry starts again
		if d.group() {
			return errGroupMode // never public, so never listed
		}
		if d.mode() == mode {
			return errUnchanged
		}
		d.Mode, changed = mode, true
		return nil
	})
	if err != nil || !changed {
		return err
	}
	n.list(ctx, folded, mode == modePublic)
	n.srv.surfaceRoomChanged(n.tenant, folded) // what the rules allowed of it, they may not now
	m := "+i"
	if mode == modePublic {
		m = "-i"
	}
	return n.appendRoom(ctx, doc, typeMode, modeDoc{By: by, Mode: m})
}

// ban keeps target out of the room at generation gen: a member is
// removed, an invitation withdrawn, and neither can come back until
// unbanned. Already banned, nothing happens.
func (n *network) ban(ctx context.Context, folded, target, by string, gen int64) error {
	var changed, member, invited bool
	now := n.srv.now().UTC()
	var doc roomDoc
	for range 2 {
		d, found, err := n.head(ctx, folded)
		if err != nil {
			return err
		}
		if !found || !d.live() || d.Gen != gen {
			return errRoomGone
		}
		if d.hashed() {
			// The ban first: a join that raced it reads it after. Banned
			// already, the rest is done again, in case it wasn't.
			b, _ := json.Marshal(roomBan{By: by, At: now})
			added, err := n.srv.kv.HAdd(ctx, n.tenant, setsNS, setKey(d, setBans), target, b, n.srv.cfg.limits.bans)
			switch {
			case errors.Is(err, kvstore.ErrHashFull):
				return errManyBans
			case err != nil:
				return err
			}
			gone, err := n.srv.kv.HDel(ctx, n.tenant, setsNS, setKey(d, setMembers), target)
			if err != nil {
				return err
			}
			was, err := n.srv.kv.HDel(ctx, n.tenant, setsNS, setKey(d, setInvited), target)
			if err != nil {
				return err
			}
			changed, member, invited, doc = added || gone > 0 || was > 0, gone > 0, was > 0, d
			break
		}
		doc, err = n.editSets(ctx, folded, gen, func(d *roomDoc) error {
			changed, member, invited = false, false, false // a retry starts again
			switch {
			case d.banned(target):
				return errUnchanged
			case len(d.Banned) >= n.srv.cfg.limits.bans:
				return errManyBans
			}
			_, member = d.Members[target]
			_, invited = d.Invited[target]
			delete(d.Members, target)
			delete(d.Invited, target)
			d.Banned[target] = roomBan{By: by, At: now}
			changed = true
			return nil
		})
		if errors.Is(err, errSetsMoved) {
			continue
		}
		if err != nil {
			return err
		}
		break
	}
	if !changed {
		return nil
	}
	if member {
		n.srv.surfaceLeft(n.tenant, folded, target)
	}
	if member || invited {
		n.forget(ctx, target, folded, member)
	}
	if err := n.appendRoom(ctx, doc, typeMode, modeDoc{By: by, Mode: "+b", Target: target}); err != nil || !member {
		return err
	}
	return n.appendRoom(ctx, doc, typeKick, kickDoc{Account: target, By: by, Reason: "Banned"})
}

// unban lets target join the room again; not banned, nothing happens.
func (n *network) unban(ctx context.Context, folded, target, by string, gen int64) error {
	var changed bool
	var doc roomDoc
	for range 2 {
		d, found, err := n.head(ctx, folded)
		if err != nil {
			return err
		}
		if !found || !d.live() || d.Gen != gen {
			return errRoomGone
		}
		if d.hashed() {
			gone, err := n.srv.kv.HDel(ctx, n.tenant, setsNS, setKey(d, setBans), target)
			if err != nil {
				return err
			}
			changed, doc = gone > 0, d
			break
		}
		doc, err = n.editSets(ctx, folded, gen, func(d *roomDoc) error {
			changed = false // a retry starts again
			if !d.banned(target) {
				return errUnchanged
			}
			delete(d.Banned, target)
			changed = true
			return nil
		})
		if errors.Is(err, errSetsMoved) {
			continue
		}
		if err != nil {
			return err
		}
		break
	}
	if !changed {
		return nil
	}
	return n.appendRoom(ctx, doc, typeMode, modeDoc{By: by, Mode: "-b", Target: target})
}

// setTopic changes the topic of the room at generation gen: its record,
// then its log, which tells its members.
func (n *network) setTopic(ctx context.Context, folded string, gen int64, t topicDoc) error {
	doc, err := n.editRoom(ctx, folded, gen, 0, func(d *roomDoc) error {
		d.Topic = &t
		return nil
	})
	if errors.Is(err, errRoomGone) {
		n.lostRoom(folded, gen)
	}
	if err != nil {
		return err
	}
	return n.appendRoom(ctx, doc, typeTopic, t)
}

// deleteRoom ends a room: a tombstone for its record (so it can't be
// joined or claimed meanwhile), an end in its log for every node to act
// on, then everything it leaves purged, and the record last, which frees
// its name.
func (n *network) deleteRoom(ctx context.Context, folded, by string) (roomDoc, error) {
	now := n.srv.now().UTC()
	doc, err := n.editRoom(ctx, folded, 0, n.srv.cfg.historyTTL, func(d *roomDoc) error {
		d.Deleted = &now
		return nil
	})
	if err != nil {
		return roomDoc{}, err
	}
	n.srv.surfaceRoomGone(n.tenant, folded)
	if err := n.appendRoom(ctx, doc, typeEnd, endDoc{By: by}); err != nil && !errors.Is(err, errRoomGone) {
		n.srv.log.Warn("irc: ending a room", zap.String("err", err.Error()))
	}
	n.purgeRoom(ctx, doc)
	return doc, nil
}

// purgeRoom removes what a deleted room leaves: its log first, then its
// people's read markers and index entries, its directory entry, and its
// record, as far as it can. A record it can't remove stays a tombstone
// until it expires.
func (n *network) purgeRoom(ctx context.Context, doc roomDoc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	f := doc.Name
	id := chanID(f)
	warn := func(what string, err error) {
		if err != nil {
			n.srv.log.Warn("irc: purging a room: "+what, zap.String("err", err.Error()))
		}
	}
	if doc.hashed() {
		warn("its sets", n.loadAll(ctx, &doc))
	}
	ref := chanRef(n.tenant, id)
	_, err := n.srv.logs.Delete(ctx, ref.Tenant, ref.Namespace, ref.Name)
	warn("its log", err)
	people := make([]string, 0, len(doc.Members)+len(doc.Invited))
	for a := range doc.Members {
		people = append(people, a)
	}
	for a := range doc.Invited {
		people = append(people, a)
	}
	for _, a := range people {
		warn("a read marker", n.srv.kv.Delete(ctx, n.tenant, nsRead, readKey(a, id)))
		warn("an index", n.dropRoomEntry(ctx, a, f))
	}
	for h := range doc.Links {
		warn("a link", n.srv.kv.Delete(ctx, n.tenant, clusterNS, linkKey(h)))
	}
	n.list(ctx, f, false)
	if doc.hashed() {
		n.dropSets(ctx, doc)
	}
	if err == nil {
		warn("its record", n.srv.kv.Delete(ctx, n.tenant, clusterNS, roomKey(f)))
	}
}

// makeLink opens an invitation link to the room at generation gen, by
// one of its members (their account, which is their nick): its code,
// which is said once and kept nowhere, and when it expires. Its entry in
// link.<hash> goes first, so the record never has a link that can't be
// found.
func (n *network) makeLink(ctx context.Context, folded, by string, gen int64) (string, time.Time, error) {
	token, hash, err := n.newLinkEntry(ctx, by, linkDoc{Room: folded, Gen: gen})
	if err != nil {
		return "", time.Time{}, err
	}
	now := n.srv.now().UTC()
	expires := now.Add(linkTTL)
	err = n.addLink(ctx, folded, by, gen, hash, roomLink{By: by, At: now, Expires: expires})
	if err != nil {
		if derr := n.srv.kv.Delete(ctx, n.tenant, clusterNS, linkKey(hash)); derr != nil {
			n.srv.log.Warn("irc: deleting a link not made", zap.String("err", derr.Error()))
		}
		return "", time.Time{}, err
	}
	return token, expires, nil
}

// addLink puts an open link in the room's record, by one of its members.
func (n *network) addLink(ctx context.Context, folded, by string, gen int64, hash string, l roomLink) error {
	for range 2 {
		d, found, err := n.room(ctx, folded, by)
		if err != nil {
			return err
		}
		if !found || !d.live() || d.Gen != gen {
			return errRoomGone
		}
		if d.hashed() {
			switch {
			case !d.member(by):
				return errNotMember
			case n.full(ctx, &d):
				return errRoomFull
			}
			b, _ := json.Marshal(l)
			for try := range 2 {
				added, err := n.srv.kv.HAdd(ctx, n.tenant, setsNS, setKey(d, setLinks), hash, b, n.srv.cfg.limits.links)
				if !errors.Is(err, kvstore.ErrHashFull) {
					if err == nil && !added {
						err = errors.New("irc: a link's hash is taken")
					}
					if err != nil {
						return err
					}
					return n.recheck(ctx, d, setLinks, hash)
				}
				if try == 0 {
					if _, err := n.openLinksOf(ctx, &d); err != nil { // makes room, if any expired
						return err
					}
				}
			}
			return errManyLinks
		}
		_, err = n.editSets(ctx, folded, gen, func(d *roomDoc) error {
			switch {
			case !d.member(by):
				return errNotMember
			case len(d.Links) >= n.srv.cfg.limits.links:
				return errManyLinks
			case d.people() >= n.srv.cfg.limits.recordPeople:
				return errRoomFull
			}
			d.Links[hash] = l
			return nil
		})
		if !errors.Is(err, errSetsMoved) {
			return err
		}
	}
	return errContention
}

// invitation is what an invitation link a first sign-in brings is: who
// made it, and how it invites (via: "room", to a room; "link", an
// account's own, to the network). The zero one is none.
type invitation struct{ by, via string }

func (i invitation) ok() bool { return i.by != "" }

// invitationFor looks up, without changing anything, the invitation an
// identity signing in for the first time brings as a link's token: one
// open and unexpired. None, if the token is no such link.
func (n *network) invitationFor(ctx context.Context, token string) (invitation, error) {
	hash := linkHash(token)
	raw, found, err := n.srv.kv.Get(ctx, n.tenant, clusterNS, linkKey(hash))
	if err != nil {
		return invitation{}, err
	}
	var ld linkDoc
	if !found || json.Unmarshal(raw, &ld) != nil {
		return invitation{}, nil
	}
	if ld.Room == "" {
		return n.ownInvitation(ctx, ld.By, hash)
	}
	doc, found, err := n.roomRead(ctx, ld.Room, nil, []string{hash})
	if err != nil {
		return invitation{}, err
	}
	l, open := doc.Links[hash]
	if !found || !doc.live() || doc.Gen != ld.Gen || !open || !n.srv.now().Before(l.Expires) {
		return invitation{}, nil
	}
	return invitation{by: l.By, via: "room"}, nil
}

// redeemLink takes an invitation link's token for account, and returns
// its room and who invited them. By an open link, account is invited as
// if by whoever made it (used is true), and the link stays open for
// anyone else. Already in the room or invited, account is told so: a
// first sign-in takes its link (pause docs/0026), and `pause join`
// redeems it after. A link revoked, expired, or to a room since deleted
// is errBadLink; one account banned there, errBanned; one the room has no
// room for, errRoomFull.
func (n *network) redeemLink(ctx context.Context, token, account string) (doc roomDoc, by string, used bool, err error) {
	hash := linkHash(token)
	raw, found, err := n.srv.kv.Get(ctx, n.tenant, clusterNS, linkKey(hash))
	if err != nil {
		return roomDoc{}, "", false, err
	}
	var ld linkDoc
	if !found || json.Unmarshal(raw, &ld) != nil {
		return roomDoc{}, "", false, errBadLink
	}
	for range 2 {
		doc, found, err = n.roomRead(ctx, ld.Room, []string{account}, []string{hash})
		if err != nil {
			return roomDoc{}, "", false, err
		}
		l, open := doc.Links[hash]
		switch {
		case !found || !doc.live() || doc.Gen != ld.Gen:
			return roomDoc{}, "", false, errBadLink
		case doc.member(account):
			return doc, doc.Owner, false, nil
		case doc.invited(account):
			return doc, doc.Invited[account].By, false, nil
		case !open || !n.srv.now().Before(l.Expires):
			return roomDoc{}, "", false, errBadLink
		case doc.banned(account):
			return doc, "", false, errBanned
		case n.full(ctx, &doc):
			return doc, "", false, errRoomFull
		}
		if err := n.setRoomEntry(ctx, account, ld.Room, roleInvited); err != nil {
			return roomDoc{}, "", false, err
		}
		now := n.srv.now().UTC()
		if doc.hashed() {
			added, err := n.addPerson(ctx, doc, setInvited, account, roomInvite{By: l.By, At: now})
			switch {
			case errors.Is(err, errRoomGone):
				return roomDoc{}, "", false, errBadLink
			case err != nil:
				return doc, "", false, err
			case added:
				return doc, l.By, true, nil
			}
			// Invited meanwhile: by whom.
			vals, err := n.fields(ctx, doc, account, setInvited)
			if err != nil {
				return roomDoc{}, "", false, err
			}
			var inv roomInvite
			_ = json.Unmarshal(vals[0], &inv)
			return doc, inv.By, false, nil
		}
		doc, err = n.editSets(ctx, ld.Room, ld.Gen, func(d *roomDoc) error {
			used, by = false, ""
			switch l, open := d.Links[hash]; {
			case d.member(account):
				by = d.Owner
				return errUnchanged
			case d.invited(account):
				by = d.Invited[account].By
				return errUnchanged
			case !open:
				return errBadLink
			case d.banned(account):
				return errBanned
			case d.people() >= n.srv.cfg.limits.recordPeople:
				return errRoomFull
			default:
				d.Invited[account] = roomInvite{By: l.By, At: now}
				used, by = true, l.By
				return nil
			}
		})
		if errors.Is(err, errSetsMoved) {
			continue
		}
		if errors.Is(err, errRoomGone) {
			err = errBadLink
		}
		if err != nil {
			return roomDoc{}, "", false, err
		}
		return doc, by, used, nil
	}
	return roomDoc{}, "", false, errContention
}

// revokeLinks closes the open links to a room that by made, or, for its
// owner, all of them, and says how many it closed.
func (n *network) revokeLinks(ctx context.Context, folded, by string) (int, error) {
	var gone []string
	for range 2 {
		d, found, err := n.room(ctx, folded, by)
		if err != nil {
			return 0, err
		}
		if !found || !d.live() {
			return 0, errRoomGone
		}
		if d.hashed() {
			if !d.member(by) {
				return 0, errNotMember
			}
			err := n.scanSet(ctx, d, setLinks, func(h string, v json.RawMessage) {
				var l roomLink
				if json.Unmarshal(v, &l) == nil && (l.By == by || d.Owner == by) && !slices.Contains(gone, h) {
					gone = append(gone, h)
				}
			})
			if err != nil {
				return 0, err
			}
			for rest := gone; len(rest) > 0; {
				chunk := rest[:min(len(rest), kvstore.MaxBatchItems)]
				rest = rest[len(chunk):]
				if _, err := n.srv.kv.HDel(ctx, n.tenant, setsNS, setKey(d, setLinks), chunk...); err != nil {
					return 0, err
				}
			}
			break
		}
		_, err = n.editSets(ctx, folded, 0, func(d *roomDoc) error {
			gone = gone[:0]
			if !d.member(by) {
				return errNotMember
			}
			for h, l := range d.Links {
				if l.By == by || d.Owner == by {
					gone = append(gone, h)
					delete(d.Links, h)
				}
			}
			if len(gone) == 0 {
				return errUnchanged
			}
			return nil
		})
		if errors.Is(err, errSetsMoved) {
			gone = gone[:0]
			continue
		}
		if err != nil {
			return 0, err
		}
		break
	}
	for _, h := range gone {
		if err := n.srv.kv.Delete(ctx, n.tenant, clusterNS, linkKey(h)); err != nil {
			n.srv.log.Warn("irc: deleting a revoked link", zap.String("err", err.Error()))
		}
	}
	return len(gone), nil
}

// appendRoom appends an entry to a room's log, at its generation,
// delivers it here and tells the other nodes. The log at another
// generation, or gone, means the room was deleted: errRoomGone, once it
// is ended here.
func (n *network) appendRoom(ctx context.Context, doc roomDoc, typ string, v any) error {
	f := doc.Name
	data, _ := jsonMarshal(v)
	res, err := n.srv.appendLog(ctx, notebook.AppendReq{
		Ref: chanRef(n.tenant, chanID(f)), Type: typ, Data: data, ObjectKey: objectKey(),
		TTL: n.srv.cfg.historyTTL, IfGeneration: doc.Gen,
	})
	var gerr *notebook.GenerationError
	if errors.As(err, &gerr) {
		n.lostRoom(f, doc.Gen)
		return errRoomGone
	}
	if err != nil {
		return err
	}
	n.mu.Lock()
	ch := n.channels[f]
	n.mu.Unlock()
	if ch != nil {
		ch.offer(res.Generation, notebook.Entry{Seq: res.Seq, At: res.At, Type: typ, Data: data})
	}
	n.publishSaid(f, res, typ, data)
	return nil
}

// lostRoom acts on finding the room at generation gen gone, from this
// node's side: everyone here in it is taken out. A channel here at
// another generation is another room, and is left alone.
func (n *network) lostRoom(folded string, gen int64) {
	n.mu.Lock()
	ch := n.channels[folded]
	n.mu.Unlock()
	if ch == nil {
		return
	}
	ch.mu.Lock()
	if ch.room && ch.gen == gen && ch.next != 0 {
		ch.endLocked()
	}
	ch.mu.Unlock()
}

// ---- on this node

// roomJoin is what a JOIN of a room brings to the channel here: the
// generation of the room its record names.
type roomJoin struct {
	gen int64
}

// kickLocked takes a kick from a room's log, in order: everyone here
// hears it, and the account's connections here are taken out. A leave
// (the account kicking itself) is a PART, heard by those who knew it was
// here.
// addLocked takes an add from a group's log: its members here hear it as
// an INVITE (invite-notify), but from someone they've muted.
func (ch *channel) addLocked(e notebook.Entry) {
	var a addDoc
	if json.Unmarshal(e.Data, &a) != nil || a.Account == "" {
		return
	}
	for m := range ch.members {
		if !m.mutes(a.By) {
			m.sendFrom(a.By, "INVITE", a.Account, ch.name)
		}
	}
}

func (ch *channel) kickLocked(e notebook.Entry) {
	var k kickDoc
	if json.Unmarshal(e.Data, &k) != nil || k.Account == "" {
		return
	}
	leaving := k.By == k.Account
	var out []*client
	for m := range ch.members {
		switch {
		case m.account == k.Account:
			out = append(out, m)
			if leaving {
				m.sendFrom(k.Account, "PART", ch.name, k.Reason)
			} else {
				m.sendFrom(k.By, "KICK", ch.name, k.Account, k.Reason)
			}
		case !leaving:
			m.sendFrom(k.By, "KICK", ch.name, k.Account, k.Reason)
		case ch.shown[k.Account], ch.group:
			// In a group, everyone hears it: who is in it changed.
			m.sendFrom(k.Account, "PART", ch.name, k.Reason)
		}
	}
	delete(ch.shown, k.Account)
	for _, m := range out {
		ch.dropLocked(m, k.Reason)
	}
}

// modeLocked takes a mode change from a room's log, in order: the room
// here is public or private from now, and everyone here hears it, as
// MODE.
func (ch *channel) modeLocked(e notebook.Entry) {
	var md modeDoc
	if json.Unmarshal(e.Data, &md) != nil {
		return
	}
	params, ok := ch.modeParams(md)
	if !ok {
		return
	}
	switch md.Mode {
	case "+i":
		ch.private = true
	case "-i":
		ch.private = false
	}
	for m := range ch.members {
		m.sendFrom(md.By, "MODE", params...)
	}
}

// modeParams is a mode change as MODE says it; false for one this node
// doesn't know.
func (ch *channel) modeParams(md modeDoc) ([]string, bool) {
	params := []string{ch.name, md.Mode}
	switch md.Mode {
	case "+i", "-i":
	case "+b", "-b":
		if md.Target == "" {
			return nil, false
		}
		params = append(params, banMask(md.Target))
	default:
		return nil, false
	}
	return params, true
}

// banMask is how a ban on an account is written: its nick, from
// anywhere.
func banMask(account string) string { return account + "!*@*" }

// endLocked ends the room here: it was deleted, or found gone. Everyone
// here hears they were removed, and the sequencer stops.
func (ch *channel) endLocked() {
	const why = "This room was deleted"
	out := make([]*client, 0, len(ch.members))
	for m := range ch.members {
		out = append(out, m)
	}
	for _, m := range out {
		m.send(nil, m.host, "KICK", ch.name, m.account, why)
		ch.dropLocked(m, why)
	}
	ch.stopLocked()
}

// dropLocked takes c out of the channel for the room's sake, not at its
// own request: the other nodes hear its connection changed without a PART
// (the kick says it), and its reader finds out at its next command
// (client.joined).
func (ch *channel) dropLocked(c *client, why string) {
	if !ch.removeLocked(c) {
		return
	}
	ch.net.parted(c, ch.folded, why, true)
	ch.net.release(ch)
}
