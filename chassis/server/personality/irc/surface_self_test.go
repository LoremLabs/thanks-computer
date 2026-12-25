package irc

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/surface"
)

// selfRules are surfaceRules, and an account may share a screen with
// itself.
func selfRules(facts map[string]any) (map[string]any, error) {
	if facts["cmd"] == "SURFACE" && facts["self"] == true {
		return map[string]any{"action": "allow"}, nil
	}
	return surfaceRules(facts)
}

// withSelf gives s a hub of shares on a node that lets an account share
// with itself.
func withSelf(h *harness, s *server) *surface.Hub {
	hub := surface.New(h.env.KV, "node", surface.Limits{Self: true}, nil)
	h.t.Cleanup(hub.Close)
	s.surf = hub
	hub.SetGrants(surfaceGrants{s})
	return hub
}

const (
	selfID  = "0123456789abcdef-fedcba9876543210"
	selfID2 = "1111111111111111-2222222222222222"
)

// TestSurfaceSelf — an account shares a screen with itself: its other
// connections are told, and may watch it; nobody else is told, or can ask
// for it by any name. What a ticket grants is the account's own and
// nothing of a room's.
func TestSurfaceSelf(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.surfaceRecheck = 50 * time.Millisecond })
	h.setRules(selfRules)
	desk, laptop, bob := h.dialTo(h.srv, "desk"), h.dialTo(h.srv, "laptop"), h.dialTo(h.srv, "bob")
	desk.signIn("alice", h.token("a", "chat-app"))
	laptop.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	hub := withSelf(h, h.srv)
	grants := hub.Grants()
	ctx := context.Background()

	for ask, want := range map[string]string{
		"SHARE @":              "FAIL SURFACE INVALID_PARAMS SHARE",
		"SHARE @ desk":         "FAIL SURFACE INVALID_PARAMS SHARE",
		"SHARE @ " + "0123":    "FAIL SURFACE INVALID_PARAMS SHARE",
		"WATCH @":              "FAIL SURFACE INVALID_PARAMS WATCH",
		"WATCH @ " + selfID:    "FAIL SURFACE NOT_SHARING WATCH @ " + selfID,
		"WATCH @" + selfID:     "FAIL SURFACE NO_SUCH_ROOM WATCH",
		"SHARE @" + selfID:     "FAIL SURFACE NO_SUCH_ROOM SHARE",
		"SHARE #" + selfID[:8]: "FAIL SURFACE NO_SUCH_ROOM SHARE",
	} {
		desk.send("SURFACE " + ask)
		desk.expect(want, "TICKET")
	}
	desk.send("SURFACE LIST @")
	desk.expect("SURFACE END @", "SHARING")

	// The rules are asked, with self set and no room.
	token := desk.ticket("SHARE @ "+selfID, "@ share "+selfID)
	ev := h.eventsWith("SURFACE")
	last := ev[len(ev)-1]
	if last["verb"] != "share" || last["self"] != true || last["room"] != false || last["account"] != "alice" {
		t.Fatalf("the rules were asked %v", last)
	}
	if _, has := last["private"]; has {
		t.Fatalf("the rules were told of a room's privacy: %v", last)
	}
	g, err := grants.Redeem(ctx, "t1", token)
	if err != nil || g.Room != "@"+selfID || g.Account != "alice" || g.Verb != surface.VerbShare || g.Gen != 0 {
		t.Fatalf("the ticket granted %+v, %v", g, err)
	}
	if _, err := grants.Redeem(ctx, "t1", token); err == nil {
		t.Fatal("the ticket was spent twice")
	}
	pub, err := hub.Share(ctx, g)
	if err != nil {
		t.Fatal(err)
	}
	// Both of the account's connections are told, and nobody else.
	desk.expect("SURFACE SHARING @ " + selfID)
	laptop.expect("SURFACE SHARING @ " + selfID)
	bob.quiet()

	// Its other connection may watch it. Nothing ends that grant for
	// want of a room: the recheck that would have run several times by
	// now leaves it alone.
	wt := laptop.ticket("WATCH @ "+selfID, "@ watch "+selfID)
	wg, err := grants.Redeem(ctx, "t1", wt)
	if err != nil || wg.Room != "@"+selfID || wg.Account != "alice" || wg.Of != "alice" || wg.Verb != surface.VerbWatch {
		t.Fatalf("the ticket to watch granted %+v, %v", wg, err)
	}
	gone := make(chan string, 1)
	stop, err := grants.Watch(ctx, wg, func(reason string) { gone <- reason })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	select {
	case why := <-gone:
		t.Fatalf("the grant ended: %s", why)
	case <-time.After(300 * time.Millisecond):
	}

	// Someone else can't: the same id names nothing of theirs, and a
	// room's commands don't reach it.
	bob.send("SURFACE WATCH @ " + selfID)
	bob.expect("FAIL SURFACE NOT_SHARING WATCH @ "+selfID, "TICKET")
	bob.send("SURFACE WATCH @" + selfID + " alice")
	bob.expect("FAIL SURFACE NO_SUCH_ROOM WATCH", "TICKET")
	bob.send("SURFACE LIST @")
	bob.expect("SURFACE END @", "SHARING")
	// A grant made up for another account to watch it is no grant.
	if ok, err := (surfaceGrants{h.srv}).member(ctx, surface.Grant{Tenant: "t1", Room: "@" + selfID, Account: "bob", Verb: surface.VerbWatch, Of: "alice"}); ok || err != nil {
		t.Fatalf("another account watching it: %v, %v", ok, err)
	}

	// The list says what is shared now, to someone who has just come.
	listed := func(c *testClient, want ...string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			c.send("SURFACE LIST @")
			var got []string
			for {
				l := c.expect(" SURFACE ")
				if len(l) >= len("SURFACE END @") && l[len(l)-len("SURFACE END @"):] == "SURFACE END @" {
					break
				}
				f := fields(l)
				got = append(got, f[len(f)-1])
			}
			if equal(got, want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the list is %v, want %v", c.name, got, want)
			}
			time.Sleep(20 * time.Millisecond) // the record is written after the telling
		}
	}
	listed(laptop, selfID)

	// A second screen of the same account's, beside the first.
	g2 := surface.Grant{Tenant: "t1", Room: "@" + selfID2, Account: "alice", Verb: surface.VerbShare}
	pub2, err := hub.Share(ctx, g2)
	if err != nil {
		t.Fatal(err)
	}
	laptop.expect("SURFACE SHARING @ " + selfID2)
	desk.expect("SURFACE SHARING @ " + selfID2)
	listed(laptop, selfID, selfID2)

	_ = pub.Close()
	desk.expect("SURFACE STOPPED @ " + selfID)
	laptop.expect("SURFACE STOPPED @ " + selfID)
	bob.quiet()
	listed(laptop, selfID2)
	_ = pub2.Close()
	laptop.expect("SURFACE STOPPED @ " + selfID2)
	listed(laptop)
}

