package registry

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Issuer is one platform issuer: a token issuer, beyond the one the
// --cloud-oauth-issuer setting names, whose id_tokens enroll keys. Mirrors
// the oauth_issuers row. The issuer for people is never one of these.
type Issuer struct {
	// Issuer is the exact `iss` a token carries, with no trailing slash.
	Issuer string
	// Audience is the `aud` its tokens must name.
	Audience string
	// JWKSURI is where its keys are; empty means the discovery document
	// says.
	JWKSURI string
	// SlugPrefix starts the slug of every tenant it creates.
	SlugPrefix string
	// TenantQuota is the most tenants it may create. Zero is none.
	TenantQuota int
	// MaxTokenSeconds is the longest exp - iat accepted.
	MaxTokenSeconds int
	// RequireKeyClaim refuses a token that does not name the key being
	// enrolled.
	RequireKeyClaim bool
	Enabled         bool
	CreatedAt       time.Time
}

// ErrIssuerExists is returned by CreateIssuer for an issuer already listed.
var ErrIssuerExists = errors.New("issuer already exists")

// ErrTokenUsed is returned by UseTokenID for a token id spent before.
var ErrTokenUsed = errors.New("token already used")

const issuerCols = `issuer, audience, jwks_uri, slug_prefix, tenant_quota, max_token_seconds, require_key_claim, enabled, created_at`

func scanIssuer(scan func(...any) error) (*Issuer, error) {
	var (
		is               Issuer
		requireKey, enab int
		created          string
	)
	if err := scan(&is.Issuer, &is.Audience, &is.JWKSURI, &is.SlugPrefix,
		&is.TenantQuota, &is.MaxTokenSeconds, &requireKey, &enab, &created); err != nil {
		return nil, err
	}
	is.RequireKeyClaim, is.Enabled = requireKey != 0, enab != 0
	is.CreatedAt, _ = time.Parse(time.RFC3339, created)
	return &is, nil
}

// GetIssuer returns one platform issuer, enabled or not. ErrNotFound when
// there is no such row.
func (r *Registry) GetIssuer(ctx context.Context, issuer string) (*Issuer, error) {
	row := r.qr(ctx, r.DB, `SELECT `+issuerCols+` FROM oauth_issuers WHERE issuer = ?`, issuer)
	is, err := scanIssuer(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return is, err
}

// ListIssuers returns every platform issuer, in issuer order.
func (r *Registry) ListIssuers(ctx context.Context) ([]Issuer, error) {
	rows, err := r.qy(ctx, r.DB, `SELECT `+issuerCols+` FROM oauth_issuers ORDER BY issuer`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Issuer
	for rows.Next() {
		is, err := scanIssuer(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *is)
	}
	return out, rows.Err()
}

// CountEnabledIssuers reports how many platform issuers are enabled.
func (r *Registry) CountEnabledIssuers(ctx context.Context) (int, error) {
	var n int
	err := r.qr(ctx, r.DB, `SELECT COUNT(*) FROM oauth_issuers WHERE enabled = 1`).Scan(&n)
	return n, err
}

// CreateIssuer adds a platform issuer. ErrIssuerExists when the issuer is
// already listed. A pre-check covers the common case across dialects, and
// the unique-violation check catches the race, as CreateOIDCSubject does.
func (r *Registry) CreateIssuer(ctx context.Context, is Issuer) error {
	if _, err := r.GetIssuer(ctx, is.Issuer); err == nil {
		return ErrIssuerExists
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	created := is.CreatedAt
	if created.IsZero() {
		created = time.Now()
	}
	_, err := r.ex(ctx, r.DB,
		`INSERT INTO oauth_issuers (`+issuerCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		is.Issuer, is.Audience, is.JWKSURI, is.SlugPrefix, is.TenantQuota,
		is.MaxTokenSeconds, b2i(is.RequireKeyClaim), b2i(is.Enabled),
		created.UTC().Format(time.RFC3339))
	if err != nil && isUniqueOIDCViolation(err) {
		return ErrIssuerExists
	}
	return err
}

// UpdateIssuer writes every setting of an existing platform issuer but its
// name and creation time. ErrNotFound when there is no such row.
func (r *Registry) UpdateIssuer(ctx context.Context, is Issuer) error {
	res, err := r.ex(ctx, r.DB,
		`UPDATE oauth_issuers
		    SET audience = ?, jwks_uri = ?, slug_prefix = ?, tenant_quota = ?,
		        max_token_seconds = ?, require_key_claim = ?, enabled = ?
		  WHERE issuer = ?`,
		is.Audience, is.JWKSURI, is.SlugPrefix, is.TenantQuota,
		is.MaxTokenSeconds, b2i(is.RequireKeyClaim), b2i(is.Enabled), is.Issuer)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// CountIssuerSubjects reports how many subjects of issuer have a tenant,
// which is how many tenants the issuer has created.
func (r *Registry) CountIssuerSubjects(ctx context.Context, issuer string) (int, error) {
	var n int
	err := r.qr(ctx, r.DB, `SELECT COUNT(*) FROM oidc_subjects WHERE issuer = ?`, issuer).Scan(&n)
	return n, err
}

// UseTokenID records that the token (issuer, jti) has been spent, until
// expires. ErrTokenUsed when it was spent before: the row is the proof, so
// the insert is the check and two callers cannot both win it.
func (r *Registry) UseTokenID(ctx context.Context, issuer, jti string, expires time.Time) error {
	_, err := r.ex(ctx, r.DB,
		`INSERT INTO oauth_token_uses (issuer, jti, expires_at) VALUES (?, ?, ?)`,
		issuer, jti, expires.UTC().Format(time.RFC3339))
	if err != nil && isUniqueOIDCViolation(err) {
		return ErrTokenUsed
	}
	return err
}

// SweepTokenIDs deletes spent token ids whose tokens have expired by now.
// An expired token is refused on its exp, so its row guards nothing.
// expires_at is RFC 3339 in UTC, which sorts as text.
func (r *Registry) SweepTokenIDs(ctx context.Context, now time.Time) (int64, error) {
	res, err := r.ex(ctx, r.DB, `DELETE FROM oauth_token_uses WHERE expires_at < ?`,
		now.UTC().Format(time.RFC3339))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}
