package surface

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// fabric is a relay between hubs in one process. Each node's messages are
// delivered in order, off the sender's goroutine, as a real relay's are;
// drop chooses messages to lose.
type fabric struct {
	mu    sync.Mutex
	nodes map[string]chan Message
	drop  func(to string, m Message) bool
	sent  []Message
}

func newFabric() *fabric { return &fabric{nodes: map[string]chan Message{}} }

func (f *fabric) open(cfg RelayConfig) (Relay, error) {
	ch := make(chan Message, 4096)
	f.mu.Lock()
	f.nodes[cfg.NodeID] = ch
	f.mu.Unlock()
	go func() {
		for m := range ch {
			cfg.Deliver(m)
		}
	}()
	return fabricRelay{f}, nil
}

func (f *fabric) lose(drop func(to string, m Message) bool) {
	f.mu.Lock()
	f.drop = drop
	f.mu.Unlock()
}

// count is how many messages of a kind were sent to a node.
func (f *fabric) count(to string, kind byte) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, m := range f.sent {
		if m.Kind == kind && m.Share == to {
			n++
		}
	}
	return n
}

type fabricRelay struct{ f *fabric }

func (r fabricRelay) Send(node string, m Message) {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	if r.f.drop != nil && r.f.drop(node, m) {
		return
	}
	logged := m
	logged.Share = node // count() reads who it was for
	r.f.sent = append(r.f.sent, logged)
	if ch := r.f.nodes[node]; ch != nil {
		select {
		case ch <- m:
		default:
		}
	}
}

func (fabricRelay) Close() error { return nil }

// twoNodes is two hubs with one directory and a relay between them.
func twoNodes(t *testing.T, lim Limits) (f *fabric, a, b *Hub) {
	t.Helper()
	store := newMemStore()
	f = newFabric()
	a, b = newHub(t, store, "a", lim), newHub(t, store, "b", lim)
	for _, h := range []*Hub{a, b} {
		if err := h.UseRelay(f.open); err != nil {
			t.Fatal(err)
		}
	}
	return f, a, b
}

