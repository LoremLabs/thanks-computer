package admin

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwt"

	"github.com/loremlabs/thanks-computer/chassis/auth/registry"
	"github.com/loremlabs/thanks-computer/chassis/oidc"
)

// machine is a machine's key: the public half as enroll takes it, and the
// thumbprint a platform puts in the token.
type machine struct{ pub, jkt string }

func newMachine(t *testing.T) machine {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	jkt, err := oidc.KeyThumbprint(pub)
	if err != nil {
		t.Fatal(err)
	}
	return machine{pub: base64.StdEncoding.EncodeToString(pub), jkt: jkt}
}

// forKey names m as the key a token enrolls.
func forKey(m machine) func(jwt.Token) {
	return func(tok jwt.Token) { _ = tok.Set("cnf", map[string]any{"jkt": m.jkt}) }
}

func both(edits ...func(jwt.Token)) func(jwt.Token) {
	return func(tok jwt.Token) {
		for _, e := range edits {
			e(tok)
		}
	}
}

// platformEnv is a chassis that trusts one platform issuer as an operator
// would add it: key claim required, five-minute tokens, a quota of 2.
func platformEnv(t *testing.T, edit func(*registry.Issuer)) (*oauthTestEnv, *platformIssuer) {
	t.Helper()
	e := newOAuthTestEnv(t)
	p := newPlatformIssuer(t)
	p.list(t, e.c, func(is *registry.Issuer) {
		is.RequireKeyClaim, is.TenantQuota = true, 2
		if edit != nil {
			edit(is)
		}
	})
	return e, p
}

func refusal(body map[string]any) string {
	if r := detailStr(body, "reason"); r != "" {
		return r
	}
	s, _ := body["error"].(string)
	return s
}

// TestPlatformEnrollHappyPath — a token that names its key creates a
// prefixed tenant, and the key is its owner.
func TestPlatformEnrollHappyPath(t *testing.T) {
	e, p := platformEnv(t, nil)
	m := newMachine(t)
	code, body := e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "app-1", forKey(m)), PublicKey: m.pub, TenantSlug: "pf-bakery"})
	if code != http.StatusOK || body["tenant_slug"] != "pf-bakery" {
		t.Fatalf("enroll: %d %v", code, body)
	}
	if caps, _ := body["capabilities"].([]any); len(caps) != 9 {
		t.Errorf("capabilities = %v, want the owner's nine", body["capabilities"])
	}
}

// TestPlatformTokenChecks — each thing a platform's token must say, and the
// reason given when it does not.
func TestPlatformTokenChecks(t *testing.T) {
	e, p := platformEnv(t, nil)
	m, other := newMachine(t), newMachine(t)
	before := tenantCount(t, e.c)

	for name, tc := range map[string]struct {
		edit   func(jwt.Token)
		status int
		reason string
	}{
		"no key claim":      {nil, 401, "no_key_claim"},
		"another key":       {forKey(other), 401, "key_claim_mismatch"},
		"an empty cnf":      {func(tok jwt.Token) { _ = tok.Set("cnf", map[string]any{}) }, 401, "no_key_claim"},
		"no iat":            {both(forKey(m), func(tok jwt.Token) { _ = tok.Remove(jwt.IssuedAtKey) }), 401, "no_iat"},
		"lives ten minutes": {both(forKey(m), func(tok jwt.Token) { _ = tok.Set(jwt.ExpirationKey, time.Now().Add(10*time.Minute)) }), 401, "token_lifetime"},
		"no jti":            {both(forKey(m), func(tok jwt.Token) { _ = tok.Remove(jwt.JwtIDKey) }), 401, "no_jti"},
		"a huge jti":        {both(forKey(m), func(tok jwt.Token) { _ = tok.Set(jwt.JwtIDKey, strings.Repeat("j", 300)) }), 401, "no_jti"},
		"caps not a list":   {both(forKey(m), func(tok jwt.Token) { _ = tok.Set("txco_caps", "opstack:*:read") }), 401, "txco_caps"},
		"caps empty":        {both(forKey(m), func(tok jwt.Token) { _ = tok.Set("txco_caps", []string{}) }), 401, "txco_caps"},
		"an unknown cap":    {both(forKey(m), func(tok jwt.Token) { _ = tok.Set("txco_caps", []string{"opstack:*:fly"}) }), 401, "txco_caps"},
		"more than an owner": {both(forKey(m), func(tok jwt.Token) { _ = tok.Set("txco_caps", []string{"opstack:*:read", "dns:*:write"}) }),
			403, "capability_exceeds_granter"},
		"the admin's all": {both(forKey(m), func(tok jwt.Token) { _ = tok.Set("txco_caps", []string{"admin:all"}) }), 403, "capability_exceeds_granter"},
		"a numeric label": {both(forKey(m), func(tok jwt.Token) { _ = tok.Set("txco_label", 7) }), 401, "txco_label"},
	} {
		code, body := e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "app-1", tc.edit), PublicKey: m.pub, TenantSlug: "pf-x"})
		if code != tc.status || refusal(body) != tc.reason {
			t.Errorf("%s: %d %v, want %d %s", name, code, body, tc.status, tc.reason)
		}
	}
	if n := tenantCount(t, e.c) - before; n != 0 {
		t.Fatalf("refused tokens made %d tenants", n)
	}
	if n, _ := e.c.registry.CountIssuerSubjects(context.Background(), p.URL); n != 0 {
		t.Fatalf("refused tokens mapped %d subjects", n)
	}
}

