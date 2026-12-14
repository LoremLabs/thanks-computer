package drive_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/drive"
)

func allowKeep(s *drive.Store, maxSeconds int64) {
	l := s.Limits()
	l.MaxHistorySeconds = maxSeconds
	s.SetLimits(l)
}

// SetCollectionKeep is the one way a collection is told to keep its past:
// what each kind of change does to the time that past begins.
func TestSetCollectionKeep(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	t0 := *clk
	at := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	allowKeep(s, 3600)
	put(t, s, c.ID, "a", "v1")
	set := func(seconds int64) drive.Collection {
		t.Helper()
		got, err := s.SetCollectionKeep(ctx, c.Tenant, c.Name, seconds)
		if err != nil {
			t.Fatalf("SetCollectionKeep(%d): %v", seconds, err)
		}
		return got
	}

	// On: its past begins now, and the changes so far are accounted for.
	*clk = at(10)
	got := set(60)
	if got.Keep != 60 || !got.KeptFrom.Equal(at(10)) || got.HistToken != got.SyncToken {
		t.Fatalf("on: %+v", got)
	}
	// The same again, later: nothing changes. A stack sets it on every ensure.
	*clk = at(20)
	if got = set(60); got.Keep != 60 || !got.KeptFrom.Equal(at(10)) {
		t.Fatalf("the same value again moved the past to %s", stampOf(got.KeptFrom))
	}
	// It records from here, through the store's own door alone.
	put(t, s, c.ID, "a", "v2")
	*clk = at(30)
	if got := readAt(t, s, c.ID, "a", at(15)); got != "v1" {
		t.Errorf("at t0+15 a reads %q", got)
	}

	// Raised, long after: the past does not reach further back than the
	// OLD keep did, because what ended before that may be swept already.
	*clk = at(300)
	if got = set(600); got.Keep != 600 || !got.KeptFrom.Equal(at(240)) {
		t.Fatalf("raised at t0+300 from 60 to 600: the past begins at t0+%ds, want t0+240s", int(got.KeptFrom.Sub(t0).Seconds()))
	}
	if _, _, err := s.StatAt(ctx, c.ID, "a", at(239)); !errors.Is(err, drive.ErrNoPast) {
		t.Errorf("a time the old window had already let go: %v", err)
	}
	// Raised again at once: the old keep (600) reaches back further than
	// the past does, so its beginning stays.
	if got = set(1200); !got.KeptFrom.Equal(at(240)) {
		t.Fatalf("raised again: the past begins at t0+%ds", int(got.KeptFrom.Sub(t0).Seconds()))
	}
	// Lowered: the beginning stays; the horizon is counted from now.
	if got = set(30); got.Keep != 30 || !got.KeptFrom.Equal(at(240)) {
		t.Fatalf("lowered: %+v", got)
	}
	if h, ok := got.Horizon(*clk); !ok || !h.Equal(at(270)) {
		t.Errorf("lowered: horizon t0+%ds", int(h.Sub(t0).Seconds()))
	}
	// Above the operator's maximum: brought down to it.
	if got = set(999999); got.Keep != 3600 {
		t.Fatalf("above the maximum: keep %d, want 3600", got.Keep)
	}
	// Off: the past is gone, and so is its history.
	*clk = at(310)
	put(t, s, c.ID, "a", "v3")
	if n := historyRows(t, s, c.ID); n == 0 {
		t.Fatal("no history to drop: the test proves nothing")
	}
	if got = set(0); got.Keep != 0 || !got.KeptFrom.IsZero() {
		t.Fatalf("off: %+v", got)
	}
	if n := historyRows(t, s, c.ID); n != 0 {
		t.Errorf("off left %d ended states", n)
	}
	if _, _, err := s.StatAt(ctx, c.ID, "a", at(310)); !errors.Is(err, drive.ErrNoPast) {
		t.Errorf("off: StatAt: %v", err)
	}
	// On again: a new beginning, not the old one.
	*clk = at(400)
	if got = set(60); !got.KeptFrom.Equal(at(400)) || got.HistToken != got.SyncToken {
		t.Fatalf("on again: %+v", got)
	}

	// Refusals.
	if _, err := s.SetCollectionKeep(ctx, c.Tenant, c.Name, -1); !errors.Is(err, drive.ErrBadKeep) {
		t.Errorf("a negative keep: %v", err)
	}
	if _, err := s.SetCollectionKeep(ctx, c.Tenant, "nope", 60); !errors.Is(err, drive.ErrNotFound) {
		t.Errorf("no such collection: %v", err)
	}
	// An operator who allows none: every ask is 0.
	allowKeep(s, 0)
	if got = set(60); got.Keep != 0 {
		t.Errorf("with a maximum of 0 the collection keeps %d", got.Keep)
	}
}

// A collection's past begins no earlier than its own last stamp, even when
// the node that turns keeping on has a clock that is behind.
func TestSetCollectionKeepBeginsAfterTheLastChange(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	t0 := *clk
	allowKeep(s, 3600)
	*clk = t0.Add(30 * time.Second)
	put(t, s, c.ID, "a", "v1")
	*clk = t0 // this node is 30 s behind the one that wrote
	got, err := s.SetCollectionKeep(ctx, c.Tenant, c.Name, 60)
	if err != nil {
		t.Fatal(err)
	}
	if got.KeptFrom.Before(t0.Add(30 * time.Second)) {
		t.Errorf("the past begins at %s, before the last change (%s)", stampOf(got.KeptFrom), stampOf(t0.Add(30*time.Second)))
	}
}
