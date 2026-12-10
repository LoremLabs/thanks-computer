package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"testing"
	"time"

	"github.com/tidwall/gjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/admission"
	"github.com/loremlabs/thanks-computer/chassis/filecas"
	"github.com/loremlabs/thanks-computer/chassis/filecas/filestore"
	"github.com/loremlabs/thanks-computer/chassis/server/static"
)

// denyTenants is an admission provider that refuses the tenants it names.
type denyTenants map[string]admission.Decision

func (d denyTenants) Decide(tenant string) admission.Decision {
	if dec, ok := d[tenant]; ok {
		return dec
	}
	return admission.Decision{Admit: true}
}
func (denyTenants) AllowRate(string) (bool, time.Duration)           { return true, 0 }
func (denyTenants) AcquireConcurrency(string, *admission.Lease) bool { return true }

// countingStore counts reads, so a test can show a refusal read no bytes.
type countingStore struct {
	filecas.Store
	gets int
}

func (c *countingStore) Get(ctx context.Context, hash string) ([]byte, error) {
	c.gets++
	return c.Store.Get(ctx, hash)
}

// staticTenantFixture is one tenant, "acme", with a stack "web" holding
// FILES/index.html and FILES/assets/app.js in the content store.
func staticTenantFixture(t *testing.T) (*static.Index, *countingStore, string) {
	t.Helper()
	ctx := context.Background()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(tenantSchemaDDL); err != nil {
		t.Fatal(err)
	}
	fcas, err := filestore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mustExec := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`INSERT INTO tenants VALUES('tnt_a','acme','acme','t',NULL)`)
	mustExec(`INSERT INTO stacks VALUES('s_a','tnt_a','web',7,'t')`)
	var indexHash string
	for path, content := range map[string]string{
		"FILES/index.html":    "<h1>Acme</h1>",
		"FILES/assets/app.js": "console.log(1)",
	} {
		sum := sha256.Sum256([]byte(content))
		h := hex.EncodeToString(sum[:])
		mustExec(`INSERT INTO stack_files VALUES(7,?,?,?)`, path, content, h)
		if err := fcas.Put(ctx, h, []byte(content)); err != nil {
			t.Fatal(err)
		}
		if path == "FILES/index.html" {
			indexHash = h
		}
	}
	ix := static.NewIndex("", zap.NewNop())
	if err := ix.RebuildTenant(db); err != nil {
		t.Fatal(err)
	}
	return ix, &countingStore{Store: fcas}, `"` + indexHash + `"`
}

// A suspended or out-of-credit tenant's files answer its denial, not 200.
// Static answers before the request is handed to the tenant, so it has to ask.
func TestStaticRefusesADeniedTenant(t *testing.T) {
	ctx := context.Background()
	ix, store, etag := staticTenantFixture(t)
	adm := denyTenants{"acme": {Status: 402, Reason: "credit_exhausted"}}

	for name, in := range map[string][]byte{
		"a file":                         reqInTenant(t, "/index.html", "web", "acme", ""),
		"a file the browser already has": reqInTenant(t, "/index.html", "web", "acme", etag),
		"a missing file in a static dir": reqInTenant(t, "/assets/gone.js", "web", "acme", ""),
		"the embedded favicon":           reqInTenant(t, "/favicon.ico", "web", "acme", ""),
	} {
		env := staticResultBody(ctx, ix, store, adm, in)
		if !gjson.Get(env, "_txc.admission.denied").Bool() {
			t.Errorf("%s: not denied: %s", name, env)
			continue
		}
		if got := gjson.Get(env, "_txc.admission.status").Int(); got != 402 {
			t.Errorf("%s: status %d, want 402", name, got)
		}
		if got := gjson.Get(env, "_txc.admission.reason").String(); got != "credit_exhausted" {
			t.Errorf("%s: reason %q", name, got)
		}
		if got := gjson.Get(env, "_txc.tenant").String(); got != "acme" {
			t.Errorf("%s: the refusal is not attributed to the tenant: %q", name, got)
		}
		if !gjson.Get(env, "_txc.halt").Bool() {
			t.Errorf("%s: a refusal must halt", name)
		}
		// The web head shapes the status from the marker only when the
		// pipeline set none, so a refusal must carry no response of its own.
		if gjson.Get(env, "_txc.web.res").Exists() {
			t.Errorf("%s: a refusal carries a web response: %s", name, env)
		}
	}
	if store.gets != 0 {
		t.Errorf("a refused tenant's bytes were read %d time(s)", store.gets)
	}
}

// What must not change: an admitted tenant, an unrouted request, a node with
// no admission provider, and a request static does not answer.
func TestStaticAdmissionLeavesTheRestAlone(t *testing.T) {
	ctx := context.Background()
	ix, store, _ := staticTenantFixture(t)
	adm := denyTenants{"other": {Status: 403, Reason: "disabled"}}

	if env := staticResultBody(ctx, ix, store, adm, reqInTenant(t, "/index.html", "web", "acme", "")); gjson.Get(env, "_txc.web.res.status").Int() != 200 {
		t.Errorf("an admitted tenant's file: %s", env)
	}
	if env := staticResultBody(ctx, ix, store, nil, reqInTenant(t, "/index.html", "web", "acme", "")); gjson.Get(env, "_txc.web.res.status").Int() != 200 {
		t.Errorf("no admission provider: %s", env)
	}
	// An unrouted request has no tenant to refuse: the embedded layer serves.
	if env := staticResultBody(ctx, ix, store, denyTenants{"": {Status: 402}}, reqIn(t, "/favicon.ico", "", "")); gjson.Get(env, "_txc.web.res.status").Int() != 200 {
		t.Errorf("an unrouted favicon: %s", env)
	}
	// A path static does not answer passes through untouched, denied tenant
	// or not. The handoff at scope 100 refuses it, as it always has.
	deny := denyTenants{"acme": {Status: 402, Reason: "credit_exhausted"}}
	if env := staticResultBody(ctx, ix, store, deny, reqInTenant(t, "/hello", "web", "acme", "")); env != "{}" {
		t.Errorf("a rule's path must pass through: %s", env)
	}
	// Nor does it answer for a POST.
	post := []byte(`{"_txc":{"web":{"req":{"method":"POST","url":{"path":"/index.html"}}},"route":{"stack":"web","tenant":"acme"}}}`)
	if env := staticResultBody(ctx, ix, store, deny, post); env != "{}" {
		t.Errorf("a POST must pass through: %s", env)
	}
}
