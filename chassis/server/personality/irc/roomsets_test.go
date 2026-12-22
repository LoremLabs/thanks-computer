package irc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kvtools/valkeyrie/store"
	"go.uber.org/zap"
)

// probeStore is the KV store with what a node reads from it counted, and a
// step to run just before a hash write: to put a race where it can bite.
type probeStore struct {
	store.Store
	read   atomic.Int64 // bytes of values read
	before atomic.Pointer[func(op, key, field string)]
	lost   atomic.Pointer[string] // a key whose next AtomicPut is written, then fails
}

var errLostReply = errors.New("kv: the connection closed before the reply")

func (p *probeStore) AtomicPut(ctx context.Context, k string, v []byte, prev *store.KVPair, o *store.WriteOptions) (bool, *store.KVPair, error) {
	ok, kv, err := p.Store.AtomicPut(ctx, k, v, prev, o)
	if suffix := p.lost.Load(); suffix != nil && strings.HasSuffix(k, *suffix) && err == nil {
		p.lost.Store(nil)
		return false, nil, errLostReply
	}
	return ok, kv, err
}

func (p *probeStore) hs() hashStore { return p.Store.(hashStore) }

func (p *probeStore) hook(op, key, field string) {
	if f := p.before.Load(); f != nil {
		(*f)(op, key, field)
	}
}

func (p *probeStore) count(bs ...[]byte) {
	for _, b := range bs {
		p.read.Add(int64(len(b)))
	}
}

func (p *probeStore) Get(ctx context.Context, k string, o *store.ReadOptions) (*store.KVPair, error) {
	kv, err := p.Store.Get(ctx, k, o)
	if kv != nil {
		p.count(kv.Value)
	}
	return kv, err
}

func (p *probeStore) GetMulti(ctx context.Context, keys []string) ([]*store.KVPair, error) {
	kvs, err := p.Store.(interface {
		GetMulti(context.Context, []string) ([]*store.KVPair, error)
	}).GetMulti(ctx, keys)
	for _, kv := range kvs {
		if kv != nil {
			p.count(kv.Value)
		}
	}
	return kvs, err
}

func (p *probeStore) PutMulti(ctx context.Context, pairs []*store.KVPair, opts []*store.WriteOptions) error {
	return p.Store.(interface {
		PutMulti(context.Context, []*store.KVPair, []*store.WriteOptions) error
	}).PutMulti(ctx, pairs, opts)
}

func (p *probeStore) DeleteMulti(ctx context.Context, keys []string) error {
	return p.Store.(interface {
		DeleteMulti(context.Context, []string) error
	}).DeleteMulti(ctx, keys)
}

func (p *probeStore) HashRead(ctx context.Context, keys, fields, lens []string) ([][]byte, []int, error) {
	vals, ns, err := p.hs().HashRead(ctx, keys, fields, lens)
	p.count(vals...)
	return vals, ns, err
}

func (p *probeStore) HashAdd(ctx context.Context, key, field string, value []byte, max int, counted []string) (int, error) {
	p.hook("add", key, field)
	return p.hs().HashAdd(ctx, key, field, value, max, counted)
}

func (p *probeStore) HashMove(ctx context.Context, from, fromField, to, toField string, value []byte) (bool, error) {
	p.hook("move", to, toField)
	return p.hs().HashMove(ctx, from, fromField, to, toField, value)
}

func (p *probeStore) HashSet(ctx context.Context, key string, fields []string, values [][]byte) error {
	return p.hs().HashSet(ctx, key, fields, values)
}

func (p *probeStore) HashDel(ctx context.Context, key string, fields []string) (int, error) {
	return p.hs().HashDel(ctx, key, fields)
}

func (p *probeStore) HashScan(ctx context.Context, key, cursor string, limit int) ([]string, [][]byte, string, error) {
	fields, vals, next, err := p.hs().HashScan(ctx, key, cursor, limit)
	p.count(vals...)
	return fields, vals, next, err
}

func (p *probeStore) HashDrop(ctx context.Context, keys []string) error {
	return p.hs().HashDrop(ctx, keys)
}

// newProbeHarness is newHarness whose node reaches the KV through a
// probeStore, on version-3 rooms.
func newProbeHarness(t *testing.T, tune func(*settings)) (*harness, *probeStore) {
	t.Helper()
	var p *probeStore
	h := newHarnessWith(t, func(s *settings) {
		s.roomSets = true
		if tune != nil {
			tune(s)
		}
	}, func(s store.Store) store.Store {
		p = &probeStore{Store: s}
		return p
	})
	h.setRules(roomRules)
	return h, p
}

