package server

import (
	"context"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/blob"
	"github.com/loremlabs/thanks-computer/chassis/filecas"
	"github.com/loremlabs/thanks-computer/chassis/operation"
	"github.com/loremlabs/thanks-computer/chassis/processor"
)

// send runs blob/send for a GET with the given WITH meta and extra request
// JSON, from the source src.
func send(t *testing.T, d blobDeps, tenant, src, meta, in string) string {
	t.Helper()
	ctx := operation.WithMeta(processor.WithSource(processor.WithTenant(context.Background(), tenant), src), meta)
	pl, err := blobSend(ctx, d, []byte(in))
	if err != nil {
		t.Fatalf("Go error (must be envelope-surfaced): %v", err)
	}
	return pl.Raw
}

const sendGET = `{"_txc":{"op":"demo/100/send","web":{"req":{"method":"GET"}}}}`

func TestBlobSend(t *testing.T) {
	d := newBlobDeps(t, 4) // the envelope's cap: nothing goes in it, so it does not apply
	d.maxBytes = 0
	body := []byte("a picture, say")
	wantOK(t, callBlob(t, blobPut, d, "acme", `{"name":"pics/a.jpg","value":"`+b64(body)+`"}`, ""))
	wantOK(t, callBlob(t, blobPut, d, "acme",
		`{"name":"pics/in.jpg","value":"`+b64(body)+`","permissions":["blob:internal:read"],"grants":["blob:*:*"]}`, ""))
	d.maxBytes = 4
	sha := shaOf(body)

	out := send(t, d, "acme", "http", `{"name":"pics/a.jpg","cache_control":"public, max-age=60"}`, sendGET)
	wantOK(t, out)
	h := gjson.Get(out, "_txc.web.res.headers")
	if gjson.Get(out, "_txc.web.res.status").Int() != 200 || !gjson.Get(out, "_txc.halt").Bool() ||
		h.Get("content-type.0").String() != "image/jpeg" || h.Get("etag.0").String() != `"`+sha+`"` ||
		h.Get("cache-control.0").String() != "public, max-age=60" {
		t.Fatalf("send = %s", out)
	}
	if s, ok := blob.SentFrom(out); !ok || s != (blob.Sent{SHA256: sha, Size: int64(len(body)), Public: true}) {
		t.Fatalf("reference = %+v %v", s, ok)
	}
	if strings.Contains(out, b64(body)) || gjson.Get(out, "_txc.web.res.body").Exists() {
		t.Errorf("the bytes are in the envelope: %s", out)
	}

	// No cache_control: nothing public.
	if s, _ := blob.SentFrom(send(t, d, "acme", "http", `{"name":"pics/a.jpg"}`, sendGET)); s.SHA256 != sha || s.Public {
		t.Errorf("default policy is public: %+v", s)
	}

	// The client has it: 304, and no reference.
	out = send(t, d, "acme", "http", `{"name":"pics/a.jpg"}`,
		`{"_txc":{"web":{"req":{"method":"GET","headers":{"If-None-Match":["\"`+sha+`\""]}}}}}`)
	if _, ok := blob.SentFrom(out); ok || gjson.Get(out, "_txc.web.res.status").Int() != 304 || !gjson.Get(out, "_txc.halt").Bool() {
		t.Errorf("conditional = %s", out)
	}

	// Refusals leave the run going, with nothing of a response in it.
	for name, c := range map[string]struct{ tenant, src, meta, in, code string }{
		"missing":        {"acme", "http", `{"name":"pics/no.jpg"}`, sendGET, "txco_blob_not_found"},
		"denied":         {"acme", "http", `{"name":"pics/in.jpg","audience":"guest"}`, sendGET, "txco_blob_denied"},
		"by hash":        {"acme", "http", `{"sha256":"` + sha + `"}`, sendGET, "txco_blob_denied"},
		"another tenant": {"other", "http", `{"name":"pics/a.jpg"}`, sendGET, "txco_blob_not_found"},
		"another's hash": {"other", "http", `{"sha256":"` + sha + `","grants":["blob:cas:read"]}`, sendGET, "txco_blob_not_found"},
		"not web":        {"acme", "cron", `{"name":"pics/a.jpg"}`, sendGET, "txco_blob_unsupported"},
		"streaming":      {"acme", "http", `{"name":"pics/a.jpg"}`, `{"_txc":{"runtime":{"http_stream_open":true}}}`, "txco_blob_unsupported"},
	} {
		out := send(t, d, c.tenant, c.src, c.meta, c.in)
		wantCode(t, out, c.code)
		if gjson.Get(out, "_txc").Exists() {
			t.Errorf("%s: shaped a response: %s", name, out)
		}
	}
}

