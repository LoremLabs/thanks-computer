package irc

import (
	"context"
	"strings"
	"testing"

	"github.com/loremlabs/thanks-computer/chassis/notebook"
)

// redactRules is roomRules and direct messages, plus deleting: anyone
// their own messages, and a room's owner anyone's in it.
func redactRules(facts map[string]any) (map[string]any, error) {
	if facts["cmd"] == "REDACT" {
		if facts["own"] == true || (facts["room"] == true && facts["owner"] == true) {
			return map[string]any{"action": "allow"}, nil
		}
		return nil, nil
	}
	if facts["direct"] == true {
		return map[string]any{"action": "allow"}, nil
	}
	return roomRules(facts)
}

// The caps of a client that deletes, and of one from before it.
var (
	redactCaps = []string{"echo-message", "message-tags", "server-time", "batch", "draft/chathistory", "draft/message-redaction"}
	oldCaps    = []string{"echo-message", "message-tags", "server-time", "batch", "draft/chathistory"}
)

// say sends text to target and returns its msgid, from the echo.
func (c *testClient) say(target, text string) string {
	c.t.Helper()
	c.send("PRIVMSG " + target + " :" + text)
	return tag(c.expect("PRIVMSG "+target+" :"+text), "msgid")
}

// heardNo checks that nothing with word in it has arrived by the time the
// server answers a PING: what a delivery on this node would have queued
// first.
func (c *testClient) heardNo(word string) {
	c.t.Helper()
	c.send("PING :heard-no")
	for {
		l := c.line()
		if strings.Contains(l, "PONG") && strings.Contains(l, "heard-no") {
			return
		}
		if strings.Contains(l, word) {
			c.t.Fatalf("%s: heard %q", c.name, l)
		}
	}
}

// logOf reads a whole log, as it is kept.
func (h *harness) logOf(ref notebook.Ref) []notebook.Entry {
	h.t.Helper()
	res, err := h.srv.logs.Read(context.Background(), notebook.ReadReq{Ref: ref, Limit: 1000})
	if err != nil {
		h.t.Fatal(err)
	}
	return res.Entries
}

// history asks for a target's latest lines and returns the batch's.
func (c *testClient) history(target, ref string) []string {
	c.t.Helper()
	c.send("CHATHISTORY LATEST " + target + " " + ref + " 50")
	c.expect("BATCH +")
	var out []string
	for {
		l := c.line()
		if strings.Contains(l, " BATCH -") {
			return out
		}
		out = append(out, l)
	}
}

