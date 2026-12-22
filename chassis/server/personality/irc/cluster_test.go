package irc

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kvtools/valkeyrie/store"
	kvstore "github.com/loremlabs/thanks-computer/chassis/kv"
	"go.uber.org/zap"
)

// hub is the relay for nodes in one test process: each node's frames go
// to every other node, in order, unless the test says to drop or hold
// them. Like a real bus, it never blocks a publisher.
type hub struct {
	mu    sync.Mutex
	nodes map[string]*hubNode // by origin
	rule  func(from, to string, fr frame) hubVerdict
	held  []hubFrame
}

type hubVerdict int

const (
	pass hubVerdict = iota
	drop
	hold
)

type hubFrame struct {
	to     *hubNode
	tenant string
	b      []byte
}

type hubNode struct {
	h    *hub
	cfg  RelayConfig
	q    chan hubFrame
	done chan struct{}
	once sync.Once
}

func newHub() *hub { return &hub{nodes: map[string]*hubNode{}} }

func (h *hub) open(cfg RelayConfig) (Relay, error) {
	n := &hubNode{h: h, cfg: cfg, q: make(chan hubFrame, 4096), done: make(chan struct{})}
	h.mu.Lock()
	h.nodes[cfg.Origin] = n
	h.mu.Unlock()
	go func() {
		for {
			select {
			case f := <-n.q:
				n.cfg.Deliver(f.tenant, f.b)
			case <-n.done:
				return
			}
		}
	}()
	return n, nil
}

func (n *hubNode) Publish(tenant string, b []byte) { n.h.publish(n.cfg.Origin, tenant, b) }

func (n *hubNode) Close() error {
	n.h.cut(n.cfg.Origin)
	n.once.Do(func() { close(n.done) })
	return nil
}

func (h *hub) publish(from, tenant string, b []byte) {
	var fr frame
	_ = json.Unmarshal(b, &fr)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.nodes[from] == nil {
		return // cut off
	}
	for origin, n := range h.nodes {
		if origin == from {
			continue
		}
		v := pass
		if h.rule != nil {
			v = h.rule(from, origin, fr)
		}
		switch v {
		case drop:
		case hold:
			h.held = append(h.held, hubFrame{to: n, tenant: tenant, b: b})
		default:
			select {
			case n.q <- hubFrame{tenant: tenant, b: b}:
			default: // a slow consumer loses frames
			}
		}
	}
}

func (h *hub) setRule(r func(from, to string, fr frame) hubVerdict) {
	h.mu.Lock()
	h.rule = r
	h.mu.Unlock()
}

// release delivers the held frames, last first.
func (h *hub) release() {
	h.mu.Lock()
	held := h.held
	h.held = nil
	h.mu.Unlock()
	for _, f := range slices.Backward(held) {
		f.to.q <- hubFrame{tenant: f.tenant, b: f.b}
	}
}

// cut takes a node off the bus: it neither sends nor receives.
func (h *hub) cut(origin string) {
	h.mu.Lock()
	delete(h.nodes, origin)
	h.mu.Unlock()
}

// missed tells a node the bus may have lost frames for it.
func (h *hub) missed(s *server) {
	h.mu.Lock()
	n := h.nodes[s.cl.inst]
	h.mu.Unlock()
	n.cfg.Missed()
}

// clusterSettings are fast clocks for presence in tests. KV keeps expiry
// in whole seconds, so a lease is no shorter than 2s.
func clusterSettings(s *settings) {
	s.leaseTTL, s.leaseEvery = 2*time.Second, 200*time.Millisecond
	s.resyncEvery, s.syncRetry, s.settle = time.Hour, 50*time.Millisecond, 100*time.Millisecond
	s.snapTTL, s.snapEvery = time.Hour, time.Hour
	s.fillWait = 50 * time.Millisecond
}

