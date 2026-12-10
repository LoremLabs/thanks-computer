package admin

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jws"
	"github.com/lestrrat-go/jwx/v2/jwt"

	"github.com/loremlabs/thanks-computer/chassis/auth"
	"github.com/loremlabs/thanks-computer/chassis/auth/registry"
	"github.com/loremlabs/thanks-computer/chassis/config"
)

// platformIssuer is a platform's token issuer on loopback http: it serves a
// discovery document and an Ed25519 key set, as an issuer written as rules
// does, and signs tokens with EdDSA. It counts the requests made to it.
type platformIssuer struct {
	*httptest.Server
	requests atomic.Int32
	minted   atomic.Int32
	priv     jwk.Key
}

func newPlatformIssuer(t *testing.T) *platformIssuer {
	t.Helper()
	pubRaw, privRaw, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := jwk.FromRaw(pubRaw)
	if err != nil {
		t.Fatal(err)
	}
	// alg and kid on the published key: the verifier skips a key without
	// alg, and refuses a token without kid.
	_ = pub.Set(jwk.KeyIDKey, "p1")
	_ = pub.Set(jwk.AlgorithmKey, jwa.EdDSA)
	_ = pub.Set(jwk.KeyUsageKey, "sig")
	set := jwk.NewSet()
	_ = set.AddKey(pub)
	priv, err := jwk.FromRaw(privRaw)
	if err != nil {
		t.Fatal(err)
	}
	_ = priv.Set(jwk.KeyIDKey, "p1")

	p := &platformIssuer{priv: priv}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.requests.Add(1)
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": p.URL, "jwks_uri": p.URL + "/jwks"})
		case "/jwks":
			_ = json.NewEncoder(w).Encode(set)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(p.Close)
	return p
}

