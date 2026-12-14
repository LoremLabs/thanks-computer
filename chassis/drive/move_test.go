package drive_test

import (
	"context"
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