// newClusterHarness is two nodes sharing one KV store, one notebook store
// and the hub: what several txco nodes share in production.
func newClusterHarness(t *testing.T) (h *harness, a, b *server) {
	h = newHarness(t, clusterSettings)
	h.env.KVShared = true
	h.env.NotebookShared = true
	h.hub = newHub()
	return h, h.addNode("node-a"), h.addNode("node-b")
}

func (h *harness) addNode(name string) *server {
	h.t.Helper()
	s := newServer(h.zlog.With(zap.String("node", name)), h.cfg, h.env, h.verify)
	if _, err := newCluster(s, h.hub.open, name, h.env.KV); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(s.cl.stop)
	return s
}

// cuttable is one node's way to the shared KV store, which can be cut, as
// a node partitioned from Redis is: every call fails until it is back.
type cuttable struct {
	store.Store
	cut atomic.Bool
}

var errKVCut = errors.New("kv: unreachable from this node")

func (c *cuttable) Put(ctx context.Context, k string, v []byte, o *store.WriteOptions) error {
	if c.cut.Load() {
		return errKVCut
	}
	return c.Store.Put(ctx, k, v, o)
}

func (c *cuttable) Get(ctx context.Context, k string, o *store.ReadOptions) (*store.KVPair, error) {
	if c.cut.Load() {
		return nil, errKVCut
	}
	return c.Store.Get(ctx, k, o)
}

func (c *cuttable) Delete(ctx context.Context, k string) error {
	if c.cut.Load() {
		return errKVCut
	}
	return c.Store.Delete(ctx, k)
}

func (c *cuttable) Exists(ctx context.Context, k string, o *store.ReadOptions) (bool, error) {
	if c.cut.Load() {
		return false, errKVCut
	}
	return c.Store.Exists(ctx, k, o)
}

func (c *cuttable) List(ctx context.Context, dir string, o *store.ReadOptions) ([]*store.KVPair, error) {
	if c.cut.Load() {
		return nil, errKVCut
	}
	return c.Store.List(ctx, dir, o)
}

func (c *cuttable) AtomicPut(ctx context.Context, k string, v []byte, prev *store.KVPair, o *store.WriteOptions) (bool, *store.KVPair, error) {
	if c.cut.Load() {
		return false, nil, errKVCut
	}
	return c.Store.AtomicPut(ctx, k, v, prev, o)
}

func (c *cuttable) AtomicDelete(ctx context.Context, k string, prev *store.KVPair) (bool, error) {
	if c.cut.Load() {
		return false, errKVCut
	}
	return c.Store.AtomicDelete(ctx, k, prev)
}

// addCuttableNode is addNode with a way to KV of its own, which the test
// can cut.
func (h *harness) addCuttableNode(name string) (*server, *cuttable) {
	h.t.Helper()
	c := &cuttable{Store: h.kvs}
	env := h.env
	env.KV = kvstore.New(c, 0, 0)
	s := newServer(h.zlog.With(zap.String("node", name)), h.cfg, env, h.verify)
	if _, err := newCluster(s, h.hub.open, name, env.KV); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(s.cl.stop)
	return s, c
}

// crash stops a node the hard way: off the bus, its lease no longer
// renewed, its connections dropped without a word to anyone.
func (h *harness) crash(s *server) {
	s.cl.draining.Store(true)
	s.cl.stop()
	h.hub.cut(s.cl.inst)
	s.mu.Lock()
	for c := range s.clients {
		_ = c.rc.Conn.Close()
	}
	s.mu.Unlock()
}

