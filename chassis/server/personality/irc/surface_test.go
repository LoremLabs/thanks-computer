package irc

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/surface"
)

// surfaceRules are roomRules, and a screen may be shared and watched only
// in a private room.
func surfaceRules(facts map[string]any) (map[string]any, error) {
	if facts["cmd"] == "SURFACE" {
		if facts["room"] == true && facts["private"] == true {
			return map[string]any{"action": "allow"}, nil
		}
		return map[string]any{"action": "deny", "reason": "private rooms only"}, nil
	}
	return roomRules(facts)
}

// withSurface gives s a hub of shares, as a node with one has.
func withSurface(h *harness, s *server) *surface.Hub {
	hub := surface.New(h.env.KV, "node", surface.Limits{}, nil)
	h.t.Cleanup(hub.Close)
	s.surf = hub
	hub.SetGrants(surfaceGrants{s})
	return hub
}

// ticket asks for a ticket and returns its token.
func (c *testClient) ticket(ask, want string) string {
	c.t.Helper()
	c.send("SURFACE " + ask)
	f := strings.Fields(c.expect(" SURFACE TICKET "+want+" ", "FAIL"))
	if len(f) < 8 || f[len(f)-1] != "60" {
		c.t.Fatalf("%s: a ticket of %q", c.name, f)
	}
	return f[len(f)-2]
}

// club is a private room of alice's that bob has joined; carol is signed
// in and isn't in it.
func club(h *harness, s *server) (alice, bob, carol *testClient, room string) {
	h.setRules(surfaceRules)
	alice, bob, carol = h.dialTo(s, "alice"), h.dialTo(s, "bob"), h.dialTo(s, "carol")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	carol.signIn("carol", h.token("c", "chat-app"))
	room = alice.makeRoom("#club", "private")
	alice.join(room)
	alice.send("INVITE bob " + room)
	bob.expect("INVITE bob " + room)
	bob.join(room)
	alice.expect("bob!bob@user/bob JOIN " + room)
	return alice, bob, carol, room
}

