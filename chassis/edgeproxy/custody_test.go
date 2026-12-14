package edgeproxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pires/go-proxyproto"
)

// pair is a connected loopback pair: the chassis's end, and the edge's.
func pair(t *testing.T) (chassis, edge net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		got <- c
	}()
	edge, err = net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	chassis = <-got
	t.Cleanup(func() { _ = chassis.Close(); _ = edge.Close() })
	_ = edge.SetDeadline(time.Now().Add(5 * time.Second))
	return chassis, edge
}

func wantFrame(t *testing.T, r io.Reader, typ byte) []byte {
	t.Helper()
	got, payload, err := ReadFrame(r)
	if err != nil {
		t.Fatalf("reading a frame: %v", err)
	}
	if got != typ {
		t.Fatalf("frame type %d (%q), want %d", got, payload, typ)
	}
	return payload
}

// TestCustodyStream — the client's bytes ride in frames both ways; a park
// is asked for once, and answered after everything already sent; and a
// release carries the state and what was left unread.
func TestCustodyStream(t *testing.T) {
	conn, edge := pair(t)
	c := NewCustody(conn)
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	if err := WriteFrame(edge, FrameData, []byte("hello ")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(edge, FrameData, []byte("there\n")); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || line != "hello there\n" {
		t.Fatalf("read %q, %v", line, err)
	}
	if err := c.Accepted(); err != nil {
		t.Fatal(err)
	}
	wantFrame(t, edge, FrameAccepted)
	if _, err := c.Write([]byte("hi\n")); err != nil {
		t.Fatal(err)
	}
	if got := wantFrame(t, edge, FrameData); string(got) != "hi\n" {
		t.Fatalf("data %q", got)
	}

	// A big write is several frames, and all of it.
	big := bytes.Repeat([]byte("x"), 100<<10)
	go func() { _, _ = c.Write(big) }()
	var got []byte
	for len(got) < len(big) {
		p := wantFrame(t, edge, FrameData)
		if len(p) > dataChunk {
			t.Fatalf("a frame of %d bytes", len(p))
		}
		got = append(got, p...)
	}
	if !bytes.Equal(got, big) {
		t.Fatal("a big write didn't arrive whole")
	}

	if err := c.Release([]byte("s"), nil); err == nil {
		t.Fatal("released before the input was parked")
	}
	if err := c.Park(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Park(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantFrame(t, edge, FramePark)
	_ = WriteFrame(edge, FrameData, []byte("half a li"))
	_ = WriteFrame(edge, FrameParked, nil)
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	if err != nil || string(buf[:n]) != "half a li" {
		t.Fatalf("read %q, %v", buf[:n], err)
	}
	for range 2 { // and it stays parked
		if _, err := c.Read(buf); !errors.Is(err, ErrParked) {
			t.Fatalf("read after the park: %v", err)
		}
	}
	if err := c.Release([]byte("state-1"), []byte("half a li")); err != nil {
		t.Fatal(err)
	}
	// One PARK only, then the release.
	state, unread, err := ParseRelease(wantFrame(t, edge, FrameRelease))
	if err != nil || string(state) != "state-1" || string(unread) != "half a li" {
		t.Fatalf("release %q %q %v", state, unread, err)
	}
	if !c.Released() {
		t.Fatal("not released")
	}
	if _, err := c.Write([]byte("late")); err == nil {
		t.Fatal("wrote after the release")
	}
	if err := c.Release(bytes.Repeat([]byte("s"), MaxState+1), nil); err == nil {
		t.Fatal("released more state than a connection carries")
	}
}

// TestCustodyReadSurvivesADeadline — a read deadline that passes partway
// through a frame's header loses nothing: the handler's own timeouts (a
// keepalive) fall where they fall.
func TestCustodyReadSurvivesADeadline(t *testing.T) {
	conn, edge := pair(t)
	c := NewCustody(conn)
	if _, err := edge.Write([]byte{FrameData, 0}); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	buf := make([]byte, 16)
	var ne net.Error
	if _, err := c.Read(buf); !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("read: %v, want a timeout", err)
	}
	if _, err := edge.Write([]byte{0, 3, 'a', 'b', 'c'}); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := io.ReadFull(c, buf[:3])
	if err != nil || string(buf[:n]) != "abc" {
		t.Fatalf("read %q, %v", buf[:n], err)
	}
}

// TestCustodyRefusesOtherFrames — a frame the stream doesn't have, or one
// too large, ends it.
func TestCustodyRefusesOtherFrames(t *testing.T) {
	for name, b := range map[string][]byte{
		"an unknown type":      {9, 0, 0, 0},
		"a park from the edge": {FramePark, 0, 0, 0},
		"a parked with a body": {FrameParked, 0, 0, 1, 'x'},
		"too large":            {FrameData, 0x20, 0, 0},
		"a line, not a frame":  []byte("503 draining\n"),
	} {
		conn, edge := pair(t)
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := edge.Write(b); err != nil {
			t.Fatal(err)
		}
		if _, err := NewCustody(conn).Read(make([]byte, 16)); !errors.Is(err, errFrame) {
			t.Errorf("%s: read: %v", name, err)
		}
	}
}

// TestCustodyTLV — the edge asks in its PROXY header, with the state a
// handler released; a version this chassis doesn't know is refused, since
// the frames behind it may be ones it doesn't know either.
func TestCustodyTLV(t *testing.T) {
	trusted := nets(t, "127.0.0.0/8")
	read := func(tlv proxyproto.TLV) (Facts, error) {
		addr, accepted := listen(t, trusted, 0)
		c := dial(t, addr)
		h := edgeHeader(t, "chat.example", "irc", "TLS 1.3")
		tlvs, _ := h.TLVs()
		if err := h.SetTLVs(append(tlvs, tlv)); err != nil {
			t.Fatal(err)
		}
		if _, err := h.WriteTo(c); err != nil {
			t.Fatal(err)
		}
		return Read(next(t, accepted))
	}
	fresh, _ := CustodyTLV(nil)
	if f, err := read(fresh); err != nil || !f.Custody || f.Resumed != "" || f.Authority != "chat.example" {
		t.Errorf("a new connection: %+v, %v", f, err)
	}
	carried, _ := CustodyTLV([]byte("ticket-1"))
	if f, err := read(carried); err != nil || !f.Custody || f.Resumed != "ticket-1" {
		t.Errorf("a connection carried on: %+v, %v", f, err)
	}
	for name, v := range map[string][]byte{"empty": nil, "a later version": {CustodyVersion + 1}} {
		if f, err := read(proxyproto.TLV{Type: PP2TypeCustody, Value: v}); err == nil {
			t.Errorf("%s: read as %+v", name, f)
		}
	}
	if _, err := CustodyTLV(bytes.Repeat([]byte("s"), MaxState+1)); err == nil {
		t.Error("a TLV with more state than a connection carries")
	}
	// Without the TLV nothing changes.
	addr, accepted := listen(t, trusted, 0)
	c := dial(t, addr)
	if _, err := edgeHeader(t, "chat.example", "", "").WriteTo(c); err != nil {
		t.Fatal(err)
	}
	if f, err := Read(next(t, accepted)); err != nil || f.Custody {
		t.Errorf("no TLV: %+v, %v", f, err)
	}
}

// node is a chassis node as a Holder sees one, speaking a protocol with a
// session to carry: it numbers the lines it is sent, and the number is
// what a connection released from it takes to the next.
type node struct {
	t    *testing.T
	addr string

	// say, if set, is written raw as a connection arrives, and the
	// connection closed: a node that refuses at its door.
	say atomic.Pointer[string]

	mu       sync.Mutex
	conns    map[*Custody]struct{}
	stopping bool
	served   atomic.Int32
}

func newNode(t *testing.T) *node {
	t.Helper()
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := Wrap(raw, nets(t, "127.0.0.0/8"), 0)
	n := &node{t: t, addr: raw.Addr().String(), conns: map[*Custody]struct{}{}}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go n.serve(conn)
		}
	}()
	return n
}