// sign makes a token for sub that lives a minute and has an id of its own;
// edit adjusts the claims before signing.
func (p *platformIssuer) sign(t *testing.T, sub string, edit func(jwt.Token)) string {
	t.Helper()
	now := time.Now()
	tok := jwt.New()
	_ = tok.Set(jwt.IssuerKey, p.URL)
	_ = tok.Set(jwt.SubjectKey, sub)
	_ = tok.Set(jwt.AudienceKey, []string{testOAuthAud})
	_ = tok.Set(jwt.IssuedAtKey, now)
	_ = tok.Set(jwt.ExpirationKey, now.Add(time.Minute))
	_ = tok.Set(jwt.JwtIDKey, fmt.Sprintf("t-%d", p.minted.Add(1)))
	if edit != nil {
		edit(tok)
	}
	hdr := jws.NewHeaders()
	_ = hdr.Set(jws.KeyIDKey, "p1")
	b, err := jwt.Sign(tok, jwt.WithKey(jwa.EdDSA, p.priv, jws.WithProtectedHeaders(hdr)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// list adds p to c's issuers, with the settings edit leaves on it.
func (p *platformIssuer) list(t *testing.T, c *Controller, edit func(*registry.Issuer)) {
	t.Helper()
	is := registry.Issuer{
		Issuer: p.URL, Audience: testOAuthAud, SlugPrefix: "pf-",
		TenantQuota: 10, MaxTokenSeconds: 300, Enabled: true,
	}
	if edit != nil {
		edit(&is)
	}
	if err := c.registry.CreateIssuer(context.Background(), is); err != nil {
		t.Fatalf("list issuer: %v", err)
	}
}

func superAdmin() *auth.Context {
	return &auth.Context{Source: "signed", ActorID: "actor_op", SuperAdmin: true}
}

func issuerCall(c *Controller, ac *auth.Context, method, path string, body any) (int, map[string]any) {
	var rd bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&rd).Encode(body)
	}
	req := httptest.NewRequest(method, path, &rd)
	if ac != nil {
		req = req.WithContext(auth.WithContext(req.Context(), ac))
	}
	w := httptest.NewRecorder()
	switch {
	case method == http.MethodGet:
		c.handleListIssuers(w, req)
	case path == "/v1/issuers/set":
		c.handleSetIssuer(w, req)
	default:
		c.handleCreateIssuer(w, req)
	}
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// TestIssuerEndpointsNeedSuperAdmin — naming an issuer names a URL the
// chassis fetches keys from, so a tenant's owner cannot.
func TestIssuerEndpointsNeedSuperAdmin(t *testing.T) {
	c := newTestController(t, config.Config{})
	owner := &auth.Context{Source: "signed", ActorID: "actor_o", TenantSlug: "acme", TenantID: "tnt_acme", Capabilities: auth.TenantOwnerCaps()}
	body := map[string]any{"issuer": "https://p.example", "audience": "a", "slug_prefix": "p-"}
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/issuers"},
		{http.MethodPost, "/v1/issuers"},
		{http.MethodPost, "/v1/issuers/set"},
	} {
		if code, _ := issuerCall(c, owner, tc.method, tc.path, body); code != http.StatusForbidden {
			t.Errorf("%s %s as a tenant owner = %d, want 403", tc.method, tc.path, code)
		}
	}
	if n, _ := c.registry.CountEnabledIssuers(context.Background()); n != 0 {
		t.Fatalf("a refused write left %d issuers", n)
	}
}

func TestIssuerAddListSet(t *testing.T) {
	e := newOAuthTestEnv(t) // the people issuer is set
	c, op := e.c, superAdmin()

	code, body := issuerCall(c, op, http.MethodPost, "/v1/issuers", map[string]any{
		"issuer": "https://p.example/", "audience": "thanks-computer", "slug_prefix": "P-", "tenant_quota": 5,
	})
	if code != http.StatusCreated {
		t.Fatalf("add = %d body=%v", code, body)
	}
	// Normalized, and the defaults a platform should get.
	if body["issuer"] != "https://p.example" || body["slug_prefix"] != "p-" ||
		body["max_token_seconds"] != float64(300) || body["require_key_claim"] != true || body["enabled"] != true {
		t.Fatalf("added = %v", body)
	}
	if code, _ := issuerCall(c, op, http.MethodPost, "/v1/issuers", map[string]any{
		"issuer": "https://p.example", "audience": "x", "slug_prefix": "p-",
	}); code != http.StatusConflict {
		t.Fatalf("second add = %d, want 409", code)
	}

	// A partial set keeps what it does not name.
	code, body = issuerCall(c, op, http.MethodPost, "/v1/issuers/set", map[string]any{
		"issuer": "https://p.example", "enabled": false,
	})
	if code != http.StatusOK || body["enabled"] != false || body["tenant_quota"] != float64(5) || body["audience"] != "thanks-computer" {
		t.Fatalf("set = %d body=%v", code, body)
	}
	if code, _ := issuerCall(c, op, http.MethodPost, "/v1/issuers/set", map[string]any{
		"issuer": "https://nobody.example", "enabled": false,
	}); code != http.StatusNotFound {
		t.Fatalf("set of a missing issuer = %d, want 404", code)
	}

	code, body = issuerCall(c, op, http.MethodGet, "/v1/issuers", nil)
	list, _ := body["issuers"].([]any)
	if code != http.StatusOK || len(list) != 2 {
		t.Fatalf("list = %d body=%v", code, body)
	}
	first, _ := list[0].(map[string]any)
	second, _ := list[1].(map[string]any)
	if first["source"] != "settings" || first["issuer"] != testOAuthIssuer {
		t.Errorf("the people issuer should lead, marked as settings: %v", first)
	}
	if second["source"] != "table" || second["issuer"] != "https://p.example" {
		t.Errorf("the platform issuer: %v", second)
	}
}

func TestIssuerAddRefusals(t *testing.T) {
	e := newOAuthTestEnv(t)
	c, op := e.c, superAdmin()
	ok := func() map[string]any {
		return map[string]any{"issuer": "https://p.example", "audience": "a", "slug_prefix": "p-"}
	}
	for name, tc := range map[string]struct {
		edit func(map[string]any)
		code int
		err  string
	}{
		"plain http":           {func(m map[string]any) { m["issuer"] = "http://p.example" }, 400, "issuer_invalid"},
		"with a query":         {func(m map[string]any) { m["issuer"] = "https://p.example/?a=1" }, 400, "issuer_invalid"},
		"the people issuer":    {func(m map[string]any) { m["issuer"] = testOAuthIssuer }, 409, "issuer_is_settings"},
		"no audience":          {func(m map[string]any) { m["audience"] = " " }, 400, "audience_required"},
		"no prefix":            {func(m map[string]any) { delete(m, "slug_prefix") }, 400, "slug_prefix_invalid"},
		"a one-letter prefix":  {func(m map[string]any) { m["slug_prefix"] = "p" }, 400, "slug_prefix_invalid"},
		"an underscore prefix": {func(m map[string]any) { m["slug_prefix"] = "_p-" }, 400, "slug_prefix_invalid"},
		"keys over http":       {func(m map[string]any) { m["jwks_uri"] = "http://p.example/jwks" }, 400, "jwks_uri_invalid"},
		"a negative quota":     {func(m map[string]any) { m["tenant_quota"] = -1 }, 400, "tenant_quota_invalid"},
		"a day-long token":     {func(m map[string]any) { m["max_token_seconds"] = 86400 }, 400, "max_token_seconds_invalid"},
		"an unknown field":     {func(m map[string]any) { m["kind"] = "people" }, 400, "invalid JSON body"},
	} {
		m := ok()
		tc.edit(m)
		code, body := issuerCall(c, op, http.MethodPost, "/v1/issuers", m)
		if code != tc.code || body["error"] != tc.err {
			t.Errorf("%s: %d %v, want %d %s", name, code, body, tc.code, tc.err)
		}
	}
	if n, _ := c.registry.CountEnabledIssuers(context.Background()); n != 0 {
		t.Fatalf("refused adds left %d issuers", n)
	}
}

// TestEnrollEnabledByARowAlone — a chassis with no --cloud-oauth-issuer
// answers 404 until an operator lists a platform issuer, then enrolls that
// issuer's subjects.
func TestEnrollEnabledByARowAlone(t *testing.T) {
	c := newTestController(t, config.Config{CloudChassisURL: "https://chassis.test"})
	e := &oauthTestEnv{c: c}
	p := newPlatformIssuer(t)
	req := oauthEnrollRequest{IDToken: p.sign(t, "app-1", nil), PublicKey: newEd25519B64(t), TenantSlug: "pf-one"}

	if code, _ := e.enroll(t, req); code != http.StatusNotFound {
		t.Fatalf("with no issuer trusted: %d, want 404", code)
	}
	if n := p.requests.Load(); n != 0 {
		t.Fatalf("an unlisted issuer got %d requests", n)
	}

	p.list(t, c, func(is *registry.Issuer) { is.RequireKeyClaim = false })
	req.IDToken = p.sign(t, "app-1", nil)
	code, body := e.enroll(t, req)
	if code != http.StatusOK || body["tenant_slug"] != "pf-one" {
		t.Fatalf("enroll through a row: %d %v", code, body)
	}
	if tid, err := c.registry.LookupOIDCSubject(context.Background(), p.URL, "app-1"); err != nil || tid == "" {
		t.Fatalf("the subject is mapped under the platform's issuer: %q %v", tid, err)
	}
}

// TestIssuersKeepTheirSubjectsApart — the same subject under two issuers is
// two identities and two tenants, and neither reaches the other's.
func TestIssuersKeepTheirSubjectsApart(t *testing.T) {
	e := newOAuthTestEnv(t)
	p := newPlatformIssuer(t)
	p.list(t, e.c, func(is *registry.Issuer) { is.RequireKeyClaim = false })
	before := tenantCount(t, e.c) // the scaffold seeds one of its own

	code, person := e.enroll(t, oauthEnrollRequest{IDToken: e.token(t, "same-sub"), PublicKey: newEd25519B64(t), TenantSlug: "acme"})
	if code != http.StatusOK {
		t.Fatalf("person: %d %v", code, person)
	}
	code, app := e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "same-sub", nil), PublicKey: newEd25519B64(t), TenantSlug: "pf-acme"})
	if code != http.StatusOK {
		t.Fatalf("platform: %d %v", code, app)
	}
	if person["tenant_slug"] != "acme" || app["tenant_slug"] != "pf-acme" {
		t.Fatalf("slugs: %v / %v", person["tenant_slug"], app["tenant_slug"])
	}
	if n := tenantCount(t, e.c) - before; n != 2 {
		t.Fatalf("new tenants = %d, want 2", n)
	}
	// A second key for the platform's subject joins the platform's tenant.
	code, again := e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "same-sub", nil), PublicKey: newEd25519B64(t)})
	if code != http.StatusOK || again["tenant_slug"] != "pf-acme" {
		t.Fatalf("returning platform subject: %d %v", code, again)
	}
}