// TestSurfaceTickets — a member of a private room is given a ticket to
// share a screen there, and another member one to watch it, when the
// room's record and the stack both say so; nobody else is. A ticket is
// spent once, and what it grants is what was asked for.
func TestSurfaceTickets(t *testing.T) {
	h := newHarness(t, nil)
	alice, bob, carol, room := club(h, h.srv)

	// With no hub on the node, nothing is granted.
	alice.send("SURFACE SHARE " + room)
	alice.expect("FAIL SURFACE UNAVAILABLE SHARE")
	hub := withSurface(h, h.srv)
	grants := hub.Grants()
	ctx := context.Background()

	for ask, want := range map[string]string{
		"":                           "FAIL SURFACE NEED_MORE_PARAMS",
		"DRIVE " + room:              "FAIL SURFACE INVALID_PARAMS DRIVE",
		"SHARE #lobby":               "FAIL SURFACE NO_SUCH_ROOM SHARE #lobby",
		"SHARE #nowhere":             "FAIL SURFACE NO_SUCH_ROOM SHARE #nowhere",
		"WATCH " + room:              "FAIL SURFACE INVALID_PARAMS WATCH",
		"WATCH " + room + " alice":   "FAIL SURFACE INVALID_PARAMS WATCH",
		"WATCH " + room + " bob":     "FAIL SURFACE NOT_SHARING WATCH " + room + " bob",
		"WATCH " + room + " carol":   "FAIL SURFACE NOT_SHARING WATCH " + room + " carol",
		"WATCH " + room + " nobody":  "FAIL SURFACE NOT_SHARING WATCH " + room + " nobody",
		"WATCH " + room + " not/one": "FAIL SURFACE INVALID_PARAMS WATCH",
	} {
		alice.send("SURFACE " + ask)
		alice.expect(want, "TICKET")
	}
	carol.send("SURFACE SHARE "+room, "SURFACE WATCH "+room+" alice")
	carol.expect("FAIL SURFACE NOT_MEMBER SHARE " + room)
	carol.expect("FAIL SURFACE NOT_MEMBER WATCH " + room)

	// The stack decides which rooms: here, not a public one.
	open := alice.makeRoom("#open", "public")
	alice.join(open)
	alice.send("SURFACE SHARE " + open)
	alice.expect("FAIL SURFACE NOT_ALLOWED SHARE "+open+" :You can't do that in this room: private rooms only", "TICKET")

	// Sharing: asked of the stack, then a ticket, good once.
	token := alice.ticket("SHARE "+room, room+" share alice")
	// The three asks to watch when nobody was sharing reached the stack
	// too, each saying so: it is asked before that is the answer, so that
	// a room that allows none of it says that first.
	ev := h.eventsWith("SURFACE")
	if n := len(ev); n != 5 || ev[n-1]["verb"] != "share" || ev[n-1]["channel"] != room ||
		ev[n-1]["private"] != true || ev[n-1]["owner"] != true || ev[n-1]["account"] != "alice" {
		t.Fatalf("the SURFACE runs were %v", ev)
	}
	watches := 0
	for _, e := range ev {
		if e["verb"] == "watch" && e["sharing"] == false {
			watches++
		}
		if _, has := e["sharing"]; has != (e["verb"] == "watch") {
			t.Errorf("a %v run with sharing %v", e["verb"], e["sharing"])
		}
	}
	if watches != 3 {
		t.Fatalf("%d runs for asks to watch with nobody sharing: %v", watches, ev)
	}
	g, err := grants.Redeem(ctx, "t1", token)
	want := surface.Grant{Tenant: "t1", Room: room, Gen: roomOf(h, h.srv, room).Gen, Account: "alice", Verb: surface.VerbShare}
	if err != nil || g != want {
		t.Fatalf("Redeem = %+v, %v; want %+v", g, err, want)
	}
	if _, err := grants.Redeem(ctx, "t1", token); err != errTicket {
		t.Fatalf("a ticket redeemed twice: %v", err)
	}
	if _, err := grants.Redeem(ctx, "t2", alice.ticket("SHARE "+room, room+" share alice")); err != errTicket {
		t.Fatalf("another tenant redeemed a ticket: %v", err)
	}
	for _, bad := range []string{"", "nope", strings.Repeat("a", 26), token + "a"} {
		if _, err := grants.Redeem(ctx, "t1", bad); err != errTicket {
			t.Errorf("Redeem(%q) = %v", bad, err)
		}
	}
	if _, err := hub.Share(ctx, g); err != nil {
		t.Fatal(err)
	}

	// Watching: only once alice is sharing, and only a member.
	token = bob.ticket("WATCH "+room+" Alice", room+" watch alice")
	carol.send("SURFACE WATCH " + room + " alice")
	carol.expect("FAIL SURFACE NOT_MEMBER WATCH " + room)
	// Of several redeeming one ticket at once, one is granted.
	var ok atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if g, err := grants.Redeem(ctx, "t1", token); err == nil {
				ok.Add(1)
				if g.Verb != surface.VerbWatch || g.Account != "bob" || g.Of != "alice" {
					t.Errorf("the watch grant is %+v", g)
				}
			}
		})
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("a ticket was redeemed %d times at once", ok.Load())
	}

	// A token is never a fact of a run, and is kept only as its hash.
	h.mu.Lock()
	for _, e := range h.events {
		if strings.Contains(e, token) {
			t.Errorf("a ticket's token reached a run: %s", e)
		}
	}
	h.mu.Unlock()
	if _, found, _ := h.env.KV.Get(ctx, "t1", clusterNS, surfaceTicketKey(token)); found {
		t.Error("a ticket is kept under its token")
	}

	// A ticket that has run out, and one for someone since removed from
	// the room, grant nothing.
	late, hash, _ := newLinkToken()
	raw, _ := json.Marshal(surfaceTicket{Room: room, Gen: want.Gen, Account: "bob", Verb: surface.VerbWatch, Of: "alice", Exp: time.Now().Add(-time.Second).Unix()})
	if err := h.env.KV.Set(ctx, "t1", clusterNS, surfaceTicketKey(hash), raw, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := grants.Redeem(ctx, "t1", late); err != errTicket {
		t.Fatalf("a ticket past its time: %v", err)
	}
	token = bob.ticket("WATCH "+room+" alice", room+" watch alice")
	alice.send("KICK " + room + " bob :out")
	bob.expect("KICK " + room + " bob")
	if _, err := grants.Redeem(ctx, "t1", token); err != errTicket {
		t.Fatalf("a ticket of someone removed from the room: %v", err)
	}
}

