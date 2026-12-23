package irc

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/server/personality/tcp"
)

// TestSignInAndChat — two people sign in, join, and talk: the message is
// a run, then the log, then everyone in the channel, tagged with the time,
// the msgid and the account; the sender hears it back only with
// echo-message.
func TestSignInAndChat(t *testing.T) {
	h := newHarness(t, nil)
	alice, bob := h.dial("alice"), h.dial("bob")
	if got := alice.signIn("alice", h.token("sub-a", "chat-app"), "server-time", "message-tags", "account-tag", "echo-message"); !strings.Contains(got, " alice!alice@user/alice alice :") {
		t.Errorf("900 = %q", got)
	}
	bob.signIn("bob", h.token("sub-b", "chat-app"), "server-time", "message-tags", "account-tag")
	alice.join("#lobby")
	bob.join("#lobby")
	alice.expect("JOIN #lobby") // bob's

	alice.send("PRIVMSG #lobby :hello, bob")
	got := bob.expect("PRIVMSG #lobby")
	if !strings.HasSuffix(got, ":alice!alice@user/alice PRIVMSG #lobby :hello, bob") ||
		!strings.Contains(got, "account=alice") || !strings.Contains(got, "msgid=") || !strings.Contains(got, "time=") {
		t.Errorf("bob got %q", got)
	}
	alice.expect("PRIVMSG #lobby :hello, bob") // echo-message

	bob.send("PRIVMSG #lobby :hi")
	alice.expect("bob!bob@user/bob PRIVMSG #lobby :hi")
	bob.quiet() // no echo without echo-message

	msgs := h.eventsWith("PRIVMSG")
	if len(msgs) != 2 || msgs[0]["text"] != "hello, bob" || msgs[0]["account"] != "alice" || msgs[0]["target"] != "#lobby" {
		t.Errorf("PRIVMSG runs = %v", msgs)
	}
	if h.fuel.Load() == 0 {
		t.Error("fan-out was not charged")
	}
}

// TestSignInFailsClosed — a sign-in needs the stack to say "allow". With
// no verdict, an error, or a "deny", it is refused, and so is the
// registration that follows.
func TestSignInFailsClosed(t *testing.T) {
	for name, r := range map[string]rules{
		"no verdict": func(map[string]any) (map[string]any, error) { return nil, nil },
		"run failed": func(map[string]any) (map[string]any, error) { return nil, tcp.ErrRunFailed },
		"timed out":  func(map[string]any) (map[string]any, error) { return nil, tcp.ErrRunTimeout },
		"denied": func(map[string]any) (map[string]any, error) {
			return map[string]any{"action": "deny", "reason": "not on the list"}, nil
		},
		"admission": func(map[string]any) (map[string]any, error) {
			return nil, &tcp.DeniedError{Status: 429, Reason: "slow down"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.setRules(r)
			c := h.dial("mallory")
			c.send("CAP LS 302", "CAP REQ sasl", "NICK mallory", "USER m s e :x", "AUTHENTICATE PLAIN")
			c.expect("AUTHENTICATE +")
			c.send(plain("mallory", h.token("sub-m", "chat-app"))...)
			c.expect(" 904 ", " 900 ", " 903 ")
			c.send("CAP END")
			c.expect("ERROR", " 001 ")
			c.closed()
			if logins := h.eventsWith("LOGIN"); len(logins) != 1 {
				t.Errorf("%d LOGIN runs, want 1", len(logins))
			}
		})
	}
}

// TestSignInRefusesABadToken — a token the verifier refuses never reaches
// the stack, and after three tries the connection is closed.
func TestSignInRefusesABadToken(t *testing.T) {
	h := newHarness(t, nil)
	c := h.dial("x")
	c.send("CAP LS 302", "CAP REQ sasl", "NICK x1", "USER x s e :x")
	for i := 0; i < 3; i++ {
		c.send("AUTHENTICATE PLAIN")
		c.expect("AUTHENTICATE +")
		c.send(plain("x1", "eyJ.forged.token")...)
		c.expect(" 904 ", " 900 ")
	}
	c.expect("ERROR :Closing link: Too many failed sign-ins")
	c.closed()
	if n := len(h.eventsWith("LOGIN")); n != 0 {
		t.Errorf("%d LOGIN runs for a refused token", n)
	}
}

