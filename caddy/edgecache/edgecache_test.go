package edgecache

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"
)

// clock is a time the test moves by hand.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// upstream is what the handler passes a request on to. It counts what
// reaches it.
type upstream struct {
	mu     sync.Mutex
	asked  int
	answer func(w http.ResponseWriter, r *http.Request) error
}

func (u *upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) error {
	u.mu.Lock()
	u.asked++
	answer := u.answer
	u.mu.Unlock()
	return answer(w, r)
}

func (u *upstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.asked
}

func (u *upstream) set(answer func(w http.ResponseWriter, r *http.Request) error) {
	u.mu.Lock()
	u.answer = answer
	u.mu.Unlock()
}

// says answers 200 with these headers ("Name: value" each) and this body.
func says(body string, headers ...string) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, _ *http.Request) error {
		for _, h := range headers {
			name, val, _ := strings.Cut(h, ": ")
			w.Header().Add(name, val)
		}
		_, err := io.WriteString(w, body)
		return err
	}
}

type rig struct {
	t  *testing.T
	h  *Handler
	up *upstream
	c  *clock
}

func newRig(t *testing.T, set func(*Handler)) *rig {
	t.Helper()
	c := &clock{t: time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)}
	h := &Handler{
		Dir:        filepath.Join(t.TempDir(), "cache"),
		MaxSize:    defaultMaxSize,
		MaxObject:  defaultMaxObject,
		MaxTTL:     caddy.Duration(defaultMaxTTL),
		MaxEntries: defaultMaxEntries,
		Name:       defaultName,
		logger:     zap.NewNop(),
		metrics:    newMetrics(nil),
		now:        c.now,
	}
	if set != nil {
		set(h)
	}
	s, err := openStore(h.Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Destruct() })
	s.limits(h.MaxSize, h.MaxEntries)
	h.store = s
	return &rig{t: t, h: h, up: &upstream{answer: says("hello", "Cache-Control: public, max-age=60")}, c: c}
}

// do sends one request through the handler. headers are "Name: value".
func (g *rig) do(method, url string, headers ...string) *httptest.ResponseRecorder {
	g.t.Helper()
	r := request(method, url)
	for _, h := range headers {
		name, val, _ := strings.Cut(h, ": ")
		r.Header.Add(name, val)
	}
	w := httptest.NewRecorder()
	if err := g.h.ServeHTTP(w, r, g.up); err != nil {
		g.t.Fatalf("%s %s: %v", method, url, err)
	}
	return w
}

// request is a request as a server hands one over: the target is the path
// and query, not the whole URL httptest puts there.
func request(method, url string) *http.Request {
	r := httptest.NewRequest(method, url, nil)
	r.RequestURI = r.URL.RequestURI()
	return r
}

func (g *rig) get(url string, headers ...string) *httptest.ResponseRecorder {
	g.t.Helper()
	return g.do(http.MethodGet, url, headers...)
}

// tmpFiles lists what is left in the store's directory for bodies on their
// way in.
func (g *rig) tmpFiles() []string {
	g.t.Helper()
	found, err := os.ReadDir(filepath.Join(g.h.Dir, "tmp"))
	if err != nil {
		g.t.Fatal(err)
	}
	var names []string
	for _, f := range found {
		names = append(names, f.Name())
	}
	return names
}

// isHit says whether an answer came from the cache. The two headers that
// say so must agree.
func isHit(w *httptest.ResponseRecorder) bool {
	long := strings.Contains(w.Header().Get("Cache-Status"), "; hit")
	if short := w.Header().Get("X-Cache"); long != (short == "HIT") {
		panic(fmt.Sprintf("Cache-Status %q but X-Cache %q", w.Header().Get("Cache-Status"), short))
	}
	return long
}

const u = "https://a.example/app.js"

// An answer is never kept unless its own headers say it may be: no header,
// no entry, and `public` is required, not assumed.
func TestNeverKeptWithoutItsAuthorsWord(t *testing.T) {
	for _, c := range []struct {
		name, why string
		headers   []string
	}{
		{"no cache-control", "no-policy", nil},
		{"max-age alone", "not-public", []string{"Cache-Control: max-age=60"}},
		{"private", "private", []string{"Cache-Control: private, max-age=60"}},
		{"public taken back", "no-store", []string{"Cache-Control: public, no-store, max-age=60"}},
		{"public, must ask again", "no-cache", []string{"Cache-Control: public, no-cache, max-age=60"}},
		{"no-store", "no-store", []string{"Cache-Control: no-store"}},
		{"public with no lifetime", "no-lifetime", []string{"Cache-Control: public"}},
		{"immutable with no lifetime", "no-lifetime", []string{"Cache-Control: immutable"}},
		{"public, max-age=0", "no-lifetime", []string{"Cache-Control: public, max-age=0"}},
		{"expires is not a policy", "no-policy", []string{"Expires: Sat, 02 Jan 2038 12:00:00 GMT"}},
		{"expires gives no lifetime", "no-lifetime", []string{"Cache-Control: public", "Expires: Sat, 02 Jan 2038 12:00:00 GMT"}},
		{"the chassis's html", "not-public", []string{"Cache-Control: max-age=0, must-revalidate"}},
		{"sets a cookie", "set-cookie", []string{"Cache-Control: public, max-age=60", "Set-Cookie: sid=1"}},
		{"vary star", "vary", []string{"Cache-Control: public, max-age=60", "Vary: *"}},
		{"vary cookie", "vary", []string{"Cache-Control: public, max-age=60", "Vary: Accept-Encoding, Cookie"}},
		{"a part", "partial", []string{"Cache-Control: public, max-age=60", "Content-Range: bytes 0-4/10"}},
		{"second line takes it back", "private", []string{"Cache-Control: public, max-age=60", "Cache-Control: private"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newRig(t, nil)
			g.up.set(says("hello", c.headers...))
			first := g.get(u)
			if got, want := first.Header().Get("Cache-Status"), "txco-edge; fwd=uri-miss; detail="+c.why; got != want {
				t.Errorf("Cache-Status = %q, want %q", got, want)
			}
			second := g.get(u)
			if isHit(second) || g.up.count() != 2 {
				t.Errorf("the second request did not reach the upstream (asked %d times, Cache-Status %q)", g.up.count(), second.Header().Get("Cache-Status"))
			}
			if first.Body.String() != "hello" || second.Body.String() != "hello" {
				t.Errorf("bodies %q, %q", first.Body, second.Body)
			}
			if n, _ := g.h.store.stats(); n != 0 || len(g.tmpFiles()) != 0 {
				t.Errorf("%d entries, tmp %v: want nothing on disk", n, g.tmpFiles())
			}
		})
	}
}

