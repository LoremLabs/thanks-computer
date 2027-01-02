package edgecache

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
)

// maxVary is the most request headers one answer may vary on and still be
// stored.
const maxVary = 8

// directives is a Cache-Control header, parsed: each directive's name in
// lower case, and its value ("" when it has none).
type directives map[string]string

// parseCacheControl reads every Cache-Control line of a message. A quoted
// value may hold a comma (`no-cache="a, b"`), so the split respects quotes.
func parseCacheControl(lines []string) directives {
	d := directives{}
	for _, line := range lines {
		start, quoted := 0, false
		for i := 0; i <= len(line); i++ {
			if i < len(line) {
				if line[i] == '"' {
					quoted = !quoted
				}
				if line[i] != ',' || quoted {
					continue
				}
			}
			name, val, _ := strings.Cut(strings.TrimSpace(line[start:i]), "=")
			start = i + 1
			if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
				d[name] = strings.Trim(strings.TrimSpace(val), `"`)
			}
		}
	}
	return d
}

func (d directives) has(name string) bool {
	_, ok := d[name]
	return ok
}

// seconds is a directive's value as a count of seconds, when it is one.
func (d directives) seconds(name string) (int64, bool) {
	v, ok := d[name]
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// lookupable says whether a request may be answered from the cache at all.
// One that is not passes through as if the handler were not there.
func lookupable(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	return r.Header.Get("Authorization") == "" && r.Header.Get("Upgrade") == ""
}

// What a request's own Cache-Control asks of the cache.
const (
	reqUse     = iota // answer from the cache when it can
	reqRefresh        // go to the upstream, and keep what comes back
	reqBypass         // go to the upstream, and keep nothing
)

// requestWish reads what the client asked for. A reload (`no-cache`, or
// `max-age=0`, or the older `Pragma: no-cache`) refreshes the entry;
// `no-store` leaves the cache out of it.
func requestWish(r *http.Request) int {
	lines := r.Header.Values("Cache-Control")
	if len(lines) == 0 {
		if strings.Contains(strings.ToLower(r.Header.Get("Pragma")), "no-cache") {
			return reqRefresh
		}
		return reqUse
	}
	d := parseCacheControl(lines)
	if d.has("no-store") {
		return reqBypass
	}
	if d.has("no-cache") {
		return reqRefresh
	}
	if n, ok := d.seconds("max-age"); ok && n == 0 {
		return reqRefresh
	}
	return reqUse
}

// policy is what an answer's own headers allow the cache to do with it.
type policy struct {
	// ttl is how long the answer may be served for, from now.
	ttl time.Duration
	// age is how old the answer already was when it arrived.
	age time.Duration
	// vary names the request headers the answer depends on: canonical,
	// sorted, without repeats.
	vary []string
}

// storable decides whether an answer may be kept, from its status and
// headers alone. why names the reason when it may not.
//
// The rule is the author's explicit word and nothing else: the answer says
// `public` or `immutable`, takes neither back, and states its lifetime. No
// header, no entry: there is no default lifetime and Expires is not read.
func storable(status int, h http.Header, maxObject int64, maxTTL time.Duration) (p policy, why string) {
	if status != http.StatusOK {
		return p, "status"
	}
	lines := h.Values("Cache-Control")
	if len(lines) == 0 {
		return p, "no-policy"
	}
	d := parseCacheControl(lines)
	for _, no := range []string{"private", "no-store", "no-cache"} {
		if d.has(no) {
			return p, no
		}
	}
	if !d.has("public") && !d.has("immutable") {
		return p, "not-public"
	}
	life, ok := d.seconds("s-maxage")
	if !ok {
		life, ok = d.seconds("max-age")
	}
	if !ok || life <= 0 {
		return p, "no-lifetime"
	}
	if len(h.Values("Set-Cookie")) > 0 {
		return p, "set-cookie"
	}
	if h.Get("Content-Range") != "" {
		return p, "partial"
	}
	if cl := h.Get("Content-Length"); cl != "" {
		if n, err := strconv.ParseInt(cl, 10, 64); err == nil && n > maxObject {
			return p, "too-large"
		}
	}
	vary, ok := varyNames(h)
	if !ok {
		return p, "vary"
	}
	p.vary = vary

	const year = 365 * 24 * time.Hour
	p.ttl = year
	if life < int64(year/time.Second) {
		p.ttl = time.Duration(life) * time.Second
	}
	if a, err := strconv.ParseInt(strings.TrimSpace(h.Get("Age")), 10, 64); err == nil && a > 0 {
		p.age = time.Duration(a) * time.Second
		if p.ttl -= p.age; p.ttl <= 0 {
			return p, "no-lifetime"
		}
	}
	if maxTTL > 0 && p.ttl > maxTTL {
		p.ttl = maxTTL
	}
	return p, ""
}

// varyNames lists the request headers an answer varies on. It is false for
// an answer that cannot be keyed: `Vary: *`, too many names, or a name that
// makes the answer one visitor's own.
func varyNames(h http.Header) ([]string, bool) {
	seen := map[string]bool{}
	var names []string
	for _, line := range h.Values("Vary") {
		for _, name := range strings.Split(line, ",") {
			name = http.CanonicalHeaderKey(strings.TrimSpace(name))
			switch name {
			case "":
				continue
			case "*", "Cookie", "Authorization":
				return nil, false
			}
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	if len(names) > maxVary {
		return nil, false
	}
	sort.Strings(names)
	return names, true
}

// varyValues is what a request sent for each header an answer varies on.
func varyValues(names []string, r *http.Request) map[string]string {
	if len(names) == 0 {
		return nil
	}
	vals := make(map[string]string, len(names))
	for _, name := range names {
		vals[name] = strings.TrimSpace(strings.Join(r.Header.Values(name), ","))
	}
	return vals
}

// hostOf is the hostname a request named: lower case, no port.
func hostOf(r *http.Request) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// targetOf is the request target as the client sent it: path and query,
// before any rewrite (a rewrite changes r.RequestURI too), nothing
// reordered or cleaned.
func targetOf(r *http.Request) string {
	if orig, ok := r.Context().Value(caddyhttp.OriginalRequestCtxKey).(http.Request); ok && orig.RequestURI != "" {
		return orig.RequestURI
	}
	return r.RequestURI
}

func schemeOf(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// The keys are kept as bytes, not as the hex they are written in on disk:
// the index holds one of each for every answer.
type (
	hkey [16]byte // a hostname
	pkey [32]byte // a URL: scheme, hostname and request target
	vkey [16]byte // one answer among those a URL has
)

func (k hkey) String() string { return hex.EncodeToString(k[:]) }
func (k pkey) String() string { return hex.EncodeToString(k[:]) }
func (k vkey) String() string { return hex.EncodeToString(k[:]) }

// hashOf hashes its parts, each with its length in front, so no two lists
// of parts run together into the same bytes.
func hashOf(parts ...string) (sum [32]byte) {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(strconv.Itoa(len(p))))
		h.Write([]byte{':'})
		h.Write([]byte(p))
	}
	h.Sum(sum[:0])
	return sum
}

// hostKey names a hostname's directory.
func hostKey(host string) hkey {
	sum := hashOf(host)
	return hkey(sum[:16])
}

// primaryKey names a URL: scheme, hostname and request target.
func primaryKey(scheme, host, target string) pkey { return hashOf(scheme, host, target) }

// variantKey names one answer among those a URL has, by what the request
// sent for the headers the answer varies on. An answer that varies on
// nothing has the zero key.
func variantKey(names []string, vals map[string]string) vkey {
	if len(names) == 0 {
		return vkey{}
	}
	parts := make([]string, 0, 2*len(names))
	for _, name := range names {
		parts = append(parts, name, vals[name])
	}
	sum := hashOf(parts...)
	return vkey(sum[:16])
}