func (n *node) serve(conn net.Conn) {
	defer conn.Close()
	if s := n.say.Load(); s != nil {
		_, _ = io.WriteString(conn, *s)
		return
	}
	f, err := Read(conn)
	if err != nil || !f.Custody {
		return
	}
	count, _ := strconv.Atoi(f.Resumed)
	c := NewCustody(conn)
	n.mu.Lock()
	stopping := n.stopping
	n.conns[c] = struct{}{}
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		delete(n.conns, c)
		n.mu.Unlock()
	}()
	if stopping {
		return
	}
	if err := c.Accepted(); err != nil {
		return
	}
	n.served.Add(1)
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if errors.Is(err, ErrParked) {
			_ = c.Release([]byte(strconv.Itoa(count)), []byte(line))
			return
		}
		if err != nil {
			return
		}
		count++
		if _, err := fmt.Fprintf(c, "%d %s", count, line); err != nil {
			return
		}
	}
}

// stop is a node stopping: it takes no more connections, and hands on
// those it has.
func (n *node) stop() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.stopping = true
	for c := range n.conns {
		_ = c.Park(context.Background())
	}
}

// drop is a node dying: its connections end, released by nobody.
func (n *node) drop() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.stopping = true
	for c := range n.conns {
		_ = c.Close()
	}
}

