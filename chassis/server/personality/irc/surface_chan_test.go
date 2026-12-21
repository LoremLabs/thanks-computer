package irc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/surface"
)

// chanRules are surfaceRules, and a screen may be shared and watched in
// #lobby too, one of the network's channels: by anyone in it, two at a
// time.
func chanRules(facts map[string]any) (map[string]any, error) {
	if facts["cmd"] == "SURFACE" && facts["room"] == false && facts["self"] != true {
		switch n, _ := facts["sharers"].(int); {
		case facts["channel"] != "#lobby":
			return map[string]any{"action": "deny", "reason": "not in this channel"}, nil
		case facts["verb"] == "share" && n >= 2:
			return map[string]any{"action": "deny", "reason": "two screens are shared here already"}, nil
		}
		return map[string]any{"action": "allow"}, nil
	}
	return surfaceRules(facts)
}

// lobby is alice, bob and carol signed in, the first two in #lobby.
func lobby(h *harness, s *server) (alice, bob, carol *testClient) {
	h.setRules(chanRules)
	alice, bob, carol = h.dialTo(s, "alice"), h.dialTo(s, "bob"), h.dialTo(s, "carol")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	carol.signIn("carol", h.token("c", "chat-app"))
	alice.join("#lobby")
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	return alice, bob, carol
}

// lobbyGen is #lobby's generation on s.
func lobbyGen(s *server) int64 {
	n := s.existing("t1")
	n.mu.Lock()
	ch := n.channels["#lobby"]
	n.mu.Unlock()
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.gen
}

