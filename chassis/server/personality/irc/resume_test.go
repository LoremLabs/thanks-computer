package irc

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/server/personality/tcp"
)

// held is a client whose socket something in front of the nodes holds, as
// the head will hold one for a handler: the client keeps one pipe for the
// whole test, and what the node is given is a connection it can park and
// release (tcp.RoutedConn's Park, Release and Resumed).
type held struct {
	*testClient
	h    *harness
	edge net.Conn // the far end of the client's pipe: the holder's

	mu       sync.Mutex
	token    []byte
	unread   []byte
	released chan struct{} // a value each time a node released the connection
	ended    chan struct{} // closed once a node ended it instead
}

// heldConn is the connection one node is given for a held client.
type heldConn struct {
	net.Conn // the holder's end of the client's pipe

	mu     sync.Mutex
	pre    []byte // what the node before this one read and did not act on
	parked bool
}

func (c *heldConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	if len(c.pre) > 0 {
		n := copy(p, c.pre)
		c.pre = c.pre[n:]
		c.mu.Unlock()
		return n, nil
	}
	parked := c.parked
	c.mu.Unlock()
	if parked {
		return 0, tcp.ErrParked
	}
	n, err := c.Conn.Read(p)
	if err != nil {
		c.mu.Lock()
		parked = c.parked
		c.mu.Unlock()
		if parked {
			return n, tcp.ErrParked
		}
	}
	return n, err
}

// SetReadDeadline is the handler's until the connection is parked: then
// the deadline that woke its reader stands.
func (c *heldConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.parked {
		return nil
	}
	return c.Conn.SetReadDeadline(t)
}

func (c *heldConn) park(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.parked = true
	return c.Conn.SetReadDeadline(time.Now())
}

// dialHeld opens a held client's connection to one node.
func (h *harness) dialHeld(srv *server, name string) *held {
	h.t.Helper()
	edge, cli := net.Pipe()
	hc := &held{
		testClient: &testClient{t: h.t, name: name, conn: cli, r: bufio.NewReader(cli), done: make(chan error, 1)},
		h:          h, edge: edge, released: make(chan struct{}, 4), ended: make(chan struct{}),
	}
	h.t.Cleanup(func() { _ = cli.Close(); _ = edge.Close() })
	h.saysWhy.Do(func() { h.t.Cleanup(h.whyNot) })
	hc.serveOn(srv, nil, nil)
	return hc
}

// whyNot says, for a test that failed, what the nodes logged about
// handing connections on: the reason one was ended instead is there.
func (h *harness) whyNot() {
	if !h.t.Failed() {
		return
	}
	for _, e := range h.logs.All() {
		if strings.Contains(e.Message, "handed on") || strings.Contains(e.Message, "carried on") ||
			strings.Contains(e.Message, "carrying on") || strings.Contains(e.Message, "park") {
			h.t.Logf("log: %s %v", e.Message, e.ContextMap())
		}
	}
}

// serveOn gives a node the connection: new, or with what the node before
// it released. false: the node turned it away before taking it, as the
// head lets a handler do (tcp.Admitter), and it is still the edge's to
// take elsewhere.
func (hc *held) serveOn(srv *server, token, unread []byte) bool {
	conn := &heldConn{Conn: hc.edge, pre: unread}
	_ = hc.edge.SetReadDeadline(time.Time{})
	handed := false
	rc := tcp.RoutedConn{
		Conn: conn, RID: hc.name + "-" + string(rune('a'+hc.h.n.Add(1))), Listener: "irc",
		Tenant: "t1", Stack: "chat/_irc", Host: "chat.example",
		Emit: hc.h.emit, AddFuel: func(f int64) { hc.h.fuel.Add(f) },
		Park:    conn.park,
		Resumed: token,
		Release: func(state, unread []byte) error {
			hc.mu.Lock()
			hc.token, hc.unread = append([]byte(nil), state...), append([]byte(nil), unread...)
			hc.mu.Unlock()
			handed = true
			return nil
		},
	}
	if srv.Admit(rc) != nil {
		return false
	}
	go func() {
		_ = srv.ServeConn(hc.h.ctx, rc)
		if handed {
			hc.released <- struct{}{}
			return
		}
		_ = hc.edge.Close() // the head closes a connection nobody released
		close(hc.ended)
	}()
	return true
}

// wasReleased waits for the node to hand the connection back.
func (hc *held) wasReleased() {
	hc.t.Helper()
	select {
	case <-hc.released:
	case <-hc.ended:
		hc.t.Fatalf("%s: the node ended the connection instead of releasing it", hc.name)
	case <-time.After(3 * time.Second):
		hc.t.Fatalf("%s: the node never released the connection", hc.name)
	}
}

