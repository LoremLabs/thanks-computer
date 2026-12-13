package surface

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// TestOneAccountOnePlaceOrTwo: an account watches a share from only so
// many connections. One more, and its oldest gives way, so one account
// can't take every place a share has, and a connection it lost without
// knowing isn't in its way.
func TestOneAccountOnePlaceOrTwo(t *testing.T) {
	h := newHub(t, newMemStore(), "a", Limits{KeyEvery: time.Millisecond})
	pub := mustShare(t, h, shareGrant("matt"))
	pr := read(pub)
	first := mustWatch(t, h, watchGrant("pat", "matt"))
	time.Sleep(2 * time.Millisecond)
	second := mustWatch(t, h, watchGrant("pat", "matt"))
	other := mustWatch(t, h, watchGrant("sam", "matt"))
	r1 := read(first)
	time.Sleep(2 * time.Millisecond)
	third := mustWatch(t, h, watchGrant("pat", "matt"))
	r1.ended(t)
	if got := first.ExitReason(); got != ReasonReplaced {
		t.Fatalf("the oldest ended for %q", got)
	}
	_, _ = pub.Write([]byte("\x01a frame"))
	for name, w := range map[string]*Sub{"the second": second, "the third": third, "someone else's": other} {
		if f := read(w).next(t); string(f.data) != "\x01a frame" {
			t.Errorf("%s got %q", name, f.data)
		}
	}
	// With every place taken by others, an account still can't push in:
	// only its own connections give way to it.
	full := newHub(t, newMemStore(), "b", Limits{Watchers: 2})
	mustShare(t, full, shareGrant("matt"))
	mustWatch(t, full, watchGrant("pat", "matt"))
	mustWatch(t, full, watchGrant("sam", "matt"))
	if _, err := full.Watch(context.Background(), watchGrant("alex", "matt")); !errors.Is(err, ErrFull) {
		t.Fatalf("a watcher past the limit: %v", err)
	}
	_ = pr
}