// TestSurfaceChannel — a screen can be shared in one of the network's own
// channels, which is no room, by a connection that is in it, when the
// stack says so: it is asked as of no room, and told how many are sharing
// there, so that it can say which channels and how many at once. Someone
// who isn't in the channel is given nothing. A ticket's grant names the
// channel in a way no room's can, and is good while the grant lasts: there
// is no record of who is in a channel to check it against, or to watch.
func TestSurfaceChannel(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.surfaceRecheck = time.Hour })
	alice, bob, carol := lobby(h, h.srv)
	hub := withSurface(h, h.srv)
	grants := hub.Grants()
	ctx := context.Background()
	gen := lobbyGen(h.srv)

	// Not in the channel: as of a room there is none of.
	carol.send("SURFACE SHARE #lobby", "SURFACE WATCH #lobby alice", "SURFACE LIST #lobby")
	carol.expect("FAIL SURFACE NO_SUCH_ROOM SHARE #lobby", "TICKET")
	carol.expect("FAIL SURFACE NO_SUCH_ROOM WATCH #lobby", "TICKET")
	carol.expect("FAIL SURFACE NO_SUCH_ROOM LIST #lobby", "SHARING")

	for ask, want := range map[string]string{
		"WATCH #lobby":         "FAIL SURFACE INVALID_PARAMS WATCH",
		"WATCH #lobby alice":   "FAIL SURFACE INVALID_PARAMS WATCH",
		"WATCH #lobby bob":     "FAIL SURFACE NOT_SHARING WATCH #lobby bob",
		"WATCH #lobby nobody":  "FAIL SURFACE NOT_SHARING WATCH #lobby nobody",
		"WATCH #lobby not/one": "FAIL SURFACE INVALID_PARAMS WATCH",
	} {
		alice.send("SURFACE " + ask)
		alice.expect(want, "TICKET")
	}

	// Sharing: asked of the stack as of no room, with nobody sharing yet;
	// then a ticket, good once, whose grant is the channel's.
	token := alice.ticket("SHARE #lobby", "#lobby share alice")
	ev := h.eventsWith("SURFACE")
	last := ev[len(ev)-1]
	if last["verb"] != "share" || last["channel"] != "#lobby" || last["room"] != false || last["private"] != false ||
		last["owner"] != false || last["account"] != "alice" || last["sharers"] != float64(0) {
		t.Fatalf("the stack was asked %v", last)
	}
	g, err := grants.Redeem(ctx, "t1", token)
	want := surface.Grant{Tenant: "t1", Room: "+#lobby", Gen: gen, Account: "alice", Verb: surface.VerbShare}
	if err != nil || g != want {
		t.Fatalf("Redeem = %+v, %v; want %+v", g, err, want)
	}
	if _, err := grants.Redeem(ctx, "t1", token); err != errTicket {
		t.Fatalf("a ticket redeemed twice: %v", err)
	}
	if _, err := grants.Redeem(ctx, "t2", alice.ticket("SHARE #lobby", "#lobby share alice")); err != errTicket {
		t.Fatalf("another tenant redeemed a ticket: %v", err)
	}

	// Shared: everyone in the channel is told, and nobody else; LIST says
	// so to someone come later; and another in it may watch.
	pub, err := hub.Share(ctx, g)
	if err != nil {
		t.Fatal(err)
	}
	alice.expect("SURFACE SHARING #lobby alice")
	bob.expect("SURFACE SHARING #lobby alice")
	carol.quiet()
	carol.join("#lobby")
	alice.expect("carol!carol@user/carol JOIN #lobby")
	bob.expect("carol!carol@user/carol JOIN #lobby")
	// listed asks who is sharing in #lobby until the answer is who: the
	// record is written a moment after a share begins, and the hub's own
	// entry for one that ended is cleared a moment after the channel is
	// told it stopped.
	listed := func(c *testClient, who ...string) {
		t.Helper()
		want := strings.Join(who, " ")
		deadline := time.Now().Add(3 * time.Second)
		for {
			var got []string
			for _, l := range c.probe([]string{"SURFACE LIST #lobby"}) {
				if f := strings.Fields(l); strings.Contains(l, " SURFACE SHARING #lobby ") {
					got = append(got, f[len(f)-1])
				}
			}
			if strings.Join(got, " ") == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: sharing in #lobby are %q, want %q", c.name, got, who)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	listed(carol, "alice")
	wt := bob.ticket("WATCH #lobby alice", "#lobby watch alice")
	wg, err := grants.Redeem(ctx, "t1", wt)
	if wantW := (surface.Grant{Tenant: "t1", Room: "+#lobby", Gen: gen, Account: "bob", Verb: surface.VerbWatch, Of: "alice"}); err != nil || wg != wantW {
		t.Fatalf("Redeem, to watch = %+v, %v; want %+v", wg, err, wantW)
	}
	sub, err := hub.Watch(ctx, wg)
	if err != nil {
		t.Fatal(err)
	}
	// Nobody is removed from a channel: leaving it ends nothing, and
	// nothing is watched for.
	gone := make(chan string, 1)
	stop, err := grants.Watch(ctx, wg, func(reason string) { gone <- reason })
	if err != nil {
		t.Fatal(err)
	}
	bob.send("PART #lobby")
	select {
	case reason := <-gone:
		t.Fatalf("a watch in a channel ended on leaving it: %q", reason)
	case <-time.After(150 * time.Millisecond):
	}
	stop()
	_ = sub.Close()
	bob.join("#lobby")

	// How many at once is the stack's to say, and it is told how many
	// there are: here, two. Sharing again takes the place of one's own,
	// and isn't a third.
	bobT := bob.ticket("SHARE #lobby", "#lobby share bob")
	bg, err := grants.Redeem(ctx, "t1", bobT)
	if err != nil {
		t.Fatal(err)
	}
	bobPub, err := hub.Share(ctx, bg)
	if err != nil {
		t.Fatal(err)
	}
	carol.expect("SURFACE SHARING #lobby bob")
	listed(carol, "alice", "bob")
	carol.send("SURFACE SHARE #lobby")
	carol.expect("FAIL SURFACE NOT_ALLOWED SHARE #lobby :You can't do that here: two screens are shared here already", "TICKET")
	ev = h.eventsWith("SURFACE")
	if last = ev[len(ev)-1]; last["account"] != "carol" || last["sharers"] != float64(2) {
		t.Fatalf("the stack was asked %v", last)
	}
	alice.ticket("SHARE #lobby", "#lobby share alice") // her own again: one of the two
	ev = h.eventsWith("SURFACE")
	if last = ev[len(ev)-1]; last["account"] != "alice" || last["sharers"] != float64(1) {
		t.Fatalf("sharing again, the stack was asked %v", last)
	}
	carol.send("SURFACE WATCH #lobby bob") // watching isn't counted
	carol.expect(" SURFACE TICKET #lobby watch bob ", "FAIL")

	// Stopped: told, and no longer listed; and then there is room.
	_ = bobPub.Close()
	alice.expect("SURFACE STOPPED #lobby bob")
	carol.expect("SURFACE STOPPED #lobby bob")
	listed(carol, "alice")
	carol.ticket("SHARE #lobby", "#lobby share carol")
	_ = pub.Close()
	alice.expect("SURFACE STOPPED #lobby alice")
	listed(alice)

	// A record that names someone no longer sharing (a node that went
	// away with its share) is put right as it is read.
	if err := h.srv.editChanShares(ctx, "t1", "#lobby", func(d *chanSharesDoc) bool {
		d.Accounts["ghost"] = 1
		return true
	}); err != nil {
		t.Fatal(err)
	}
	alice.send("SURFACE LIST #lobby")
	alice.expect("SURFACE END #lobby", "SHARING")
	deadline := time.Now().Add(3 * time.Second)
	for {
		d, _ := h.srv.chanShares(ctx, "t1", "#lobby")
		if _, there := d.Accounts["ghost"]; !there {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("someone no longer sharing stayed in the record")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A channel the stack doesn't allow it in: refused, with its reason.
	// And a room is still a room: its rules, and its members.
	room := alice.makeRoom("#open", "public")
	alice.join(room)
	alice.send("SURFACE SHARE " + room)
	alice.expect("FAIL SURFACE NOT_ALLOWED SHARE "+room+" :You can't do that in this room: private rooms only", "TICKET")
	if !strings.HasPrefix(chanRoom("#lobby"), chanMark) || isChanRoom("#lobby") || isChanRoom(selfRoom("x")) || !isChanRoom("+#lobby") {
		t.Error("a channel's room isn't told from a room's, or an account's own")
	}
}

// TestSurfaceChannelAcrossNodes — the connections in a channel on another
// node than the share's are told too, by the relay; and with that frame
// lost, SURFACE LIST still says who is sharing, from the record.
func TestSurfaceChannelAcrossNodes(t *testing.T) {
	h := newHarness(t, func(s *settings) {
		clusterSettings(s)
		s.surfaceRecheck = time.Hour
	})
	h.env.KVShared, h.env.NotebookShared = true, true
	h.hub = newHub()
	a, b := h.addNode("node-a"), h.addNode("node-b")
	alice, _, _ := lobby(h, a)
	far := h.dialTo(b, "dave-far")
	far.signIn("dave", h.token("d", "chat-app"))
	far.join("#lobby")
	outsider := h.dialTo(b, "erin-far")
	outsider.signIn("erin", h.token("e", "chat-app"))
	hub := withSurface(h, a)
	withSurface(h, b)
	grant := surface.Grant{Tenant: "t1", Room: "+#lobby", Gen: lobbyGen(a), Account: "alice", Verb: surface.VerbShare}

	pub, err := hub.Share(context.Background(), grant)
	if err != nil {
		t.Fatal(err)
	}
	alice.expect("SURFACE SHARING #lobby alice")
	far.expect("SURFACE SHARING #lobby alice")
	_ = pub.Close()
	far.expect("SURFACE STOPPED #lobby alice")
	outsider.quiet()

	h.hub.setRule(func(from, to string, fr frame) hubVerdict {
		if fr.Kind == frameSurface {
			return drop
		}
		return pass
	})
	if pub, err = hub.Share(context.Background(), grant); err != nil {
		t.Fatal(err)
	}
	alice.expect("SURFACE SHARING #lobby alice")
	far.quiet()
	deadline := time.Now().Add(3 * time.Second)
	for {
		d, _ := b.chanShares(context.Background(), "t1", "#lobby")
		if _, there := d.Accounts["alice"]; there || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	far.send("SURFACE LIST #lobby")
	far.expect("SURFACE SHARING #lobby alice")
	far.expect("SURFACE END #lobby")
	_ = pub.Close()
}