func TestNotKeptUnlessStatusIs200(t *testing.T) {
	for _, code := range []int{201, 204, 206, 301, 304, 404, 500} {
		g := newRig(t, nil)
		g.up.set(func(w http.ResponseWriter, _ *http.Request) error {
			w.Header().Set("Cache-Control", "public, max-age=60")
			w.WriteHeader(code)
			return nil
		})
		g.get(u)
		if w := g.get(u); isHit(w) || g.up.count() != 2 {
			t.Errorf("a %d was kept", code)
		}
	}
}

func TestKeptWhenItSaysPublicOrImmutable(t *testing.T) {
	for _, cc := range []string{
		"public, max-age=60",
		"max-age=31536000, immutable",
		"public, max-age=31536000, immutable",
		"PUBLIC, Max-Age=60",
		"public, max-age=0, s-maxage=60",
		`public, max-age=60, ext="a, b"`,
	} {
		t.Run(cc, func(t *testing.T) {
			g := newRig(t, nil)
			g.up.set(says("hello", "Cache-Control: "+cc, "Content-Type: text/javascript", "Etag: \"v1\"", "X-Request-Id: abc"))
			first := g.get(u)
			if got, want := first.Header().Get("Cache-Status"), "txco-edge; fwd=uri-miss; stored"; got != want {
				t.Errorf("first Cache-Status = %q, want %q", got, want)
			}
			if first.Header().Get("Age") != "" {
				t.Errorf("a miss carries Age %q", first.Header().Get("Age"))
			}
			g.c.add(5 * time.Second)
			second := g.get(u)
			if g.up.count() != 1 {
				t.Fatalf("the upstream was asked %d times, want 1", g.up.count())
			}
			if got := second.Header().Get("Cache-Status"); !strings.HasPrefix(got, "txco-edge; hit; ttl=") {
				t.Errorf("second Cache-Status = %q", got)
			}
			if second.Code != 200 || second.Body.String() != "hello" {
				t.Errorf("hit = %d %q", second.Code, second.Body)
			}
			for name, want := range map[string]string{
				"Age": "5", "Cache-Control": cc, "Content-Type": "text/javascript",
				"Etag": `"v1"`, "X-Request-Id": "abc", "Content-Length": "5",
			} {
				if got := second.Header().Get(name); got != want {
					t.Errorf("hit's %s = %q, want %q", name, got, want)
				}
			}
			if len(g.tmpFiles()) != 0 {
				t.Errorf("tmp holds %v", g.tmpFiles())
			}
		})
	}
}

// The key is the hostname, the path and the query string, as sent.
func TestKeyIsHostPathAndQuery(t *testing.T) {
	g := newRig(t, nil)
	g.up.set(func(w http.ResponseWriter, r *http.Request) error {
		w.Header().Set("Cache-Control", "public, max-age=60")
		_, err := io.WriteString(w, r.Host+r.RequestURI)
		return err
	})
	urls := []string{
		"https://a.example/app.js",
		"https://b.example/app.js",
		"https://a.example/app.js?v=1",
		"https://a.example/app.js?v=2",
		"https://a.example/app.js?",
		"https://a.example/App.js",
		"https://a.example/app.js/",
		"https://a.example/x/../app.js",
		"https://a.example/app.js?b=1&a=2",
		"https://a.example/app.js?a=2&b=1",
		"http://a.example/app.js",
	}
	for i, url := range urls {
		if w := g.get(url); isHit(w) || g.up.count() != i+1 {
			t.Fatalf("%s was answered from another URL's entry", url)
		}
	}
	for _, url := range urls {
		r := request(http.MethodGet, url)
		w := g.get(url)
		if !isHit(w) || w.Body.String() != r.Host+r.RequestURI {
			t.Errorf("%s: hit %v, body %q", url, isHit(w), w.Body)
		}
	}
	if g.up.count() != len(urls) {
		t.Errorf("the upstream was asked %d times, want %d", g.up.count(), len(urls))
	}

	// One hostname however it is written.
	for _, host := range []string{"A.Example", "a.example:443", "a.example."} {
		r := request(http.MethodGet, "https://a.example/app.js")
		r.Host = host
		w := httptest.NewRecorder()
		if err := g.h.ServeHTTP(w, r, g.up); err != nil {
			t.Fatal(err)
		}
		if !isHit(w) || w.Body.String() != "a.example/app.js" {
			t.Errorf("Host %q: hit %v, body %q", host, isHit(w), w.Body)
		}
	}
}

