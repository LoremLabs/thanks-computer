package registry

import (
	"context"
	"errors"
	"testing"
	"time"
)

func newIssuerRegistry(t *testing.T) *Registry {
	t.Helper()
	db := newOIDCDB(t)
	if _, err := db.Exec(`
	CREATE TABLE oauth_issuers (
		issuer            TEXT PRIMARY KEY,
		audience          TEXT NOT NULL,
		jwks_uri          TEXT NOT NULL DEFAULT '',
		slug_prefix       TEXT NOT NULL,
		tenant_quota      INTEGER NOT NULL DEFAULT 0,
		max_token_seconds INTEGER NOT NULL DEFAULT 300,
		require_key_claim INTEGER NOT NULL DEFAULT 1,
		enabled           INTEGER NOT NULL DEFAULT 1,
		created_at        TEXT NOT NULL
	);
	CREATE TABLE oauth_token_uses (
		issuer     TEXT NOT NULL,
		jti        TEXT NOT NULL,
		expires_at TEXT NOT NULL,
		PRIMARY KEY (issuer, jti)
	);`); err != nil {
		t.Fatalf("schema: %v", err)
	}
	return New(db, nil)
}

func TestIssuerRoundTrip(t *testing.T) {
	r := newIssuerRegistry(t)
	ctx := context.Background()

	if _, err := r.GetIssuer(ctx, "https://p.example"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown issuer: got %v, want ErrNotFound", err)
	}
	in := Issuer{
		Issuer: "https://p.example", Audience: "thanks-computer", SlugPrefix: "p-",
		TenantQuota: 3, MaxTokenSeconds: 300, RequireKeyClaim: true, Enabled: true,
	}
	if err := r.CreateIssuer(ctx, in); err != nil {
		t.Fatalf("CreateIssuer: %v", err)
	}
	if err := r.CreateIssuer(ctx, in); !errors.Is(err, ErrIssuerExists) {
		t.Fatalf("second create: got %v, want ErrIssuerExists", err)
	}
	got, err := r.GetIssuer(ctx, in.Issuer)
	if err != nil {
		t.Fatalf("GetIssuer: %v", err)
	}
	if got.Audience != in.Audience || got.SlugPrefix != "p-" || got.TenantQuota != 3 ||
		got.MaxTokenSeconds != 300 || !got.RequireKeyClaim || !got.Enabled || got.CreatedAt.IsZero() {
		t.Fatalf("round trip = %+v", got)
	}
	if n, _ := r.CountEnabledIssuers(ctx); n != 1 {
		t.Fatalf("enabled = %d, want 1", n)
	}

	got.Enabled, got.TenantQuota, got.RequireKeyClaim = false, 9, false
	if err := r.UpdateIssuer(ctx, *got); err != nil {
		t.Fatalf("UpdateIssuer: %v", err)
	}
	again, _ := r.GetIssuer(ctx, in.Issuer)
	if again.Enabled || again.TenantQuota != 9 || again.RequireKeyClaim || !again.CreatedAt.Equal(got.CreatedAt) {
		t.Fatalf("after update = %+v", again)
	}
	if n, _ := r.CountEnabledIssuers(ctx); n != 0 {
		t.Fatalf("enabled after disable = %d, want 0", n)
	}
	if err := r.UpdateIssuer(ctx, Issuer{Issuer: "https://nobody.example"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update of a missing issuer: got %v, want ErrNotFound", err)
	}
	list, err := r.ListIssuers(ctx)
	if err != nil || len(list) != 1 || list[0].Issuer != in.Issuer {
		t.Fatalf("ListIssuers = %+v err=%v", list, err)
	}
}

func TestCountIssuerSubjects(t *testing.T) {
	r := newIssuerRegistry(t)
	ctx := context.Background()
	for _, s := range [][3]string{{"https://a", "s1", "tnt_1"}, {"https://a", "s2", "tnt_2"}, {"https://b", "s1", "tnt_3"}} {
		if err := r.CreateOIDCSubject(ctx, s[0], s[1], s[2]); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := r.CountIssuerSubjects(ctx, "https://a"); err != nil || n != 2 {
		t.Fatalf("a = %d err=%v, want 2", n, err)
	}
	if n, _ := r.CountIssuerSubjects(ctx, "https://c"); n != 0 {
		t.Fatalf("c = %d, want 0", n)
	}
}

func TestTokenIDIsSpentOnce(t *testing.T) {
	r := newIssuerRegistry(t)
	ctx := context.Background()
	now := time.Now()

	if err := r.UseTokenID(ctx, "https://a", "j1", now.Add(time.Minute)); err != nil {
		t.Fatalf("first use: %v", err)
	}
	if err := r.UseTokenID(ctx, "https://a", "j1", now.Add(time.Minute)); !errors.Is(err, ErrTokenUsed) {
		t.Fatalf("second use: got %v, want ErrTokenUsed", err)
	}
	// The same id from another issuer is another token.
	if err := r.UseTokenID(ctx, "https://b", "j1", now.Add(-time.Minute)); err != nil {
		t.Fatalf("other issuer: %v", err)
	}
	// Only the expired one is swept, and the live one still guards.
	if n, err := r.SweepTokenIDs(ctx, now); err != nil || n != 1 {
		t.Fatalf("sweep = %d err=%v, want 1", n, err)
	}
	if err := r.UseTokenID(ctx, "https://a", "j1", now.Add(time.Minute)); !errors.Is(err, ErrTokenUsed) {
		t.Fatalf("after sweep: got %v, want ErrTokenUsed", err)
	}
}