// TestPlatformTokenWorksOnce — a copy of a token that already enrolled a key
// is refused, even with the right key; a refusal the caller can fix does not
// burn the token.
func TestPlatformTokenWorksOnce(t *testing.T) {
	e, p := platformEnv(t, nil)
	m := newMachine(t)

	// A slug without the prefix is refused, and the same token still works.
	tok := p.sign(t, "app-1", forKey(m))
	if code, body := e.enroll(t, oauthEnrollRequest{IDToken: tok, PublicKey: m.pub, TenantSlug: "bakery"}); code != http.StatusConflict {
		t.Fatalf("unprefixed slug: %d %v", code, body)
	}
	if code, body := e.enroll(t, oauthEnrollRequest{IDToken: tok, PublicKey: m.pub, TenantSlug: "pf-bakery"}); code != http.StatusOK {
		t.Fatalf("the same token after a fixable refusal: %d %v", code, body)
	}
	// Now it is spent.
	code, body := e.enroll(t, oauthEnrollRequest{IDToken: tok, PublicKey: m.pub})
	if code != http.StatusUnauthorized || refusal(body) != "token_used" {
		t.Fatalf("replay: %d %v, want 401 token_used", code, body)
	}
	// A fresh token for the same key and subject is fine: same tenant.
	code, body = e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "app-1", forKey(m)), PublicKey: m.pub})
	if code != http.StatusOK || body["tenant_slug"] != "pf-bakery" {
		t.Fatalf("fresh token: %d %v", code, body)
	}
}

// TestPlatformSlugPrefix — every tenant a platform creates carries its
// prefix, and the suggestion it is offered does too.
func TestPlatformSlugPrefix(t *testing.T) {
	e, p := platformEnv(t, nil)
	m := newMachine(t)
	for _, slug := range []string{"bakery", "pf", "pf-", "xpf-bakery"} {
		code, body := e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "app-1", forKey(m)), PublicKey: m.pub, TenantSlug: slug})
		if code != http.StatusConflict || body["error"] != "tenant_slug_invalid" {
			t.Errorf("slug %q: %d %v, want 409 tenant_slug_invalid", slug, code, body)
		}
		if s := detailStr(body, "suggested_tenant_slug"); !strings.HasPrefix(s, "pf-") || len(s) <= 3 {
			t.Errorf("slug %q: suggestion %q does not carry the prefix", slug, s)
		}
	}
	// With no slug, the suggestion is the prefix and a hint from the subject.
	code, body := e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "app:bakery", forKey(m)), PublicKey: m.pub})
	if code != http.StatusConflict || body["error"] != "tenant_slug_required" || detailStr(body, "suggested_tenant_slug") != "pf-bakery" {
		t.Fatalf("no slug: %d %v, want a pf-bakery suggestion", code, body)
	}
	// Following the suggestion works.
	code, body = e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "app:bakery", forKey(m)), PublicKey: m.pub, TenantSlug: "pf-bakery"})
	if code != http.StatusOK {
		t.Fatalf("the suggested slug: %d %v", code, body)
	}
	// A person is not held to any prefix.
	code, body = e.enroll(t, oauthEnrollRequest{IDToken: e.token(t, "email:ann@example.com"), PublicKey: newEd25519B64(t), TenantSlug: "ann"})
	if code != http.StatusOK {
		t.Fatalf("a person's slug: %d %v", code, body)
	}
}

// TestPlatformQuota — an issuer creates as many tenants as its operator
// allowed. A subject that already has one still enrolls keys.
func TestPlatformQuota(t *testing.T) {
	e, p := platformEnv(t, nil)
	first := newMachine(t)
	for i, sub := range []string{"app-1", "app-2"} {
		m := first
		if i > 0 {
			m = newMachine(t)
		}
		code, body := e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, sub, forKey(m)), PublicKey: m.pub, TenantSlug: "pf-" + sub})
		if code != http.StatusOK {
			t.Fatalf("%s: %d %v", sub, code, body)
		}
	}
	m3 := newMachine(t)
	tok := p.sign(t, "app-3", forKey(m3))
	code, body := e.enroll(t, oauthEnrollRequest{IDToken: tok, PublicKey: m3.pub, TenantSlug: "pf-app-3"})
	if code != http.StatusForbidden || body["error"] != "issuer_quota_exhausted" {
		t.Fatalf("third subject: %d %v, want 403 issuer_quota_exhausted", code, body)
	}

	// A second machine for an existing subject is not a new tenant.
	m2 := newMachine(t)
	code, body = e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "app-1", forKey(m2)), PublicKey: m2.pub})
	if code != http.StatusOK || body["tenant_slug"] != "pf-app-1" {
		t.Fatalf("second machine at the quota: %d %v", code, body)
	}

	// The refusal did not burn the token: once the operator raises the
	// quota, the same token creates the tenant.
	is, _ := e.c.registry.GetIssuer(context.Background(), p.URL)
	is.TenantQuota = 3
	if err := e.c.registry.UpdateIssuer(context.Background(), *is); err != nil {
		t.Fatal(err)
	}
	if code, body := e.enroll(t, oauthEnrollRequest{IDToken: tok, PublicKey: m3.pub, TenantSlug: "pf-app-3"}); code != http.StatusOK {
		t.Fatalf("after the quota was raised: %d %v", code, body)
	}
}

