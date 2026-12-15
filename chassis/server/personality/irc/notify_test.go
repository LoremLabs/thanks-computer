package irc

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// notifies waits until the harness has seen n NOTIFY runs, then a moment
// more for any that shouldn't come, and returns them.
func notifies(t *testing.T, h *harness, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for len(h.eventsWith("NOTIFY")) < n && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	runs := h.eventsWith("NOTIFY")
	if len(runs) != n {
		t.Fatalf("%d NOTIFY runs, want %d: %v", len(runs), n, runs)
	}
	return runs
}

// runFor is the run for target whose text is text.
func runFor(t *testing.T, runs []map[string]any, target, text string) map[string]any {
	t.Helper()
	for _, r := range runs {
		if r["target"] == target && r["text"] == text {
			return r
		}
	}
	t.Fatalf("no NOTIFY run for %s saying %q: %v", target, text, runs)
	return nil
}

// signedOut binds nick to an identity, then leaves the network.
func (h *harness) signedOut(nick string) {
	h.t.Helper()
	c := h.dial(nick)
	c.signIn(nick, h.token(nick, "chat-app"))
	c.send("QUIT")
	c.closed()
}

// TestNotifyDirect — a direct message is a NOTIFY run for its recipient,
// after the fact, saying whether they are on the network; a NOTICE isn't.
func TestNotifyDirect(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(allowDMs)
	h.signedOut("bob")
	carol := h.dial("carol")
	carol.signIn("carol", h.token("carol", "chat-app"))
	alice := h.dial("alice")
	alice.signIn("alice", h.token("a", "chat-app"))

	before := time.Now()
	alice.send("PRIVMSG carol :you're here", "PRIVMSG bob :hi \x02there\x02", "NOTICE bob :a notice",
		"PRIVMSG bob :\x01ACTION waves\x01")
	carol.expect("PRIVMSG carol :you're here")
	runs := notifies(t, h, 3)
	if r := runFor(t, runs, "carol", "you're here"); r["on"] != true || r["kind"] != "direct" ||
		r["read_key"] != "carol."+convoID("alice", "carol") {
		t.Fatalf("carol's run: %v", r)
	}
	conv := convoID("alice", "bob")
	r := runFor(t, runs, "bob", "hi there")
	if r["kind"] != "direct" || r["account"] != "alice" || r["nick"] != "alice" || r["action"] != false ||
		r["on"] != false || r["first"] != true || r["conv"] != conv || r["read_key"] != "bob."+conv ||
		!strings.HasPrefix(r["msgid"].(string), conv+"-") || r["channel"] != nil {
		t.Fatalf("the run: %v", r)
	}
	if at := time.UnixMilli(int64(r["at_ms"].(float64))); at.Before(before.Add(-time.Second)) || at.After(time.Now()) {
		t.Fatalf("at_ms %v", at)
	}
	if w := runFor(t, runs, "bob", "waves"); w["action"] != true || w["first"] != false {
		t.Fatalf("the /me: %v", w)
	}
}

// TestNotifyMention — a channel line naming someone is a NOTIFY run for
// each who may read the channel, on the network or not: a room's members;
// for #lobby, anyone with a nick. Not the speaker, not a word no one
// holds, and at most maxNotifies a line: those who aren't on first.
func TestNotifyMention(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(roomRules)
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	room := alice.makeRoom("#club", "private")
	alice.join(room)
	alice.send("INVITE bob " + room)
	alice.expect(" 341 ")
	bob.join(room)
	bob.send("QUIT")
	bob.closed()
	h.signedOut("carol")
	h.signedOut("dave")

	// A private room: only its members hear of it.
	alice.send("PRIVMSG " + room + " :Bob, carol and alice: \x0304,01lunch\x03?")
	runs := notifies(t, h, 1)
	r := runFor(t, runs, "bob", "Bob, carol and alice: lunch?")
	cid := chanID(room)
	if r["kind"] != "mention" || r["channel"] != room || r["room"] != true || r["private"] != true ||
		r["on"] != false || r["account"] != "alice" || r["conv"] != cid || r["read_key"] != "bob."+cid ||
		!strings.HasPrefix(r["msgid"].(string), cid+"-") || r["first"] != nil {
		t.Fatalf("the run: %v", r)
	}

	// #lobby: anyone with a nick, each once.
	alice.join("#lobby")
	line := "dave and nobody, carol: hi alice, hi DAVE"
	alice.send("PRIVMSG #lobby :" + line)
	runs = notifies(t, h, 3)
	for _, who := range []string{"dave", "carol"} {
		if r := runFor(t, runs, who, line); r["channel"] != "#lobby" || r["room"] != false || r["private"] != false {
			t.Fatalf("%s's run: %v", who, r)
		}
	}

	// Someone on is told too, and says so; they needn't be in the channel.
	erin := h.dial("erin")
	erin.signIn("erin", h.token("e", "chat-app"))
	alice.send("PRIVMSG #lobby :erin, dave")
	runs = notifies(t, h, 5)
	if r := runFor(t, runs, "erin", "erin, dave"); r["on"] != true {
		t.Fatalf("erin's run: %v", r)
	}
	if r := runFor(t, runs, "dave", "erin, dave"); r["on"] != false {
		t.Fatalf("dave's run: %v", r)
	}

	// At most maxNotifies a line, those who aren't on first: erin, on and
	// named first, gets none of them.
	var names []string
	for i := range 2 * maxNotifies {
		names = append(names, fmt.Sprintf("p%02d", i))
		h.signedOut(names[i])
	}
	line = "erin " + strings.Join(names, " ")
	alice.send("PRIVMSG #lobby :" + line)
	runs = notifies(t, h, 5+maxNotifies)
	for _, r := range runs[5:] {
		if r["target"] == "erin" || r["on"] != false {
			t.Fatalf("a run of the capped line: %v", r)
		}
	}
	for _, who := range names[:maxNotifies] {
		runFor(t, runs, who, line)
	}

	// A NOTICE never.
	alice.send("NOTICE #lobby :dave")
	alice.quiet()
	notifies(t, h, 5+maxNotifies)
}

