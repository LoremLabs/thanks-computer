package webdav

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/authn"
	"github.com/loremlabs/thanks-computer/chassis/authn/authntest"
	"github.com/loremlabs/thanks-computer/chassis/config"
	chdrive "github.com/loremlabs/thanks-computer/chassis/drive"
)

// keeping gives the harness's store a clock the test steps, and lets
// collections keep. The clock starts a second after now: the harness's
// collection was made at the real time, and a collection's stamps never run
// behind its own last one.
func keeping(t *testing.T, h *harness) (clk *time.Time, at func(sec int) time.Time, name func(sec int) string) {
	t.Helper()
	t0 := time.Now().UTC().Truncate(time.Second).Add(time.Second)
	now := t0
	h.store.SetClock(func() time.Time { return now })
	l := h.store.Limits()
	l.MaxHistorySeconds = 7 * 24 * 3600
	h.store.SetLimits(l)
	at = func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	name = func(sec int) string { return at(sec).Format("2006-01-02T150405Z") }
	return &now, at, name
}

func keep(t *testing.T, h *harness, coll string) {
	t.Helper()
	if _, err := h.store.SetCollectionKeep(context.Background(), "acme", coll, 24*3600); err != nil {
		t.Fatalf("keep %s: %v", coll, err)
	}
}

func storePut(t *testing.T, h *harness, collID, p, body string) {
	t.Helper()
	if _, err := h.store.Put(context.Background(), collID, p, strings.NewReader(body), int64(len(body)), chdrive.PutOpts{}); err != nil {
		t.Fatalf("put %s: %v", p, err)
	}
}