// signedIn is a connection signed in as nick.
func signedIn(h *harness, srv *server, nick string) *testClient {
	h.t.Helper()
	c := h.dialTo(srv, nick)
	c.signIn(nick, h.token(nick, "chat-app"))
	return c
}

// nodeWith is another node on the harness's KV, without a relay, its
// settings tuned: what one node writes to a room, the other reads.
func nodeWith(h *harness, name string, tune func(*settings)) *server {
	cfg := h.cfg
	tune(&cfg)
	return newServer(h.zlog.With(zap.String("node", name)), cfg, h.env, h.verify)
}

// rawRoom is a room's record as stored.
func rawRoom(h *harness, folded string) map[string]any {
	h.t.Helper()
	raw, found, err := h.env.KV.Get(context.Background(), "t1", clusterNS, roomKey(folded))
	if err != nil || !found {
		h.t.Fatalf("the record of %s: found %v, %v", folded, found, err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		h.t.Fatal(err)
	}
	return m
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestBigRoomJoinReadsLittle — a member's JOIN of a room of 10,000 reads
// the room and their own entries, not everyone's: what a version-2
// record, which holds them all, can't do.
func TestBigRoomJoinReadsLittle(t *testing.T) {
	h, p := newProbeHarness(t, nil)
	alice := signedIn(h, h.srv, "alice")
	room := alice.makeRoom("#big", "public")
	d := roomOf(h, h.srv, room)
	if !d.hashed() {
		t.Fatalf("a new room's record: %+v", rawRoom(h, room))
	}
	now := time.Now().UTC()
	fill := map[string]json.RawMessage{}
	for i := range 9997 {
		fill[fmt.Sprintf("member%05d", i)], _ = json.Marshal(roomMember{Since: 1, At: now})
	}
	fill["bob"], _ = json.Marshal(roomMember{Since: 1, At: now})
	if err := h.srv.kv.HSet(context.Background(), "t1", setsNS, setKey(d, setMembers), fill); err != nil {
		t.Fatal(err)
	}
	if got := roomOf(h, h.srv, room); got.memberCount() != 9999 {
		t.Fatalf("members: %d", got.memberCount())
	}

	bob := signedIn(h, h.srv, "bob")
	before := p.read.Load()
	bob.join(room)
	if read := p.read.Load() - before; read > 2048 {
		t.Fatalf("a member's JOIN read %d bytes", read)
	}

	// Someone new joins it too, the last under the cap, and LIST counts
	// them all; past the cap, nobody.
	carol := signedIn(h, h.srv, "carol")
	before = p.read.Load()
	carol.join(room)
	if read := p.read.Load() - before; read > 8192 { // and their index of rooms
		t.Fatalf("a new member's JOIN read %d bytes", read)
	}
	alice.send("LIST")
	alice.expect(" 322 alice " + room + " 10000 ")

	// A read of many accounts and links fits the KV's batches.
	var many, links []string
	for i := range 130 {
		many = append(many, fmt.Sprintf("member%05d", i))
		links = append(links, fmt.Sprintf("%064x", i))
	}
	if d, _, err := h.srv.network("t1").roomRead(context.Background(), room, many, links); err != nil || !d.member("member00129") {
		t.Fatalf("a read of 130 and 130 links: %v", err)
	}
	dave := signedIn(h, h.srv, "dave")
	dave.send("JOIN " + room)
	dave.expect(" 471 dave " + room)
}

// TestRoomJoinBurst — many joining one room at once all get in: each
// writes its own entry, not the one record.
func TestRoomJoinBurst(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.roomSets = true })
	h.setRules(roomRules)
	alice := signedIn(h, h.srv, "alice")
	room := alice.makeRoom("#busy", "public")
	const n = 40
	cs := make([]*testClient, n)
	for i := range cs {
		cs[i] = signedIn(h, h.srv, fmt.Sprintf("p%02d", i))
	}
	var wg sync.WaitGroup
	for _, c := range cs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.send("JOIN " + room)
		}()
	}
	wg.Wait()
	for _, c := range cs {
		c.expect(" 366 ")
	}
	if got := roomOf(h, h.srv, room); got.memberCount() != n+1 {
		t.Fatalf("members: %d", got.memberCount())
	}
}

