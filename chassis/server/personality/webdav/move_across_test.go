package webdav

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/loremlabs/thanks-computer/chassis/config"
	chdrive "github.com/loremlabs/thanks-computer/chassis/drive"
)

func storeRead(t *testing.T, h *harness, collID, p string) (string, bool) {
	t.Helper()
	rc, _, err := h.store.Open(context.Background(), collID, p)
	if err != nil {
		return "", false
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	return string(b), true
}

// A move between two drives one login sees is a move: the file or the
// folder arrives in the other collection and leaves this one. Found
// 2026-12-14: it was refused (502) on the word that a client then copies,
// and Finder does not. A folder dragged from a team drive's top level into
// a pony's Files failed, twice.
func TestMoveAcrossLinkedDrives(t *testing.T) {
	var conf config.Config
	insecure(&conf)
	h := newHarness(t, conf)
	ctx := context.Background()
	red, _, err := h.store.EnsureCollection(ctx, "acme", "red")
	if err != nil {
		t.Fatal(err)
	}
	blue, _, _ := h.store.EnsureCollection(ctx, "acme", "blue")
	for _, c := range []chdrive.Collection{red, blue} {
		h.store.Mkdir(ctx, c.ID, "Files")
		h.store.Mkdir(ctx, c.ID, "Kept")
	}
	if _, err := h.store.SetCollectionLinks(ctx, "acme", "paris", chdrive.Links{"ponies/red": "red", "ponies/blue": "blue"}); err != nil {
		t.Fatal(err)
	}
	// What the stack keeps for itself in red: nothing is moved in or out.
	if _, err := h.store.SetCollectionPolicy(ctx, "acme", "red", chdrive.Policy{"Kept": {chdrive.VerbMoveIn: chdrive.ModeDeny, chdrive.VerbMoveOut: chdrive.ModeDeny}}); err != nil {
		t.Fatal(err)
	}
	storePut(t, h, red.ID, "Kept/held.txt", "held")
	h.store.Mkdir(ctx, h.coll.ID, "jennifer")
	h.store.Mkdir(ctx, h.coll.ID, "jennifer/sub")
	storePut(t, h, h.coll.ID, "jennifer/a.txt", "a of jennifer")
	storePut(t, h, h.coll.ID, "jennifer/sub/b.txt", "b of jennifer")
	storePut(t, h, h.coll.ID, "top.txt", "top")
	dest := func(p string) reqOpt { return hdr("Destination", h.srv.URL+p) }

	// A folder, from the login's own drive into a linked one.
	resp, _ := h.do(t, "MOVE", "/drive/jennifer/", nil, dest("/drive/ponies/red/Files/jennifer/"))
	want(t, resp, http.StatusCreated, "MOVE a folder into a linked drive")
	for p, wantBody := range map[string]string{"Files/jennifer/a.txt": "a of jennifer", "Files/jennifer/sub/b.txt": "b of jennifer"} {
		if got, ok := storeRead(t, h, red.ID, p); !ok || got != wantBody {
			t.Errorf("in the linked drive %s reads %q (found=%v)", p, got, ok)
		}
	}
	if _, ok, _ := h.store.Stat(ctx, h.coll.ID, "jennifer"); ok {
		t.Error("the folder is still in the drive it was moved out of")
	}
	if rows, _ := h.store.List(ctx, h.coll.ID, chdrive.ListOpts{Path: "jennifer", Recursive: true}); len(rows) != 0 {
		t.Errorf("%d rows of the moved folder are still in the drive it left", len(rows))
	}

	// A file, from a linked drive back to the login's own, and between two
	// linked drives.
	resp, _ = h.do(t, "MOVE", "/drive/ponies/red/Files/jennifer/a.txt", nil, dest("/drive/a-back.txt"))
	want(t, resp, http.StatusCreated, "MOVE a file out of a linked drive")
	if got, ok := storeRead(t, h, h.coll.ID, "a-back.txt"); !ok || got != "a of jennifer" {
		t.Errorf("a-back.txt reads %q (found=%v)", got, ok)
	}
	if _, ok, _ := h.store.Stat(ctx, red.ID, "Files/jennifer/a.txt"); ok {
		t.Error("the file is still in the linked drive it left")
	}
	resp, _ = h.do(t, "MOVE", "/drive/ponies/red/Files/jennifer/", nil, dest("/drive/ponies/blue/Files/jennifer/"))
	want(t, resp, http.StatusCreated, "MOVE a folder between two linked drives")
	if got, ok := storeRead(t, h, blue.ID, "Files/jennifer/sub/b.txt"); !ok || got != "b of jennifer" {
		t.Errorf("between two linked drives: %q (found=%v)", got, ok)
	}
	if _, ok, _ := h.store.Stat(ctx, red.ID, "Files/jennifer"); ok {
		t.Error("the folder is still in the first linked drive")
	}

	// Onto something that is there: refused when the client says not to
	// overwrite, replaced otherwise; the source stays when it is refused.
	storePut(t, h, blue.ID, "Files/top.txt", "blue's own")
	resp, _ = h.do(t, "MOVE", "/drive/top.txt", nil, dest("/drive/ponies/blue/Files/top.txt"), hdr("Overwrite", "F"))
	want(t, resp, http.StatusPreconditionFailed, "MOVE across onto a file, Overwrite: F")
	if got, _ := storeRead(t, h, blue.ID, "Files/top.txt"); got != "blue's own" {
		t.Errorf("a refused move changed the destination: %q", got)
	}
	if _, ok := storeRead(t, h, h.coll.ID, "top.txt"); !ok {
		t.Error("a refused move took the source")
	}
	resp, _ = h.do(t, "MOVE", "/drive/top.txt", nil, dest("/drive/ponies/blue/Files/top.txt"))
	want(t, resp, http.StatusNoContent, "MOVE across onto a file, overwriting")
	if got, _ := storeRead(t, h, blue.ID, "Files/top.txt"); got != "top" {
		t.Errorf("after an overwriting move the destination reads %q", got)
	}
	if _, ok := storeRead(t, h, h.coll.ID, "top.txt"); ok {
		t.Error("after an overwriting move the source is still there")
	}

	// Each drive's policy holds at its own end, and nothing moves when
	// either refuses.
	resp, _ = h.do(t, "MOVE", "/drive/a-back.txt", nil, dest("/drive/ponies/red/Kept/in.txt"))
	want(t, resp, http.StatusForbidden, "MOVE into a subtree the linked drive refuses")
	resp, _ = h.do(t, "MOVE", "/drive/ponies/red/Kept/held.txt", nil, dest("/drive/out.txt"))
	want(t, resp, http.StatusForbidden, "MOVE out of a subtree the linked drive refuses")
	if _, ok := storeRead(t, h, h.coll.ID, "a-back.txt"); !ok {
		t.Error("a move the destination's policy refused took the source")
	}
	if _, ok, _ := h.store.Stat(ctx, red.ID, "Kept/in.txt"); ok {
		t.Error("a refused move arrived")
	}
	if _, ok := storeRead(t, h, red.ID, "Kept/held.txt"); !ok {
		t.Error("a move the source's policy refused took the source")
	}
	if _, ok, _ := h.store.Stat(ctx, h.coll.ID, "out.txt"); ok {
		t.Error("a move the source's policy refused arrived")
	}

	// A destination with no folder to be in: nothing moves.
	resp, _ = h.do(t, "MOVE", "/drive/a-back.txt", nil, dest("/drive/ponies/blue/Nowhere/x.txt"))
	want(t, resp, http.StatusConflict, "MOVE across into a folder that is not there")
	if _, ok := storeRead(t, h, h.coll.ID, "a-back.txt"); !ok {
		t.Error("a move that could not arrive took the source")
	}

	// A linked drive itself is still not a thing to move.
	resp, _ = h.do(t, "MOVE", "/drive/ponies/red/", nil, dest("/drive/ponies/blue/Files/red/"))
	want(t, resp, http.StatusForbidden, "MOVE a linked drive itself")
}
