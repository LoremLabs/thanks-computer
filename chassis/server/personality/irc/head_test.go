package irc

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pires/go-proxyproto"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/edgeproxy"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/server/personality/tcp"
)

// The whole path a held connection takes: a client, an edge that keeps
// its socket (edgeproxy.Holder), the TCP head on each of two nodes, and
// this handler behind each. resume_test.go proves the handler against a
// stand-in for the head; this proves the three together.

// headName is the handler name the heads here are given: the nodes'
// servers, which the tests build themselves, under a name of their own
// (the real one's factory wants a node's configuration).
const headName = "irctest"

// headNodes is the servers waiting to be a head's handler, in the order
// the heads are started.
var headNodes = make(chan *server, 4)

func init() {
	tcp.RegisterHandler(headName, func(*processor.Unit, tcp.Env) (tcp.Handler, error) {
		select {
		case s := <-headNodes:
			return s, nil
		default:
			return nil, fmt.Errorf("no server waiting to be this head's handler")
		}
	})
}

// head is one node's TCP head, with srv as its handler.
type head struct {
	addr string
	stop func() // as the server stops a node: its context ends, then Stop
}

// startHead runs a TCP head whose `irctest` handler is srv, behind an
// edge on loopback. Its runs are the harness's: the connect run routes
// the connection, and every other is answered by the rules.
func (h *harness) startHead(srv *server) *head {
	h.t.Helper()
	conf := config.Config{
		Personalities:         "tcp",
		TCPListenAddrs:        []string{"edge=127.0.0.1:0;proxy=127.0.0.0/8;handler=" + headName},
		TCPConnectRespTimeout: "2s",
		TCPRespTimeout:        "2s",
		TCPHandshakeTimeout:   "1s",
		TCPDrainTimeout:       "3s",
	}
	bus := make(chan *event.Envelope, 16)
	pu := &processor.Unit{Conf: conf, Logger: zap.NewNop(), Bus: bus}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			select {
			case env := <-bus:
				env.ResultCh <- h.run(env.Payload.Raw)
			case <-ctx.Done():
				return
			}
		}
	}()
	headNodes <- srv
	ctrl := tcp.NewController(ctx, pu)
	ctrl.Start()
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			cancel()
			ctrl.Stop()
		}
	}
	h.t.Cleanup(stop)
	addrs := ctrl.Addrs()
	if len(addrs) != 1 {
		h.t.Fatalf("the head bound %d listeners", len(addrs))
	}
	return &head{addr: addrs[0].String(), stop: stop}
}

// run answers one of a head's runs as the stack would.
func (h *harness) run(raw string) event.DispatchResult {
	res := event.DispatchResult{Tenant: "t1", Stack: "chat/_" + headName,
		Ingress: "host:chat.example", HostnameVerified: true,
		Payload: event.Payload{Raw: "{}", Type: event.JSON}}
	facts, ok := gjson.Get(raw, "_txc."+headName).Value().(map[string]any)
	if !ok {
		return res // the connect run
	}
	b, _ := json.Marshal(facts)
	h.mu.Lock()
	h.events = append(h.events, string(b))
	h.mu.Unlock()
	verdict, err := h.rules.Load().(rules)(facts)
	if err != nil {
		return res
	}
	for k, v := range verdict {
		res.Payload.Raw, _ = sjson.Set(res.Payload.Raw, "_txc.irc.res."+k, v)
	}
	return res
}

// dialEdge connects a client through an edge that keeps its socket, to
// the heads in turn: the first for its first connection, the next for
// each time it is released.
func (h *harness) dialEdge(name string, heads ...*head) (*testClient, *atomic.Int32) {
	h.t.Helper()
	return h.dialEdgeVia(name, func(dial int) *head { return heads[min(dial, len(heads)-1)] })
}