// edge is a Holder over nodes tried in turn, starting from the one at.
type edge struct {
	t     *testing.T
	nodes []*node
	at    atomic.Int32
	moved atomic.Int32
}

func (e *edge) dial(ctx context.Context, state []byte) (net.Conn, error) {
	n := e.nodes[int(e.at.Add(1)-1)%len(e.nodes)]
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", n.addr)
	if err != nil {
		return nil, err
	}
	h := proxyproto.HeaderProxyFromAddrs(2,
		&net.TCPAddr{IP: net.ParseIP("176.151.108.50"), Port: 51000},
		&net.TCPAddr{IP: net.ParseIP("203.0.113.7"), Port: 6697})
	tlv, err := CustodyTLV(state)
	if err == nil {
		err = h.SetTLVs([]proxyproto.TLV{tlv})
	}
	if err == nil {
		_, err = h.WriteTo(conn)
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// hold starts a Holder for one client, and returns the client's end and
// how the Holder ended.
func (e *edge) hold(wait time.Duration) (client net.Conn, done <-chan error) {
	e.t.Helper()
	near, far := net.Pipe()
	e.t.Cleanup(func() { _ = near.Close() })
	h := &Holder{Dial: e.dial, Wait: wait, Retry: 10 * time.Millisecond, Moved: func(time.Duration) { e.moved.Add(1) }}
	ch := make(chan error, 1)
	go func() { ch <- h.Serve(context.Background(), far) }()
	return near, ch
}

// TestHolderMovesAConnection — lines sent all through a node stopping,
// in pieces that end anywhere, are each answered once and in order, by
// whichever node holds the connection, and the count goes on.
func TestHolderMovesAConnection(t *testing.T) {
	a, b, c := newNode(t), newNode(t), newNode(t)
	e := &edge{t: t, nodes: []*node{a, b, c}}
	client, done := e.hold(5 * time.Second)

	const total = 400
	var sent strings.Builder
	for i := 1; i <= total; i++ {
		fmt.Fprintf(&sent, "line %d\n", i)
	}
	go func() {
		all := sent.String()
		for i := 0; len(all) > 0; i++ {
			n := min(len(all), 1+(i*7)%23)
			if _, err := client.Write([]byte(all[:n])); err != nil {
				return
			}
			all = all[n:]
			time.Sleep(20 * time.Microsecond) // so that answers are read as lines are sent
		}
	}()
	// Each node is stopped by what the client has heard, not by what it
	// has sent: the second only once the first move is done, or it would
	// be stopping a node the connection has yet to reach.
	moved := func(n int32) {
		t.Helper()
		for i := 0; e.moved.Load() < n; i++ {
			if i > 1000 {
				t.Fatalf("moved %d times, want %d", e.moved.Load(), n)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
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
		switch i {
		case total / 4:
			a.stop()
		case total / 2:
			moved(1)
			b.stop()
		}
	}
	moved(2)
	if a.served.Load() != 1 || b.served.Load() != 1 || c.served.Load() != 1 || e.moved.Load() != 2 {
		t.Errorf("served a=%d b=%d c=%d, moved %d", a.served.Load(), b.served.Load(), c.served.Load(), e.moved.Load())
	}
	_ = client.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("the holder ended with %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("the holder outlived its client")
	}
}

// TestHolderSkipsANodeThatRefuses — a node that turns a released
// connection away at its door, in words of its own or none, is passed
// over, and the client hears none of it.
func TestHolderSkipsANodeThatRefuses(t *testing.T) {
	a, full, shut, b := newNode(t), newNode(t), newNode(t), newNode(t)
	refusal := "503 too many connections\n"
	full.say.Store(&refusal)
	shut.stop()
	e := &edge{t: t, nodes: []*node{a, full, shut, b}}
	client, _ := e.hold(5 * time.Second)
	r := bufio.NewReader(client)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))

	fmt.Fprint(client, "one\n")
	if line, _ := r.ReadString('\n'); line != "1 one\n" {
		t.Fatalf("got %q", line)
	}
	a.stop()
	for i := 0; e.moved.Load() == 0; i++ {
		if i > 400 {
			t.Fatal("the connection never moved")
		}
		time.Sleep(5 * time.Millisecond)
	}
	fmt.Fprint(client, "two\n")
	if line, err := r.ReadString('\n'); line != "2 two\n" {
		t.Fatalf("got %q, %v", line, err)
	}
	if b.served.Load() != 1 || full.served.Load() != 0 || shut.served.Load() != 0 {
		t.Errorf("served b=%d full=%d shut=%d", b.served.Load(), full.served.Load(), shut.served.Load())
	}
}

// TestHolderGivesUp — a released connection no node takes is closed once
// the wait is over; and one a node drops without releasing is closed at
// once, as any connection whose server went away.
func TestHolderGivesUp(t *testing.T) {
	a, shut := newNode(t), newNode(t)
	shut.stop()
	e := &edge{t: t, nodes: []*node{a, shut}}
	client, done := e.hold(300 * time.Millisecond)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(client)
	fmt.Fprint(client, "one\n")
	if line, _ := r.ReadString('\n'); line != "1 one\n" {
		t.Fatalf("got %q", line)
	}
	e.at.Store(1) // every node tried from here is the one that is shut
	e.nodes = []*node{shut, shut}
	began := time.Now()
	a.stop()
	if _, err := r.ReadString('\n'); err == nil {
		t.Fatal("the client was told something")
	}
	if err := <-done; !errors.Is(err, ErrNoNode) {
		t.Errorf("the holder ended with %v", err)
	}
	if d := time.Since(began); d < 250*time.Millisecond || d > 3*time.Second {
		t.Errorf("gave up after %v", d)
	}

	lone := newNode(t)
	e2 := &edge{t: t, nodes: []*node{lone}}
	client2, done2 := e2.hold(5 * time.Second)
	_ = client2.SetDeadline(time.Now().Add(5 * time.Second))
	r2 := bufio.NewReader(client2)
	fmt.Fprint(client2, "one\n")
	if line, _ := r2.ReadString('\n'); line != "1 one\n" {
		t.Fatalf("got %q", line)
	}
	lone.drop()
	if _, err := r2.ReadString('\n'); err == nil {
		t.Fatal("the client was told something")
	}
	if err := <-done2; err != nil {
		t.Errorf("the holder ended with %v", err)
	}
	if lone.served.Load() != 1 {
		t.Errorf("a dropped connection was taken to a node again: served %d", lone.served.Load())
	}
}
