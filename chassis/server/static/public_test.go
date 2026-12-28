package static

import (
	"slices"
	"testing"

	"go.uber.org/zap"
)

// PublicHashes must agree with what Lookup serves.
func TestPublicHashes(t *testing.T) {
	db := tenantDB(t)
	insTenant(t, db, "t1", "acme", false)
	insTenant(t, db, "t2", "gone", true)
	insStack(t, db, "s1", "t1", "web", 1)
	insStack(t, db, "s2", "t1", "book", 2)
	insStack(t, db, "s3", "t2", "web", 3)
	for _, p := range []string{"a.html", "b.html", "c.html", "_data/1.html", "_app/x.js", "sub/_priv/y"} {
		insFile(t, db, 1, "FILES/"+p, "", hhex(p))
	}
	insFile(t, db, 1, "FILES/"+PublicMarker("_app"), "", hhex("m"))
	insFile(t, db, 2, "FILES/_data/0.html", "", hhex("drip"))
	insFile(t, db, 2, "FILES/a-copy.html", "", hhex("a.html"))
	insFile(t, db, 3, "FILES/z.html", "", hhex("z"))
	insFile(t, db, 9, "FILES/old.html", "", hhex("old")) // not an active version

	ix := NewIndex("", zap.NewNop())
	if err := ix.RebuildTenant(db); err != nil {
		t.Fatal(err)
	}
	got := ix.PublicHashes(100)
	want := []string{hhex("a.html"), hhex("b.html"), hhex("c.html"), hhex("_app/x.js")}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("got %d hashes %v\nwant %v", len(got), got, want)
	}
	for _, p := range []string{"/a.html", "/b.html", "/c.html", "/_app/x.js", "/_data/1.html", "/sub/_priv/y"} {
		r := ix.Lookup("acme", "web", p)
		if r.Found != slices.Contains(got, hhex(p[1:])) {
			t.Errorf("%s: served=%v, listed=%v", p, r.Found, !r.Found)
		}
	}
	if n := len(ix.PublicHashes(1)); n != 2 {
		t.Fatalf("perStack=1 gave %d hashes, want 2 (one from each of two stacks)", n)
	}
	if n := len(NewIndex("", zap.NewNop()).PublicHashes(10)); n != 0 {
		t.Fatalf("empty index gave %d", n)
	}
}
