package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/attach"
	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	websocketp "github.com/loremlabs/thanks-computer/chassis/server/personality/websocket"
	"github.com/loremlabs/thanks-computer/chassis/surface"
	"github.com/loremlabs/thanks-computer/chassis/usage"
)

// surfaceStore is a surface.Store in memory.
type surfaceStore struct {
	mu sync.Mutex
	m  map[string]json.RawMessage
}

func (s *surfaceStore) Get(_ context.Context, tenant, ns, key string) (json.RawMessage, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[tenant+"/"+ns+"/"+key]
	return v, ok, nil
}

func (s *surfaceStore) Set(_ context.Context, tenant, ns, key string, value json.RawMessage, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[tenant+"/"+ns+"/"+key] = value
	return nil
}

func (s *surfaceStore) CAS(_ context.Context, tenant, ns, key string, _ bool, expected, newVal json.RawMessage, _ time.Duration) (bool, json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := tenant + "/" + ns + "/" + key
	if !bytes.Equal(s.m[k], expected) {
		return false, s.m[k], nil
	}
	s.m[k] = newVal
	return true, newVal, nil
}

// fakeGrants grants what its tickets say, once each, and ends a grant when
// told its account left.
type fakeGrants struct {
	mu      sync.Mutex
	tickets map[string]surface.Grant
	watched map[string][]func(string) // by account
	left    map[string]bool
}

func newFakeGrants() *fakeGrants {
	return &fakeGrants{tickets: map[string]surface.Grant{}, watched: map[string][]func(string){}, left: map[string]bool{}}
}

func (f *fakeGrants) ticket(token string, g surface.Grant) {
	f.mu.Lock()
	f.tickets[token] = g
	f.mu.Unlock()
}

func (f *fakeGrants) Redeem(_ context.Context, tenant, token string) (surface.Grant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g, ok := f.tickets[token]
	delete(f.tickets, token)
	if !ok || g.Tenant != tenant {
		return surface.Grant{}, errors.New("no such ticket")
	}
	return g, nil
}

func (f *fakeGrants) Shared(surface.Grant, bool) {}

func (f *fakeGrants) Watch(_ context.Context, g surface.Grant, gone func(string)) (func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.left[g.Account] {
		go gone(surface.ReasonKicked)
		return func() {}, nil
	}
	f.watched[g.Account] = append(f.watched[g.Account], gone)
	return func() {}, nil
}

// leave is the account being removed from the room.
func (f *fakeGrants) leave(account string) {
	f.mu.Lock()
	f.left[account] = true
	fns := f.watched[account]
	delete(f.watched, account)
	f.mu.Unlock()
	for _, gone := range fns {
		go gone(surface.ReasonKicked)
	}
}

type usageLog struct {
	mu sync.Mutex
	ev []usage.UsageEvent
}

func (u *usageLog) WriteEvent(ev usage.UsageEvent) {
	u.mu.Lock()
	u.ev = append(u.ev, ev)
	u.mu.Unlock()
}

func (u *usageLog) Name() string { return "test" }

func (u *usageLog) Close(context.Context) error { return nil }

func (u *usageLog) events() []usage.UsageEvent {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]usage.UsageEvent(nil), u.ev...)
}

func surfaceTestDeps(t *testing.T) (surfaceDeps, *fakeGrants, *usageLog) {
	t.Helper()
	hub := surface.New(&surfaceStore{m: map[string]json.RawMessage{}}, "node-a", surface.Limits{KeyEvery: time.Millisecond}, nil)
	t.Cleanup(hub.Close)
	grants, ul := newFakeGrants(), &usageLog{}
	hub.SetGrants(grants)
	return surfaceDeps{hub: hub, reg: attach.NewRegistry(), usage: ul, node: "node-a", log: zap.NewNop(), every: 20 * time.Millisecond}, grants, ul
}

func surfaceErrCode(raw string) string { return gjson.Get(raw, "_surface.error.code").String() }

func upgradeIn(sid string) []byte {
	return []byte(`{"_txc":{"stack":"chat","websocket":{"upgrade":true,"session":{"id":"` + sid + `"}}}}`)
}

func messageIn(sid string) []byte {
	return []byte(`{"_txc":{"stack":"chat/_websocket","websocket":{"session":{"id":"` + sid + `"}}}}`)
}

