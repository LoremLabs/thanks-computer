package drive_test

import (
	"context"
	"errors"
	"testing"

	"github.com/loremlabs/thanks-computer/chassis/drive"
)

// A folder whose name is not ASCII moves with everything in it. Found
// 2026-12-14: the subtree's paths were rewritten with SUBSTR, which counts
// characters, from a length counted in bytes, so each path lost as many
// characters as the name has extra bytes (é/a.txt moved to X became Xa.txt).
func TestMoveFolderWithNonASCIIName(t *testing.T) {
	for _, name := range []string{"café", "日本", "é"} {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestStore(t)
			ctx := context.Background()
			c := newColl(t, s)
			if _, err := s.Mkdir(ctx, c.ID, name); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Mkdir(ctx, c.ID, name+"/sub"); err != nil {
				t.Fatal(err)
			}
			put(t, s, c.ID, name+"/a.txt", "a")
			put(t, s, c.ID, name+"/sub/b.txt", "b")
			if _, err := s.Move(ctx, c.ID, name, "moved", false); err != nil {
				t.Fatalf("move: %v", err)
			}
			for _, p := range []string{"moved", "moved/a.txt", "moved/sub", "moved/sub/b.txt"} {
				if _, ok, err := s.Stat(ctx, c.ID, p); err != nil || !ok {
					t.Errorf("after the move %q is not there (found=%v err=%v)", p, ok, err)
				}
			}
			rows, err := s.List(ctx, c.ID, drive.ListOpts{Path: "moved", Recursive: true})
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 3 {
				t.Errorf("below moved: %d rows, want 3", len(rows))
			}
			for _, r := range rows {
				if want := drive.ParentOf(r.Path); r.ParentPath != want {
					t.Errorf("%q has parent %q, want %q", r.Path, r.ParentPath, want)
				}
			}
			if got, _ := read(t, s, c.ID, "moved/sub/b.txt"); got != "b" {
				t.Errorf("moved/sub/b.txt reads %q", got)
			}
		})
	}
}

// Two folders that differ only in the case of their letters are two
// folders. Found 2026-12-14: on SQLite, LIKE ignores ASCII case, so a
// delete, a move or a listing of Docs also took what is under docs.
func TestSubtreeOperationsKeepToTheirOwnCase(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*drive.Store, string) {
		s, _ := newTestStore(t)
		c := newColl(t, s)
		for _, d := range []string{"Docs", "docs"} {
			if _, err := s.Mkdir(ctx, c.ID, d); err != nil {
				t.Fatal(err)
			}
		}
		put(t, s, c.ID, "Docs/upper.txt", "U")
		put(t, s, c.ID, "docs/lower.txt", "l")
		return s, c.ID
	}
	t.Run("delete", func(t *testing.T) {
		s, id := setup(t)
		if _, err := s.Delete(ctx, id, "Docs", drive.DeleteOpts{}); err != nil {
			t.Fatal(err)
		}
		if _, ok, _ := s.Stat(ctx, id, "docs/lower.txt"); !ok {
			t.Error("deleting Docs took docs/lower.txt")
		}
	})
	t.Run("move", func(t *testing.T) {
		s, id := setup(t)
		if _, err := s.Move(ctx, id, "Docs", "Moved", false); err != nil {
			t.Fatal(err)
		}
		if _, ok, _ := s.Stat(ctx, id, "docs/lower.txt"); !ok {
			t.Error("moving Docs took docs/lower.txt")
		}
		if _, ok, _ := s.Stat(ctx, id, "Moved/upper.txt"); !ok {
			t.Error("Moved/upper.txt is not there")
		}
	})
	t.Run("list", func(t *testing.T) {
		s, id := setup(t)
		rows, err := s.List(ctx, id, drive.ListOpts{Path: "Docs", Recursive: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Path != "Docs/upper.txt" {
			t.Errorf("below Docs: %v", paths(rows))
		}
	})
}

// A folder cannot be moved onto a folder that holds it. Found 2026-12-14:
// with overwrite, the destination was tombstoned with everything in it, the
// source included, the tombstone was then renamed, and the move answered
// success with nothing left.
func TestMoveOntoOwnAncestorIsRefused(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	c := newColl(t, s)
	s.Mkdir(ctx, c.ID, "a")
	s.Mkdir(ctx, c.ID, "a/b")
	put(t, s, c.ID, "a/b/x.txt", "x")
	put(t, s, c.ID, "a/keep.txt", "k")
	for _, overwrite := range []bool{true, false} {
		if _, err := s.Move(ctx, c.ID, "a/b", "a", overwrite); err == nil {
			t.Errorf("Move a/b onto a (overwrite=%v) answered success", overwrite)
		} else if overwrite && !errors.Is(err, drive.ErrCycle) {
			t.Errorf("Move a/b onto a with overwrite: %v, want ErrCycle", err)
		}
	}
	if _, err := s.Move(ctx, c.ID, "a/b/x.txt", "a", true); !errors.Is(err, drive.ErrCycle) {
		t.Errorf("Move of a file onto the folder that holds it: %v, want ErrCycle", err)
	}
	for _, p := range []string{"a", "a/b", "a/b/x.txt", "a/keep.txt"} {
		if _, ok, _ := s.Stat(ctx, c.ID, p); !ok {
			t.Errorf("%q is gone", p)
		}
	}
}

func paths(rows []drive.Resource) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Path)
	}
	return out
}
