package drive_test

import (
	"context"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/drive"
)

// A collection's stamps never run backwards. Each change takes its time
// under the collection's lock: the clock, or the collection's last stamp
// when that is later. Two nodes whose clocks differ, or two requests that
// read the clock in one order and took the lock in the other, would
// otherwise stamp a later change earlier, and a view of the drive as it was
// at a time would show two states of one path.
func TestStampsNeverRunBackwards(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	t0 := *clk
	if _, err := s.Mkdir(ctx, c.ID, "d"); err != nil {
		t.Fatal(err)
	}
	put(t, s, c.ID, "d/a.txt", "one")

	// Every change from here on is made with the clock ten seconds BEHIND
	// the change before it.
	*clk = t0.Add(-10 * time.Second)
	stamp := func(p string) time.Time {
		t.Helper()
		r, ok, err := s.Stat(ctx, c.ID, p)
		if err != nil || !ok {
			t.Fatalf("stat %s: found=%v err=%v", p, ok, err)
		}
		return r.UpdatedAt
	}
	check := func(what string, got time.Time) {
		t.Helper()
		if got.Before(t0) {
			t.Errorf("%s is stamped %s, before the change that came before it (%s)", what, got.Format(time.RFC3339), t0.Format(time.RFC3339))
		}
	}
	put(t, s, c.ID, "d/a.txt", "two") // a replace
	check("a replace", stamp("d/a.txt"))
	put(t, s, c.ID, "d/b.txt", "new")
	check("a new file", stamp("d/b.txt"))
	if _, err := s.Mkdir(ctx, c.ID, "e"); err != nil {
		t.Fatal(err)
	}
	check("a new folder", stamp("e"))
	if _, err := s.Move(ctx, c.ID, "d", "moved", false); err != nil {
		t.Fatal(err)
	}
	check("a moved folder", stamp("moved"))
	check("a file in a moved folder", stamp("moved/a.txt"))
	if _, err := s.Copy(ctx, c.ID, "moved/a.txt", "e/copy.txt", false); err != nil {
		t.Fatal(err)
	}
	check("a copy", stamp("e/copy.txt"))
	gone, err := s.Delete(ctx, c.ID, "moved/b.txt", drive.DeleteOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if !gone.Deleted || gone.DeletedAt.Before(t0) {
		t.Errorf("a delete is stamped %s, before %s", gone.DeletedAt.Format(time.RFC3339), t0.Format(time.RFC3339))
	}
	got, _, err := s.GetCollectionByID(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	check("the collection", got.UpdatedAt)

	// And the clock moving on is followed.
	*clk = t0.Add(time.Minute)
	put(t, s, c.ID, "e/later.txt", "later")
	if got := stamp("e/later.txt"); !got.Equal(t0.Add(time.Minute)) {
		t.Errorf("a change after the clock moved on is stamped %s", got.Format(time.RFC3339))
	}
}

// Setting a collection's policy or links is not a change of its files, and
// does not pull the collection's stamp back: a stack sets them on every
// ensure, from whichever node runs it.
func TestCollectionSettersDoNotMoveTimeBack(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	t0 := *clk
	put(t, s, c.ID, "a.txt", "one")

	*clk = t0.Add(-10 * time.Second)
	if _, err := s.SetCollectionLinks(ctx, c.Tenant, c.Name, drive.Links{}); err != nil {
		t.Fatal(err)
	}
	got, err := s.SetCollectionPolicy(ctx, c.Tenant, c.Name, drive.Policy{})
	if err != nil {
		t.Fatal(err)
	}
	if got.UpdatedAt.Before(t0) {
		t.Errorf("after the setters the collection is stamped %s, before its last change (%s)", got.UpdatedAt.Format(time.RFC3339), t0.Format(time.RFC3339))
	}
	put(t, s, c.ID, "a.txt", "two")
	r, _, _ := s.Stat(ctx, c.ID, "a.txt")
	if r.UpdatedAt.Before(t0) {
		t.Errorf("a replace after the setters is stamped %s, before the version it replaced (%s)", r.UpdatedAt.Format(time.RFC3339), t0.Format(time.RFC3339))
	}

	// A setter with the clock ahead does move it on.
	*clk = t0.Add(time.Minute)
	got, err = s.SetCollectionLinks(ctx, c.Tenant, c.Name, drive.Links{})
	if err != nil {
		t.Fatal(err)
	}
	if !got.UpdatedAt.Equal(t0.Add(time.Minute)) {
		t.Errorf("a setter with the clock ahead left the collection at %s", got.UpdatedAt.Format(time.RFC3339))
	}
}