func fields(l string) []string {
	var out []string
	cur := ""
	for _, r := range l {
		if r == ' ' {
			if cur != "" {
				out = append(out, cur)
			}
			cur = ""
			continue
		}
		cur += string(r)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestSurfaceSelfOff — on a node that doesn't say so, and under rules
// that don't allow it, nothing of it is granted; and a room's share is as
// it was.
func TestSurfaceSelfOff(t *testing.T) {
	h := newHarness(t, nil)
	alice, _, _, room := club(h, h.srv) // surfaceRules: private rooms only
	hub := withSurface(h, h.srv)        // a hub with Self off

	for _, ask := range []string{"SHARE @ " + selfID, "WATCH @ " + selfID, "LIST @", "CARD @ " + selfID + " " + cardFor + " c2FpZA"} {
		alice.send("SURFACE " + ask)
		alice.expect("FAIL SURFACE UNAVAILABLE", "TICKET")
	}
	// A ticket it never gave grants nothing either.
	if ok, _ := (surfaceGrants{h.srv}).member(context.Background(), surface.Grant{Tenant: "t1", Room: "@" + selfID, Account: "alice", Verb: surface.VerbShare}); ok {
		t.Fatal("an account's own share is granted on a node that doesn't allow it")
	}
	alice.ticket("SHARE "+room, room+" share alice")

	// The node allows it, and the rules, written for rooms, do not.
	hub.Close()
	withSelf(h, h.srv)
	alice.send("SURFACE SHARE @ " + selfID)
	alice.expect("FAIL SURFACE NOT_ALLOWED SHARE @ :You can't share a screen with your own account here: private rooms only", "TICKET")
	alice.ticket("SHARE "+room, room+" share alice")
}

// TestSurfaceSelfAcrossNodes — the account's connections on another node
// than the share's are told too, by the relay, and may watch it; with
// that frame lost, the list still has it.
func TestSurfaceSelfAcrossNodes(t *testing.T) {
	h := newHarness(t, func(s *settings) {
		clusterSettings(s)
		s.surfaceRecheck = time.Hour
	})
	h.env.KVShared, h.env.NotebookShared = true, true
	h.hub = newHub()
	h.setRules(selfRules)
	a, b := h.addNode("node-a"), h.addNode("node-b")
	desk, laptop, bob := h.dialTo(a, "desk"), h.dialTo(b, "laptop"), h.dialTo(b, "bob")
	desk.signIn("alice", h.token("a", "chat-app"))
	laptop.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	hub := withSelf(h, a)
	hubB := withSelf(h, b)
	ctx := context.Background()
	grant := surface.Grant{Tenant: "t1", Room: "@" + selfID, Account: "alice", Verb: surface.VerbShare}

	pub, err := hub.Share(ctx, grant)
	if err != nil {
		t.Fatal(err)
	}
	desk.expect("SURFACE SHARING @ " + selfID)
	laptop.expect("SURFACE SHARING @ " + selfID)
	bob.quiet()
	// Asked on the other node, the ticket is given there and is good there.
	wt := laptop.ticket("WATCH @ "+selfID, "@ watch "+selfID)
	if wg, err := hubB.Grants().Redeem(ctx, "t1", wt); err != nil || wg.Of != "alice" || wg.Room != "@"+selfID {
		t.Fatalf("the ticket on the other node granted %+v, %v", wg, err)
	}
	// A card is told on the other node too, by the relay.
	desk.send("SURFACE CARD @ " + selfID + " " + cardFor + " c2FpZA")
	desk.expect("SURFACE CARD @ " + selfID + " " + cardFor + " c2FpZA")
	laptop.expect("SURFACE CARD @ " + selfID + " " + cardFor + " c2FpZA")
	bob.quiet()
	_ = pub.Close()
	laptop.expect("SURFACE STOPPED @ " + selfID)
	bob.quiet()

	h.hub.setRule(func(from, to string, fr frame) hubVerdict {
		if fr.Kind == frameSurface {
			return drop
		}
		return pass
	})
	if pub, err = hub.Share(ctx, grant); err != nil {
		t.Fatal(err)
	}
	desk.expect("SURFACE SHARING @ " + selfID)
	laptop.quiet()
	deadline := time.Now().Add(3 * time.Second)
	for {
		laptop.send("SURFACE LIST @")
		l := laptop.expect(" SURFACE ")
		if f := fields(l); f[len(f)-1] == selfID {
			laptop.expect("SURFACE END @")
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the list on the other node never had it: %q", l)
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = pub.Close()
}

// cardFor is a machine's id, as a card names the one it is sealed for.
const cardFor = "00112233445566ff"

// TestSurfaceSelfCard — a screen shared with one's own account carries a
// card for each of the account's machines: told to the account's
// connections and nobody else's, kept for the list, gone with the share.
// The server reads none of it, and asks no rules; a connection may send
// only so many, and a share carries only so many.
func TestSurfaceSelfCard(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(selfRules)
	desk, laptop, bob := h.dialTo(h.srv, "desk"), h.dialTo(h.srv, "laptop"), h.dialTo(h.srv, "bob")
	desk.signIn("alice", h.token("a", "chat-app"))
	laptop.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	hub := withSelf(h, h.srv)
	ctx := context.Background()
	grant := surface.Grant{Tenant: "t1", Room: "@" + selfID, Account: "alice", Verb: surface.VerbShare}

	// A malformed one: refused.
	for ask, want := range map[string]string{
		"CARD @ " + selfID:                                                  "FAIL SURFACE INVALID_PARAMS CARD",
		"CARD @ " + selfID + " laptop c2FpZA":                               "FAIL SURFACE INVALID_PARAMS CARD",
		"CARD @ " + selfID + " " + cardFor + " not+base64url":               "FAIL SURFACE INVALID_PARAMS CARD",
		"CARD @ desk " + cardFor + " c2FpZA":                                "FAIL SURFACE INVALID_PARAMS CARD",
		"CARD @ " + selfID + " " + cardFor + " " + strings.Repeat("a", 401): "FAIL SURFACE INVALID_PARAMS CARD",
	} {
		desk.send("SURFACE " + ask)
		desk.expect(want)
	}
	rulesAsked := len(h.eventsWith("SURFACE"))

	pub, err := hub.Share(ctx, grant)
	if err != nil {
		t.Fatal(err)
	}
	desk.expect("SURFACE SHARING @ " + selfID)
	laptop.expect("SURFACE SHARING @ " + selfID)

	// Told at once to the account's connections, and nobody else.
	desk.send("SURFACE CARD @ " + selfID + " " + cardFor + " c2FpZA")
	desk.expect("SURFACE CARD @ " + selfID + " " + cardFor + " c2FpZA")
	laptop.expect("SURFACE CARD @ " + selfID + " " + cardFor + " c2FpZA")
	bob.quiet()
	// The same again is nothing new.
	desk.send("SURFACE CARD @ " + selfID + " " + cardFor + " c2FpZA")
	laptop.quiet()
	// Someone else can't give it one: it isn't theirs. Theirs of that id
	// has no screen behind it, and only their own connections hear it.
	bob.send("SURFACE CARD @ " + selfID + " " + cardFor + " YmFk")
	bob.expect("SURFACE CARD @ " + selfID + " " + cardFor + " YmFk")
	laptop.quiet()
	if n := len(h.eventsWith("SURFACE")); n != rulesAsked {
		t.Fatalf("the rules were asked of a card: %d runs, was %d", n, rulesAsked)
	}

	// The list has it, after the share it is of, for someone who has just
	// come; and the card changed is the card listed.
	desk.send("SURFACE CARD @ " + selfID + " " + cardFor + " bmV3")
	laptop.expect("SURFACE CARD @ " + selfID + " " + cardFor + " bmV3")
	laptop.send("SURFACE LIST @")
	laptop.expect("SURFACE SHARING @ " + selfID)
	laptop.expect("SURFACE CARD @ " + selfID + " " + cardFor + " bmV3")
	laptop.expect("SURFACE END @")
	bob.send("SURFACE LIST @")
	bob.expect("SURFACE END @", "CARD")

	// A share carries cards for so many machines.
	for i := range maxCardMachines - 1 {
		m := fmt.Sprintf("%016x", i)
		desk.send("SURFACE CARD @ " + selfID + " " + m + " c2FpZA")
		desk.expect("SURFACE CARD @ " + selfID + " " + m + " c2FpZA")
	}
	desk.send("SURFACE CARD @ " + selfID + " ffffffffffffffff c2FpZA")
	desk.expect("FAIL SURFACE LIMIT CARD @ " + selfID)

	// A connection sends only so many at once.
	tooMany := false
	for range cardBurst + 1 {
		laptop.send("SURFACE CARD @ " + selfID + " " + cardFor + " bmV3")
	}
	laptop.send("PING done")
	for {
		l := laptop.expect(" ")
		if strings.Contains(l, "FAIL SURFACE TOO_MANY CARD") {
			tooMany = true
		}
		if strings.Contains(l, "PONG") {
			break
		}
	}
	if !tooMany {
		t.Fatal("a connection sent more cards than its allowance")
	}

	// Gone with the share: shared again under the same id, it has none.
	_ = pub.Close()
	laptop.expect("SURFACE STOPPED @ " + selfID)
	if pub, err = hub.Share(ctx, grant); err != nil {
		t.Fatal(err)
	}
	defer pub.Close()
	laptop.expect("SURFACE SHARING @ " + selfID)
	deadline := time.Now().Add(3 * time.Second)
	for {
		laptop.send("SURFACE LIST @")
		var got []string
		for {
			l := laptop.expect(" SURFACE ")
			if strings.HasSuffix(l, "SURFACE END @") {
				break
			}
			got = append(got, l[strings.Index(l, "SURFACE "):])
		}
		if equal(got, []string{"SURFACE SHARING @ " + selfID}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the list is %q: the share's cards outlived it", got)
		}
		time.Sleep(20 * time.Millisecond) // the record is written after the telling
	}
}

// TestSurfaceSelfCardNoScreen — a card for a screen the account isn't
// sharing is told to the account's connections, on every node, and to
// nobody else's; and it is not kept: the list never has it, and the same
// one again is told again. No rules are asked, and a connection's
// allowance is the same.
func TestSurfaceSelfCardNoScreen(t *testing.T) {
	h := newHarness(t, func(s *settings) {
		clusterSettings(s)
		s.surfaceRecheck = time.Hour
	})
	h.env.KVShared, h.env.NotebookShared = true, true
	h.hub = newHub()
	h.setRules(selfRules)
	a, b := h.addNode("node-a"), h.addNode("node-b")
	desk, laptop, bob := h.dialTo(a, "desk"), h.dialTo(b, "laptop"), h.dialTo(b, "bob")
	desk.signIn("alice", h.token("a", "chat-app"))
	laptop.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	withSelf(h, a)
	withSelf(h, b)
	rulesAsked := len(h.eventsWith("SURFACE"))

	card := "SURFACE CARD @ " + selfID + " " + cardFor + " c2FpZA"
	for range 2 { // nothing is kept to say the second is the first again
		desk.send(card)
		desk.expect(card)
		laptop.expect(card)
	}
	bob.quiet()
	if n := len(h.eventsWith("SURFACE")); n != rulesAsked {
		t.Fatalf("the rules were asked of a card: %d runs, was %d", n, rulesAsked)
	}
	// From the other node, the other way.
	back := "SURFACE CARD @ " + selfID2 + " " + cardFor + " bmV3"
	laptop.send(back)
	laptop.expect(back)
	desk.expect(back)
	bob.quiet()

	// Not kept: the list has no screen, and no card.
	for _, c := range []*testClient{desk, laptop} {
		c.send("SURFACE LIST @")
		c.expect("SURFACE END @", "CARD", "SHARING")
	}

	// A malformed one is refused, with no screen as with one.
	desk.send("SURFACE CARD @ " + selfID + " laptop c2FpZA")
	desk.expect("FAIL SURFACE INVALID_PARAMS CARD")

	// A connection sends only so many at once.
	tooMany := false
	for range cardBurst + 1 {
		desk.send(card)
	}
	desk.send("PING done")
	for {
		l := desk.expect(" ")
		if strings.Contains(l, "FAIL SURFACE TOO_MANY CARD") {
			tooMany = true
		}
		if strings.Contains(l, "PONG") {
			break
		}
	}
	if !tooMany {
		t.Fatal("a connection sent more cards than its allowance")
	}
}
