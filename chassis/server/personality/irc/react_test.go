package irc

import (
	"strings"
	"testing"
)

// reactRules is redactRules, plus reacting: anyone, to anything they
// can see.
func reactRules(facts map[string]any) (map[string]any, error) {
	if facts["cmd"] == "REACT" {
		return map[string]any{"action": "allow"}, nil
	}
	return redactRules(facts)
}

// react sends a reaction (or, off, takes one back) to the message id.
func (c *testClient) react(target, id, r string, off bool) {
	c.t.Helper()
	tag := "+draft/react"
	if off {
		tag = "+draft/unreact"
	}
	c.send("@+draft/reply=" + id + ";" + tag + "=" + r + " TAGMSG " + target)
}

// heardReact checks a TAGMSG line is from who, to target, about the
// message id, with r taken back or not, and has its own msgid.
func heardReact(t *testing.T, l, who, target, id, r string, off bool) {
	t.Helper()
	k, other := "+draft/react", "+draft/unreact"
	if off {
		k, other = other, k
	}
	if !strings.HasSuffix(l, " :"+who+"!"+who+"@user/"+who+" TAGMSG "+target) ||
		tag(l, "+draft/reply") != id || tag(l, k) != r || tag(l, other) != "" || tag(l, "msgid") == "" {
		t.Errorf("heard %q, want %s's %s %s to %s in %s", l, who, k, r, id, target)
	}
}