// TestRoomConverted — a version-2 record a converting node reads becomes
// version 3 with everyone in it as they were; then a node that converts
// nothing serves it as well as one that does.
func TestRoomConverted(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.roomSets = false })
	h.setRules(roomRules)
	newer := nodeWith(h, "newer", func(s *settings) { s.roomSets = true })
	alice, bob, carol, dave := signedIn(h, h.srv, "alice"), signedIn(h, h.srv, "bob"),
		signedIn(h, h.srv, "carol"), signedIn(h, h.srv, "dave")
	room := alice.makeRoom("#club", "private")
	alice.join(room)
	alice.send("INVITE bob " + room)
	bob.expect("INVITE bob " + room)
	bob.join(room)
	alice.expect("bob!bob@user/bob JOIN " + room)
	alice.send("INVITE carol " + room)
	carol.expect("INVITE carol " + room)
	alice.send("MODE " + room + " +b dave")
	alice.expect("MODE " + room + " +b dave!*@*")
	alice.linkOf(room, h.srv.now)
	v2 := roomOf(h, h.srv, room)
	if v2.hashed() || rawRoom(h, room)["members"] == nil {
		t.Fatalf("not a version-2 record: %+v", rawRoom(h, room))
	}

	ctx := context.Background()
	if _, _, err := newer.network("t1").room(ctx, room, "bob"); err != nil {
		t.Fatal(err)
	}
	raw := rawRoom(h, room)
	if raw["v"] != float64(roomSetsV) || raw["sets"] == "" || raw["members"] != nil || raw["banned"] != nil {
		t.Fatalf("converted: %+v", raw)
	}
	v3 := roomOf(h, h.srv, room)
	if !v3.hashed() || v3.Owner != "alice" || v3.Gen != v2.Gen || v3.Mode != modePrivate ||
		fmt.Sprint(v3.Members) != fmt.Sprint(v2.Members) || fmt.Sprint(v3.Invited) != fmt.Sprint(v2.Invited) ||
		fmt.Sprint(v3.Banned) != fmt.Sprint(v2.Banned) || len(v3.Links) != 1 || fmt.Sprint(v3.Links) != fmt.Sprint(v2.Links) {
		t.Fatalf("before %+v\nafter %+v", v2, v3)
	}
	if logged := h.logs.FilterMessage("irc: a room's sets moved to hashes").Len(); logged != 1 {
		t.Fatalf("conversions logged: %d", logged)
	}

	// The node that converts nothing serves it: carol comes in by her
	// invitation, dave is still banned, someone uninvited isn't let in,
	// and a kick takes bob out.
	carol.join(room)
	alice.expect("carol!carol@user/carol JOIN " + room)
	dave.send("JOIN " + room)
	dave.expect(" 474 dave " + room)
	erin := signedIn(h, h.srv, "erin")
	erin.send("JOIN " + room)
	erin.expect(" 473 erin " + room)
	alice.send("KICK " + room + " bob")
	bob.expect("KICK " + room + " bob")

	// And so does the one that converts.
	alice2 := signedIn(h, newer, "alice")
	alice2.join(room)
	alice2.send("INVITE erin " + room)
	alice2.expect(" 341 alice erin :" + room)
	erin2 := signedIn(h, newer, "erin")
	erin2.join(room)

	got := roomOf(h, h.srv, room)
	if m := keys(got.Members); strings.Join(m, " ") != "alice carol erin" || len(got.Invited) != 0 || !got.banned("dave") {
		t.Fatalf("members %v, invited %v, banned %v", m, keys(got.Invited), keys(got.Banned))
	}
	if !rawRoomIsHead(h, room) {
		t.Fatalf("a version-3 record took sets back: %+v", rawRoom(h, room))
	}
}

func rawRoomIsHead(h *harness, room string) bool {
	raw := rawRoom(h, room)
	return raw["members"] == nil && raw["invited"] == nil && raw["banned"] == nil && raw["links"] == nil
}

// TestRoomConversionRaces — nodes converting a room at once, while a node
// that converts nothing takes people out of it, leave its hashes saying
// exactly what the winning record said: nobody taken out comes back.
func TestRoomConversionRaces(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.roomSets = false })
	h.setRules(roomRules)
	ctx := context.Background()
	older := h.srv.network("t1")
	var newer []*network
	for i := range 4 {
		newer = append(newer, nodeWith(h, fmt.Sprintf("newer%d", i), func(s *settings) { s.roomSets = true }).network("t1"))
	}
	alice := signedIn(h, h.srv, "alice")
	for round := range 8 {
		room := alice.makeRoom(fmt.Sprintf("#race%d", round), "public")
		d := roomOf(h, h.srv, room)
		var everyone []string
		for i := range 12 {
			a := fmt.Sprintf("p%02d", i)
			everyone = append(everyone, a)
			if err := older.enter(ctx, room, a, d.Gen); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		for _, nw := range newer {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, _, err := nw.head(ctx, room); err != nil && !errors.Is(err, errContention) {
					t.Error(err)
				}
			}()
		}
		out := everyone[:6]
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, a := range out {
				if err := older.removeMember(ctx, room, a, "alice", ""); err != nil {
					t.Error(err)
				}
			}
		}()
		wg.Wait()
		if _, _, err := newer[0].head(ctx, room); err != nil { // converted, at the latest now
			t.Fatal(err)
		}
		got := roomOf(h, h.srv, room)
		if !got.hashed() {
			t.Fatalf("round %d: not converted", round)
		}
		if m := strings.Join(keys(got.Members), " "); m != "alice "+strings.Join(everyone[6:], " ") {
			t.Fatalf("round %d: members %s", round, m)
		}
	}
}

