package irc

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// shadowRules is redactRules, with everything mal and eve say shadowed.
func shadowRules(facts map[string]any) (map[string]any, error) {
	if cmd := facts["cmd"]; (cmd == "PRIVMSG" || cmd == "NOTICE") && (facts["account"] == "mal" || facts["account"] == "eve") {
		return map[string]any{"action": "shadow"}, nil
	}
	return redactRules(facts)
}

// TestShadow — a message the stack shadows is echoed to the connection
// that sent it, as any message is, and is nowhere else: not heard, not in
// the log, not in anyone's history, and no conversation to the other side.
func TestShadow(t *testing.T) {
	start := time.Now().Add(-time.Minute)
	h := newHarness(t, nil)
	h.setRules(shadowRules)
	alice, mal, eve := h.dial("alice"), h.dial("mal"), h.dial("eve")
	alice.signIn("alice", h.token("a", "chat-app"), redactCaps...)
	mal.signIn("mal", h.token("m", "chat-app"), redactCaps...)
	eve.signIn("eve", h.token("e", "chat-app"), "message-tags", "server-time", "batch", "draft/chathistory") // no echo-message
	for _, c := range []*testClient{alice, mal, eve} {
		c.join("#lobby")
	}
	alice.say("#lobby", "hello")
	mal.expect("PRIVMSG #lobby :hello")
	eve.expect("PRIVMSG #lobby :hello")
	lobby := chanRef("t1", chanID("#lobby"))
	kept := len(h.logOf(lobby))

	// In a channel: sent, as far as mal can tell.
	mal.send("PRIVMSG #lobby :buy my spam")
	echo := mal.expect(":mal!mal@user/mal PRIVMSG #lobby :buy my spam")
	id := tag(echo, "msgid")
	if id == "" || tag(echo, "time") == "" {
		t.Errorf("the echo is %q, want a msgid and a time", echo)
	}
	if _, _, _, ok := parseMsgid(id); ok {
		t.Errorf("the echo's msgid %q reads as a real one", id)
	}
	mal.send("NOTICE #lobby :spam, noticed")
	mal.expect(":mal!mal@user/mal NOTICE #lobby :spam, noticed")
	// Without echo-message there is nothing to echo.
	eve.send("PRIVMSG #lobby :spam from eve")
	eve.heardNo("spam")
	alice.heardNo("spam")
	mal.heardNo("eve")

	// Nothing was kept, so nobody's history has it, mal's own included,
	// and the msgid mal was given names nothing.
	if n := len(h.logOf(lobby)); n != kept {
		t.Errorf("%d entries in the log, want the %d from before", n, kept)
	}
	for _, c := range []*testClient{alice, mal} {
		if got := strings.Join(c.history("#lobby", "*"), "\n"); strings.Contains(got, "spam") || !strings.Contains(got, "hello") {
			t.Errorf("%s's history:\n%s", c.name, got)
		}
	}
	mal.send("REDACT #lobby " + id)
	mal.expect("FAIL REDACT UNKNOWN_MSGID #lobby " + id)

	// In a room.
	room := alice.makeRoom("#plans", "private")
	alice.join(room)
	alice.send("INVITE mal " + room)
	mal.expect("INVITE mal " + room)
	mal.join(room)
	mal.send("PRIVMSG " + room + " :room spam")
	mal.expect("PRIVMSG " + room + " :room spam")
	alice.heardNo("room spam")
	if got := strings.Join(mal.history(room, "*"), "\n"); strings.Contains(got, "spam") {
		t.Errorf("mal's history of the room:\n%s", got)
	}

	// To one person: mal is echoed, with the target it wrote to; alice has
	// no message and no conversation, and the pair still hasn't spoken.
	mal.send("PRIVMSG alice :psst, spam", "PRIVMSG alice :psst, more")
	dm := mal.expect(":mal!mal@user/mal PRIVMSG alice :psst, spam")
	mal.expect("PRIVMSG alice :psst, more")
	if tag(dm, "msgid") == "" {
		t.Errorf("the echo of a direct message is %q, want a msgid", dm)
	}
	alice.heardNo("psst")
	said := h.eventsWith("PRIVMSG")
	if last := said[len(said)-1]; last["direct"] != true || last["first"] != true {
		t.Errorf("the second shadowed message's facts = %v, want first still true", last)
	}
	if _, found, _ := h.srv.logs.Stat(context.Background(), dmRef("t1", convoID("mal", "alice"))); found {
		t.Error("a shadowed direct message made the conversation's log")
	}
	alice.send("CHATHISTORY TARGETS "+stamp(start)+" "+stamp(time.Now().Add(time.Minute))+" 10", "PING targets")
	alice.expect("PONG", "CHATHISTORY TARGETS mal")
	mal.send("CHATHISTORY LATEST alice * 50")
	mal.heardNo("psst")

	// And alice is heard as ever, by mal too.
	alice.say("#lobby", "still here")
	mal.expect("PRIVMSG #lobby :still here")
}

// TestShadowAcrossNodes — a shadowed message leaves its node in no frame.
func TestShadowAcrossNodes(t *testing.T) {
	h, a, b := newClusterHarness(t)
	h.setRules(shadowRules)
	mal := h.dialTo(a, "mal")
	mal.signIn("mal", h.token("m", "chat-app"), redactCaps...)
	mal.join("#lobby")
	alice := h.dialTo(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"), redactCaps...)
	alice.join("#lobby")
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"), redactCaps...)
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	var frames atomic.Int64
	h.hub.setRule(func(_, _ string, fr frame) hubVerdict {
		if fr.Kind == frameMsg || fr.Kind == frameDM {
			frames.Add(1)
		}
		return pass
	})
	mal.send("PRIVMSG #lobby :spam for everyone", "PRIVMSG bob :spam for bob")
	mal.expect("PRIVMSG #lobby :spam for everyone")
	mal.expect("PRIVMSG bob :spam for bob")
	if n := frames.Load(); n != 0 {
		t.Errorf("%d frames left the node for shadowed messages", n)
	}
	// What follows it is heard, and nothing of it was.
	alice.say("#lobby", "after")
	bob.expect("PRIVMSG #lobby :after", "spam")
	if n := frames.Load(); n == 0 {
		t.Error("the message after it left the node in no frame: the count proves nothing")
	}
}
