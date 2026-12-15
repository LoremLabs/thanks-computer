package irc

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/ergochat/irc-go/ircevent"
	"github.com/ergochat/irc-go/ircmsg"

	"github.com/loremlabs/thanks-computer/chassis/notebook"
	"github.com/loremlabs/thanks-computer/chassis/server/personality/tcp"
)

// listen serves the handler on a loopback port, as the head would hand
// it accepted connections, and returns the address.
func (h *harness) listen() string {
	h.t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = l.Close() })
	go func() {
		for i := 0; ; i++ {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			rc := tcp.RoutedConn{
				Conn: conn, RID: "tcp-" + strconv.Itoa(i), Listener: "irc",
				Tenant: "t1", Stack: "chat/_irc", Host: "chat.example",
				Emit: h.emit, AddFuel: func(f int64) { h.fuel.Add(f) },
			}
			go func() {
				_ = h.srv.ServeConn(h.ctx, rc)
				_ = conn.Close()
			}()
		}
	}()
	return l.Addr().String()
}

// ircgoClient is irc-go's client configured as a chat client built on it
// configures it: the capabilities such a client asks for, SASL PLAIN with
// the nick as the login and an id_token as the password, and callbacks
// for joining and history.
type ircgoClient struct {
	conn    *ircevent.Connection
	joined  chan string
	history chan []string
	said    chan string
}

func newIRCGoClient(t *testing.T, addr, nick, token string) *ircgoClient {
	t.Helper()
	p := &ircgoClient{joined: make(chan string, 8), history: make(chan []string, 8), said: make(chan string, 64)}
	p.conn = &ircevent.Connection{
		Server: addr, Nick: nick, User: nick, RealName: "chat",
		UseSASL: true, SASLLogin: nick, SASLPassword: token,
		RequestCaps: []string{
			"server-time", "message-tags", "echo-message", "batch",
			"draft/chathistory", "draft/event-playback",
			"account-tag", "away-notify", "multi-prefix",
		},
		QuitMessage: "chat", Version: "chat", Timeout: 5 * time.Second,
		Log: log.New(io.Discard, "", 0),
	}
	p.conn.AddConnectCallback(func(ircmsg.Message) { p.conn.Join("#lobby") })
	p.conn.AddCallback("JOIN", func(m ircmsg.Message) {
		if m.Nick() == p.conn.CurrentNick() {
			p.conn.Send("CHATHISTORY", "LATEST", "#lobby", "*", "50")
		}
		p.joined <- m.Nick()
	})
	p.conn.AddCallback("PRIVMSG", func(m ircmsg.Message) {
		_, id := m.GetTag("msgid")
		p.said <- m.Nick() + ": " + m.Params[1] + " [" + id + "]"
	})
	p.conn.AddBatchCallback(func(b *ircevent.Batch) bool {
		if len(b.Params) < 2 || b.Params[1] != "chathistory" {
			return false
		}
		var lines []string
		for _, item := range b.Items {
			lines = append(lines, item.Message.Nick()+": "+item.Message.Params[1])
		}
		p.history <- lines
		return true
	})
	if err := p.conn.Connect(); err != nil {
		t.Fatalf("%s: connect: %v", nick, err)
	}
	go p.conn.Loop()
	t.Cleanup(p.conn.Quit)
	return p
}