// goneCh watches g and returns where its reason arrives.
func goneCh(t *testing.T, s *server, g surface.Grant) (<-chan string, func()) {
	t.Helper()
	ch := make(chan string, 4)
	stop, err := surfaceGrants{s}.Watch(context.Background(), g, func(reason string) { ch <- reason })
	if err != nil {
		t.Fatal(err)
	}
	return ch, stop
}

func wantGone(t *testing.T, what string, ch <-chan string) {
	t.Helper()
	select {
	case got := <-ch:
		if got != surface.ReasonKicked {
			t.Fatalf("%s: gone for %q", what, got)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("%s: never told", what)
	}
	select {
	case got := <-ch:
		t.Fatalf("%s: told twice (%q)", what, got)
	case <-time.After(50 * time.Millisecond):
	}
}

func notGone(t *testing.T, what string, ch <-chan string) {
	t.Helper()
	select {
	case got := <-ch:
		t.Fatalf("%s: gone for %q", what, got)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestSurfaceGone — a grant ends when its account stops being in its
// room, however that happens: removed, leaving, banned, or the room
// deleted. One watched after the fact is told at once, and one no longer
// watched is told nothing.
func TestSurfaceGone(t *testing.T) {
	for _, how := range []string{"kick", "leave", "ban", "delete"} {
		t.Run(how, func(t *testing.T) {
			// The recheck is far off: these are told by the change itself.
			h := newHarness(t, func(s *settings) { s.surfaceRecheck = time.Hour })
			alice, bob, _, room := club(h, h.srv)
			oper := h.dial("oper")
			oper.signIn("oper", h.token("o", "chat-app"))
			withSurface(h, h.srv)
			gen := roomOf(h, h.srv, room).Gen
			share := surface.Grant{Tenant: "t1", Room: room, Gen: gen, Account: "alice", Verb: surface.VerbShare}
			watch := surface.Grant{Tenant: "t1", Room: room, Gen: gen, Account: "bob", Verb: surface.VerbWatch, Of: "alice"}
			aliceGone, _ := goneCh(t, h.srv, share)
			bobGone, _ := goneCh(t, h.srv, watch)
			stopped, stop := goneCh(t, h.srv, watch)
			stop()
			notGone(t, "before anything", bobGone)

			switch how {
			case "kick":
				alice.send("KICK " + room + " bob :out")
			case "leave":
				bob.send("ROOM LEAVE " + room)
			case "ban":
				alice.send("MODE " + room + " +b bob")
			case "delete":
				oper.send("ROOM DELETE " + room)
				wantGone(t, "the sharer", aliceGone)
			}
			wantGone(t, "the watcher", bobGone)
			notGone(t, "a watch that was stopped", stopped)
			if how == "kick" || how == "leave" || how == "ban" {
				notGone(t, "the sharer, still in the room", aliceGone)
			}

			// Watched after the fact: told at once.
			after, _ := goneCh(t, h.srv, watch)
			wantGone(t, "watched after", after)
		})
	}
}

// TestSurfaceSharerRemoved — when the one sharing is removed from the
// room, their grant ends at once (which ends the share, and so every
// watcher's part in it); and a grant to watch them there ends too, by the
// recheck, were the share somehow still up.
func TestSurfaceSharerRemoved(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.surfaceRecheck = time.Hour })
	alice, bob, _, room := club(h, h.srv)
	withSurface(h, h.srv)
	gen := roomOf(h, h.srv, room).Gen
	share := surface.Grant{Tenant: "t1", Room: room, Gen: gen, Account: "bob", Verb: surface.VerbShare}
	watch := surface.Grant{Tenant: "t1", Room: room, Gen: gen, Account: "alice", Verb: surface.VerbWatch, Of: "bob"}
	sharer, _ := goneCh(t, h.srv, share)
	watcher, _ := goneCh(t, h.srv, watch)
	alice.send("KICK " + room + " bob :out")
	bob.expect("KICK " + room + " bob")
	wantGone(t, "the sharer", sharer)
	notGone(t, "the watcher, before a recheck", watcher)
	h.srv.watches.recheck(h.srv)
	wantGone(t, "the watcher", watcher)
}

// TestSurfaceGoneAcrossNodes — the node holding someone's share of a
// screen may have no IRC connection of theirs, or of anyone's. It is
// still told when they are removed from the room on another node: by the
// frame that says so, by the recheck when that frame is lost, and when
// the relay says it lost something.
func TestSurfaceGoneAcrossNodes(t *testing.T) {
	for _, how := range []string{"frame", "recheck", "missed"} {
		t.Run(how, func(t *testing.T) {
			h := newHarness(t, func(s *settings) {
				clusterSettings(s)
				s.surfaceRecheck = time.Hour
				if how == "recheck" {
					s.surfaceRecheck = 100 * time.Millisecond
				}
			})
			h.env.KVShared, h.env.NotebookShared = true, true
			h.hub = newHub()
			a, b := h.addNode("node-a"), h.addNode("node-b")
			alice, _, _, room := club(h, a)
			// Node b has nobody signed in at all.
			watch := surface.Grant{Tenant: "t1", Room: room, Gen: roomOf(h, a, room).Gen, Account: "bob", Verb: surface.VerbWatch, Of: "alice"}
			gone, _ := goneCh(t, b, watch)
			notGone(t, "before the kick", gone)

			if how != "frame" {
				h.hub.setRule(func(from, to string, fr frame) hubVerdict {
					if fr.Kind == frameMsg && fr.Type == typeKick {
						return drop
					}
					return pass
				})
			}
			alice.send("KICK " + room + " bob :out")
			alice.expect("KICK " + room + " bob")
			if how == "missed" {
				notGone(t, "with the frame lost and the recheck far off", gone)
				h.hub.missed(b)
			}
			wantGone(t, "the watcher on the other node", gone)
		})
	}
}

// TestSurfaceShared — a room's members are told as someone begins sharing
// a screen there and as it stops, and nobody else is. SURFACE LIST says
// who is sharing now, to a member.
func TestSurfaceShared(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.surfaceRecheck = time.Hour })
	alice, bob, carol, room := club(h, h.srv)
	hub := withSurface(h, h.srv)
	gen := roomOf(h, h.srv, room).Gen
	share := func(account string) *surface.Pub {
		t.Helper()
		p, err := hub.Share(context.Background(), surface.Grant{Tenant: "t1", Room: room, Gen: gen, Account: account, Verb: surface.VerbShare})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	alice.send("SURFACE LIST " + room)
	alice.expect("SURFACE END "+room, "SHARING")

	pub := share("bob")
	alice.expect("SURFACE SHARING " + room + " bob")
	bob.expect("SURFACE SHARING " + room + " bob")
	carol.quiet()

	alice.send("SURFACE LIST " + room)
	alice.expect("SURFACE SHARING " + room + " bob")
	alice.expect("SURFACE END " + room)
	carol.send("SURFACE LIST " + room)
	carol.expect("FAIL SURFACE NOT_MEMBER LIST", "SHARING")
	carol.send("SURFACE LIST #nowhere")
	carol.expect("FAIL SURFACE NO_SUCH_ROOM LIST")

	_ = pub.Close()
	alice.expect("SURFACE STOPPED " + room + " bob")
	bob.expect("SURFACE STOPPED " + room + " bob")
	carol.quiet()
	alice.send("SURFACE LIST " + room)
	alice.expect("SURFACE END "+room, "SHARING")

	// Ended for its publisher, removed from the room: the room is told
	// that too.
	pub = share("bob")
	alice.expect("SURFACE SHARING " + room + " bob")
	pub.End(surface.ReasonKicked)
	alice.expect("SURFACE STOPPED " + room + " bob")
}