// TestReact — anyone in a channel reacts to a message, and takes it back:
// the stack is asked, without the reaction or the text, and must allow;
// everyone who can be told is, and history plays it back after the
// message.
func TestReact(t *testing.T) {
	h := newHarness(t, nil)
	alice, bob, carol := h.dial("alice"), h.dial("bob"), h.dial("carol")
	alice.signIn("alice", h.token("a", "chat-app"), append(redactCaps, "account-tag")...)
	bob.signIn("bob", h.token("b", "chat-app"), redactCaps...)
	carol.signIn("carol", h.token("c", "chat-app"), "server-time") // no message-tags
	for _, c := range []*testClient{alice, bob, carol} {
		c.join("#lobby")
	}
	id := alice.say("#lobby", "a secret plan")
	bob.expect("PRIVMSG #lobby :a secret plan")
	carol.expect("PRIVMSG #lobby :a secret plan")
	lobby := chanRef("t1", chanID("#lobby"))

	// No verdict: refused. The stack was asked, with what it needs.
	bob.react("#lobby", id, "👍", false)
	bob.expect("FAIL TAGMSG REACT_FORBIDDEN #lobby " + id)
	runs := h.eventsWith("REACT")
	if len(runs) != 1 {
		t.Fatalf("%d REACT runs, want 1", len(runs))
	}
	f := runs[0]
	if f["channel"] != "#lobby" || f["own"] != false || f["author"] != "alice" || f["account"] != "bob" ||
		f["off"] != false || f["room"] != false || f["age"] == nil {
		t.Errorf("the run's facts = %v", f)
	}
	for k, v := range f {
		if s, _ := v.(string); strings.Contains(s, "👍") || strings.Contains(s, "secret") {
			t.Errorf("the run was told %s = %v", k, v)
		}
	}
	alice.heardNo("TAGMSG")

	h.setRules(reactRules)
	bob.react("#lobby", id, "👍", false)
	heardReact(t, bob.expect(" TAGMSG "), "bob", "#lobby", id, "👍", false) // echo-message
	l := alice.expect(" TAGMSG ")
	heardReact(t, l, "bob", "#lobby", id, "👍", false)
	if tag(l, "time") == "" || tag(l, "account") != "bob" {
		t.Errorf("alice heard %q, without its time or account", l)
	}
	carol.heardNo("TAGMSG")
	bob.react("#lobby", id, "👍", true)
	heardReact(t, alice.expect(" TAGMSG "), "bob", "#lobby", id, "👍", true)
	bob.expect(" TAGMSG ")
	alice.react("#lobby", id, "🎉", false) // her own: as anyone's
	heardReact(t, bob.expect(" TAGMSG "), "alice", "#lobby", id, "🎉", false)
	alice.expect(" TAGMSG ")

	// History has them, after the message, in order; the log, no "to".
	got := bob.history("#lobby", "*")
	var said []string
	for _, l := range got {
		switch {
		case strings.Contains(l, "PRIVMSG"):
			said = append(said, "said")
		case strings.Contains(l, "TAGMSG"):
			said = append(said, tag(l, "+draft/react")+tag(l, "+draft/unreact"))
		}
	}
	if strings.Join(said, " ") != "said 👍 👍 🎉" {
		t.Errorf("bob's history: %v\n%s", said, strings.Join(got, "\n"))
	}
	reacts := 0
	for _, e := range h.logOf(lobby) {
		if e.Type == typeReact {
			reacts++
			if strings.Contains(string(e.Data), `"to"`) {
				t.Errorf("a reaction with a to: %s", e.Data)
			}
		}
	}
	if reacts != 3 {
		t.Errorf("%d reactions in the log, want 3", reacts)
	}

	// Muted, bob is heard by neither of alice's connections, live or in
	// history; nor is that told to him.
	h.setRules(func(facts map[string]any) (map[string]any, error) {
		if facts["cmd"] == "PEOPLE" {
			return map[string]any{"action": "allow"}, nil
		}
		return reactRules(facts)
	})
	alice.send("PEOPLE MUTE bob")
	alice.expect(" PEOPLE MUTE bob")
	bob.react("#lobby", id, "👀", false)
	bob.expect(" TAGMSG ")
	alice.heardNo("👀")
	if got := strings.Join(alice.history("#lobby", "*"), "\n"); strings.Contains(got, "👀") {
		t.Errorf("alice's history has a muted reaction:\n%s", got)
	}
	alice.send("PEOPLE CLEAR bob")
	alice.expect(" PEOPLE CLEAR bob")

	// What names nothing that can be reacted to: one answer, and no run.
	ran := len(h.eventsWith("REACT"))
	reaction := msgid(chanID("#lobby"), 0, int64(len(h.logOf(lobby))))
	for why, mid := range map[string]string{
		"garbage":         "nope",
		"another channel": msgid(chanID("#elsewhere"), 0, 1),
		"a reaction":      reaction,
	} {
		bob.react("#lobby", mid, "👍", false)
		if l := bob.expect("FAIL TAGMSG"); l != ":chat.example FAIL TAGMSG UNKNOWN_MSGID #lobby "+mid+" :No such message" {
			t.Errorf("%s: %q", why, l)
		}
	}
	gone := alice.say("#lobby", "regretted")
	alice.send("REDACT #lobby " + gone)
	alice.expect(" REDACT #lobby " + gone)
	bob.react("#lobby", gone, "👍", false)
	bob.expect("FAIL TAGMSG UNKNOWN_MSGID #lobby " + gone)
	if n := len(h.eventsWith("REACT")); n != ran {
		t.Errorf("%d runs for msgids that name nothing", n-ran)
	}

	// What can't be a reaction; what is no reaction at all, unanswered.
	for _, r := range []string{`two\swords`, strings.Repeat("x", reactLen+1), `a\nb`} {
		bob.react("#lobby", id, r, false)
		bob.expect("FAIL TAGMSG INVALID_REACTION #lobby " + id)
	}
	bob.send("@+typing=active TAGMSG #lobby", "@+draft/reply="+id+" TAGMSG #lobby",
		"@+draft/reply="+id+";+draft/react=a;+draft/unreact=a TAGMSG #lobby")
	bob.heardNo("TAGMSG")
	alice.heardNo("TAGMSG")

	// Only in a channel you're in, by a client that asked for tags.
	erin := h.dial("erin")
	erin.signIn("erin", h.token("e", "chat-app"), redactCaps...)
	erin.react("#lobby", id, "👍", false)
	erin.expect("FAIL TAGMSG INVALID_TARGET #lobby")
	carol.react("#lobby", id, "👍", false)
	carol.expect(" 421 carol TAGMSG ")
	bob.send("TAGMSG")
	bob.expect(" 461 bob TAGMSG ")

	// The server says which tags it passes on.
	if w := strings.Join(h.dial("dave").welcome("dave", h.token("d", "chat-app")), "\n"); !strings.Contains(w, " "+clientTagDeny+" ") {
		t.Errorf("no %s in the welcome:\n%s", clientTagDeny, w)
	}
}

