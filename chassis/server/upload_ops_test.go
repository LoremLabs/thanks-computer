package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kvtools/valkeyrie"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/kv"
	boltdb "github.com/loremlabs/thanks-computer/chassis/kv/boltstore"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/uploads"
)

func testUploadDeps(t *testing.T) (uploadDeps, string, string) {
	t.Helper()
	s, err := valkeyrie.NewStore(context.Background(), boltdb.StoreName,
		[]string{filepath.Join(t.TempDir(), "kv.db")}, &boltdb.Config{Bucket: "test", PersistConnection: true})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	d, err := uploads.NewDisk(t.TempDir(), srv.URL, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle(uploads.Path, d)
	up := uploads.New(d, kv.New(s, 0, 0), "_txc.uploads", uploads.Limits{Max: 100, PerDay: -1, BytesPerDay: -1, TTL: time.Hour}, nil)
	r, put, err := up.Begin(context.Background(), "acme", "https://chat.example/i/", uploads.Record{Account: "bob", Type: "image/gif", Size: 3})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPut, put, strings.NewReader("GIF"))
	req.Header.Set("Content-Type", "image/gif")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatalf("put: %v %v", resp, err)
	}
	tok, _ := uploads.TokenOf(r.Link)
	return uploadDeps{up: up, log: zap.NewNop()}, tok, r.Link
}

// A link's path opens its upload, as a URL to redirect to; anything else
// is gone; and neither the token nor the URL is left in what a trace
// records after the op.
func TestUploadOpen(t *testing.T) {
	d, tok, _ := testUploadDeps(t)
	open := func(tenant, meta string) (context.Context, string) {
		ctx := processor.WithIssuedSecrets(wsCtx(tenant, "http", meta))
		res, err := uploadOpen(ctx, d, nil)
		if err != nil {
			t.Fatal(err)
		}
		return ctx, res.Raw
	}

	ctx, raw := open("acme", `{"path":"/i/`+tok+`","into":"._img"}`)
	url := gjson.Get(raw, "_img.url").String()
	if !strings.HasPrefix(url, "http") || gjson.Get(raw, "_img.gone").Bool() {
		t.Fatalf("opened: %s", raw)
	}
	resp, err := http.Get(url)
	if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/gif" {
		t.Errorf("the URL: %v %v", resp, err)
	}
	record := `{"step":{"in":{"path":"/i/` + tok + `"},"out":` + raw + `}}`
	if got := string(processor.ScrubIssued(ctx, []byte(record))); strings.Contains(got, tok) || strings.Contains(got, url) {
		t.Errorf("a trace record keeps them: %s", got)
	}

	for name, c := range map[string]struct{ tenant, meta string }{
		"another tenant": {"other", `{"path":"/i/` + tok + `"}`},
		"no such token":  {"acme", `{"path":"/i/aaaaaaaaaaaaaaaaaaaaaaaaaa"}`},
		"not a token":    {"acme", `{"path":"/i/nope"}`},
		"nothing":        {"acme", `{}`},
		"by the token":   {"acme", `{"token":"aaaaaaaaaaaaaaaaaaaaaaaaaa"}`},
	} {
		if _, raw := open(c.tenant, c.meta); !gjson.Get(raw, "_upload.gone").Bool() || gjson.Get(raw, "_upload.url").Exists() {
			t.Errorf("%s: %s", name, raw)
		}
	}
	if _, raw := open("acme", `{"token":"`+tok+`"}`); !gjson.Get(raw, "_upload.url").Exists() {
		t.Errorf("by the token: %s", raw)
	}

	// Without uploads on the node, or a tenant: an error, not gone.
	if res, _ := uploadOpen(wsCtx("acme", "http", `{"token":"`+tok+`"}`), uploadDeps{log: zap.NewNop()}, nil); gjson.Get(res.Raw, "_upload.error.code").String() != "txco_upload_disabled" {
		t.Errorf("no uploads: %s", res.Raw)
	}
	if res, _ := uploadOpen(wsCtx("", "http", `{"token":"`+tok+`"}`), d, nil); gjson.Get(res.Raw, "_upload.error.code").String() != "txco_upload_no_tenant" {
		t.Errorf("no tenant: %s", res.Raw)
	}
}
