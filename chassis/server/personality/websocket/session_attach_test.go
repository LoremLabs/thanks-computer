package websocket

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/attach"
	"github.com/loremlabs/thanks-computer/chassis/event"
)

// stubConn is a controllable attach.Conn: output is fed on a channel, input
// and controls are recorded, and Wait blocks until the conn is closed or
// exit is delivered.
type stubConn struct {
	out    chan []byte
	exit   int
	closed chan struct{}
	once   sync.Once

	mu       sync.Mutex
	writes   []byte
	controls []string
}

func newStubConn() *stubConn {
	return &stubConn{out: make(chan []byte, 8), closed: make(chan struct{})}
}

func (c *stubConn) Read(p []byte) (int, error) {
	select {
	case b, ok := <-c.out:
		if !ok {
			return 0, io.EOF
		}
		return copy(p, b), nil
	case <-c.closed:
		return 0, io.EOF
	}
}

func (c *stubConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes = append(c.writes, p...)
	return len(p), nil
}

func (c *stubConn) Control(_ context.Context, typ string, _ []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.controls = append(c.controls, typ)
	return nil
}

func (c *stubConn) Wait() (int, error) { <-c.closed; return c.exit, nil }
func (c *stubConn) Close() error       { c.once.Do(func() { close(c.closed) }); return nil }

// got is the controls delivered so far.
func (c *stubConn) got() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.controls...)
}

func (c *stubConn) wrote() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(c.writes)
}

// attachHarness binds a stub attachment the moment a message arrives, the
// way the attach op would inside a real stack run.
func attachHarness(t *testing.T, conn attach.Conn) (*harness, *attach.Registry) {
	t.Helper()
	reg := attach.NewRegistry()
	h := newHarness(t, nil, Accept{})
	h.ctrl.pu.Attachments = reg
	h.setReply(func(env *event.Envelope) event.Payload {
		sid := gjson.Get(env.Payload.Raw, "_txc.websocket.session.id").String()
		if _, bound := reg.Lookup("acme", sid); !bound && sid != "" {
			att := attach.New(context.Background(), attach.Params{
				ID: "att_test", Tenant: "acme", AppStack: "counter", Workspace: "tools",
				Kind: attach.KindPTY, SessionID: sid, NodeID: "node-a",
				StartedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
			})
			att.Conn = conn
			_ = reg.Bind(att)
		}
		return event.Payload{Raw: `{}`, Type: event.JSON}
	})
	return h, reg
}

// TestAttachPumpsBothWays: once bound, terminal output reaches the client as
// binary, client binary reaches the process's stdin, a resize control is
// delivered, and the process exit closes the socket with an exit frame.
func TestAttachPumpsBothWays(t *testing.T) {
	conn := newStubConn()
	h, reg := attachHarness(t, conn)
	c := h.dial(t)
	defer c.CloseNow()

	// First message attaches (the reply binds the stub).
	writeText(t, c, `{"type":"attach"}`)

	// Wait for the binding to be live, then feed output.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ok := reg.Lookup("acme", firstSID(h)); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("attachment never bound")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := readText(t, c); got != `{"type":"attached"}` {
		t.Fatalf("first frame = %q, want the attached ack", got)
	}
	conn.out <- []byte("hello-term")
	if got := readBinary(t, c); got != "hello-term" {
		t.Fatalf("pump output = %q, want hello-term", got)
	}

	// Client → process stdin.
	writeBinary(t, c, "keystroke")
	// Control: resize.
	writeText(t, c, `{"type":"resize","cols":100,"rows":30}`)
	waitFor(t, "stdin+resize delivered", func() bool { return conn.wrote() == "keystroke" && len(conn.got()) == 1 })
	if got := conn.got(); got[0] != "resize" {
		t.Errorf("control = %v, want resize", got)
	}

	// Process exits → exit frame, socket closes 1000.
	conn.exit = 0
	conn.Close()
	if got := readText(t, c); got != `{"type":"exit","code":0}` {
		t.Fatalf("exit frame = %q", got)
	}
	expectClose(t, c, websocket.StatusNormalClosure)
}