// A rewrite ahead of the handler does not change the key: it is what the
// client sent.
func TestKeyIsTheRequestAsSent(t *testing.T) {
	g := newRig(t, nil)
	send := func(sent, rewritten string) *httptest.ResponseRecorder {
		r := request(http.MethodGet, "https://a.example"+sent)
		orig := http.Request{Method: r.Method, RequestURI: r.RequestURI}
		r = r.WithContext(context.WithValue(r.Context(), caddyhttp.OriginalRequestCtxKey, orig))
		r.RequestURI = rewritten
		w := httptest.NewRecorder()
		if err := g.h.ServeHTTP(w, r, g.up); err != nil {
			t.Fatal(err)
		}
		return w
	}
	send("/one", "/same")
	if w := send("/two", "/same"); isHit(w) {
		t.Error("/two was answered with /one's entry: the key followed the rewrite")
	}
	if w := send("/one", "/other"); !isHit(w) {
		t.Error("/one was not found again after a different rewrite")
	}
}

func TestVaryKeysTheVariant(t *testing.T) {
	g := newRig(t, nil)
	g.up.set(func(w http.ResponseWriter, r *http.Request) error {
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Add("Vary", "Accept-Language")
		w.Header().Add("Vary", "accept-encoding")
		_, err := io.WriteString(w, r.Header.Get("Accept-Language")+"/"+r.Header.Get("Accept-Encoding"))
		return err
	})
	askers := [][]string{
		{"Accept-Language: fr", "Accept-Encoding: gzip"},
		{"Accept-Language: en", "Accept-Encoding: gzip"},
		{"Accept-Language: fr", "Accept-Encoding: zstd"},
		{"Accept-Language: fr"},
		nil,
	}
	bodies := []string{"fr/gzip", "en/gzip", "fr/zstd", "fr/", "/"}
	for i, h := range askers {
		w := g.get(u, h...)
		if isHit(w) || w.Body.String() != bodies[i] {
			t.Fatalf("%v: hit %v, body %q", h, isHit(w), w.Body)
		}
		want := "txco-edge; fwd=vary-miss; stored"
		if i == 0 {
			want = "txco-edge; fwd=uri-miss; stored"
		}
		if got := w.Header().Get("Cache-Status"); got != want {
			t.Errorf("%v: Cache-Status = %q, want %q", h, got, want)
		}
	}
	for i, h := range askers {
		if w := g.get(u, h...); !isHit(w) || w.Body.String() != bodies[i] {
			t.Errorf("%v: hit %v, body %q, want %q", h, isHit(w), w.Body, bodies[i])
		}
	}
	if g.up.count() != len(askers) {
		t.Errorf("the upstream was asked %d times, want %d", g.up.count(), len(askers))
	}
}

// When a URL starts varying on other headers, what was kept for it under
// the old ones goes: it could not be found by the new ones.
func TestVaryChangeDropsTheOldVariants(t *testing.T) {
	g := newRig(t, nil)
	g.up.set(says("by language", "Cache-Control: public, max-age=60", "Vary: Accept-Language"))
	g.get(u, "Accept-Language: fr")
	g.get(u, "Accept-Language: en")
	if n, _ := g.h.store.stats(); n != 2 {
		t.Fatalf("%d entries, want 2", n)
	}
	g.up.set(says("plain", "Cache-Control: public, max-age=60"))
	g.get(u, "Accept-Language: de", "Cache-Control: no-cache")
	if n, _ := g.h.store.stats(); n != 1 {
		t.Errorf("%d entries after the Vary changed, want 1", n)
	}
	if w := g.get(u, "Accept-Language: fr"); !isHit(w) || w.Body.String() != "plain" {
		t.Errorf("hit %v, body %q, want the plain answer", isHit(w), w.Body)
	}
}

// Requests the cache has no business with pass through as if it were not
// there, and what they are answered is not kept.
func TestRequestsThatPassThrough(t *testing.T) {
	for _, c := range []struct {
		name, method string
		headers      []string
	}{
		{"authorization", http.MethodGet, []string{"Authorization: Bearer x"}},
		{"post", http.MethodPost, nil},
		{"put", http.MethodPut, nil},
		{"delete", http.MethodDelete, nil},
		{"websocket", http.MethodGet, []string{"Connection: Upgrade", "Upgrade: websocket"}},
		{"no-store", http.MethodGet, []string{"Cache-Control: no-store"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newRig(t, nil)
			g.get(u) // an entry a passing request must not be answered from
			before := g.up.count()
			g.up.set(says("fresh", "Cache-Control: public, max-age=60"))
			for i := 1; i <= 2; i++ {
				w := g.do(c.method, u, c.headers...)
				if g.up.count() != before+i {
					t.Fatalf("request %d did not reach the upstream", i)
				}
				if w.Body.String() != "fresh" || w.Header().Get("Cache-Status") != "" || w.Header().Get("X-Cache") != "" {
					t.Errorf("body %q, Cache-Status %q: want the upstream's answer, untouched", w.Body, w.Header().Get("Cache-Status"))
				}
			}
			if w := g.get(u); !isHit(w) || w.Body.String() != "hello" {
				t.Errorf("a passing request changed the entry: hit %v, body %q", isHit(w), w.Body)
			}
		})
	}
}

