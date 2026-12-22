package irc

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	kvstore "github.com/loremlabs/thanks-computer/chassis/kv"
)

// roomLines sends line and returns the lines with want in them, read
// until one with end.
func (c *testClient) roomLines(line, want, end string) []string {
	c.t.Helper()
	c.send(line)
	var got []string
	for {
		l := c.line()
		if strings.Contains(l, end) {
			return got
		}
		if strings.Contains(l, want) {
			got = append(got, l)
		}
	}
}

// TestRoomFailsafes: the server's own caps on rooms, lowered here, refuse
// at their edges. They are failsafes; a network's policy, below them, is
// its stack's.
func TestRoomFailsafes(t *testing.T) {
	h := newHarness(t, func(s *settings) {
		s.limits = limits{rooms: 3, people: 3, recordPeople: 3, links: 2, bans: 2, invited: 2, directory: 1000}
	})
	h.setRules(roomRules)
	alice, bob, carol, dave, erin := h.dial("alice"), h.dial("bob"), h.dial("carol"), h.dial("dave"), h.dial("erin")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	carol.signIn("carol", h.token("c", "chat-app"))
	dave.signIn("dave", h.token("d", "chat-app"))
	erin.signIn("erin", h.token("e", "chat-app"))
	if h.cfg.limits.channels() != 4 {
		t.Fatalf("CHANLIMIT %d", h.cfg.limits.channels())
	}

	// An account owns or is in at most 3 rooms: a 4th it can't make, or
	// join.
	pub := alice.makeRoom("#pub", "public")
	two := alice.makeRoom("#two", "private")
	alice.makeRoom("#three", "private")
	alice.send("ROOM CREATE #four public")
	alice.expect("FAIL ROOM TOO_MANY_ROOMS CREATE")
	var d [3]string
	for i := range d {
		d[i] = dave.makeRoom(fmt.Sprintf("#d%d", i), "private")
	}
	dave.send("JOIN " + pub)
	dave.expect(" 405 dave " + pub)

	// A room holds at most 3 bans.
	alice.join(two)
	alice.send("MODE "+two+" +b x1", "MODE "+two+" +b x2", "MODE "+two+" +b x3")
	alice.expect(" 478 alice " + two + " b :")
	if r := roomOf(h, h.srv, two); len(r.Banned) != 2 {
		t.Fatalf("bans: %v", r.Banned)
	}
	alice.send("MODE "+two+" -b x1", "MODE "+two+" +b x3")
	alice.expect("MODE " + two + " +b x3")
	if r := roomOf(h, h.srv, two); len(r.Banned) != 2 || !r.banned("x3") || r.banned("x1") {
		t.Fatalf("bans: %v", r.Banned)
	}

	// A room holds at most 3 people, counting invitations and open links;
	// one invited may still come in.
	alice.join(pub)
	alice.send("INVITE bob "+pub, "INVITE carol "+pub)
	alice.expect(" 341 alice bob ")
	alice.expect(" 341 alice carol ")
	erin.send("JOIN " + pub)
	erin.expect(" 471 erin " + pub)
	alice.send("INVITE erin " + pub)
	alice.expect("FAIL INVITE ROOM_FULL " + pub)
	alice.send("ROOM LINK " + pub)
	alice.expect("FAIL ROOM ROOM_FULL LINK " + pub)
	bob.join(pub)

	// An account's index keeps its 2 newest invitations; an older one
	// still lets it in.
	for _, r := range d {
		dave.join(r)
		dave.send("INVITE erin " + r)
		dave.expect(" 341 dave erin ")
	}
	got := erin.roomLines("ROOM LIST", " ROOM LIST ", "ROOM LISTEND")
	if len(got) != 2 || !strings.Contains(got[0], d[1]+" invited dave") || !strings.Contains(got[1], d[2]+" invited dave") {
		t.Fatalf("erin's rooms: %q", got)
	}
	erin.join(d[0])
}

// TestManyRooms: more rooms than the KV reads at once are all read, for
// ROOM LIST, LIST, and the counts a stack is told.
func TestManyRooms(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.sendQ = 2048 })
	h.setRules(roomRules)
	const rooms, public = 450, 250
	ctx := context.Background()
	now := time.Now().UTC()
	index := roomsDoc{Rooms: map[string]roomEntry{}}
	dir := directoryDoc{Rooms: map[string]time.Time{}}
	var writes []kvstore.Write
	put := func(key string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		writes = append(writes, kvstore.Write{Namespace: clusterNS, Key: key, Value: raw})
	}
	for i := range rooms {
		f := fmt.Sprintf("#r%03d", i)
		mode := modePrivate
		if i < public {
			mode, dir.Rooms[f] = modePublic, now
		}
		put(roomKey(f), roomDoc{V: 2, Name: f, Owner: "zed", Created: now, Gen: 1, Mode: mode,
			Members: map[string]roomMember{"zed": {Since: 1, At: now}, "alice": {Since: 1, At: now}}})
		index.Rooms[f] = roomEntry{R: "member", At: now}
	}
	put(roomsKey("alice"), index)
	put(directoryKey, dir)
	for start := 0; start < len(writes); start += kvstore.MaxBatchItems {
		if err := h.env.KV.SetMany(ctx, "t1", writes[start:min(start+kvstore.MaxBatchItems, len(writes))]); err != nil {
			t.Fatal(err)
		}
	}

	alice := h.dial("alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	if got := alice.roomLines("ROOM LIST", " ROOM LIST ", "ROOM LISTEND"); len(got) != rooms {
		t.Fatalf("ROOM LIST: %d rooms", len(got))
	}
	if got := alice.roomLines("LIST", " 322 ", " 323 "); len(got) != public {
		t.Fatalf("LIST: %d rooms", len(got))
	}
	alice.makeRoom("#new", "public")
	if runs := h.eventsWith("ROOM"); len(runs) != 1 || runs[0]["rooms"] != float64(rooms) {
		t.Fatalf("CREATE's runs: %v", runs)
	}
}
