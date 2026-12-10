package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jws"
	"github.com/lestrrat-go/jwx/v2/jwt"
	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/oidc"
	"github.com/loremlabs/thanks-computer/chassis/operation"
	"github.com/loremlabs/thanks-computer/chassis/secrets"
)

// txco://jwt/sign, txco://jwt/jwks, txco://jwt/verify — signed claims, as
// three ops. A family beside txco://hmac-sign / hmac-verify, for what a
// shared secret cannot do: a claim that anyone can check and only the holder
// of the key can make.
//
//	WHEN ...
//	  WITH secrets.key.secret = "ISSUER_KEY",
//	       claims = ._token.claims,      # an object
//	       ttl    = "5m",
//	       into   = "_token"
//	  EXEC "txco://jwt/sign"
//	# → _token = {jwt, kid, jti, expires_at}
//
//	  WITH secrets.key.secret        = "ISSUER_KEY",
//	       secrets.previous.secret   = "ISSUER_KEY_OLD",
//	       secrets.previous.optional = true,
//	       into = "_jwks"
//	  EXEC "txco://jwt/jwks"
//	# → _jwks = {keys: [{kty, crv, x, alg, use, kid}, …]}   safe to publish
//
//	  WITH token = ._in.token, jwks = ._jwks,
//	       issuer = "https://issuer.example", audience = "my-app",
//	       into   = "_verified"
//	  EXEC "txco://jwt/verify"
//	# → _verified = {ok: true, claims: {…}} | {ok: false, reason: "expired"}
//
// They are general. Nothing in them knows what the claims are for. What they
// make possible includes a stack that is itself a token issuer the chassis
// trusts (docs/advanced/platform-issuers.md): two rules serve a discovery
// document and the key set, and one signs.
//
// THE KEY is a secret in the tenant's store, named by `secrets.<slot>.secret`
// and handed to the op by the processor (the same splice hmac-sign uses, at
// the same fuel charge). It must be exactly 32 bytes: an Ed25519 seed. The
// store generates one (`txco auth tenant secrets generate NAME --byte-len 32`),
// so a signing key is one generated secret with nothing to import or parse,
// and no rule ever holds it. Signing is EdDSA and nothing else.
//
// The key's `kid` is its RFC 7638 thumbprint (oidc.KeyThumbprint), computed
// and never configured, so a token and the key set always agree.
//
// A problem with a call is the author's to see, and comes back in band as
// `<into>.error` with the run going on, as txco://schema/check does. So a
// rule tests for what it wants (`_token.jwt`, `_verified.ok`), never for a
// missing error. A token that does not verify is not an error at all: it is
// `ok: false` with a reason.

const (
	jwtSignDefaultInto   = "_jwt"
	jwtJWKSDefaultInto   = "_jwks"
	jwtVerifyDefaultInto = "_jwt"

	jwtSignDefaultTTL = 5 * time.Minute
	// jwtMaxClaimsBytes bounds the claims a rule may sign. A token travels
	// in headers and query strings; a large one is a mistake.
	jwtMaxClaimsBytes = 4 << 10
	// jwtMaxJWKSBytes bounds a key set handed to verify.
	jwtMaxJWKSBytes = 64 << 10
	// jwtVerifySkew is the leeway on exp and nbf for clocks that disagree,
	// the same as the chassis's own id_token verifier allows.
	jwtVerifySkew = 30 * time.Second
)

// jwtVerifyAlgs is every signature algorithm verify accepts: the three the
// enroll endpoint's issuers may use. There is no `none`, and no HMAC: a
// shared-secret token is txco://hmac-verify's.
var jwtVerifyAlgs = map[jwa.SignatureAlgorithm]bool{jwa.RS256: true, jwa.ES256: true, jwa.EdDSA: true}

// jwtDeps is what the family needs from the node.
type jwtDeps struct {
	// maxTTL is the longest a signed token may live (--jwt-sign-max-ttl).
	maxTTL time.Duration
	now    func() time.Time
}