// A reload reaches the upstream and replaces the entry.
func TestReloadRefreshesTheEntry(t *testing.T) {
	for _, h := range []string{"Cache-Control: no-cache", "Cache-Control: max-age=0", "Pragma: no-cache"} {
		t.Run(h, func(t *testing.T) {
			g := newRig(t, nil)
			g.get(u)
			g.up.set(says("newer", "Cache-Control: public, max-age=60"))
			w := g.get(u, h)
			if w.Body.String() != "newer" || w.Header().Get("Cache-Status") != "txco-edge; fwd=request; stored" {
				t.Errorf("reload: body %q, Cache-Status %q", w.Body, w.Header().Get("Cache-Status"))
			}
			if w := g.get(u); !isHit(w) || w.Body.String() != "newer" {
				t.Errorf("after the reload: hit %v, body %q", isHit(w), w.Body)
			}
			if n, _ := g.h.store.stats(); n != 1 {
				t.Errorf("%d entries, want 1", n)
			}
		})
	}
}

// An answer that did not arrive whole is never kept.
func TestCutOffAnswerIsNotKept(t *testing.T) {
	cc := "Cache-Control: public, max-age=60"
	for _, c := range []struct {
		name   string
		answer func(w http.ResponseWriter, r *http.Request) error
	}{
		{"the handler fails", func(w http.ResponseWriter, _ *http.Request) error {
			_ = says("hel", cc)(w, nil)
			return errors.New("upstream went away")
		}},
		{"the proxy aborts", func(w http.ResponseWriter, _ *http.Request) error {
			_ = says("hel", cc)(w, nil)
			panic(http.ErrAbortHandler)
		}},
		{"shorter than it said", says("hel", cc, "Content-Length: 5")},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newRig(t, nil)
			g.up.set(c.answer)
			func() {
				defer func() { _ = recover() }()
				r := request(http.MethodGet, u)
				_ = g.h.ServeHTTP(httptest.NewRecorder(), r, g.up)
			}()
			if n, _ := g.h.store.stats(); n != 0 || len(g.tmpFiles()) != 0 {
				t.Fatalf("%d entries, tmp %v: want nothing kept", n, g.tmpFiles())
			}
			g.up.set(says("hello", cc))
			if w := g.get(u); isHit(w) || w.Body.String() != "hello" {
				t.Errorf("next request: hit %v, body %q", isHit(w), w.Body)
			}
		})
	}
}

func TestTooLargeIsNotKept(t *testing.T) {
	big := strings.Repeat("x", 1000)
	for _, c := range []struct {
		name    string
		headers []string
	}{
		{"it says so", []string{"Cache-Control: public, max-age=60", "Content-Length: 1000"}},
		{"it does not say", []string{"Cache-Control: public, max-age=60"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newRig(t, func(h *Handler) { h.MaxObject = 999 })
			g.up.set(says(big, c.headers...))
			for i := 1; i <= 2; i++ {
				if w := g.get(u); isHit(w) || w.Body.String() != big || g.up.count() != i {
					t.Fatalf("request %d: hit %v, %d bytes", i, isHit(w), w.Body.Len())
				}
			}
			if n, _ := g.h.store.stats(); n != 0 || len(g.tmpFiles()) != 0 {
				t.Errorf("%d entries, tmp %v", n, g.tmpFiles())
			}
			// One byte less fits.
			g.up.set(says(big[:999], "Cache-Control: public, max-age=60"))
			g.get(u)
			if w := g.get(u); !isHit(w) {
				t.Error("an answer of max_object bytes was not kept")
			}
		})
	}
}

func TestRangesConditionalsAndHead(t *testing.T) {
	g := newRig(t, nil)
	g.up.set(func(w http.ResponseWriter, r *http.Request) error {
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("Etag", `"v1"`)
		w.Header().Set("Last-Modified", "Fri, 01 Jan 2027 00:00:00 GMT")
		w.Header().Set("Content-Type", "text/plain")
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes 0-1/10")
			w.WriteHeader(http.StatusPartialContent)
			_, err := io.WriteString(w, "01")
			return err
		}
		if r.Method == http.MethodHead {
			return nil
		}
		_, err := io.WriteString(w, "0123456789")
		return err
	})

	// On a miss, a range and a HEAD are the upstream's, and nothing is kept.
	if w := g.get(u, "Range: bytes=0-1"); w.Code != 206 || w.Body.String() != "01" || w.Header().Get("Cache-Status") != "txco-edge; fwd=uri-miss" {
		t.Errorf("range on a miss: %d %q %q", w.Code, w.Body, w.Header().Get("Cache-Status"))
	}
	g.do(http.MethodHead, u)
	if n, _ := g.h.store.stats(); n != 0 || g.up.count() != 2 {
		t.Fatalf("%d entries after a range and a HEAD, upstream asked %d times", n, g.up.count())
	}

	g.get(u)
	asked := g.up.count()
	for _, c := range []struct {
		name, method string
		headers      []string
		code         int
		body         string
		check        map[string]string
	}{
		{"range", "GET", []string{"Range: bytes=2-5"}, 206, "2345", map[string]string{"Content-Range": "bytes 2-5/10"}},
		{"suffix range", "GET", []string{"Range: bytes=-3"}, 206, "789", nil},
		{"range past the end", "GET", []string{"Range: bytes=50-"}, 416, "", nil},
		{"if-range, same", "GET", []string{"Range: bytes=0-0", `If-Range: "v1"`}, 206, "0", nil},
		{"if-range, other", "GET", []string{"Range: bytes=0-0", `If-Range: "v0"`}, 200, "0123456789", nil},
		{"if-none-match, same", "GET", []string{`If-None-Match: "v1"`}, 304, "", map[string]string{"Etag": `"v1"`}},
		{"if-none-match, other", "GET", []string{`If-None-Match: "v0"`}, 200, "0123456789", nil},
		{"if-modified-since", "GET", []string{"If-Modified-Since: Fri, 01 Jan 2027 00:00:00 GMT"}, 304, "", nil},
		{"head", "HEAD", nil, 200, "", map[string]string{"Content-Length": "10", "Content-Type": "text/plain"}},
	} {
		w := g.do(c.method, u, c.headers...)
		if !isHit(w) || w.Code != c.code || (c.code != 416 && w.Body.String() != c.body) {
			t.Errorf("%s: hit %v, %d %q, want %d %q", c.name, isHit(w), w.Code, w.Body, c.code, c.body)
		}
		for name, want := range c.check {
			if got := w.Header().Get(name); got != want {
				t.Errorf("%s: %s = %q, want %q", c.name, name, got, want)
			}
		}
	}
	if g.up.count() != asked {
		t.Errorf("a hit reached the upstream")
	}
}

