package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/cli/client"
)

// assetChassis answers a push and keeps what arrived: blob bodies by hash,
// and the rows of the last draft PUT. Like the real one, it refuses a "cas"
// row whose bytes it doesn't hold.
type assetChassis struct {
	mu       sync.Mutex
	blobs    map[string][]byte
	puts     int
	inFlight int
	peak     int
	failPuts int    // answer this many blob PUTs with a 502 first
	probe    string // "" = current chassis, "old" = no batch probe, "nostore" = no file store
	refuse   bool   // answer every blob PUT with a 403
	drafts   int
	files    map[string]client.StackFile
}

func (a *assetChassis) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/blobs/sha256/") {
		a.mu.Lock()
		a.inFlight++
		a.peak = max(a.peak, a.inFlight)
		a.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.inFlight--
		if a.refuse {
			http.Error(w, `{"error":"capability_denied"}`, http.StatusForbidden)
			return
		}
		if a.failPuts > 0 {
			a.failPuts--
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		h := filepath.Base(r.URL.Path)
		if sum := sha256.Sum256(body); hex.EncodeToString(sum[:]) != h {
			http.Error(w, `{"error":"hash_mismatch"}`, http.StatusUnprocessableEntity)
			return
		}
		a.puts++
		a.blobs[h] = body
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/blobs/missing"):
		switch a.probe {
		case "old":
			http.NotFound(w, r)
			return
		case "nostore":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"no_filecas"}`))
			return
		}
		var req struct{ Hashes []string }
		_ = json.Unmarshal(body, &req)
		missing := []string{}
		for _, h := range req.Hashes {
			if a.blobs[h] == nil {
				missing = append(missing, h)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"missing": missing})
	case strings.HasSuffix(r.URL.Path, "/draft"):
		a.drafts++
		_ = json.NewEncoder(w).Encode(map[string]any{"version_number": 1})
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/files"):
		var req struct{ Files []client.StackFile }
		_ = json.Unmarshal(body, &req)
		a.files = map[string]client.StackFile{}
		for _, f := range req.Files {
			if f.Encoding == "cas" && a.blobs[f.ContentHash] == nil {
				http.Error(w, `{"error":"missing_blob"}`, http.StatusUnprocessableEntity)
				return
			}
			a.files[f.Path] = f
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"manifest_hash": "h"})
	case strings.HasSuffix(r.URL.Path, "/validate"):
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	case strings.HasSuffix(r.URL.Path, "/activate"):
		_ = json.NewEncoder(w).Encode(map[string]any{"version_number": 1})
	default:
		http.NotFound(w, r)
	}
}

func newAssetChassis(t *testing.T) (*assetChassis, string) {
	t.Helper()
	base := retryBackoffBase
	retryBackoffBase = time.Millisecond
	a := &assetChassis{blobs: map[string][]byte{}}
	srv := httptest.NewServer(a)
	t.Cleanup(func() { srv.Close(); retryBackoffBase = base })
	return a, srv.URL
}

// assetWorkspace is a one-stack site: a rule, a page and 20 binary files, two
// of them with the same bytes.
func assetWorkspace(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"OPS/web/100/hello.txcl":   "EMIT .x = 1\n",
		"OPS/web/FILES/index.html": "<h1>hi</h1>",
		"OPS/web/FILES/same.png":   "\x89PNG\xff" + "a",
	}
	for i := range 19 {
		files["OPS/web/FILES/img/"+string(rune('a'+i))+".png"] = "\x89PNG\xff" + string(rune('a'+i))
	}
	writeTreeFiles(t, root, files)
	return root
}

func TestPushSendsBinariesByReference(t *testing.T) {
	a, url := newAssetChassis(t)
	root := assetWorkspace(t)
	if code, errs := runApplyTo(t, url, root); code != 0 {
		t.Fatalf("apply: %d\n%s", code, errs)
	}
	if a.puts != 19 { // 20 files, 19 distinct
		t.Errorf("blob PUTs = %d, want 19", a.puts)
	}
	if a.peak < 2 || a.peak > blobUploadConcurrency {
		t.Errorf("peak concurrent PUTs = %d, want 2..%d", a.peak, blobUploadConcurrency)
	}
	img := a.files["FILES/img/b.png"]
	if img.Encoding != "cas" || img.Content != "" || string(a.blobs[img.ContentHash]) != "\x89PNG\xffb" {
		t.Errorf("binary row = %+v, bytes %q", img, a.blobs[img.ContentHash])
	}
	if page := a.files["FILES/index.html"]; page.Encoding != "" || page.Content != "<h1>hi</h1>" {
		t.Errorf("text row = %+v, want it inline", page)
	}

	// Nothing the chassis holds is sent again.
	writeTreeFiles(t, root, map[string]string{"OPS/web/FILES/index.html": "<h1>new</h1>", "OPS/web/FILES/img/new.png": "\x89PNG\xffnew"})
	if code, errs := runApplyTo(t, url, root, "--force"); code != 0 {
		t.Fatalf("second apply: %d\n%s", code, errs)
	}
	if a.puts != 20 {
		t.Errorf("blob PUTs after a second deploy = %d, want 20 (one new image)", a.puts)
	}
}

// A chassis that can't take the bytes separately gets them inline, as before.
func TestPushKeepsBinariesInlineWithoutBlobPlane(t *testing.T) {
	for _, probe := range []string{"old", "nostore"} {
		t.Run(probe, func(t *testing.T) {
			a, url := newAssetChassis(t)
			a.probe = probe
			if code, errs := runApplyTo(t, url, assetWorkspace(t)); code != 0 {
				t.Fatalf("apply: %d\n%s", code, errs)
			}
			if f := a.files["FILES/img/b.png"]; f.Encoding != "base64" || f.Content == "" || a.puts != 0 {
				t.Errorf("row = %+v, PUTs = %d; want base64 inline", f, a.puts)
			}
		})
	}
}

func TestPushRetriesABlobUpload(t *testing.T) {
	a, url := newAssetChassis(t)
	a.failPuts = 2
	if code, errs := runApplyTo(t, url, assetWorkspace(t)); code != 0 {
		t.Fatalf("apply: %d\n%s", code, errs)
	}
	if a.puts != 19 {
		t.Errorf("blob PUTs = %d, want 19", a.puts)
	}
}

// An upload that fails for good stops the deploy before there is a draft.
func TestFailedBlobUploadLeavesNoDraft(t *testing.T) {
	a, url := newAssetChassis(t)
	a.refuse = true
	code, errs := runApplyTo(t, url, assetWorkspace(t))
	if code == 0 || a.drafts != 0 || !strings.Contains(errs, "blob upload") {
		t.Fatalf("code = %d, drafts = %d\n%s", code, a.drafts, errs)
	}
}

// The manifest hash decides "unchanged" and drift, so it can't depend on how
// the bytes travelled.
func TestOffloadKeepsTheManifestHash(t *testing.T) {
	_, url := newAssetChassis(t)
	files, err := collectFileAssets(filepath.Join(assetWorkspace(t), "OPS/web"))
	must(t, err)
	before := localManifestHash(files)
	var out bytes.Buffer
	must(t, offloadBinaryAssets(context.Background(), client.New(client.Target{Addr: url, Tenant: "default"}), files, &out, &out))
	if after := localManifestHash(files); after != before {
		t.Errorf("manifest hash changed: %s → %s", before, after)
	}
	for _, f := range files {
		if f.Encoding == "base64" {
			t.Errorf("%s stayed inline", f.Path)
		}
	}
}

// `txco draft` collects its files separately; it sends binaries the same way.
func TestDraftSendsBinariesByReference(t *testing.T) {
	a, url := newAssetChassis(t)
	t.Setenv("TXCO_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if code := runDraft([]string{"--addr", url, "--tenant", "default", "web", assetWorkspace(t)}, &out, &errb); code != 0 {
		t.Fatalf("draft: %d\n%s", code, errb.String())
	}
	if f := a.files["FILES/img/b.png"]; f.Encoding != "cas" || a.puts != 19 {
		t.Errorf("row = %+v, PUTs = %d", f, a.puts)
	}
}