func recv[T any](t *testing.T, ch chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

// TestIRCGoClientCompat — irc-go's client library, configured as a chat
// client built on it configures it, signs in, joins, gets history, and
// talks.
func TestIRCGoClientCompat(t *testing.T) {
	h := newHarness(t, nil)
	addr := h.listen()

	alice := newIRCGoClient(t, addr, "alice", h.token("a", "chat-app"))
	if got := recv(t, alice.joined, "alice's join"); got != "alice" {
		t.Fatalf("joined as %q", got)
	}
	if got := recv(t, alice.history, "alice's history"); len(got) != 0 {
		t.Errorf("history of a new channel = %v", got)
	}
	acked := alice.conn.AcknowledgedCaps()
	for _, cp := range []string{"echo-message", "batch", "draft/chathistory", "server-time", "message-tags", "account-tag"} {
		if _, ok := acked[cp]; !ok {
			t.Errorf("%s not acknowledged (got %v)", cp, acked)
		}
	}
	if err := alice.conn.Privmsg("#lobby", "first"); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, alice.said, "alice's echo"); got[:13] != "alice: first " {
		t.Errorf("echo = %q", got)
	}

	// Bob, joining later, gets the history, then hears alice live.
	bob := newIRCGoClient(t, addr, "bob", h.token("b", "chat-app"))
	recv(t, bob.joined, "bob's join")
	if got := recv(t, bob.history, "bob's history"); len(got) != 1 || got[0] != "alice: first" {
		t.Errorf("bob's history = %v", got)
	}
	recv(t, alice.joined, "bob's join, as alice sees it")
	_ = alice.conn.Privmsg("#lobby", "second")
	if got := recv(t, bob.said, "alice's message"); got[:14] != "alice: second " {
		t.Errorf("bob heard %q", got)
	}

	// A sign-in the stack refuses fails the way such a client expects.
	h.setRules(func(map[string]any) (map[string]any, error) { return nil, nil })
	c := &ircevent.Connection{
		Server: addr, Nick: "carol", User: "carol", UseSASL: true, SASLLogin: "carol",
		SASLPassword: h.token("c", "chat-app"), Timeout: 5 * time.Second, Log: log.New(io.Discard, "", 0),
	}
	if err := c.Connect(); err == nil {
		c.Quit()
		t.Fatal("a sign-in with no verdict connected")
	}
}

// TestSequencerDeliversInLogOrder — whatever order entries are offered in,
// members hear them in seq order, once; a gap is filled from the log, and
// one the log no longer has (expired) is skipped.
func TestSequencerDeliversInLogOrder(t *testing.T) {
	h := newHarness(t, nil)
	alice := h.dial("alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	ch := h.srv.network("t1").channels["#lobby"]
	ctx := context.Background()
	add := func(text string, ttl time.Duration) (int64, notebook.Entry) {
		data, _ := json.Marshal(said{Nick: "bob", Account: "bob", Text: text, Conn: "elsewhere"})
		res, err := h.srv.logs.Append(ctx, notebook.AppendReq{Ref: ch.ref, Type: typePrivmsg, Data: data, ObjectKey: objectKey(), TTL: ttl})
		if err != nil {
			t.Fatal(err)
		}
		return res.Generation, notebook.Entry{Seq: res.Seq, At: res.At, Type: typePrivmsg, Data: data}
	}
	gen, one := add("one", time.Hour)
	_, two := add("two", time.Hour)
	_, three := add("three", time.Hour)
	ch.offer(gen, three)
	ch.offer(gen, two)
	ch.offer(gen, one)
	ch.offer(gen, two) // again: dropped
	for _, want := range []string{"one", "two", "three"} {
		alice.expect("PRIVMSG #lobby :"+want, "PRIVMSG #lobby :"+map[string]string{"one": "two", "two": "three", "three": "x"}[want])
	}

	// Four is only in the log: five waits for it, then the log fills it.
	add("four", time.Hour)
	_, five := add("five", time.Hour)
	ch.offer(gen, five)
	alice.expect("PRIVMSG #lobby :four", "five")
	alice.expect("PRIVMSG #lobby :five")

	// Six expired before anyone read it: seven doesn't wait for it forever.
	add("six", time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	_, seven := add("seven", time.Hour)
	ch.offer(gen, seven)
	alice.expect("PRIVMSG #lobby :seven", "six")
	alice.quiet()

	ch.mu.Lock()
	next := ch.next
	ch.mu.Unlock()
	if next != 8 {
		t.Errorf("next = %d, want 8", next)
	}
}