// TestRedact — a message's author deletes it: the stack is asked, without
// its text, and must allow; the text leaves the log; everyone in the
// channel who can be told is, and history has it no more.
func TestRedact(t *testing.T) {
	h := newHarness(t, nil)
	alice, bob, carol := h.dial("alice"), h.dial("bob"), h.dial("carol")
	alice.signIn("alice", h.token("a", "chat-app"), redactCaps...)
	bob.signIn("bob", h.token("b", "chat-app"), redactCaps...)
	carol.signIn("carol", h.token("c", "chat-app"), oldCaps...)
	for _, c := range []*testClient{alice, bob, carol} {
		c.join("#lobby")
	}
	alice.say("#lobby", "before")
	id := alice.say("#lobby", "a secret")
	alice.say("#lobby", "after")
	theirs := bob.say("#lobby", "bob's own")
	carol.expect("PRIVMSG #lobby :bob's own")
	lobby := chanRef("t1", chanID("#lobby"))

	// No verdict: refused. The stack was asked, with what it needs to
	// decide and none of what was said.
	alice.send("REDACT #lobby " + id)
	alice.expect("FAIL REDACT REDACT_FORBIDDEN #lobby " + id)
	runs := h.eventsWith("REDACT")
	if len(runs) != 1 {
		t.Fatalf("%d REDACT runs, want 1", len(runs))
	}
	f := runs[0]
	if f["channel"] != "#lobby" || f["own"] != true || f["author"] != "alice" || f["account"] != "alice" ||
		f["room"] != false || f["owner"] != false || f["age"] == nil {
		t.Errorf("the run's facts = %v", f)
	}
	for k, v := range f {
		if s, _ := v.(string); k == "text" || strings.Contains(s, "secret") {
			t.Errorf("the run was told what was said: %s = %v", k, v)
		}
	}
	bob.heardNo("REDACT")

	h.setRules(redactRules)
	// Not someone else's.
	bob.send("REDACT #lobby " + id)
	bob.expect("FAIL REDACT REDACT_FORBIDDEN #lobby " + id)
	alice.heardNo("REDACT")

	// Her own: she and bob hear it, and carol's older client nothing.
	alice.send("REDACT #lobby " + id + " :a reason, which is not kept")
	want := ":alice!alice@user/alice REDACT #lobby " + id
	if l := alice.expect(" REDACT "); !strings.HasSuffix(l, want) || tag(l, "time") == "" {
		t.Errorf("alice heard %q, want %q with a time", l, want)
	}
	if l := bob.expect(" REDACT "); !strings.HasSuffix(l, want) {
		t.Errorf("bob heard %q, want %q", l, want)
	}
	carol.heardNo("REDACT")

	// The log has what is left of it, and what said so; the text nowhere.
	var tomb, events int
	for _, e := range h.logOf(lobby) {
		if strings.Contains(string(e.Data), "secret") || strings.Contains(string(e.Data), "reason") {
			t.Errorf("the log still has it: %s %s", e.Type, e.Data)
		}
		switch e.Type {
		case typeRedacted:
			tomb++
			if string(e.Data) != `{"account":"alice","by":"alice"}` {
				t.Errorf("the tombstone is %s", e.Data)
			}
		case typeRedact:
			events++
		}
	}
	if tomb != 1 || events != 1 {
		t.Errorf("%d tombstones and %d deletions in the log, want one of each", tomb, events)
	}

	// History: the message is gone for everyone. A client that can be
	// told gets the REDACT in its place in the batch, also after a msgid,
	// as one that still has the line asks; an older client gets nothing.
	dave := h.dial("dave")
	dave.signIn("dave", h.token("d", "chat-app"), oldCaps...)
	dave.join("#lobby")
	for _, c := range []*testClient{dave, carol} {
		got := strings.Join(c.history("#lobby", "*"), "\n")
		if strings.Contains(got, "secret") || strings.Contains(got, "REDACT") || strings.Count(got, "PRIVMSG") != 3 {
			t.Errorf("%s's history:\n%s", c.name, got)
		}
	}
	for _, ref := range []string{"*", "msgid=" + id, "msgid=" + theirs} {
		got := bob.history("#lobby", ref)
		last := got[len(got)-1]
		if strings.Contains(strings.Join(got, "\n"), "secret") || !strings.HasSuffix(last, want) || tag(last, "batch") == "" {
			t.Errorf("bob's history from %s:\n%s", ref, strings.Join(got, "\n"))
		}
	}

	// Asked again, as after a failure: she hears it, nobody else does,
	// and the log says it once.
	alice.send("REDACT #lobby " + id)
	alice.expect(want)
	bob.heardNo("REDACT")
	events = 0
	for _, e := range h.logOf(lobby) {
		if e.Type == typeRedact {
			events++
		}
	}
	if events != 1 {
		t.Errorf("%d deletions in the log after asking twice, want 1", events)
	}

	// A msgid that names no message here gets one answer, and no run.
	ran := len(h.eventsWith("REDACT"))
	base, gen, _, _ := parseMsgid(id)
	for why, mid := range map[string]string{
		"not a msgid":       "nonsense",
		"another channel's": msgid(chanID("#other"), gen, 1),
		"another log's":     msgid(base, gen+1, 1),
		"past the end":      msgid(base, gen, 99),
		"not a message":     msgid(base, gen, int64(len(h.logOf(lobby)))), // the deletion itself
	} {
		alice.send("REDACT #lobby " + mid)
		if l := alice.expect("FAIL REDACT"); l != ":chat.example FAIL REDACT UNKNOWN_MSGID #lobby "+mid+" :No such message" {
			t.Errorf("%s: %q", why, l)
		}
	}
	if n := len(h.eventsWith("REDACT")); n != ran {
		t.Errorf("%d runs for msgids that name nothing", n-ran)
	}

	// Only in a channel you're in, and only by a client that asked to.
	erin := h.dial("erin")
	erin.signIn("erin", h.token("e", "chat-app"), redactCaps...)
	erin.send("REDACT #lobby " + theirs)
	erin.expect("FAIL REDACT INVALID_TARGET #lobby")
	carol.send("REDACT #lobby " + theirs)
	carol.expect(" 421 carol REDACT ")
	bob.send("REDACT #lobby")
	bob.expect(" 461 bob REDACT ")
}