// TestNoSignInNoEntry — registering without SASL is refused.
func TestNoSignInNoEntry(t *testing.T) {
	h := newHarness(t, nil)
	c := h.dial("guest")
	c.send("NICK guest", "USER guest s e :x")
	c.expect("ERROR", " 001 ")
	c.closed()
}

// TestTokenNeverLeaves — the id_token is in no log line, no event, and no
// reply, at debug level, through a sign-in that succeeds and one that
// fails.
func TestTokenNeverLeaves(t *testing.T) {
	h := newHarness(t, nil)
	good := h.token("sub-a", "chat-app")
	c := h.dial("alice")
	var replies []string
	c.signIn("alice", good)
	c.join("#lobby")
	c.send("PRIVMSG #lobby :hi")
	c.send("QUIT :bye")
	for {
		_ = c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		l, err := c.r.ReadString('\n')
		if err != nil {
			break
		}
		replies = append(replies, l)
	}
	bad := "eyJ.not-trusted." + strings.Repeat("Z", 900)
	d := h.dial("bob")
	d.send("CAP LS 302", "CAP REQ sasl", "NICK bob", "USER b s e :x", "AUTHENTICATE PLAIN")
	d.expect("AUTHENTICATE +")
	d.send(plain("bob", bad)...)
	replies = append(replies, d.expect(" 904 "))
	<-c.done

	secrets := []string{good, bad, good[len(good)-12:], bad[len(bad)-40:]}
	check := func(where, s string) {
		for _, sec := range secrets {
			if strings.Contains(s, sec) {
				t.Errorf("the token is in %s: %q", where, s)
			}
		}
	}
	for _, e := range h.logs.All() {
		check("a log line", e.Message)
		for k, v := range e.ContextMap() {
			check("log field "+k, fmt.Sprint(v))
		}
	}
	h.mu.Lock()
	for _, e := range h.events {
		check("an event", e)
	}
	h.mu.Unlock()
	for _, r := range replies {
		check("a reply", r)
	}
	if h.logs.Len() == 0 {
		t.Fatal("no log lines were captured; the check above proves nothing")
	}
}

// TestNickBinding — an identity keeps the nick it first signed in with;
// another identity can't have it.
func TestNickBinding(t *testing.T) {
	h := newHarness(t, nil)
	matt := h.token("sub-matt", "chat-app")
	h.dial("m1").signIn("matt", matt)

	// The same identity asking for another nick gets its own.
	c := h.dial("m2")
	if got := c.signIn("other", matt); !strings.Contains(got, " matt :You are now logged in as matt") {
		t.Errorf("900 = %q, want the bound nick", got)
	}

	// Someone else asking for "matt" is refused with 902.
	d := h.dial("imposter")
	d.send("CAP LS 302", "CAP REQ sasl", "NICK matt", "USER x s e :x", "AUTHENTICATE PLAIN")
	d.expect("AUTHENTICATE +")
	d.send(plain("Matt", h.token("sub-other", "chat-app"))...)
	d.expect(" 902 ", " 900 ")

	// The stack saw the nick that would be bound, and whether it was new.
	logins := h.eventsWith("LOGIN")
	if len(logins) < 2 || logins[0]["new"] != true || logins[1]["new"] != false || logins[1]["nick"] != "matt" {
		t.Errorf("LOGIN facts = %v", logins)
	}
}

