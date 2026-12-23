package uploads

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kvtools/valkeyrie"

	"github.com/loremlabs/thanks-computer/chassis/kv"
	boltdb "github.com/loremlabs/thanks-computer/chassis/kv/boltstore"
	"github.com/loremlabs/thanks-computer/chassis/trace"
)

func testKV(t *testing.T) *kv.KV {
	t.Helper()
	s, err := valkeyrie.NewStore(context.Background(), boltdb.StoreName,
		[]string{filepath.Join(t.TempDir(), "kv.db")}, &boltdb.Config{Bucket: "test", PersistConnection: true})
	if err != nil {
		t.Fatalf("open boltdb: %v", err)
	}
	return kv.New(s, 0, 0)
}

// testUploads is uploads on a disk store, served at the returned server's
// address.
func testUploads(t *testing.T, lim Limits) (*Uploads, *Disk, *httptest.Server) {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	d, err := NewDisk(t.TempDir(), srv.URL, 48*time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle(Path, d)
	return New(d, testKV(t), "_txc.test", lim, nil), d, srv
}

var lim = Limits{Max: 1 << 20, PerDay: 3, BytesPerDay: 10 << 10, TTL: 24 * time.Hour}

const prefix = "https://chat.example.com/i/"

func put(t *testing.T, url, typ string, body []byte) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPut, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", typ)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func get(t *testing.T, url string) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

// An upload goes up to its place, of its size and type only, opens by
// its link as that type, and is deleted by the account that made it and
// by nobody else.
func TestUpload(t *testing.T) {
	u, _, _ := testUploads(t, lim)
	ctx := context.Background()
	png := []byte("\x89PNG\r\n\x1a\nnot really")
	r, putURL, err := u.Begin(ctx, "acme", prefix, Record{Account: "bob", Target: "#den", Type: "image/png", Size: int64(len(png))})
	if err != nil {
		t.Fatal(err)
	}
	tok, ok := TokenOf(r.Link)
	if !ok || !strings.HasPrefix(r.Link, prefix) || r.Until-r.Created != int64(lim.TTL/time.Second) {
		t.Fatalf("record %+v", r)
	}
	if strings.Contains(r.Key, tok) || strings.Contains(putURL, tok) {
		t.Errorf("the store's key or URL names the link's token: %q, %q", r.Key, putURL)
	}
	if _, ok, _ := u.Open(ctx, "acme", tok); ok {
		t.Error("opened before its bytes came")
	}
	if code := put(t, putURL, "image/jpeg", png); code != http.StatusForbidden {
		t.Errorf("another type: %d", code)
	}
	if code := put(t, putURL, "image/png", png[:4]); code != http.StatusForbidden {
		t.Errorf("another size: %d", code)
	}
	if code := put(t, putURL, "image/png", png); code != http.StatusOK {
		t.Fatalf("put: %d", code)
	}

	getURL, ok, err := u.Open(ctx, "acme", tok)
	if err != nil || !ok {
		t.Fatalf("open: %v %v", ok, err)
	}
	resp, body := get(t, getURL)
	h := resp.Header
	if resp.StatusCode != 200 || !bytes.Equal(body, png) || h.Get("Content-Type") != "image/png" ||
		h.Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(h.Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("get: %d %q %v", resp.StatusCode, body, h)
	}
	if _, ok, _ := u.Open(ctx, "other", tok); ok {
		t.Error("opened in another tenant")
	}

	// The record is found by its link, exactly.
	if _, ok, _ := u.ForLink(ctx, "acme", r.Link); !ok {
		t.Error("not found by its link")
	}
	if _, ok, _ := u.ForLink(ctx, "acme", "https://evil.example/i/"+tok); ok {
		t.Error("found by the token after another host")
	}

	if gone, err := u.Delete(ctx, "acme", r.Link, "carol"); gone || err != nil {
		t.Errorf("deleted by another account: %v %v", gone, err)
	}
	if gone, err := u.Delete(ctx, "acme", r.Link, "bob"); !gone || err != nil {
		t.Fatalf("delete: %v %v", gone, err)
	}
	if _, ok, _ := u.Open(ctx, "acme", tok); ok {
		t.Error("opened once deleted")
	}
	if resp, _ := get(t, getURL); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a URL from before the delete: %d", resp.StatusCode)
	}
}