func TestExpiryAndAge(t *testing.T) {
	g := newRig(t, nil)
	g.up.set(says("hello", "Cache-Control: public, max-age=10"))
	g.get(u)
	g.c.add(9 * time.Second)
	if w := g.get(u); !isHit(w) || w.Header().Get("Age") != "9" || w.Header().Get("Cache-Status") != "txco-edge; hit; ttl=1" {
		t.Errorf("at 9s: hit %v, Age %q, Cache-Status %q", isHit(w), w.Header().Get("Age"), w.Header().Get("Cache-Status"))
	}
	g.c.add(time.Second)
	if w := g.get(u); isHit(w) || w.Header().Get("Cache-Status") != "txco-edge; fwd=stale; stored" {
		t.Errorf("at 10s: Cache-Status %q, want a stale miss", w.Header().Get("Cache-Status"))
	}
	if g.up.count() != 2 {
		t.Errorf("the upstream was asked %d times, want 2", g.up.count())
	}
}

// max_ttl bounds every entry, whatever the answer says.
func TestMaxTTLCaps(t *testing.T) {
	g := newRig(t, func(h *Handler) { h.MaxTTL = caddy.Duration(time.Hour) })
	g.up.set(says("hello", "Cache-Control: public, max-age=31536000, immutable"))
	g.get(u)
	g.c.add(time.Hour - time.Second)
	if w := g.get(u); !isHit(w) {
		t.Error("gone before max_ttl")
	}
	g.c.add(time.Second)
	if w := g.get(u); isHit(w) {
		t.Error("still served at max_ttl")
	}
}

// An answer that was already old when it arrived is served for what is
// left of its life, and its Age says so.
func TestUpstreamAgeCounts(t *testing.T) {
	g := newRig(t, nil)
	g.up.set(says("hello", "Cache-Control: public, max-age=60", "Age: 50"))
	g.get(u)
	g.c.add(5 * time.Second)
	if w := g.get(u); !isHit(w) || w.Header().Get("Age") != "55" {
		t.Errorf("hit %v, Age %q, want 55", isHit(w), w.Header().Get("Age"))
	}
	g.c.add(5 * time.Second)
	if w := g.get(u); isHit(w) {
		t.Error("served past the answer's own life")
	}

	g = newRig(t, nil)
	g.up.set(says("hello", "Cache-Control: public, max-age=60", "Age: 60"))
	if w := g.get(u); !strings.HasSuffix(w.Header().Get("Cache-Status"), "detail=no-lifetime") {
		t.Errorf("an answer with no life left: Cache-Status %q", w.Header().Get("Cache-Status"))
	}
}

func TestEvictsLeastRecentlyUsed(t *testing.T) {
	body := strings.Repeat("x", 1000)
	g := newRig(t, func(h *Handler) { h.MaxSize = 4500; h.MaxObject = 2000 })
	g.up.set(says(body, "Cache-Control: public, max-age=60"))
	url := func(i int) string { return fmt.Sprintf("https://a.example/%d", i) }
	for i := 0; i < 3; i++ {
		g.get(url(i))
	}
	g.get(url(0)) // used again: 1 is now the least recently used
	g.get(url(3))
	// A HEAD finds an entry and never makes one, so looking changes nothing
	// but the order, and 1 is looked at first.
	for _, c := range []struct {
		i    int
		held bool
	}{{1, false}, {0, true}, {2, true}, {3, true}} {
		if got := isHit(g.do(http.MethodHead, url(c.i))); got != c.held {
			t.Errorf("entry %d held = %v, want %v", c.i, got, c.held)
		}
	}
	entries, bytes := g.h.store.stats()
	if bytes > 4500 || bytes != diskUse(t, g.h.Dir) {
		t.Errorf("%d entries, %d bytes counted, %d on disk, limit 4500", entries, bytes, diskUse(t, g.h.Dir))
	}
}

