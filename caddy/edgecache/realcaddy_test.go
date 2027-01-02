package edgecache

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestRealCaddy runs edge_cache inside a Caddy built with this module, when
// there is one to run:
//
//	EDGECACHE_CADDY=/path/to/caddy go test -run TestRealCaddy ./...
//
// It is the handler as an edge runs it: a Caddyfile, `encode` around it,
// `reverse_proxy` behind it, real sockets on both sides. An answer that
// says it is public is asked of the upstream once; one that says nothing is
// asked for every time; and a client that accepts gzip gets the kept answer
// compressed, though a client that accepts nothing filled the entry.
func TestRealCaddy(t *testing.T) {
	bin := os.Getenv("EDGECACHE_CADDY")
	if bin == "" {
		t.Skip("EDGECACHE_CADDY is not set: no Caddy to run")
	}
	var asked atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if r.URL.Path == "/public.js" {
			w.Header().Set("Cache-Control", "public, max-age=60")
		}
		w.Header().Set("Content-Type", "text/javascript")
		_, _ = io.WriteString(w, strings.Repeat("let answer = 42;\n", 200))
	}))
	defer upstream.Close()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	front := l.Addr().String()
	l.Close()

	dir := t.TempDir()
	file := filepath.Join(dir, "Caddyfile")
	config := fmt.Sprintf(`{
	admin off
	auto_https off
}
http://%s {
	encode gzip
	edge_cache {
		dir %s
	}
	reverse_proxy %s
}
`, front, filepath.Join(dir, "cache"), strings.TrimPrefix(upstream.URL, "http://"))
	if err := os.WriteFile(file, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "run", "--config", file, "--adapter", "caddyfile")
	cmd.Env = append(os.Environ(), "XDG_DATA_HOME="+filepath.Join(dir, "data"), "XDG_CONFIG_HOME="+filepath.Join(dir, "config"))
	var log strings.Builder
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Signal(os.Interrupt)
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("Caddy's log:\n%s", log.String())
		}
	}()

	client := &http.Client{Transport: &http.Transport{DisableCompression: true}, Timeout: 10 * time.Second}
	get := func(path, acceptEncoding string) (*http.Response, string) {
		t.Helper()
		r, _ := http.NewRequest(http.MethodGet, "http://"+front+path, nil)
		if acceptEncoding != "" {
			r.Header.Set("Accept-Encoding", acceptEncoding)
		}
		var resp *http.Response
		var err error
		for range 50 {
			if resp, err = client.Do(r); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}

	first, plain := get("/public.js", "")
	if got := first.Header.Get("Cache-Status"); got != "txco-edge; fwd=uri-miss; stored" {
		t.Errorf("first Cache-Status = %q", got)
	}
	second, again := get("/public.js", "")
	if !strings.Contains(second.Header.Get("Cache-Status"), "; hit") || again != plain || asked.Load() != 1 {
		t.Errorf("second: Cache-Status %q, same body %v, upstream asked %d times", second.Header.Get("Cache-Status"), again == plain, asked.Load())
	}
	zipped, small := get("/public.js", "gzip")
	if !strings.Contains(zipped.Header.Get("Cache-Status"), "; hit") || zipped.Header.Get("Content-Encoding") != "gzip" ||
		len(small) >= len(plain) || asked.Load() != 1 {
		t.Errorf("gzip client: Cache-Status %q, Content-Encoding %q, %d bytes of %d, upstream asked %d times",
			zipped.Header.Get("Cache-Status"), zipped.Header.Get("Content-Encoding"), len(small), len(plain), asked.Load())
	}

	get("/says-nothing.js", "")
	unkept, _ := get("/says-nothing.js", "")
	if got := unkept.Header.Get("Cache-Status"); got != "txco-edge; fwd=uri-miss; detail=no-policy" || asked.Load() != 3 {
		t.Errorf("an answer with no Cache-Control: Cache-Status %q, upstream asked %d times, want 3", got, asked.Load())
	}
}
