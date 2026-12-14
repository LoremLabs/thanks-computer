package drive_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/drive"
)

func countObjects(s *drive.Store) int {
	n := 0
	_ = s.Objects().List(context.Background(), "", func(string, drive.ObjectInfo) error { n++; return nil })
	return n
}

func historyRows(t *testing.T, s *drive.Store, collID string) int {
	t.Helper()
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM drive_history WHERE collection_id = ?`, collID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The sweep leaves the bytes a collection's past holds, for as long as its
// window lasts, and takes them when the window has passed, whatever the
// tombstone retention is.
func TestSweepKeepsWhatThePastHolds(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	// The sweeper compares object mtimes (real wall clock) with the store
	// clock, so the store clock starts at real time (as TestSweep's does).
	t0 := time.Now().UTC().Truncate(time.Second)
	*clk = t0
	c := newColl(t, s)
	put(t, s, c.ID, "a", "v1")
	put(t, s, c.ID, "b", "bee")
	keepOn(t, s, c.ID, t0)

	*clk = t0.Add(time.Hour)
	put(t, s, c.ID, "a", "v2")
	if _, err := s.Delete(ctx, c.ID, "b", drive.DeleteOpts{}); err != nil {
		t.Fatal(err)
	}
	*clk = t0.Add(2 * time.Hour)
	// Zero grace: in a collection that did not keep, both old objects
	// would go now (TestSweep).
	rep, err := s.Sweep(ctx, 0, 24*time.Hour)
	if err != nil || rep.Orphans != 0 || rep.History != 0 || rep.HistoryCut != 0 || rep.Ahead != 0 {
		t.Fatalf("sweep inside the window: %+v %v", rep, err)
	}
	if n := countObjects(s); n != 3 {
		t.Fatalf("objects inside the window: %d, want 3", n)
	}
	if got := readAt(t, s, c.ID, "a", t0.Add(30*time.Minute)); got != "v1" {
		t.Errorf("the replaced version reads %q after a sweep", got)
	}
	if got := readAt(t, s, c.ID, "b", t0.Add(30*time.Minute)); got != "bee" {
		t.Errorf("the deleted file reads %q after a sweep", got)
	}

	// Past the window (7 days), with tombstone retention 0, which skips
	// the tombstone purge altogether: the ended states go, then their bytes.
	*clk = t0.Add(8 * 24 * time.Hour)
	rep, err = s.Sweep(ctx, 0, 0)
	if err != nil || rep.History != 2 || rep.Orphans != 2 || rep.OrphanBytes != 5 || rep.Tombstones != 0 {
		t.Fatalf("sweep past the window: %+v %v", rep, err)
	}
	if n := historyRows(t, s, c.ID); n != 0 {
		t.Errorf("%d ended states left past the window", n)
	}
	if n := countObjects(s); n != 1 {
		t.Errorf("objects past the window: %d, want 1", n)
	}
	if body, _ := read(t, s, c.ID, "a"); body != "v2" {
		t.Errorf("the live file reads %q", body)
	}
	rep, _ = s.Sweep(ctx, 0, 0)
	if rep.History != 0 || rep.Orphans != 0 || rep.Errors != 0 {
		t.Errorf("a second sweep: %+v", rep)
	}
}

// A state whose bytes are gone is "not found" when it is opened, before any
// of it is sent: the reader is lazy, and would otherwise answer a size and
// then stop.
func TestOpenAtWhenTheBytesAreGone(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	t0 := *clk
	put(t, s, c.ID, "a", "v1")
	old, _, _ := s.Stat(ctx, c.ID, "a")
	keepOn(t, s, c.ID, t0)
	*clk = t0.Add(10 * time.Second)
	put(t, s, c.ID, "a", "v2")
	*clk = t0.Add(20 * time.Second)
	if got := readAt(t, s, c.ID, "a", t0.Add(5*time.Second)); got != "v1" {
		t.Fatalf("before: %q", got)
	}
	if err := s.Objects().Delete(ctx, old.ObjectKey); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.OpenAt(ctx, c.ID, "a", t0.Add(5*time.Second)); !errors.Is(err, drive.ErrNotFound) {
		t.Errorf("OpenAt with the bytes gone: %v, want not found", err)
	}
	if r, ok, err := s.StatAt(ctx, c.ID, "a", t0.Add(5*time.Second)); err != nil || !ok || r.Size != 2 {
		t.Errorf("StatAt still describes the state: %+v found=%v err=%v", r, ok, err)
	}
}

// Ended states no view can reach are deleted: those that ended at or before
// the time the collection's past begins, those of a collection that no
// longer keeps, and those of a collection that is gone. A collection that
// keeps is left alone.
func TestSweepDropsHistoryNoViewCanReach(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	t0 := *clk
	mk := func(name string) drive.Collection {
		// The clock goes back to t0 BEFORE the collection is made: a
		// collection's stamps never run behind its own last one, so one
		// made at t0+20 would stamp all three puts t0+20, and states with
		// no length are not recorded.
		*clk = t0
		c, _, err := s.EnsureCollection(ctx, "acme", name)
		if err != nil {
			t.Fatal(err)
		}
		put(t, s, c.ID, "a", "v1")
		keepOn(t, s, c.ID, t0)
		*clk = t0.Add(10 * time.Second)
		put(t, s, c.ID, "a", "v2") // ends [t0, t0+10)
		*clk = t0.Add(20 * time.Second)
		put(t, s, c.ID, "a", "v3") // ends [t0+10, t0+20)
		return c
	}
	kept, restarted, off, gone := mk("kept"), mk("restarted"), mk("off"), mk("gone")
	*clk = t0.Add(30 * time.Second)

	// "restarted": its past now begins at t0+10 (lockCollection does this
	// after a writer that does not record; the byte cap does it too).
	if _, err := s.DB().Exec(`UPDATE drive_collections SET kept_from = ? WHERE id = ?`, stampOf(t0.Add(10*time.Second)), restarted.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`UPDATE drive_collections SET keep_seconds = 0, kept_from = '' WHERE id = ?`, off.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.DeleteCollection(ctx, "acme", "gone", true); err != nil || !ok {
		t.Fatalf("delete collection: %v %v", ok, err)
	}
	if n := historyRows(t, s, gone.ID); n != 0 {
		t.Errorf("a deleted collection still has %d ended states, before any sweep", n)
	}

	for _, x := range []drive.Collection{kept, restarted, off} {
		if n := historyRows(t, s, x.ID); n != 2 {
			t.Fatalf("before the sweep %s has %d ended states, want 2", x.Name, n)
		}
	}
	rep, err := s.Sweep(ctx, time.Hour, 0)
	if err != nil || rep.History != 3 {
		t.Fatalf("sweep: %+v %v, want 3 ended states deleted", rep, err)
	}
	for _, tc := range []struct {
		name string
		id   string
		want int
	}{{"kept", kept.ID, 2}, {"restarted", restarted.ID, 1}, {"off", off.ID, 0}, {"gone", gone.ID, 0}} {
		if n := historyRows(t, s, tc.id); n != tc.want {
			t.Errorf("%s: %d ended states, want %d", tc.name, n, tc.want)
		}
	}
	// What "restarted" can still show is whole.
	if got := readAt(t, s, restarted.ID, "a", t0.Add(15*time.Second)); got != "v2" {
		t.Errorf("restarted at t0+15 reads %q", got)
	}
	if _, _, err := s.StatAt(ctx, restarted.ID, "a", t0.Add(9*time.Second)); !errors.Is(err, drive.ErrNoPast) {
		t.Errorf("restarted before its past: %v", err)
	}
}

// Over the byte cap, a collection's past is shortened from the far end: the
// newest ended states that fit are kept, its past begins where the first
// one that did not fit ended, and what it can still show is complete. A
// moved state holds no bytes of its own and is not counted.
func TestSweepHistoryByteCap(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Second) // real time: this test sweeps objects
	*clk = t0
	at := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	c := newColl(t, s)
	put(t, s, c.ID, "f1", "11")        // 2
	put(t, s, c.ID, "f2", "22")        // 2
	put(t, s, c.ID, "f3", "3")         // 1
	put(t, s, c.ID, "f4", "444444444") // 9
	put(t, s, c.ID, "m", "a file far bigger than the cap, which is only moved")
	keepOn(t, s, c.ID, t0)
	l := s.Limits()
	l.MaxHistoryBytes = 10
	s.SetLimits(l)

	*clk = at(10)
	put(t, s, c.ID, "f1", "new1") // 2 bytes held, ended at +10
	*clk = at(20)
	if _, err := s.Delete(ctx, c.ID, "f2", drive.DeleteOpts{}); err != nil { // 2 held, ended at +20
		t.Fatal(err)
	}
	put(t, s, c.ID, "f3", "new3") // 1 held, ended at +20: one second, 3 bytes
	*clk = at(30)
	if _, err := s.Move(ctx, c.ID, "m", "moved", false); err != nil { // holds nothing of its own
		t.Fatal(err)
	}
	*clk = at(40)
	put(t, s, c.ID, "f4", "new4") // 9 held, ended at +40
	*clk = at(60)

	// Held: 2 + 3 + 9 = 14, over 10. From the NEWEST: 9 fits, 9 + 3 does
	// not. The past now begins at +20, and the states that ended at +10 and
	// at +20 go, with their 5 bytes. (Counted from the oldest, the cut
	// would fall at +40; counting the moved file's 51 bytes, at +30.)
	rep, err := s.Sweep(ctx, 0, 0)
	if err != nil || rep.HistoryCut != 1 || rep.History != 3 || rep.Orphans != 3 || rep.OrphanBytes != 5 {
		t.Fatalf("sweep over the cap: %+v %v", rep, err)
	}
	got, _, _ := s.GetCollectionByID(ctx, c.ID)
	if !got.KeptFrom.Equal(at(20)) {
		t.Fatalf("the past begins at t0+%ds, want t0+20s", int(got.KeptFrom.Sub(t0).Seconds()))
	}
	var held int64
	if err := s.DB().QueryRow(`SELECT COALESCE(SUM(size), 0) FROM drive_history WHERE collection_id = ? AND kind = 'file' AND cause IN ('replaced', 'deleted')`, c.ID).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if held != 9 {
		t.Errorf("the past holds %d bytes after the cut, want 9", held)
	}
	if _, _, err := s.StatAt(ctx, c.ID, "f1", at(19)); !errors.Is(err, drive.ErrNoPast) {
		t.Errorf("a time before the cut: %v, want no past", err)
	}
	// From the cut on, the view is whole: f2 is gone, f1 and f3 are their
	// new versions, m is still at its old path, f4 is still its old bytes.
	if names := namesAt(t, s, c.ID, "", at(20)); names != "f1 f3 f4 m" {
		t.Errorf("at the cut the drive lists %q", names)
	}
	for p, want := range map[string]string{"f1": "new1", "f3": "new3", "f4": "444444444", "m": "a file far bigger than the cap, which is only moved"} {
		if got := readAt(t, s, c.ID, p, at(20)); got != want {
			t.Errorf("at the cut %s reads %q, want %q", p, got, want)
		}
	}
	if names := namesAt(t, s, c.ID, "", at(35)); names != "f1 f3 f4 moved" {
		t.Errorf("after the move the drive lists %q", names)
	}
	rep, err = s.Sweep(ctx, 0, 0)
	if err != nil || rep.HistoryCut != 0 || rep.History != 0 || rep.Orphans != 0 {
		t.Errorf("a second sweep: %+v %v", rep, err)
	}
	// No cap, no cut.
	l.MaxHistoryBytes = 0
	s.SetLimits(l)
	*clk = at(70)
	put(t, s, c.ID, "f1", "a much longer version than ten bytes")
	*clk = at(80)
	put(t, s, c.ID, "f1", "x")
	if rep, _ := s.Sweep(ctx, 0, 0); rep.HistoryCut != 0 {
		t.Errorf("a cut with no cap: %+v", rep)
	}
}

// The sweep counts the collections stamped ahead of its clock: some node's
// clock ran fast, and what changes there is in no view until time catches up.
func TestSweepCountsCollectionsAheadOfTheClock(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	if _, _, err := s.EnsureCollection(ctx, "acme", "other"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`UPDATE drive_collections SET updated_at = ? WHERE id = ?`, stampOf(clk.Add(2*time.Minute)), c.ID); err != nil {
		t.Fatal(err)
	}
	rep, err := s.Sweep(ctx, time.Hour, 0)
	if err != nil || rep.Ahead != 1 {
		t.Errorf("sweep: %+v %v, want one collection ahead", rep, err)
	}
}
