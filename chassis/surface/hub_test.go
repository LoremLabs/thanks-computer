package surface

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"
)

// memStore is a Store in memory, with expiry by the clock.
type memStore struct {
	mu sync.Mutex
	m  map[string]memVal
}

type memVal struct {
	v     json.RawMessage
	until time.Time
}

func newMemStore() *memStore { return &memStore{m: map[string]memVal{}} }

func (s *memStore) get(k string) (json.RawMessage, bool) {
	v, ok := s.m[k]
	if !ok || (!v.until.IsZero() && !time.Now().Before(v.until)) {
		return nil, false
	}
	return v.v, true
}

func (s *memStore) put(k string, v json.RawMessage, ttl time.Duration) {
	mv := memVal{v: append(json.RawMessage(nil), v...)}
	if ttl > 0 {
		mv.until = time.Now().Add(ttl)
	}
	s.m[k] = mv
}

func (s *memStore) Get(_ context.Context, tenant, ns, key string) (json.RawMessage, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.get(tenant + "/" + ns + "/" + key)
	return v, ok, nil
}

func (s *memStore) Set(_ context.Context, tenant, ns, key string, value json.RawMessage, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.put(tenant+"/"+ns+"/"+key, value, ttl)
	return nil
}

func (s *memStore) CAS(_ context.Context, tenant, ns, key string, expectAbsent bool, expected, newVal json.RawMessage, ttl time.Duration) (bool, json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := tenant + "/" + ns + "/" + key
	cur, ok := s.get(k)
	if expectAbsent && ok || !expectAbsent && (!ok || !bytes.Equal(cur, expected)) {
		return false, cur, nil
	}
	s.put(k, newVal, ttl)
	return true, newVal, nil
}

func newHub(t *testing.T, store Store, node string, lim Limits) *Hub {
	t.Helper()
	h := New(store, node, lim, nil)
	t.Cleanup(h.Close)
	return h
}

func shareGrant(account string) Grant {
	return Grant{Tenant: "t1", Room: "#devs", Gen: 1, Account: account, Verb: VerbShare}
}

func watchGrant(account, of string) Grant {
	return Grant{Tenant: "t1", Room: "#devs", Gen: 1, Account: account, Verb: VerbWatch, Of: of}
}

// reader reads one end's frames as they come.
type reader struct {
	ch chan frame
}

type frameConn interface {
	ReadFrame() (bool, []byte, error)
}

func read(c frameConn) *reader {
	r := &reader{ch: make(chan frame, 1024)}
	go func() {
		defer close(r.ch)
		for {
			text, data, err := c.ReadFrame()
			if err != nil {
				return
			}
			r.ch <- frame{text: text, data: data}
		}
	}()
	return r
}

// next is the next frame, or fails the test.
func (r *reader) next(t *testing.T) frame {
	t.Helper()
	select {
	case f, ok := <-r.ch:
		if !ok {
			t.Fatal("ended, wanted a frame")
		}
		return f
	case <-time.After(3 * time.Second):
		t.Fatal("no frame")
	}
	return frame{}
}

func (r *reader) want(t *testing.T, text bool, data string) {
	t.Helper()
	if f := r.next(t); f.text != text || string(f.data) != data {
		t.Fatalf("got text=%v %q, want text=%v %q", f.text, f.data, text, data)
	}
}

// ended fails the test unless the end closes without another frame.
func (r *reader) ended(t *testing.T) {
	t.Helper()
	select {
	case f, ok := <-r.ch:
		if ok {
			t.Fatalf("got %q, wanted the end", f.data)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("never ended")
	}
}

// quiet fails the test if a frame comes within d.
func (r *reader) quiet(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case f, ok := <-r.ch:
		if ok {
			t.Fatalf("got %q, wanted nothing", f.data)
		}
	case <-time.After(d):
	}
}