func newJWTDeps(conf config.Config) (*jwtDeps, error) {
	d, err := time.ParseDuration(conf.JWTSignMaxTTL)
	if err != nil || d <= 0 {
		return nil, fmt.Errorf("unable to parse --jwt-sign-max-ttl %q (want a positive duration)", conf.JWTSignMaxTTL)
	}
	return &jwtDeps{maxTTL: d, now: time.Now}, nil
}

// jwtHandler is the one entry the family registers under. Dispatch is by
// longest prefix, so each op checks that it was called by its exact name.
func jwtHandler(deps *jwtDeps, name string, fn func(context.Context, *jwtDeps, []byte, string) event.Payload, dflt string) event.OpsHandlerFunc {
	return func(ctx context.Context, opName string, _, _ []byte) (event.Payload, error) {
		meta := []byte(operation.MetaFromContext(ctx))
		into := intoPath(meta, dflt)
		if opName != name {
			return identityErr(into, "jwt", "unknown_op", "no such operation: "+opName), nil
		}
		return fn(ctx, deps, meta, into), nil
	}
}

func jwtErr(into, code, msg string) event.Payload { return identityErr(into, "jwt", code, msg) }

// jwtKey reads the Ed25519 key in a secret slot. present is false when the
// slot names no secret, or an optional one that is not set.
func jwtKey(ctx context.Context, meta []byte, slot string) (priv ed25519.PrivateKey, present bool, err error) {
	name := gjson.GetBytes(meta, "secrets."+slot+".secret").String()
	if name == "" {
		return nil, false, nil
	}
	bag := secrets.BagFromContext(ctx)
	if bag == nil {
		return nil, false, errors.New("no secret was handed to the op (is the secret store configured?)")
	}
	seed, ok := bag.Get(name)
	if !ok {
		return nil, false, nil // an optional slot whose secret is unset
	}
	if len(seed) != ed25519.SeedSize {
		return nil, true, fmt.Errorf("secret %q is %d bytes; a signing key is exactly %d (generate one with `txco auth tenant secrets generate %s --byte-len 32`)",
			name, len(seed), ed25519.SeedSize, name)
	}
	return ed25519.NewKeyFromSeed(seed), true, nil
}

// --- sign --------------------------------------------------------------------

type jwtSignOut struct {
	JWT       string `json:"jwt"`
	KID       string `json:"kid"`
	JTI       string `json:"jti"`
	ExpiresAt string `json:"expires_at"`
}

// jwtParseTTL reads WITH ttl: a duration string ("5m"), or a number of
// seconds. Absent is the default.
func jwtParseTTL(meta []byte) (time.Duration, error) {
	v := gjson.GetBytes(meta, "ttl")
	switch {
	case !v.Exists():
		return jwtSignDefaultTTL, nil
	case v.Type == gjson.Number:
		return time.Duration(v.Float() * float64(time.Second)), nil
	case v.Type == gjson.String:
		d, err := time.ParseDuration(strings.TrimSpace(v.String()))
		if err != nil {
			return 0, errors.New(`WITH ttl must be a duration such as "5m", or a number of seconds`)
		}
		return d, nil
	}
	return 0, errors.New(`WITH ttl must be a duration such as "5m", or a number of seconds`)
}