// welcome signs in as signIn does, and returns what the server said from
// 001 to the end of its welcome.
func (c *testClient) welcome(nick, token string) []string {
	c.t.Helper()
	c.send("CAP LS 302", "CAP REQ sasl", "NICK "+nick, "USER "+nick+" s e :chat")
	c.expect("CAP * LS")
	c.expect("CAP ")
	c.send("AUTHENTICATE PLAIN")
	c.expect("AUTHENTICATE +")
	c.send(plain(nick, token)...)
	c.expect(" 903 ")
	c.send("CAP END")
	out := []string{c.expect(" 001 ")}
	for !strings.Contains(out[len(out)-1], " 422 ") {
		out = append(out, c.line())
	}
	return out
}

// TestReactInRoom — nobody can react to, or hear of reactions to, what
// was said before they joined.
func TestReactInRoom(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(reactRules)
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"), redactCaps...)
	bob.signIn("bob", h.token("b", "chat-app"), redactCaps...)
	room := alice.makeRoom("#plans", "private")
	alice.join(room)
	early := alice.say(room, "said before anyone came")
	alice.send("INVITE bob " + room)
	bob.expect("INVITE bob " + room)
	bob.join(room)
	later := alice.say(room, "said after")
	bob.expect("PRIVMSG " + room + " :said after")

	ran := len(h.eventsWith("REACT"))
	bob.react(room, early, "👍", false)
	bob.expect("FAIL TAGMSG UNKNOWN_MSGID " + room + " " + early)
	if n := len(h.eventsWith("REACT")); n != ran {
		t.Error("a run for a msgid from before the asker joined")
	}
	alice.react(room, early, "🎉", false)
	alice.expect(" TAGMSG " + room)
	bob.heardNo("🎉")
	bob.react(room, later, "👍", false)
	heardReact(t, alice.expect(" TAGMSG "), "bob", room, later, "👍", false)
	runs := h.eventsWith("REACT")
	f := runs[len(runs)-1]
	if f["room"] != true || f["private"] != true || f["owner"] != false || f["own"] != false {
		t.Errorf("the run's facts = %v", f)
	}
	got := strings.Join(bob.history(room, "*"), "\n")
	if strings.Contains(got, "🎉") || !strings.Contains(got, "👍") {
		t.Errorf("bob's history:\n%s", got)
	}
}