func TestMaxEntries(t *testing.T) {
	g := newRig(t, func(h *Handler) { h.MaxEntries = 3 })
	for i := 0; i < 10; i++ {
		g.get(fmt.Sprintf("https://a.example/%d", i))
	}
	if n, bytes := g.h.store.stats(); n != 3 || bytes != diskUse(t, g.h.Dir) {
		t.Errorf("%d entries (%d bytes counted, %d on disk), want 3", n, bytes, diskUse(t, g.h.Dir))
	}
}

// diskUse is the bytes of every stored answer under dir.
func diskUse(t *testing.T, dir string) int64 {
	t.Helper()
	var total int64
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && info.Name() != marker {
			total += info.Size()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return total
}

// The client has the start of an answer before the upstream has sent the
// rest: the handler holds nothing back, kept or not.
func TestAnswerStreams(t *testing.T) {
	for _, cc := range []string{"public, max-age=60", "no-store"} {
		t.Run(cc, func(t *testing.T) {
			g := newRig(t, nil)
			release := make(chan struct{})
			g.up.set(func(w http.ResponseWriter, _ *http.Request) error {
				w.Header().Set("Cache-Control", cc)
				_, _ = io.WriteString(w, "first")
				if err := http.NewResponseController(w).Flush(); err != nil {
					return err
				}
				<-release
				_, err := io.WriteString(w, "second")
				return err
			})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = g.h.ServeHTTP(w, r, g.up)
			}))
			defer srv.Close()

			resp, err := http.Get(srv.URL + "/stream")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			got := make(chan string, 1)
			go func() {
				buf := make([]byte, 5)
				_, _ = io.ReadFull(resp.Body, buf)
				got <- string(buf)
			}()
			select {
			case s := <-got:
				if s != "first" {
					t.Errorf("read %q", s)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the first part did not arrive while the upstream was still answering")
			}
			close(release)
			rest, _ := io.ReadAll(resp.Body)
			if string(rest) != "second" {
				t.Errorf("rest = %q", rest)
			}
		})
	}
}

// readerFromRecorder is a ResponseWriter that takes a body by ReadFrom, as
// the server's own does.
type readerFromRecorder struct {
	*httptest.ResponseRecorder
	used bool
}

func (r *readerFromRecorder) ReadFrom(src io.Reader) (int64, error) {
	r.used = true
	return io.Copy(r.ResponseRecorder, src)
}

// A body handed over with io.Copy is kept whole: it does not go around the
// copy to disk.
func TestBodyCopiedInIsKept(t *testing.T) {
	g := newRig(t, nil)
	body := strings.Repeat("0123456789", 10000)
	g.up.set(func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Cache-Control", "public, max-age=60")
		_, err := io.Copy(w, struct{ io.Reader }{strings.NewReader(body)})
		return err
	})
	w := &readerFromRecorder{ResponseRecorder: httptest.NewRecorder()}
	if err := g.h.ServeHTTP(w, request(http.MethodGet, u), g.up); err != nil {
		t.Fatal(err)
	}
	if w.Body.String() != body {
		t.Fatalf("the client got %d bytes, want %d", w.Body.Len(), len(body))
	}
	if hit := g.get(u); !isHit(hit) || hit.Body.String() != body {
		t.Errorf("hit %v with %d bytes, want %d", isHit(hit), hit.Body.Len(), len(body))
	}

	// One that is not kept still goes by the writer's own ReadFrom.
	g.up.set(func(w http.ResponseWriter, _ *http.Request) error {
		_, err := io.Copy(w, struct{ io.Reader }{strings.NewReader(body)})
		return err
	})
	w = &readerFromRecorder{ResponseRecorder: httptest.NewRecorder()}
	if err := g.h.ServeHTTP(w, request(http.MethodGet, "https://a.example/other"), g.up); err != nil {
		t.Fatal(err)
	}
	if !w.used || w.Body.String() != body {
		t.Errorf("ReadFrom used %v, %d bytes", w.used, w.Body.Len())
	}
}

// What belongs to one connection, or to one moment, is not kept with the
// answer.
func TestConnectionHeadersAreNotKept(t *testing.T) {
	g := newRig(t, nil)
	g.up.set(says("hello", "Cache-Control: public, max-age=60", "Connection: keep-alive, X-Hop",
		"Keep-Alive: timeout=5", "X-Hop: 1", "Transfer-Encoding: chunked", "X-Kept: yes"))
	g.get(u)
	w := g.get(u)
	if !isHit(w) {
		t.Fatal("not kept")
	}
	for _, name := range []string{"Connection", "Keep-Alive", "X-Hop", "Transfer-Encoding"} {
		if got := w.Header().Get(name); got != "" {
			t.Errorf("a hit carries %s: %q", name, got)
		}
	}
	if w.Header().Get("X-Kept") != "yes" {
		t.Error("an ordinary header was lost")
	}
}

// An upstream that is a cache itself has its Cache-Status kept on a miss,
// with this cache's after it, and a hit carries only this cache's.
func TestUpstreamCacheStatusIsKeptOnAMiss(t *testing.T) {
	g := newRig(t, nil)
	g.up.set(says("hello", "Cache-Control: public, max-age=60", "Cache-Status: origin; hit"))
	first := g.get(u)
	if got := first.Header().Values("Cache-Status"); len(got) != 2 || got[0] != "origin; hit" || got[1] != "txco-edge; fwd=uri-miss; stored" {
		t.Errorf("miss: Cache-Status %q", got)
	}
	if got := g.get(u).Header().Values("Cache-Status"); len(got) != 1 || !strings.HasPrefix(got[0], "txco-edge; hit") {
		t.Errorf("hit: Cache-Status %q", got)
	}
}

