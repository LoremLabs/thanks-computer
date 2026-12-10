package admin

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/auth"
	"github.com/loremlabs/thanks-computer/chassis/auth/policy"
	"github.com/loremlabs/thanks-computer/chassis/auth/registry"
	"github.com/loremlabs/thanks-computer/chassis/oidc"
	"github.com/loremlabs/thanks-computer/chassis/tenants"
)

// --- what a platform's token must say --------------------------------------
//
// A person's id_token comes from a sign-in: a browser, a person, a session.
// A platform's token is minted by a program and handed to a machine, so it
// is a bearer credential sitting on that machine, and three checks make a
// copy of it worth little:
//
//   - it names the key it enrolls (cnf.jkt), so it is useless with another;
//   - it lives no longer than the issuer's max_token_seconds: minutes;
//   - it works once (jti).
//
// And two keep the issuer inside what its operator gave it: every tenant it
// creates carries its slug prefix, and it creates no more than its quota.
//
// Everything here runs only after the token's signature has checked out
// against the issuer's keys, so a refusal can say plainly what was wrong:
// the caller is the platform's own machine, and the reason is the platform's
// bug to fix. All of them answer 401 invalid_token with a `reason`, except
// the two an operator set (prefix, quota) and a capability beyond the
// owner's, which have codes of their own.

// Claims of ours a platform's token may carry.
const (
	claimCaps  = "txco_caps"  // capabilities for the key; absent means the owner's
	claimLabel = "txco_label" // the label for a newly made actor
)

// Bounds on those claims.
const (
	maxTokenIDLen = 256
	maxLabelRunes = 128
)

// enrollGrant is what an enroll gives the key: the capabilities of its
// membership and the label of an actor made for it.
type enrollGrant struct {
	Caps  []string
	Label string
}

// platformToken is what a platform's verified token said beyond iss and sub.
type platformToken struct {
	grant enrollGrant
	jti   string
	exp   time.Time
}

// enrollRefusal is an answer other than success.
type enrollRefusal struct {
	status int
	code   string
	detail map[string]any
}

func (e *enrollRefusal) write(w http.ResponseWriter) {
	writeJSONError(w, e.status, e.code, e.detail)
}

// tokenRefused is the 401 for a platform token that verified but does not
// say what it must.
func tokenRefused(reason, hint string) *enrollRefusal {
	return &enrollRefusal{http.StatusUnauthorized, "invalid_token", map[string]any{
		"reason": reason,
		"hint":   hint,
	}}
}

// checkPlatformToken applies the checks a platform's token must pass before
// it enrolls pubKey, and reads what it grants. label is the request's, used
// when the token names none. It spends nothing: see spendPlatformToken.
func (c *Controller) checkPlatformToken(idt *verifiedIDToken, pubKey ed25519.PublicKey, label string) (*platformToken, *enrollRefusal) {
	is, tok := idt.Platform, idt.Token

	// Lifetime. exp is already required and unexpired; iat is what bounds
	// how long the token could have been lying around.
	iat, exp := tok.IssuedAt(), tok.Expiration()
	if iat.IsZero() {
		return nil, tokenRefused("no_iat", "a platform's token must carry iat")
	}
	if max := time.Duration(is.MaxTokenSeconds) * time.Second; exp.Sub(iat) > max {
		return nil, &enrollRefusal{http.StatusUnauthorized, "invalid_token", map[string]any{
			"reason":            "token_lifetime",
			"max_token_seconds": is.MaxTokenSeconds,
			"hint":              "exp minus iat is longer than this issuer may sign for",
		}}
	}

	// The key. A token that names a key names this one, whether or not the
	// issuer is required to.
	jkt := ""
	if cnf, ok := tok.Get("cnf"); ok {
		if m, isMap := cnf.(map[string]any); isMap {
			jkt, _ = m["jkt"].(string)
		}
	}
	if jkt == "" && is.RequireKeyClaim {
		return nil, tokenRefused("no_key_claim", "the token must name the key being enrolled as cnf.jkt, its RFC 7638 thumbprint (`txco auth init --thumbprint` prints it)")
	}
	if jkt != "" {
		want, err := oidc.KeyThumbprint(pubKey)
		if err != nil || jkt != want {
			return nil, tokenRefused("key_claim_mismatch", "the token names another key: cnf.jkt is not the thumbprint of the public_key sent")
		}
	}

	// One use. The id is spent later, at the point of success.
	jti := tok.JwtID()
	if jti == "" || len(jti) > maxTokenIDLen {
		return nil, tokenRefused("no_jti", "a platform's token must carry a jti, unique to it, of at most 256 bytes")
	}

	pt := &platformToken{jti: jti, exp: exp, grant: enrollGrant{Caps: auth.TenantOwnerCaps(), Label: label}}

	// Capabilities: a subset of the tenant owner's, or all of them.
	if raw, ok := tok.Get(claimCaps); ok {
		list, isList := raw.([]any)
		if !isList || len(list) == 0 {
			return nil, tokenRefused("txco_caps", "txco_caps must be a list of at least one capability; leave it out for the owner's")
		}
		names := make([]string, 0, len(list))
		for _, v := range list {
			s, isStr := v.(string)
			if !isStr || strings.Contains(s, ",") || strings.TrimSpace(s) == "" {
				return nil, tokenRefused("txco_caps", "txco_caps must be a list of capability strings")
			}
			names = append(names, s)
		}
		caps, err := policy.ParseCapabilities(strings.Join(names, ","))
		if err != nil {
			return nil, &enrollRefusal{http.StatusUnauthorized, "invalid_token", map[string]any{
				"reason": "txco_caps",
				"err":    err.Error(),
			}}
		}
		if missing := policy.CoversAll(auth.TenantOwnerCaps(), caps); missing != "" {
			return nil, &enrollRefusal{http.StatusForbidden, "capability_exceeds_granter", map[string]any{
				"denied_capability": missing,
				"hint":              "a platform's token can give a key no more than a tenant's owner holds",
			}}
		}
		pt.grant.Caps = caps
	}

	if raw, ok := tok.Get(claimLabel); ok {
		s, isStr := raw.(string)
		if !isStr {
			return nil, tokenRefused("txco_label", "txco_label must be a string")
		}
		pt.grant.Label = cleanLabel(s)
	}
	return pt, nil
}