// TestReactDirect — in a conversation, either reacts to either's
// messages; both accounts' connections hear it, to the other.
func TestReactDirect(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(reactRules)
	alice, again, bob, carol := h.dial("alice"), h.dial("alice-again"), h.dial("bob"), h.dial("carol")
	alice.signIn("alice", h.token("a", "chat-app"), redactCaps...)
	again.signIn("alice", h.token("a", "chat-app"), redactCaps...)
	bob.signIn("bob", h.token("b", "chat-app"), redactCaps...)
	carol.signIn("carol", h.token("c", "chat-app"), redactCaps...)

	hi := alice.say("bob", "lunch?")
	bob.expect("PRIVMSG bob :lunch?")
	again.expect("PRIVMSG bob :lunch?")

	bob.react("alice", hi, "👍", false)
	for _, c := range []*testClient{bob, alice, again} {
		heardReact(t, c.expect(" TAGMSG "), "bob", "alice", hi, "👍", false)
	}
	f := h.eventsWith("REACT")[0]
	if f["direct"] != true || f["target"] != "alice" || f["own"] != false || f["author"] != "alice" || f["channel"] != nil {
		t.Errorf("the run's facts = %v", f)
	}
	alice.react("bob", hi, "😂", false)
	for _, c := range []*testClient{alice, again, bob} {
		heardReact(t, c.expect(" TAGMSG "), "alice", "bob", hi, "😂", false)
	}
	for _, e := range h.logOf(dmRef("t1", convoID("alice", "bob"))) {
		if e.Type == typeReact && strings.Contains(string(e.Data), `"to"`) {
			t.Errorf("the log has %s %s", e.Type, e.Data)
		}
	}
	for c, peer := range map[*testClient]string{alice: "bob", bob: "alice"} {
		got := strings.Join(c.history(peer, "*"), "\n")
		if !strings.Contains(got, ":bob!bob@user/bob TAGMSG alice") || !strings.Contains(got, ":alice!alice@user/alice TAGMSG bob") {
			t.Errorf("%s's history with %s:\n%s", c.name, peer, got)
		}
	}

	// A conversation is its two accounts'.
	carol.send("@+draft/reply="+hi+";+draft/react=x TAGMSG bob", "@+draft/reply="+hi+";+draft/react=x TAGMSG carol")
	carol.expect("FAIL TAGMSG UNKNOWN_MSGID bob " + hi)
	carol.expect("FAIL TAGMSG INVALID_TARGET carol")
}

// TestReactAcrossNodes — a reaction on one node is heard on the other, in
// the log's order, also when its frame is lost; and by a session that
// was moving between nodes when it was made.
func TestReactAcrossNodes(t *testing.T) {
	h, a, b := newClusterHarness(t)
	h.setRules(reactRules)
	alice := h.dialHeld(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"), redactCaps...)
	alice.join("#lobby")
	h.written(a)
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"), redactCaps...)
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	bInst := b.cl.inst

	one := alice.say("#lobby", "one")
	bob.expect("PRIVMSG #lobby :one")
	bob.react("#lobby", one, "👍", false)
	heardReact(t, alice.expect(" TAGMSG "), "bob", "#lobby", one, "👍", false)

	// Its frame lost: read from the log once the next message shows the
	// gap, and heard before it.
	h.hub.setRule(func(from, _ string, fr frame) hubVerdict {
		if from == bInst && fr.Kind == frameMsg && fr.Type == typeReact {
			return drop
		}
		return pass
	})
	bob.react("#lobby", one, "🎉", false)
	bob.expect("🎉")
	bob.say("#lobby", "two")
	alice.expect("🎉", "two")
	alice.expect("PRIVMSG #lobby :two")

	// In a conversation, across the nodes.
	carol := h.dialTo(a, "carol")
	carol.signIn("carol", h.token("c", "chat-app"), redactCaps...)
	hi := carol.say("bob", "hi")
	bob.expect("PRIVMSG bob :hi")
	bob.react("carol", hi, "👋", false)
	heardReact(t, carol.expect(" TAGMSG "), "bob", "carol", hi, "👋", false)
	bob.expect(" TAGMSG ")

	// Said while alice moves, between the nodes, in the channel and in
	// her conversation with bob: the node she moves to says both.
	h.hub.setRule(nil)
	dm := bob.say("alice", "dm")
	alice.expect("PRIVMSG alice :dm")
	h.written(a)
	h.drain(a)
	alice.wasReleased()
	bob.react("#lobby", one, "👀", false)
	bob.expect("👀")
	bob.react("alice", dm, "✅", false)
	bob.expect("✅")
	alice.resumeOn(b)
	heardReact(t, alice.expect("👀", "ERROR", " 001 "), "bob", "#lobby", one, "👀", false)
	heardReact(t, alice.expect("✅", "ERROR"), "bob", "alice", dm, "✅", false)
}