// TestSignInAsTheAccount — a sign-in that asks for no nick (the authcid
// "*") is the identity's account, if it has one, whatever nick the
// connection gave. With none it is refused, saying a nick is needed:
// before any run, with nothing bound, and only to a token that checks.
func TestSignInAsTheAccount(t *testing.T) {
	h := newHarness(t, nil)
	matt := h.token("sub-matt", "chat-app")
	auth := func(c *testClient, nick, token string) {
		t.Helper()
		c.send("CAP LS 302", "CAP REQ sasl", "NICK "+nick, "USER x s e :x", "AUTHENTICATE PLAIN")
		c.expect("AUTHENTICATE +")
		c.send(plain(asAccount, token)...)
	}

	// No account yet: a nick is needed, and nothing was asked of the stack
	// or kept.
	c := h.dial("new")
	auth(c, "someone", matt)
	c.expect("FAIL AUTHENTICATE NICK_NEEDED", " 900 ")
	c.expect(" 904 ", " 900 ")
	if n := len(h.eventsWith("LOGIN")); n != 0 {
		t.Errorf("%d LOGIN runs for a sign-in that asked for no nick", n)
	}
	if d, ok := acctOf(h, h.srv, "sub-matt"); ok {
		t.Errorf("an account was kept: %+v", d)
	}

	// With one: signed in as it, and on the network under it.
	h.dial("m1").signIn("matt", matt)
	c = h.dial("m2")
	auth(c, "someone", matt)
	if got := c.expect(" 900 ", " 904 "); !strings.Contains(got, " matt :You are now logged in as matt") {
		t.Errorf("900 = %q, want the account", got)
	}
	c.send("CAP END")
	c.expect(" 001 matt ")

	// A token that doesn't check learns nothing of either.
	for _, sub := range []string{"sub-matt", "sub-nobody"} {
		d := h.dial("bad-" + sub)
		auth(d, "someone", h.token(sub, "chat-app")+"x")
		d.expect(" 904 ", "NICK_NEEDED", " 900 ")
	}
}

