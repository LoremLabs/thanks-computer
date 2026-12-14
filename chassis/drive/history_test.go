package drive_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/drive"
)

// keepOn makes a collection keep its past from the clock's now, as the
// store's own setter will: tests of recording do not depend on it.
func keepOn(t *testing.T, s *drive.Store, collID string, from time.Time) {
	t.Helper()
	if _, err := s.DB().Exec(`UPDATE drive_collections SET keep_seconds = 604800, kept_from = ?, hist_token = sync_token WHERE id = ?`,
		from.UTC().Format(time.RFC3339), collID); err != nil {
		t.Fatalf("keep on: %v", err)
	}
}

type ended struct {
	Path, Cause, From, To, Kind, ResourceID, ETag string
	ObjectKey                                     string
	Size                                          int64
}

func (e ended) String() string { return e.Cause + " " + e.Path + " [" + e.From + " " + e.To + ")" }

// endedStates reads a collection's history, oldest end first.
func endedStates(t *testing.T, s *drive.Store, collID string) []ended {
	t.Helper()
	rows, err := s.DB().Query(`SELECT path, cause, from_at, to_at, kind, resource_id, etag, COALESCE(object_key, ''), size
		FROM drive_history WHERE collection_id = ? ORDER BY to_at, path`, collID)
	if err != nil {
		t.Fatalf("read history: %v", err)
	}
	defer rows.Close()
	var out []ended
	for rows.Next() {
		var e ended
		if err := rows.Scan(&e.Path, &e.Cause, &e.From, &e.To, &e.Kind, &e.ResourceID, &e.ETag, &e.ObjectKey, &e.Size); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func describe(es []ended) string {
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, e.Cause+" "+e.Path)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

func stampOf(tm time.Time) string { return tm.UTC().Format(time.RFC3339) }

// Every change that ends a state of a path leaves that state in the
// history, with the time it began and the time it ended. One subtest for
// each place a state ends; each fails when that place stops recording.
func TestHistoryRecordsEveryEnd(t *testing.T) {
	ctx := context.Background()
	// A drive with a folder d holding a.txt and sub/b.txt, and top.txt,
	// all made at t0; keeping from t0; the clock then moved on 10 s.
	setup := func(t *testing.T) (*drive.Store, string, time.Time) {
		s, clk := newTestStore(t)
		c := newColl(t, s)
		t0 := *clk
		for _, d := range []string{"d", "d/sub"} {
			if _, err := s.Mkdir(ctx, c.ID, d); err != nil {
				t.Fatal(err)
			}
		}
		put(t, s, c.ID, "d/a.txt", "one")
		put(t, s, c.ID, "d/sub/b.txt", "bee")
		put(t, s, c.ID, "top.txt", "top")
		keepOn(t, s, c.ID, t0)
		*clk = t0.Add(10 * time.Second)
		return s, c.ID, t0
	}
	want := func(t *testing.T, s *drive.Store, id string, t0 time.Time, expect string) []ended {
		t.Helper()
		got := endedStates(t, s, id)
		if d := describe(got); d != expect {
			t.Fatalf("history holds: %s\nwant:          %s", d, expect)
		}
		for _, e := range got {
			if e.From != stampOf(t0) || e.To != stampOf(t0.Add(10*time.Second)) {
				t.Errorf("%s: want [%s %s)", e, stampOf(t0), stampOf(t0.Add(10*time.Second)))
			}
		}
		return got
	}

	t.Run("a put over a file", func(t *testing.T) {
		s, id, t0 := setup(t)
		before, _, _ := s.Stat(ctx, id, "d/a.txt")
		res := put(t, s, id, "d/a.txt", "two!")
		got := want(t, s, id, t0, "replaced d/a.txt")
		e := got[0]
		if e.ETag != before.ETag || e.Size != 3 || e.ObjectKey != before.ObjectKey || e.ObjectKey == "" || e.Kind != drive.KindFile || e.ResourceID != before.ResourceID {
			t.Errorf("the ended state is not the old version: %+v (old: etag %s key %s)", e, before.ETag, before.ObjectKey)
		}
		if res.ResourceID != before.ResourceID {
			t.Errorf("the live file changed its id on a replace: %s then %s", before.ResourceID, res.ResourceID)
		}
		now, _, _ := s.Stat(ctx, id, "d/a.txt")
		if now.ObjectKey == e.ObjectKey {
			t.Error("the live row and the ended state hold the same object")
		}
	})
	t.Run("a delete of a file", func(t *testing.T) {
		s, id, t0 := setup(t)
		if _, err := s.Delete(ctx, id, "top.txt", drive.DeleteOpts{}); err != nil {
			t.Fatal(err)
		}
		want(t, s, id, t0, "deleted top.txt")
	})
	t.Run("a delete of a folder", func(t *testing.T) {
		s, id, t0 := setup(t)
		if _, err := s.Delete(ctx, id, "d", drive.DeleteOpts{}); err != nil {
			t.Fatal(err)
		}
		want(t, s, id, t0, "deleted d, deleted d/a.txt, deleted d/sub, deleted d/sub/b.txt")
	})
	t.Run("a move of a file", func(t *testing.T) {
		s, id, t0 := setup(t)
		if _, err := s.Move(ctx, id, "top.txt", "d/top.txt", false); err != nil {
			t.Fatal(err)
		}
		got := want(t, s, id, t0, "moved top.txt")
		live, _, _ := s.Stat(ctx, id, "d/top.txt")
		if got[0].ObjectKey != live.ObjectKey || got[0].ResourceID != live.ResourceID {
			t.Errorf("a moved file's old path should name the same object and resource as the live row")
		}
	})
	t.Run("a move of a folder", func(t *testing.T) {
		s, id, t0 := setup(t)
		if _, err := s.Move(ctx, id, "d", "e", false); err != nil {
			t.Fatal(err)
		}
		want(t, s, id, t0, "moved d, moved d/a.txt, moved d/sub, moved d/sub/b.txt")
	})
	t.Run("a move that overwrites", func(t *testing.T) {
		s, id, t0 := setup(t)
		if _, err := s.Move(ctx, id, "top.txt", "d/a.txt", true); err != nil {
			t.Fatal(err)
		}
		want(t, s, id, t0, "deleted d/a.txt, moved top.txt")
	})
	t.Run("a copy that overwrites", func(t *testing.T) {
		s, id, t0 := setup(t)
		if _, err := s.Copy(ctx, id, "top.txt", "d/a.txt", true); err != nil {
			t.Fatal(err)
		}
		want(t, s, id, t0, "deleted d/a.txt")
	})
	t.Run("a folder moved over a folder", func(t *testing.T) {
		s, id, t0 := setup(t)
		if _, err := s.Mkdir(ctx, id, "e"); err != nil { // made at t0+10: ends in the same second, not recorded
			t.Fatal(err)
		}
		if _, err := s.Move(ctx, id, "d/sub", "e", true); err != nil {
			t.Fatal(err)
		}
		want(t, s, id, t0, "moved d/sub, moved d/sub/b.txt")
	})
	t.Run("changes that end nothing", func(t *testing.T) {
		s, id, _ := setup(t)
		put(t, s, id, "new.txt", "new")
		put(t, s, id, "top.txt", "top") // the same bytes: not a change
		if _, err := s.Mkdir(ctx, id, "f"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Copy(ctx, id, "top.txt", "f/copy.txt", false); err != nil {
			t.Fatal(err)
		}
		if got := endedStates(t, s, id); len(got) != 0 {
			t.Errorf("history holds %s after changes that ended nothing", describe(got))
		}
	})
}

// A collection that does not keep records nothing, whatever is done to it.
func TestHistoryOffRecordsNothing(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	s.Mkdir(ctx, c.ID, "d")
	put(t, s, c.ID, "d/a.txt", "one")
	put(t, s, c.ID, "top.txt", "top")
	*clk = clk.Add(10 * time.Second)
	put(t, s, c.ID, "d/a.txt", "two!")
	if _, err := s.Move(ctx, c.ID, "d", "e", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Copy(ctx, c.ID, "top.txt", "e/a.txt", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Delete(ctx, c.ID, "e", drive.DeleteOpts{}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM drive_history`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("a collection that does not keep left %d rows of history", n)
	}
}

// A state that began and ended in one second is not recorded: no time
// falls inside it. The state before it is, with its own beginning.
func TestHistorySkipsAStateWithNoLength(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	t0 := *clk
	put(t, s, c.ID, "a.txt", "one")
	keepOn(t, s, c.ID, t0)

	*clk = t0.Add(5 * time.Second)
	put(t, s, c.ID, "a.txt", "two!")   // ends [t0, t0+5)
	put(t, s, c.ID, "a.txt", "three!") // ends [t0+5, t0+5): nothing
	if _, err := s.Move(ctx, c.ID, "a.txt", "b.txt", false); err != nil {
		t.Fatal(err) // ends [t0+5, t0+5) at a.txt: nothing
	}
	got := endedStates(t, s, c.ID)
	if len(got) != 1 || got[0].Cause != "replaced" || got[0].From != stampOf(t0) || got[0].To != stampOf(t0.Add(5*time.Second)) || got[0].Size != 3 {
		t.Fatalf("history holds %v, want the one state [t0, t0+5) of a.txt", got)
	}
	*clk = t0.Add(6 * time.Second)
	if _, err := s.Delete(ctx, c.ID, "b.txt", drive.DeleteOpts{}); err != nil {
		t.Fatal(err)
	}
	got = endedStates(t, s, c.ID)
	if len(got) != 2 || got[1].Path != "b.txt" || got[1].From != stampOf(t0.Add(5*time.Second)) || got[1].To != stampOf(t0.Add(6*time.Second)) || got[1].Size != 6 {
		t.Fatalf("history holds %v, want b.txt [t0+5, t0+6) added", got)
	}
}

// A writer that does not record (a chassis from before history, one node
// of a rolling deploy) moves the sync token alone. The next writer that
// records sees that, and the collection's past begins again at its change:
// a time before it is then refused, where it would show a drive that never
// was. A collection only ever changed by writers that record keeps its
// beginning.
func TestHistoryRestartsAfterAWriterThatDoesNotRecord(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	t0 := *clk
	put(t, s, c.ID, "a.txt", "one")
	keepOn(t, s, c.ID, t0)

	*clk = t0.Add(time.Minute)
	put(t, s, c.ID, "a.txt", "two!")
	got, _, _ := s.GetCollectionByID(ctx, c.ID)
	if !got.KeptFrom.Equal(t0) || got.HistToken != got.SyncToken || got.Keep != 604800 {
		t.Fatalf("after a recorded change: kept_from %s, hist_token %d, sync_token %d, keep %d", got.KeptFrom.Format(time.RFC3339), got.HistToken, got.SyncToken, got.Keep)
	}

	// What an older chassis's put does to the collection row.
	if _, err := s.DB().Exec(`UPDATE drive_collections SET sync_token = sync_token + 1 WHERE id = ?`, c.ID); err != nil {
		t.Fatal(err)
	}
	*clk = t0.Add(2 * time.Minute)
	put(t, s, c.ID, "b.txt", "bee")
	got, _, _ = s.GetCollectionByID(ctx, c.ID)
	if !got.KeptFrom.Equal(t0.Add(2 * time.Minute)) {
		t.Errorf("after a change by a writer that does not record, the past still begins at %s; want %s", got.KeptFrom.Format(time.RFC3339), stampOf(t0.Add(2*time.Minute)))
	}
	if got.HistToken != got.SyncToken {
		t.Errorf("hist_token %d, sync_token %d after the restart", got.HistToken, got.SyncToken)
	}

	// And it does not restart again by itself.
	*clk = t0.Add(3 * time.Minute)
	put(t, s, c.ID, "b.txt", "bee2")
	got, _, _ = s.GetCollectionByID(ctx, c.ID)
	if !got.KeptFrom.Equal(t0.Add(2 * time.Minute)) {
		t.Errorf("the past moved again without cause, to %s", got.KeptFrom.Format(time.RFC3339))
	}
}

// What reads the live table is unchanged by a collection keeping its past:
// a "since" listing with deletions shows a replaced file once, as updated,
// and never as a deletion.
func TestHistoryLeavesTheSinceReadAlone(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	put(t, s, c.ID, "a.txt", "one")
	put(t, s, c.ID, "gone.txt", "g")
	keepOn(t, s, c.ID, *clk)
	base, _, _ := s.GetCollectionByID(ctx, c.ID)

	*clk = clk.Add(10 * time.Second)
	put(t, s, c.ID, "a.txt", "two!")
	if _, err := s.Delete(ctx, c.ID, "gone.txt", drive.DeleteOpts{}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.List(ctx, c.ID, drive.ListOpts{Recursive: true, IncludeDeleted: true, SinceModSeq: base.SyncToken})
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	for _, r := range rows {
		seen = append(seen, fmt.Sprintf("%s deleted=%v", r.Path, r.Deleted))
	}
	if got := strings.Join(seen, ", "); got != "a.txt deleted=false, gone.txt deleted=true" {
		t.Errorf("since read: %s", got)
	}
}

// A database from before history gains the collection's three columns when
// the schema is ensured, and a collection in it can then keep.
func TestEnsureSchemaAddsTheHistoryColumns(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	put(t, s, c.ID, "a.txt", "one")
	for _, col := range []string{"keep_seconds", "kept_from", "hist_token"} {
		if _, err := s.DB().Exec(`ALTER TABLE drive_collections DROP COLUMN ` + col); err != nil {
			t.Fatalf("drop %s: %v", col, err)
		}
	}
	if _, _, err := s.GetCollectionByID(ctx, c.ID); err == nil {
		t.Fatal("the collection reads without its history columns: the test proves nothing")
	}
	if err := s.EnsureSchema(ctx); err != nil {
		t.Fatalf("ensure schema: %v", err)
	}
	got, ok, err := s.GetCollectionByID(ctx, c.ID)
	if err != nil || !ok || got.Keep != 0 || !got.KeptFrom.IsZero() || got.HistToken != 0 {
		t.Fatalf("after the upgrade: %+v found=%v err=%v", got, ok, err)
	}
	keepOn(t, s, c.ID, *clk)
	*clk = clk.Add(10 * time.Second)
	put(t, s, c.ID, "a.txt", "two!")
	if got := endedStates(t, s, c.ID); len(got) != 1 {
		t.Errorf("history after the upgrade: %v", got)
	}
}