// TestRedactInRoom — a room's owner deletes anyone's message in it;
// nobody can delete, or learn of, what was said before they joined; and
// a private room says nothing of itself to someone outside it.
func TestRedactInRoom(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(redactRules)
	alice, bob, dave := h.dial("alice"), h.dial("bob"), h.dial("dave")
	for c, sub := range map[*testClient]string{alice: "a", bob: "b", dave: "d"} {
		c.signIn(c.name, h.token(sub, "chat-app"), redactCaps...)
	}
	room := alice.makeRoom("#plans", "private")
	alice.join(room)
	early := alice.say(room, "said before anyone came")
	alice.send("INVITE bob " + room)
	bob.expect("INVITE bob " + room)
	bob.join(room)
	bobs := bob.say(room, "bob says too much")
	alices := alice.say(room, "alice says")
	bob.expect("PRIVMSG " + room + " :alice says")

	// The owner deletes bob's; bob can't delete hers.
	alice.send("REDACT " + room + " " + bobs)
	want := ":alice!alice@user/alice REDACT " + room + " " + bobs
	alice.expect(want)
	bob.expect(want)
	f := h.eventsWith("REDACT")[0]
	if f["own"] != false || f["owner"] != true || f["room"] != true || f["private"] != true || f["author"] != "bob" {
		t.Errorf("the run's facts = %v", f)
	}
	bob.send("REDACT " + room + " " + alices)
	bob.expect("FAIL REDACT REDACT_FORBIDDEN " + room + " " + alices)

	// What was said before bob joined: no message, as far as he can tell,
	// and its deletion is not said to him, live or in history.
	ran := len(h.eventsWith("REDACT"))
	bob.send("REDACT " + room + " " + early)
	bob.expect("FAIL REDACT UNKNOWN_MSGID " + room + " " + early)
	if n := len(h.eventsWith("REDACT")); n != ran {
		t.Error("a run for a msgid from before the asker joined")
	}
	alice.send("REDACT " + room + " " + early)
	alice.expect(" REDACT " + room + " " + early)
	bob.heardNo(early)
	got := strings.Join(bob.history(room, "*"), "\n")
	if strings.Contains(got, early) || !strings.Contains(got, " REDACT "+room+" "+bobs) || strings.Contains(got, "too much") {
		t.Errorf("bob's history:\n%s", got)
	}

	// Outside it, the room is as a name nobody made.
	in := dave.probe([]string{"REDACT " + room + " " + bobs}, room)
	out := dave.probe([]string{"REDACT #nobody-made-this " + bobs}, "#nobody-made-this")
	if strings.Join(in, "\n") != strings.Join(out, "\n") {
		t.Errorf("a private room answers %q, a name nobody made %q", in, out)
	}

	// Removed, a member can delete nothing in it.
	bob.say(room, "one more")
	alice.expect("one more")
	alice.send("KICK " + room + " bob")
	bob.expect("KICK " + room + " bob")
	bob.send("REDACT " + room + " " + alices)
	bob.expect("FAIL REDACT INVALID_TARGET " + room)
}