// resumeOn gives the next node what the last one released.
func (hc *held) resumeOn(srv *server) bool {
	hc.t.Helper()
	hc.mu.Lock()
	token, unread := hc.token, hc.unread
	hc.mu.Unlock()
	return hc.serveOn(srv, token, unread)
}

// move hands the client from a node that is stopping to another.
func (hc *held) move(from, to *server) {
	hc.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	hc.t.Cleanup(cancel)
	go func() { _ = from.Drain(ctx) }()
	hc.wasReleased()
	hc.resumeOn(to)
}

// drain stops a node, and gives its held clients time to be released.
func (h *harness) drain(s *server) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	h.t.Cleanup(cancel)
	go func() { _ = s.Drain(ctx) }()
}

// dialResumed opens a connection that claims a session with token.
func (h *harness) dialResumed(srv *server, name, token string) *testClient {
	h.t.Helper()
	srvEnd, cliEnd := net.Pipe()
	rc := tcp.RoutedConn{
		Conn: srvEnd, RID: name + "-" + string(rune('a'+h.n.Add(1))), Listener: "irc",
		Tenant: "t1", Stack: "chat/_irc", Host: "chat.example",
		Emit: h.emit, AddFuel: func(f int64) { h.fuel.Add(f) },
		Resumed: []byte(token),
	}
	c := &testClient{t: h.t, name: name, conn: cliEnd, r: bufio.NewReader(cliEnd), done: make(chan error, 1)}
	go func() {
		err := srv.ServeConn(h.ctx, rc)
		_ = srvEnd.Close()
		c.done <- err
	}()
	h.t.Cleanup(func() { _ = cliEnd.Close() })
	return c
}

const restarting = "ERROR :Closing link: Server restarting"

// runs counts the events the stack has been sent, by cmd.
func (h *harness) runs(cmds ...string) map[string]int {
	out := map[string]int{}
	for _, cmd := range cmds {
		out[cmd] = len(h.eventsWith(cmd))
	}
	return out
}

// TestSessionMovesNodes — a node that stops hands a held connection on:
// the client keeps its socket, hears no welcome and no JOIN, and carries
// on in its channels; nobody else sees it go or come; and the stack is
// run for none of it.
func TestSessionMovesNodes(t *testing.T) {
	h, a, b := newClusterHarness(t)
	alice := h.dialHeld(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"), "echo-message", "message-tags")
	alice.join("#lobby")
	h.written(a)
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	alice.send("PRIVMSG #lobby :before")
	alice.expect("PRIVMSG #lobby :before")
	bob.expect("PRIVMSG #lobby :before")
	before := h.runs("LOGIN", "JOIN", "QUIT")

	alice.move(a, b)

	bob.send("PRIVMSG #lobby :are you there")
	alice.expect("bob!bob@user/bob PRIVMSG #lobby :are you there", " 001 ", " JOIN ", " 353 ", "ERROR")
	alice.send("PRIVMSG #lobby :still here")
	// The same connection, so its own lines are still echoed, with their
	// tags.
	if got := alice.expect("alice!alice@user/alice PRIVMSG #lobby :still here"); !strings.HasPrefix(got, "@") {
		t.Errorf("the capabilities didn't move with the session: %q", got)
	}
	bob.expect("alice!alice@user/alice PRIVMSG #lobby :still here", " QUIT ", " JOIN ", " PART ")

	// Node a's lease runs out, and alice is still not seen to leave.
	bob.quietFor(h.cfg.leaseTTL + 500*time.Millisecond)
	if after := h.runs("LOGIN", "JOIN", "QUIT"); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("the stack was run for a move: %v, then %v", before, after)
	}

	// It is a connection like any other on its new node.
	alice.send("PART #lobby :off")
	alice.expect("alice!alice@user/alice PART #lobby :off")
	bob.expect("alice!alice@user/alice PART #lobby :off")
}

