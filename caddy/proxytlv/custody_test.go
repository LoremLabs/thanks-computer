package proxytlv

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/mholt/caddy-l4/layer4"
	"github.com/pires/go-proxyproto"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/caddy/proxytlv/internal/edgeproxy"
)

// TestWireIsTheChassisOwn — internal/edgeproxy is the chassis's own
// custody.go and holder.go, copied: importing them would bring the whole
// chassis module, and its newer Go and libraries, into every Caddy built
// with this one. The copies must not drift, so they are compared, where
// the chassis's source is at hand (this repository; not a module cache).
func TestWireIsTheChassisOwn(t *testing.T) {
	for _, name := range []string{"custody.go", "holder.go"} {
		theirs, err := os.ReadFile("../../chassis/edgeproxy/" + name)
		if errors.Is(err, os.ErrNotExist) {
			t.Skip("the chassis's source isn't here to compare with")
		}
		if err != nil {
			t.Fatal(err)
		}
		ours, err := os.ReadFile("internal/edgeproxy/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(ours, theirs) {
			t.Errorf("internal/edgeproxy/%s differs from chassis/edgeproxy/%s: copy it again (cp chassis/edgeproxy/{custody,holder}.go caddy/proxytlv/internal/edgeproxy/)", name, name)
		}
	}
}

// upstream is the address proxy_custody dials: nodes behind one name, as
// a load balancer's. Each connection goes to whichever node is serving;
// a node numbers the lines it is sent, and one that stops hands its
// connections on with the number each reached.
type upstream struct {
	t    *testing.T
	addr string

	mu      sync.Mutex
	conns   map[*edgeproxy.Custody]struct{}
	node    int  // which node is serving
	down    bool // none is: connections are closed as they arrive
	served  []int
	headers []*proxyproto.Header
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := &proxyproto.Listener{Listener: raw}
	t.Cleanup(func() { _ = ln.Close() })
	u := &upstream{t: t, addr: raw.Addr().String(), conns: map[*edgeproxy.Custody]struct{}{}}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go u.serve(conn)
		}
	}()
	return u
}

