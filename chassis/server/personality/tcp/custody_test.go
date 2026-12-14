package tcp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pires/go-proxyproto"
	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/edgeproxy"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/ready"
)

// --- An edge that keeps the client's socket (edgeproxy/custody.go): the
// head carries the client's bytes in frames, and gives a handler the
// means to park and release the connection. ---

// keeper is a handler with a session to carry: it numbers the lines it is
// sent, and hands a connection on with the number it reached. Drain parks
// its connections, as a node stopping does.
type keeper struct {
	mu    sync.Mutex
	conns map[string]RoutedConn
	ended sync.WaitGroup
	seen  chan RoutedConn // each connection as it arrives

	// away, while set, turns connections away before they are taken
	// (Admitter), and asked counts the times it was asked.
	away  atomic.Bool
	asked atomic.Int32
}

func (k *keeper) Admit(rc RoutedConn) error {
	k.asked.Add(1)
	if k.away.Load() {
		return errors.New("not here, not now")
	}
	return nil
}

func (k *keeper) ServeConn(ctx context.Context, rc RoutedConn) error {
	k.mu.Lock()
	k.conns[rc.RID] = rc
	k.ended.Add(1)
	k.mu.Unlock()
	defer func() {
		k.mu.Lock()
		delete(k.conns, rc.RID)
		k.mu.Unlock()
		k.ended.Done()
	}()
	select {
	case k.seen <- rc:
	default:
	}
	count, _ := strconv.Atoi(string(rc.Resumed))
	r := bufio.NewReader(rc.Conn)
	for {
		line, err := r.ReadString('\n')
		if errors.Is(err, ErrParked) {
			return rc.Release([]byte(strconv.Itoa(count)), []byte(line))
		}
		if err != nil {
			return nil
		}
		count++
		if _, err := fmt.Fprintf(rc.Conn, "%d %s", count, line); err != nil {
			return err
		}
	}
}

func (k *keeper) Drain(ctx context.Context) error {
	k.mu.Lock()
	for _, rc := range k.conns {
		if rc.Park == nil {
			_ = rc.Conn.Close()
			continue
		}
		_ = rc.Park(ctx)
	}
	k.mu.Unlock()
	k.ended.Wait()
	return nil
}

// keepers are the handlers built for the "keeper" name, newest last: each
// head builds its own.
var keepers struct {
	sync.Mutex
	all []*keeper
}

func init() {
	RegisterHandler("keeper", func(*processor.Unit, Env) (Handler, error) {
		k := &keeper{conns: map[string]RoutedConn{}, seen: make(chan RoutedConn, 16)}
		keepers.Lock()
		keepers.all = append(keepers.all, k)
		keepers.Unlock()
		return k, nil
	})
}

func lastKeeper() *keeper {
	keepers.Lock()
	defer keepers.Unlock()
	return keepers.all[len(keepers.all)-1]
}

func keeperListener(c *config.Config) {
	c.TCPListenAddrs = []string{"edge=127.0.0.1:0;proxy=127.0.0.0/8;handler=keeper"}
	c.TCPHandshakeTimeout = "300ms"
}

func inKeeper(p event.Payload) event.DispatchResult {
	return event.DispatchResult{Payload: p, Tenant: "t1", Stack: "shop/_keeper",
		Ingress: "host:keeper.example", HostnameVerified: true}
}