func TestEnrollRefusesUnlistedAndDisabledIssuers(t *testing.T) {
	e := newOAuthTestEnv(t)
	stranger, off := newPlatformIssuer(t), newPlatformIssuer(t)
	off.list(t, e.c, func(is *registry.Issuer) { is.Enabled = false })
	before := tenantCount(t, e.c)

	for name, p := range map[string]*platformIssuer{"unlisted": stranger, "disabled": off} {
		code, body := e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "app-1", nil), PublicKey: newEd25519B64(t), TenantSlug: "pf-x"})
		if code != http.StatusUnauthorized || body["error"] != "invalid_token" {
			t.Errorf("%s issuer: %d %v, want 401 invalid_token", name, code, body)
		}
		if n := p.requests.Load(); n != 0 {
			t.Errorf("%s issuer got %d requests", name, n)
		}
	}
	if n := tenantCount(t, e.c) - before; n != 0 {
		t.Fatalf("refused enrolls made %d tenants", n)
	}
}

// TestEnrollRequiresExp — a token with no expiry used to pass. It is refused
// now, for the people issuer and for a platform alike.
func TestEnrollRequiresExp(t *testing.T) {
	e := newOAuthTestEnv(t)
	p := newPlatformIssuer(t)
	p.list(t, e.c, func(is *registry.Issuer) { is.RequireKeyClaim = false })

	noExp, err := jwt.NewBuilder().Issuer(testOAuthIssuer).Subject("s").Audience([]string{testOAuthAud}).Build()
	if err != nil {
		t.Fatal(err)
	}
	signed, err := jwt.Sign(noExp, jwt.WithKey(jwa.RS256, e.signKey))
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{
		"people":   string(signed),
		"platform": p.sign(t, "app-1", func(tok jwt.Token) { _ = tok.Remove(jwt.ExpirationKey) }),
	} {
		code, body := e.enroll(t, oauthEnrollRequest{IDToken: raw, PublicKey: newEd25519B64(t), TenantSlug: "pf-x"})
		if code != http.StatusUnauthorized {
			t.Errorf("%s token with no exp: %d %v, want 401", name, code, body)
		}
	}
}

// TestReauthIsForPeople — signing back in clears a marker an admin-UI
// sign-out set. A platform's token is not a login.
func TestReauthIsForPeople(t *testing.T) {
	e := newOAuthTestEnv(t)
	p := newPlatformIssuer(t)
	p.list(t, e.c, func(is *registry.Issuer) { is.RequireKeyClaim = false })

	pub := newEd25519B64(t)
	code, body := e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "app-1", nil), PublicKey: pub, TenantSlug: "pf-one"})
	if code != http.StatusOK {
		t.Fatalf("enroll: %d %v", code, body)
	}
	actorID, _ := body["actor_id"].(string)
	e.signOut(t, actorID)

	code, body = e.reauth(t, oauthReauthRequest{IDToken: p.sign(t, "app-1", nil), PublicKey: pub})
	if code != http.StatusUnauthorized || body["error"] != "invalid_token" {
		t.Fatalf("reauth with a platform token: %d %v, want 401 invalid_token", code, body)
	}
}