// TestSurfaceSharedAcrossNodes — the members of a room on another node
// than the share's are told too, by the relay; and with that frame lost,
// SURFACE LIST still says who is sharing.
func TestSurfaceSharedAcrossNodes(t *testing.T) {
	h := newHarness(t, func(s *settings) {
		clusterSettings(s)
		s.surfaceRecheck = time.Hour
	})
	h.env.KVShared, h.env.NotebookShared = true, true
	h.hub = newHub()
	a, b := h.addNode("node-a"), h.addNode("node-b")
	alice, _, carol, room := club(h, a)
	far := h.dialTo(b, "bob-far")
	far.signIn("bob", h.token("b", "chat-app"))
	far.join(room)
	outsider := h.dialTo(b, "carol-far")
	outsider.signIn("carol", h.token("c", "chat-app"))
	hub := withSurface(h, a)
	withSurface(h, b)
	gen := roomOf(h, a, room).Gen
	grant := surface.Grant{Tenant: "t1", Room: room, Gen: gen, Account: "alice", Verb: surface.VerbShare}

	pub, err := hub.Share(context.Background(), grant)
	if err != nil {
		t.Fatal(err)
	}
	alice.expect("SURFACE SHARING " + room + " alice")
	far.expect("SURFACE SHARING " + room + " alice")
	_ = pub.Close()
	far.expect("SURFACE STOPPED " + room + " alice")
	carol.quiet()
	outsider.quiet()

	// The frame lost: nothing is said on the other node, and the list
	// there still has it.
	h.hub.setRule(func(from, to string, fr frame) hubVerdict {
		if fr.Kind == frameSurface {
			return drop
		}
		return pass
	})
	if pub, err = hub.Share(context.Background(), grant); err != nil {
		t.Fatal(err)
	}
	alice.expect("SURFACE SHARING " + room + " alice")
	far.quiet()
	far.send("SURFACE LIST " + room)
	far.expect("SURFACE SHARING " + room + " alice")
	far.expect("SURFACE END " + room)
	_ = pub.Close()
}