// TestDayBytes: an account publishes only so much in a day, over all its
// shares. Past it the share is ended, saying so, and no other is started
// until the day is over. Another account is not held up by it.
func TestDayBytes(t *testing.T) {
	h := newHub(t, newMemStore(), "a", Limits{DayBytes: 1000, Rate: 1 << 20, Burst: 1 << 20})
	var day atomic.Int64
	start := time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return start.Add(time.Duration(day.Load()) * 24 * time.Hour) }
	frame := append([]byte{1}, make([]byte, 399)...)
	a := mustShare(t, h, shareGrant("matt"))
	b := mustShare(t, h, Grant{Tenant: "t1", Room: "#ops", Gen: 1, Account: "matt", Verb: VerbShare})
	if _, err := a.Write(frame); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write(frame); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Write(frame); err == nil || a.ExitReason() != ReasonAllowance {
		t.Fatalf("the frame past the day's allowance: %v, ended for %q", err, a.ExitReason())
	}
	if _, err := h.Share(context.Background(), shareGrant("matt")); !errors.Is(err, ErrAllowance) {
		t.Fatalf("a new share the same day: %v", err)
	}
	other := mustShare(t, h, shareGrant("pat"))
	if _, err := other.Write(frame); err != nil {
		t.Fatalf("another account: %v", err)
	}
	day.Store(1)
	again := mustShare(t, h, shareGrant("matt"))
	if _, err := again.Write(frame); err != nil {
		t.Fatalf("the next day: %v", err)
	}
	// And a hub told there is no allowance has none.
	free := newHub(t, newMemStore(), "b", Limits{DayBytes: -1, Rate: 1 << 20, Burst: 1 << 20})
	p := mustShare(t, free, shareGrant("matt"))
	for range 10 {
		if _, err := p.Write(frame); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAsks: Ask counts an account's requests for tickets over AsksEvery
// and refuses past Asks, each account by itself.
func TestAsks(t *testing.T) {
	h := newHub(t, newMemStore(), "a", Limits{Asks: 2, AsksEvery: time.Minute})
	var at atomic.Int64
	start := time.Now()
	h.now = func() time.Time { return start.Add(time.Duration(at.Load()) * time.Second) }
	for i, want := range []bool{true, true, false, false} {
		if got := h.Ask("t1", "matt"); got != want {
			t.Fatalf("ask %d: %v", i+1, got)
		}
	}
	if !h.Ask("t1", "pat") || !h.Ask("t2", "matt") {
		t.Fatal("another account, or the same name in another tenant, was refused")
	}
	at.Store(61)
	if !h.Ask("t1", "matt") {
		t.Fatal("refused after the time had passed")
	}
	if free := newHub(t, newMemStore(), "b", Limits{Asks: -1}); !free.Ask("t1", "matt") {
		t.Fatal("a hub with no limit refused")
	}
}

// TestGrantsRunOut: a grant lasts MaxAge, and then ends as something to
// ask for again: the share to its publisher as one the server ended, a
// watcher's part as one that was lost. Each of those a client answers by
// asking for a ticket, and whoever gives tickets decides again. The same
// is done for a grant its Grants says to renew.
func TestGrantsRunOut(t *testing.T) {
	lim := Limits{MaxAge: time.Hour, Refresh: 10 * time.Millisecond, KeyEvery: time.Millisecond}
	h := newHub(t, newMemStore(), "a", lim)
	var mins atomic.Int64
	start := time.Now()
	h.now = func() time.Time { return start.Add(time.Duration(mins.Load()) * time.Minute) }

	pub := mustShare(t, h, shareGrant("matt"))
	pr := read(pub)
	early := mustWatch(t, h, watchGrant("pat", "matt"))
	re := read(early)
	mins.Store(40)
	late := mustWatch(t, h, watchGrant("sam", "matt"))
	rl := read(late)
	// At 61 minutes the share is past its time: it ends, and both
	// watchers with it, each to ask again.
	mins.Store(61)
	pr.over(t)
	re.over(t)
	rl.over(t)
	if got := pub.ExitReason(); got != ReasonEnded {
		t.Errorf("the publisher's reason is %q", got)
	}
	for name, w := range map[string]*Sub{"early": early, "late": late} {
		if got := w.ExitReason(); got != ReasonLost {
			t.Errorf("the %s watcher's reason is %q", name, got)
		}
	}

	// A watcher older than the share it watches (it began watching before
	// the publisher's own connection was made again) runs out by itself.
	mins.Store(100)
	pub = mustShare(t, h, shareGrant("matt"))
	pr = read(pub)
	old := mustWatch(t, h, watchGrant("pat", "matt"))
	ro := read(old)
	old.s.mu.Lock()
	old.joined = h.now().Add(-2 * time.Hour)
	old.s.mu.Unlock()
	ro.over(t)
	if got := old.ExitReason(); got != ReasonLost {
		t.Errorf("the old watcher's reason is %q", got)
	}
	if pub.ExitReason() != "" {
		t.Errorf("the share ended with it: %q", pub.ExitReason())
	}

	// What a Grants says to renew ends the same way.
	w := mustWatch(t, h, watchGrant("sam", "matt"))
	rw := read(w)
	w.End(ReasonRenew)
	rw.over(t)
	if got := w.ExitReason(); got != ReasonLost {
		t.Errorf("a watcher told to renew ended for %q", got)
	}
	w = mustWatch(t, h, watchGrant("sam", "matt"))
	rw = read(w)
	pub.End(ReasonRenew)
	pr.over(t)
	rw.over(t)
	if pub.ExitReason() != ReasonEnded || w.ExitReason() != ReasonLost {
		t.Errorf("a share told to renew: the publisher %q, its watcher %q", pub.ExitReason(), w.ExitReason())
	}
}

// TestRenewAcrossNodes: a share that ends to be asked for again says so
// to the nodes watching it, whose watchers are told it was lost, and so
// ask again too.
func TestRenewAcrossNodes(t *testing.T) {
	_, a, b := twoNodes(t, Limits{KeyEvery: time.Millisecond, Refresh: time.Hour})
	pub := mustShare(t, a, shareGrant("matt"))
	pr := read(pub)
	pat := mustWatch(t, b, watchGrant("pat", "matt"))
	rp := read(pat)
	pr.until(t, "pat among the watchers", func(f frame) bool { return string(f.data) == `{"type":"watchers","nicks":["pat"]}` })
	pub.End(ReasonRenew)
	rp.over(t)
	if got := pat.ExitReason(); got != ReasonLost {
		t.Fatalf("the far watcher's reason is %q", got)
	}
}

// over waits for the end, past whatever frames come before it.
func (r *reader) over(t *testing.T) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case _, ok := <-r.ch:
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("never ended")
		}
	}
}
