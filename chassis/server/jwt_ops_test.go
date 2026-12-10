package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jws"
	"github.com/lestrrat-go/jwx/v2/jwt"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/oidc"
	"github.com/loremlabs/thanks-computer/chassis/operation"
	"github.com/loremlabs/thanks-computer/chassis/secrets"
)

// jwtEnv is the three ops over a set of named secrets, with a clock.
type jwtEnv struct {
	deps    *jwtDeps
	secrets map[string][]byte
	clock   time.Time
}

func newJWTEnv() *jwtEnv {
	e := &jwtEnv{secrets: map[string][]byte{}, clock: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	e.deps = &jwtDeps{maxTTL: time.Hour, now: func() time.Time { return e.clock }}
	return e
}

// seed stores a fresh 32-byte signing key under name.
func (e *jwtEnv) seed(t *testing.T, name string) ed25519.PublicKey {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	e.secrets[name] = seed
	return ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
}

// call runs one op as the processor would: the WITH meta on the context,
// and the secrets the meta names (and that are set) in the bag.
func (e *jwtEnv) call(t *testing.T, op, meta string) string {
	t.Helper()
	var bag secrets.SecretBag
	refs, err := secrets.ParseRefs(meta)
	if err != nil {
		t.Fatalf("meta: %v", err)
	}
	for _, name := range secrets.DistinctNames(refs) {
		if v, ok := e.secrets[name]; ok {
			bag.Set(name, bytes.Clone(v))
		}
	}
	ctx := operation.WithMeta(secrets.WithBag(context.Background(), &bag), meta)
	var h event.OpsHandlerFunc
	switch op {
	case "txco://jwt/sign":
		h = jwtHandler(e.deps, op, jwtSign, jwtSignDefaultInto)
	case "txco://jwt/jwks":
		h = jwtHandler(e.deps, op, jwtJWKS, jwtJWKSDefaultInto)
	default:
		h = jwtHandler(e.deps, "txco://jwt/verify", jwtVerify, jwtVerifyDefaultInto)
	}
	out, err := h(ctx, op, nil, nil)
	if err != nil {
		t.Fatalf("%s returned an error; a problem comes back in band: %v", op, err)
	}
	return out.Raw
}

func meta(pairs ...any) string {
	m := `{}`
	for i := 0; i+1 < len(pairs); i += 2 {
		k := pairs[i].(string)
		if raw, isRaw := pairs[i+1].(json.RawMessage); isRaw {
			m, _ = sjson.SetRaw(m, k, string(raw))
		} else {
			m, _ = sjson.Set(m, k, pairs[i+1])
		}
	}
	return m
}

const issuerKey = "ISSUER_KEY"

func (e *jwtEnv) sign(t *testing.T, claims string, extra ...any) string {
	t.Helper()
	args := append([]any{"secrets.key.secret", issuerKey, "claims", json.RawMessage(claims), "into", "_t"}, extra...)
	return e.call(t, "txco://jwt/sign", meta(args...))
}

func (e *jwtEnv) jwks(t *testing.T) string {
	t.Helper()
	out := e.call(t, "txco://jwt/jwks", meta("secrets.key.secret", issuerKey, "into", "_jwks"))
	return gjson.Get(out, "_jwks").Raw
}

func (e *jwtEnv) verify(t *testing.T, token, jwks string, extra ...any) gjson.Result {
	t.Helper()
	args := append([]any{"token", token, "jwks", json.RawMessage(jwks), "into", "_v"}, extra...)
	return gjson.Get(e.call(t, "txco://jwt/verify", meta(args...)), "_v")
}

// TestJWTSignThenVerify — the round trip: what sign makes, the published key
// set checks, and nothing private is in either.
func TestJWTSignThenVerify(t *testing.T) {
	e := newJWTEnv()
	pub := e.seed(t, issuerKey)

	out := e.sign(t, `{"iss":"https://issuer.example","sub":"app:bakery","aud":"thanks-computer","cnf":{"jkt":"abc"}}`, "ttl", "5m")
	tok := gjson.Get(out, "_t.jwt").String()
	if tok == "" || strings.Count(tok, ".") != 2 {
		t.Fatalf("sign: %s", out)
	}
	wantKID, _ := oidc.KeyThumbprint(pub)
	if gjson.Get(out, "_t.kid").String() != wantKID {
		t.Errorf("kid = %s, want the key's thumbprint %s", gjson.Get(out, "_t.kid"), wantKID)
	}
	if gjson.Get(out, "_t.expires_at").String() != "2026-12-10T12:05:00Z" || len(gjson.Get(out, "_t.jti").String()) < 16 {
		t.Errorf("sign result: %s", out)
	}

	// The header says what it is.
	msg, err := jws.Parse([]byte(tok))
	if err != nil {
		t.Fatal(err)
	}
	hdr := msg.Signatures()[0].ProtectedHeaders()
	if hdr.Algorithm() != jwa.EdDSA || hdr.KeyID() != wantKID || hdr.Type() != "JWT" {
		t.Errorf("header alg=%s kid=%s typ=%s", hdr.Algorithm(), hdr.KeyID(), hdr.Type())
	}

	// The key set: one public key, with the alg and kid a verifier needs,
	// and no private member.
	jwks := e.jwks(t)
	k := gjson.Get(jwks, "keys.0")
	if gjson.Get(jwks, "keys.#").Int() != 1 || k.Get("kty").String() != "OKP" || k.Get("crv").String() != "Ed25519" ||
		k.Get("alg").String() != "EdDSA" || k.Get("use").String() != "sig" || k.Get("kid").String() != wantKID ||
		k.Get("x").String() != base64.RawURLEncoding.EncodeToString(pub) {
		t.Fatalf("jwks: %s", jwks)
	}
	if k.Get("d").Exists() || strings.Contains(jwks, base64.RawURLEncoding.EncodeToString(e.secrets[issuerKey])) {
		t.Fatal("the key set carries private material")
	}

	v := e.verify(t, tok, jwks, "issuer", "https://issuer.example", "audience", "thanks-computer")
	if !v.Get("ok").Bool() || v.Get("reason").Exists() {
		t.Fatalf("verify: %s", v.Raw)
	}
	c := v.Get("claims")
	if c.Get("sub").String() != "app:bakery" || c.Get("cnf.jkt").String() != "abc" ||
		c.Get("exp").Int() != e.clock.Add(5*time.Minute).Unix() || c.Get("iat").Int() != e.clock.Unix() {
		t.Errorf("claims: %s", c.Raw)
	}
}

// TestJWTSignedTokenPassesTheChassisVerifier — the point of the family: a
// stack that signs with these ops is an issuer chassis/oidc accepts, key set
// and all, with no code of its own.
func TestJWTSignedTokenPassesTheChassisVerifier(t *testing.T) {
	e := newJWTEnv()
	e.seed(t, issuerKey)
	e.clock = time.Now() // the verifier reads the real clock
	tok := gjson.Get(e.sign(t, `{"iss":"https://issuer.example","sub":"app:bakery","aud":"thanks-computer"}`), "_t.jwt").String()

	set, err := jwk.Parse([]byte(e.jwks(t)))
	if err != nil {
		t.Fatalf("the published key set does not parse: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v := oidc.NewVerifier(ctx, []oidc.Trust{{Issuer: "https://issuer.example", Audiences: []string{"thanks-computer"}, Keys: set}}, nil)
	claims, verified, err := v.VerifyToken(ctx, tok)
	if err != nil {
		t.Fatalf("chassis/oidc refused a token these ops signed: %v", err)
	}
	if claims.Subject != "app:bakery" || verified.JwtID() == "" || verified.IssuedAt().IsZero() {
		t.Errorf("claims = %+v jti=%q", claims, verified.JwtID())
	}
}

// TestJWTSignOwnsTheTimeClaims — a rule cannot mint a token that never
// expires, backdate one, or choose its id.
func TestJWTSignOwnsTheTimeClaims(t *testing.T) {
	e := newJWTEnv()
	e.seed(t, issuerKey)
	out := e.sign(t, `{"sub":"s","exp":9999999999,"iat":1,"jti":"mine"}`, "ttl", 60)
	tok, err := jwt.ParseInsecure([]byte(gjson.Get(out, "_t.jwt").String()))
	if err != nil {
		t.Fatalf("sign: %s (%v)", out, err)
	}
	if !tok.Expiration().Equal(e.clock.Add(time.Minute)) || !tok.IssuedAt().Equal(e.clock) || tok.JwtID() == "mine" || tok.JwtID() == "" {
		t.Errorf("exp=%s iat=%s jti=%q: the rule's values were kept", tok.Expiration(), tok.IssuedAt(), tok.JwtID())
	}
	// Two tokens, two ids.
	other, _ := jwt.ParseInsecure([]byte(gjson.Get(e.sign(t, `{"sub":"s"}`), "_t.jwt").String()))
	if other.JwtID() == tok.JwtID() {
		t.Error("two tokens share a jti")
	}
	// No ttl: five minutes.
	if got := gjson.Get(e.sign(t, `{"sub":"s"}`), "_t.expires_at").String(); got != "2026-12-10T12:05:00Z" {
		t.Errorf("default ttl: expires_at = %s", got)
	}
}

func TestJWTSignRefusals(t *testing.T) {
	e := newJWTEnv()
	e.seed(t, issuerKey)
	e.secrets["SHORT"] = []byte("too short to be a key")
	big, _ := json.Marshal(map[string]string{"blob": strings.Repeat("x", jwtMaxClaimsBytes)})

	for name, tc := range map[string]struct {
		meta string
		code string
	}{
		"no secret named":   {meta("claims", json.RawMessage(`{}`)), "txco_jwt_invalid_with"},
		"a secret not set":  {meta("secrets.key.secret", "NOPE", "secrets.key.optional", true, "claims", json.RawMessage(`{}`)), "txco_jwt_invalid_with"},
		"a short secret":    {meta("secrets.key.secret", "SHORT", "claims", json.RawMessage(`{}`)), "txco_jwt_invalid_key"},
		"no claims":         {meta("secrets.key.secret", issuerKey), "txco_jwt_invalid_with"},
		"claims a string":   {meta("secrets.key.secret", issuerKey, "claims", "sub=x"), "txco_jwt_invalid_with"},
		"claims an array":   {meta("secrets.key.secret", issuerKey, "claims", json.RawMessage(`["a"]`)), "txco_jwt_invalid_with"},
		"claims too large":  {meta("secrets.key.secret", issuerKey, "claims", json.RawMessage(big)), "txco_jwt_claims_too_large"},
		"aud a number":      {meta("secrets.key.secret", issuerKey, "claims", json.RawMessage(`{"aud":7}`)), "txco_jwt_invalid_claims"},
		"ttl over the node": {meta("secrets.key.secret", issuerKey, "claims", json.RawMessage(`{}`), "ttl", "2h"), "txco_jwt_ttl_too_long"},
		"ttl zero":          {meta("secrets.key.secret", issuerKey, "claims", json.RawMessage(`{}`), "ttl", 0), "txco_jwt_invalid_with"},
		"ttl a word":        {meta("secrets.key.secret", issuerKey, "claims", json.RawMessage(`{}`), "ttl", "soon"), "txco_jwt_invalid_with"},
	} {
		out := e.call(t, "txco://jwt/sign", tc.meta)
		if got := gjson.Get(out, "_jwt.error.code").String(); got != tc.code {
			t.Errorf("%s: %s, want %s", name, out, tc.code)
		}
		if gjson.Get(out, "_jwt.jwt").Exists() {
			t.Errorf("%s: a token was made: %s", name, out)
		}
		// The key never appears in an error.
		if strings.Contains(out, string(e.secrets["SHORT"])) {
			t.Errorf("%s: the secret is in the error: %s", name, out)
		}
	}
}

// TestJWTKeyRotation — the new key signs, the old one is published beside it
// until its tokens expire, and tokens from either verify.
func TestJWTKeyRotation(t *testing.T) {
	e := newJWTEnv()
	e.seed(t, "OLD")
	oldTok := gjson.Get(e.call(t, "txco://jwt/sign", meta("secrets.key.secret", "OLD", "claims", json.RawMessage(`{"sub":"s"}`), "into", "_t")), "_t.jwt").String()
	e.seed(t, "NEW")
	newTok := gjson.Get(e.call(t, "txco://jwt/sign", meta("secrets.key.secret", "NEW", "claims", json.RawMessage(`{"sub":"s"}`), "into", "_t")), "_t.jwt").String()

	both := gjson.Get(e.call(t, "txco://jwt/jwks", meta(
		"secrets.key.secret", "NEW", "secrets.previous.secret", "OLD", "secrets.previous.optional", true, "into", "_jwks")), "_jwks").Raw
	if gjson.Get(both, "keys.#").Int() != 2 {
		t.Fatalf("two slots, %s", both)
	}
	for name, tok := range map[string]string{"old": oldTok, "new": newTok} {
		if v := e.verify(t, tok, both); !v.Get("ok").Bool() {
			t.Errorf("%s key's token against both keys: %s", name, v.Raw)
		}
	}

	// The old secret is dropped: the optional slot is simply empty.
	delete(e.secrets, "OLD")
	one := gjson.Get(e.call(t, "txco://jwt/jwks", meta(
		"secrets.key.secret", "NEW", "secrets.previous.secret", "OLD", "secrets.previous.optional", true, "into", "_jwks")), "_jwks").Raw
	if gjson.Get(one, "keys.#").Int() != 1 {
		t.Fatalf("after the old key was dropped: %s", one)
	}
	if v := e.verify(t, oldTok, one); v.Get("ok").Bool() || v.Get("reason").String() != "unknown_key" {
		t.Errorf("the old key's token after it was dropped: %s", v.Raw)
	}
	// The same key in both slots is published once.
	same := gjson.Get(e.call(t, "txco://jwt/jwks", meta(
		"secrets.key.secret", "NEW", "secrets.previous.secret", "NEW", "into", "_jwks")), "_jwks").Raw
	if gjson.Get(same, "keys.#").Int() != 1 {
		t.Errorf("one key in two slots: %s", same)
	}
}

// TestJWTVerifyRefusals — a token that does not verify is `ok: false` with a
// reason a rule can branch on, never an error and never claims.
func TestJWTVerifyRefusals(t *testing.T) {
	e := newJWTEnv()
	e.seed(t, issuerKey)
	jwks := e.jwks(t)
	good := gjson.Get(e.sign(t, `{"iss":"https://i.example","aud":["a","b"],"sub":"s"}`), "_t.jwt").String()

	stranger := newJWTEnv()
	stranger.seed(t, issuerKey)
	forged := gjson.Get(stranger.sign(t, `{"iss":"https://i.example","sub":"s"}`), "_t.jwt").String()

	// Tampered: the same header and signature over other claims.
	parts := strings.Split(good, ".")
	tampered := parts[0] + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"admin","exp":9999999999}`)) + "." + parts[2]

	// An HS256 token "signed" with the public key, the classic confusion.
	hsKey, _ := jwk.FromRaw([]byte(gjson.Get(jwks, "keys.0.x").String()))
	hsTok := jwt.New()
	_ = hsTok.Set(jwt.ExpirationKey, e.clock.Add(time.Minute))
	hsHdr := jws.NewHeaders()
	_ = hsHdr.Set(jws.KeyIDKey, gjson.Get(jwks, "keys.0.kid").String())
	hs, err := jwt.Sign(hsTok, jwt.WithKey(jwa.HS256, hsKey, jws.WithProtectedHeaders(hsHdr)))
	if err != nil {
		t.Fatal(err)
	}

	check := func(name, token, want string, extra ...any) {
		t.Helper()
		v := e.verify(t, token, jwks, extra...)
		if v.Get("ok").Bool() || v.Get("reason").String() != want || v.Get("claims").Exists() {
			t.Errorf("%s: %s, want ok=false reason=%s and no claims", name, v.Raw, want)
		}
	}
	check("not a token", "hello", "malformed")
	check("an empty token", "", "malformed")
	check("another key, same kid scheme", forged, "unknown_key")
	check("tampered claims", tampered, "signature")
	check("HS256 with the public key", string(hs), "algorithm")
	check("another issuer", good, "issuer", "issuer", "https://other.example")
	check("another audience", good, "audience", "audience", "c")

	// One of several audiences is enough.
	if v := e.verify(t, good, jwks, "audience", "b"); !v.Get("ok").Bool() {
		t.Errorf("second audience: %s", v.Raw)
	}
	// Late, by more than the skew.
	e.clock = e.clock.Add(5*time.Minute + jwtVerifySkew - time.Second)
	if v := e.verify(t, good, jwks); !v.Get("ok").Bool() {
		t.Errorf("inside the skew: %s", v.Raw)
	}
	e.clock = e.clock.Add(2 * time.Second)
	check("expired", good, "expired")
}

// TestJWTVerifyOtherIssuers — verify is not only for tokens sign made: an
// RS256 token from elsewhere checks against that issuer's key set, with or
// without `alg` on the key, and a token with no expiry is refused.
func TestJWTVerifyOtherIssuers(t *testing.T) {
	e := newJWTEnv()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := jwk.FromRaw(&rsaKey.PublicKey)
	_ = pub.Set(jwk.KeyIDKey, "r1") // no alg: many issuers publish keys this way
	set := jwk.NewSet()
	_ = set.AddKey(pub)
	jwksJSON, _ := json.Marshal(set)

	mint := func(edit func(jwt.Token)) string {
		tok := jwt.New()
		_ = tok.Set(jwt.SubjectKey, "u1")
		_ = tok.Set(jwt.ExpirationKey, e.clock.Add(time.Minute))
		if edit != nil {
			edit(tok)
		}
		priv, _ := jwk.FromRaw(rsaKey)
		hdr := jws.NewHeaders()
		_ = hdr.Set(jws.KeyIDKey, "r1")
		b, err := jwt.Sign(tok, jwt.WithKey(jwa.RS256, priv, jws.WithProtectedHeaders(hdr)))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if v := e.verify(t, mint(nil), string(jwksJSON)); !v.Get("ok").Bool() || v.Get("claims.sub").String() != "u1" {
		t.Fatalf("RS256 from another issuer: %s", v.Raw)
	}
	// The key set may arrive as a string (a fetched body) as well as an object.
	args := meta("token", mint(nil), "jwks", string(jwksJSON), "into", "_v")
	if v := gjson.Get(e.call(t, "txco://jwt/verify", args), "_v"); !v.Get("ok").Bool() {
		t.Errorf("jwks as a string: %s", v.Raw)
	}
	if v := e.verify(t, mint(func(tok jwt.Token) { _ = tok.Remove(jwt.ExpirationKey) }), string(jwksJSON)); v.Get("reason").String() != "no_exp" {
		t.Errorf("no exp: %s", v.Raw)
	}
	if v := e.verify(t, mint(func(tok jwt.Token) { _ = tok.Set(jwt.NotBeforeKey, e.clock.Add(time.Hour)) }), string(jwksJSON)); v.Get("reason").String() != "not_yet_valid" {
		t.Errorf("nbf in the future: %s", v.Raw)
	}

	// A broken CALL is the author's, and is an error in band.
	for name, m := range map[string]string{
		"no jwks":       meta("token", "a.b.c", "into", "_v"),
		"jwks not keys": meta("token", "a.b.c", "jwks", json.RawMessage(`{"keys":[]}`), "into", "_v"),
		"jwks nonsense": meta("token", "a.b.c", "jwks", "nope", "into", "_v"),
	} {
		out := e.call(t, "txco://jwt/verify", m)
		if gjson.Get(out, "_v.error.code").String() != "txco_jwt_invalid_with" || gjson.Get(out, "_v.ok").Exists() {
			t.Errorf("%s: %s", name, out)
		}
	}
}

// TestJWTOpsAnswerOnlyToTheirNames — dispatch is by longest prefix, so
// txco://jwt/sign/anything would reach the sign handler. It refuses.
func TestJWTOpsAnswerOnlyToTheirNames(t *testing.T) {
	e := newJWTEnv()
	e.seed(t, issuerKey)
	var bag secrets.SecretBag
	bag.Set(issuerKey, bytes.Clone(e.secrets[issuerKey]))
	m := meta("secrets.key.secret", issuerKey, "claims", json.RawMessage(`{"sub":"s"}`))
	ctx := operation.WithMeta(secrets.WithBag(context.Background(), &bag), m)
	out, err := jwtHandler(e.deps, "txco://jwt/sign", jwtSign, jwtSignDefaultInto)(ctx, "txco://jwt/sign/extra", nil, nil)
	if err != nil || gjson.Get(out.Raw, "_jwt.error.code").String() != "txco_jwt_unknown_op" || gjson.Get(out.Raw, "_jwt.jwt").Exists() {
		t.Fatalf("a longer name was answered: %s err=%v", out.Raw, err)
	}
}