// Many answers that expire together are all swept, in batches.
func TestSweepIsBatched(t *testing.T) {
	g := newRig(t, nil)
	g.up.set(says("x", "Cache-Control: public, max-age=10"))
	const n = 2*sweepBatch + 10
	for i := 0; i < n; i++ {
		g.get(fmt.Sprintf("https://a.example/%d", i))
	}
	if got, _ := g.h.store.stats(); got != n {
		t.Fatalf("%d entries, want %d", got, n)
	}
	g.h.store.sweep(g.c.now().Add(time.Minute))
	if got, bytes := g.h.store.stats(); got != 0 || bytes != 0 || diskUse(t, g.h.Dir) != 0 {
		t.Errorf("%d entries and %d bytes after the sweep, %d on disk", got, bytes, diskUse(t, g.h.Dir))
	}
}

// X-Cache says HIT or MISS and nothing else: MISS for every looked-up
// request that went to the upstream, whatever the reason and whether or not
// the answer is kept. An upstream's own X-Cache is not passed off as ours,
// on a miss or from the kept copy.
func TestXCache(t *testing.T) {
	g := newRig(t, nil)
	g.up.set(says("hello", "Cache-Control: public, max-age=10", "X-Cache: HIT from somewhere"))
	for _, c := range []struct {
		name, method, want string
		headers            []string
		wait               time.Duration
	}{
		{"head on a miss", "HEAD", "MISS", nil, 0},
		{"range on a miss", "GET", "MISS", []string{"Range: bytes=0-1"}, 0},
		{"first", "GET", "MISS", nil, 0},
		{"second", "GET", "HIT", nil, 0},
		{"head", "HEAD", "HIT", nil, 0},
		{"range", "GET", "HIT", []string{"Range: bytes=0-1"}, 0},
		{"not modified", "GET", "HIT", []string{"If-Modified-Since: Sat, 02 Jan 2038 12:00:00 GMT"}, 0},
		{"reload", "GET", "MISS", []string{"Cache-Control: no-cache"}, 0},
		{"after the reload", "GET", "HIT", nil, 0},
		{"expired", "GET", "MISS", nil, 11 * time.Second},
	} {
		g.c.add(c.wait)
		w := g.do(c.method, u, c.headers...)
		got := w.Header().Values("X-Cache")
		if len(got) != 1 || got[0] != c.want {
			t.Errorf("%s: X-Cache %q, want %s", c.name, got, c.want)
		}
	}
	g.up.set(says("no", "Cache-Control: no-store"))
	if got := g.get("https://a.example/private").Header().Get("X-Cache"); got != "MISS" {
		t.Errorf("an answer that is not kept: X-Cache %q, want MISS", got)
	}
}

// A hit does not invent a Content-Type the upstream did not send.
func TestHitGuessesNoContentType(t *testing.T) {
	g := newRig(t, nil)
	g.up.set(func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header()["Content-Type"] = nil
		_, err := io.WriteString(w, "<html>")
		return err
	})
	g.get(u)
	if w := g.get(u); !isHit(w) || w.Header().Get("Content-Type") != "" {
		t.Errorf("hit %v, Content-Type %q", isHit(w), w.Header().Get("Content-Type"))
	}
}

// A file that is cut short, or gone, is a miss and is forgotten.
func TestDamagedEntryIsAMiss(t *testing.T) {
	for _, damage := range []string{"truncate", "remove", "garbage"} {
		t.Run(damage, func(t *testing.T) {
			g := newRig(t, nil)
			g.get(u)
			var file string
			_ = filepath.Walk(g.h.Dir, func(path string, info os.FileInfo, _ error) error {
				if info != nil && !info.IsDir() && info.Name() != marker {
					file = path
				}
				return nil
			})
			if file == "" {
				t.Fatal("no entry on disk")
			}
			var err error
			switch damage {
			case "truncate":
				err = os.Truncate(file, 3)
			case "remove":
				err = os.Remove(file)
			case "garbage":
				err = os.WriteFile(file, bytes.Repeat([]byte{0xff}, 64), 0o640)
			}
			if err != nil {
				t.Fatal(err)
			}
			if w := g.get(u); isHit(w) || w.Body.String() != "hello" || g.up.count() != 2 {
				t.Errorf("hit %v, body %q, upstream asked %d times", isHit(w), w.Body, g.up.count())
			}
			if w := g.get(u); !isHit(w) {
				t.Error("not kept again after the damage")
			}
		})
	}
}

// An entry that is another request's, by some accident of the key, is not
// served.
func TestEntryOfAnotherRequestIsNotServed(t *testing.T) {
	g := newRig(t, nil)
	g.get(u)
	s := g.h.store
	s.mu.Lock()
	var e *entry
	for _, e = range s.entries {
	}
	path := s.path(e)
	s.mu.Unlock()
	h, err := readEntry(path)
	if err != nil {
		t.Fatal(err)
	}
	m := h.meta
	_ = h.Close()
	m.Host = "b.example"
	m.Size = 5
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	file := append([]byte("other"), raw...)
	file = binary.BigEndian.AppendUint64(file, uint64(len(raw)))
	if err := os.WriteFile(path, file, 0o640); err != nil {
		t.Fatal(err)
	}
	if h, err := readEntry(path); err != nil {
		t.Fatalf("the entry written by hand does not read back: %v", err)
	} else {
		_ = h.Close()
	}
	if w := g.get(u); isHit(w) || w.Body.String() != "hello" {
		t.Errorf("hit %v, body %q: served b.example's entry for a.example", isHit(w), w.Body)
	}
}