// TestSendToAttachedRefused: txco://websocket/send to an attached session is
// refused with ErrSessionAttached (D5).
func TestSendToAttachedRefused(t *testing.T) {
	conn := newStubConn()
	h, reg := attachHarness(t, conn)
	c := h.dial(t)
	defer c.CloseNow()
	writeText(t, c, `{"type":"attach"}`)
	waitFor(t, "attachment bound", func() bool { _, ok := reg.Lookup("acme", firstSID(h)); return ok })

	err := h.ctrl.Send(context.Background(), "acme", firstSID(h), MessageText, []byte("x"))
	if !errors.Is(err, ErrSessionAttached) {
		t.Fatalf("Send to attached = %v, want ErrSessionAttached", err)
	}
	conn.Close()
}

// TestDetachReturnsToMessageMode: a {"type":"detach"} ends the binding and
// the socket keeps serving ordinary message runs.
func TestDetachReturnsToMessageMode(t *testing.T) {
	conn := newStubConn()
	h, reg := attachHarness(t, conn)
	c := h.dial(t)
	defer c.CloseNow()
	writeText(t, c, `{"type":"attach"}`)
	waitFor(t, "attachment bound", func() bool { _, ok := reg.Lookup("acme", firstSID(h)); return ok })

	writeText(t, c, `{"type":"detach"}`)
	waitFor(t, "attachment gone", func() bool { _, ok := reg.Lookup("acme", firstSID(h)); return !ok })

	// The socket still works: a further message runs the stack again.
	before := len(h.envelopes())
	writeText(t, c, `{"type":"ping"}`)
	waitFor(t, "message ran after detach", func() bool { return len(h.envelopes()) > before })
}

func firstSID(h *harness) string {
	for _, env := range h.envelopes() {
		if sid := gjson.Get(env.Payload.Raw, "_txc.websocket.session.id").String(); sid != "" {
			return sid
		}
	}
	return ""
}

func readBinary(t *testing.T, c *websocket.Conn) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	typ, data, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if typ != websocket.MessageBinary {
		t.Fatalf("type = %v, want binary", typ)
	}
	return string(data)
}

