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

func pinNames(t *testing.T, s *drive.Store, collID string) string {
	t.Helper()
	pins, err := s.Pins(context.Background(), collID)
	if err != nil {
		t.Fatalf("Pins: %v", err)
	}
	out := ""
	for i, p := range pins {
		if i > 0 {
			out += " "
		}
		out += p.Name
	}
	return out
}

// An asked-for time is listed for an hour after it was last used, by the
// name it was asked for; only a time the collection can show is taken; the
// collection lists at most sixteen, and the one used longest ago gives way.
func TestPins(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	t0 := *clk
	at := func(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }
	allowKeep(s, 7*24*3600)
	if err := s.Pin(ctx, c.ID, "early", t0); !errors.Is(err, drive.ErrNoPast) {
		t.Fatalf("a pin on a collection that does not keep: %v", err)
	}
	if _, err := s.SetCollectionKeep(ctx, c.Tenant, c.Name, 24*3600); err != nil {
		t.Fatal(err)
	}
	*clk = at(10)
	for what, tm := range map[string]time.Time{"before its past begins": t0.Add(-time.Second), "still to come": at(11)} {
		if err := s.Pin(ctx, c.ID, "x", tm); !errors.Is(err, drive.ErrNoPast) {
			t.Errorf("a pin %s: %v", what, err)
		}
	}
	if err := s.Pin(ctx, "dc_nope", "x", t0); !errors.Is(err, drive.ErrNotFound) {
		t.Errorf("a pin on no collection: %v", err)
	}
	if got := pinNames(t, s, c.ID); got != "" {
		t.Fatalf("pins after refusals: %q", got)
	}

	// Asked for, by the name as written; asked again, still one.
	if err := s.Pin(ctx, c.ID, "2026-09-16T1205Z", at(5)); err != nil {
		t.Fatal(err)
	}
	if err := s.Pin(ctx, c.ID, "2026-09-16T12:05:00Z", at(5)); err != nil {
		t.Fatal(err)
	}
	if err := s.Pin(ctx, c.ID, "2026-09-16T1205Z", at(5)); err != nil {
		t.Fatal(err)
	}
	if got := pinNames(t, s, c.ID); got != "2026-09-16T1205Z 2026-09-16T12:05:00Z" {
		t.Fatalf("pins: %q", got)
	}
	pins, _ := s.Pins(ctx, c.ID)
	if !pins[0].At.Equal(at(5)) {
		t.Errorf("a pin's time: %s", stampOf(pins[0].At))
	}

	// An hour after it was last used it is no longer listed, sweep or no
	// sweep. One that was used in between is.
	*clk = at(50)
	if err := s.TouchPin(ctx, c.ID, "2026-09-16T1205Z"); err != nil {
		t.Fatal(err)
	}
	if err := s.TouchPin(ctx, c.ID, "never-asked-for"); err != nil {
		t.Fatal(err)
	}
	*clk = at(71)
	if got := pinNames(t, s, c.ID); got != "2026-09-16T1205Z" {
		t.Fatalf("pins 61 minutes after one was last used and 21 after the other: %q", got)
	}
	// A touch does not bring one back once it is no longer listed.
	if err := s.TouchPin(ctx, c.ID, "2026-09-16T12:05:00Z"); err != nil {
		t.Fatal(err)
	}
	if got := pinNames(t, s, c.ID); got != "2026-09-16T1205Z" {
		t.Fatalf("a touch brought back a pin that was gone: %q", got)
	}
	var n int
	s.DB().QueryRow(`SELECT COUNT(*) FROM drive_pins`).Scan(&n)
	if n != 2 {
		t.Fatalf("rows before the sweep: %d", n)
	}
	if _, err := s.Sweep(ctx, time.Hour, 0); err != nil {
		t.Fatal(err)
	}
	s.DB().QueryRow(`SELECT COUNT(*) FROM drive_pins`).Scan(&n)
	if n != 1 {
		t.Errorf("rows after the sweep: %d, want 1", n)
	}

	// Sixteen at most: the seventeenth takes the place of the one used
	// longest ago.
	*clk = at(140)
	if got := pinNames(t, s, c.ID); got != "" {
		t.Fatalf("pins long after: %q", got)
	}
	for i := 0; i < drive.MaxPins+1; i++ {
		*clk = at(140).Add(time.Duration(i) * time.Second)
		if err := s.Pin(ctx, c.ID, "t"+string(rune('a'+i)), at(100)); err != nil {
			t.Fatal(err)
		}
	}
	pins, _ = s.Pins(ctx, c.ID)
	if len(pins) != drive.MaxPins || pins[0].Name != "tb" || pins[len(pins)-1].Name != "tq" {
		t.Fatalf("after seventeen: %d pins, %q", len(pins), pinNames(t, s, c.ID))
	}

	// A time the collection no longer reaches back to is not listed.
	if _, err := s.DB().Exec(`UPDATE drive_collections SET kept_from = ? WHERE id = ?`, stampOf(at(120)), c.ID); err != nil {
		t.Fatal(err)
	}
	if got := pinNames(t, s, c.ID); got != "" {
		t.Errorf("pins of a time before the past now begins: %q", got)
	}
	// Turning keeping off drops them.
	if _, err := s.SetCollectionKeep(ctx, c.Tenant, c.Name, 0); err != nil {
		t.Fatal(err)
	}
	s.DB().QueryRow(`SELECT COUNT(*) FROM drive_pins`).Scan(&n)
	if n != 0 {
		t.Errorf("pins after keeping was turned off: %d", n)
	}
}