// written waits until a node's snapshot for the tenant is current.
func (h *harness) written(s *server) {
	h.t.Helper()
	n := s.network("t1")
	for range 200 {
		n.mu.Lock()
		done := !n.snap.dirty && !n.snap.writing
		n.mu.Unlock()
		if done {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatal("the snapshot was never written")
}

// quietFor checks nothing arrives for d.
func (c *testClient) quietFor(d time.Duration) {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(d))
	if l, err := c.r.ReadString('\n'); err == nil {
		c.t.Fatalf("%s: expected nothing, got %q", c.name, strings.TrimRight(l, "\r\n"))
	}
}

// TestTwoNodesChat — the same network on two nodes: who is in a channel,
// and what is said in it, whichever node each person is on.
func TestTwoNodesChat(t *testing.T) {
	h, a, b := newClusterHarness(t)
	alice := h.dialTo(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"), "echo-message", "message-tags")
	alice.join("#lobby")
	h.written(a)

	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"), "message-tags")
	bob.send("JOIN #lobby")
	bob.expect("bob!bob@user/bob JOIN #lobby")
	bob.expect("353 bob = #lobby :alice bob")
	bob.expect(" 366 ")
	alice.expect("bob!bob@user/bob JOIN #lobby")

	alice.send("PRIVMSG #lobby :hello from a")
	alice.expect("PRIVMSG #lobby :hello from a")
	got := bob.expect("alice!alice@user/alice PRIVMSG #lobby :hello from a")
	bob.send("PRIVMSG #lobby :hello from b")
	alice.expect("bob!bob@user/bob PRIVMSG #lobby :hello from b")
	if !strings.Contains(got, "-1 :") {
		t.Errorf("first message's msgid isn't seq 1: %q", got)
	}

	// One log: history on either node is the same.
	bob.send("CHATHISTORY LATEST #lobby * 10")
	bob.expect("PRIVMSG #lobby :hello from a")
	bob.expect("PRIVMSG #lobby :hello from b")

	bob.send("PART #lobby :later")
	alice.expect("bob!bob@user/bob PART #lobby :later")
	bob.send("QUIT :bye")
	alice.quiet() // bob had left every channel alice is in
}

// TestAccountPresenceAcrossNodes — an account with a connection on each
// node is one presence: others hear it join once, and leave once, when
// its last connection goes.
func TestAccountPresenceAcrossNodes(t *testing.T) {
	h, a, b := newClusterHarness(t)
	bob := h.dialTo(a, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")

	a1 := h.dialTo(a, "alice-1")
	a1.signIn("alice", h.token("a", "chat-app"))
	a1.join("#lobby")
	bob.expect("alice!alice@user/alice JOIN #lobby")

	a2 := h.dialTo(b, "alice-2")
	a2.signIn("alice", h.token("a", "chat-app"))
	a2.send("JOIN #lobby")
	a2.expect("353 alice = #lobby :alice bob")
	bob.quietFor(200 * time.Millisecond) // a second connection: nothing to see

	a1.send("QUIT :first one")
	a1.closed()
	bob.quietFor(200 * time.Millisecond) // still here, on the other node

	a2.send("PART #lobby :off to work")
	bob.expect("alice!alice@user/alice PART #lobby :off to work")

	a2.send("JOIN #lobby")
	bob.expect("alice!alice@user/alice JOIN #lobby")
	a2.send("QUIT :done")
	bob.expect("alice!alice@user/alice QUIT :Quit: done")
}

// TestCrashedNodeIsReaped — a node that dies says nothing; its lease runs
// out, and the others see its people leave.
func TestCrashedNodeIsReaped(t *testing.T) {
	h, a, b := newClusterHarness(t)
	alice := h.dialTo(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")

	start := time.Now()
	h.crash(a)
	bob.expect("alice!alice@user/alice QUIT :" + lostWhy)
	if d := time.Since(start); d < 500*time.Millisecond {
		t.Errorf("reaped after %v, before the lease (%v) could have run out", d, h.cfg.leaseTTL)
	}
}

// TestDrainLosesNobody — a node draining for a restart says goodbye to its
// clients; one that reconnects to another node before its old node's lease
// runs out is never seen to leave.
func TestDrainLosesNobody(t *testing.T) {
	h, a, b := newClusterHarness(t)
	alice := h.dialTo(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	carol := h.dialTo(a, "carol")
	carol.signIn("carol", h.token("c", "chat-app"))
	carol.join("#lobby")
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	go func() { _ = a.Drain(ctx) }()
	// Whichever goes first, the other isn't told: both are leaving node a,
	// and either may be back through another node.
	alice.expect("ERROR :Closing link: Server restarting", " QUIT ", " PART ")
	alice.closed()

	again := h.dialTo(b, "alice-again")
	again.signIn("alice", h.token("a", "chat-app"))
	again.join("#lobby")
	carol.expect("ERROR :Closing link: Server restarting", " QUIT ", " PART ")

	// alice came back; carol didn't, and is seen to go when the lease ends.
	// (again reads it too: on a net.Pipe an unread write blocks, and fails
	// the connection when the write deadline passes.)
	bob.expect("carol!carol@user/carol QUIT :"+lostWhy, "alice!alice@user/alice")
	again.expect("carol!carol@user/carol QUIT :"+lostWhy, "alice!alice@user/alice")
	bob.quietFor(h.cfg.leaseTTL)
}

// TestRelayLosesAndReordersFrames — the relay is best effort: a lost or
// late frame costs latency, never a message or a presence.
func TestRelayLosesAndReordersFrames(t *testing.T) {
	h, a, b := newClusterHarness(t)
	alice := h.dialTo(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	aInst := a.cl.inst

	textIs := func(fr frame, text string) bool {
		var s said
		return fr.Kind == frameMsg && json.Unmarshal(fr.Data, &s) == nil && s.Text == text
	}

	// A lost message is read from the log once the next one shows the gap.
	h.hub.setRule(func(from, _ string, fr frame) hubVerdict {
		if from == aInst && textIs(fr, "one") {
			return drop
		}
		return pass
	})
	alice.send("PRIVMSG #lobby :one", "PRIVMSG #lobby :two")
	bob.expect("PRIVMSG #lobby :one", "two")
	bob.expect("PRIVMSG #lobby :two")

	// Frames that arrive backwards are heard in order.
	h.hub.setRule(func(from, _ string, fr frame) hubVerdict {
		if from == aInst && fr.Kind == frameMsg {
			return hold
		}
		return pass
	})
	alice.send("PRIVMSG #lobby :three", "PRIVMSG #lobby :four")
	alice.quiet()
	h.hub.release()
	bob.expect("PRIVMSG #lobby :three", "four")
	bob.expect("PRIVMSG #lobby :four")

	// A lost presence frame is recovered from the snapshot once a later
	// one shows the gap.
	h.hub.setRule(func(from, _ string, fr frame) hubVerdict {
		if from == aInst && fr.Kind == frameConn && fr.Conn.Account == "carol" && len(fr.Conn.Channels) > 0 {
			return drop
		}
		return pass
	})
	carol := h.dialTo(a, "carol")
	carol.signIn("carol", h.token("c", "chat-app"))
	carol.join("#lobby")
	dave := h.dialTo(a, "dave")
	dave.signIn("dave", h.token("d", "chat-app"))
	bob.expect("carol!carol@user/carol JOIN #lobby")

	// Lost with nothing after it: the relay says it may have lost frames
	// (it reconnected), and the node re-reads presence and the log.
	h.hub.setRule(func(from, _ string, fr frame) hubVerdict {
		if from == aInst {
			return drop
		}
		return pass
	})
	dave.join("#lobby")
	alice.send("PRIVMSG #lobby :while you were out")
	alice.expect("dave!dave@user/dave JOIN #lobby") // a's own members hear at once
	bob.quiet()
	h.hub.setRule(nil)
	h.hub.missed(b)
	bob.expect("dave!dave@user/dave JOIN #lobby")
	bob.expect("PRIVMSG #lobby :while you were out")
}

// TestActivatingReadsWhoIsElsewhere — a node's first connection to a
// network brings the other nodes' people with it, and a node with nobody
// on a network keeps nothing about it.
func TestActivatingReadsWhoIsElsewhere(t *testing.T) {
	h, a, b := newClusterHarness(t)
	alice := h.dialTo(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	alice.join("#den")
	h.written(a)

	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.send("JOIN #den")
	bob.expect("353 bob = #den :alice bob")
	bob.send("QUIT :bye")
	bob.closed()

	n := b.network("t1")
	for range 100 {
		n.mu.Lock()
		empty := !n.active && len(n.peers) == 0 && len(n.inChan) == 0 && len(n.onNet) == 0
		n.mu.Unlock()
		if empty {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Error("a node with no connections kept the other nodes' presence")
}

// TestNodeCutOffFromKVComesBack — a node that can't reach KV for longer
// than its lease is counted dead by the others while it is still serving,
// so they see its people go. Once it reaches KV again it puts itself back,
// and they see them return at once, not at the next periodic resync.
func TestNodeCutOffFromKVComesBack(t *testing.T) {
	h := newHarness(t, clusterSettings)
	h.env.KVShared, h.env.NotebookShared = true, true
	h.hub = newHub()
	a, kvA := h.addCuttableNode("node-a")
	b := h.addNode("node-b")
	alice := h.dialTo(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	h.written(a)

	kvA.cut.Store(true)
	bob.expect("alice!alice@user/alice QUIT :" + lostWhy)
	kvA.cut.Store(false)
	bob.expect("alice!alice@user/alice JOIN #lobby")

	// alice was served all along, and still is.
	alice.send("PRIVMSG #lobby :still here")
	bob.expect("PRIVMSG #lobby :still here")
}

// hashStore is the hashes a store offers chassis/kv (kv.hasher).
type hashStore interface {
	HashRead(ctx context.Context, keys, fields, lens []string) ([][]byte, []int, error)
	HashAdd(ctx context.Context, key, field string, value []byte, max int, counted []string) (int, error)
	HashMove(ctx context.Context, from, fromField, to, toField string, value []byte) (bool, error)
	HashSet(ctx context.Context, key string, fields []string, values [][]byte) error
	HashDel(ctx context.Context, key string, fields []string) (int, error)
	HashScan(ctx context.Context, key, cursor string, limit int) ([]string, [][]byte, string, error)
	HashDrop(ctx context.Context, keys []string) error
}

func (c *cuttable) hashes() (hashStore, error) {
	if c.cut.Load() {
		return nil, errKVCut
	}
	return c.Store.(hashStore), nil
}

func (c *cuttable) HashRead(ctx context.Context, keys, fields, lens []string) ([][]byte, []int, error) {
	h, err := c.hashes()
	if err != nil {
		return nil, nil, err
	}
	return h.HashRead(ctx, keys, fields, lens)
}

func (c *cuttable) HashAdd(ctx context.Context, key, field string, value []byte, max int, counted []string) (int, error) {
	h, err := c.hashes()
	if err != nil {
		return 0, err
	}
	return h.HashAdd(ctx, key, field, value, max, counted)
}

func (c *cuttable) HashMove(ctx context.Context, from, fromField, to, toField string, value []byte) (bool, error) {
	h, err := c.hashes()
	if err != nil {
		return false, err
	}
	return h.HashMove(ctx, from, fromField, to, toField, value)
}

func (c *cuttable) HashSet(ctx context.Context, key string, fields []string, values [][]byte) error {
	h, err := c.hashes()
	if err != nil {
		return err
	}
	return h.HashSet(ctx, key, fields, values)
}

func (c *cuttable) HashDel(ctx context.Context, key string, fields []string) (int, error) {
	h, err := c.hashes()
	if err != nil {
		return 0, err
	}
	return h.HashDel(ctx, key, fields)
}

func (c *cuttable) HashScan(ctx context.Context, key, cursor string, limit int) ([]string, [][]byte, string, error) {
	h, err := c.hashes()
	if err != nil {
		return nil, nil, "", err
	}
	return h.HashScan(ctx, key, cursor, limit)
}

func (c *cuttable) HashDrop(ctx context.Context, keys []string) error {
	h, err := c.hashes()
	if err != nil {
		return err
	}
	return h.HashDrop(ctx, keys)
}