func TestUploadRefused(t *testing.T) {
	u, _, _ := testUploads(t, lim)
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		prefix string
		r      Record
		want   error
	}{
		{"svg", prefix, Record{Account: "bob", Type: "image/svg+xml", Size: 10}, ErrType},
		{"html", prefix, Record{Account: "bob", Type: "text/html", Size: 10}, ErrType},
		{"empty", prefix, Record{Account: "bob", Type: "image/png", Size: 0}, ErrTooLarge},
		{"large", prefix, Record{Account: "bob", Type: "image/png", Size: lim.Max + 1}, ErrTooLarge},
		{"http prefix", "http://chat.example.com/i/", Record{Account: "bob", Type: "image/png", Size: 10}, nil},
	} {
		_, _, err := u.Begin(ctx, "acme", c.prefix, c.r)
		if err == nil || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
}

// An account's day: so many uploads, and so many bytes. One refused
// counts for nothing.
func TestUploadDay(t *testing.T) {
	u, _, _ := testUploads(t, lim)
	ctx := context.Background()
	begin := func(account string, size int64) error {
		_, _, err := u.Begin(ctx, "acme", prefix, Record{Account: account, Type: "image/png", Size: size})
		return err
	}
	if err := begin("bob", 9<<10); err != nil {
		t.Fatal(err)
	}
	if err := begin("bob", 2<<10); !errors.Is(err, ErrLimit) {
		t.Errorf("past the bytes: %v", err)
	}
	if err := begin("bob", 100); err != nil {
		t.Errorf("second: %v", err)
	}
	if err := begin("bob", 100); err != nil {
		t.Errorf("third: %v", err)
	}
	if err := begin("bob", 100); !errors.Is(err, ErrLimit) {
		t.Errorf("fourth: %v", err)
	}
	if err := begin("carol", 100); err != nil {
		t.Errorf("another account: %v", err)
	}
	u.now = func() time.Time { return time.Now().Add(24 * time.Hour) }
	if err := begin("bob", 100); err != nil {
		t.Errorf("the next day: %v", err)
	}
}

// A link lasts as long as its record says, whatever the store holds.
func TestUploadUntil(t *testing.T) {
	u, _, _ := testUploads(t, lim)
	ctx := context.Background()
	r, putURL, err := u.Begin(ctx, "acme", prefix, Record{Account: "bob", Type: "image/gif", Size: 3})
	if err != nil {
		t.Fatal(err)
	}
	put(t, putURL, "image/gif", []byte("GIF"))
	tok, _ := TokenOf(r.Link)
	u.now = func() time.Time { return time.Unix(r.Until, 0) }
	if _, ok, _ := u.Open(ctx, "acme", tok); ok {
		t.Error("opened at its end")
	}
	if _, ok, _ := u.ForLink(ctx, "acme", r.Link); ok {
		t.Error("found at its end")
	}
}

func TestTokenOf(t *testing.T) {
	for link, want := range map[string]bool{
		prefix + "abcdefghijklmnopqrstuvwxyz":       true,
		prefix + "abcdefghijklmnopqrstuvwxyz/":      true,
		prefix + "abcdefghijklmnopqrstuvwxy":        false,
		prefix + "ABCDEFGHIJKLMNOPQRSTUVWXYZ":       false,
		"https://x.example/?t=abcdefghijklmnopqrst": false,
		"not a url %%": false,
	} {
		if _, ok := TokenOf(link); ok != want {
			t.Errorf("%q: %v", link, ok)
		}
	}
}

func TestLinkPrefix(t *testing.T) {
	for p, want := range map[string]bool{
		"https://chat.example.com/i/":            true,
		"https://chat.example.com/i?t=":          true,
		"http://chat-abc.localhost:8080/i/":      true,
		"http://127.0.0.1:8080/i/":               true,
		"http://chat.example.com/i/":             false,
		"https://chat.example.com/i":             false,
		"https://user@chat.example.com/i/":       false,
		"javascript:alert(1)//":                  false,
		"https:///i/":                            false,
		"https://chat.example.com/" + longPath(): false,
	} {
		if got := LinkPrefix(p); got != want {
			t.Errorf("%q: %v", p, got)
		}
	}
}

func longPath() string { return strings.Repeat("a", 200) + "/" }

// Every token made is one the traces and logs mask (trace.MaskToken): the
// two say the same of what a token looks like.
func TestTokensMasked(t *testing.T) {
	for range 200 {
		tok, err := newToken()
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := TokenOf(prefix + tok); !ok {
			t.Fatalf("%q isn't a token", tok)
		}
		if got := trace.MaskToken("/i/" + tok); got != "/i/<token>" {
			t.Fatalf("a token the traces would keep: %q", got)
		}
	}
}
