package admin

import (
	"context"
	"errors"
	"strings"

	"github.com/lestrrat-go/jwx/v2/jwt"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/auth/registry"
	"github.com/loremlabs/thanks-computer/chassis/oidc"
)

// Two kinds of issuer sign the id_tokens POST /auth/oauth/enroll accepts.
//
// The issuer for PEOPLE is the --cloud-oauth-issuer setting: one issuer, a
// person signs in there, and their first enroll makes their tenant. It is
// held here in memory and is never a row, so no copy can drift from the
// setting. Open-core ships it empty; the hosted product seeds the canonical
// issuer at the service layer (cmd/txco-saas/main.go).
//
// A PLATFORM issuer is a row in oauth_issuers, written by an operator
// (issuer_endpoints.go). It signs tokens for its own subjects, each of which
// gets a tenant by the same path.
//
// A chassis with neither trusts no issuer, and the endpoint answers 404.
//
// Both are verified by chassis/oidc, which picks the issuer by the token's
// `iss` before it fetches anything: a token only ever selects among issuers
// an operator listed. Key discovery and the first key fetch are lazy, so
// Start neither blocks nor fails when an issuer is unreachable at boot.

// resolveOAuthIssuer reads the people issuer from the settings.
func (c *Controller) resolveOAuthIssuer() {
	issuer := strings.TrimRight(strings.TrimSpace(c.pu.Conf.CloudOAuthIssuer), "/")
	if issuer == "" {
		return
	}
	c.oauthIssuer = issuer
	c.oauthAudience = strings.TrimSpace(c.pu.Conf.CloudOAuthAudience)
	c.pu.Logger.Info("oauth-enroll enabled",
		zap.String("issuer", issuer),
		zap.Bool("audience_checked", c.oauthAudience != ""))
}

// oauthEnabled reports whether any issuer is trusted: the people issuer, or
// at least one enabled platform issuer.
func (c *Controller) oauthEnabled(ctx context.Context) bool {
	if c.oauthIssuer != "" {
		return true
	}
	n, err := c.registry.CountEnabledIssuers(ctx)
	return err == nil && n > 0
}

// idTokens returns the verifier, built on first use so a Controller a test
// wires by hand needs no Start.
func (c *Controller) idTokens() *oidc.Verifier {
	c.oauthOnce.Do(func() {
		ctx := c.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		c.oauthVerifier = oidc.NewLookupVerifier(ctx, c.lookupIssuer, nil)
	})
	return c.oauthVerifier
}

// lookupIssuer is the verifier's oidc.Lookup: the people issuer from the
// settings, else an enabled row.
func (c *Controller) lookupIssuer(ctx context.Context, issuer string) (oidc.Trust, bool, error) {
	if c.oauthIssuer != "" && issuer == c.oauthIssuer {
		t := oidc.Trust{
			Issuer: c.oauthIssuer,
			// The setting predates the shared verifier and was read with a
			// fallback to <issuer>/jwks; keep it for an issuer that serves
			// its keys there and no discovery document.
			LegacyJWKS: true,
			Keys:       c.oauthKeys,
		}
		if c.oauthAudience != "" {
			t.Audiences = []string{c.oauthAudience}
		} else {
			// --cloud-oauth-audience empty has always meant "do not check
			// aud" for this one issuer.
			t.AnyAudience = true
		}
		return t, true, nil
	}
	row, err := c.registry.GetIssuer(ctx, issuer)
	if errors.Is(err, registry.ErrNotFound) {
		return oidc.Trust{}, false, nil
	}
	if err != nil {
		return oidc.Trust{}, false, err
	}
	if !row.Enabled {
		return oidc.Trust{}, false, nil
	}
	return oidc.Trust{Issuer: row.Issuer, Audiences: []string{row.Audience}, JWKSURI: row.JWKSURI}, true, nil
}

// verifiedIDToken is an id_token whose signature, issuer, audience and
// expiry have checked out.
type verifiedIDToken struct {
	Issuer  string
	Subject string
	// Platform is the issuer's row when a platform issuer signed the token,
	// and nil when the people issuer did.
	Platform *registry.Issuer
	// Token is the verified token, for the claims a platform's token
	// carries beyond iss and sub.
	Token jwt.Token
}

// verifyOAuthIDToken verifies raw against whichever trusted issuer it names.
//
// The raw id_token is a bearer secret: it is never logged here, and callers
// must not log it either.
func (c *Controller) verifyOAuthIDToken(ctx context.Context, raw string) (*verifiedIDToken, error) {
	claims, tok, err := c.idTokens().VerifyToken(ctx, raw)
	if err != nil {
		return nil, err
	}
	v := &verifiedIDToken{Issuer: claims.Issuer, Subject: claims.Subject, Token: tok}
	if claims.Issuer == c.oauthIssuer && c.oauthIssuer != "" {
		return v, nil
	}
	// The row again, for its limits. It was enabled a moment ago, when the
	// verifier looked it up; one disabled since is refused here.
	row, err := c.registry.GetIssuer(ctx, claims.Issuer)
	if err != nil {
		return nil, err
	}
	if !row.Enabled {
		return nil, oidc.ErrUntrustedIssuer
	}
	v.Platform = row
	return v, nil
}
