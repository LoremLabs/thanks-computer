package irc

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// peopleRules allows direct messages and what rooms need.
func peopleRules(facts map[string]any) (map[string]any, error) {
	if facts["direct"] == true {
		return map[string]any{"action": "allow"}, nil
	}
	return roomRules(facts)
}

// TestMute — what a mute holds back, from all of the account's
// connections: a muted person's lines in a channel, live and as history,
// their direct messages, their conversation in TARGETS, their invitations,
// and the NOTIFY runs they would start. They aren't told. An unmute brings
// it all back.
func TestMute(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(peopleRules)
	caps := []string{"batch", "message-tags", "server-time", "draft/chathistory"}
	start := time.Now().Add(-time.Minute)
	targets := "CHATHISTORY TARGETS " + stamp(start) + " " + stamp(time.Now().Add(time.Hour)) + " 10"

	alice := h.dial("alice")
	alice.signIn("alice", h.token("a", "chat-app"), caps...)
	again := h.dial("alice-again")
	again.signIn("alice", h.token("a", "chat-app"))
	bob := h.dial("bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	carol := h.dial("carol")
	carol.signIn("carol", h.token("c", "chat-app"))
	for _, c := range []*testClient{alice, bob, carol} {
		c.join("#lobby")
	}

	again.send("PEOPLE LIST")
	again.expect("PEOPLE LISTEND")
	alice.send("PEOPLE MUTE Bob")
	alice.expect(" PEOPLE MUTE bob") // not listed, it hears its own answer
	again.expect(" PEOPLE MUTE bob") // listed, it hears the change

	bob.send("PRIVMSG #lobby :can you hear me", "PRIVMSG alice :psst", "PRIVMSG #lobby :alice: look")
	carol.send("PRIVMSG #lobby :after that", "PRIVMSG alice :hi")
	alice.expect("PRIVMSG #lobby :after that", "bob!")
	alice.expect("PRIVMSG alice :hi", "bob!")
	again.expect("PRIVMSG alice :hi", "psst")
	bob.send("PING x") // nothing said to bob of it
	bob.expect("PONG", "FAIL", " 4")

	alice.send("CHATHISTORY LATEST #lobby * 10")
	alice.expect("PRIVMSG #lobby :after that", "bob!")
	alice.expect("BATCH -")
	alice.send(targets)
	alice.expect("CHATHISTORY TARGETS carol ", "TARGETS bob ")
	alice.expect("BATCH -", "TARGETS bob ")

	room := bob.makeRoom("#bobs", "private")
	bob.join(room)
	bob.send("INVITE alice " + room)
	bob.expect(" 341 bob alice :" + room)
	alice.send("ROOM LIST")
	alice.expect("ROOM LISTEND", "INVITE", room)

	// carol's message is a run for alice; bob's message, and his mention,
	// are none.
	runFor(t, notifies(t, h, 1), "alice", "hi")

	alice.send("PEOPLE CLEAR bob")
	alice.expect(" PEOPLE CLEAR bob")
	again.expect(" PEOPLE CLEAR bob")
	bob.send("PRIVMSG #lobby :now?")
	alice.expect(":bob!bob@user/bob PRIVMSG #lobby :now?")
	alice.send("CHATHISTORY LATEST bob * 10")
	alice.expect(":bob!bob@user/bob PRIVMSG alice :psst")
	alice.expect("BATCH -")
	alice.send("ROOM LIST")
	alice.expect("ROOM LIST " + room + " invited bob private")
	alice.send(targets)
	alice.expect("CHATHISTORY TARGETS bob ")
}

// TestPeople — PEOPLE: star and mute are kept with the account, one or
// the other; a change that changes nothing is answered with the state; and
// what isn't a nick, or is oneself, is refused.
func TestPeople(t *testing.T) {
	h := newHarness(t, nil)
	alice := h.dial("alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	other := h.dial("alice-other")
	other.signIn("alice", h.token("a", "chat-app"))

	alice.send("PEOPLE LIST")
	alice.expect("PEOPLE LISTEND", "PEOPLE STAR", "PEOPLE MUTE")
	alice.send("PEOPLE STAR luc", "PEOPLE MUTE luc", "PEOPLE STAR emma", "PEOPLE STAR emma")
	alice.expect(" PEOPLE STAR luc")
	alice.expect(" PEOPLE MUTE luc")
	alice.expect(" PEOPLE STAR emma")
	alice.expect(" PEOPLE STAR emma") // no change: where it stands
	other.quiet()                     // never listed

	for line, want := range map[string]string{
		"PEOPLE":            "FAIL PEOPLE NEED_MORE_PARAMS",
		"PEOPLE MUTE":       "FAIL PEOPLE INVALID_PARAMS *",
		"PEOPLE MUTE #room": "FAIL PEOPLE INVALID_PARAMS *",
		"PEOPLE MUTE ALICE": "FAIL PEOPLE INVALID_PARAMS alice",
		"PEOPLE FOLLOW luc": "FAIL PEOPLE INVALID_PARAMS FOLLOW",
	} {
		alice.send(line)
		alice.expect(want, ":chat.example PEOPLE ")
	}

	// It outlives the connection, and is what LIST says.
	alice.send("QUIT")
	alice.closed()
	back := h.dial("alice-back")
	back.signIn("alice", h.token("a", "chat-app"))
	back.send("PEOPLE LIST")
	back.expect(" PEOPLE STAR emma", "luc")
	back.expect(" PEOPLE MUTE luc")
	back.expect("PEOPLE LISTEND")
	if h.fuel.Load() < 6 {
		t.Errorf("fuel %d: each change and each LIST costs some", h.fuel.Load())
	}
}

// TestPeopleLimit — at most maxPeople, starred and muted in all; moving
// one from one to the other, or clearing one, is always possible.
func TestPeopleLimit(t *testing.T) {
	var d peopleDoc
	for i := range maxPeople {
		if err := d.set(fmt.Sprintf("p%d", i), []string{personStar, personMute}[i%2]); err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	if err := d.set("one-more", personMute); !errors.Is(err, errTooManyPeople) {
		t.Errorf("past the limit: %v", err)
	}
	if err := d.set("p0", personMute); err != nil || d.state("p0") != personMute {
		t.Errorf("a star made a mute: %v, %s", err, d.state("p0"))
	}
	if err := d.set("p1", personClear); err != nil || d.state("p1") != personClear || len(d.Star)+len(d.Mute) != maxPeople-1 {
		t.Errorf("cleared: %v, %d left", err, len(d.Star)+len(d.Mute))
	}
}

// TestTwoNodesMute — a mute made on one node holds back, at once, what
// reaches the account's connections on another.
func TestTwoNodesMute(t *testing.T) {
	h, a, b := newClusterHarness(t)
	h.setRules(allowDMs)
	alice := h.dialTo(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	again := h.dialTo(b, "alice-again")
	again.signIn("alice", h.token("a", "chat-app"))
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	carol := h.dialTo(a, "carol")
	carol.signIn("carol", h.token("c", "chat-app"))

	again.send("PEOPLE LIST")
	again.expect("PEOPLE LISTEND")
	alice.send("PEOPLE MUTE bob")
	alice.expect(" PEOPLE MUTE bob")
	again.expect(" PEOPLE MUTE bob")

	bob.send("PRIVMSG alice :psst")
	carol.send("PRIVMSG alice :hi")
	again.expect("PRIVMSG alice :hi", "psst")
	alice.expect("PRIVMSG alice :hi", "psst")
}

// TestMuteMovesNodes — a session carried on to another node takes its
// mutes with it, and still hears what its account makes of people.
func TestMuteMovesNodes(t *testing.T) {
	h, a, b := newClusterHarness(t)
	alice := h.dialHeld(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	h.written(a)
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	carol := h.dialTo(b, "carol")
	carol.signIn("carol", h.token("c", "chat-app"))
	carol.join("#lobby")
	alice.send("PEOPLE LIST", "PEOPLE MUTE carol")
	alice.expect("PEOPLE LISTEND")
	alice.expect(" PEOPLE MUTE carol")

	alice.move(a, b)

	carol.send("PRIVMSG #lobby :from carol")
	bob.send("PRIVMSG #lobby :from bob")
	alice.expect("PRIVMSG #lobby :from bob", "from carol")
	other := h.dialTo(b, "alice-other") // a is drained by the move
	other.signIn("alice", h.token("a", "chat-app"))
	other.send("PEOPLE STAR bob")
	other.expect(" PEOPLE STAR bob")
	alice.expect(" PEOPLE STAR bob")
}

// TestProfiles — PEOPLE SETPROFILE keeps what an account says of itself,
// and PEOPLE PROFILE reads anyone's; nothing set reads as nothing, and
// setting nothing takes it away.
func TestProfiles(t *testing.T) {
	h := newHarness(t, nil)
	alice := h.dial("alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob := h.dial("bob")
	bob.signIn("bob", h.token("b", "chat-app"))

	alice.send("PEOPLE SETPROFILE :  Building things with Go. https://example.com/me  ")
	alice.expect(":chat.example PEOPLE PROFILE alice :Building things with Go. https://example.com/me")
	bob.send("PEOPLE PROFILE ALICE")
	bob.expect(":chat.example PEOPLE PROFILE alice :Building things with Go. https://example.com/me")
	bob.send("PEOPLE PROFILE carol")
	if l := bob.expect("PEOPLE PROFILE carol"); strings.TrimSuffix(l, ":") != ":chat.example PEOPLE PROFILE carol " {
		t.Errorf("no profile: %q", l)
	}

	alice.send("PEOPLE SETPROFILE")
	alice.expect("PEOPLE PROFILE alice")
	bob.send("PEOPLE PROFILE alice")
	if l := bob.expect("PEOPLE PROFILE alice"); strings.Contains(l, "Building") {
		t.Errorf("cleared, still: %q", l)
	}
	for line, want := range map[string]string{
		"PEOPLE SETPROFILE :" + strings.Repeat("x", 141): "at most 140",
		"PEOPLE SETPROFILE :see http://example.com":      "must begin https://",
		"PEOPLE SETPROFILE :www.example.com":             "must begin https://",
		"PEOPLE SETPROFILE :https://a.com https://b.com": "at most one link",
		"PEOPLE SETPROFILE :\x1b[31mred":                 "Control characters",
		"PEOPLE PROFILE #room":                           "FAIL PEOPLE INVALID_PARAMS PROFILE",
	} {
		alice.send(line)
		alice.expect(want, ":chat.example PEOPLE PROFILE")
	}
	alice.send("PEOPLE SETPROFILE :" + strings.Repeat("é", 140)) // characters, not bytes
	alice.expect("PEOPLE PROFILE alice é")
}
