package irc

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kvtools/valkeyrie"
	"github.com/kvtools/valkeyrie/store"
	_ "github.com/mattn/go-sqlite3"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/loremlabs/thanks-computer/chassis/auth/registry"
	"github.com/loremlabs/thanks-computer/chassis/event"
	kvstore "github.com/loremlabs/thanks-computer/chassis/kv"
	boltdb "github.com/loremlabs/thanks-computer/chassis/kv/boltstore"
	"github.com/loremlabs/thanks-computer/chassis/kv/redisstore"
	"github.com/loremlabs/thanks-computer/chassis/notebook"
	"github.com/loremlabs/thanks-computer/chassis/oidc"
	"github.com/loremlabs/thanks-computer/chassis/server/personality/tcp"
)

const testIssuer = "https://issuer.example"

// A room's sets read for some accounts and asked of another is a bug.
func init() { strictReads = true }

// testRoomSets is the room shape the harness's nodes make: version 3,
// unless TXCO_TEST_IRC_ROOMS=2, which runs the same tests on version 2.
var testRoomSets = os.Getenv("TXCO_TEST_IRC_ROOMS") != "2"

// testStore is the harness's KV store: boltdb, or, with
// TXCO_TEST_IRC_REDIS_FLUSHABLE (host:port/db), a redis database each
// harness empties first. Name only one that may be emptied.
func testStore(t *testing.T) store.Store {
	t.Helper()
	if addr := os.Getenv("TXCO_TEST_IRC_REDIS_FLUSHABLE"); addr != "" {
		host, db, _ := strings.Cut(addr, "/")
		n := 0
		for _, r := range db {
			n = n*10 + int(r-'0')
		}
		s, err := redisstore.New(context.Background(), []string{host}, &redisstore.Config{DB: n})
		if err != nil {
			t.Fatalf("redis: %v", err)
		}
		if err := s.DeleteTree(context.Background(), ""); err != nil && !errors.Is(err, store.ErrKeyNotFound) {
			t.Fatalf("emptying redis: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	path := filepath.Join(t.TempDir(), "kv.db")
	s, err := valkeyrie.NewStore(context.Background(), boltdb.StoreName,
		[]string{path}, &boltdb.Config{Bucket: "test", PersistConnection: true})
	if err != nil {
		t.Fatalf("boltdb: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// fakeVerifier accepts the tokens it was given, as the claims it was
// given, and nothing else.
type fakeVerifier struct {
	mu     sync.Mutex
	tokens map[string]oidc.Claims
}

func (f *fakeVerifier) Verify(_ context.Context, raw string) (oidc.Claims, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.tokens[raw]
	if !ok {
		return oidc.Claims{}, oidc.ErrInvalid
	}
	return c, nil
}

// rules stands in for the `_irc` stack: it gets each event's facts and
// returns the verdict (@irc.res.*), or an error as Emit would.
type rules func(facts map[string]any) (map[string]any, error)

// allowLogins is the smallest stack that lets anyone talk: sign-ins for
// "chat-app" and JOINs allowed, and nothing else said.
func allowLogins(facts map[string]any) (map[string]any, error) {
	if (facts["cmd"] == "LOGIN" && facts["aud"] == "chat-app") || facts["cmd"] == "JOIN" {
		return map[string]any{"action": "allow"}, nil
	}
	return nil, nil
}

type harness struct {
	t      *testing.T
	srv    *server
	verify *fakeVerifier
	logs   *observer.ObservedLogs
	ctx    context.Context

	// What a node is built from, for more nodes (cluster_test.go).
	kvs  store.Store // the KV store underneath env.KV
	env  tcp.Env
	cfg  settings
	zlog *zap.Logger
	hub  *hub

	rules atomic.Value // rules

	saysWhy sync.Once // resume_test.go: a failed test is told why a connection wasn't handed on

	mu     sync.Mutex
	events []string // every event's facts, as JSON
	fuel   atomic.Int64
	n      atomic.Int32
}

func newHarness(t *testing.T, tune func(*settings)) *harness {
	t.Helper()
	return newHarnessWith(t, tune, nil)
}

// newHarnessWith is newHarness whose nodes reach the KV store through wrap.
func newHarnessWith(t *testing.T, tune func(*settings), wrap func(store.Store) store.Store) *harness {
	t.Helper()
	store := testStore(t)
	if wrap != nil {
		store = wrap(store)
	}
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "notebook.db")+"?mode=rwc&_journal_mode=WAL&_busy_timeout=15000&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	nb := notebook.NewStore(db, registry.SQLite)
	if err := nb.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}

	core, logs := observer.New(zapcore.DebugLevel)
	cfg := settings{
		pingInterval: time.Minute, pingTimeout: time.Minute, registerTimeout: time.Minute,
		sendQ: 256, historyTTL: time.Hour, fillWait: 50 * time.Millisecond, maxLogins: 3,
		limits: defaultLimits, roomSets: testRoomSets,
	}
	if tune != nil {
		tune(&cfg)
	}
	h := &harness{t: t, verify: &fakeVerifier{tokens: map[string]oidc.Claims{}}, logs: logs}
	env := tcp.Env{Name: Name, Limits: tcp.Limits{RespTimeout: 2 * time.Second}, Logger: zap.New(core),
		Notebook: nb, KV: kvstore.New(store, 0, 0)}
	h.env, h.cfg, h.zlog, h.kvs = env, cfg, zap.New(core), store
	h.srv = newServer(zap.New(core), cfg, env, h.verify)
	h.rules.Store(rules(allowLogins))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.ctx = ctx
	return h
}

func (h *harness) setRules(r rules) { h.rules.Store(r) }

// token makes an id_token the verifier accepts, for (sub, aud).
func (h *harness) token(sub, aud string) string {
	tok := "eyJ." + base64.RawURLEncoding.EncodeToString([]byte(sub+"/"+aud)) + ".sig-" + sub
	h.verify.mu.Lock()
	h.verify.tokens[tok] = oidc.Claims{Issuer: testIssuer, Subject: sub, Audience: aud, Expiry: time.Now().Add(time.Hour)}
	h.verify.mu.Unlock()
	return tok
}

func (h *harness) emit(_ context.Context, ev tcp.Event) (event.DispatchResult, error) {
	b, _ := json.Marshal(ev.Facts)
	h.mu.Lock()
	h.events = append(h.events, string(b))
	h.mu.Unlock()
	if ev.Body != nil {
		h.t.Errorf("an irc event carried a body: %q", ev.Body)
	}
	res, err := h.rules.Load().(rules)(ev.Facts)
	if err != nil {
		return event.DispatchResult{}, err
	}
	raw := "{}"
	for k, v := range res {
		raw, _ = sjson.Set(raw, "_txc.irc.res."+k, v)
	}
	return event.DispatchResult{Payload: event.Payload{Raw: raw, Type: event.JSON}, Tenant: "t1", Stack: "chat/_irc"}, nil
}

// eventsWith returns the facts of every event whose cmd is cmd.
func (h *harness) eventsWith(cmd string) []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []map[string]any
	for _, e := range h.events {
		var m map[string]any
		_ = json.Unmarshal([]byte(e), &m)
		if m["cmd"] == cmd {
			out = append(out, m)
		}
	}
	return out
}

// testClient is the far end of one connection.
type testClient struct {
	t    *testing.T
	name string
	conn net.Conn
	r    *bufio.Reader
	done chan error
}

// dial opens a connection to the handler, as the head would hand it one.
func (h *harness) dial(name string) *testClient {
	h.t.Helper()
	return h.dialTo(h.srv, name)
}

// dialTo opens a connection to one node's handler.
func (h *harness) dialTo(srv *server, name string) *testClient {
	h.t.Helper()
	srvEnd, cliEnd := net.Pipe()
	rc := tcp.RoutedConn{
		Conn: srvEnd, RID: name + "-" + string(rune('a'+h.n.Add(1))), Listener: "irc",
		Tenant: "t1", Stack: "chat/_irc", Host: "chat.example",
		Emit: h.emit, AddFuel: func(f int64) { h.fuel.Add(f) },
	}
	c := &testClient{t: h.t, name: name, conn: cliEnd, r: bufio.NewReader(cliEnd), done: make(chan error, 1)}
	go func() {
		err := srv.ServeConn(h.ctx, rc)
		_ = srvEnd.Close() // the head closes the socket when ServeConn returns
		c.done <- err
	}()
	h.t.Cleanup(func() { _ = cliEnd.Close() })
	return c
}

func (c *testClient) send(lines ...string) {
	c.t.Helper()
	for _, l := range lines {
		_ = c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.conn.Write([]byte(l + "\r\n")); err != nil {
			c.t.Fatalf("%s: write %q: %v", c.name, l, err)
		}
	}
}

// line reads the next line, or fails the test after a while.
func (c *testClient) line() string {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	l, err := c.r.ReadString('\n')
	if err != nil {
		c.t.Fatalf("%s: read: %v", c.name, err)
	}
	return strings.TrimRight(l, "\r\n")
}

// expect reads until a line contains want, and returns it; it fails if
// any line before it contains a word of none.
func (c *testClient) expect(want string, none ...string) string {
	c.t.Helper()
	for {
		l := c.line()
		for _, n := range none {
			if strings.Contains(l, n) {
				c.t.Fatalf("%s: got %q before %q", c.name, l, want)
			}
		}
		if strings.Contains(l, want) {
			return l
		}
	}
}

// quiet checks nothing arrives for a moment.
func (c *testClient) quiet() {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if l, err := c.r.ReadString('\n'); err == nil {
		c.t.Fatalf("%s: expected nothing, got %q", c.name, strings.TrimRight(l, "\r\n"))
	}
}

// closed checks the server hung up.
func (c *testClient) closed() {
	c.t.Helper()
	for {
		_ = c.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := c.r.ReadString('\n'); err != nil {
			return
		}
	}
}

// plain is a SASL PLAIN response, chunked as a client sends it.
func plain(nick, token string) []string {
	enc := base64.StdEncoding.EncodeToString([]byte(nick + "\x00" + nick + "\x00" + token))
	var out []string
	for len(enc) >= 400 {
		out = append(out, "AUTHENTICATE "+enc[:400])
		enc = enc[400:]
	}
	if enc == "" {
		return append(out, "AUTHENTICATE +")
	}
	return append(out, "AUTHENTICATE "+enc)
}

// signIn runs registration the way a client on irc-go's ircevent does: CAP LS 302, one CAP REQ per capability, NICK, USER, SASL PLAIN,
// CAP END. caps are requested on top of sasl.
func (c *testClient) signIn(nick, token string, caps ...string) string {
	c.t.Helper()
	c.send("CAP LS 302")
	for _, cp := range append([]string{"sasl"}, caps...) {
		c.send("CAP REQ " + cp)
	}
	c.send("NICK "+nick, "USER "+nick+" s e :chat")
	c.expect("CAP * LS")
	for range append([]string{"sasl"}, caps...) {
		c.expect("CAP ")
	}
	c.send("AUTHENTICATE PLAIN")
	c.expect("AUTHENTICATE +")
	c.send(plain(nick, token)...)
	logged := c.expect(" 900 ")
	c.expect(" 903 ")
	c.send("CAP END")
	c.expect(" 001 ")
	c.expect(" 422 ")
	return logged
}

func (c *testClient) join(channel string) {
	c.t.Helper()
	c.send("JOIN " + channel)
	c.expect(" 366 ")
}