// TestAcrossNodes: a watcher on another node gets every frame, in order,
// and the one sharing is told of them like any other. A node whose
// watchers have gone is sent no more.
func TestAcrossNodes(t *testing.T) {
	f, a, b := twoNodes(t, Limits{KeyEvery: time.Millisecond, Refresh: time.Hour, QueueFrames: 64})
	pub := mustShare(t, a, shareGrant("matt"))
	pr := read(pub)
	pr.want(t, true, `{"type":"watchers","nicks":[]}`)

	pat := mustWatch(t, b, watchGrant("pat", "matt"))
	rp := read(pat)
	pr.want(t, true, `{"type":"watchers","nicks":["pat"]}`)
	pr.want(t, true, `{"type":"keyframe"}`)
	alex := mustWatch(t, a, watchGrant("alex", "matt"))
	ra := read(alex)
	pr.want(t, true, `{"type":"watchers","nicks":["alex","pat"]}`)
	pr.want(t, true, `{"type":"keyframe"}`)
	for i := range 30 {
		if _, err := pub.Write([]byte(fmt.Sprintf("frame-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 30 {
		rp.want(t, false, fmt.Sprintf("frame-%d", i))
		ra.want(t, false, fmt.Sprintf("frame-%d", i))
	}

	// A second account on the other node, then both of its watchers go.
	sam := mustWatch(t, b, watchGrant("sam", "matt"))
	pr.want(t, true, `{"type":"watchers","nicks":["alex","pat","sam"]}`)
	pr.want(t, true, `{"type":"keyframe"}`)
	_ = pat.Close()
	pr.want(t, true, `{"type":"watchers","nicks":["alex","sam"]}`)
	_ = sam.Close()
	pr.want(t, true, `{"type":"watchers","nicks":["alex"]}`)
	before := f.count("b", MsgFrame)
	_, _ = pub.Write([]byte("only for this node"))
	ra.want(t, false, "only for this node")
	time.Sleep(50 * time.Millisecond)
	if after := f.count("b", MsgFrame); after != before {
		t.Fatalf("%d frames were sent to a node with nobody watching", after-before)
	}

	// The share ending is told to a node watching it at once: it doesn't
	// wait to find the directory entry gone.
	pat = mustWatch(t, b, watchGrant("pat", "matt"))
	rp = read(pat)
	pr.want(t, true, `{"type":"watchers","nicks":["alex","pat"]}`)
	_ = pub.Close()
	rp.ended(t)
	if got := pat.ExitReason(); got != ReasonEnded {
		t.Errorf("the far watcher's reason is %q", got)
	}
}

// TestNotListedNotSent: a node is sent frames only while the publisher's
// node has it listed, and so only while the one sharing has been told. If
// its word is lost, its watchers get nothing until it says so again.
func TestNotListedNotSent(t *testing.T) {
	f, a, b := twoNodes(t, Limits{KeyEvery: time.Millisecond, Refresh: 30 * time.Millisecond})
	f.lose(func(_ string, m Message) bool { return m.Kind == MsgInterest })
	pub := mustShare(t, a, shareGrant("matt"))
	pr := read(pub)
	pr.want(t, true, `{"type":"watchers","nicks":[]}`)
	pat := mustWatch(t, b, watchGrant("pat", "matt"))
	rp := read(pat)
	for i := range 5 {
		_, _ = pub.Write([]byte(fmt.Sprintf("unseen-%d", i)))
	}
	rp.quiet(t, 100*time.Millisecond)
	pr.quiet(t, 10*time.Millisecond)
	if n := f.count("b", MsgFrame); n != 0 {
		t.Fatalf("%d frames were sent to a node that isn't listed", n)
	}

	f.lose(nil)
	pr.want(t, true, `{"type":"watchers","nicks":["pat"]}`)
	pr.want(t, true, `{"type":"keyframe"}`)
	_, _ = pub.Write([]byte("seen"))
	rp.want(t, false, "seen")
}

// TestLostFrame: a frame the relay loses is noticed by the watcher's node,
// which starts its watchers again and asks for a keyframe; so is the relay
// saying it may have lost something.
func TestLostFrame(t *testing.T) {
	f, a, b := twoNodes(t, Limits{KeyEvery: time.Millisecond, Refresh: time.Hour})
	pub := mustShare(t, a, shareGrant("matt"))
	pr := read(pub)
	pr.want(t, true, `{"type":"watchers","nicks":[]}`)
	pat := mustWatch(t, b, watchGrant("pat", "matt"))
	rp := read(pat)
	pr.want(t, true, `{"type":"watchers","nicks":["pat"]}`)
	pr.want(t, true, `{"type":"keyframe"}`)
	_, _ = pub.Write([]byte("one"))
	rp.want(t, false, "one")

	f.lose(func(_ string, m Message) bool { return m.Kind == MsgFrame && string(m.Data) == "two" })
	_, _ = pub.Write([]byte("two"))
	_, _ = pub.Write([]byte("three"))
	rp.want(t, true, `{"type":"resync"}`)
	rp.want(t, false, "three")
	pr.want(t, true, `{"type":"keyframe"}`)

	b.missed()
	rp.want(t, true, `{"type":"resync"}`)
	pr.want(t, true, `{"type":"keyframe"}`)
}

// TestPublisherNodeLost: when the publisher's node goes without a word,
// its watchers elsewhere are told the share was lost once its directory
// entry is gone.
func TestPublisherNodeLost(t *testing.T) {
	f, a, b := twoNodes(t, Limits{Refresh: 30 * time.Millisecond})
	mustShare(t, a, shareGrant("matt"))
	pat := mustWatch(t, b, watchGrant("pat", "matt"))
	rp := read(pat)
	f.lose(func(string, Message) bool { return true }) // nothing it says gets out
	a.Close()
	rp.ended(t)
	if got := pat.ExitReason(); got != ReasonLost {
		t.Errorf("the watcher's reason is %q", got)
	}
}

// TestReplacedFromAnotherNode: the account shares again from another
// node. Watchers of the old share, wherever they are, are told it ended,
// and can watch the new one.
func TestReplacedFromAnotherNode(t *testing.T) {
	_, a, b := twoNodes(t, Limits{KeyEvery: time.Millisecond, Refresh: 30 * time.Millisecond})
	old := mustShare(t, a, shareGrant("matt"))
	local := mustWatch(t, a, watchGrant("alex", "matt"))
	far := mustWatch(t, b, watchGrant("pat", "matt"))
	rl, rf := read(local), read(far)

	next := mustShare(t, b, shareGrant("matt"))
	rl.ended(t)
	rf.ended(t)
	if old.ExitReason() != ReasonReplaced || local.ExitReason() != ReasonEnded || far.ExitReason() != ReasonEnded {
		t.Fatalf("reasons: sharer %q, near watcher %q, far watcher %q", old.ExitReason(), local.ExitReason(), far.ExitReason())
	}
	again := mustWatch(t, a, watchGrant("alex", "matt"))
	ra := read(again)
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, _ = next.Write([]byte("new"))
		select {
		case f := <-ra.ch:
			if string(f.data) == "new" {
				return
			}
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("the new share's frames never reached a watcher on the other node")
		}
	}
}

// TestWatchersAcrossNodesAreLimited: the limit on a share's watchers
// counts those on other nodes; one too many is turned away with a reason.
func TestWatchersAcrossNodesAreLimited(t *testing.T) {
	_, a, b := twoNodes(t, Limits{Watchers: 1, Refresh: time.Hour})
	mustShare(t, a, shareGrant("matt"))
	mustWatch(t, a, watchGrant("alex", "matt"))
	pat := mustWatch(t, b, watchGrant("pat", "matt"))
	read(pat).ended(t)
	if got := pat.ExitReason(); got != ReasonFull {
		t.Errorf("the watcher too many was told %q", got)
	}
}

// TestNoRelayNoMirror: a node that isn't connected to the others can't
// watch what one of them publishes, and says the share isn't there.
func TestNoRelayNoMirror(t *testing.T) {
	store := newMemStore()
	a, b := newHub(t, store, "a", Limits{}), newHub(t, store, "b", Limits{})
	mustShare(t, a, shareGrant("matt"))
	if _, err := b.Watch(context.Background(), watchGrant("pat", "matt")); !errors.Is(err, ErrNotSharing) {
		t.Fatalf("watching across nodes with no relay: %v", err)
	}
	if err := b.OpenRelay("no-such-backend"); err == nil {
		t.Error("a relay backend that isn't registered opened")
	}
}

// saidGrants records what the hub tells whoever grants shares.
type saidGrants struct {
	mu   sync.Mutex
	said []string
}

func (g *saidGrants) Redeem(context.Context, string, string) (Grant, error) {
	return Grant{}, ErrNoGrant
}

func (g *saidGrants) Watch(context.Context, Grant, func(string)) (func(), error) {
	return func() {}, nil
}

func (g *saidGrants) Shared(gr Grant, on bool) {
	g.mu.Lock()
	g.said = append(g.said, fmt.Sprintf("%s %s %s %d %v", gr.Tenant, gr.Room, gr.Account, gr.Gen, on))
	g.mu.Unlock()
}

func (g *saidGrants) take() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	said := g.said
	g.said = nil
	return said
}

// TestSharedIsAnnounced: the hub says when a share begins and when it
// stops, however it stops, on the node that publishes it and no other.
// A share the same account replaces has not stopped: the new one is said
// to have begun, and only its end is the end.
func TestSharedIsAnnounced(t *testing.T) {
	_, a, b := twoNodes(t, Limits{KeyEvery: time.Millisecond, Refresh: time.Hour})
	ga, gb := &saidGrants{}, &saidGrants{}
	a.SetGrants(ga)
	b.SetGrants(gb)
	want := func(what string, g *saidGrants, said ...string) {
		t.Helper()
		if got := g.take(); strings.Join(got, "|") != strings.Join(said, "|") {
			t.Fatalf("%s: said %q, want %q", what, got, said)
		}
	}

	pub := mustShare(t, a, shareGrant("matt"))
	want("a share begins", ga, "t1 #devs matt 1 true")
	// Watched from the other node: that node has a copy of the share, to
	// hand on its frames, which is nothing to say there.
	pat := mustWatch(t, b, watchGrant("pat", "matt"))
	_ = pat.Close()
	want("a share watched from another node", gb)

	again := mustShare(t, a, shareGrant("matt"))
	if pub.ExitReason() != ReasonReplaced {
		t.Fatalf("the first share: %q", pub.ExitReason())
	}
	want("the account shares again", ga, "t1 #devs matt 1 true")
	_ = again.Close()
	_ = again.Close()
	want("the publisher stops", ga, "t1 #devs matt 1 false")

	kicked := mustShare(t, a, shareGrant("alex"))
	kicked.End(ReasonKicked)
	want("a share that is ended for its publisher", ga, "t1 #devs alex 1 true", "t1 #devs alex 1 false")
	want("the other node, throughout", gb)
}
