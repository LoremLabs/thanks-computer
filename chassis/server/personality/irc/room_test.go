package irc

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// roomRules is a stack for rooms: anyone may make one; its owner may
// invite, remove and ban people, make links, switch its mode and set its
// topic; only the operator (oper) deletes rooms.
func roomRules(facts map[string]any) (map[string]any, error) {
	allow := map[string]any{"action": "allow"}
	switch facts["cmd"] {
	case "ROOM":
		switch facts["verb"] {
		case "CREATE":
			return allow, nil
		case "DELETE":
			if facts["account"] == "oper" {
				return allow, nil
			}
			return map[string]any{"action": "deny", "reason": "operators only"}, nil
		case "LINK":
			if facts["owner"] == true {
				return allow, nil
			}
			return map[string]any{"action": "deny", "reason": "only its owner can"}, nil
		}
	case "LINK": // one's own invitation link
		if facts["account"] == "nolinks" {
			return map[string]any{"action": "deny", "reason": "not you"}, nil
		}
		return allow, nil
	case "INVITE", "KICK", "MODE":
		// In a group, anyone in it invites (pause docs/0031).
		if facts["owner"] == true || facts["cmd"] == "INVITE" && facts["group"] == true {
			return allow, nil
		}
		return map[string]any{"action": "deny", "reason": "only its owner can"}, nil
	case "TOPIC":
		if facts["room"] == true && (facts["owner"] == true || facts["group"] == true) {
			return allow, nil
		}
	case "JOIN":
		if facts["room"] == false && facts["channel"] != "#lobby" {
			return map[string]any{"action": "deny", "reason": "no room by that name"}, nil
		}
	}
	return allowLogins(facts)
}

// makeRoom has c claim a room's name, public or private, and returns it.
func (c *testClient) makeRoom(name, mode string) string {
	c.t.Helper()
	c.send("ROOM CREATE " + name + " " + mode)
	want := fold(name)
	c.expect(" ROOM CREATED " + want + " " + mode)
	return want
}

// probe sends each line, then a PING, and returns what came back before
// its PONG, with room written for each of names.
func (c *testClient) probe(lines []string, names ...string) []string {
	c.t.Helper()
	var out []string
	for i, l := range lines {
		tag := fmt.Sprintf("probe-%d", i)
		c.send(l, "PING :"+tag)
		for {
			got := c.line()
			if strings.Contains(got, "PONG") && strings.Contains(got, tag) {
				break
			}
			said := l
			for _, n := range names {
				got, said = strings.ReplaceAll(got, n, "<room>"), strings.ReplaceAll(said, n, "<room>")
			}
			out = append(out, said+" → "+got)
		}
	}
	return out
}