// custodyHeader is the edge's header for a connection it keeps: state is
// what the last handler released, nil for a new one.
func custodyHeader(t *testing.T, state []byte) []byte {
	t.Helper()
	h := proxyproto.HeaderProxyFromAddrs(2,
		&net.TCPAddr{IP: net.ParseIP("176.151.108.50"), Port: 51000},
		&net.TCPAddr{IP: net.ParseIP("203.0.113.7"), Port: 6697})
	tlv, err := edgeproxy.CustodyTLV(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.SetTLVs([]proxyproto.TLV{
		{Type: proxyproto.PP2_TYPE_AUTHORITY, Value: []byte("keeper.example")}, tlv,
	}); err != nil {
		t.Fatal(err)
	}
	b, err := h.Format()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func frame(t *testing.T, r *bufio.Reader, typ byte) string {
	t.Helper()
	got, payload, err := edgeproxy.ReadFrame(r)
	if err != nil {
		t.Fatalf("reading a frame: %v", err)
	}
	if got != typ {
		t.Fatalf("frame type %d (%q), want %d", got, payload, typ)
	}
	return string(payload)
}

// TestCustodyCarriesTheStream — with the custody TLV, the client's bytes
// and the stack's are frames, the greeting included; the edge is told
// when the connection reaches its handler; and the stack is none the
// wiser, as with any fact of the edge's.
func TestCustodyCarriesTheStream(t *testing.T) {
	got := make(chan string, 4)
	h := newHarness(t, proxyListener("127.0.0.0/8"), nil, func(env *event.Envelope) event.DispatchResult {
		got <- env.Payload.Raw
		return greetThenUpper(env)
	})
	c, r := dial(t, h.addr)
	if _, err := c.Write(custodyHeader(t, nil)); err != nil {
		t.Fatal(err)
	}
	if err := edgeproxy.WriteFrame(c, edgeproxy.FrameData, []byte("abc\n")); err != nil {
		t.Fatal(err)
	}
	if s := frame(t, r, edgeproxy.FrameData); s != "hello\n" {
		t.Fatalf("greeting %q", s)
	}
	frame(t, r, edgeproxy.FrameAccepted)
	if s := frame(t, r, edgeproxy.FrameData); s != "ABC\n" {
		t.Fatalf("echo %q", s)
	}
	for range 2 {
		env := <-got
		if gjson.Get(env, "_txc.tcp.resumed").Exists() {
			t.Errorf("a new connection's event says it was resumed")
		}
		if v := gjson.Get(env, "_txc.client.ip").String(); v != "176.151.108.50" {
			t.Errorf("client ip %q", v)
		}
		for _, path := range []string{"_txc.tcp.custody", "_txc.tcp.edge"} {
			if gjson.Get(env, path).Exists() {
				t.Errorf("%s leaked into the envelope", path)
			}
		}
	}
	// The client's end is the end of the connection, as ever.
	_ = c.(*net.TCPConn).CloseWrite()
	expectEOF(t, r)
}

// TestCustodyRefusedBeforeAccepted — a connection the stack turns away is
// told so in a frame, and one turned away at the door in a line as any
// other is; neither is followed by FrameAccepted, which is how the edge
// knows no handler had it.
func TestCustodyRefusedBeforeAccepted(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { proxyListener("127.0.0.0/8")(c); c.TCPMaxConns = 1 }, nil,
		func(env *event.Envelope) event.DispatchResult {
			return routed(verdict("go away\n", "close"))
		})
	c, r := dial(t, h.addr)
	if _, err := c.Write(custodyHeader(t, []byte("ticket"))); err != nil {
		t.Fatal(err)
	}
	if s := frame(t, r, edgeproxy.FrameData); s != "go away\n" {
		t.Fatalf("got %q", s)
	}
	expectEOF(t, r)

	// At the door, with the node full: the one connection it may hold
	// sends no header, so the head is still waiting for it.
	hold, _ := dial(t, h.addr)
	defer hold.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		c2, r2 := dial(t, h.addr)
		_, _ = c2.Write(custodyHeader(t, []byte("ticket")))
		line, _ := r2.ReadString('\n')
		_ = c2.Close()
		if line == "503 too many connections\n" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never refused at the door; last answer %q", line)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestCustodyUnknownVersionClosed — a custody TLV of a version this node
// doesn't know is a stream it can't read: closed before any run.
func TestCustodyUnknownVersionClosed(t *testing.T) {
	var runs atomic.Int32
	h := newHarness(t, proxyListener("127.0.0.0/8"), nil, func(env *event.Envelope) event.DispatchResult {
		runs.Add(1)
		return greetThenUpper(env)
	})
	hdr := proxyproto.HeaderProxyFromAddrs(2,
		&net.TCPAddr{IP: net.ParseIP("176.151.108.50"), Port: 51000},
		&net.TCPAddr{IP: net.ParseIP("203.0.113.7"), Port: 6697})
	_ = hdr.SetTLVs([]proxyproto.TLV{{Type: edgeproxy.PP2TypeCustody, Value: []byte{edgeproxy.CustodyVersion + 1}}})
	b, _ := hdr.Format()
	c, r := dial(t, h.addr)
	if _, err := c.Write(b); err != nil {
		t.Fatal(err)
	}
	expectEOF(t, r)
	if runs.Load() != 0 {
		t.Errorf("%d runs for a connection that couldn't be read", runs.Load())
	}
}

// TestCustodyMovesAConnectionBetweenNodes — two nodes and an edge that
// keeps the client's socket: lines sent all through the first node
// stopping are each answered once, in order, and the handler's session
// (its count) goes on at the second. The second node's runs say the
// connection was resumed; the handler is given what the first released.
func TestCustodyMovesAConnectionBetweenNodes(t *testing.T) {
	connects := make(chan string, 8)
	reply := func(env *event.Envelope) event.DispatchResult {
		connects <- env.Payload.Raw
		return inKeeper(verdict("", ""))
	}
	a := newHarness(t, keeperListener, nil, reply)
	ka := lastKeeper()
	b := newHarness(t, keeperListener, nil, reply)
	kb := lastKeeper()

	var dials atomic.Int32
	holder := &edgeproxy.Holder{
		Retry: 10 * time.Millisecond,
		Dial: func(ctx context.Context, state []byte) (net.Conn, error) {
			addr := a.addr
			if dials.Add(1) > 1 {
				addr = b.addr
			}
			var d net.Dialer
			conn, err := d.DialContext(ctx, "tcp", addr.String())
			if err != nil {
				return nil, err
			}
			if _, err := conn.Write(custodyHeader(t, state)); err != nil {
				_ = conn.Close()
				return nil, err
			}
			return conn, nil
		},
	}
	client, far := net.Pipe()
	defer client.Close()
	done := make(chan error, 1)
	go func() { done <- holder.Serve(context.Background(), far) }()

	const total = 300
	var sent strings.Builder
	for i := 1; i <= total; i++ {
		fmt.Fprintf(&sent, "line %d\n", i)
	}
	// The node is stopped by what the client has heard, a quarter of the
	// way in, with lines still being sent; and the second half is sent
	// only once the next node has the connection, so the session it is
	// given is always one with lines still to come.
	stopped, moved := make(chan struct{}), make(chan struct{})
	var second RoutedConn
	go func() { second = <-kb.seen; close(moved) }()
	go func() {
		all := sent.String()
		half := strings.Index(all, fmt.Sprintf("line %d\n", total/2))
		for i := 0; len(all) > 0; i++ {
			if len(sent.String())-len(all) >= half {
				<-moved
			}
			n := min(len(all), 1+(i*5)%19)
			if _, err := client.Write([]byte(all[:n])); err != nil {
				return
			}
			all = all[n:]
			time.Sleep(20 * time.Microsecond) // so that answers are read as lines are sent
		}
	}()
	r := bufio.NewReader(client)
	_ = client.SetReadDeadline(time.Now().Add(20 * time.Second))
	for i := 1; i <= total; i++ {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("after %d lines: %v", i-1, err)
		}
		if want := fmt.Sprintf("%d line %d\n", i, i); line != want {
			t.Fatalf("got %q, want %q", line, want)
		}
		if i == total/4 {
			// The node stops, as the server stops it.
			go func() { a.cancel(); a.ctrl.Stop(); close(stopped) }()
		}
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the first node never finished stopping")
	}

	first := <-ka.seen
	<-moved
	if first.Resumed != nil || first.Park == nil || first.Release == nil {
		t.Errorf("the first handler's connection: resumed %q, park %v, release %v", first.Resumed, first.Park != nil, first.Release != nil)
	}
	if n, err := strconv.Atoi(string(second.Resumed)); err != nil || n < 1 || n >= total {
		t.Errorf("the second handler was given %q", second.Resumed)
	}
	if second.ClientIP != "176.151.108.50" || second.Host != "keeper.example" {
		t.Errorf("the second handler's connection: %+v", second)
	}
	one, two := <-connects, <-connects
	if gjson.Get(one, "_txc.tcp.resumed").Exists() {
		t.Error("the first node's connect run says the connection was resumed")
	}
	if !gjson.Get(two, "_txc.tcp.resumed").Bool() {
		t.Error("the second node's connect run doesn't say the connection was resumed")
	}
	_ = client.Close()
	if err := <-done; err != nil {
		t.Errorf("the edge's holder ended with %v", err)
	}
}

// TestHandlerTurnsAConnectionAway — a handler may turn a connection away
// after the connect run and before it is its own (Admitter): the
// connection is closed with nothing said, the edge is not told it reached
// a handler, so it may take it elsewhere, and ServeConn never sees it.
func TestHandlerTurnsAConnectionAway(t *testing.T) {
	var runs atomic.Int32
	h := newHarness(t, keeperListener, nil, func(*event.Envelope) event.DispatchResult {
		runs.Add(1)
		return inKeeper(verdict("", ""))
	})
	k := lastKeeper()
	k.away.Store(true)
	c, r := dial(t, h.addr)
	if _, err := c.Write(custodyHeader(t, []byte("ticket"))); err != nil {
		t.Fatal(err)
	}
	expectEOF(t, r)
	if runs.Load() != 1 || k.asked.Load() != 1 {
		t.Errorf("%d runs and asked %d times, want the connect run and one asking", runs.Load(), k.asked.Load())
	}
	select {
	case rc := <-k.seen:
		t.Errorf("a connection turned away was served: %+v", rc)
	default:
	}

	// The same connection, tried again once the handler will have it.
	k.away.Store(false)
	c, r = dial(t, h.addr)
	if _, err := c.Write(custodyHeader(t, []byte("ticket"))); err != nil {
		t.Fatal(err)
	}
	frame(t, r, edgeproxy.FrameAccepted)
	if rc := <-k.seen; string(rc.Resumed) != "ticket" {
		t.Errorf("the handler was given %q", rc.Resumed)
	}
	_ = edgeproxy.WriteFrame(c, edgeproxy.FrameData, []byte("one\n"))
	if s := frame(t, r, edgeproxy.FrameData); s != "1 one\n" {
		t.Errorf("got %q", s)
	}
}

// notReady is a handler that was built but can't serve (Unready).
type notReady struct{}

func (notReady) ServeConn(context.Context, RoutedConn) error { return nil }
func (notReady) Unready() string                             { return "no store on this node" }

func init() {
	RegisterHandler("notready", func(*processor.Unit, Env) (Handler, error) { return notReady{}, nil })
}

// TestUnreadyHandlerGetsNoPort — a listener whose handler can't serve on
// this node is not opened: a closed port is what tells a load balancer's
// check, and an edge that would try another node, not to send it
// connections. The node says it is not all running; its other listeners
// are as they were.
func TestUnreadyHandlerGetsNoPort(t *testing.T) {
	ready.Reset()
	t.Cleanup(ready.Reset)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	_ = l.Close()
	h := newHarness(t, func(c *config.Config) {
		c.TCPListenAddrs = []string{"chat=" + closed + ";handler=notready", "edge=127.0.0.1:0;proxy=127.0.0.0/8;handler=keeper"}
		c.TCPHandshakeTimeout = "300ms"
	}, nil, func(*event.Envelope) event.DispatchResult { return inKeeper(verdict("", "")) })

	if c, err := net.DialTimeout("tcp", closed, time.Second); err == nil {
		_ = c.Close()
		t.Errorf("the unready handler's port is open")
	}
	down := ready.State()
	if len(down) != 1 || down[0].Name != "tcp listener chat" || down[0].Why != "notready: no store on this node" {
		t.Errorf("the node reports %+v", down)
	}
	// The listener beside it serves.
	c, r := dial(t, h.addr)
	if _, err := c.Write(append(edgeHeader(t, "keeper.example"), "one\n"...)); err != nil {
		t.Fatal(err)
	}
	if line := readLineT(t, r); line != "1 one\n" {
		t.Fatalf("got %q", line)
	}
}

// TestNoCustodyNoSeam — a connection the edge doesn't keep is as it was:
// nothing to park or release, and the handler ends it itself.
func TestNoCustodyNoSeam(t *testing.T) {
	h := newHarness(t, keeperListener, nil, func(*event.Envelope) event.DispatchResult { return inKeeper(verdict("", "")) })
	k := lastKeeper()
	c, r := dial(t, h.addr)
	if _, err := c.Write(append(edgeHeader(t, "keeper.example"), "one\n"...)); err != nil {
		t.Fatal(err)
	}
	if line := readLineT(t, r); line != "1 one\n" {
		t.Fatalf("got %q", line)
	}
	if rc := <-k.seen; rc.Park != nil || rc.Release != nil || rc.Resumed != nil {
		t.Errorf("a connection nobody keeps: park %v, release %v, resumed %q", rc.Park != nil, rc.Release != nil, rc.Resumed)
	}
	h.cancel()
	h.ctrl.Stop()
	expectEOF(t, r)
}
