package irc

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/loremlabs/thanks-computer/chassis/notebook"
)

// allowTopicFor is allowLogins plus topic changes by the given accounts.
func allowTopicFor(accounts ...string) rules {
	return func(f map[string]any) (map[string]any, error) {
		if f["cmd"] == "TOPIC" {
			for _, a := range accounts {
				if f["account"] == a {
					return map[string]any{"action": "allow"}, nil
				}
			}
			return nil, nil
		}
		return allowLogins(f)
	}
}

// TestTopic — a topic is read by anyone in the channel, changed only with
// the stack's allow, announced to the channel, shown on JOIN, cleared with
// an empty one, and not played back as a message.
func TestTopic(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(allowTopicFor("alice"))
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"), "batch", "draft/chathistory")
	alice.join("#lobby")
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")

	bob.send("TOPIC #lobby")
	bob.expect("331 bob #lobby :No topic is set")
	// No allow, no change: a topic is shown to everyone who joins.
	bob.send("TOPIC #lobby :bob was here")
	bob.expect("482 bob #lobby :You can't change this channel's topic")

	alice.send("TOPIC #lobby :welcome to the lobby")
	alice.expect(":alice!alice@user/alice TOPIC #lobby :welcome to the lobby")
	bob.expect(":alice!alice@user/alice TOPIC #lobby :welcome to the lobby", "bob was here")
	bob.send("TOPIC #lobby")
	bob.expect("332 bob #lobby :welcome to the lobby")
	bob.expect("333 bob #lobby alice ")

	carol := h.dial("carol")
	carol.signIn("carol", h.token("c", "chat-app"))
	carol.send("JOIN #lobby")
	carol.expect("carol!carol@user/carol JOIN #lobby")
	carol.expect("332 carol #lobby :welcome to the lobby")
	carol.expect("333 carol #lobby alice ")
	carol.expect(" 366 ")
	alice.expect("carol!carol@user/carol JOIN #lobby")
	bob.expect("carol!carol@user/carol JOIN #lobby")

	// The change is in the log, but history is what was said.
	bob.send("PRIVMSG #lobby :hi")
	alice.expect("PRIVMSG #lobby :hi")
	carol.expect("PRIVMSG #lobby :hi")
	bob.send("CHATHISTORY LATEST #lobby * 50")
	bob.expect("BATCH +")
	bob.expect("PRIVMSG #lobby :hi", "welcome to the lobby")
	bob.expect("BATCH -", "welcome to the lobby")

	alice.send("TOPIC #lobby :")
	alice.expect("TOPIC #lobby")
	if l := bob.expect("alice!alice@user/alice TOPIC #lobby"); !strings.HasSuffix(l, "TOPIC #lobby :") {
		t.Errorf("a cleared topic reached bob as %q, want an empty one (not a query)", l)
	}
	carol.expect("alice!alice@user/alice TOPIC #lobby")
	bob.send("TOPIC #lobby")
	bob.expect("331 bob #lobby :No topic is set")
}

// TestTopicAcrossNodes — a change on one node is heard on the others, and a
// node that sets the channel up later shows it on JOIN.
func TestTopicAcrossNodes(t *testing.T) {
	h, a, b := newClusterHarness(t)
	h.setRules(allowTopicFor("alice"))
	alice := h.dialTo(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")

	alice.send("TOPIC #lobby :set on node a")
	alice.expect("TOPIC #lobby :set on node a")
	bob.expect(":alice!alice@user/alice TOPIC #lobby :set on node a")

	c := h.addNode("node-c")
	carol := h.dialTo(c, "carol")
	carol.signIn("carol", h.token("c", "chat-app"))
	carol.send("JOIN #lobby")
	carol.expect("332 carol #lobby :set on node a")
	carol.expect("333 carol #lobby alice ")
	alice.expect("carol!carol@user/carol JOIN #lobby")
	bob.expect("carol!carol@user/carol JOIN #lobby")
}

// TestTopicLastWriterWins — two changes made at once may reach the log in
// either order; every node keeps the later one, so a change that lost is
// neither shown nor kept.
func TestTopicLastWriterWins(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	older := topicDoc{Text: "older", Setter: "zed", At: now}
	newer := topicDoc{Text: "newer", Setter: "amy", At: now.Add(time.Millisecond)}
	if !newer.newer(older) || older.newer(newer) {
		t.Fatal("the later change must win, whoever set it")
	}
	tieA := topicDoc{Text: "a", Setter: "amy", At: now}
	tieB := topicDoc{Text: "b", Setter: "bob", At: now}
	if !tieB.newer(tieA) || tieA.newer(tieB) || tieA.newer(tieA) {
		t.Fatal("a tie must settle the same way everywhere, and a topic is not newer than itself")
	}

	ch := &channel{name: "#lobby", members: map[*client]int64{}}
	entry := func(seq int64, d topicDoc) notebook.Entry {
		b, _ := json.Marshal(d)
		return notebook.Entry{Seq: seq, Type: typeTopic, Data: b}
	}
	ch.topicLocked(entry(1, newer))
	ch.topicLocked(entry(2, older)) // appended later, set earlier
	if ch.topic.Text != "newer" {
		t.Fatalf("topic = %q after an older change arrived late, want %q", ch.topic.Text, "newer")
	}
}

func TestTruncTopic(t *testing.T) {
	long := strings.Repeat("é", topicLen) // two bytes each
	got := truncTopic(long)
	if len(got) > topicLen || !utf8.ValidString(got) || len(got) < topicLen-1 {
		t.Fatalf("truncTopic gave %d bytes (valid UTF-8: %v), want at most %d, whole characters", len(got), utf8.ValidString(got), topicLen)
	}
	if truncTopic("short") != "short" {
		t.Fatal("a short topic must pass unchanged")
	}
}