// TestJoinFailsClosed — like a sign-in, a JOIN needs the stack's allow: a
// stack that says nothing about channels has none.
func TestJoinFailsClosed(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(func(f map[string]any) (map[string]any, error) {
		if f["cmd"] == "JOIN" {
			return nil, nil
		}
		return allowLogins(f)
	})
	alice := h.dial("alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.send("JOIN #lobby")
	alice.expect("474 alice #lobby :Cannot join channel", "JOIN #lobby")
	if n := len(h.eventsWith("JOIN")); n != 1 {
		t.Errorf("%d JOIN runs", n)
	}
	alice.send("PRIVMSG #lobby :hi")
	alice.expect("404 alice #lobby")
}

// TestJoinAndMessagePolicy — the stack refuses a channel, and a message.
// A refused message is in nobody's channel and nobody's history.
func TestJoinAndMessagePolicy(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(func(f map[string]any) (map[string]any, error) {
		switch {
		case f["cmd"] == "JOIN" && f["channel"] != "#lobby":
			return map[string]any{"action": "deny", "reason": "only #lobby"}, nil
		case f["cmd"] == "PRIVMSG" && strings.Contains(fmt.Sprint(f["text"]), "sk-"):
			return map[string]any{"action": "deny", "reason": "that looks like a key"}, nil
		}
		return allowLogins(f)
	})
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"), "batch", "draft/chathistory")
	bob.signIn("bob", h.token("b", "chat-app"))
	alice.send("JOIN #secret")
	alice.expect("474 alice #secret :Cannot join channel: only #lobby")
	alice.join("#lobby")
	bob.join("#lobby")
	alice.expect("JOIN #lobby")

	bob.send("PRIVMSG #lobby :my key is sk-12345")
	bob.expect("404 bob #lobby :Message refused: that looks like a key")
	bob.send("PRIVMSG #lobby :never mind")
	alice.expect("PRIVMSG #lobby :never mind", "sk-12345")

	alice.send("CHATHISTORY LATEST #lobby * 50")
	alice.expect("BATCH +")
	alice.expect("PRIVMSG #lobby :never mind", "sk-12345")
	alice.expect("BATCH -", "sk-12345")
}

// TestUnsafeTextRefused — ESC and other C0 controls are refused before
// any run; IRC's formatting codes and /me pass.
func TestUnsafeTextRefused(t *testing.T) {
	h := newHarness(t, nil)
	c := h.dial("alice")
	c.signIn("alice", h.token("a", "chat-app"), "echo-message")
	c.join("#lobby")
	c.send("PRIVMSG #lobby :\x1b[2Jgotcha")
	c.expect("404 alice #lobby :Control characters aren't allowed")
	c.send("PRIVMSG #lobby :\x01ACTION waves\x01", "PRIVMSG #lobby :\x02bold\x02 and \x0304red")
	c.expect("ACTION waves")
	c.expect("bold")
	if n := len(h.eventsWith("PRIVMSG")); n != 2 {
		t.Errorf("%d PRIVMSG runs, want 2 (the refused one never runs)", n)
	}
}

// TestHistoryLatest — CHATHISTORY LATEST in a chathistory batch, as a
// client asks for it on joining, and after a msgid.
func TestHistoryLatest(t *testing.T) {
	h := newHarness(t, nil)
	alice := h.dial("alice")
	alice.signIn("alice", h.token("a", "chat-app"), "echo-message", "message-tags")
	alice.join("#lobby")
	var ids []string
	for _, s := range []string{"one", "two", "three"} {
		alice.send("PRIVMSG #lobby :" + s)
		l := alice.expect("PRIVMSG #lobby :" + s)
		ids = append(ids, tag(l, "msgid"))
	}

	bob := h.dial("bob")
	bob.signIn("bob", h.token("b", "chat-app"), "batch", "draft/chathistory", "server-time", "message-tags", "account-tag")
	bob.join("#lobby")
	bob.send("CHATHISTORY LATEST #lobby * 50")
	open := bob.expect("BATCH +")
	if !strings.HasSuffix(open, " chathistory #lobby") {
		t.Errorf("batch opened as %q", open)
	}
	id := strings.Fields(open)[2][1:]
	for i, s := range []string{"one", "two", "three"} {
		l := bob.line()
		if !strings.Contains(l, "batch="+id) || !strings.HasSuffix(l, "PRIVMSG #lobby :"+s) || tag(l, "msgid") != ids[i] || tag(l, "time") == "" {
			t.Errorf("history line %d = %q (msgid want %s)", i, l, ids[i])
		}
	}
	if l := bob.line(); l != ":chat.example BATCH -"+id {
		t.Errorf("batch closed as %q", l)
	}

	bob.send("CHATHISTORY LATEST #lobby msgid=" + ids[0] + " 50")
	bob.expect("BATCH +")
	bob.expect("PRIVMSG #lobby :two", ":one")
	bob.expect("PRIVMSG #lobby :three")
	bob.expect("BATCH -")

	// Only a channel you're in.
	carol := h.dial("carol")
	carol.signIn("carol", h.token("c", "chat-app"))
	carol.send("CHATHISTORY LATEST #lobby * 50")
	carol.expect("FAIL CHATHISTORY INVALID_TARGET", "PRIVMSG")
}

func tag(line, name string) string {
	if !strings.HasPrefix(line, "@") {
		return ""
	}
	tags, _, _ := strings.Cut(line[1:], " ")
	for _, kv := range strings.Split(tags, ";") {
		if k, v, _ := strings.Cut(kv, "="); k == name {
			return v
		}
	}
	return ""
}

// TestPresenceFollowsTheAccount — a second connection of an account shows
// others nothing, and neither does one of two leaving; the last one
// leaving is a QUIT. Each connection still hears its own JOIN, which is
// what makes a client fetch history.
func TestPresenceFollowsTheAccount(t *testing.T) {
	h := newHarness(t, nil)
	tokA := h.token("a", "chat-app")
	bob := h.dial("bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")

	a1 := h.dial("a1")
	a1.signIn("alice", tokA)
	a1.join("#lobby")
	bob.expect("alice!alice@user/alice JOIN #lobby")

	a2 := h.dial("a2")
	a2.signIn("alice", tokA)
	a2.send("JOIN #lobby")
	a2.expect("alice!alice@user/alice JOIN #lobby")
	if names := a2.expect(" 353 "); !strings.HasSuffix(names, ":alice bob") {
		t.Errorf("names = %q (one alice, however many connections)", names)
	}
	bob.quiet()

	a1.send("QUIT :laptop closed")
	a1.closed()
	bob.quiet()

	// Messages from either connection come from alice.
	a2.send("PRIVMSG #lobby :still here")
	bob.expect("alice!alice@user/alice PRIVMSG #lobby :still here")

	a2.send("QUIT :done")
	bob.expect("alice!alice@user/alice QUIT :Quit: done")
	<-a2.done // the QUIT run is after the fact

	quits := h.eventsWith("QUIT")
	if len(quits) != 2 {
		t.Errorf("%d QUIT runs, want one per connection", len(quits))
	}
}

// TestPartWhileStillConnected — an account that leaves a channel on one
// connection, while another connection keeps it on the network, shows
// that channel a PART, not a QUIT.
func TestPartWhileStillConnected(t *testing.T) {
	h := newHarness(t, nil)
	tokA := h.token("a", "chat-app")
	bob := h.dial("bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	a1, a2 := h.dial("a1"), h.dial("a2")
	a1.signIn("alice", tokA)
	a2.signIn("alice", tokA)
	a1.join("#lobby")
	bob.expect("JOIN #lobby")
	a2.join("#other")

	a1.send("QUIT :bye")
	bob.expect("alice!alice@user/alice PART #lobby :Quit: bye", "QUIT")
}

// TestStackRefusesMidConnection — once the stack's route no longer
// stands, the connection is over.
func TestStackRefusesMidConnection(t *testing.T) {
	h := newHarness(t, nil)
	c := h.dial("alice")
	c.signIn("alice", h.token("a", "chat-app"))
	h.setRules(func(f map[string]any) (map[string]any, error) {
		if f["cmd"] == "JOIN" {
			return nil, tcp.ErrRerouted
		}
		return nil, nil
	})
	c.send("JOIN #lobby")
	c.closed()
	if err := <-c.done; !errors.Is(err, tcp.ErrRerouted) {
		t.Errorf("ServeConn = %v, want ErrRerouted", err)
	}
}

// TestPingTimeout — a quiet client is PINGed, and dropped if it stays
// quiet.
func TestPingTimeout(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.pingInterval, s.pingTimeout = 100*time.Millisecond, 100*time.Millisecond })
	c := h.dial("alice")
	c.signIn("alice", h.token("a", "chat-app"))
	c.expect("PING chat.example")
	c.send("PONG chat.example")
	c.expect("PING chat.example")
	c.expect("ERROR :Closing link: Ping timeout")
	c.closed()
}