// TestRoomRacesTakeItBack — a join or an invitation that races a ban, or
// the room's deletion, is taken back: whatever the order, a banned account
// isn't in the room, and a deleted room's sets gain nobody.
func TestRoomRacesTakeItBack(t *testing.T) {
	h, p := newProbeHarness(t, nil)
	ctx := context.Background()
	n := h.srv.network("t1")
	alice := signedIn(h, h.srv, "alice")
	room := alice.makeRoom("#guarded", "public")
	d := roomOf(h, h.srv, room)
	members := setKey(d, setMembers)

	// Banned between the join's look and its write.
	race := func(op, key, field string) {
		if op == "add" && strings.HasSuffix(key, members) && field == "mallory" {
			p.before.Store(nil)
			if err := n.ban(ctx, room, "mallory", "alice", d.Gen); err != nil {
				t.Error(err)
			}
		}
	}
	p.before.Store(&race)
	if err := n.enter(ctx, room, "mallory", d.Gen); !errors.Is(err, errBanned) {
		t.Fatalf("a join raced by a ban: %v", err)
	}
	if got := roomOf(h, h.srv, room); got.member("mallory") || !got.banned("mallory") {
		t.Fatalf("after: members %v, banned %v", keys(got.Members), keys(got.Banned))
	}

	// A ban whose removal didn't happen is finished by banning again.
	now := time.Now().UTC()
	stale, _ := json.Marshal(roomMember{Since: 1, At: now})
	if err := h.srv.kv.HSet(ctx, "t1", setsNS, members, map[string]json.RawMessage{"mallory": stale}); err != nil {
		t.Fatal(err)
	}
	if err := n.ban(ctx, room, "mallory", "alice", d.Gen); err != nil {
		t.Fatal(err)
	}
	if got := roomOf(h, h.srv, room); got.member("mallory") {
		t.Fatal("banned again, still a member")
	}

	// An invitation the same.
	invited := setKey(d, setInvited)
	race = func(op, key, field string) {
		if op == "add" && strings.HasSuffix(key, invited) && field == "trudy" {
			p.before.Store(nil)
			if err := n.ban(ctx, room, "trudy", "alice", d.Gen); err != nil {
				t.Error(err)
			}
		}
	}
	p.before.Store(&race)
	if err := n.invite(ctx, room, "trudy", "alice", d.Gen); !errors.Is(err, errBanned) {
		t.Fatalf("an invitation raced by a ban: %v", err)
	}
	if got := roomOf(h, h.srv, room); got.invited("trudy") {
		t.Fatal("the invitation stayed")
	}

	// A link made as the room is deleted is taken back.
	links := setKey(d, setLinks)
	race = func(op, key, field string) {
		if op == "add" && strings.HasSuffix(key, links) {
			p.before.Store(nil)
			if _, err := n.deleteRoom(ctx, room, "alice"); err != nil {
				t.Error(err)
			}
		}
	}
	p.before.Store(&race)
	if _, _, err := n.makeLink(ctx, room, "alice", d.Gen); !errors.Is(err, errRoomGone) {
		t.Fatalf("a link raced by the room's deletion: %v", err)
	}
	if _, lens, err := h.srv.kv.HRead(ctx, "t1", setsNS, nil, []string{links}); err != nil || lens[0] != 0 {
		t.Fatalf("the deleted room's links: %v %v", lens, err)
	}
	room = alice.makeRoom("#guarded", "public")
	d = roomOf(h, h.srv, room)
	members, invited = setKey(d, setMembers), setKey(d, setInvited)

	// Deleted between the join's look and its write.
	race = func(op, key, field string) {
		if op == "add" && strings.HasSuffix(key, members) && field == "late" {
			p.before.Store(nil)
			if _, err := n.deleteRoom(ctx, room, "alice"); err != nil {
				t.Error(err)
			}
		}
	}
	p.before.Store(&race)
	if err := n.enter(ctx, room, "late", d.Gen); !errors.Is(err, errRoomGone) {
		t.Fatalf("a join raced by the room's deletion: %v", err)
	}
	vals, lens, err := h.srv.kv.HRead(ctx, "t1", setsNS, nil, []string{members, invited, setKey(d, setBans)})
	if err != nil || len(vals) != 0 || lens[0]+lens[1]+lens[2] != 0 {
		t.Fatalf("the deleted room's sets: %v %v", lens, err)
	}
}