func jwtSign(ctx context.Context, deps *jwtDeps, meta []byte, into string) event.Payload {
	priv, present, err := jwtKey(ctx, meta, "key")
	switch {
	case err != nil:
		return jwtErr(into, "invalid_key", err.Error())
	case !present:
		return jwtErr(into, "invalid_with", `WITH secrets.key.secret is required: the name of the tenant secret holding the signing key`)
	}

	claimsRaw := gjson.GetBytes(meta, "claims")
	if !claimsRaw.Exists() || !claimsRaw.IsObject() {
		return jwtErr(into, "invalid_with", "WITH claims is required: an object of the claims to sign")
	}
	if len(claimsRaw.Raw) > jwtMaxClaimsBytes {
		return jwtErr(into, "claims_too_large", fmt.Sprintf("the claims are %d bytes; at most %d are signed", len(claimsRaw.Raw), jwtMaxClaimsBytes))
	}
	ttl, err := jwtParseTTL(meta)
	if err != nil {
		return jwtErr(into, "invalid_with", err.Error())
	}
	if ttl <= 0 {
		return jwtErr(into, "invalid_with", "WITH ttl must be more than zero")
	}
	if ttl > deps.maxTTL {
		return jwtErr(into, "ttl_too_long", fmt.Sprintf("ttl %s is over this node's ceiling of %s (--jwt-sign-max-ttl): a signed token is a bearer credential, so it should not outlive its use", ttl, deps.maxTTL))
	}

	tok := jwt.New()
	if err := json.Unmarshal([]byte(claimsRaw.Raw), tok); err != nil {
		// A registered claim of the wrong type (aud as a number, nbf as
		// a word) lands here.
		return jwtErr(into, "invalid_claims", "the claims are not a valid claim set: "+err.Error())
	}
	// These three are the op's, whatever the rule sent: when the token was
	// made, when it stops, and which one it is. A rule that could set them
	// could mint a token that never expires, or reuse an id.
	idRaw := make([]byte, 16)
	if _, err := rand.Read(idRaw); err != nil {
		return jwtErr(into, "internal", "could not make a token id")
	}
	jti := base64.RawURLEncoding.EncodeToString(idRaw)
	now := deps.now().UTC().Truncate(time.Second)
	exp := now.Add(ttl)
	_ = tok.Set(jwt.IssuedAtKey, now)
	_ = tok.Set(jwt.ExpirationKey, exp)
	_ = tok.Set(jwt.JwtIDKey, jti)

	kid, err := oidc.KeyThumbprint(priv.Public().(ed25519.PublicKey))
	if err != nil {
		return jwtErr(into, "invalid_key", err.Error())
	}
	hdr := jws.NewHeaders()
	_ = hdr.Set(jws.KeyIDKey, kid)
	_ = hdr.Set(jws.TypeKey, "JWT")
	signed, err := jwt.Sign(tok, jwt.WithKey(jwa.EdDSA, priv, jws.WithProtectedHeaders(hdr)))
	if err != nil {
		return jwtErr(into, "internal", "signing failed: "+err.Error())
	}
	return identityOK(into, jwtSignOut{JWT: string(signed), KID: kid, JTI: jti, ExpiresAt: exp.Format(time.RFC3339)})
}

// --- jwks --------------------------------------------------------------------

// jwtPublicJWK is the public half of priv as a JWK that says what it is for.
// alg and kid are not optional extras: the chassis's own verifier skips a
// published key with no alg, and refuses a token with no kid.
func jwtPublicJWK(priv ed25519.PrivateKey) (map[string]any, error) {
	pub := priv.Public().(ed25519.PublicKey)
	kid, err := oidc.KeyThumbprint(pub)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"kty": "OKP", "crv": "Ed25519",
		"x":   base64.RawURLEncoding.EncodeToString(pub),
		"alg": "EdDSA", "use": "sig", "kid": kid,
	}, nil
}

func jwtJWKS(ctx context.Context, _ *jwtDeps, meta []byte, into string) event.Payload {
	keys := []map[string]any{}
	seen := map[string]bool{}
	// `key` signs today; `previous` is the one it replaced, published
	// beside it until every token it signed has expired.
	for _, slot := range []string{"key", "previous"} {
		priv, present, err := jwtKey(ctx, meta, slot)
		if err != nil {
			return jwtErr(into, "invalid_key", err.Error())
		}
		if !present {
			if slot == "key" {
				return jwtErr(into, "invalid_with", `WITH secrets.key.secret is required: the name of the tenant secret holding the signing key`)
			}
			continue
		}
		k, err := jwtPublicJWK(priv)
		if err != nil {
			return jwtErr(into, "invalid_key", err.Error())
		}
		if kid, _ := k["kid"].(string); !seen[kid] {
			seen[kid] = true
			keys = append(keys, k)
		}
	}
	return identityOK(into, map[string]any{"keys": keys})
}