// TestNotifyAcrossNodes — someone on another node is on the network.
func TestNotifyAcrossNodes(t *testing.T) {
	h, a, b := newClusterHarness(t)
	h.setRules(allowDMs)
	alice, bob := h.dialTo(a, "alice"), h.dialTo(b, "bob")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	alice.join("#lobby")
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	alice.send("PRIVMSG bob :on node b")
	bob.expect("PRIVMSG bob :on node b")
	if r := runFor(t, notifies(t, h, 1), "bob", "on node b"); r["on"] != true {
		t.Fatalf("while bob is on node b: %v", r)
	}
	bob.send("QUIT")
	alice.expect("bob!bob@user/bob QUIT")
	alice.send("PRIVMSG bob :gone")
	if r := runFor(t, notifies(t, h, 2), "bob", "gone"); r["on"] != false {
		t.Fatalf("once bob has gone: %v", r)
	}
}

// TestReadMarkerMs — a read marker keeps its time in Unix milliseconds
// too, for rules to compare with a NOTIFY run's at_ms.
func TestReadMarkerMs(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(allowDMs)
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"), "draft/read-marker")
	bob.signIn("bob", h.token("b", "chat-app"))
	alice.send("PRIVMSG bob :hi")
	bob.expect("PRIVMSG bob :hi")
	alice.send("MARKREAD bob timestamp=2026-12-10T10:00:00.123Z")
	alice.expect("MARKREAD bob timestamp=2026-12-10T10:00:00.123Z")
	raw, found, err := h.env.KV.Get(context.Background(), "t1", nsRead, readKey("alice", convoID("alice", "bob")))
	if err != nil || !found {
		t.Fatalf("no marker: %v", err)
	}
	var d readDoc
	if err := json.Unmarshal(raw, &d); err != nil || d.Ms != time.Date(2026, 12, 10, 10, 0, 0, 123e6, time.UTC).UnixMilli() {
		t.Fatalf("marker %s: %v", raw, err)
	}
}

// plainText and mentioned, alone.
func TestPlainTextAndMentioned(t *testing.T) {
	for in, want := range map[string]string{
		"\x02bold\x02 and \x1ditalic\x1d":   "bold and italic",
		"\x0304red\x03 \x0312,01blue\x03!":  "red blue!",
		"\x03,5x":                           ",5x",
		"\x0399bottles":                     "bottles",
		"\x01ACTION waves\x01":              "waves",
		"plain, with digits 12 and a , too": "plain, with digits 12 and a , too",
	} {
		if got := plainText(in); got != want {
			t.Errorf("plainText(%q) = %q, want %q", in, got, want)
		}
	}
	got := mentioned("Bob: hi bob, carol's here; x, al-ice and [x]y é dave", "carol")
	if want := []string{"bob", "hi", "here", "al-ice", "and", "dave"}; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("mentioned = %v, want %v", got, want)
	}
	if n := len(mentioned(strings.Repeat("aa ab ac ad ae af ag ah ai aj ak al am an ao ap aq ar as at au av ", 2), "")); n != maxMentionWords {
		t.Errorf("%d words, want at most %d", n, maxMentionWords)
	}
}