// TestRegistrationTimeout — a connection that never signs in is closed.
func TestRegistrationTimeout(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.registerTimeout = 100 * time.Millisecond })
	c := h.dial("slow")
	c.send("CAP LS 302")
	c.expect("ERROR :Closing link: Registration timed out")
	c.closed()
}

// TestCapNegotiation — the capabilities a chat client asks for, one REQ
// each as irc-go's client sends them: offered ones are ACKed, the rest
// NAKed.
func TestCapNegotiation(t *testing.T) {
	h := newHarness(t, nil)
	c := h.dial("x")
	c.send("CAP LS 302")
	if ls := c.expect("CAP * LS"); !strings.Contains(ls, "sasl=PLAIN") || !strings.Contains(ls, "draft/chathistory") {
		t.Errorf("CAP LS = %q", ls)
	}
	for cp, ack := range map[string]bool{
		"server-time": true, "message-tags": true, "echo-message": true, "batch": true,
		"draft/chathistory": true, "account-tag": true, "multi-prefix": true, "sasl": true,
		"draft/event-playback": false, "away-notify": false,
	} {
		c.send("CAP REQ " + cp)
		want := "NAK"
		if ack {
			want = "ACK"
		}
		if got := c.line(); !strings.HasSuffix(got, " "+want+" "+cp) && !strings.HasSuffix(got, " "+want+" :"+cp) {
			t.Errorf("CAP REQ %s = %q, want %s", cp, got, want)
		}
	}
}

// TestNotInChannel — talking in a channel you haven't joined, or to
// nobody, is refused.
func TestNotInChannel(t *testing.T) {
	h := newHarness(t, nil)
	c := h.dial("alice")
	c.signIn("alice", h.token("a", "chat-app"))
	c.send("PRIVMSG #lobby :hi")
	c.expect("404 alice #lobby")
	c.send("PRIVMSG bob :hi")
	c.expect("401 alice bob :No such nick")
	c.send("NOTICE bob :hi", "PING x")
	c.expect("PONG", "401") // a NOTICE is never answered
	if n := len(h.eventsWith("PRIVMSG")) + len(h.eventsWith("NOTICE")); n != 0 {
		t.Errorf("%d message runs for messages that went nowhere", n)
	}
}