// cleanLabel makes a token's label safe to store and show: no control
// characters, trimmed, at most maxLabelRunes.
func cleanLabel(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s))
	if r := []rune(s); len(r) > maxLabelRunes {
		s = string(r[:maxLabelRunes])
	}
	return s
}

// spendPlatformToken records the token as used, so it never enrolls again.
// It is called last, when nothing but the write itself can still refuse:
// a slug already taken, or a quota reached, leaves the token good.
func (c *Controller) spendPlatformToken(ctx context.Context, idt *verifiedIDToken, pt *platformToken) *enrollRefusal {
	// Rows past their token's expiry guard nothing. Best-effort.
	if _, err := c.registry.SweepTokenIDs(ctx, time.Now()); err != nil {
		c.pu.Logger.Warn("sweep of spent token ids failed", zap.String("err", err.Error()))
	}
	switch err := c.registry.UseTokenID(ctx, idt.Issuer, pt.jti, pt.exp); {
	case errors.Is(err, registry.ErrTokenUsed):
		return tokenRefused("token_used", "this token has already enrolled a key; a token works once")
	case err != nil:
		return &enrollRefusal{http.StatusInternalServerError, "token_use", map[string]any{"err": err.Error()}}
	}
	return nil
}

// platformQuota refuses a first enroll once the issuer has created as many
// tenants as its operator allowed. The count is its subjects with a tenant.
// Two first enrolls at the same instant can both pass and leave the issuer
// one over; the next is refused.
func (c *Controller) platformQuota(ctx context.Context, is *registry.Issuer) *enrollRefusal {
	n, err := c.registry.CountIssuerSubjects(ctx, is.Issuer)
	if err != nil {
		return &enrollRefusal{http.StatusInternalServerError, "count_subjects", map[string]any{"err": err.Error()}}
	}
	if n >= is.TenantQuota {
		return &enrollRefusal{http.StatusForbidden, "issuer_quota_exhausted", map[string]any{
			"tenants":      n,
			"tenant_quota": is.TenantQuota,
			"hint":         "this issuer has created every tenant its operator allowed; the operator raises it with `txco admin issuer set --quota`",
		}}
	}
	return nil
}

// slugSuggestion is freeSlugSuggestion for whoever signed the token: a
// platform's suggestion carries its prefix, so following it is accepted.
func (c *Controller) slugSuggestion(ctx context.Context, idt *verifiedIDToken, base string) string {
	if idt.Platform == nil {
		return c.freeSlugSuggestion(ctx, base)
	}
	prefix := idt.Platform.SlugPrefix
	if !strings.HasPrefix(base, prefix) {
		base = prefix + strings.TrimLeft(base, "-")
	}
	if len(base) > 60 { // room for a -NN suffix inside a 63-character label
		base = strings.TrimRight(base[:60], "-")
	}
	if s := c.freeSlugSuggestion(ctx, base); strings.HasPrefix(s, prefix) && len(s) > len(prefix) {
		return s
	}
	return prefix + strings.TrimLeft(tenants.RandLabel(), "-")
}