// roomOf is a room's record as a version-2 one has it: everyone in it.
func roomOf(h *harness, s *server, name string) roomDoc {
	h.t.Helper()
	n := s.network("t1")
	d, _, err := n.room(context.Background(), fold(name))
	if err == nil && d.hashed() && d.live() {
		err = n.loadAll(context.Background(), &d)
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return d
}

// TestPrivateRoomLifecycle — a name is claimed, people are invited, join,
// are removed, leave and decline; only an operator deletes a room, which
// leaves nothing behind, and its name is free at once.
func TestPrivateRoomLifecycle(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(roomRules)
	alice, bob, carol, oper := h.dial("alice"), h.dial("bob"), h.dial("carol"), h.dial("oper")
	alice.signIn("alice", h.token("a", "chat-app"), "echo-message")
	bob.signIn("bob", h.token("b", "chat-app"), "batch", "draft/chathistory")
	carol.signIn("carol", h.token("c", "chat-app"))
	oper.signIn("oper", h.token("o", "chat-app"))

	// A name is a channel's, lowercase.
	alice.send("ROOM CREATE book-club public", "ROOM CREATE #-x public", "ROOM CREATE #café public",
		"ROOM CREATE #"+strings.Repeat("x", 40)+" public", "ROOM CREATE #ok sideways")
	for range 4 {
		alice.expect("FAIL ROOM INVALID_NAME CREATE :A room's name is # then")
	}
	alice.expect("FAIL ROOM INVALID_PARAMS CREATE #ok")
	room := alice.makeRoom("#Book-Club", "private")
	if room != "#book-club" {
		t.Fatalf("made %q", room)
	}
	if runs := h.eventsWith("ROOM"); len(runs) != 1 || runs[0]["owned"] != float64(0) ||
		runs[0]["channel"] != room || runs[0]["kind"] != "private" {
		t.Fatalf("CREATE's runs: %v", runs)
	}
	alice.join(room)
	alice.send("ROOM LIST")
	alice.expect("ROOM LIST " + room + " owner alice private")
	alice.expect("ROOM LISTEND")

	// First come, first claimed: a room's name, or a channel's that has
	// been spoken in.
	alice.join("#lobby")
	alice.send("PRIVMSG #lobby :hi")
	alice.expect("PRIVMSG #lobby :hi")
	bob.send("ROOM CREATE #BOOK-CLUB public", "ROOM CREATE #lobby public")
	bob.expect("FAIL ROOM NAME_TAKEN CREATE #book-club")
	bob.expect("FAIL ROOM NAME_TAKEN CREATE #lobby")

	// An invitation is heard at once, and waits in ROOM LIST; anyone else
	// is refused.
	carol.send("JOIN " + room)
	carol.expect(" 473 carol " + room + " :Cannot join channel (+i)")
	alice.send("INVITE bob " + room)
	alice.expect(" 341 alice bob :" + room)
	bob.expect("alice!alice@user/alice INVITE bob " + room)
	bob.send("ROOM LIST")
	bob.expect("ROOM LIST " + room + " invited alice private")
	bob.expect("ROOM LISTEND")
	bob.join(room)
	alice.expect("bob!bob@user/bob JOIN " + room)
	alice.send("PRIVMSG " + room + " :hello bob")
	bob.expect("PRIVMSG " + room + " :hello bob")
	bob.send("INVITE carol " + room)
	bob.expect(" 482 bob " + room + " :You can't invite to this room: only its owner can")
	alice.send("INVITE bob "+room, "INVITE nobody "+room)
	alice.expect(" 443 alice bob " + room)
	alice.expect(" 401 alice nobody")

	// Declined, an invitation is gone, and so is the way in.
	alice.send("INVITE carol " + room)
	carol.expect("INVITE carol " + room)
	carol.send("ROOM DECLINE " + room)
	carol.expect("ROOM DECLINED " + room)
	carol.send("JOIN " + room)
	carol.expect(" 473 carol " + room)

	// Removed: everyone hears it, and the way back is an invitation.
	alice.send("KICK " + room + " bob :enough")
	bob.expect("alice!alice@user/alice KICK " + room + " bob :enough")
	alice.expect("alice!alice@user/alice KICK " + room + " bob :enough")
	bob.send("PRIVMSG " + room + " :still here?")
	bob.expect(" 404 bob " + room + " :You're not in that channel")
	bob.send("JOIN " + room)
	bob.expect(" 473 bob " + room)
	alice.send("KICK "+room+" alice", "KICK "+room+" bob")
	alice.expect("FAIL KICK CANNOT_KICK alice")
	alice.expect(" 441 alice bob " + room)

	// Leaving is a PART, and an owner can't.
	alice.send("INVITE bob " + room)
	bob.expect("INVITE bob " + room)
	bob.join(room)
	alice.expect("JOIN " + room)
	bob.send("ROOM LEAVE " + room)
	bob.expect("ROOM LEFT " + room)
	if l := alice.expect("bob!bob@user/bob PART " + room); strings.Contains(l, "Left") {
		t.Errorf("a leave's PART: %q", l)
	}
	alice.send("ROOM LEAVE " + room)
	alice.expect("FAIL ROOM OWNER_CANNOT_LEAVE LEAVE " + room)
	if d := roomOf(h, h.srv, room); len(d.Members) != 1 || len(d.Invited) != 0 {
		t.Fatalf("the room's people: %+v %+v", d.Members, d.Invited)
	}

	// Only an operator deletes a room: its members are put out, nothing
	// is left of it, and its name is free.
	alice.send("TOPIC " + room + " :books")
	alice.expect("TOPIC " + room + " :books")
	alice.send("INVITE carol " + room)
	alice.expect(" 341 ")
	carol.expect("INVITE carol " + room)
	alice.send("ROOM DELETE " + room)
	alice.expect("FAIL ROOM NOT_ALLOWED DELETE " + room + " :You can't delete this room: operators only")
	gen := roomOf(h, h.srv, room).Gen
	oper.send("ROOM DELETE " + room)
	oper.expect("ROOM DELETED " + room)
	alice.expect("KICK " + room + " alice :This room was deleted")
	carol.send("JOIN "+room, "ROOM LIST")
	carol.expect(" 474 carol " + room + " :Cannot join channel: no room by that name")
	carol.expect("ROOM LISTEND", room)

	ctx := context.Background()
	id := chanID(room)
	if _, ok, _ := h.srv.logs.Stat(ctx, chanRef("t1", id)); ok {
		t.Error("a deleted room's log is still there")
	}
	if _, found, _ := h.env.KV.Get(ctx, "t1", clusterNS, roomKey(room)); found {
		t.Error("a deleted room's record is still there")
	}
	for _, a := range []string{"alice", "carol"} {
		raw, _, _ := h.env.KV.Get(ctx, "t1", clusterNS, roomsKey(a))
		if strings.Contains(string(raw), room) {
			t.Errorf("%s's index still has the room: %s", a, raw)
		}
	}

	// Claimed again, it is a new room: nothing of the old one's.
	bob.makeRoom(room, "public")
	if d := roomOf(h, h.srv, room); d.Gen == gen || d.Owner != "bob" || d.Topic != nil {
		t.Fatalf("the new room: %+v", d)
	}
	bob.join(room)
	alice.send("JOIN " + room)
	alice.expect(" 366 alice "+room, " 332 ", "books")
	alice.send("PRIVMSG " + room + " :new")
	bob.expect(":new", "hello bob")
	bob.send("CHATHISTORY LATEST " + room + " * 50")
	bob.expect("BATCH +")
	bob.expect(":new", "hello bob")
	bob.expect("BATCH -", "hello bob", "books")
}

// TestPublicRoom — anyone may join a public room, and LIST shows it; its
// owner removes and bans people, and can make it private and public
// again, which everyone in it hears.
func TestPublicRoom(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(roomRules)
	bob, carol, dave := h.dial("bob"), h.dial("carol"), h.dial("dave")
	bob.signIn("bob", h.token("b", "chat-app"), "echo-message")
	carol.signIn("carol", h.token("c", "chat-app"), "batch", "draft/chathistory")
	dave.signIn("dave", h.token("d", "chat-app"))
	room := bob.makeRoom("#open", "public")
	bob.join(room)
	bob.send("TOPIC " + room + " :all welcome")
	bob.expect("TOPIC " + room)
	bob.send("PRIVMSG " + room + " :before carol")
	bob.expect(":before carol")

	dave.send("LIST")
	dave.expect(" 322 dave " + room + " 1 :all welcome")
	dave.expect(" 323 ")

	// Anyone joins, is a member from then on, and reads from there.
	carol.send("JOIN " + room)
	carol.expect(" 332 carol " + room + " :all welcome")
	carol.expect(" 366 ")
	if runs := h.eventsWith("JOIN"); runs[len(runs)-1]["room"] != true || runs[len(runs)-1]["private"] != false {
		t.Fatalf("the JOIN's run: %v", runs[len(runs)-1])
	}
	carol.send("ROOM LIST")
	carol.expect("ROOM LIST " + room + " member bob public")
	carol.send("CHATHISTORY LATEST " + room + " * 10")
	carol.expect("BATCH +")
	carol.expect("BATCH -", "before carol")

	// Removed from a public room, they can come back; banned, they can't.
	bob.send("KICK " + room + " carol")
	carol.expect("KICK " + room + " carol")
	carol.join(room)
	carol.send("MODE " + room + " +b dave")
	carol.expect(" 482 carol " + room + " :You can't change this room's modes: only its owner can")
	bob.send("MODE " + room + " +b carol!*@*")
	carol.expect("bob!bob@user/bob MODE " + room + " +b carol!*@*")
	carol.expect("bob!bob@user/bob KICK " + room + " carol :Banned")
	bob.expect("MODE " + room + " +b carol!*@*")
	bob.expect("KICK " + room + " carol :Banned")
	carol.send("JOIN " + room)
	carol.expect(" 474 carol " + room + " :Cannot join channel (+b)")
	bob.send("INVITE carol "+room, "MODE "+room+" b", "MODE "+room+" +b bob")
	bob.expect("FAIL INVITE BANNED " + room + " carol")
	bob.expect(" 367 bob " + room + " carol!*@* bob ")
	bob.expect(" 368 bob " + room)
	bob.expect("FAIL MODE CANNOT_BAN " + room + " bob")
	bob.send("MODE " + room + " -b carol")
	bob.expect("MODE " + room + " -b carol!*@*")
	carol.join(room)

	// Made private: those in it stay, everyone hears it, and nobody new
	// gets in uninvited; LIST no longer shows it.
	bob.send("MODE " + room + " +i")
	carol.expect("bob!bob@user/bob MODE " + room + " +i")
	bob.expect("MODE " + room + " +i")
	bob.send("MODE " + room + " +i") // already: nothing
	bob.send("MODE " + room)
	bob.expect(" 324 bob "+room+" :+int", "MODE "+room+" +i")
	dave.send("JOIN "+room, "LIST")
	dave.expect(" 473 dave " + room)
	dave.expect(" 323 ", room)
	carol.send("PRIVMSG " + room + " :still in")
	bob.expect(":still in")

	// Public again.
	bob.send("MODE " + room + " -i")
	carol.expect("MODE " + room + " -i")
	dave.join(room)
	dave.send("LIST")
	dave.expect(" 322 dave " + room + " 3 ")
}

// TestHistoryStartsAtJoin — a member reads what was said from when they
// joined, and LATEST fills its limit past the room's other entries.
func TestHistoryStartsAtJoin(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(roomRules)
	alice, bob, carol := h.dial("alice"), h.dial("bob"), h.dial("carol")
	alice.signIn("alice", h.token("a", "chat-app"), "echo-message")
	bob.signIn("bob", h.token("b", "chat-app"), "batch", "draft/chathistory")
	carol.signIn("carol", h.token("c", "chat-app"))
	room := alice.makeRoom("#history", "private")
	alice.join(room)
	for _, s := range []string{"one", "two"} {
		alice.send("PRIVMSG " + room + " :" + s)
		alice.expect(":" + s)
	}
	alice.send("INVITE bob " + room)
	bob.expect("INVITE bob " + room)
	bob.join(room)
	alice.send("PRIVMSG " + room + " :three")
	alice.send("TOPIC " + room + " :a topic")
	alice.send("INVITE carol " + room)
	carol.expect("INVITE carol " + room)
	carol.join(room)
	alice.send("KICK " + room + " carol")
	alice.send("MODE " + room + " -i")
	alice.send("PRIVMSG "+room+" :four", "PRIVMSG "+room+" :five")
	bob.expect("PRIVMSG " + room + " :five")

	bob.send("CHATHISTORY LATEST " + room + " * 3")
	bob.expect("BATCH +")
	bob.expect(":three", "one", "two")
	bob.expect(":four")
	bob.expect(":five")
	bob.expect("BATCH -", "TOPIC", "KICK", "MODE")
	bob.send("CHATHISTORY LATEST " + room + " * 50")
	bob.expect("BATCH +")
	bob.expect(":three", "one", "two")
	bob.expect("BATCH -")
}

// TestOutsiderLearnsOnlyTheName — that a private room's name is taken is
// all anyone not in it can learn: every command about what is in it
// answers as it does for a name nobody made, and runs nothing, and a
// JOIN is refused without a run.
func TestOutsiderLearnsOnlyTheName(t *testing.T) {
	h, a, b := newClusterHarness(t)
	h.setRules(roomRules)
	alice := h.dialTo(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	room := alice.makeRoom("#secret", "private")
	alice.join(room)
	h.written(a)

	// erin is in it on b, so b has the channel; bob is invited; carol was
	// removed; dave never had anything to do with it.
	erin, bob, carol, dave := h.dialTo(b, "erin"), h.dialTo(b, "bob"), h.dialTo(b, "carol"), h.dialTo(b, "dave")
	erin.signIn("erin", h.token("e", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	carol.signIn("carol", h.token("c", "chat-app"))
	dave.signIn("dave", h.token("d", "chat-app"))
	for _, p := range []*testClient{erin, carol, bob} {
		alice.send("INVITE " + p.name + " " + room)
		p.expect("INVITE " + p.name + " " + room)
	}
	erin.join(room)
	carol.join(room)
	erin.send("PRIVMSG " + room + " :the hidden thing")
	alice.expect(":the hidden thing")
	alice.send("TOPIC " + room + " :hidden topic")
	erin.expect("hidden topic")
	alice.send("KICK " + room + " carol")
	carol.expect("KICK " + room + " carol")
	erin.expect("KICK " + room + " carol")

	const fresh = "#nobody-made-this"
	about := func(r string) []string {
		return []string{
			"NAMES " + r, "WHO " + r, "WHOIS " + r, "TOPIC " + r, "TOPIC " + r + " :mine now", "MODE " + r,
			"MODE " + r + " b", "MODE " + r + " -i", "LIST", "CHATHISTORY LATEST " + r + " * 10",
			"CHATHISTORY TARGETS timestamp=2000-01-01T00:00:00Z timestamp=2100-01-01T00:00:00Z 50",
			"PRIVMSG " + r + " :hi", "NOTICE " + r + " :hi", "INVITE dave " + r, "KICK " + r + " erin",
			"MARKREAD " + r, "MARKREAD " + r + " timestamp=2026-01-01T00:00:00.000Z", "PART " + r,
		}
	}
	runs := len(h.events)
	for _, p := range []*testClient{dave, carol, bob} {
		real, made := p.probe(about(room), room), p.probe(about(fresh), fresh)
		if strings.Join(real, "\n") != strings.Join(made, "\n") {
			t.Errorf("%s: about the room:\n%s\nabout a made-up name:\n%s",
				p.name, strings.Join(real, "\n"), strings.Join(made, "\n"))
		}
		for _, l := range real {
			if strings.Contains(l, "hidden") || strings.Contains(l, "secret") || strings.Contains(l, "erin") && !strings.Contains(l, "KICK") {
				t.Errorf("%s learned something: %s", p.name, l)
			}
		}
	}
	for _, p := range []*testClient{dave, carol} {
		p.send("JOIN " + room)
		p.expect(" 473 " + p.name + " " + room + " :Cannot join channel (+i)")
	}
	h.mu.Lock()
	ran := h.events[runs:]
	h.mu.Unlock()
	if len(ran) != 0 {
		t.Errorf("runs for outsiders: %v", ran)
	}
	erin.quiet()
}

// TestKickAcrossNodes — a removal reaches every connection, on every
// node, once: a KICK, and no PART or QUIT to go with it. A node that
// lost the kick's frame hears it in order, when the next line shows the
// gap or the relay says frames were lost.
func TestKickAcrossNodes(t *testing.T) {
	for _, lose := range []string{"", "gap", "missed"} {
		t.Run("lost="+lose, func(t *testing.T) {
			h, a, b := newClusterHarness(t)
			h.setRules(roomRules)
			alice, bobA := h.dialTo(a, "alice"), h.dialTo(a, "bob")
			alice.signIn("alice", h.token("a", "chat-app"))
			bobA.signIn("bob", h.token("b", "chat-app"))
			room := alice.makeRoom("#club", "private")
			alice.join(room)
			h.written(a)
			bobB, carol := h.dialTo(b, "bob"), h.dialTo(b, "carol")
			bobB.signIn("bob", h.token("b", "chat-app"))
			carol.signIn("carol", h.token("c", "chat-app"))
			alice.send("INVITE bob "+room, "INVITE carol "+room)
			bobA.expect("INVITE bob " + room)
			bobB.expect("INVITE bob " + room)
			carol.expect("INVITE carol " + room)
			bobA.join(room)
			bobB.join(room)
			carol.join(room)
			alice.expect("carol!carol@user/carol JOIN " + room)

			if lose != "" {
				dropped := false
				h.hub.setRule(func(from, to string, fr frame) hubVerdict {
					if from == a.cl.inst && to == b.cl.inst && fr.Kind == frameMsg && fr.Type == typeKick && !dropped {
						dropped = true
						return drop
					}
					return pass
				})
			}
			alice.send("KICK " + room + " bob :out")
			kick := "alice!alice@user/alice KICK " + room + " bob :out"
			alice.expect(kick)
			bobA.expect(kick)
			switch lose {
			case "gap":
				alice.send("PRIVMSG " + room + " :after")
			case "missed":
				time.Sleep(50 * time.Millisecond)
				h.hub.missed(b)
			}
			bobB.expect(kick, "after")
			carol.expect(kick, "PART", "QUIT")
			if lose == "gap" {
				carol.expect(":after", "PART", "QUIT")
			}
			for _, c := range []*testClient{alice, bobA, bobB, carol} {
				c.quietFor(300 * time.Millisecond)
			}
			bobB.send("PRIVMSG " + room + " :still?")
			bobB.expect(" 404 bob " + room)
			carol.send("NAMES " + room)
			carol.expect(" 353 carol = "+room+" :alice carol", "bob")
		})
	}
}

// TestDeleteGhost — a node that never heard a room was deleted finds out
// when one of its members writes, when the relay says frames were lost,
// or when someone there joins a room made since with the same name; and a
// ghost's write never reaches the log of the room, old or new.
func TestDeleteGhost(t *testing.T) {
	for _, how := range []string{"write", "missed", "reuse", "rejoin"} {
		t.Run(how, func(t *testing.T) {
			h, a, b := newClusterHarness(t)
			h.setRules(roomRules)
			alice, oper := h.dialTo(a, "alice"), h.dialTo(a, "oper")
			alice.signIn("alice", h.token("a", "chat-app"), "echo-message")
			oper.signIn("oper", h.token("o", "chat-app"))
			room := alice.makeRoom("#doomed", "private")
			alice.join(room)
			h.written(a)
			bob, dave := h.dialTo(b, "bob"), h.dialTo(b, "dave")
			bob.signIn("bob", h.token("b", "chat-app"))
			dave.signIn("dave", h.token("d", "chat-app"))
			alice.send("INVITE bob " + room)
			bob.expect("INVITE bob " + room)
			bob.join(room)
			alice.expect("JOIN " + room)

			h.hub.setRule(func(from, _ string, fr frame) hubVerdict {
				if from == a.cl.inst && fr.Kind == frameMsg {
					return drop
				}
				return pass
			})
			oper.send("ROOM DELETE " + room)
			oper.expect("ROOM DELETED " + room)
			alice.expect("KICK " + room + " alice :This room was deleted")
			bob.quietFor(200 * time.Millisecond)
			ref := chanRef("t1", chanID(room))
			if how == "reuse" || how == "rejoin" {
				alice.makeRoom(room, "public")
				alice.join(room)
				alice.send("PRIVMSG " + room + " :the new room")
				alice.expect(":the new room")
			}

			switch how {
			case "write", "reuse":
				bob.send("PRIVMSG " + room + " :anyone?")
				bob.expect("KICK " + room + " bob :This room was deleted")
				bob.expect(" 404 bob " + room)
			case "missed":
				h.hub.missed(b)
				bob.expect("KICK " + room + " bob :This room was deleted")
			case "rejoin":
				dave.join(room)
				alice.expect("dave!dave@user/dave JOIN " + room)
				bob.expect("KICK " + room + " bob :This room was deleted")
				bob.send("PRIVMSG " + room + " :anyone?")
				bob.expect(" 404 bob " + room)
			}
			alice.quietFor(200 * time.Millisecond)
			head, ok, _ := b.logs.Stat(context.Background(), ref)
			if how == "write" || how == "missed" {
				if ok {
					t.Error("the ghost made the room's log again")
				}
				bob.send("JOIN " + room)
				bob.expect(" 474 bob " + room + " :Cannot join channel: no room by that name")
				return
			}
			if !ok || head.HighSeq != 1 {
				t.Errorf("the new room's log: %+v, ok=%v; want only its own line", head, ok)
			}
		})
	}
}

// TestJoinRacesKick — a member removed while their JOIN is on its way in
// doesn't get in.
func TestJoinRacesKick(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(roomRules)
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	room := alice.makeRoom("#race", "private")
	alice.join(room)
	alice.send("INVITE bob " + room)
	bob.expect("INVITE bob " + room)
	bob.join(room)
	bob.send("PART " + room)
	bob.expect("PART " + room)

	// The JOIN's run is where the removal lands: after its first read of
	// the room, before it is let in.
	h.setRules(func(facts map[string]any) (map[string]any, error) {
		if facts["cmd"] == "JOIN" && facts["account"] == "bob" {
			if err := h.srv.network("t1").removeMember(context.Background(), room, "bob", "alice", "raced"); err != nil {
				return nil, err
			}
		}
		return roomRules(facts)
	})
	bob.send("JOIN " + room)
	bob.expect(" 403 bob "+room, "JOIN "+room)
	alice.expect("KICK " + room + " bob :raced")
	alice.quiet()
}

// TestLastMemberKickedThenRejoin — removing a node's last member stops
// its channel there, and it starts again cleanly when they come back.
func TestLastMemberKickedThenRejoin(t *testing.T) {
	h, a, b := newClusterHarness(t)
	h.setRules(roomRules)
	alice := h.dialTo(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"), "echo-message")
	room := alice.makeRoom("#again", "private")
	alice.join(room)
	h.written(a)
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	alice.send("INVITE bob " + room)
	bob.expect("INVITE bob " + room)
	bob.join(room)
	alice.send("PRIVMSG " + room + " :first")
	bob.expect(":first")

	alice.send("KICK " + room + " bob")
	bob.expect("KICK " + room + " bob")
	n := b.network("t1")
	n.mu.Lock()
	left := n.channels[room]
	n.mu.Unlock()
	if left != nil {
		t.Fatal("b kept a channel nobody is in")
	}

	alice.send("INVITE bob " + room)
	bob.expect("INVITE bob " + room)
	bob.join(room)
	alice.send("PRIVMSG " + room + " :second")
	bob.expect(":second", "first")
	bob.quiet()
}

// linkOf has c make an invitation link to room, open for 30 days from
// now, and returns its code.
func (c *testClient) linkOf(room string, now func() time.Time) string {
	c.t.Helper()
	c.send("ROOM LINK " + room)
	f := strings.Fields(c.expect(" ROOM LINK " + room + " "))
	if len(f) != 6 || !inviteCode(f[4]) {
		c.t.Fatalf("a link: %q", f)
	}
	exp, err := strconv.ParseInt(f[5], 10, 64)
	if left := time.Unix(exp, 0).Sub(now()); err != nil || left < linkTTL-time.Minute || left > linkTTL {
		c.t.Fatalf("a link's expiry: %q", f[5])
	}
	return f[4]
}

// TestALinkToAFullRoom — a link lets in nobody past the room's people
// (its failsafe, lowered here to 3: alice, the link, and bob).
func TestALinkToAFullRoom(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.limits.people, s.limits.recordPeople = 3, 3 })
	h.setRules(roomRules)
	alice, bob, carol := h.dial("alice"), h.dial("bob"), h.dial("carol")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	carol.signIn("carol", h.token("c", "chat-app"))
	room := alice.makeRoom("#club", "private")
	token := alice.linkOf(room, h.srv.now)
	bob.send("ROOM REDEEM " + token)
	bob.expect("ROOM REDEEMED " + room + " alice private")
	carol.send("ROOM REDEEM " + token)
	carol.expect("FAIL ROOM ROOM_FULL REDEEM " + room + " :That room is full")
	if d := roomOf(h, h.srv, room); d.people() != 3 || d.invited("carol") {
		t.Fatalf("the room after: %+v", d)
	}
}

// TestInvitationLinks — a room's owner makes links; each brings in
// anyone who has it, for 30 days, unless revoked, and never a banned one;
// deleting the room closes them. A token is said once, and is in no run
// and no log.
func TestInvitationLinks(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.limits.links = 5 })
	var skew atomic.Int64
	h.srv.now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	h.setRules(roomRules)
	alice, bob, carol, dave, erin, oper := h.dial("alice"), h.dial("bob"), h.dial("carol"), h.dial("dave"), h.dial("erin"), h.dial("oper")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	carol.signIn("carol", h.token("c", "chat-app"))
	dave.signIn("dave", h.token("d", "chat-app"))
	erin.signIn("erin", h.token("e", "chat-app"))
	oper.signIn("oper", h.token("o", "chat-app"))
	room := alice.makeRoom("#club", "private")
	alice.join(room)
	alice.send("INVITE bob " + room)
	bob.expect("INVITE bob " + room)
	bob.join(room)

	// Only a member asks, and only with the stack's allow.
	carol.send("ROOM LINK " + room)
	carol.expect("FAIL ROOM NOT_MEMBER LINK " + room)
	bob.send("ROOM LINK " + room)
	bob.expect("FAIL ROOM NOT_ALLOWED LINK " + room + " :You can't make a link to this room: only its owner can")
	token := alice.linkOf(room, h.srv.now)
	if runs := h.eventsWith("ROOM"); runs[len(runs)-1]["verb"] != "LINK" || runs[len(runs)-1]["links"] != float64(0) ||
		runs[len(runs)-1]["members"] != float64(2) {
		t.Fatalf("LINK's run: %v", runs[len(runs)-1])
	}
	if d := roomOf(h, h.srv, room); len(d.Links) != 1 || d.people() != 3 {
		t.Fatalf("the record: %+v", d)
	}

	// Anyone with it comes in by it, whatever case it's typed in, and
	// it stays open.
	carol.send("ROOM REDEEM " + strings.ToUpper(token))
	carol.expect("alice!alice@user/alice INVITE carol " + room)
	carol.expect("ROOM REDEEMED " + room + " alice private")
	carol.join(room)
	alice.expect("carol!carol@user/carol JOIN " + room)
	erin.send("ROOM REDEEM " + token)
	erin.expect("alice!alice@user/alice INVITE erin " + room)
	erin.expect("ROOM REDEEMED " + room + " alice private")
	for _, l := range []string{"nonsense", strings.Repeat("a", 26), "nobody-" + strings.Join(inviteWords[:3], "-")} {
		dave.send("ROOM REDEEM " + l)
		dave.expect("FAIL ROOM INVALID_LINK REDEEM :That invitation link was revoked or has expired")
	}
	if d := roomOf(h, h.srv, room); len(d.Links) != 1 || d.people() != 5 {
		t.Fatalf("taken twice: %+v", d)
	}

	// Revoked, they let nobody in.
	l1, l2 := alice.linkOf(room, h.srv.now), alice.linkOf(room, h.srv.now)
	alice.send("ROOM REVOKE " + room)
	alice.expect("ROOM REVOKED " + room + " 3")
	alice.send("ROOM REVOKE " + room)
	alice.expect("ROOM REVOKED " + room + " 0")
	dave.send("ROOM REDEEM "+token, "ROOM REDEEM "+l1, "ROOM REDEEM "+l2)
	dave.expect("FAIL ROOM INVALID_LINK REDEEM")
	dave.expect("FAIL ROOM INVALID_LINK REDEEM")
	dave.expect("FAIL ROOM INVALID_LINK REDEEM")

	// Expired, the same. (The clock stays a month on.)
	l3 := alice.linkOf(room, h.srv.now)
	skew.Store(int64(linkTTL + time.Minute))
	dave.send("ROOM REDEEM " + l3)
	dave.expect("FAIL ROOM INVALID_LINK REDEEM")

	// Banned, nobody gets in by one; someone in the room already is told
	// so.
	l4 := alice.linkOf(room, h.srv.now)
	alice.send("MODE " + room + " +b dave")
	alice.expect("MODE " + room + " +b dave!*@*")
	dave.send("ROOM REDEEM " + l4)
	dave.expect("FAIL ROOM BANNED REDEEM " + room + " :You're banned from that room")
	bob.send("ROOM REDEEM " + l4)
	bob.expect("ROOM REDEEMED " + room + " alice private")
	if d := roomOf(h, h.srv, room); len(d.Links) != 1 { // l4; l3, expired, dropped by the ban's change
		t.Fatalf("after a ban: %+v", d.Links)
	}

	// At most the failsafe's links open at once (lowered here to 5).
	alice.send("ROOM REVOKE " + room)
	alice.expect("ROOM REVOKED " + room)
	for range h.cfg.limits.links {
		alice.linkOf(room, h.srv.now)
	}
	alice.send("ROOM LINK " + room)
	alice.expect("FAIL ROOM TOO_MANY_LINKS LINK " + room)
	alice.send("ROOM REVOKE " + room)
	alice.expect("ROOM REVOKED " + room + " 5")

	// Deleted, its room takes its links with it; made again, the name
	// has none.
	l5 := alice.linkOf(room, h.srv.now)
	oper.send("ROOM DELETE " + room)
	oper.expect("ROOM DELETED " + room)
	if _, found, _ := h.srv.kv.Get(context.Background(), "t1", clusterNS, linkKey(linkHash(l5))); found {
		t.Fatal("a deleted room's link is still kept")
	}
	dave.makeRoom(room, "public")
	dave.send("ROOM REDEEM " + l5)
	dave.expect("FAIL ROOM INVALID_LINK REDEEM")

	// No token is in a run's facts, or in the log.
	h.mu.Lock()
	events := strings.Join(h.events, "\n")
	h.mu.Unlock()
	for _, tok := range []string{token, l1, l2, l3, l4, l5} {
		if strings.Contains(events, tok) {
			t.Errorf("a token is in a run")
		}
		for _, e := range h.logs.All() {
			if strings.Contains(e.Message, tok) || strings.Contains(fmt.Sprint(e.ContextMap()), tok) {
				t.Errorf("a token is in the log: %s", e.Message)
			}
		}
	}
}