// TestRedactDirect — in a conversation, each deletes their own messages;
// both accounts' connections hear it, with the message's own target.
func TestRedactDirect(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(redactRules)
	alice, again, bob, carol := h.dial("alice"), h.dial("alice-again"), h.dial("bob"), h.dial("carol")
	alice.signIn("alice", h.token("a", "chat-app"), redactCaps...)
	again.signIn("alice", h.token("a", "chat-app"), redactCaps...)
	bob.signIn("bob", h.token("b", "chat-app"), redactCaps...)
	carol.signIn("carol", h.token("c", "chat-app"), redactCaps...)

	oops := alice.say("bob", "oops, wrong window")
	bob.expect("PRIVMSG bob :oops, wrong window")
	again.expect("PRIVMSG bob :oops, wrong window")
	reply := bob.say("alice", "what?")
	alice.expect("PRIVMSG alice :what?")
	again.expect("PRIVMSG alice :what?")

	alice.send("REDACT bob " + oops)
	want := ":alice!alice@user/alice REDACT bob " + oops
	alice.expect(want)
	again.expect(want)
	bob.expect(want)
	f := h.eventsWith("REDACT")[0]
	if f["direct"] != true || f["target"] != "bob" || f["own"] != true || f["author"] != "alice" || f["channel"] != nil {
		t.Errorf("the run's facts = %v", f)
	}
	for _, e := range h.logOf(dmRef("t1", convoID("alice", "bob"))) {
		if strings.Contains(string(e.Data), "oops") || (e.Type != typePrivmsg && strings.Contains(string(e.Data), `"to"`)) {
			t.Errorf("the log has %s %s", e.Type, e.Data)
		}
	}

	// Not the other's; and each side's history says so, with the target
	// the message had.
	alice.send("REDACT bob " + reply)
	alice.expect("FAIL REDACT REDACT_FORBIDDEN bob " + reply)
	bob.send("REDACT alice " + reply)
	theirs := ":bob!bob@user/bob REDACT alice " + reply
	bob.expect(theirs)
	alice.expect(theirs)
	again.expect(theirs)
	for c, peer := range map[*testClient]string{alice: "bob", bob: "alice"} {
		got := strings.Join(c.history(peer, "*"), "\n")
		if strings.Contains(got, "PRIVMSG") || !strings.Contains(got, want) || !strings.Contains(got, theirs) {
			t.Errorf("%s's history with %s:\n%s", c.name, peer, got)
		}
	}

	// A conversation is its two accounts': nobody else can name a message
	// in it, and nobody one in a conversation with themselves.
	carol.send("REDACT bob "+oops, "REDACT alice "+oops, "REDACT carol "+oops, "REDACT no/such "+oops)
	carol.expect("FAIL REDACT UNKNOWN_MSGID bob " + oops)
	carol.expect("FAIL REDACT UNKNOWN_MSGID alice " + oops)
	carol.expect("FAIL REDACT INVALID_TARGET carol")
	carol.expect("FAIL REDACT INVALID_TARGET no/such")
}

// TestRedactAcrossNodes — a deletion on one node is heard on the other,
// in the log's order, whatever the relay loses: after the message when
// its own frame is lost, and without the message when that one is late.
func TestRedactAcrossNodes(t *testing.T) {
	h, a, b := newClusterHarness(t)
	h.setRules(redactRules)
	alice := h.dialTo(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"), redactCaps...)
	alice.join("#lobby")
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"), redactCaps...)
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	aInst := a.cl.inst
	said := func(text string) string {
		t.Helper()
		return alice.say("#lobby", text)
	}

	one := said("one")
	bob.expect("PRIVMSG #lobby :one")
	alice.send("REDACT #lobby " + one)
	alice.expect(" REDACT #lobby " + one)
	bob.expect(":alice!alice@user/alice REDACT #lobby " + one)

	// The deletion's frame is lost: read from the log once the next
	// message shows the gap, and heard before it.
	h.hub.setRule(func(from, _ string, fr frame) hubVerdict {
		if from == aInst && fr.Kind == frameMsg && fr.Type == typeRedact {
			return drop
		}
		return pass
	})
	two := said("two")
	bob.expect("PRIVMSG #lobby :two")
	alice.send("REDACT #lobby " + two)
	alice.expect(" REDACT #lobby " + two)
	said("three")
	bob.expect(" REDACT #lobby "+two, "three")
	bob.expect("PRIVMSG #lobby :three")

	// The message's frame is late and its deletion's is not: read back,
	// the message is no longer there to send, so it is never heard, not
	// even when its frame turns up.
	h.hub.setRule(func(from, _ string, fr frame) hubVerdict {
		if from == aInst && fr.Kind == frameMsg && fr.Type == typePrivmsg {
			return hold
		}
		return pass
	})
	late := said("late, and regretted")
	alice.send("REDACT #lobby " + late)
	alice.expect(" REDACT #lobby " + late)
	bob.expect(" REDACT #lobby "+late, "regretted")
	h.hub.release()
	h.hub.setRule(nil)
	said("four")
	bob.expect("PRIVMSG #lobby :four", "regretted")

	// And in a conversation.
	oops := alice.say("bob", "oops")
	bob.expect("PRIVMSG bob :oops")
	alice.send("REDACT bob " + oops)
	alice.expect(" REDACT bob " + oops)
	bob.expect(":alice!alice@user/alice REDACT bob " + oops)

	// Deleted through the other node, by its author there.
	theirs := bob.say("#lobby", "bob's")
	alice.expect("PRIVMSG #lobby :bob's")
	bob.send("REDACT #lobby " + theirs)
	alice.expect(":bob!bob@user/bob REDACT #lobby " + theirs)
}
