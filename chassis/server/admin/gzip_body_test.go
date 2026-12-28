package admin

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/loremlabs/thanks-computer/chassis/config"
)

func gzipped(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(b)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestPutDraftFilesContentEncoding(t *testing.T) {
	c := newTestController(t, config.Config{})
	vars := map[string]string{"name": "web"}
	w := httptest.NewRecorder()
	c.handleCreateDraft(w, withTenantAdminCtx(muxRequest(http.MethodPost, "/v1/tenants/default/stacks/web/draft",
		mustJSON(t, createDraftRequest{}), vars), testTenant))
	if w.Code != http.StatusOK || w.Header().Get("Accept-Encoding") != "gzip" {
		t.Fatalf("draft: %d, Accept-Encoding %q", w.Code, w.Header().Get("Accept-Encoding"))
	}

	page := strings.Repeat("<p>hello</p>\n", 1000)
	plain := mustJSON(t, map[string]any{"files": []map[string]string{{"path": "FILES/index.html", "content": page}}})
	put := func(body []byte, encoding string) *httptest.ResponseRecorder {
		r := withTenantAdminCtx(muxRequest(http.MethodPut, "/v1/tenants/default/stacks/web/versions/1/files", body,
			map[string]string{"name": "web", "n": "1"}), testTenant)
		if encoding != "" {
			r.Header.Set("Content-Encoding", encoding)
		}
		w := httptest.NewRecorder()
		c.handlePutDraftFiles(w, r)
		return w
	}
	a, b := put(plain, ""), put(gzipped(t, plain), "gzip")
	if a.Code != http.StatusOK || b.Code != http.StatusOK || a.Body.String() != b.Body.String() {
		t.Fatalf("plain %d %s\ngzip %d %s", a.Code, a.Body, b.Code, b.Body)
	}
	var stored string
	if err := c.pu.RuntimeDB.QueryRow(`SELECT content FROM stack_files WHERE path='FILES/index.html'`).Scan(&stored); err != nil || stored != page {
		t.Fatalf("stored %d bytes, want %d (%v)", len(stored), len(page), err)
	}
	if w := put(plain, "gzip"); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_gzip") {
		t.Errorf("not gzip: %d %s", w.Code, w.Body)
	}
	if w := put(plain, "br"); w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("br: %d %s", w.Code, w.Body)
	}
}

// A tiny body that unpacks past the cap is refused, not held in memory.
func TestPutDraftFilesGzipBomb(t *testing.T) {
	defer func(n int64) { maxInflatedBody = n }(maxInflatedBody)
	maxInflatedBody = 2 << 20
	c := newTestController(t, config.Config{})
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte(`{"files":`))
	spaces := bytes.Repeat([]byte(" "), 1<<20)
	for range maxInflatedBody>>20 + 1 {
		_, _ = zw.Write(spaces)
	}
	_ = zw.Close()
	r := withTenantAdminCtx(muxRequest(http.MethodPut, "/v1/tenants/default/stacks/web/versions/1/files", buf.Bytes(),
		map[string]string{"name": "web", "n": "1"}), testTenant)
	r.Header.Set("Content-Encoding", "gzip")
	w := httptest.NewRecorder()
	c.handlePutDraftFiles(w, r)
	if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), "body_too_large") {
		t.Fatalf("%d-byte body: %d %s", buf.Len(), w.Code, w.Body)
	}
}

func TestCappedReader(t *testing.T) {
	if b, err := io.ReadAll(&cappedReader{r: strings.NewReader("12345"), left: 5}); err != nil || string(b) != "12345" {
		t.Errorf("at the cap: %q %v", b, err)
	}
	if _, err := io.ReadAll(&cappedReader{r: strings.NewReader("123456"), left: 5}); !errors.Is(err, errBodyTooLarge) {
		t.Errorf("past the cap: %v", err)
	}
}