var (
	mattShares = surface.Grant{Tenant: "acme", Room: "#devs", Gen: 1, Account: "matt", Verb: surface.VerbShare}
	patWatches = surface.Grant{Tenant: "acme", Room: "#devs", Gen: 1, Account: "pat", Verb: surface.VerbWatch, Of: "matt"}
)

// TestSurfaceOpsRefuse: each op refuses, in-band, everything but what it
// is for, and with nothing to grant shares they refuse everything.
func TestSurfaceOpsRefuse(t *testing.T) {
	d, grants, _ := surfaceTestDeps(t)
	redeem := func(ctx context.Context, d surfaceDeps, in []byte) string {
		res, err := surfaceRedeem(ctx, d, in)
		if err != nil {
			t.Fatal(err)
		}
		return surfaceErrCode(res.Raw)
	}
	att := func(ctx context.Context, d surfaceDeps, in []byte) string {
		res, err := surfaceAttach(ctx, d, in)
		if err != nil {
			t.Fatal(err)
		}
		return surfaceErrCode(res.Raw)
	}
	up := wsCtx("acme", "http", `{"ticket":"Bearer good"}`)
	msg := wsCtx("acme", websocketp.Source, "")

	// Nothing to grant shares: disabled, whatever is asked.
	none := d
	none.hub = surface.New(&surfaceStore{m: map[string]json.RawMessage{}}, "n", surface.Limits{}, nil)
	t.Cleanup(none.hub.Close)
	nohub := d
	nohub.hub = nil
	for name, dd := range map[string]surfaceDeps{"no grants": none, "no hub": nohub} {
		if got := redeem(up, dd, upgradeIn("ws_1")); got != "txco_surface_disabled" {
			t.Errorf("%s: redeem = %q", name, got)
		}
		if got := att(msg, dd, messageIn("ws_1")); got != "txco_surface_disabled" {
			t.Errorf("%s: attach = %q", name, got)
		}
	}

	grants.ticket("good", mattShares)
	for _, tc := range []struct {
		name string
		ctx  context.Context
		in   []byte
		want string
	}{
		{"no tenant", wsCtx("", "http", `{"ticket":"good"}`), upgradeIn("ws_1"), "txco_surface_no_tenant"},
		{"a message run", wsCtx("acme", websocketp.Source, `{"ticket":"good"}`), messageIn("ws_1"), "txco_surface_not_upgrade"},
		{"an ordinary request", wsCtx("acme", "http", `{"ticket":"good"}`), []byte(`{"_txc":{}}`), "txco_surface_not_upgrade"},
		{"no ticket", wsCtx("acme", "http", `{}`), upgradeIn("ws_1"), "txco_surface_bad_argument"},
		{"a null ticket", wsCtx("acme", "http", `{"ticket":null}`), upgradeIn("ws_1"), "txco_surface_bad_argument"},
		{"only a scheme", wsCtx("acme", "http", `{"ticket":"Bearer "}`), upgradeIn("ws_1"), "txco_surface_bad_argument"},
		{"an unknown ticket", wsCtx("acme", "http", `{"ticket":"Bearer nope"}`), upgradeIn("ws_1"), "txco_surface_refused"},
		{"another tenant's", wsCtx("other", "http", `{"ticket":"good"}`), upgradeIn("ws_1"), "txco_surface_refused"},
	} {
		if got := redeem(tc.ctx, d, tc.in); got != tc.want {
			t.Errorf("redeem, %s: %q, want %q", tc.name, got, tc.want)
		}
	}
	// The wrong tenant spent it: a ticket is good once, whoever tries.
	if got := redeem(up, d, upgradeIn("ws_1")); got != "txco_surface_refused" {
		t.Errorf("a spent ticket: %q", got)
	}

	if got := att(wsCtx("acme", "http", ""), d, upgradeIn("ws_1")); got != "txco_surface_not_session_run" {
		t.Errorf("attach in an upgrade run: %q", got)
	}
	if got := att(msg, d, messageIn("ws_1")); got != "txco_surface_no_grant" {
		t.Errorf("attach with nothing redeemed: %q", got)
	}

	// Redeemed for one session: no other session, and no other tenant's
	// session of the same id, can attach on it; and it attaches once.
	grants.ticket("good", mattShares)
	res, _ := surfaceRedeem(up, d, upgradeIn("ws_1"))
	if surfaceErrCode(res.Raw) != "" || !gjson.Get(res.Raw, "_surface.granted").Bool() || gjson.Get(res.Raw, "_surface.verb").String() != "share" {
		t.Fatalf("redeem = %s", res.Raw)
	}
	if strings.Contains(res.Raw, "good") {
		t.Errorf("the ticket is in the op's output: %s", res.Raw)
	}
	if got := att(msg, d, messageIn("ws_2")); got != "txco_surface_no_grant" {
		t.Errorf("another session attached on the grant: %q", got)
	}
	if got := att(wsCtx("other", websocketp.Source, ""), d, messageIn("ws_1")); got != "txco_surface_no_grant" {
		t.Errorf("another tenant attached on the grant: %q", got)
	}
	res, _ = surfaceAttach(msg, d, messageIn("ws_1"))
	if surfaceErrCode(res.Raw) != "" || !gjson.Get(res.Raw, "_surface.attached").Bool() {
		t.Fatalf("attach = %s", res.Raw)
	}
	bound, ok := d.reg.Lookup("acme", "ws_1")
	if !ok || bound.Kind != attach.KindSurface {
		t.Fatalf("nothing bound: %+v", bound)
	}
	grants.ticket("again", mattShares)
	_, _ = surfaceRedeem(wsCtx("acme", "http", `{"ticket":"again"}`), d, upgradeIn("ws_1"))
	if got := att(msg, d, messageIn("ws_1")); got != "txco_surface_already_attached" {
		t.Errorf("a second attach on a bound session: %q", got)
	}

	// Watching someone who isn't sharing.
	nobody := patWatches
	nobody.Of = "nobody"
	grants.ticket("w", nobody)
	_, _ = surfaceRedeem(wsCtx("acme", "http", `{"ticket":"w"}`), d, upgradeIn("ws_3"))
	if got := att(msg, d, messageIn("ws_3")); got != "txco_surface_not_sharing" {
		t.Errorf("watching nobody: %q", got)
	}

	// Someone who left the room between the ticket and the attach is bound
	// to nothing.
	grants.leave("pat")
	grants.ticket("p", patWatches)
	_, _ = surfaceRedeem(wsCtx("acme", "http", `{"ticket":"p"}`), d, upgradeIn("ws_4"))
	got := att(msg, d, messageIn("ws_4"))
	if _, ok := d.reg.Lookup("acme", "ws_4"); ok && got == "" {
		// Bound a moment before being told: it must end at once.
		deadline := time.Now().Add(2 * time.Second)
		for {
			if _, ok := d.reg.Lookup("acme", "ws_4"); !ok {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("someone who left the room stayed attached")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	bound.Close("test over")
}

// surfaceRig is a node's WebSocket personality with the surface ops as
// the stack would call them: redeem in the upgrade, attach in the first
// message's run.
type surfaceRig struct {
	t      *testing.T
	d      surfaceDeps
	grants *fakeGrants
	usage  *usageLog
	srv    *httptest.Server

	mu   sync.Mutex
	runs []string // every envelope a run was given: all that a trace could hold
}

func newSurfaceRig(t *testing.T) *surfaceRig {
	t.Helper()
	d, grants, ul := surfaceTestDeps(t)
	r := &surfaceRig{t: t, d: d, grants: grants, usage: ul}
	bus := make(chan *event.Envelope, 8)
	pu := &processor.Unit{
		Conf: config.Config{
			Personalities: "web,websocket", WebsocketMaxMessageBytes: 262144, WebsocketInboundQueue: 16,
			WebsocketRunTimeout: "2s", WebsocketIdleTimeout: "10s", WebsocketMaxIdleTimeout: "1h",
			WebsocketPingInterval: "200ms", WebsocketWriteTimeout: "500ms", WebsocketDrainTimeout: "2s",
		},
		Logger: zap.NewNop(), Bus: bus, Attachments: d.reg,
	}
	ctx, cancel := context.WithCancel(context.Background())
	ctrl := websocketp.NewController(ctx, pu)
	ctrl.Start()
	go func() {
		for env := range bus {
			if env == nil {
				return
			}
			r.mu.Lock()
			r.runs = append(r.runs, env.Payload.Raw)
			r.mu.Unlock()
			res, _ := surfaceAttach(wsCtx("acme", websocketp.Source, ""), d, []byte(env.Payload.Raw))
			env.ResCh <- res
		}
	}()
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		sid := ctrl.NewSessionID()
		meta, _ := json.Marshal(map[string]string{"ticket": req.Header.Get("Authorization")})
		res, _ := surfaceRedeem(wsCtx("acme", "http", string(meta)), d, upgradeIn(sid))
		if surfaceErrCode(res.Raw) != "" {
			http.Error(w, "no", http.StatusForbidden) // the stack accepts only what redeemed
			return
		}
		if err := ctrl.RecordAccept(sid, websocketp.Accept{Tenant: "acme", Stack: "chat"}); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		a, _ := ctrl.Claim(sid)
		ctrl.Upgrade(w, req, sid, a)
	}))
	t.Cleanup(func() {
		ctrl.Stop()
		r.srv.Close()
		cancel()
	})
	return r
}