// The drive as it was at a time is read under .snapshot/<time>/: listed,
// fetched and ranged like the drive itself, every address under that
// folder, and nothing of it there before the time or after the change.
func TestSnapshotRead(t *testing.T) {
	var conf config.Config
	insecure(&conf)
	h := newHarness(t, conf)
	ctx := context.Background()
	clk, at, name := keeping(t, h)
	h.store.Mkdir(ctx, h.coll.ID, "Files")
	storePut(t, h, h.coll.ID, "Files/a.txt", "one")
	storePut(t, h, h.coll.ID, "Files/b.txt", "bee")
	keep(t, h, "paris")

	// Three changes through the door itself, ten seconds apart.
	*clk = at(10)
	resp, _ := h.do(t, "PUT", "/drive/Files/a.txt", body("two!"), contentLength(4))
	want(t, resp, http.StatusNoContent, "replace a.txt")
	resp, _ = h.do(t, "DELETE", "/drive/Files/b.txt", nil)
	want(t, resp, http.StatusNoContent, "delete b.txt")
	*clk = at(20)
	resp, _ = h.do(t, "MOVE", "/drive/Files/", nil, hdr("Destination", "/drive/Docs/"))
	want(t, resp, http.StatusCreated, "move Files to Docs")
	*clk = at(60)

	// The top of the drive lists the folder, once; the folder lists itself.
	resp, out := h.do(t, "PROPFIND", "/drive/", nil, hdr("Depth", "1"))
	want(t, resp, http.StatusMultiStatus, "PROPFIND the drive")
	if strings.Count(out, "<href>/drive/.snapshot/</href>") != 1 || !strings.Contains(out, "/drive/Docs/") {
		t.Fatalf("the drive's listing: %s", out)
	}
	resp, out = h.do(t, "PROPFIND", "/drive/.snapshot/", nil, hdr("Depth", "1"))
	want(t, resp, http.StatusMultiStatus, "PROPFIND .snapshot")
	if strings.Count(out, "<href>") != 1 || !strings.Contains(out, "<href>/drive/.snapshot/</href>") {
		t.Fatalf(".snapshot lists more than itself with no time asked for: %s", out)
	}
	resp, _ = h.do(t, "PROPFIND", "/drive/.snapshot", nil, hdr("Depth", "0"))
	want(t, resp, http.StatusMultiStatus, "PROPFIND .snapshot without the slash")

	// Before the changes: Files, with both files, as they were.
	base := "/drive/.snapshot/" + name(5)
	resp, out = h.do(t, "PROPFIND", base+"/", nil, hdr("Depth", "1"))
	want(t, resp, http.StatusMultiStatus, "PROPFIND the drive as it was")
	if !strings.Contains(out, "<href>"+base+"/</href>") || !strings.Contains(out, "<href>"+base+"/Files/</href>") ||
		strings.Contains(out, "Docs") || strings.Contains(out, base+"/.snapshot") {
		t.Fatalf("the drive as it was at t0+5: %s", out)
	}
	resp, out = h.do(t, "PROPFIND", base+"/Files/", nil, hdr("Depth", "1"))
	want(t, resp, http.StatusMultiStatus, "PROPFIND Files as it was")
	if !strings.Contains(out, "<href>"+base+"/Files/a.txt</href>") || !strings.Contains(out, "<href>"+base+"/Files/b.txt</href>") {
		t.Fatalf("Files as it was: %s", out)
	}
	resp, got := h.do(t, "GET", base+"/Files/a.txt", nil)
	want(t, resp, http.StatusOK, "GET a.txt as it was")
	sum := sha256.Sum256([]byte("one"))
	if got != "one" || resp.Header.Get("ETag") != `"`+hex.EncodeToString(sum[:])+`"` {
		t.Errorf("a.txt as it was: %q, etag %s", got, resp.Header.Get("ETag"))
	}
	if lm, err := http.ParseTime(resp.Header.Get("Last-Modified")); err != nil || lm.After(at(0)) {
		t.Errorf("a.txt as it was: Last-Modified %q, want when that version was written", resp.Header.Get("Last-Modified"))
	}
	resp, _ = h.do(t, "HEAD", base+"/Files/b.txt", nil)
	want(t, resp, http.StatusOK, "HEAD b.txt as it was")
	resp, got = h.do(t, "GET", base+"/Files/a.txt", nil, hdr("Range", "bytes=1-2"))
	want(t, resp, http.StatusPartialContent, "a ranged GET as it was")
	if got != "ne" {
		t.Errorf("ranged: %q", got)
	}

	// The second of a change shows the change.
	for _, tc := range []struct {
		sec       int
		path      string
		code      int
		wantBytes string
	}{
		{9, "/Files/a.txt", 200, "one"},
		{10, "/Files/a.txt", 200, "two!"},
		{10, "/Files/b.txt", 404, ""},
		{19, "/Files/a.txt", 200, "two!"},
		{20, "/Files/a.txt", 404, ""},
		{20, "/Docs/a.txt", 200, "two!"},
		{19, "/Docs/a.txt", 404, ""},
		{60, "/Docs/a.txt", 200, "two!"},
	} {
		resp, got := h.do(t, "GET", "/drive/.snapshot/"+name(tc.sec)+tc.path, nil)
		if resp.StatusCode != tc.code || (tc.code == 200 && got != tc.wantBytes) {
			t.Errorf("t0+%d %s: status %d %q, want %d %q", tc.sec, tc.path, resp.StatusCode, got, tc.code, tc.wantBytes)
		}
	}
	// The other ways a time is written name the same second or minute.
	resp, got = h.do(t, "GET", "/drive/.snapshot/"+at(5).Format("2006-01-02T15:04:05Z")+"/Files/a.txt", nil)
	if resp.StatusCode != 200 || got != "one" {
		t.Errorf("a time with colons: %d %q", resp.StatusCode, got)
	}
	// What is not a time, and what the drive cannot show.
	for what, p := range map[string]string{
		"not a time":             "/drive/.snapshot/yesterday/Files/a.txt",
		"nearly a time":          "/drive/.snapshot/" + name(5) + "x/Files/a.txt",
		"a local time":           "/drive/.snapshot/" + at(5).Format("2006-01-02T150405") + "/Files/a.txt",
		"before its past begins": "/drive/.snapshot/" + name(-5) + "/Files/a.txt",
		"a time still to come":   "/drive/.snapshot/" + name(120) + "/Files/a.txt",
	} {
		if resp, _ := h.do(t, "GET", p, nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", what, resp.StatusCode)
		}
	}
	resp, _ = h.do(t, "PROPFIND", "/drive/.snapshot/"+name(-5)+"/", nil, hdr("Depth", "1"))
	want(t, resp, http.StatusNotFound, "PROPFIND a time before the drive's past")

	// The named mount carries its name through.
	resp, out = h.do(t, "PROPFIND", "/drive/paris/.snapshot/"+name(5)+"/Files/", nil, hdr("Depth", "1"))
	want(t, resp, http.StatusMultiStatus, "PROPFIND as it was, by the named mount")
	if !strings.Contains(out, "<href>/drive/paris/.snapshot/"+name(5)+"/Files/a.txt</href>") {
		t.Errorf("the named mount's addresses: %s", out)
	}

	// A credential that only reads, reads the past too.
	p, _ := authn.ParsePrincipal("acct:paris@pony.example.com")
	authntest.Grant(t, h.ids, "acme", p, "paris@pony.example.com", "bcdk-read-only", "drive:"+h.coll.ID+":read")
	resp, got = h.do(t, "GET", base+"/Files/a.txt", nil, auth("paris@pony.example.com", "bcdk-read-only"))
	if resp.StatusCode != 200 || got != "one" {
		t.Errorf("a read credential in the past: %d %q", resp.StatusCode, got)
	}
}

