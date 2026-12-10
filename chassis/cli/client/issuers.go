package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Issuer is one token issuer the chassis trusts for POST /auth/oauth/enroll,
// as GET /v1/issuers lists it. Source is "settings" for the issuer for
// people (named by --cloud-oauth-issuer, not changeable here) and "table"
// for a platform issuer an operator added.
type Issuer struct {
	Issuer          string `json:"issuer"`
	Audience        string `json:"audience"`
	Source          string `json:"source"`
	JWKSURI         string `json:"jwks_uri,omitempty"`
	SlugPrefix      string `json:"slug_prefix,omitempty"`
	TenantQuota     int    `json:"tenant_quota"`
	Tenants         int    `json:"tenants"`
	MaxTokenSeconds int    `json:"max_token_seconds,omitempty"`
	RequireKeyClaim bool   `json:"require_key_claim"`
	Enabled         bool   `json:"enabled"`
	CreatedAt       string `json:"created_at,omitempty"`
}

// IssuerWrite is the body of an add or a set. A nil field is left at its
// default on an add, and unchanged on a set.
type IssuerWrite struct {
	Issuer          string  `json:"issuer"`
	Audience        *string `json:"audience,omitempty"`
	JWKSURI         *string `json:"jwks_uri,omitempty"`
	SlugPrefix      *string `json:"slug_prefix,omitempty"`
	TenantQuota     *int    `json:"tenant_quota,omitempty"`
	MaxTokenSeconds *int    `json:"max_token_seconds,omitempty"`
	RequireKeyClaim *bool   `json:"require_key_claim,omitempty"`
	Enabled         *bool   `json:"enabled,omitempty"`
}

// ListIssuers returns every issuer the chassis trusts. super_admin. Signed.
func (c *Client) ListIssuers(ctx context.Context) ([]Issuer, error) {
	endpoint := strings.TrimRight(c.target.Addr, "/") + "/v1/issuers"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(httpReq, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out struct {
		Issuers []Issuer `json:"issuers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode list issuers: %w", err)
	}
	return out.Issuers, nil
}

// AddIssuer lists a new platform issuer. super_admin. Signed.
func (c *Client) AddIssuer(ctx context.Context, req IssuerWrite) (*Issuer, error) {
	return c.writeIssuer(ctx, "/v1/issuers", http.StatusCreated, req)
}

// SetIssuer changes the settings of a platform issuer that req names.
// super_admin. Signed.
func (c *Client) SetIssuer(ctx context.Context, req IssuerWrite) (*Issuer, error) {
	return c.writeIssuer(ctx, "/v1/issuers/set", http.StatusOK, req)
}

func (c *Client) writeIssuer(ctx context.Context, path string, want int, req IssuerWrite) (*Issuer, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(c.target.Addr, "/") + path
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		return nil, decodeError(resp)
	}
	var out Issuer
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode issuer: %w", err)
	}
	return &out, nil
}
