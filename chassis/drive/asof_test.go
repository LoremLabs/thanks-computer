package drive_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/drive"
)

func readAt(t *testing.T, s *drive.Store, collID, p string, at time.Time) string {
	t.Helper()
	rc, _, err := s.OpenAt(context.Background(), collID, p, at)
	if err != nil {
		t.Fatalf("OpenAt %s at %s: %v", p, stampOf(at), err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read %s at %s: %v", p, stampOf(at), err)
	}
	return string(b)
}

func namesAt(t *testing.T, s *drive.Store, collID, dir string, at time.Time) string {
	t.Helper()
	rows, err := s.ListAt(context.Background(), collID, dir, at)
	if err != nil {
		t.Fatalf("ListAt %q at %s: %v", dir, stampOf(at), err)
	}
	return strings.Join(paths(rows), " ")
}

// A drive read as of a time is the drive after every change stamped at or
// before that time.
func TestAsOfReads(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	t0 := *clk
	at := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	s.Mkdir(ctx, c.ID, "d")
	put(t, s, c.ID, "d/a.txt", "one")
	put(t, s, c.ID, "top.txt", "top")
	keepOn(t, s, c.ID, t0)

	*clk = at(10)
	put(t, s, c.ID, "d/a.txt", "two!")
	*clk = at(20)
	if _, err := s.Move(ctx, c.ID, "d", "e", false); err != nil {
		t.Fatal(err)
	}
	*clk = at(30)
	if _, err := s.Delete(ctx, c.ID, "top.txt", drive.DeleteOpts{}); err != nil {
		t.Fatal(err)
	}
	*clk = at(40)
	put(t, s, c.ID, "e/a.txt", "three")
	*clk = at(60)

	for _, tc := range []struct {
		sec       int
		root, dir string // the listing of the root, and of d or e
		file, got string // a file and what it reads
	}{
		{0, "d top.txt", "d/a.txt", "d/a.txt", "one"},
		{9, "d top.txt", "d/a.txt", "d/a.txt", "one"},
		{10, "d top.txt", "d/a.txt", "d/a.txt", "two!"}, // the state at the END of the second
		{19, "d top.txt", "d/a.txt", "d/a.txt", "two!"},
		{20, "e top.txt", "e/a.txt", "e/a.txt", "two!"},
		{29, "e top.txt", "e/a.txt", "top.txt", "top"},
		{30, "e", "e/a.txt", "e/a.txt", "two!"},
		{40, "e", "e/a.txt", "e/a.txt", "three"},
		{60, "e", "e/a.txt", "e/a.txt", "three"},
	} {
		tm := at(tc.sec)
		if got := namesAt(t, s, c.ID, "", tm); got != tc.root {
			t.Errorf("t0+%d: the root lists %q, want %q", tc.sec, got, tc.root)
		}
		dir := strings.SplitN(tc.dir, "/", 2)[0]
		if got := namesAt(t, s, c.ID, dir, tm); got != tc.dir {
			t.Errorf("t0+%d: %s lists %q, want %q", tc.sec, dir, got, tc.dir)
		}
		if got := readAt(t, s, c.ID, tc.file, tm); got != tc.got {
			t.Errorf("t0+%d: %s reads %q, want %q", tc.sec, tc.file, got, tc.got)
		}
	}
	// What was not there then is not found.
	for _, tc := range []struct {
		sec int
		p   string
	}{{19, "e"}, {19, "e/a.txt"}, {20, "d"}, {20, "d/a.txt"}, {30, "top.txt"}, {60, "never.txt"}} {
		if _, ok, err := s.StatAt(ctx, c.ID, tc.p, at(tc.sec)); err != nil || ok {
			t.Errorf("t0+%d: %s is there (found=%v err=%v)", tc.sec, tc.p, ok, err)
		}
		if _, _, err := s.OpenAt(ctx, c.ID, tc.p, at(tc.sec)); !errors.Is(err, drive.ErrNotFound) {
			t.Errorf("t0+%d: OpenAt %s: %v, want not found", tc.sec, tc.p, err)
		}
	}
	// A state says when it began, and a moved file keeps its id.
	live, _, _ := s.Stat(ctx, c.ID, "e/a.txt")
	old, ok, _ := s.StatAt(ctx, c.ID, "d/a.txt", at(15))
	if !ok || !old.UpdatedAt.Equal(at(10)) || old.ResourceID != live.ResourceID || old.Size != 4 || old.Depth != 2 || old.ParentPath != "d" {
		t.Errorf("d/a.txt at t0+15: %+v", old)
	}
	// The root is the collection; a folder does not open.
	if r, ok, err := s.StatAt(ctx, c.ID, "", at(15)); err != nil || !ok || !r.IsDir() {
		t.Errorf("the root at t0+15: %+v found=%v err=%v", r, ok, err)
	}
	if _, _, err := s.OpenAt(ctx, c.ID, "d", at(15)); !errors.Is(err, drive.ErrIsDirectory) {
		t.Errorf("OpenAt of a folder: %v", err)
	}
}

// A collection shows no time before its past begins, none that is still to
// come, and none at all when it does not keep. Each as-of read says so for
// itself.
func TestAsOfHorizon(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	t0 := *clk
	put(t, s, c.ID, "a.txt", "one")
	refused := func(what string, id string, tm time.Time, want error) {
		t.Helper()
		if _, _, err := s.StatAt(ctx, id, "a.txt", tm); !errors.Is(err, want) {
			t.Errorf("%s: StatAt: %v, want %v", what, err, want)
		}
		if _, err := s.ListAt(ctx, id, "", tm); !errors.Is(err, want) {
			t.Errorf("%s: ListAt: %v, want %v", what, err, want)
		}
		if _, _, err := s.OpenAt(ctx, id, "a.txt", tm); !errors.Is(err, want) {
			t.Errorf("%s: OpenAt: %v, want %v", what, err, want)
		}
	}
	refused("a collection that does not keep", c.ID, t0, drive.ErrNoPast)
	refused("no such collection", "dc_nope", t0, drive.ErrNotFound)

	*clk = t0.Add(time.Minute)
	keepOn(t, s, c.ID, *clk) // its past begins a minute after the file was made
	*clk = t0.Add(2 * time.Minute)
	refused("before its past begins", c.ID, t0.Add(59*time.Second), drive.ErrNoPast)
	refused("a time still to come", c.ID, t0.Add(2*time.Minute+time.Second), drive.ErrNoPast)
	if got := readAt(t, s, c.ID, "a.txt", t0.Add(time.Minute)); got != "one" {
		t.Errorf("at the first second of its past a.txt reads %q", got)
	}
	if got := readAt(t, s, c.ID, "a.txt", t0.Add(2*time.Minute)); got != "one" {
		t.Errorf("now, a.txt reads %q", got)
	}

	// The window: keep 30 s, now a minute past the beginning.
	if _, err := s.DB().Exec(`UPDATE drive_collections SET keep_seconds = 30 WHERE id = ?`, c.ID); err != nil {
		t.Fatal(err)
	}
	refused("older than the window", c.ID, t0.Add(89*time.Second), drive.ErrNoPast)
	if got := readAt(t, s, c.ID, "a.txt", t0.Add(90*time.Second)); got != "one" {
		t.Errorf("at the window's edge a.txt reads %q", got)
	}
	got, _, _ := s.GetCollectionByID(ctx, c.ID)
	if h, ok := got.Horizon(*clk); !ok || !h.Equal(t0.Add(90*time.Second)) {
		t.Errorf("horizon %s found=%v", h.Format(time.RFC3339), ok)
	}
}

type seen struct {
	Kind, ETag string
	Size       int64
}

// TestAsOfMatchesRecordedListings is the test the whole view rests on: a
// long random run of every kind of change, with a clock that stands still,
// steps and sometimes falls behind, recording the drive's full listing
// after each change. Then, for every recorded second and the seconds in
// between, the drive read as of that time must be exactly what was
// recorded, down to the bytes. The seed is logged: a failure is replayed
// by putting it in the list.
func TestAsOfMatchesRecordedListings(t *testing.T) {
	for _, seed := range []int64{1, 2, 3, 20261214, time.Now().UnixNano()} {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) { asOfProperty(t, seed, 300) })
	}
}