func TestPlatformQuotaZeroCreatesNothing(t *testing.T) {
	e, p := platformEnv(t, func(is *registry.Issuer) { is.TenantQuota = 0 })
	m := newMachine(t)
	code, body := e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "app-1", forKey(m)), PublicKey: m.pub, TenantSlug: "pf-one"})
	if code != http.StatusForbidden || body["error"] != "issuer_quota_exhausted" {
		t.Fatalf("a new issuer's default quota: %d %v, want 403 issuer_quota_exhausted", code, body)
	}
}

// TestPlatformCapsAndLabel — a token can enroll a key that holds less than
// an owner, and name it.
func TestPlatformCapsAndLabel(t *testing.T) {
	e, p := platformEnv(t, nil)
	ctx := context.Background()

	owner := newMachine(t)
	code, body := e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "app-1", forKey(owner)), PublicKey: owner.pub, TenantSlug: "pf-one"})
	if code != http.StatusOK {
		t.Fatalf("owner: %d %v", code, body)
	}

	// A second key that can stage and read, and not activate. It names
	// capabilities from the families the whitelist used to lack.
	reader := newMachine(t)
	narrow := both(forKey(reader), func(tok jwt.Token) {
		_ = tok.Set("txco_caps", []string{"opstack:read", "opstack:*:update", "kv:*:read", "stack:*:read", "inspect:*:read"})
		_ = tok.Set("txco_label", "  ci\x00 runner\n ")
	})
	code, body = e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "app-1", narrow), PublicKey: reader.pub, Label: "from the request"})
	if code != http.StatusOK {
		t.Fatalf("narrow key: %d %v", code, body)
	}
	got, _ := body["capabilities"].([]any)
	if len(got) != 5 {
		t.Fatalf("capabilities = %v, want the five named", got)
	}
	for _, c := range got {
		if c == "opstack:*:activate" || c == "opstack:*:*" {
			t.Fatalf("the narrow key can activate: %v", got)
		}
	}
	actorID, _ := body["actor_id"].(string)
	tenantID, err := e.c.registry.LookupOIDCSubject(ctx, p.URL, "app-1")
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.c.registry.LoadMembership(ctx, actorID, tenantID)
	if err != nil || len(m.Capabilities) != 5 {
		t.Fatalf("stored membership = %+v err=%v", m, err)
	}
	var label string
	if err := e.c.pu.AuthDB.QueryRowContext(ctx, `SELECT label FROM actors WHERE actor_id = ?`, actorID).Scan(&label); err != nil || label != "ci runner" {
		t.Fatalf("label = %q err=%v, want the token's, cleaned", label, err)
	}
}

// TestPlatformKeyClaimOptional — an issuer whose operator turned the key
// claim off enrolls without one, and a token that names a key anyway must
// still name the right one.
func TestPlatformKeyClaimOptional(t *testing.T) {
	e, p := platformEnv(t, func(is *registry.Issuer) { is.RequireKeyClaim = false })
	m, other := newMachine(t), newMachine(t)
	code, body := e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "app-1", forKey(other)), PublicKey: m.pub, TenantSlug: "pf-one"})
	if code != http.StatusUnauthorized || refusal(body) != "key_claim_mismatch" {
		t.Fatalf("wrong key named: %d %v", code, body)
	}
	if code, body := e.enroll(t, oauthEnrollRequest{IDToken: p.sign(t, "app-1", nil), PublicKey: m.pub, TenantSlug: "pf-one"}); code != http.StatusOK {
		t.Fatalf("no key named: %d %v", code, body)
	}
}

// TestPeopleTokensAreNotHeldToPlatformChecks — a person's id_token has no
// jti, no cnf and an hour's life, and enrolls as it always has.
func TestPeopleTokensAreNotHeldToPlatformChecks(t *testing.T) {
	e, _ := platformEnv(t, nil)
	code, body := e.enroll(t, oauthEnrollRequest{IDToken: e.token(t, "github:ann"), PublicKey: newEd25519B64(t), TenantSlug: "ann"})
	if code != http.StatusOK {
		t.Fatalf("a person: %d %v", code, body)
	}
	// And the same token again, as a second machine would send it.
	code, body = e.enroll(t, oauthEnrollRequest{IDToken: e.token(t, "github:ann"), PublicKey: newEd25519B64(t)})
	if code != http.StatusOK || body["tenant_slug"] != "ann" {
		t.Fatalf("a person's second machine: %d %v", code, body)
	}
}