// TestMoveLosesAndDoublesNothing — lines said to a channel and in a
// conversation all through a move each reach the mover once, in order.
func TestMoveLosesAndDoublesNothing(t *testing.T) {
	h, a, b := newClusterHarness(t)
	h.setRules(allowDMs)
	alice := h.dialHeld(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	h.written(a)
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	// The conversation exists before the move, as most do.
	bob.send("PRIVMSG alice :d 0")
	alice.expect("PRIVMSG alice :d 0")

	const total = 120
	halfway := make(chan struct{})
	go func() {
		for i := 1; i <= total; i++ {
			if i == total/3 {
				close(halfway)
			}
			_ = bob.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := fmt.Fprintf(bob.conn, "PRIVMSG #lobby :c %d\r\nPRIVMSG alice :d %d\r\n", i, i); err != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	go func() { // bob hears nothing he needs, but his pipe must be read
		for {
			if _, err := bob.r.ReadString('\n'); err != nil {
				return
			}
		}
	}()

	// alice's lines are read all through the move, as a client reads them.
	lines := make(chan string, 4*total)
	go func() {
		defer close(lines)
		for {
			_ = alice.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			l, err := alice.r.ReadString('\n')
			if err != nil {
				return
			}
			lines <- strings.TrimRight(l, "\r\n")
		}
	}()

	<-halfway
	alice.move(a, b)

	next := map[string]int{"c": 1, "d": 1}
	for next["c"] <= total || next["d"] <= total {
		var l string
		var ok bool
		select {
		case l, ok = <-lines:
		case <-time.After(5 * time.Second):
		}
		if !ok {
			t.Fatalf("alice's lines stopped at channel %d, conversation %d of %d", next["c"]-1, next["d"]-1, total)
		}
		if strings.Contains(l, "ERROR") || strings.Contains(l, " 353 ") {
			t.Fatalf("alice heard %q", l)
		}
		i := strings.LastIndex(l, " :")
		if !strings.Contains(l, "PRIVMSG") || i < 0 {
			continue
		}
		var kind string
		var n int
		if _, err := fmt.Sscanf(l[i+2:], "%s %d", &kind, &n); err != nil {
			continue
		}
		if n != next[kind] {
			t.Fatalf("alice heard %q %d where %d was next: %q", kind, n, next[kind], l)
		}
		next[kind]++
	}
}

// TestMoveKeepsHalfALine — what the client had sent of a line when its
// connection was parked is the start of what the next node reads.
func TestMoveKeepsHalfALine(t *testing.T) {
	h, a, b := newClusterHarness(t)
	alice := h.dialHeld(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	h.written(a)
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")

	if _, err := alice.conn.Write([]byte("PRIVMSG #lobby :hel")); err != nil {
		t.Fatal(err)
	}
	alice.move(a, b)
	alice.send("lo there")
	bob.expect("alice!alice@user/alice PRIVMSG #lobby :hello there")
}

// TestMoveHearsWhatBeganMeanwhile — a conversation someone begins while
// the connection is between nodes, a topic set, and someone joining: the
// mover hears each once it is back, and is told nothing of what did not
// change.
func TestMoveHearsWhatBeganMeanwhile(t *testing.T) {
	h, a, b := newClusterHarness(t)
	h.setRules(allowDMs)
	alice := h.dialHeld(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	alice.join("#quiet")
	h.written(a)
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	carol := h.dialTo(b, "carol")
	carol.signIn("carol", h.token("c", "chat-app"))

	h.drain(a)
	alice.wasReleased()
	// alice is on no node now.
	carol.send("PRIVMSG alice :psst")
	bob.send("PRIVMSG #lobby :while you were out")
	carol.join("#lobby")
	bob.expect("carol!carol@user/carol JOIN #lobby")
	alice.resumeOn(b)

	// Everything up to the answer to alice's own next line, which the
	// node reads only once the session is back: so what is absent from it
	// is known to be.
	alice.send("PING back")
	var got []string
	for {
		l := alice.line()
		if strings.Contains(l, "PONG") {
			break
		}
		got = append(got, l)
	}
	all := strings.Join(got, "\n")
	for _, want := range []string{
		"carol!carol@user/carol PRIVMSG alice :psst",
		"bob!bob@user/bob PRIVMSG #lobby :while you were out",
		"353 alice = #lobby :alice bob carol",
		"366 alice #lobby",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("alice didn't hear %q in:\n%s", want, all)
		}
	}
	for _, none := range []string{"#quiet", " 001 ", "JOIN", "ERROR", "TOPIC"} {
		if strings.Contains(all, none) {
			t.Errorf("alice heard %q in:\n%s", none, all)
		}
	}
}

// TestEveryoneMoves — everyone on a node that stops is handed on, one
// after another: none is told of the others going, or sent the names
// again, and they hear each other afterwards.
func TestEveryoneMoves(t *testing.T) {
	h, a, b := newClusterHarness(t)
	alice := h.dialHeld(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	carol := h.dialHeld(a, "carol")
	carol.signIn("carol", h.token("c", "chat-app"))
	carol.join("#lobby")
	alice.expect("carol!carol@user/carol JOIN #lobby")
	h.written(a)
	// Node b serves the network already, so it knows who is on node a.
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))

	h.drain(a)
	alice.wasReleased()
	carol.wasReleased()
	alice.resumeOn(b)
	carol.resumeOn(b)

	alice.send("PRIVMSG #lobby :made it")
	carol.expect("alice!alice@user/alice PRIVMSG #lobby :made it", " 353 ", " JOIN ", " QUIT ", " PART ", "ERROR")
	carol.send("PRIVMSG #lobby :me too")
	alice.expect("carol!carol@user/carol PRIVMSG #lobby :me too", " 353 ", " JOIN ", " QUIT ", " PART ", "ERROR")
	alice.quietFor(h.cfg.leaseTTL + 500*time.Millisecond)
}

// TestMoveRoomMember — a room's member is put back as a member; one
// removed from the room while between nodes is not put back at all, and
// signs in again to be told.
func TestMoveRoomMember(t *testing.T) {
	h, a, b := newClusterHarness(t)
	h.setRules(roomRules)
	alice := h.dialTo(b, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	room := alice.makeRoom("#club", "private")
	alice.join(room)
	bob := h.dialHeld(a, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	carol := h.dialHeld(a, "carol")
	carol.signIn("carol", h.token("c", "chat-app"))
	for _, c := range []*held{bob, carol} {
		alice.send("INVITE " + c.name + " " + room)
		alice.expect(" 341 alice " + c.name)
		c.join(room)
		alice.expect(c.name + "!" + c.name + "@user/" + c.name + " JOIN " + room)
	}
	bob.expect("carol!carol@user/carol JOIN " + room)
	h.written(a)

	h.drain(a)
	bob.wasReleased()
	carol.wasReleased()
	alice.send("KICK " + room + " carol :enough")
	alice.expect("KICK " + room + " carol :enough")
	alice.send("PRIVMSG " + room + " :members only")

	bob.resumeOn(b)
	bob.expect("alice!alice@user/alice KICK "+room+" carol :enough", "ERROR")
	bob.expect("alice!alice@user/alice PRIVMSG "+room+" :members only", "ERROR")
	carol.resumeOn(b)
	carol.expect(restarting, "members only")
	carol.closed()
}

// TestResumeTickets — a ticket is good once, briefly, for the tenant it
// was made for, and only if this node can read it; a connection that
// claims any other is ended as a node stopping ends one.
func TestResumeTickets(t *testing.T) {
	h, a, b := newClusterHarness(t)
	alice := h.dialHeld(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	h.written(a)
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	alice.move(a, b)
	bob.send("PRIVMSG #lobby :hello")
	alice.expect("PRIVMSG #lobby :hello")

	// Spent: the token carried one session on, and carries no other.
	alice.mu.Lock()
	spent := string(alice.token)
	alice.mu.Unlock()
	again := h.dialResumed(b, "again", spent)
	again.expect(restarting)
	again.closed()

	put := func(tenant string, tk resumeTicket) string {
		token, hash, err := newLinkToken()
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(tk)
		if err := b.kv.Set(context.Background(), tenant, clusterNS, resumeKey(hash), raw, time.Minute); err != nil {
			t.Fatal(err)
		}
		return token
	}
	good := func() resumeTicket {
		return resumeTicket{V: resumeV, ID: "conn-x", Account: "dave", Exp: time.Now().Add(time.Minute).Unix()}
	}
	old, newer, nobody := good(), good(), good()
	old.Exp = time.Now().Add(-time.Second).Unix()
	newer.V = resumeV + 1
	nobody.Account = ""
	for name, token := range map[string]string{
		"expired":             put("t1", old),
		"a later version":     put("t1", newer),
		"no account":          put("t1", nobody),
		"another tenant's":    put("t2", good()),
		"never made":          "abcdefghijklmnopqrstuvwxyz",
		"not a token":         "../../etc/passwd",
		"an empty one":        "",
		"a connection's here": put("t1", resumeTicket{V: resumeV, ID: aliceID(b), Account: "alice", Exp: time.Now().Add(time.Minute).Unix()}),
	} {
		c := h.dialResumed(b, "claim", token)
		if l := c.line(); l != restarting {
			t.Errorf("%s: got %q", name, l)
		}
		c.closed()
	}
	// None of them signed anyone in: nothing was run, and alice is as she
	// was.
	if n := len(h.eventsWith("QUIT")); n != 0 {
		t.Errorf("%d QUIT runs for sessions that never were", n)
	}
	// A good ticket for nobody's session is a session: the last check
	// that the cases above were refused for their reasons, not for this
	// one's shape.
	dave := h.dialResumed(b, "dave", put("t1", good()))
	dave.send("JOIN #lobby")
	dave.expect("dave!dave@user/dave JOIN #lobby", "ERROR")
	bob.expect("dave!dave@user/dave JOIN #lobby")
}

// aliceID is the id of alice's connection on a node.
func aliceID(s *server) string {
	n := s.network("t1")
	n.mu.Lock()
	defer n.mu.Unlock()
	for id, d := range n.local {
		if d.Account == "alice" {
			return id
		}
	}
	return ""
}

// TestCannotBeHandedOn — a connection that can't be released is ended as
// a node stopping always ended one: not signed in yet, or its session
// can't be kept.
func TestCannotBeHandedOn(t *testing.T) {
	h := newHarness(t, clusterSettings)
	h.env.KVShared, h.env.NotebookShared = true, true
	h.hub = newHub()
	a, kvA := h.addCuttableNode("node-a")
	h.addNode("node-b")

	early := h.dialHeld(a, "early")
	early.send("NICK early")
	alice := h.dialHeld(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	h.written(a)

	kvA.cut.Store(true)
	h.drain(a)
	early.expect(restarting)
	early.closed()
	alice.expect(restarting)
	alice.closed()
	for _, c := range []*held{early, alice} {
		select {
		case <-c.ended:
		case <-time.After(3 * time.Second):
			t.Errorf("%s: the node never ended the connection", c.name)
		}
	}
	// The stack hears the one that was signed in leave, as it does today.
	if n := len(h.eventsWith("QUIT")); n != 1 {
		t.Errorf("%d QUIT runs, want alice's", n)
	}
}

// TestReleaseNotesConversationsExactly — from the moment a release notes
// where a conversation stood, the connection hears no more of it here, and
// none at all of one that begins after: the seq noted is the first the
// next node reads back, so nothing is heard twice.
func TestReleaseNotesConversationsExactly(t *testing.T) {
	h, a, b := newClusterHarness(t)
	h.setRules(allowDMs)
	alice := h.dialTo(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	carol := h.dialTo(b, "carol")
	carol.signIn("carol", h.token("c", "chat-app"))
	bob.send("PRIVMSG alice :one")
	alice.expect("bob!bob@user/bob PRIVMSG alice :one")

	var c *client
	a.mu.Lock()
	for cl := range a.clients {
		c = cl
	}
	a.mu.Unlock()
	// A release's first step, on its own.
	var tk resumeTicket
	c.detachDMs(&tk)
	if len(tk.DMs) != 1 || tk.DMs[0].Name != convoID("alice", "bob") || tk.DMs[0].Next != 2 || !tk.DMsAll {
		t.Fatalf("the ticket's conversations: %+v", tk)
	}

	// Node a still holds the connection, and takes both of these in.
	bob.send("PRIVMSG alice :two")
	carol.send("PRIVMSG alice :hello from someone new")
	n := a.network("t1")
	taken := func(x, y string, next int64) bool {
		n.mu.Lock()
		cv := n.convos[convoID(x, y)]
		n.mu.Unlock()
		if cv == nil {
			return false
		}
		cv.mu.Lock()
		defer cv.mu.Unlock()
		return cv.next >= next
	}
	for i := 0; !taken("alice", "bob", 3) || !taken("alice", "carol", 2); i++ {
		if i > 400 {
			t.Fatal("node a never took the messages in")
		}
		time.Sleep(5 * time.Millisecond)
	}
	alice.quiet()
}

// TestSpeakingAsTheNodeStops — a line the stack can no longer be asked
// about, because its node began to stop, goes on with the session: the
// next node answers it, once, with what the client sent behind it.
func TestSpeakingAsTheNodeStops(t *testing.T) {
	h, a, b := newClusterHarness(t)
	alice := h.dialHeld(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	h.written(a)
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")

	// The head refuses one run, as it refuses every run once its node is
	// stopping.
	var refused atomic.Bool
	h.setRules(func(facts map[string]any) (map[string]any, error) {
		if facts["cmd"] == "PRIVMSG" && refused.CompareAndSwap(false, true) {
			return nil, tcp.ErrStopping
		}
		return allowLogins(facts)
	})
	// Both lines in one write, so the second is read behind the first.
	alice.send("PRIVMSG #lobby :one\r\nPRIVMSG #lobby :two")
	alice.wasReleased()
	alice.resumeOn(b)
	bob.expect("alice!alice@user/alice PRIVMSG #lobby :one")
	bob.expect("alice!alice@user/alice PRIVMSG #lobby :two")
	alice.send("PRIVMSG #lobby :three")
	bob.expect("alice!alice@user/alice PRIVMSG #lobby :three", ":one", ":two")
}