// Nothing under .snapshot is changed by anyone, whatever the method and
// however the path is written, and nothing is copied or moved into it.
func TestSnapshotIsReadOnly(t *testing.T) {
	var conf config.Config
	insecure(&conf)
	h := newHarness(t, conf)
	ctx := context.Background()
	clk, at, name := keeping(t, h)
	h.store.Mkdir(ctx, h.coll.ID, "Files")
	storePut(t, h, h.coll.ID, "Files/a.txt", "one")
	keep(t, h, "paris")
	*clk = at(10)
	storePut(t, h, h.coll.ID, "Files/a.txt", "two!")
	*clk = at(60)
	base := "/drive/.snapshot/" + name(5)

	before, err := h.store.List(ctx, h.coll.ID, chdrive.ListOpts{Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		method, path string
		b            io.Reader
		opts         []reqOpt
	}{
		{"PUT", base + "/Files/a.txt", body("x"), []reqOpt{contentLength(1)}},
		{"PUT", base + "/Files/new.txt", body("x"), []reqOpt{contentLength(1)}},
		{"PUT", "/drive/.snapshot/new.txt", body("x"), []reqOpt{contentLength(1)}},
		{"PUT", "/drive//.snapshot/" + name(5) + "/Files/a.txt", body("x"), []reqOpt{contentLength(1)}},
		{"DELETE", base + "/Files/a.txt", nil, nil},
		{"DELETE", base + "/", nil, nil},
		{"DELETE", "/drive/.snapshot/", nil, nil},
		{"MKCOL", base + "/Files/sub", nil, nil},
		{"MKCOL", "/drive/.snapshot/not-a-time/deeper", nil, nil},
		{"LOCK", base + "/Files/a.txt", nil, nil},
		{"UNLOCK", base + "/Files/a.txt", nil, nil},
		{"PROPPATCH", base + "/Files/a.txt", nil, nil},
		{"MOVE", base + "/Files/a.txt", nil, []reqOpt{hdr("Destination", "/drive/Files/back.txt")}},
		{"COPY", base + "/Files/a.txt", nil, []reqOpt{hdr("Destination", "/drive/Files/back.txt")}},
		{"MOVE", "/drive/Files/a.txt", nil, []reqOpt{hdr("Destination", base+"/Files/in.txt")}},
		{"COPY", "/drive/Files/a.txt", nil, []reqOpt{hdr("Destination", base+"/Files/in.txt")}},
		{"COPY", "/drive/Files/a.txt", nil, []reqOpt{hdr("Destination", "/drive/.snapshot/in.txt")}},
		{"MOVE", "/drive/Files/a.txt", nil, []reqOpt{hdr("Destination", "/drive//.snapshot/in.txt")}},
	} {
		resp, _ := h.do(t, c.method, c.path, c.b, c.opts...)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s (%v): status %d, want 403", c.method, c.path, resp.Request.Header.Get("Destination"), resp.StatusCode)
		}
	}
	after, err := h.store.List(ctx, h.coll.ID, chdrive.ListOpts{Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("the drive changed: %d rows, then %d", len(before), len(after))
	}
	for i := range after {
		if after[i].Path != before[i].Path || after[i].ETag != before[i].ETag {
			t.Errorf("the drive changed at %s", after[i].Path)
		}
	}
	if resp, got := h.do(t, "GET", base+"/Files/a.txt", nil); resp.StatusCode != 200 || got != "one" {
		t.Errorf("the past changed: %d %q", resp.StatusCode, got)
	}
}

// The folder is there only while the collection keeps. Before, and after it
// stops, `.snapshot` is a name like any other, and a folder a client made
// under it is the client's.
func TestSnapshotOnlyWhileTheCollectionKeeps(t *testing.T) {
	var conf config.Config
	insecure(&conf)
	h := newHarness(t, conf)
	ctx := context.Background()
	clk, at, name := keeping(t, h)

	resp, out := h.do(t, "PROPFIND", "/drive/", nil, hdr("Depth", "1"))
	want(t, resp, http.StatusMultiStatus, "PROPFIND a drive that does not keep")
	if strings.Contains(out, ".snapshot") {
		t.Fatalf("a drive that does not keep lists .snapshot: %s", out)
	}
	resp, _ = h.do(t, "GET", "/drive/.snapshot/"+name(0)+"/x", nil)
	want(t, resp, http.StatusNotFound, "a time on a drive that does not keep")
	// A real folder of that name, with a file.
	resp, _ = h.do(t, "MKCOL", "/drive/.snapshot", nil)
	want(t, resp, http.StatusCreated, "a client makes a folder named .snapshot")
	resp, _ = h.do(t, "PUT", "/drive/.snapshot/mine.txt", body("mine"), contentLength(4))
	want(t, resp, http.StatusCreated, "and writes in it")

	*clk = at(10)
	keep(t, h, "paris")
	resp, out = h.do(t, "PROPFIND", "/drive/", nil, hdr("Depth", "1"))
	want(t, resp, http.StatusMultiStatus, "PROPFIND the drive once it keeps")
	if strings.Count(out, "<href>/drive/.snapshot/</href>") != 1 {
		t.Fatalf("the drive lists .snapshot %d times: %s", strings.Count(out, "<href>/drive/.snapshot/</href>"), out)
	}
	resp, out = h.do(t, "PROPFIND", "/drive/.snapshot/", nil, hdr("Depth", "1"))
	want(t, resp, http.StatusMultiStatus, "PROPFIND .snapshot once it keeps")
	if strings.Contains(out, "mine.txt") {
		t.Errorf("the client's own file shows in the head's folder: %s", out)
	}
	resp, _ = h.do(t, "GET", "/drive/.snapshot/mine.txt", nil)
	want(t, resp, http.StatusNotFound, "the client's own file while the drive keeps")
	if _, ok, _ := h.store.Stat(ctx, h.coll.ID, ".snapshot/mine.txt"); !ok {
		t.Error("the client's own file is gone from the store")
	}

	if _, err := h.store.SetCollectionKeep(ctx, "acme", "paris", 0); err != nil {
		t.Fatal(err)
	}
	resp, got := h.do(t, "GET", "/drive/.snapshot/mine.txt", nil)
	if resp.StatusCode != 200 || got != "mine" {
		t.Errorf("the client's own file once the drive stops keeping: %d %q", resp.StatusCode, got)
	}
}

// A linked drive under a snapshot is that drive as of the same time, by its
// own past: one that keeps shows what it held, one that does not keep (or
// does not reach back that far) shows nothing there.
func TestSnapshotThroughALink(t *testing.T) {
	var conf config.Config
	insecure(&conf)
	h := newHarness(t, conf)
	ctx := context.Background()
	clk, at, name := keeping(t, h)
	// Made at the stepped clock, so their stamps follow it.
	red, _, err := h.store.EnsureCollection(ctx, "acme", "red")
	if err != nil {
		t.Fatal(err)
	}
	blue, _, _ := h.store.EnsureCollection(ctx, "acme", "blue")
	late, _, _ := h.store.EnsureCollection(ctx, "acme", "late")
	for _, c := range []chdrive.Collection{red, blue, late} {
		h.store.Mkdir(ctx, c.ID, "Files")
		storePut(t, h, c.ID, "Files/a.txt", "one "+c.Name)
	}
	if _, err := h.store.SetCollectionLinks(ctx, "acme", "paris", chdrive.Links{"ponies/red": "red", "ponies/blue": "blue", "ponies/late": "late"}); err != nil {
		t.Fatal(err)
	}
	keep(t, h, "paris")
	keep(t, h, "red")

	*clk = at(10)
	resp, _ := h.do(t, "PUT", "/drive/ponies/red/Files/a.txt", body("two red"), contentLength(7))
	want(t, resp, http.StatusNoContent, "replace a file in the linked drive, through the link")
	*clk = at(20)
	keep(t, h, "late") // its past begins after the time asked for
	*clk = at(60)

	base := "/drive/.snapshot/" + name(5)
	resp, out := h.do(t, "PROPFIND", base+"/", nil, hdr("Depth", "1"))
	want(t, resp, http.StatusMultiStatus, "PROPFIND the team drive as it was")
	if !strings.Contains(out, "<href>"+base+"/ponies/</href>") {
		t.Fatalf("the links' folder as it was: %s", out)
	}
	resp, out = h.do(t, "PROPFIND", base+"/ponies/", nil, hdr("Depth", "1"))
	want(t, resp, http.StatusMultiStatus, "PROPFIND the links as they were")
	if !strings.Contains(out, "<href>"+base+"/ponies/red/</href>") || strings.Contains(out, "/ponies/blue/") || strings.Contains(out, "/ponies/late/") {
		t.Fatalf("the links as they were: want red alone: %s", out)
	}
	resp, out = h.do(t, "PROPFIND", base+"/ponies/red/Files/", nil, hdr("Depth", "1"))
	want(t, resp, http.StatusMultiStatus, "PROPFIND a linked drive's folder as it was")
	if !strings.Contains(out, "<href>"+base+"/ponies/red/Files/a.txt</href>") {
		t.Fatalf("a linked drive's addresses as it was: %s", out)
	}
	resp, got := h.do(t, "GET", base+"/ponies/red/Files/a.txt", nil)
	if resp.StatusCode != 200 || got != "one red" {
		t.Errorf("a linked drive's file as it was: %d %q", resp.StatusCode, got)
	}
	resp, got = h.do(t, "GET", "/drive/ponies/red/Files/a.txt", nil)
	if resp.StatusCode != 200 || got != "two red" {
		t.Errorf("the linked drive's file now: %d %q", resp.StatusCode, got)
	}
	for _, name := range []string{"blue", "late"} {
		if resp, _ := h.do(t, "GET", base+"/ponies/"+name+"/Files/a.txt", nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s, which cannot show that time: status %d, want 404", name, resp.StatusCode)
		}
		if resp, _ := h.do(t, "PROPFIND", base+"/ponies/"+name+"/", nil, hdr("Depth", "1")); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s listed as of a time it cannot show: status %d", name, resp.StatusCode)
		}
	}
	// A linked drive has no .snapshot of its own in this tree: its past is
	// reached from the top.
	resp, out = h.do(t, "PROPFIND", "/drive/ponies/red/", nil, hdr("Depth", "1"))
	want(t, resp, http.StatusMultiStatus, "PROPFIND the linked drive now")
	if strings.Contains(out, ".snapshot") {
		t.Errorf("a linked drive lists .snapshot: %s", out)
	}
}

