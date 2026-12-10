package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/auth"
	"github.com/loremlabs/thanks-computer/chassis/auth/policy"
	"github.com/loremlabs/thanks-computer/chassis/auth/registry"
	"github.com/loremlabs/thanks-computer/chassis/auth/signature"
	"github.com/loremlabs/thanks-computer/chassis/oidc"
)

// --- platform issuers ------------------------------------------------------
//
// GET  /v1/issuers        list the trusted issuers
// POST /v1/issuers        add a platform issuer
// POST /v1/issuers/set    change one
//
// All super_admin. An issuer's URL is one the chassis fetches keys from, so
// it is an operator's to name and never a tenant's: there is no tenant-scoped
// form of these routes, and nothing a token carries can add a row.

// Bounds on a platform issuer's settings.
const (
	issuerDefaultTokenSeconds = 300
	issuerMaxTokenSeconds     = 3600
)

// issuerPrefixRe is what a slug prefix may be: the start of a DNS label, two
// to thirty-two characters, so a slug built on it is still a clean label
// with room for the platform's own part.
var issuerPrefixRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,31}$`)

// issuerRecord is one trusted issuer on the wire.
type issuerRecord struct {
	Issuer   string `json:"issuer"`
	Audience string `json:"audience"`
	// Source is "settings" for the issuer for people, which the
	// --cloud-oauth-issuer setting names and these routes cannot change,
	// and "table" for a platform issuer.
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

type issuerListResponse struct {
	Issuers []issuerRecord `json:"issuers"`
}

// issuerWriteRequest is the body of both writes. A pointer field left out
// of a set keeps its value; an add takes the default.
type issuerWriteRequest struct {
	Issuer          string  `json:"issuer"`
	Audience        *string `json:"audience"`
	JWKSURI         *string `json:"jwks_uri"`
	SlugPrefix      *string `json:"slug_prefix"`
	TenantQuota     *int    `json:"tenant_quota"`
	MaxTokenSeconds *int    `json:"max_token_seconds"`
	RequireKeyClaim *bool   `json:"require_key_claim"`
	Enabled         *bool   `json:"enabled"`
}

func (c *Controller) issuerRecordOf(r *http.Request, is registry.Issuer) issuerRecord {
	n, _ := c.registry.CountIssuerSubjects(r.Context(), is.Issuer)
	rec := issuerRecord{
		Issuer: is.Issuer, Audience: is.Audience, Source: "table",
		JWKSURI: is.JWKSURI, SlugPrefix: is.SlugPrefix,
		TenantQuota: is.TenantQuota, Tenants: n,
		MaxTokenSeconds: is.MaxTokenSeconds, RequireKeyClaim: is.RequireKeyClaim,
		Enabled: is.Enabled,
	}
	if !is.CreatedAt.IsZero() {
		rec.CreatedAt = is.CreatedAt.UTC().Format(time.RFC3339)
	}
	return rec
}

func (c *Controller) issuersAuth(w http.ResponseWriter, r *http.Request) bool {
	if err := policy.RequireSuperAdmin(r.Context()); err != nil {
		auth.WriteForbidden(w, signature.ErrCapabilityDenied)
		return false
	}
	return true
}

func (c *Controller) handleListIssuers(w http.ResponseWriter, r *http.Request) {
	if !c.issuersAuth(w, r) {
		return
	}
	out := issuerListResponse{Issuers: []issuerRecord{}}
	if c.oauthIssuer != "" {
		n, _ := c.registry.CountIssuerSubjects(r.Context(), c.oauthIssuer)
		out.Issuers = append(out.Issuers, issuerRecord{
			Issuer: c.oauthIssuer, Audience: c.oauthAudience, Source: "settings",
			Tenants: n, Enabled: true,
		})
	}
	rows, err := c.registry.ListIssuers(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "list_issuers", map[string]any{"err": err.Error()})
		return
	}
	for _, is := range rows {
		out.Issuers = append(out.Issuers, c.issuerRecordOf(r, is))
	}
	writeJSON(w, http.StatusOK, out)
}

// decodeIssuerWrite reads the body and normalizes the issuer it names. It
// writes the error and returns false when either fails, or when the body
// names the issuer for people, which is the settings' to change.
func (c *Controller) decodeIssuerWrite(w http.ResponseWriter, r *http.Request) (issuerWriteRequest, bool) {
	var req issuerWriteRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body", map[string]any{"err": err.Error()})
		return req, false
	}
	iss, err := oidc.NormalizeIssuer(req.Issuer)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "issuer_invalid", map[string]any{"err": err.Error()})
		return req, false
	}
	if c.oauthIssuer != "" && iss == c.oauthIssuer {
		writeJSONError(w, http.StatusConflict, "issuer_is_settings", map[string]any{
			"issuer": iss,
			"hint":   "this is the issuer for people, set by --cloud-oauth-issuer; a platform issuer is a different one",
		})
		return req, false
	}
	req.Issuer = iss
	return req, true
}

// applyIssuerWrite overlays the fields a request names on is, and reports
// the first one that is out of bounds as (code, detail).
func applyIssuerWrite(is *registry.Issuer, req issuerWriteRequest) (string, map[string]any) {
	if req.Audience != nil {
		is.Audience = strings.TrimSpace(*req.Audience)
	}
	if req.JWKSURI != nil {
		is.JWKSURI = strings.TrimSpace(*req.JWKSURI)
	}
	if req.SlugPrefix != nil {
		is.SlugPrefix = strings.ToLower(strings.TrimSpace(*req.SlugPrefix))
	}
	if req.TenantQuota != nil {
		is.TenantQuota = *req.TenantQuota
	}
	if req.MaxTokenSeconds != nil {
		is.MaxTokenSeconds = *req.MaxTokenSeconds
	}
	if req.RequireKeyClaim != nil {
		is.RequireKeyClaim = *req.RequireKeyClaim
	}
	if req.Enabled != nil {
		is.Enabled = *req.Enabled
	}

	if is.Audience == "" {
		return "audience_required", map[string]any{
			"hint": "a platform issuer's tokens must name an audience; an issuer without one is trusted for every application its tokens were meant for",
		}
	}
	if is.JWKSURI != "" {
		if err := oidc.CheckJWKSURI(is.Issuer, is.JWKSURI); err != nil {
			return "jwks_uri_invalid", map[string]any{"err": err.Error()}
		}
	}
	if !issuerPrefixRe.MatchString(is.SlugPrefix) {
		return "slug_prefix_invalid", map[string]any{
			"slug_prefix": is.SlugPrefix,
			"hint":        "2 to 32 characters of a-z, 0-9 and hyphen, starting with a letter or digit; every tenant the issuer creates starts with it",
		}
	}
	if is.TenantQuota < 0 {
		return "tenant_quota_invalid", map[string]any{"hint": "zero or more; zero lets the issuer create no tenants"}
	}
	if is.MaxTokenSeconds < 1 || is.MaxTokenSeconds > issuerMaxTokenSeconds {
		return "max_token_seconds_invalid", map[string]any{
			"hint": "between 1 and 3600: a platform's token is a bearer credential on a machine, so minutes, not hours",
		}
	}
	return "", nil
}

func (c *Controller) handleCreateIssuer(w http.ResponseWriter, r *http.Request) {
	if !c.issuersAuth(w, r) {
		return
	}
	req, ok := c.decodeIssuerWrite(w, r)
	if !ok {
		return
	}
	is := registry.Issuer{
		Issuer:          req.Issuer,
		MaxTokenSeconds: issuerDefaultTokenSeconds,
		RequireKeyClaim: true,
		Enabled:         true,
		CreatedAt:       time.Now().UTC(),
	}
	if code, detail := applyIssuerWrite(&is, req); code != "" {
		writeJSONError(w, http.StatusBadRequest, code, detail)
		return
	}
	switch err := c.registry.CreateIssuer(r.Context(), is); {
	case errors.Is(err, registry.ErrIssuerExists):
		writeJSONError(w, http.StatusConflict, "issuer_exists", map[string]any{
			"issuer": is.Issuer,
			"hint":   "change it with POST /v1/issuers/set (`txco admin issuer set`)",
		})
		return
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, "create_issuer", map[string]any{"err": err.Error()})
		return
	}
	c.logIssuerWrite(r, "added", is)
	writeJSON(w, http.StatusCreated, c.issuerRecordOf(r, is))
}

func (c *Controller) handleSetIssuer(w http.ResponseWriter, r *http.Request) {
	if !c.issuersAuth(w, r) {
		return
	}
	req, ok := c.decodeIssuerWrite(w, r)
	if !ok {
		return
	}
	cur, err := c.registry.GetIssuer(r.Context(), req.Issuer)
	switch {
	case errors.Is(err, registry.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, "issuer_not_found", map[string]any{"issuer": req.Issuer})
		return
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, "lookup_issuer", map[string]any{"err": err.Error()})
		return
	}
	is := *cur
	if code, detail := applyIssuerWrite(&is, req); code != "" {
		writeJSONError(w, http.StatusBadRequest, code, detail)
		return
	}
	if err := c.registry.UpdateIssuer(r.Context(), is); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "update_issuer", map[string]any{"err": err.Error()})
		return
	}
	c.logIssuerWrite(r, "changed", is)
	writeJSON(w, http.StatusOK, c.issuerRecordOf(r, is))
}

// logIssuerWrite records who changed which issuer. A new issuer is a new
// party whose tokens create tenants, so the change is worth a line an
// operator can find later.
func (c *Controller) logIssuerWrite(r *http.Request, what string, is registry.Issuer) {
	actor := ""
	if ac := auth.FromContext(r.Context()); ac != nil {
		actor = ac.ActorID
	}
	c.pu.Logger.Info("platform issuer "+what,
		zap.String("issuer", is.Issuer),
		zap.String("slug_prefix", is.SlugPrefix),
		zap.Int("tenant_quota", is.TenantQuota),
		zap.Bool("enabled", is.Enabled),
		zap.String("actor_id", actor))
}