// dial opens a session with a ticket, sends the first message, and reads
// the ack.
func (r *surfaceRig) dial(ticket string) *websocket.Conn {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(r.srv.URL, "http")+"/surface",
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + ticket}}})
	if err != nil {
		r.t.Fatalf("dial: %v", err)
	}
	r.t.Cleanup(func() { _ = c.CloseNow() })
	c.SetReadLimit(1 << 20)
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"start"}`)); err != nil {
		r.t.Fatal(err)
	}
	if got := r.text(c); got != `{"type":"attached"}` {
		r.t.Fatalf("first frame = %q", got)
	}
	return c
}

func (r *surfaceRig) read(c *websocket.Conn) (websocket.MessageType, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	typ, data, err := c.Read(ctx)
	return typ, string(data), err
}

func (r *surfaceRig) text(c *websocket.Conn) string {
	r.t.Helper()
	typ, data, err := r.read(c)
	if err != nil || typ != websocket.MessageText {
		r.t.Fatalf("read %v %q: %v, want text", typ, data, err)
	}
	return data
}

func (r *surfaceRig) binary(c *websocket.Conn) string {
	r.t.Helper()
	typ, data, err := r.read(c)
	if err != nil || typ != websocket.MessageBinary {
		r.t.Fatalf("read %v %q: %v, want binary", typ, data, err)
	}
	return data
}

func (r *surfaceRig) write(c *websocket.Conn, typ websocket.MessageType, s string) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Write(ctx, typ, []byte(s)); err != nil {
		r.t.Fatal(err)
	}
}

// TestSurfaceEndToEnd: a sharer and a watcher on real WebSocket sessions.
// A session with no ticket is refused its upgrade. Frames reach the
// watcher as they were sent; the sharer is told who is watching; someone
// removed from the room is told so and closed cleanly; and when the
// sharer goes, the watcher's part ends. Each session made one run, the
// one that attached it, and no run was given a byte of any frame: there
// is nothing of the screen for a trace to hold. What moved is on usage
// events.
func TestSurfaceEndToEnd(t *testing.T) {
	r := newSurfaceRig(t)
	ctx := context.Background()
	if _, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(r.srv.URL, "http")+"/surface", nil); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("an upgrade with no ticket: %v", err)
	}
	r.grants.ticket("t-matt", mattShares)
	matt := r.dial("t-matt")
	if got := r.text(matt); got != `{"type":"watchers","nicks":[]}` {
		t.Fatalf("the sharer's first word = %q", got)
	}
	// A ticket opens one session.
	if _, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(r.srv.URL, "http")+"/surface",
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer t-matt"}}}); err == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a spent ticket opened a session: %v", err)
	}

	r.grants.ticket("t-pat", patWatches)
	pat := r.dial("t-pat")
	if got := r.text(matt); got != `{"type":"watchers","nicks":["pat"]}` {
		t.Fatalf("the sharer was told %q", got)
	}
	if got := r.text(matt); got != `{"type":"keyframe"}` {
		t.Fatalf("the sharer was told %q", got)
	}
	const secret = "SECRET-ON-SCREEN"
	big := secret + strings.Repeat("x", 100<<10)
	r.write(matt, websocket.MessageBinary, big)
	r.write(matt, websocket.MessageBinary, secret+"-2")
	if got := r.binary(pat); got != big {
		t.Fatalf("a %d-byte frame arrived as %d bytes", len(big), len(got))
	}
	if got := r.binary(pat); got != secret+"-2" {
		t.Fatalf("the second frame = %q", got)
	}
	// The watcher asks for a keyframe; a heartbeat is taken and says nothing.
	r.write(pat, websocket.MessageText, `{"type":"hb"}`)
	r.write(pat, websocket.MessageText, `{"type":"keyframe"}`)
	if got := r.text(matt); got != `{"type":"keyframe"}` {
		t.Fatalf("the sharer was told %q", got)
	}
	// A watcher's frames go nowhere.
	r.write(pat, websocket.MessageBinary, "not-a-publisher")

	// pat is removed from the room.
	r.grants.leave("pat")
	if got := r.text(pat); got != `{"type":"exit","code":0,"reason":"kicked"}` {
		t.Fatalf("the removed watcher was told %q", got)
	}
	if _, _, err := r.read(pat); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("the removed watcher's socket: %v", err)
	}
	if got := r.text(matt); got != `{"type":"watchers","nicks":[]}` {
		t.Fatalf("the sharer was told %q", got)
	}
	r.write(matt, websocket.MessageBinary, secret+"-after")

	// A second watcher; then the sharer goes.
	alex := patWatches
	alex.Account = "alex"
	r.grants.ticket("t-alex", alex)
	al := r.dial("t-alex")
	r.text(matt) // watchers: alex
	r.text(matt) // keyframe
	r.write(matt, websocket.MessageBinary, secret+"-3")
	if got := r.binary(al); got != secret+"-3" {
		t.Fatalf("the new watcher got %q", got)
	}
	_ = matt.Close(websocket.StatusNormalClosure, "")
	if got := r.text(al); got != `{"type":"exit","code":0,"reason":"ended"}` {
		t.Fatalf("the watcher of a share that ended was told %q", got)
	}

	// Three sessions, three runs, none with anything of a frame in it.
	r.mu.Lock()
	runs := append([]string(nil), r.runs...)
	r.mu.Unlock()
	if len(runs) != 3 {
		t.Fatalf("%d runs, want 3", len(runs))
	}
	b64 := base64.StdEncoding.EncodeToString([]byte(secret))
	for _, raw := range runs {
		if strings.Contains(raw, secret) || strings.Contains(raw, b64[:len(b64)-2]) || strings.Contains(raw, "t-matt") {
			t.Fatalf("a run was given part of a frame, or a ticket: %.200s", raw)
		}
	}

	// What moved was counted, on billable events of their own.
	deadline := time.Now().Add(3 * time.Second)
	for {
		var in, out int
		for _, ev := range r.usage.events() {
			if ev.Src != "surface" || !ev.Billable || ev.Tenant != "acme" || !strings.HasPrefix(ev.Stack, "chat/surface/") {
				t.Fatalf("a usage event of %+v", ev)
			}
			in, out = in+ev.BytesIn, out+ev.BytesOut
		}
		if in >= len(big) && out >= len(big) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("usage counted %d bytes in and %d out", in, out)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(r.d.reg.List("")) != 0 {
		// The sharer's and alex's bindings end as their sockets close.
		time.Sleep(100 * time.Millisecond)
		if n := len(r.d.reg.List("")); n != 0 {
			t.Errorf("%d attachments left bound", n)
		}
	}
}

// TestSurfaceRelayWanted: the relay between nodes is opened only where a
// share's ends can be, a node with the websocket personality, since it
// costs a broker connection; there, a node-local store is a
// misconfiguration, and elsewhere it is nothing.
func TestSurfaceRelayWanted(t *testing.T) {
	for _, tc := range []struct {
		relay, personalities string
		shared               bool
		open, err            bool
	}{
		{"", "web,websocket", true, false, false},
		{"nats", "web,websocket,irc", true, true, false},
		{"nats", "web, websocket", true, true, false},
		{"nats", "admin", true, false, false},
		{"nats", "dns", false, false, false},
		{"nats", "web,websockets", true, false, false},
		{"nats", "web,websocket", false, false, true},
	} {
		open, err := surfaceRelayWanted(tc.relay, tc.personalities, tc.shared)
		if open != tc.open || (err != nil) != tc.err {
			t.Errorf("relay %q, personalities %q, shared store %v: open %v, err %v", tc.relay, tc.personalities, tc.shared, open, err)
		}
	}
}