// A client asks for a time by making its folder: `mkdir .snapshot/<time>`.
// Nothing is made, and the time is then listed under .snapshot/, which is
// what a client that only opens what a folder lists needs. A credential
// that only reads may ask too, and that is the one thing it may send.
func TestSnapshotAskForATime(t *testing.T) {
	var conf config.Config
	insecure(&conf)
	h := newHarness(t, conf)
	ctx := context.Background()
	clk, at, name := keeping(t, h)
	h.store.Mkdir(ctx, h.coll.ID, "Files")
	storePut(t, h, h.coll.ID, "Files/a.txt", "one")
	keep(t, h, "paris")
	*clk = at(10)
	storePut(t, h, h.coll.ID, "Files/a.txt", "two!")
	*clk = at(60)
	listed := func(what string) string {
		t.Helper()
		resp, out := h.do(t, "PROPFIND", "/drive/.snapshot/", nil, hdr("Depth", "1"))
		want(t, resp, http.StatusMultiStatus, "PROPFIND .snapshot "+what)
		return out
	}

	// A valid time answers by its path without being asked for, and is
	// not listed for it.
	resp, got := h.do(t, "GET", "/drive/.snapshot/"+name(5)+"/Files/a.txt", nil)
	if resp.StatusCode != 200 || got != "one" {
		t.Fatalf("an unasked time by path: %d %q", resp.StatusCode, got)
	}
	if out := listed("before any ask"); strings.Count(out, "<href>") != 1 {
		t.Fatalf("a time is listed that nobody asked for: %s", out)
	}

	// Asked for, with the slash a client sends and without; twice.
	resp, _ = h.do(t, "MKCOL", "/drive/.snapshot/"+name(5)+"/", nil)
	want(t, resp, http.StatusCreated, "ask for a time")
	resp, _ = h.do(t, "MKCOL", "/drive/.snapshot/"+name(5), nil)
	want(t, resp, http.StatusCreated, "ask for it again")
	out := listed("after an ask")
	if strings.Count(out, "<href>") != 2 || !strings.Contains(out, "<href>/drive/.snapshot/"+name(5)+"/</href>") {
		t.Fatalf(".snapshot after an ask: %s", out)
	}
	if rows, _ := h.store.List(ctx, h.coll.ID, chdrive.ListOpts{Recursive: true}); len(rows) != 2 {
		t.Errorf("asking for a time made something in the drive: %d rows", len(rows))
	}
	// The name is listed as it was asked for.
	colons := at(7).Format("2006-01-02T15:04:05Z")
	resp, _ = h.do(t, "MKCOL", "/drive/.snapshot/"+colons+"/", nil)
	want(t, resp, http.StatusCreated, "ask for a time written with colons")
	if out := listed("after a second ask"); !strings.Contains(out, "/drive/.snapshot/"+colons+"/") && !strings.Contains(out, strings.ReplaceAll(colons, ":", "%3A")) {
		t.Errorf("the name as asked is not listed: %s", out)
	}

	// Refused, with words: not a time; a time the drive cannot show.
	for what, n := range map[string]string{"not a time": "yesterday", "before its past": name(-5), "still to come": name(600)} {
		resp, msg := h.do(t, "MKCOL", "/drive/.snapshot/"+n+"/", nil)
		if resp.StatusCode != http.StatusForbidden || len(strings.TrimSpace(msg)) < 20 {
			t.Errorf("ask for %s: status %d %q, want 403 with a sentence", what, resp.StatusCode, msg)
		}
	}
	if _, msg := h.do(t, "MKCOL", "/drive/.snapshot/yesterday/", nil); !strings.Contains(msg, "UTC time") {
		t.Errorf("the refusal of a name that is not a time does not say how a time is written: %q", msg)
	}
	_, msg := h.do(t, "MKCOL", "/drive/.snapshot/"+name(-5)+"/", nil)
	if !strings.Contains(msg, name(0)) {
		t.Errorf("the refusal does not say how far back the drive goes (%s): %q", name(0), msg)
	}
	if out := listed("after refusals"); strings.Count(out, "<href>") != 3 {
		t.Errorf("a refused ask is listed: %s", out)
	}

	// A credential that only reads asks, and still makes no folder.
	p, _ := authn.ParsePrincipal("acct:paris@pony.example.com")
	authntest.Grant(t, h.ids, "acme", p, "paris@pony.example.com", "bcdk-read-only", "drive:"+h.coll.ID+":read")
	ro := auth("paris@pony.example.com", "bcdk-read-only")
	resp, _ = h.do(t, "MKCOL", "/drive/.snapshot/"+name(20)+"/", nil, ro)
	want(t, resp, http.StatusCreated, "a read credential asks for a time")
	resp, _ = h.do(t, "MKCOL", "/drive/Other", nil, ro)
	want(t, resp, http.StatusForbidden, "a read credential makes a folder")
	resp, _ = h.do(t, "MKCOL", "/drive/.snapshot/"+name(20)+"/deeper", nil, ro)
	want(t, resp, http.StatusForbidden, "a read credential makes a folder inside a snapshot")

	// An hour after it was last used a time is no longer listed; reading
	// it keeps it. (The head renews at most once a minute for each, by its
	// own clock, so the first read here is the one that counts.)
	*clk = at(60 + 50*60)
	resp, _ = h.do(t, "GET", "/drive/.snapshot/"+name(20)+"/Files/a.txt", nil)
	want(t, resp, http.StatusOK, "read in an asked-for time 50 minutes on")
	*clk = at(60 + 61*60)
	out = listed("61 minutes on")
	if strings.Count(out, "<href>") != 2 || !strings.Contains(out, "/drive/.snapshot/"+name(20)+"/") {
		t.Errorf("61 minutes on, want the one that was read: %s", out)
	}
}