// dialEdgeVia is dialEdge with the edge's upstream as a function: the
// head each of the client's dials reaches, counted from 0.
func (h *harness) dialEdgeVia(name string, upstream func(dial int) *head) (*testClient, *atomic.Int32) {
	h.t.Helper()
	var dials, moved atomic.Int32
	holder := &edgeproxy.Holder{
		Retry: 10 * time.Millisecond,
		Moved: func(time.Duration) { moved.Add(1) },
		Dial: func(ctx context.Context, state []byte) (net.Conn, error) {
			to := upstream(int(dials.Add(1)) - 1)
			var d net.Dialer
			conn, err := d.DialContext(ctx, "tcp", to.addr)
			if err != nil {
				return nil, err
			}
			hdr := proxyproto.HeaderProxyFromAddrs(2,
				&net.TCPAddr{IP: net.ParseIP("176.151.108.50"), Port: 51000},
				&net.TCPAddr{IP: net.ParseIP("203.0.113.7"), Port: 6697})
			tlv, err := edgeproxy.CustodyTLV(state)
			if err == nil {
				err = hdr.SetTLVs([]proxyproto.TLV{{Type: proxyproto.PP2_TYPE_AUTHORITY, Value: []byte("chat.example")}, tlv})
			}
			if err == nil {
				_, err = hdr.WriteTo(conn)
			}
			if err != nil {
				_ = conn.Close()
				return nil, err
			}
			return conn, nil
		},
	}
	near, far := net.Pipe()
	h.t.Cleanup(func() { _ = near.Close() })
	c := &testClient{t: h.t, name: name, conn: near, r: bufio.NewReader(near), done: make(chan error, 1)}
	go func() { c.done <- holder.Serve(context.Background(), far) }()
	return c, &moved
}