func writeBinary(t *testing.T, c *websocket.Conn, s string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageBinary, []byte(s)); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// TestConnectPumpsServiceConn: a service binding (attach.NewNet over a
// pipe) rides the same frame path as a PTY — bytes both ways, a resize
// control answered with one error frame and the session kept, and the far
// side closing ends the socket with an exit frame — with no change to the
// personality.
func TestConnectPumpsServiceConn(t *testing.T) {
	near, far := net.Pipe()
	defer far.Close()
	h, reg := attachHarness(t, attach.NewNet(near))
	c := h.dial(t)
	defer c.CloseNow()

	writeText(t, c, `{"type":"connect","service":"browser"}`)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ok := reg.Lookup("acme", firstSID(h)); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("attachment never bound")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := readText(t, c); got != `{"type":"attached"}` {
		t.Fatalf("first frame = %q, want the attached ack", got)
	}

	// Service → client.
	go func() { _, _ = far.Write([]byte("RFB 003.008\n")) }()
	if got := readBinary(t, c); got != "RFB 003.008\n" {
		t.Fatalf("pump output = %q", got)
	}
	// Client → service.
	got := make(chan string, 1)
	go func() {
		b := make([]byte, 16)
		n, _ := far.Read(b)
		got <- string(b[:n])
	}()
	writeBinary(t, c, "RFB 003.008\n")
	select {
	case s := <-got:
		if s != "RFB 003.008\n" {
			t.Fatalf("service read = %q", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client bytes never reached the service")
	}
	// A control has nowhere to go on a byte stream: one error frame, session stays.
	writeText(t, c, `{"type":"resize","cols":100,"rows":30}`)
	if got := readText(t, c); !strings.Contains(got, `"type":"error"`) || !strings.Contains(got, "bytes only") {
		t.Fatalf("resize on a service = %q", got)
	}
	// The service closing ends the binding: exit frame, close 1000.
	_ = far.Close()
	if got := readText(t, c); got != `{"type":"exit","code":0}` {
		t.Fatalf("exit frame = %q", got)
	}
	expectClose(t, c, websocket.StatusNormalClosure)
}

// frameConn is a controllable attach.FrameConn: each frame fed to it is one
// message out, text or binary, and a control named "refuse" is refused.
type frameConn struct {
	*stubConn
	frames chan frame
	reason string
}

type frame struct {
	text bool
	data []byte
}

func newFrameConn() *frameConn {
	return &frameConn{stubConn: newStubConn(), frames: make(chan frame, 8)}
}

func (c *frameConn) Read([]byte) (int, error) {
	panic("the pump read a FrameConn as a stream")
}

func (c *frameConn) ReadFrame() (bool, []byte, error) {
	select {
	case f := <-c.frames:
		return f.text, f.data, nil
	case <-c.closed:
		return false, nil, io.EOF
	}
}

func (c *frameConn) Control(ctx context.Context, typ string, raw []byte) error {
	if typ == "refuse" {
		return errors.New(`no "refuse" here`)
	}
	return c.stubConn.Control(ctx, typ, raw)
}

func (c *frameConn) ExitReason() string { return c.reason }

// attached dials, sends the message that binds conn, and reads the ack.
func attached(t *testing.T, h *harness, reg *attach.Registry) (*websocket.Conn, *attach.Attachment) {
	t.Helper()
	c := h.dial(t)
	t.Cleanup(func() { _ = c.CloseNow() })
	c.SetReadLimit(1 << 20)
	writeText(t, c, `{"type":"attach"}`)
	if got := readText(t, c); got != `{"type":"attached"}` {
		t.Fatalf("first frame = %q, want the attached ack", got)
	}
	att, ok := reg.Lookup("acme", firstSID(h))
	if !ok {
		t.Fatal("acked with nothing bound")
	}
	return c, att
}

// TestFrameConnSendsWholeMessages: a FrameConn's frames go out one message
// each, as they are: a binary one far past the stream reader's 32 KiB in
// one piece, and a text one as text.
func TestFrameConnSendsWholeMessages(t *testing.T) {
	conn := newFrameConn()
	h, reg := attachHarness(t, conn)
	c, _ := attached(t, h, reg)

	big := strings.Repeat("0123456789", 10*1024) // 100 KiB
	conn.frames <- frame{data: []byte(big)}
	if got := readBinary(t, c); got != big {
		t.Fatalf("a %d-byte frame arrived as %d bytes", len(big), len(got))
	}
	conn.frames <- frame{text: true, data: []byte(`{"type":"watchers","nicks":["pat"]}`)}
	if got := readText(t, c); got != `{"type":"watchers","nicks":["pat"]}` {
		t.Fatalf("text frame = %q", got)
	}
}

// TestOversizeFrameEndsTheBinding: a frame over the session's message
// limit can't be sent. The binding ends with an exit frame and a normal
// close, and nothing is left in the registry; it used to stop pumping and
// say nothing.
func TestOversizeFrameEndsTheBinding(t *testing.T) {
	conn := newFrameConn()
	h, reg := attachHarness(t, conn)
	c, att := attached(t, h, reg)

	conn.frames <- frame{data: make([]byte, 262144+1)}
	if got := readText(t, c); got != `{"type":"exit","code":0}` {
		t.Fatalf("after an oversize frame: %q", got)
	}
	expectClose(t, c, websocket.StatusNormalClosure)
	if att.Reason() != "frame too large" {
		t.Errorf("reason = %q", att.Reason())
	}
	// The pump unbinds before it says exit, so by now the registry has let go.
	if reg.UnbindIf(att) {
		t.Error("the ended attachment was still in the registry")
	}
}

// TestClosedFromOutsideExitsCleanly: an attachment its owner ends while
// frames are flowing gets the exit frame, with the resource's reason, and
// a normal close: never 1011, which is what cancelling a write under way
// used to produce. The registry lets go of it though it was closed first,
// and nothing the client sends as it ends becomes a run.
func TestClosedFromOutsideExitsCleanly(t *testing.T) {
	for range 20 { // the close lands at a different point in the write each time
		conn := newFrameConn()
		conn.reason = "kicked"
		h, reg := attachHarness(t, conn)
		c, att := attached(t, h, reg)

		stop := make(chan struct{})
		go func() {
			for {
				select {
				case conn.frames <- frame{data: make([]byte, 64*1024)}:
				case <-stop:
					return
				}
			}
		}()
		// The client is sending all the while, and goes on until its socket
		// closes: what arrives after the binding ended is dropped.
		go func() {
			for c.Write(context.Background(), websocket.MessageBinary, []byte("typed-after-the-end")) == nil {
			}
		}()
		time.Sleep(time.Duration(1+time.Now().UnixNano()%5) * time.Millisecond)
		att.Close("kicked")

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		var last string
		var cerr error
		for {
			typ, data, err := c.Read(ctx)
			if err != nil {
				cerr = err
				break
			}
			if typ == websocket.MessageText {
				last = string(data)
			}
		}
		cancel()
		close(stop)
		if last != `{"type":"exit","code":0,"reason":"kicked"}` {
			t.Fatalf("last text frame = %q", last)
		}
		if got := websocket.CloseStatus(cerr); got != websocket.StatusNormalClosure {
			t.Fatalf("closed with %v (%v), want 1000", got, cerr)
		}
		// Closed before the pump got to it, which Lookup hides: the registry
		// must let go of it all the same.
		if reg.UnbindIf(att) {
			t.Fatal("the ended attachment was still in the registry")
		}
		// One run, for the message that bound: none for a frame that came
		// in between the binding ending and the socket closing.
		time.Sleep(20 * time.Millisecond)
		if n := len(h.envelopes()); n != 1 {
			t.Fatalf("%d runs, want 1: a frame sent to an ended binding became a run", n)
		}
	}
}

// TestControlsAreTheResources: any control but detach is the resource's to
// take or refuse, and a refusal is one error frame of valid JSON whatever
// the message holds.
func TestControlsAreTheResources(t *testing.T) {
	conn := newFrameConn()
	h, reg := attachHarness(t, conn)
	c, _ := attached(t, h, reg)

	writeText(t, c, `{"type":"keyframe"}`)
	waitFor(t, "control delivered", func() bool {
		got := conn.got()
		return len(got) == 1 && got[0] == "keyframe"
	})
	writeText(t, c, `{"type":"refuse"}`)
	got := readText(t, c)
	if !gjson.Valid(got) || gjson.Get(got, "type").String() != "error" || gjson.Get(got, "error").String() != `no "refuse" here` {
		t.Fatalf("refused control = %q", got)
	}
}

// TestFramesQueuedBehindTheAttachReachTheResource: a client that sends
// frames right behind the message that binds, without waiting for the ack,
// has them queued for the stack. They go to the resource: the stack runs
// once, for the binding message, and never sees a frame's bytes.
func TestFramesQueuedBehindTheAttachReachTheResource(t *testing.T) {
	conn := newFrameConn()
	h, _ := attachHarness(t, conn)
	// Hold the binding run until the frames behind it are queued.
	release := make(chan struct{})
	h.mu.Lock()
	bind := h.reply
	h.mu.Unlock()
	h.setReply(func(env *event.Envelope) event.Payload {
		<-release
		return bind(env)
	})
	c := h.dial(t)
	defer c.CloseNow()
	writeText(t, c, `{"type":"attach"}`)
	writeBinary(t, c, "secret-frame-1")
	writeBinary(t, c, "secret-frame-2")
	time.Sleep(50 * time.Millisecond) // let the reader queue them
	close(release)

	if got := readText(t, c); got != `{"type":"attached"}` {
		t.Fatalf("first frame = %q", got)
	}
	waitFor(t, "queued frames delivered", func() bool { return conn.wrote() == "secret-frame-1secret-frame-2" })
	writeBinary(t, c, "after")
	waitFor(t, "later frame delivered", func() bool { return strings.HasSuffix(conn.wrote(), "after") })
	envs := h.envelopes()
	if len(envs) != 1 {
		t.Fatalf("%d runs, want 1", len(envs))
	}
	for _, env := range envs {
		if strings.Contains(env.Payload.Raw, "c2VjcmV0") { // base64("secret")
			t.Fatalf("a frame's bytes reached a run: %s", env.Payload.Raw)
		}
	}
}
