package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/filecas/filestore"
	"github.com/loremlabs/thanks-computer/chassis/server/static"
)

func reqIn(t *testing.T, path, stack, ifNoneMatch string) []byte {
	t.Helper()
	in, _ := sjson.Set("{}", "_txc.web.req.url.path", path)
	if stack != "" {
		in, _ = sjson.Set(in, "_txc.route.stack", stack)
	}
	if ifNoneMatch != "" {
		in, _ = sjson.Set(in, "_txc.web.req.headers.If-None-Match.0", ifNoneMatch)
	}
	return []byte(in)
}

func mkfile(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func body(t *testing.T, env string) string {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(gjson.Get(env, "_txc.web.res.body").String())
	if err != nil {
		t.Fatalf("body not base64: %v", err)
	}
	return string(b)
}

// Routed-stack request gets that stack's FILES + a strong ETag and
// halts; unrouted falls back to chassis-wide.
func TestStaticResultBodyLayeredAndETag(t *testing.T) {
	ws := t.TempDir()
	mkfile(t, ws, "FILES/robots.txt", "CHASSIS")
	mkfile(t, ws, "OPS/hello-world/FILES/robots.txt", "STACK")
	ix := static.NewIndex(ws, zap.NewNop())

	env := staticResultBody(context.Background(), ix, nil, nil, reqIn(t, "/robots.txt", "hello-world", ""))
	if gjson.Get(env, "_txc.web.res.status").Int() != 200 || !gjson.Get(env, "_txc.halt").Bool() {
		t.Fatalf("want 200+halt; env=%s", env)
	}
	if body(t, env) != "STACK" {
		t.Fatalf("routed body=%q want STACK", body(t, env))
	}
	etag := gjson.Get(env, "_txc.web.res.headers.etag.0").String()
	if len(etag) < 3 {
		t.Fatalf("missing ETag; env=%s", env)
	}

	// Conditional GET with the matching ETag → 304, no body.
	c := staticResultBody(context.Background(), ix, nil, nil, reqIn(t, "/robots.txt", "hello-world", etag))
	if gjson.Get(c, "_txc.web.res.status").Int() != 304 {
		t.Fatalf("want 304; env=%s", c)
	}
	if gjson.Get(c, "_txc.web.res.body").Exists() {
		t.Fatalf("304 must have no body; env=%s", c)
	}
	if !gjson.Get(c, "_txc.halt").Bool() {
		t.Fatalf("304 must halt")
	}

	if body(t, staticResultBody(context.Background(), ix, nil, nil, reqIn(t, "/robots.txt", "", ""))) != "CHASSIS" {
		t.Fatal("unrouted must fall back to chassis")
	}
}

// If-None-Match is a list, may arrive on several lines, and compares weakly
// (RFC 9110): any entry naming the file's ETag, a W/ form of it, or "*"
// earns a 304; anything else gets the file.
func TestStaticResultBodyIfNoneMatchForms(t *testing.T) {
	ws := t.TempDir()
	mkfile(t, ws, "OPS/site/FILES/robots.txt", "User-agent: *")
	ix := static.NewIndex(ws, zap.NewNop())
	full := staticResultBody(context.Background(), ix, nil, nil, reqIn(t, "/robots.txt", "site", ""))
	etag := gjson.Get(full, "_txc.web.res.headers.etag.0").String() // quoted
	bare := etag[1 : len(etag)-1]

	for name, c := range map[string]struct {
		lines []string
		want  int64
	}{
		"exact":                {[]string{etag}, 304},
		"weak":                 {[]string{`W/` + etag}, 304},
		"in a list":            {[]string{`"nope", ` + etag}, 304},
		"weak in a list":       {[]string{`"nope", W/` + etag}, 304},
		"on a second line":     {[]string{`"nope"`, etag}, 304},
		"star":                 {[]string{"*"}, 304},
		"unquoted":             {[]string{bare}, 304},
		"no entry names it":    {[]string{`"nope", W/"other"`}, 200},
		"a prefix is no match": {[]string{`"` + bare[:10] + `"`}, 200},
	} {
		t.Run(name, func(t *testing.T) {
			in := string(reqIn(t, "/robots.txt", "site", ""))
			for i, l := range c.lines {
				in, _ = sjson.Set(in, "_txc.web.req.headers.If-None-Match."+string(rune('0'+i)), l)
			}
			env := staticResultBody(context.Background(), ix, nil, nil, []byte(in))
			if got := gjson.Get(env, "_txc.web.res.status").Int(); got != c.want {
				t.Fatalf("status=%d want %d; env=%s", got, c.want, env)
			}
		})
	}
}

// Static answers GET and HEAD only: any other method reaches the stack, so a
// POST to /login is the app's, not login.html. No method counts as GET.
func TestStaticResultBodyMethods(t *testing.T) {
	ws := t.TempDir()
	mkfile(t, ws, "OPS/site/FILES/login.html", "<!doctype html>login")
	mkfile(t, ws, "OPS/site/FILES/assets/app.css", "body{}")
	ix := static.NewIndex(ws, zap.NewNop())
	for _, c := range []struct {
		method, path string
		served       bool
	}{
		{"", "/login", true},
		{"GET", "/login", true},
		{"HEAD", "/login", true},
		{"POST", "/login", false},
		{"PUT", "/assets/app.css", false},
		{"DELETE", "/assets/gone.css", false}, // not even the Owned 404
	} {
		in, _ := sjson.SetBytes(reqIn(t, c.path, "site", ""), "_txc.web.req.method", c.method)
		if c.method == "" {
			in = reqIn(t, c.path, "site", "")
		}
		env := staticResultBody(context.Background(), ix, nil, nil, in)
		if served := gjson.Get(env, "_txc.halt").Bool(); served != c.served {
			t.Errorf("%s %s: served=%v want %v; env=%s", c.method, c.path, served, c.served, env)
		}
	}
}

// A file under a prefix its layer marks immutable gets a year-long cache;
// HTML always revalidates, even there. A dot path is a miss.
func TestStaticResultBodyImmutableAndDotPath(t *testing.T) {
	ws := t.TempDir()
	mkfile(t, ws, "OPS/site/FILES/index.html", "<!doctype html>home")
	mkfile(t, ws, "OPS/site/FILES/app/immutable/x.js", "x")
	mkfile(t, ws, "OPS/site/FILES/app/immutable/page.html", "<!doctype html>p")
	mkfile(t, ws, "OPS/site/FILES/"+static.ImmutableMarker("app/immutable/"), "")
	ix := static.NewIndex(ws, zap.NewNop())

	cc := func(p string) string {
		env := staticResultBody(context.Background(), ix, nil, nil, reqIn(t, p, "site", ""))
		return gjson.Get(env, "_txc.web.res.headers.cache-control.0").String()
	}
	if got := cc("/app/immutable/x.js"); got != "public, max-age=31536000, immutable" {
		t.Errorf("immutable asset cache-control=%q", got)
	}
	if got := cc("/app/immutable/page.html"); got != "max-age=0, must-revalidate" {
		t.Errorf("html under an immutable prefix cache-control=%q", got)
	}
	if env := staticResultBody(context.Background(), ix, nil, nil, reqIn(t, "/.env", "site", "")); env != "{}" {
		t.Errorf("/.env: want a fall-through, got %s", env)
	}
}

// HTML must revalidate (so a deploy's new HTML + asset URLs are picked up); other
// (content-hashed) assets stay cacheable. The 304 echoes the same policy.
func TestStaticResultBodyCachePolicy(t *testing.T) {
	ws := t.TempDir()
	mkfile(t, ws, "OPS/site/FILES/index.html", "<!doctype html><title>hi</title>")
	mkfile(t, ws, "OPS/site/FILES/robots.txt", "User-agent: *")
	ix := static.NewIndex(ws, zap.NewNop())

	html := staticResultBody(context.Background(), ix, nil, nil, reqIn(t, "/index.html", "site", ""))
	if cc := gjson.Get(html, "_txc.web.res.headers.cache-control.0").String(); cc != "max-age=0, must-revalidate" {
		t.Fatalf("html cache-control=%q want max-age=0, must-revalidate; env=%s", cc, html)
	}

	asset := staticResultBody(context.Background(), ix, nil, nil, reqIn(t, "/robots.txt", "site", ""))
	if cc := gjson.Get(asset, "_txc.web.res.headers.cache-control.0").String(); cc != "public, max-age=3600" {
		t.Fatalf("asset cache-control=%q want public, max-age=3600; env=%s", cc, asset)
	}

	// A conditional GET of the HTML → 304 that carries the same (revalidate) policy.
	etag := gjson.Get(html, "_txc.web.res.headers.etag.0").String()
	c := staticResultBody(context.Background(), ix, nil, nil, reqIn(t, "/index.html", "site", etag))
	if gjson.Get(c, "_txc.web.res.status").Int() != 304 {
		t.Fatalf("want 304; env=%s", c)
	}
	if cc := gjson.Get(c, "_txc.web.res.headers.cache-control.0").String(); cc != "max-age=0, must-revalidate" {
		t.Fatalf("304 cache-control=%q want max-age=0, must-revalidate", cc)
	}
}

// A directory in FILES owns its prefix: a miss under it is a static
// 404 + halt, NOT a pass-through to the app.
func TestStaticResultBodyOwnedDir404(t *testing.T) {
	ws := t.TempDir()
	mkfile(t, ws, "FILES/assets/app.css", "body{}")
	ix := static.NewIndex(ws, zap.NewNop())

	env := staticResultBody(context.Background(), ix, nil, nil, reqIn(t, "/assets/missing.js", "", ""))
	if gjson.Get(env, "_txc.web.res.status").Int() != 404 {
		t.Fatalf("owned miss must be 404; env=%s", env)
	}
	if !gjson.Get(env, "_txc.halt").Bool() {
		t.Fatalf("owned 404 must halt; env=%s", env)
	}
	if cc := gjson.Get(env, "_txc.web.res.headers.cache-control.0").String(); cc != "no-store" {
		t.Fatalf("owned 404 must not be kept: cache-control %q; env=%s", cc, env)
	}
}

// Embedded favicon with no workspace.
func TestStaticResultBodyEmbeddedFavicon(t *testing.T) {
	env := staticResultBody(context.Background(), static.NewIndex("", zap.NewNop()), nil, nil, reqIn(t, "/favicon.ico", "", ""))
	if gjson.Get(env, "_txc.web.res.status").Int() != 200 {
		t.Fatalf("want 200; env=%s", env)
	}
	if ct := gjson.Get(env, "_txc.web.res.headers.content-type.0").String(); ct != "image/x-icon" {
		t.Fatalf("content-type=%q", ct)
	}
}

// Missing top-level path (no owning dir) passes through unchanged.
func TestStaticResultBodyMissIsPassthrough(t *testing.T) {
	ix := static.NewIndex(t.TempDir(), zap.NewNop())
	if env := staticResultBody(context.Background(), ix, nil, nil, reqIn(t, "/robots.txt", "", "")); env != "{}" {
		t.Fatalf("miss must be {}; got %s", env)
	}
}

func TestStaticResultBodyTraversalRejected(t *testing.T) {
	ix := static.NewIndex(t.TempDir(), zap.NewNop())
	if env := staticResultBody(context.Background(), ix, nil, nil, reqIn(t, "/../server.go", "", "")); env != "{}" {
		t.Fatalf("traversal must miss; got %s", env)
	}
}

// A "_"-prefixed path segment is private: indexed (the disk index keeps it
// — safeRel only rejects "."-prefixed) but never served. It falls through
// "{}" (NOT 404) so its existence does not leak.
func TestStaticResultBodyUnderscorePrivate(t *testing.T) {
	ws := t.TempDir()
	mkfile(t, ws, "FILES/_mail/welcome.html", "<p>secret template</p>")
	mkfile(t, ws, "FILES/pub/_inner/x.txt", "nested secret")
	ix := static.NewIndex(ws, zap.NewNop())

	if env := staticResultBody(context.Background(), ix, nil, nil, reqIn(t, "/_mail/welcome.html", "", "")); env != "{}" {
		t.Fatalf("_-prefixed must fall through {}, got %s", env)
	}
	if env := staticResultBody(context.Background(), ix, nil, nil, reqIn(t, "/pub/_inner/x.txt", "", "")); env != "{}" {
		t.Fatalf("nested _-segment must fall through {}, got %s", env)
	}
	// Path normalization (/pub/../_mail/...) resolves before the check.
	if env := staticResultBody(context.Background(), ix, nil, nil, reqIn(t, "/pub/../_mail/welcome.html", "", "")); env != "{}" {
		t.Fatalf("normalized _-segment must fall through {}, got %s", env)
	}
}

// reqInTenant builds a request envelope carrying _txc.route.tenant so the
// serve op resolves the tenant CAS layer.
func reqInTenant(t *testing.T, path, stack, tenant, ifNoneMatch string) []byte {
	t.Helper()
	in := string(reqIn(t, path, stack, ifNoneMatch))
	if tenant != "" {
		in, _ = sjson.Set(in, "_txc.route.tenant", tenant)
	}
	return []byte(in)
}

const tenantSchemaDDL = `
CREATE TABLE tenants (tenant_id TEXT PRIMARY KEY, slug TEXT NOT NULL UNIQUE, name TEXT, created_at TEXT NOT NULL, revoked_at TEXT);
CREATE TABLE stacks (stack_id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, name TEXT NOT NULL, active_version INTEGER, created_at TEXT NOT NULL);
CREATE TABLE stack_files (version_id INTEGER NOT NULL, path TEXT NOT NULL, content TEXT NOT NULL, content_hash TEXT NOT NULL DEFAULT '', PRIMARY KEY (version_id, path));`

// Tenant FILES/ assets serve from the content-addressed store: the index
// holds (path → hash), the bytes come from filecas, the ETag is the hash.
func TestStaticResultBodyTenantCAS(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(tenantSchemaDDL); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO tenants VALUES('tnt_a','acme','acme','t',NULL)`)
	exec(`INSERT INTO stacks VALUES('s_a','tnt_a','web',7,'t')`)
	content := "<h1>Acme</h1>"
	hsum := sha256.Sum256([]byte(content))
	hh := hex.EncodeToString(hsum[:])
	exec(`INSERT INTO stack_files VALUES(7,'FILES/index.html',?,?)`, content, hh)
	// A FILES row whose bytes were never written to the CAS (inconsistency).
	missing := "no bytes in cas"
	mh := sha256.Sum256([]byte(missing))
	exec(`INSERT INTO stack_files VALUES(7,'FILES/orphan.html',?,?)`, missing, hex.EncodeToString(mh[:]))

	fcas, err := filestore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := fcas.Put(ctx, hh, []byte(content)); err != nil { // index.html only
		t.Fatal(err)
	}

	ix := static.NewIndex("", zap.NewNop())
	if err := ix.RebuildTenant(db); err != nil {
		t.Fatal(err)
	}

	env := staticResultBody(ctx, ix, fcas, nil, reqInTenant(t, "/index.html", "web", "acme", ""))
	if gjson.Get(env, "_txc.web.res.status").Int() != 200 || !gjson.Get(env, "_txc.halt").Bool() {
		t.Fatalf("want 200+halt; env=%s", env)
	}
	if body(t, env) != content {
		t.Fatalf("body=%q want %q", body(t, env), content)
	}
	etag := gjson.Get(env, "_txc.web.res.headers.etag.0").String()
	if etag != `"`+hh+`"` {
		t.Fatalf("ETag=%q want quoted content hash", etag)
	}
	if ct := gjson.Get(env, "_txc.web.res.headers.content-type.0").String(); ct != "text/html; charset=utf-8" {
		t.Fatalf("content-type=%q", ct)
	}

	// Conditional GET by the content hash → 304.
	c := staticResultBody(ctx, ix, fcas, nil, reqInTenant(t, "/index.html", "web", "acme", etag))
	if gjson.Get(c, "_txc.web.res.status").Int() != 304 {
		t.Fatalf("want 304; env=%s", c)
	}

	// Unknown tenant must not resolve (isolation).
	if env := staticResultBody(ctx, ix, fcas, nil, reqInTenant(t, "/index.html", "web", "other", "")); env != "{}" {
		t.Fatalf("unknown tenant must miss; got %s", env)
	}
	// Indexed file with bytes absent from the CAS → fall through {} (no 500).
	if env := staticResultBody(ctx, ix, fcas, nil, reqInTenant(t, "/orphan.html", "web", "acme", "")); env != "{}" {
		t.Fatalf("CAS miss must fall through {}; got %s", env)
	}
	// Nil store → tenant entry falls through {} (open-core embedder).
	if env := staticResultBody(ctx, ix, nil, nil, reqInTenant(t, "/index.html", "web", "acme", "")); env != "{}" {
		t.Fatalf("nil fcas must fall through {}; got %s", env)
	}
}