// TestRoomRemadeStartsEmpty — a room deleted and made again under its name
// has nobody from before: its sets are new, and the old ones are gone.
func TestRoomRemadeStartsEmpty(t *testing.T) {
	h, _ := newProbeHarness(t, nil)
	alice, bob, oper := signedIn(h, h.srv, "alice"), signedIn(h, h.srv, "bob"), signedIn(h, h.srv, "oper")
	room := alice.makeRoom("#again", "public")
	bob.join(room)
	old := roomOf(h, h.srv, room)
	oper.send("ROOM DELETE " + room)
	oper.expect("ROOM DELETED " + room)
	alice.makeRoom("#again", "private")
	now := roomOf(h, h.srv, room)
	if now.Sets == old.Sets || strings.Join(keys(now.Members), " ") != "alice" {
		t.Fatalf("remade: sets %q (was %q), members %v", now.Sets, old.Sets, keys(now.Members))
	}
	_, lens, err := h.srv.kv.HRead(context.Background(), "t1", setsNS, nil, []string{setKey(old, setMembers)})
	if err != nil || lens[0] != 0 {
		t.Fatalf("the old members: %v %v", lens, err)
	}
	bob.send("JOIN " + room)
	bob.expect(" 473 bob " + room)
}

// TestRoomHeadWriteLost — a room's record written whose reply is lost may be
// there: its sets are kept, so the room, made or converted, has everyone.
func TestRoomHeadWriteLost(t *testing.T) {
	h, p := newProbeHarness(t, nil)
	ctx := context.Background()
	alice := signedIn(h, h.srv, "alice")
	key := roomKey("#lost")
	p.lost.Store(&key)
	alice.send("ROOM CREATE #lost public")
	alice.expect("FAIL ROOM")
	if d := roomOf(h, h.srv, "#lost"); !d.hashed() || !d.member("alice") {
		t.Fatalf("made: %+v", d)
	}
	alice.join("#lost")

	now := time.Now().UTC()
	old := roomDoc{V: 2, Name: "#old", Owner: "alice", Created: now, Gen: 1, Mode: modePrivate,
		Members: map[string]roomMember{"alice": {Since: 1, At: now}, "bob": {Since: 1, At: now}}}
	raw, _ := json.Marshal(old)
	if err := h.env.KV.Set(ctx, "t1", clusterNS, roomKey("#old"), raw, 0); err != nil {
		t.Fatal(err)
	}
	key = roomKey("#old")
	p.lost.Store(&key)
	if _, _, err := h.srv.network("t1").head(ctx, "#old"); !errors.Is(err, errLostReply) {
		t.Fatalf("converting: %v", err)
	}
	if d := roomOf(h, h.srv, "#old"); !d.hashed() || strings.Join(keys(d.Members), " ") != "alice bob" {
		t.Fatalf("converted: %+v", d)
	}

}

// TestExpiredLinksDontFillARoom — links count among a room's people while
// open; expired, they are dropped before a join is refused as full.
func TestExpiredLinksDontFillARoom(t *testing.T) {
	var skew atomic.Int64
	h, _ := newProbeHarness(t, func(s *settings) { s.limits.people = 3 })
	h.srv.now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	alice, bob, carol := signedIn(h, h.srv, "alice"), signedIn(h, h.srv, "bob"), signedIn(h, h.srv, "carol")
	room := alice.makeRoom("#small", "public")
	alice.linkOf(room, h.srv.now)
	alice.linkOf(room, h.srv.now)
	bob.send("JOIN " + room)
	bob.expect(" 471 bob " + room)
	skew.Store(int64(linkTTL + time.Minute))
	bob.join(room)
	if d := roomOf(h, h.srv, room); d.memberCount() != 2 || len(d.Links) != 0 {
		t.Fatalf("members %v, links %d", keys(d.Members), len(d.Links))
	}
	carol.join(room)
	bob.send("JOIN #lobby")
	bob.expect(" 366 ")
}