// --- verify ------------------------------------------------------------------

type jwtVerifyOut struct {
	OK     bool            `json:"ok"`
	Reason string          `json:"reason,omitempty"`
	Claims json.RawMessage `json:"claims,omitempty"`
}

func jwtRefused(into, reason string) event.Payload {
	return identityOK(into, jwtVerifyOut{OK: false, Reason: reason})
}

func jwtVerify(_ context.Context, deps *jwtDeps, meta []byte, into string) event.Payload {
	jwksRaw := gjson.GetBytes(meta, "jwks")
	if !jwksRaw.Exists() {
		return jwtErr(into, "invalid_with", "WITH jwks is required: the key set to check the signature against, as {keys: […]}")
	}
	jwksBytes := []byte(jwksRaw.Raw)
	if jwksRaw.Type == gjson.String {
		jwksBytes = []byte(jwksRaw.String())
	}
	if len(jwksBytes) > jwtMaxJWKSBytes {
		return jwtErr(into, "invalid_with", fmt.Sprintf("WITH jwks is %d bytes; at most %d", len(jwksBytes), jwtMaxJWKSBytes))
	}
	set, err := jwk.Parse(jwksBytes)
	if err != nil || set.Len() == 0 {
		return jwtErr(into, "invalid_with", "WITH jwks is not a key set with at least one key")
	}

	// From here on a problem is the TOKEN's, and a token is somebody
	// else's input: it is refused, not an error.
	tokRaw := gjson.GetBytes(meta, "token")
	if tokRaw.Type != gjson.String || tokRaw.String() == "" {
		return jwtRefused(into, "malformed")
	}
	raw := strings.TrimSpace(tokRaw.String())
	if len(raw) > oidc.MaxTokenBytes {
		return jwtRefused(into, "malformed")
	}
	msg, err := jws.Parse([]byte(raw))
	if err != nil || len(msg.Signatures()) != 1 {
		return jwtRefused(into, "malformed")
	}
	hdr := msg.Signatures()[0].ProtectedHeaders()
	if !jwtVerifyAlgs[hdr.Algorithm()] {
		return jwtRefused(into, "algorithm")
	}
	if hdr.KeyID() == "" {
		return jwtRefused(into, "no_kid")
	}
	if _, ok := set.LookupKeyID(hdr.KeyID()); !ok {
		return jwtRefused(into, "unknown_key")
	}

	// Signature first, alone, so the reason can tell a forged token from
	// an honest one that is merely late or for someone else.
	tok, err := jwt.Parse([]byte(raw),
		jwt.WithKeySet(set, jws.WithInferAlgorithmFromKey(true)),
		jwt.WithValidate(false))
	if err != nil {
		return jwtRefused(into, "signature")
	}

	now := deps.now()
	if tok.Expiration().IsZero() {
		return jwtRefused(into, "no_exp")
	}
	if !now.Before(tok.Expiration().Add(jwtVerifySkew)) {
		return jwtRefused(into, "expired")
	}
	if nbf := tok.NotBefore(); !nbf.IsZero() && now.Add(jwtVerifySkew).Before(nbf) {
		return jwtRefused(into, "not_yet_valid")
	}
	if want := gjson.GetBytes(meta, "issuer").String(); want != "" && tok.Issuer() != want {
		return jwtRefused(into, "issuer")
	}
	if want := gjson.GetBytes(meta, "audience").String(); want != "" {
		found := false
		for _, a := range tok.Audience() {
			found = found || a == want
		}
		if !found {
			return jwtRefused(into, "audience")
		}
	}

	claims, err := json.Marshal(tok)
	if err != nil {
		return jwtErr(into, "internal", "could not read the verified claims")
	}
	return identityOK(into, jwtVerifyOut{OK: true, Claims: claims})
}