func TestSweepDropsExpired(t *testing.T) {
	g := newRig(t, nil)
	g.up.set(says("hello", "Cache-Control: public, max-age=10"))
	g.get("https://a.example/short")
	g.up.set(says("hello", "Cache-Control: public, max-age=100"))
	g.get("https://a.example/long")
	g.h.store.sweep(g.c.now().Add(50 * time.Second))
	if n, bytes := g.h.store.stats(); n != 1 || bytes != diskUse(t, g.h.Dir) {
		t.Errorf("%d entries after the sweep (%d bytes counted, %d on disk), want 1", n, bytes, diskUse(t, g.h.Dir))
	}
	g.h.store.sweep(g.c.now().Add(500 * time.Second))
	left, _ := os.ReadDir(g.h.Dir)
	if len(left) != 2 { // the marker and tmp
		t.Errorf("the directory still holds %d things after everything expired", len(left))
	}
}

// The store empties a directory that is a cache's, and leaves alone one
// that is not.
func TestStoreDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	g := newRig(t, func(h *Handler) { h.Dir = dir })
	g.get(u)
	if n, _ := g.h.store.stats(); n != 1 {
		t.Fatal("nothing kept")
	}
	again, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Destruct()
	if got := diskUse(t, dir); got != 0 {
		t.Errorf("a restart left %d bytes in the cache", got)
	}

	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "keep.txt"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openStore(other); err == nil {
		t.Error("took a directory that holds somebody's files")
	}
	if b, _ := os.ReadFile(filepath.Join(other, "keep.txt")); string(b) != "mine" {
		t.Error("the file in it is gone")
	}
	if _, err := openStore("relative/dir"); err == nil {
		t.Error("took a relative path")
	}
}

func TestParseCacheControl(t *testing.T) {
	d := parseCacheControl([]string{`Public , MAX-AGE=60,no-cache="a, b", x="1"`, "s-maxage = 5"})
	for name, want := range map[string]string{"public": "", "max-age": "60", "no-cache": "a, b", "x": "1", "s-maxage": "5"} {
		if got, ok := d[name]; !ok || got != want {
			t.Errorf("%s = %q (present %v), want %q", name, got, ok, want)
		}
	}
	if _, ok := parseCacheControl([]string{"max-age=-1"}).seconds("max-age"); ok {
		t.Error("a negative max-age was read as seconds")
	}
	if _, ok := parseCacheControl([]string{"max-age=soon"}).seconds("max-age"); ok {
		t.Error("a word was read as seconds")
	}
}

func TestCaddyfile(t *testing.T) {
	h := new(Handler)
	err := h.UnmarshalCaddyfile(caddyfile.NewTestDispenser(`edge_cache {
		dir         /var/cache/txco-edge
		max_size    1GiB
		max_object  32MiB
		max_ttl     1h
		max_entries 20000
		name        edge
	}`))
	if err != nil {
		t.Fatal(err)
	}
	want := Handler{Dir: "/var/cache/txco-edge", MaxSize: 1 << 30, MaxObject: 32 << 20,
		MaxTTL: caddy.Duration(time.Hour), MaxEntries: 20000, Name: "edge"}
	if h.Dir != want.Dir || h.MaxSize != want.MaxSize || h.MaxObject != want.MaxObject ||
		h.MaxTTL != want.MaxTTL || h.MaxEntries != want.MaxEntries || h.Name != want.Name {
		t.Errorf("got %+v", h)
	}
	for _, bad := range []string{
		"edge_cache {\n bogus 1\n}",
		"edge_cache {\n max_size lots\n}",
		"edge_cache {\n max_ttl -1h\n}",
		"edge_cache {\n max_entries 0\n}",
		"edge_cache extra",
	} {
		if err := new(Handler).UnmarshalCaddyfile(caddyfile.NewTestDispenser(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// Provision refuses what cannot work, and two handlers on one directory
// share one store.
func TestProvision(t *testing.T) {
	ctx, cancel := caddy.NewContext(caddy.Context{Context: t.Context()})
	defer cancel()
	for name, h := range map[string]*Handler{
		"no dir":           {},
		"relative dir":     {Dir: "cache"},
		"object over size": {Dir: t.TempDir(), MaxSize: 10, MaxObject: 11},
	} {
		if err := h.Provision(ctx); err == nil {
			t.Errorf("%s: provisioned", name)
		}
		_ = h.Cleanup()
	}
	dir := filepath.Join(t.TempDir(), "cache")
	a, b := &Handler{Dir: dir}, &Handler{Dir: dir + "/"}
	for _, h := range []*Handler{a, b} {
		if err := h.Provision(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if a.store != b.store {
		t.Error("two handlers on one directory have two stores")
	}
	if a.MaxTTL != caddy.Duration(time.Hour) || a.MaxObject != 32<<20 || a.Name != "txco-edge" {
		t.Errorf("defaults: %+v", a)
	}
	if err := a.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if n, _ := stores.References(dir); n != 1 {
		t.Errorf("%d references after one handler left, want 1", n)
	}
	if err := b.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, held := stores.References(dir); held {
		t.Error("the store outlived its handlers")
	}
}