func TestCachesPublicly(t *testing.T) {
	for cc, want := range map[string]bool{
		"public, max-age=60": true, "Public": true, "max-age=60": false, "": false,
		"private, max-age=0": false, "public, no-store": false, "public, private": false, "x-public": false,
	} {
		if got := cachesPublicly(cc); got != want {
			t.Errorf("cachesPublicly(%q) = %v", cc, got)
		}
	}
}

// farStream is a remote store that streams, as the fleet's does.
type farStream struct{ *farStore }

func (s farStream) GetReader(ctx context.Context, hash string) (io.ReadCloser, int64, error) {
	b, err := s.farStore.Get(ctx, hash)
	if err != nil {
		return nil, 0, err
	}
	return io.NopCloser(strings.NewReader(string(b))), int64(len(b)), nil
}

func TestSentOpenerKeepsOnlyPublicBlobs(t *testing.T) {
	far := &farStore{m: map[string]string{}}
	filecas.Register("far-send", func(filecas.StoreConfig) (filecas.Store, error) { return farStream{far}, nil })
	dir := t.TempDir()
	store, err := filecas.Open("far-send", filecas.StoreConfig{
		CacheBytes: 1 << 20, MaxEntryBytes: 100, DiskCacheDir: dir, DiskCacheBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	onDisk := func() (n int) {
		_ = filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				n++
			}
			return nil
		})
		return n
	}
	open := sentOpener(boundedReads{Store: store, budget: time.Second}, store, 100)
	read := func(body string, public bool) {
		t.Helper()
		rc, n, err := open(context.Background(), blob.Sent{SHA256: far.add(body), Size: int64(len(body)), Public: public})
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		if b, _ := io.ReadAll(rc); string(b) != body || n != int64(len(body)) {
			t.Fatalf("read %q (%d)", b, n)
		}
	}

	read("private", false)
	read("private", false)
	if far.reads() != 2 || onDisk() != 0 {
		t.Fatalf("a private blob was kept: %d reads, %d files", far.reads(), onDisk())
	}
	read(strings.Repeat("big", 50), true)
	if far.reads() != 3 || onDisk() != 0 {
		t.Fatalf("a blob over the limit was kept: %d reads, %d files", far.reads(), onDisk())
	}
	read("public", true)
	read("public", true)
	if far.reads() != 4 || onDisk() != 1 {
		t.Fatalf("a public blob: %d reads (want 4), %d files (want 1)", far.reads(), onDisk())
	}
	far.down = true
	read("public", true)
	if _, _, err := open(context.Background(), blob.Sent{SHA256: far.add("new"), Size: 3, Public: true}); err == nil {
		t.Fatal("a store that is down opened a blob")
	}
}

// A deferred page whose run ended in a send still has its body.
func TestContinuationPageCarriesSentBlob(t *testing.T) {
	ctx, runs := context.Background(), newRuns(t)
	ref := blob.Sent{SHA256: strings.Repeat("ab", 32), Size: 3}
	runID, rcid, err := runs.CreateRun(ctx, "tnt", "site", "", "site/100", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runs.WriteResult(ctx, runID, []byte(`{"_txc":{"tenant":"acme","web":{"res":{"status":200},"send":"`+ref.String()+`"}}}`)); err != nil {
		t.Fatal(err)
	}
	env := continuationResultBody(ctx, runs, 0, envIn(t, rcid, ""))
	if s, ok := blob.SentFrom(env); !ok || s != ref || gjson.Get(env, "_txc.tenant").Exists() {
		t.Fatalf("page = %s", env)
	}
}