func wantRenew(t *testing.T, what string, ch <-chan string) {
	t.Helper()
	select {
	case got := <-ch:
		if got != surface.ReasonRenew {
			t.Fatalf("%s: ended for %q, not to be asked for again", what, got)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("%s: never told", what)
	}
}

// TestSurfaceRoomChanged — a room made public while a screen is shared in
// it is no longer the room the rules allowed the share in. Whether it may
// go on is theirs to say, so every grant there ends as one to ask for
// again, and the asking is refused. On another node that is told by the
// frame that says the mode changed, and by the recheck when that frame is
// lost.
func TestSurfaceRoomChanged(t *testing.T) {
	for _, how := range []string{"here", "frame", "recheck"} {
		t.Run(how, func(t *testing.T) {
			h := newHarness(t, func(s *settings) {
				clusterSettings(s)
				s.surfaceRecheck = time.Hour
				if how == "recheck" {
					s.surfaceRecheck = 100 * time.Millisecond
				}
			})
			h.env.KVShared, h.env.NotebookShared = true, true
			h.hub = newHub()
			a, b := h.addNode("node-a"), h.addNode("node-b")
			alice, bob, _, room := club(h, a)
			withSurface(h, a)
			at := a // where the grants are watched
			if how != "here" {
				at = b
			}
			gen := roomOf(h, a, room).Gen
			share := surface.Grant{Tenant: "t1", Room: room, Gen: gen, Account: "alice", Verb: surface.VerbShare}
			watch := surface.Grant{Tenant: "t1", Room: room, Gen: gen, Account: "bob", Verb: surface.VerbWatch, Of: "alice"}
			sharer, _ := goneCh(t, at, share)
			watcher, _ := goneCh(t, at, watch)
			notGone(t, "before the room changed", sharer)
			if how == "recheck" {
				h.hub.setRule(func(from, to string, fr frame) hubVerdict {
					if fr.Kind == frameMsg && fr.Type == typeMode {
						return drop
					}
					return pass
				})
			}
			alice.send("MODE " + room + " -i")
			alice.expect("MODE " + room + " -i")
			wantRenew(t, "the sharer", sharer)
			wantRenew(t, "the watcher", watcher)

			// Asking again is the rules' to answer, and they say no.
			alice.send("SURFACE SHARE " + room)
			alice.expect("FAIL SURFACE NOT_ALLOWED SHARE " + room)
			// So is asking to watch, though nobody is sharing now: the
			// watcher is told the room doesn't allow it, and stops asking.
			bob.send("SURFACE WATCH " + room + " alice")
			bob.expect("FAIL SURFACE NOT_ALLOWED WATCH " + room)
			// A ban is a change of mode too, and not this one.
			after, _ := goneCh(t, at, share)
			alice.send("MODE " + room + " +b carol")
			notGone(t, "after a ban of someone else", after)
		})
	}
}

// TestSurfaceAsksAreLimited — an account asks for tickets only so often,
// whatever it asks: past that it is told to wait, and nothing is looked
// up or written for it. Another account is not held up by it.
func TestSurfaceAsksAreLimited(t *testing.T) {
	h := newHarness(t, nil)
	alice, bob, _, room := club(h, h.srv)
	hub := surface.New(h.env.KV, "node", surface.Limits{Asks: 3}, nil)
	t.Cleanup(hub.Close)
	h.srv.surf = hub
	hub.SetGrants(surfaceGrants{h.srv})
	alice.ticket("SHARE "+room, room+" share alice")
	alice.send("SURFACE LIST " + room)
	alice.expect("SURFACE END " + room)
	alice.ticket("SHARE "+room, room+" share alice")
	for _, ask := range []string{"SHARE " + room, "LIST " + room, "WATCH " + room + " bob"} {
		alice.send("SURFACE " + ask)
		alice.expect("FAIL SURFACE TOO_MANY " + strings.Fields(ask)[0])
	}
	bob.send("SURFACE LIST " + room)
	bob.expect("SURFACE END " + room)
}

// TestSurfaceAllowance — an account that has published as much as it may
// in a day is told so when it asks to share, and can still watch.
func TestSurfaceAllowance(t *testing.T) {
	h := newHarness(t, nil)
	alice, bob, _, room := club(h, h.srv)
	hub := surface.New(h.env.KV, "node", surface.Limits{DayBytes: 4}, nil)
	t.Cleanup(hub.Close)
	h.srv.surf = hub
	hub.SetGrants(surfaceGrants{h.srv})
	gen := roomOf(h, h.srv, room).Gen
	pub, err := hub.Share(context.Background(), surface.Grant{Tenant: "t1", Room: room, Gen: gen, Account: "alice", Verb: surface.VerbShare})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pub.Write([]byte("\x01 more than four bytes")); err == nil {
		t.Fatal("a frame past the allowance was taken")
	}
	alice.send("SURFACE SHARE " + room)
	alice.expect("FAIL SURFACE ALLOWANCE SHARE " + room)
	// bob shares, and alice, who can't, can watch.
	if _, err := hub.Share(context.Background(), surface.Grant{Tenant: "t1", Room: room, Gen: gen, Account: "bob", Verb: surface.VerbShare}); err != nil {
		t.Fatal(err)
	}
	alice.ticket("WATCH "+room+" bob", room+" watch bob")
	_ = bob
}