func mustShare(t *testing.T, h *Hub, g Grant) *Pub {
	t.Helper()
	p, err := h.Share(context.Background(), g)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func mustWatch(t *testing.T, h *Hub, g Grant) *Sub {
	t.Helper()
	w, err := h.Watch(context.Background(), g)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// TestFanOut: every watcher gets every frame, in order and as it was sent,
// and the publisher is told who is watching and when one needs a keyframe.
func TestFanOut(t *testing.T) {
	h := newHub(t, newMemStore(), "a", Limits{KeyEvery: 20 * time.Millisecond})
	pub := mustShare(t, h, shareGrant("matt"))
	pr := read(pub)
	pr.want(t, true, `{"type":"watchers","nicks":[]}`)

	pat := mustWatch(t, h, watchGrant("pat", "matt"))
	pr.want(t, true, `{"type":"watchers","nicks":["pat"]}`)
	pr.want(t, true, `{"type":"keyframe"}`)
	alex := mustWatch(t, h, watchGrant("alex", "matt"))
	pr.want(t, true, `{"type":"watchers","nicks":["alex","pat"]}`)
	pr.want(t, true, `{"type":"keyframe"}`) // alex's, once KeyEvery has passed

	rp, ra := read(pat), read(alex)
	for i := range 20 {
		if _, err := pub.Write([]byte(fmt.Sprintf("frame-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 20 {
		rp.want(t, false, fmt.Sprintf("frame-%d", i))
		ra.want(t, false, fmt.Sprintf("frame-%d", i))
	}

	// A watcher leaving is told to the publisher; the other watches on.
	_ = pat.Close()
	rp.ended(t)
	pr.want(t, true, `{"type":"watchers","nicks":["alex"]}`)
	_, _ = pub.Write([]byte("more"))
	ra.want(t, false, "more")

	// The publisher stopping ends the watcher's part, with the reason.
	_ = pub.Close()
	ra.ended(t)
	pr.ended(t)
	if got := alex.ExitReason(); got != ReasonEnded {
		t.Errorf("the watcher's reason is %q", got)
	}
	notSharing(t, h, "matt")
}

// notSharing waits for the directory to stop listing account's share: the
// entry is cleared just after the share ends, not as part of ending it.
func notSharing(t *testing.T, h *Hub, account string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		ok, err := h.Sharing(context.Background(), "t1", "#devs", 1, account)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the directory still lists a share that ended")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestStalledWatcher: a watcher that doesn't read never holds up the
// publisher or another watcher. What was queued for it is dropped, it is
// told to start again, and the publisher is asked for a keyframe.
func TestStalledWatcher(t *testing.T) {
	h := newHub(t, newMemStore(), "a", Limits{QueueFrames: 8, KeyEvery: time.Millisecond})
	pub := mustShare(t, h, shareGrant("matt"))
	stalled := mustWatch(t, h, watchGrant("slow", "matt"))
	live := mustWatch(t, h, watchGrant("pat", "matt"))
	pr, rl := read(pub), read(live)
	pr.want(t, true, `{"type":"watchers","nicks":["pat","slow"]}`)
	pr.want(t, true, `{"type":"keyframe"}`)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 30 {
			_, _ = pub.Write([]byte(fmt.Sprintf("frame-%d", i)))
			rl.want(t, false, fmt.Sprintf("frame-%d", i))
		}
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("a watcher that doesn't read held up the publisher")
	}
	pr.want(t, true, `{"type":"keyframe"}`)

	rs := read(stalled)
	rs.want(t, true, `{"type":"resync"}`)
	// And then only what came after it fell behind: nothing older.
	if f := rs.next(t); string(f.data) == "frame-0" {
		t.Fatalf("the stalled watcher still got %q", f.data)
	}
}

// TestKeyframesAreLimited: however often watchers ask, the publisher is
// asked for a keyframe once in KeyEvery, and a request inside it is kept,
// not lost.
func TestKeyframesAreLimited(t *testing.T) {
	h := newHub(t, newMemStore(), "a", Limits{KeyEvery: 150 * time.Millisecond})
	pub := mustShare(t, h, shareGrant("matt"))
	pr := read(pub)
	pr.next(t) // watchers: none
	w := mustWatch(t, h, watchGrant("pat", "matt"))
	pr.want(t, true, `{"type":"watchers","nicks":["pat"]}`)
	pr.want(t, true, `{"type":"keyframe"}`)
	first := time.Now()
	for range 50 {
		if err := w.Control(context.Background(), "keyframe", nil); err != nil {
			t.Fatal(err)
		}
	}
	pr.want(t, true, `{"type":"keyframe"}`)
	if since := time.Since(first); since < 100*time.Millisecond {
		t.Fatalf("a second keyframe was asked for after %v", since)
	}
	pr.quiet(t, 300*time.Millisecond)
	if err := w.Control(context.Background(), "resize", nil); err == nil {
		t.Error("a watcher's resize was taken")
	}
}

// TestLimits: a share takes only so many watchers, an account only so many
// shares, and a publisher that sends too big a frame or too much is cut
// off, with the reason.
func TestLimits(t *testing.T) {
	h := newHub(t, newMemStore(), "a", Limits{Watchers: 2, Shares: 2, MaxFrame: 100, Rate: 1000, Burst: 300})
	pub := mustShare(t, h, shareGrant("matt"))
	mustWatch(t, h, watchGrant("a", "matt"))
	w := mustWatch(t, h, watchGrant("b", "matt"))
	if _, err := h.Watch(context.Background(), watchGrant("c", "matt")); !errors.Is(err, ErrFull) {
		t.Errorf("a third watcher: %v", err)
	}
	if _, err := h.Watch(context.Background(), watchGrant("c", "nobody")); !errors.Is(err, ErrNotSharing) {
		t.Errorf("watching someone who isn't sharing: %v", err)
	}
	other := watchGrant("c", "matt")
	other.Gen = 2
	if _, err := h.Watch(context.Background(), other); !errors.Is(err, ErrNotSharing) {
		t.Errorf("watching another generation of the room: %v", err)
	}
	if _, err := h.Share(context.Background(), watchGrant("c", "matt")); !errors.Is(err, ErrNoGrant) {
		t.Errorf("sharing on a grant to watch: %v", err)
	}

	second := shareGrant("matt")
	second.Room = "#other"
	mustShare(t, h, second)
	third := shareGrant("matt")
	third.Room = "#third"
	if _, err := h.Share(context.Background(), third); !errors.Is(err, ErrTooMany) {
		t.Errorf("a third share: %v", err)
	}

	if _, err := pub.Write(make([]byte, 101)); err == nil {
		t.Fatal("a frame over the limit was taken")
	}
	if got := pub.ExitReason(); got != ReasonTooLarge {
		t.Errorf("the publisher's reason is %q", got)
	}
	if _, _, err := w.ReadFrame(); err != io.EOF {
		t.Errorf("the watcher of a share that was cut off read %v", err)
	}
	if got := w.ExitReason(); got != ReasonEnded {
		t.Errorf("the watcher's reason is %q", got)
	}

	fast := mustShare(t, h, shareGrant("matt"))
	var err error
	for range 4 { // 4 × 100 bytes at once is over a burst of 300
		_, err = fast.Write(make([]byte, 100))
	}
	if err == nil || fast.ExitReason() != ReasonTooFast {
		t.Errorf("a publisher over its rate: %v, reason %q", err, fast.ExitReason())
	}
}

// TestReplace: an account's new share to a room takes the place of its old
// one, on this node at once and on another node at its next refresh.
func TestReplace(t *testing.T) {
	store := newMemStore()
	lim := Limits{Refresh: 20 * time.Millisecond}
	a, b := newHub(t, store, "a", lim), newHub(t, store, "b", lim)

	old := mustShare(t, a, shareGrant("matt"))
	w := mustWatch(t, a, watchGrant("pat", "matt"))
	next := mustShare(t, a, shareGrant("matt"))
	if _, err := old.Write([]byte("x")); err == nil || old.ExitReason() != ReasonReplaced {
		t.Fatalf("the old share: %v, reason %q", err, old.ExitReason())
	}
	if _, _, err := w.ReadFrame(); err != io.EOF {
		t.Fatalf("the old share's watcher read %v", err)
	}
	if ok, err := b.Sharing(context.Background(), "t1", "#devs", 1, "matt"); !ok || err != nil {
		t.Fatalf("the other node doesn't see the new share: %v %v", ok, err)
	}

	// The same account shares again from the other node: this node's ends
	// when it next goes to refresh its entry and finds another's.
	onB := mustShare(t, b, shareGrant("matt"))
	deadline := time.Now().Add(3 * time.Second)
	for next.ExitReason() != ReasonReplaced {
		if time.Now().After(deadline) {
			t.Fatal("the share on the first node outlived the one that replaced it")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(60 * time.Millisecond) // several refreshes: the new one keeps its entry
	if onB.ExitReason() != "" {
		t.Fatalf("the new share ended: %q", onB.ExitReason())
	}
	if ok, _ := a.Sharing(context.Background(), "t1", "#devs", 1, "matt"); !ok {
		t.Fatal("the replaced share took the directory entry with it")
	}

	// Ending it clears the entry for every node.
	_ = onB.Close()
	notSharing(t, a, "matt")
}

// TestHeldGrants: a grant is held for one session, taken once, and not
// for long; and only so many are held.
func TestHeldGrants(t *testing.T) {
	h := newHub(t, newMemStore(), "a", Limits{Pending: 2, PendingFor: 50 * time.Millisecond})
	g := shareGrant("matt")
	if err := h.Hold("t1", "ws_1", g); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.Take("t2", "ws_1"); ok {
		t.Error("another tenant took the grant")
	}
	if got, ok := h.Take("t1", "ws_1"); !ok || got != g {
		t.Errorf("Take = %+v, %v", got, ok)
	}
	if _, ok := h.Take("t1", "ws_1"); ok {
		t.Error("a grant was taken twice")
	}
	_ = h.Hold("t1", "ws_2", g)
	_ = h.Hold("t1", "ws_3", g)
	if err := h.Hold("t1", "ws_4", g); !errors.Is(err, ErrBusy) {
		t.Errorf("a third held grant: %v", err)
	}
	time.Sleep(60 * time.Millisecond)
	if _, ok := h.Take("t1", "ws_2"); ok {
		t.Error("a grant was taken after it lapsed")
	}
	if err := h.Hold("t1", "ws_4", g); err != nil {
		t.Errorf("holding after the others lapsed: %v", err)
	}
}

// TestCloseUnblocks: closing the hub ends every share, and nothing is left
// reading.
func TestCloseUnblocks(t *testing.T) {
	h := New(newMemStore(), "a", Limits{}, nil)
	pub := mustShare(t, h, shareGrant("matt"))
	w := mustWatch(t, h, watchGrant("pat", "matt"))
	pr, wr := read(pub), read(w)
	pr.next(t)
	h.Close()
	for range 4 {
		if _, ok := <-pr.ch; !ok {
			break
		}
	}
	wr.ended(t)
	if _, err := h.Share(context.Background(), shareGrant("matt")); !errors.Is(err, ErrClosed) {
		t.Errorf("sharing on a closed hub: %v", err)
	}
	if _, err := pub.Wait(); err != nil {
		t.Error(err)
	}
	if _, err := w.Wait(); err != nil {
		t.Error(err)
	}
}