// TestHeldConnectionSurvivesItsNodeStopping — the path whole. A node is
// stopped as the server stops one, with people talking: the client the
// edge holds keeps its socket, hears everything said meanwhile once and
// in order, and is heard; nobody sees it go; and the stack is run for
// none of it.
func TestHeldConnectionSurvivesItsNodeStopping(t *testing.T) {
	h, a, b := newClusterHarness(t)
	headA, headB := h.startHead(a), h.startHead(b)
	alice, moved := h.dialEdge("alice", headA, headB)
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	h.written(a)
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	before := h.runs("LOGIN", "JOIN", "QUIT")

	// bob talks all through it.
	const total = 80
	said := make(chan struct{})
	go func() {
		defer close(said)
		for i := 1; i <= total; i++ {
			_ = bob.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := fmt.Fprintf(bob.conn, "PRIVMSG #lobby :n %d\r\n", i); err != nil {
				return
			}
			if i == total/4 {
				go headA.stop()
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	for i := 1; i <= total; i++ {
		l := alice.line()
		if strings.Contains(l, "ERROR") || strings.Contains(l, " 001 ") || strings.Contains(l, " JOIN ") || strings.Contains(l, " 353 ") {
			t.Fatalf("alice heard %q", l)
		}
		if want := fmt.Sprintf("PRIVMSG #lobby :n %d", i); !strings.HasSuffix(l, want) {
			t.Fatalf("alice heard %q where %q was next", l, want)
		}
	}
	<-said
	for i := 0; moved.Load() != 1; i++ {
		if i > 600 {
			t.Fatalf("the edge moved alice's connection %d times, want once", moved.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}

	alice.send("PRIVMSG #lobby :still here")
	// bob's own lines aren't echoed to him, so this is the first he hears.
	bob.expect("alice!alice@user/alice PRIVMSG #lobby :still here", " QUIT ", " PART ", " JOIN ")
	bob.quietFor(h.cfg.leaseTTL + 500*time.Millisecond)
	if after := h.runs("LOGIN", "JOIN", "QUIT"); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("the stack was run for a move: %v, then %v", before, after)
	}

	// And it ends as a connection ends: the client's QUIT, through the
	// edge, heard by the others.
	alice.send("QUIT :done")
	alice.expect("ERROR :Closing link: Quit")
	bob.expect("alice!alice@user/alice QUIT")
	select {
	case err := <-alice.done:
		if err != nil {
			t.Errorf("the edge's holder ended with %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("the edge kept a connection its node had ended")
	}
}

// TestHeldConnectionSpeaksAsItsNodeStops — the client is mid-sentence
// when its node's context ends, before Drain has reached it: the head
// refuses the run, and the line is answered by the next node.
func TestHeldConnectionSpeaksAsItsNodeStops(t *testing.T) {
	h, a, b := newClusterHarness(t)
	headA, headB := h.startHead(a), h.startHead(b)
	alice, moved := h.dialEdge("alice", headA, headB)
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	h.written(a)
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")

	// alice talks all through her own node stopping.
	const total = 60
	go func() {
		for i := 1; i <= total; i++ {
			_ = alice.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := fmt.Fprintf(alice.conn, "PRIVMSG #lobby :n %d\r\n", i); err != nil {
				return
			}
			if i == total/3 {
				go headA.stop()
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	for i := 1; i <= total; i++ {
		want := fmt.Sprintf("alice!alice@user/alice PRIVMSG #lobby :n %d", i)
		if l := bob.line(); !strings.HasSuffix(l, want) {
			t.Fatalf("bob heard %q where %q was next", l, want)
		}
	}
	for i := 0; moved.Load() != 1; i++ {
		if i > 600 {
			t.Fatalf("the edge moved alice's connection %d times, want once", moved.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestHeldConnectionsEvenOut — the path whole, for evening out. Everyone
// is on one node of two, behind an edge whose upstream doesn't count: it
// sends every other connection back to the node that handed it on. That
// node turns those away at the head, the edge dials again, and one round
// leaves the two nodes even, with everyone connected and nobody the
// wiser.
func TestHeldConnectionsEvenOut(t *testing.T) {
	h, nodes := newEvenHarness(t, evenSettings, 2)
	a, b := nodes[0], nodes[1]
	heads := []*head{h.startHead(a), h.startHead(b)}
	const people = 16
	var clients []*testClient
	var ears []*ear
	var moved []*atomic.Int32
	for i := range people {
		nick := fmt.Sprintf("user%02d", i)
		// Its first dial reaches node a; after that they alternate, a first.
		c, n := h.dialEdgeVia(nick, func(dial int) *head { return heads[max(dial-1, 0)%2] })
		c.signIn(nick, h.token(nick, "chat-app"))
		c.join("#lobby")
		clients, ears, moved = append(clients, c), append(ears, c.listen()), append(moved, n)
	}
	before := h.runs("LOGIN", "JOIN", "QUIT")
	for i := 0; here(a) != people/2 || here(b) != people/2; i++ {
		if i > 1000 {
			t.Fatalf("ended with %d and %d, want %d each", here(a), here(b), people/2)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(4 * h.cfg.rebalanceAfter)
	if na, nb := here(a), here(b); na != people/2 || nb != people/2 {
		t.Errorf("didn't stay even: %d and %d", na, nb)
	}
	total := 0
	for _, n := range moved {
		total += int(n.Load())
	}
	if total != people/2 {
		t.Errorf("the edge moved %d connections, want %d", total, people/2)
	}

	clients[0].send("PRIVMSG #lobby :roll call")
	for i, e := range ears[1:] {
		e.hears(t, clients[i+1].name, "user00!user00@user/user00 PRIVMSG #lobby :roll call")
	}
	for i, e := range ears {
		if bad := e.with(" QUIT ", " PART ", "ERROR", " 001 "); len(bad) > 0 {
			t.Errorf("%s heard %q", clients[i].name, bad)
		}
	}
	if after := h.runs("LOGIN", "JOIN", "QUIT"); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("the stack was run for evening out: %v, then %v", before, after)
	}
}