func asOfProperty(t *testing.T, seed int64, steps int) {
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewSource(seed))
	s, clk := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	t0 := *clk
	keepOn(t, s, c.ID, t0)

	// Few names, so paths collide; two that differ only in case and one
	// that is not ASCII, which the subtree statements once got wrong.
	segs := []string{"a", "b", "c", "Docs", "docs", "é"}
	bodies := []string{"one", "two!", "three", ""}
	anyPath := func() string {
		n := 1 + rng.Intn(3)
		parts := make([]string, n)
		for i := range parts {
			parts[i] = segs[rng.Intn(len(segs))]
		}
		return strings.Join(parts, "/")
	}
	liveNow := func() map[string]seen {
		rows, err := s.List(ctx, c.ID, drive.ListOpts{Recursive: true})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		m := map[string]seen{}
		for _, r := range rows {
			m[r.Path] = seen{r.Kind, r.ETag, r.Size}
		}
		return m
	}
	somePath := func() string {
		m := liveNow()
		if len(m) == 0 || rng.Intn(5) == 0 {
			return anyPath()
		}
		ks := make([]string, 0, len(m))
		for k := range m {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		return ks[rng.Intn(len(ks))]
	}
	expected := func(err error) bool {
		for _, e := range []error{drive.ErrNoParent, drive.ErrExists, drive.ErrCycle, drive.ErrIsDirectory, drive.ErrNotDirectory, drive.ErrNotFound, drive.ErrBadPath} {
			if errors.Is(err, e) {
				return true
			}
		}
		return false
	}

	recorded := map[time.Time]map[string]seen{t0: {}}
	wall := t0
	for i := 0; i < steps; i++ {
		wall = wall.Add(time.Duration(rng.Intn(4)) * time.Second) // often no step at all
		*clk = wall
		if rng.Intn(8) == 0 {
			*clk = wall.Add(-time.Duration(1+rng.Intn(5)) * time.Second) // this node's clock is behind
		}
		var what string
		var err error
		switch op := rng.Intn(10); {
		case op < 3:
			p, body := anyPath(), bodies[rng.Intn(len(bodies))]
			what = "put " + p
			_, err = s.Put(ctx, c.ID, p, strings.NewReader(body), int64(len(body)), drive.PutOpts{})
		case op < 5:
			p := anyPath()
			what = "mkdir " + p
			_, err = s.Mkdir(ctx, c.ID, p)
		case op < 6:
			p := somePath()
			what = "delete " + p
			_, err = s.Delete(ctx, c.ID, p, drive.DeleteOpts{})
		case op < 8:
			from, to, over := somePath(), anyPath(), rng.Intn(2) == 0
			what = fmt.Sprintf("move %s to %s overwrite=%v", from, to, over)
			_, err = s.Move(ctx, c.ID, from, to, over)
		default:
			from, to, over := somePath(), anyPath(), rng.Intn(2) == 0
			what = fmt.Sprintf("copy %s to %s overwrite=%v", from, to, over)
			_, err = s.Copy(ctx, c.ID, from, to, over)
		}
		if err != nil && !expected(err) {
			t.Fatalf("step %d (%s): %v", i, what, err)
		}
		got, _, gerr := s.GetCollectionByID(ctx, c.ID)
		if gerr != nil {
			t.Fatal(gerr)
		}
		recorded[got.UpdatedAt] = liveNow() // the last change of a second is what that second shows
	}

	stamps := make([]time.Time, 0, len(recorded))
	for tm := range recorded {
		stamps = append(stamps, tm)
	}
	sort.Slice(stamps, func(i, j int) bool { return stamps[i].Before(stamps[j]) })
	last := stamps[len(stamps)-1]
	*clk = last.Add(10 * time.Second)

	viewAt := func(tm time.Time) map[string]seen {
		m := map[string]seen{}
		dirs := []string{""}
		for len(dirs) > 0 {
			dir := dirs[0]
			dirs = dirs[1:]
			rows, err := s.ListAt(ctx, c.ID, dir, tm)
			if err != nil {
				t.Fatalf("ListAt %q at %s: %v", dir, stampOf(tm), err)
			}
			for _, r := range rows {
				if _, dup := m[r.Path]; dup {
					t.Fatalf("at %s the path %s is listed twice", stampOf(tm), r.Path)
				}
				m[r.Path] = seen{r.Kind, r.ETag, r.Size}
				if r.IsDir() {
					dirs = append(dirs, r.Path)
				}
			}
		}
		return m
	}
	show := func(m map[string]seen) string {
		ks := make([]string, 0, len(m))
		for k, v := range m {
			ks = append(ks, fmt.Sprintf("%s(%s %d %.6s)", k, v.Kind, v.Size, v.ETag))
		}
		sort.Strings(ks)
		return strings.Join(ks, " ")
	}
	check := func(tm time.Time, want map[string]seen, exact bool) {
		got := viewAt(tm)
		if show(got) != show(want) {
			t.Fatalf("seed %d: the drive as of %s (t0+%ds)\n  is:   %s\n  was:  %s", seed, stampOf(tm), int(tm.Sub(t0).Seconds()), show(got), show(want))
		}
		// One state a path, in the rows themselves and not only after the
		// read has chosen between them.
		var n int
		st := stampOf(tm)
		if err := s.DB().QueryRow(`SELECT
			(SELECT COUNT(*) FROM drive_resources WHERE collection_id = ? AND deleted_at IS NULL AND updated_at <= ?) +
			(SELECT COUNT(*) FROM drive_history WHERE collection_id = ? AND from_at <= ? AND to_at > ?)`,
			c.ID, st, c.ID, st, st).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != len(want) {
			t.Fatalf("seed %d: as of %s the rows hold %d states for %d paths", seed, st, n, len(want))
		}
		if !exact {
			return
		}
		for p, w := range want {
			r, ok, err := s.StatAt(ctx, c.ID, p, tm)
			if err != nil || !ok || r.Kind != w.Kind || r.ETag != w.ETag || r.Size != w.Size {
				t.Fatalf("seed %d: StatAt %s at %s: %+v found=%v err=%v, want %+v", seed, p, st, r, ok, err, w)
			}
			if w.Kind != drive.KindFile {
				continue
			}
			rc, _, err := s.OpenAt(ctx, c.ID, p, tm)
			if err != nil {
				t.Fatalf("seed %d: OpenAt %s at %s: %v", seed, p, st, err)
			}
			h := sha256.New()
			nb, err := io.Copy(h, rc)
			rc.Close()
			if err != nil || nb != w.Size || hex.EncodeToString(h.Sum(nil)) != w.ETag {
				t.Fatalf("seed %d: %s at %s reads %d bytes with hash %x, want %d and %s (err %v)", seed, p, st, nb, h.Sum(nil), w.Size, w.ETag, err)
			}
		}
	}
	for i, tm := range stamps {
		check(tm, recorded[tm], true)
		// A second in which nothing changed shows what the one before did.
		if next := tm.Add(time.Second); i+1 < len(stamps) && next.Before(stamps[i+1]) {
			check(next, recorded[tm], false)
		}
	}
	check(last.Add(10*time.Second), recorded[last], false)

	// An object is held by at most one ended state that owns its bytes: it
	// lives from one put to the next put or delete of its file. (A moved
	// state shares its object with a later one.) The byte limit counts on it.
	var twice int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM (SELECT object_key FROM drive_history
		WHERE collection_id = ? AND kind = 'file' AND cause IN ('replaced', 'deleted')
		GROUP BY object_key HAVING COUNT(*) > 1) x`, c.ID).Scan(&twice); err != nil {
		t.Fatal(err)
	}
	if twice != 0 {
		t.Errorf("seed %d: %d objects are held by more than one replaced or deleted state", seed, twice)
	}
	var states int
	s.DB().QueryRow(`SELECT COUNT(*) FROM drive_history WHERE collection_id = ?`, c.ID).Scan(&states)
	t.Logf("%d changes, %d seconds, %d ended states", steps, len(stamps), states)
}
