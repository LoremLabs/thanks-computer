package irc

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// allowDMs is allowLogins plus direct messages, as a stack that wants
// them says.
func allowDMs(facts map[string]any) (map[string]any, error) {
	if facts["direct"] == true {
		return map[string]any{"action": "allow"}, nil
	}
	return allowLogins(facts)
}

func stamp(t time.Time) string {
	return "timestamp=" + t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// TestDirectMessages — a message to a nick reaches that account's
// connections and the sender's others; it needs the stack's allow, so a
// network that says nothing about them has none.
func TestDirectMessages(t *testing.T) {
	h := newHarness(t, nil)
	alice := h.dial("alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	again := h.dial("alice-again")
	again.signIn("alice", h.token("a", "chat-app"), "echo-message")
	bob := h.dial("bob")
	bob.signIn("bob", h.token("b", "chat-app"))

	// No verdict: off, as before. The stack was asked, with what it needs.
	alice.send("PRIVMSG bob :hi")
	alice.expect("401 alice bob :Direct messages are off")
	runs := h.eventsWith("PRIVMSG")
	if len(runs) != 1 || runs[0]["direct"] != true || runs[0]["first"] != true || runs[0]["target"] != "bob" {
		t.Fatalf("the run's facts = %v", runs)
	}
	bob.quiet()

	h.setRules(allowDMs)
	alice.send("PRIVMSG Bob :hello")
	bob.expect(":alice!alice@user/alice PRIVMSG bob :hello")
	again.expect(":alice!alice@user/alice PRIVMSG bob :hello") // the sender's other connection
	alice.quiet()                                              // the sending one, without echo-message
	again.send("PRIVMSG bob :me again")
	again.expect(":alice!alice@user/alice PRIVMSG bob :me again") // echo-message
	alice.expect(":alice!alice@user/alice PRIVMSG bob :me again")
	bob.expect(":alice!alice@user/alice PRIVMSG bob :me again")
	bob.send("PRIVMSG alice :hi alice")
	alice.expect(":bob!bob@user/bob PRIVMSG alice :hi alice")
	again.expect(":bob!bob@user/bob PRIVMSG alice :hi alice")
	if runs := h.eventsWith("PRIVMSG"); runs[len(runs)-1]["first"] != false {
		t.Errorf("first = %v once they have talked", runs[len(runs)-1]["first"])
	}

	// Nobody, yourself, and a NOTICE that goes nowhere.
	before := len(h.eventsWith("PRIVMSG"))
	alice.send("PRIVMSG nobody :hi")
	alice.expect("401 alice nobody :No such nick")
	alice.send("PRIVMSG alice :hi")
	alice.expect("FAIL PRIVMSG INVALID_TARGET alice")
	alice.send("NOTICE nobody :hi", "PING x")
	alice.expect("PONG", "401")
	if n := len(h.eventsWith("PRIVMSG")); n != before {
		t.Errorf("%d runs for messages that went nowhere", n-before)
	}

	// The stack's no, with its reason.
	h.setRules(func(facts map[string]any) (map[string]any, error) {
		if facts["direct"] == true {
			return map[string]any{"action": "deny", "reason": "slow down"}, nil
		}
		return allowLogins(facts)
	})
	alice.send("PRIVMSG bob :and again")
	alice.expect("FAIL PRIVMSG MESSAGE_REFUSED bob :Message refused: slow down")
	bob.quiet()
}

// TestDirectMessageHistory — what was said while someone was away is in
// their conversation's history, which TARGETS points them to; and nobody
// else can read it.
func TestDirectMessageHistory(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(allowDMs)
	caps := []string{"batch", "message-tags", "server-time", "draft/chathistory"}
	start := time.Now().Add(-time.Minute)

	bob := h.dial("bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.send("QUIT")
	bob.closed()

	alice := h.dial("alice")
	alice.signIn("alice", h.token("a", "chat-app"), caps...)
	alice.send("PRIVMSG bob :while you were away")
	alice.quiet()

	bob = h.dial("bob-back")
	bob.signIn("bob", h.token("b", "chat-app"), caps...)
	bob.send("CHATHISTORY TARGETS " + stamp(start) + " " + stamp(time.Now().Add(time.Minute)) + " 10")
	bob.expect("BATCH +")
	bob.expect("CHATHISTORY TARGETS alice ", "PRIVMSG")
	bob.expect("BATCH -")
	bob.send("CHATHISTORY LATEST alice * 10")
	bob.expect("chathistory alice")
	l := bob.expect(":alice!alice@user/alice PRIVMSG bob :while you were away")
	if id := tag(l, "msgid"); !strings.HasPrefix(id, convoID("alice", "bob")+"-") {
		t.Errorf("msgid = %q", id)
	}
	bob.expect("BATCH -")

	bob.send("PRIVMSG alice :back now")
	alice.expect(":bob!bob@user/bob PRIVMSG alice :back now")
	alice.send("CHATHISTORY LATEST bob * 10")
	alice.expect(":alice!alice@user/alice PRIVMSG bob :while you were away")
	alice.expect(":bob!bob@user/bob PRIVMSG alice :back now")
	alice.expect("BATCH -")

	// carol has no conversation with either, and reads nothing of theirs.
	carol := h.dial("carol")
	carol.signIn("carol", h.token("c", "chat-app"), caps...)
	carol.send("CHATHISTORY LATEST alice * 10", "CHATHISTORY LATEST bob * 10")
	carol.expect("BATCH -", "PRIVMSG")
	carol.expect("BATCH -", "PRIVMSG")
	carol.send("CHATHISTORY TARGETS "+stamp(start)+" "+stamp(time.Now().Add(time.Minute))+" 10", "PING x")
	carol.expect("PONG", "CHATHISTORY TARGETS")
	carol.send("MARKREAD alice timestamp=2030-01-01T00:00:00.000Z")
	carol.expect("FAIL MARKREAD INVALID_PARAMS alice")
}

// TestReadMarkers — MARKREAD: a JOIN brings the channel's marker, a set
// moves it only forward, and the account's other connections hear it.
func TestReadMarkers(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(allowDMs)
	alice := h.dial("alice")
	alice.signIn("alice", h.token("a", "chat-app"), "draft/read-marker")
	again := h.dial("alice-again")
	again.signIn("alice", h.token("a", "chat-app"), "draft/read-marker")
	alice.send("JOIN #lobby")
	alice.expect("MARKREAD #lobby *", " 366 ")
	alice.expect(" 366 ")

	t1 := "timestamp=2026-12-09T10:00:00.000Z"
	alice.send("MARKREAD #lobby " + t1)
	alice.expect("MARKREAD #lobby " + t1)
	again.expect("MARKREAD #lobby " + t1)
	alice.send("MARKREAD #lobby timestamp=2026-12-09T09:00:00.000Z") // older: answered with where it stands
	alice.expect("MARKREAD #lobby " + t1)
	again.quiet()
	alice.send("MARKREAD #lobby")
	alice.expect("MARKREAD #lobby " + t1)

	// Only channels you're in, and conversations you have.
	alice.send("MARKREAD #elsewhere " + t1)
	alice.expect("FAIL MARKREAD INVALID_PARAMS #elsewhere")
	bob := h.dial("bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	alice.send("MARKREAD bob " + t1)
	alice.expect("FAIL MARKREAD INVALID_PARAMS bob")
	alice.send("PRIVMSG bob :hi")
	bob.expect("PRIVMSG bob :hi")
	again.expect("PRIVMSG bob :hi")
	alice.send("MARKREAD bob " + t1)
	alice.expect("MARKREAD bob " + t1)
	again.expect("MARKREAD bob " + t1)
	alice.send("MARKREAD #lobby yesterday")
	alice.expect("FAIL MARKREAD INVALID_PARAMS yesterday")

	// It outlives the connection.
	alice.send("QUIT")
	alice.closed()
	again.send("JOIN #lobby")
	again.expect("MARKREAD #lobby "+t1, " 366 ")
}

// TestTwoNodesDirectMessages — a conversation across nodes: delivered to
// both accounts' connections wherever they are, in order, and whatever
// the relay loses is read back from the log.
func TestTwoNodesDirectMessages(t *testing.T) {
	h, a, b := newClusterHarness(t)
	h.setRules(allowDMs)
	alice := h.dialTo(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"), "draft/read-marker")
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	again := h.dialTo(b, "alice-again")
	again.signIn("alice", h.token("a", "chat-app"), "draft/read-marker")
	aInst := a.cl.inst

	alice.send("PRIVMSG bob :across")
	bob.expect(":alice!alice@user/alice PRIVMSG bob :across")
	again.expect(":alice!alice@user/alice PRIVMSG bob :across")

	// Read markers follow the account across nodes.
	alice.send("MARKREAD bob timestamp=2026-12-09T10:00:00.000Z")
	alice.expect("MARKREAD bob timestamp=2026-12-09T10:00:00.000Z")
	again.expect("MARKREAD bob timestamp=2026-12-09T10:00:00.000Z")

	textIs := func(fr frame, text string) bool {
		var s said
		return fr.Kind == frameDM && json.Unmarshal(fr.Data, &s) == nil && s.Text == text
	}

	// A new conversation whose first frame is lost: the second shows the
	// gap, and the first is read from the log.
	carol := h.dialTo(a, "carol")
	carol.signIn("carol", h.token("c", "chat-app"))
	h.hub.setRule(func(from, _ string, fr frame) hubVerdict {
		if from == aInst && textIs(fr, "one") {
			return drop
		}
		return pass
	})
	carol.send("PRIVMSG bob :one", "PRIVMSG bob :two")
	bob.expect(":carol!carol@user/carol PRIVMSG bob :one", "two")
	bob.expect(":carol!carol@user/carol PRIVMSG bob :two")

	// Frames that arrive backwards are heard in order.
	h.hub.setRule(func(from, _ string, fr frame) hubVerdict {
		if from == aInst && fr.Kind == frameDM {
			return hold
		}
		return pass
	})
	alice.send("PRIVMSG bob :three", "PRIVMSG bob :four")
	alice.quiet()
	h.hub.release()
	bob.expect("PRIVMSG bob :three", "four")
	bob.expect("PRIVMSG bob :four")
	again.expect("PRIVMSG bob :three", "four")
	again.expect("PRIVMSG bob :four")

	// A whole new conversation lost, with nothing after it: the relay says
	// it may have lost frames, and the node reads the indexes and logs.
	dave := h.dialTo(a, "dave")
	dave.signIn("dave", h.token("d", "chat-app"))
	h.hub.setRule(func(from, _ string, fr frame) hubVerdict {
		if from == aInst {
			return drop
		}
		return pass
	})
	dave.send("PRIVMSG bob :while you were out")
	dave.quiet()
	bob.quiet()
	h.hub.setRule(nil)
	h.hub.missed(b)
	bob.expect(":dave!dave@user/dave PRIVMSG bob :while you were out")
}

// TestRoomInterest — ROOM INTEREST runs the stack, and is noted only on
// its allow, with its reason; anything else about rooms is refused
// without a run.
func TestRoomInterest(t *testing.T) {
	h := newHarness(t, nil)
	c := h.dial("alice")
	c.signIn("alice", h.token("a", "chat-app"))

	c.send("ROOM INTEREST private")
	c.expect("FAIL ROOM NOT_COUNTED INTEREST private :This network isn't asking about that")
	runs := h.eventsWith("ROOM")
	if len(runs) != 1 || runs[0]["verb"] != "INTEREST" || runs[0]["kind"] != "private" || runs[0]["account"] != "alice" {
		t.Fatalf("the run's facts: %v", runs)
	}

	h.setRules(func(facts map[string]any) (map[string]any, error) {
		if facts["cmd"] == "ROOM" {
			return map[string]any{"action": "allow", "reason": "thanks, we'll say when"}, nil
		}
		return allowLogins(facts)
	})
	c.send("ROOM INTEREST Private")
	c.expect("NOTE ROOM INTEREST private :thanks, we'll say when")

	before := len(h.eventsWith("ROOM"))
	c.send("ROOM", "ROOM CREATE #mine", "ROOM :two words", "ROOM INTEREST", "ROOM INTEREST not-a-kind")
	c.expect("FAIL ROOM NEED_MORE_PARAMS")
	c.expect("FAIL ROOM INVALID_PARAMS CREATE")
	c.expect("FAIL ROOM INVALID_PARAMS * :Unknown ROOM command")
	c.expect("FAIL ROOM INVALID_PARAMS INTEREST")
	c.expect("FAIL ROOM INVALID_PARAMS INTEREST")
	if n := len(h.eventsWith("ROOM")); n != before {
		t.Errorf("%d runs for refused ROOMs", n-before)
	}
}