func (u *upstream) serve(conn net.Conn) {
	defer conn.Close()
	hdr := conn.(*proxyproto.Conn).ProxyHeader()
	if hdr == nil {
		return
	}
	var state []byte
	keeps := false
	tlvs, _ := hdr.TLVs()
	for _, tlv := range tlvs {
		if tlv.Type == edgeproxy.PP2TypeCustody && len(tlv.Value) > 0 && tlv.Value[0] == edgeproxy.CustodyVersion {
			keeps, state = true, tlv.Value[1:]
		}
	}
	u.mu.Lock()
	down, node := u.down, u.node
	c := edgeproxy.NewCustody(conn)
	if keeps && !down {
		u.conns[c] = struct{}{}
		u.served = append(u.served, node)
		u.headers = append(u.headers, hdr)
	}
	u.mu.Unlock()
	if !keeps || down {
		return
	}
	defer func() {
		u.mu.Lock()
		delete(u.conns, c)
		u.mu.Unlock()
	}()
	if err := c.Accepted(); err != nil {
		return
	}
	count, _ := strconv.Atoi(string(state))
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if errors.Is(err, edgeproxy.ErrParked) {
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

// replace is the serving node stopping, and another taking its place.
func (u *upstream) replace() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.node++
	for c := range u.conns {
		_ = c.Park(context.Background())
	}
}

// stop is the serving node stopping with none to take its place.
func (u *upstream) stop() {
	u.mu.Lock()
	u.down = true
	u.mu.Unlock()
	u.replace()
}

// held is one client's connection as Caddy hands it to the handler, with
// what `proxy_protocol` and `tls` left on it, and prefetched bytes a
// matcher had read.
func heldConn(t *testing.T, prefetched string) (near net.Conn, cx *layer4.Connection) {
	t.Helper()
	near, far := net.Pipe()
	t.Cleanup(func() { _ = near.Close(); _ = far.Close() })
	cx = layer4.WrapConnection(far, []byte(prefetched), zap.NewNop())
	cx.SetVar("l4.proxy_protocol.conn", addrConn{Conn: far, remote: client, local: dialed})
	cx.SetVar("tls_connection_states", []*tls.ConnectionState{ircState()})
	_ = near.SetDeadline(time.Now().Add(10 * time.Second))
	return near, cx
}

func provisioned(t *testing.T, h *Custody) *Custody {
	t.Helper()
	ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
	t.Cleanup(cancel)
	if err := h.Provision(ctx); err != nil {
		t.Fatal(err)
	}
	return h
}

// TestCustodyKeepsTheClientThroughANodeStopping — lines sent all through
// the upstream's node being replaced, twice, are each answered once and
// in order, the count carried from node to node; and each node is told
// what the edge saw of the client, as proxy_tlv tells it.
func TestCustodyKeepsTheClientThroughANodeStopping(t *testing.T) {
	u := newUpstream(t)
	h := provisioned(t, &Custody{Upstream: u.addr})
	conn, cx := heldConn(t, "line 1\nli")
	done := make(chan error, 1)
	go func() { done <- h.Handle(cx, nil) }()

	const total = 300
	var rest strings.Builder
	rest.WriteString("ne 2\n") // the end of what the matcher had read
	for i := 3; i <= total; i++ {
		fmt.Fprintf(&rest, "line %d\n", i)
	}
	go func() {
		all := rest.String()
		for i := 0; len(all) > 0; i++ {
			n := min(len(all), 1+(i*7)%17)
			if _, err := conn.Write([]byte(all[:n])); err != nil {
				return
			}
			all = all[n:]
			time.Sleep(20 * time.Microsecond) // so that answers are read as lines are sent
		}
	}()
	// A node is replaced by what the client has heard, and the second
	// only once the first move is done.
	nodes := func(n int) {
		t.Helper()
		for i := 0; ; i++ {
			u.mu.Lock()
			got := len(u.served)
			u.mu.Unlock()
			if got >= n {
				return
			}
			if i > 1000 {
				t.Fatalf("%d nodes have served the client, want %d", got, n)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	r := bufio.NewReader(conn)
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
			u.replace()
		case total / 2:
			nodes(2)
			u.replace()
		}
	}
	nodes(3)
	_ = conn.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("the handler returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the handler outlived its client")
	}
	if n := held.Load(); n != 0 {
		t.Errorf("%d connections still counted as held", n)
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if fmt.Sprint(u.served) != "[0 1 2]" {
		t.Errorf("served by nodes %v, want each of three once", u.served)
	}
	for i, hdr := range u.headers {
		if hdr.SourceAddr.String() != client.String() || hdr.DestinationAddr.String() != dialed.String() {
			t.Errorf("node %d was told the client is %v → %v", i, hdr.SourceAddr, hdr.DestinationAddr)
		}
		tlvs, _ := hdr.TLVs()
		got := map[proxyproto.PP2Type]string{}
		for _, tlv := range tlvs {
			got[tlv.Type] = string(tlv.Value)
		}
		if got[proxyproto.PP2_TYPE_AUTHORITY] != "irc.moo.local.thanks.computer" || got[proxyproto.PP2_TYPE_ALPN] != "irc" {
			t.Errorf("node %d's header: authority %q, alpn %q", i, got[proxyproto.PP2_TYPE_AUTHORITY], got[proxyproto.PP2_TYPE_ALPN])
		}
		state := got[edgeproxy.PP2TypeCustody]
		if (i == 0) != (state == string([]byte{edgeproxy.CustodyVersion})) {
			t.Errorf("node %d's custody TLV: %q", i, state)
		}
	}
}

// TestCustodyGivesUpAndCounts — with no node to take a released
// connection the client's is closed once the wait is over; and a
// connection past max_held is closed as it arrives.
func TestCustodyGivesUpAndCounts(t *testing.T) {
	u := newUpstream(t)
	h := provisioned(t, &Custody{Upstream: u.addr, Wait: caddy.Duration(300 * time.Millisecond), MaxHeld: 1})
	client, cx := heldConn(t, "")
	done := make(chan error, 1)
	go func() { done <- h.Handle(cx, nil) }()
	r := bufio.NewReader(client)
	fmt.Fprint(client, "one\n")
	if line, _ := r.ReadString('\n'); line != "1 one\n" {
		t.Fatalf("got %q", line)
	}

	// One is held: a second is closed without a word.
	second, cx2 := heldConn(t, "")
	if err := h.Handle(cx2, nil); err != nil {
		t.Errorf("the handler returned %v for a connection past max_held", err)
	}
	_ = cx2.Close()
	if _, err := second.Read(make([]byte, 1)); err == nil {
		t.Error("a connection past max_held was served")
	}

	began := time.Now()
	u.stop()
	if _, err := r.ReadString('\n'); err == nil {
		t.Fatal("the client was told something")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler kept a connection no node would take")
	}
	if d := time.Since(began); d < 250*time.Millisecond || d > 4*time.Second {
		t.Errorf("gave up after %v", d)
	}
	if n := held.Load(); n != 0 {
		t.Errorf("%d connections still counted as held", n)
	}
}

func TestCustodyCaddyfile(t *testing.T) {
	parse := func(in string) (*Custody, error) {
		h := new(Custody)
		return h, h.UnmarshalCaddyfile(caddyfile.NewTestDispenser(in))
	}
	h, err := parse("proxy_custody chassis.internal:16697")
	if err != nil || h.Upstream != "chassis.internal:16697" || h.Wait != 0 || h.MaxHeld != 0 {
		t.Errorf("the short form: %+v, %v", h, err)
	}
	h, err = parse(`proxy_custody {
		upstream     chassis.internal:16697
		wait         10s
		dial_timeout 2s
		max_held     4000
	}`)
	if err != nil || h.Upstream != "chassis.internal:16697" || time.Duration(h.Wait) != 10*time.Second ||
		time.Duration(h.DialTimeout) != 2*time.Second || h.MaxHeld != 4000 {
		t.Errorf("the block form: %+v, %v", h, err)
	}
	for _, bad := range []string{
		"proxy_custody a:1 b:2",
		"proxy_custody a:1 {\n wait soon\n}",
		"proxy_custody a:1 {\n wait -1s\n}",
		"proxy_custody a:1 {\n max_held many\n}",
		"proxy_custody a:1 {\n retries 3\n}",
		"proxy_custody a:1 {\n wait\n}",
	} {
		if _, err := parse(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
	for _, bad := range []*Custody{{}, {Upstream: "no-port"}} {
		ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
		if err := bad.Provision(ctx); err == nil {
			t.Errorf("provisioned with upstream %q", bad.Upstream)
		}
		cancel()
	}
}
