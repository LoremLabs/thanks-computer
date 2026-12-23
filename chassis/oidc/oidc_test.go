package oidc

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jws"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

// testIssuer is an OIDC issuer on loopback http that signs with a key it
// can rotate, and counts every request made to it.
type testIssuer struct {
	*httptest.Server
	requests atomic.Int32

	mu   sync.Mutex
	key  *rsa.PrivateKey
	kid  string
	keys []jwk.Key // published
}

func newTestIssuer(t *testing.T) *testIssuer {
	t.Helper()
	iss := &testIssuer{}
	iss.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		iss.requests.Add(1)
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": iss.URL, "jwks_uri": iss.URL + "/jwks"})
		case "/jwks":
			iss.mu.Lock()
			set := jwk.NewSet()
			for _, k := range iss.keys {
				_ = set.AddKey(k)
			}
			iss.mu.Unlock()
			_ = json.NewEncoder(w).Encode(set)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(iss.Close)
	iss.rotate(t, "k1")
	return iss
}

// rotate signs with a new key from now on, and publishes it beside the
// old ones.
func (iss *testIssuer) rotate(t *testing.T, kid string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := jwk.FromRaw(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	_ = pub.Set(jwk.KeyIDKey, kid)
	_ = pub.Set(jwk.AlgorithmKey, jwa.RS256)
	_ = pub.Set(jwk.KeyUsageKey, "sig")
	iss.mu.Lock()
	iss.key, iss.kid, iss.keys = key, kid, append(iss.keys, pub)
	iss.mu.Unlock()
}

// sign makes a token; edit adjusts the claims before signing.
func (iss *testIssuer) sign(t *testing.T, edit func(jwt.Token)) string {
	t.Helper()
	tok := jwt.New()
	_ = tok.Set(jwt.IssuerKey, iss.URL)
	_ = tok.Set(jwt.SubjectKey, "user-1")
	_ = tok.Set(jwt.AudienceKey, []string{"chat-app"})
	_ = tok.Set(jwt.ExpirationKey, time.Now().Add(time.Hour))
	_ = tok.Set(jwt.IssuedAtKey, time.Now())
	if edit != nil {
		edit(tok)
	}
	iss.mu.Lock()
	key, kid := iss.key, iss.kid
	iss.mu.Unlock()
	priv, err := jwk.FromRaw(key)
	if err != nil {
		t.Fatal(err)
	}
	_ = priv.Set(jwk.KeyIDKey, kid)
	hdr := jws.NewHeaders()
	_ = hdr.Set(jws.KeyIDKey, kid)
	b, err := jwt.Sign(tok, jwt.WithKey(jwa.RS256, priv, jws.WithProtectedHeaders(hdr)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func verifierFor(t *testing.T, entries ...string) *Verifier {
	t.Helper()
	trusts, err := ParseTrust(entries)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return NewVerifier(ctx, trusts, nil)
}

func TestVerifyAcceptsATrustedToken(t *testing.T) {
	iss := newTestIssuer(t)
	v := verifierFor(t, iss.URL+"=other|chat-app")
	c, err := v.Verify(context.Background(), iss.sign(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Issuer != iss.URL || c.Subject != "user-1" || c.Audience != "chat-app" || c.Expiry.IsZero() {
		t.Errorf("claims = %+v", c)
	}
}

// TestVerifyNamesTheDevice — a token's device_id is its Claims' Device;
// one without is a sign-in as before, and one whose device_id is anything
// but a device's id is refused.
func TestVerifyNamesTheDevice(t *testing.T) {
	iss := newTestIssuer(t)
	v := verifierFor(t, iss.URL+"=chat-app")
	with := func(d any) string {
		return iss.sign(t, func(tok jwt.Token) { _ = tok.Set(DeviceClaim, d) })
	}
	c, err := v.Verify(context.Background(), with("0123456789abcdef"))
	if err != nil || c.Device != "0123456789abcdef" {
		t.Fatalf("Verify = %+v, %v; want the device", c, err)
	}
	if c, err := v.Verify(context.Background(), iss.sign(t, nil)); err != nil || c.Device != "" {
		t.Fatalf("Verify of no device_id = %+v, %v; want no device", c, err)
	}
	for _, bad := range []any{"", "short", "0123456789ABCDEF", "0123456789abcdef 1", strings.Repeat("a", 65), 1234567890123456, true} {
		if _, err := v.Verify(context.Background(), with(bad)); !errors.Is(err, ErrInvalid) {
			t.Errorf("Verify of device_id %#v: err = %v, want ErrInvalid", bad, err)
		}
	}
}

// TestVerifyRefusesAnotherAudience — a token the trusted issuer really
// signed, but for another application, is refused by the node: it never
// gets as far as a tenant's rules.
func TestVerifyRefusesAnotherAudience(t *testing.T) {
	iss := newTestIssuer(t)
	v := verifierFor(t, iss.URL+"=chat-app")
	tok := iss.sign(t, func(tok jwt.Token) { _ = tok.Set(jwt.AudienceKey, []string{"someone-else"}) })
	if _, err := v.Verify(context.Background(), tok); !errors.Is(err, ErrAudience) {
		t.Fatalf("err = %v, want ErrAudience", err)
	}
}

// TestVerifyNeverFetchesFromAnUntrustedIssuer — the issuer a token names
// is a client's choice; an unlisted one is refused without a request.
func TestVerifyNeverFetchesFromAnUntrustedIssuer(t *testing.T) {
	trusted, stranger := newTestIssuer(t), newTestIssuer(t)
	v := verifierFor(t, trusted.URL+"=chat-app")
	if _, err := v.Verify(context.Background(), stranger.sign(t, nil)); !errors.Is(err, ErrUntrustedIssuer) {
		t.Fatalf("err = %v, want ErrUntrustedIssuer", err)
	}
	if n := stranger.requests.Load(); n != 0 {
		t.Errorf("the untrusted issuer got %d requests", n)
	}
	// Nor one that only differs by a trailing slash in the token.
	tok := trusted.sign(t, func(tok jwt.Token) { _ = tok.Set(jwt.IssuerKey, trusted.URL+"/") })
	if _, err := v.Verify(context.Background(), tok); !errors.Is(err, ErrUntrustedIssuer) {
		t.Fatalf("err = %v, want ErrUntrustedIssuer", err)
	}
}

func TestVerifyRefusesBadTokens(t *testing.T) {
	iss := newTestIssuer(t)
	other := newTestIssuer(t) // same kid, different key
	v := verifierFor(t, iss.URL+"=chat-app")
	forged := other.sign(t, func(tok jwt.Token) { _ = tok.Set(jwt.IssuerKey, iss.URL) })
	cases := map[string]struct {
		tok  string
		want error
	}{
		"expired":      {iss.sign(t, func(tok jwt.Token) { _ = tok.Set(jwt.ExpirationKey, time.Now().Add(-time.Hour)) }), ErrInvalid},
		"no exp":       {iss.sign(t, func(tok jwt.Token) { _ = tok.Remove(jwt.ExpirationKey) }), ErrInvalid},
		"no sub":       {iss.sign(t, func(tok jwt.Token) { _ = tok.Remove(jwt.SubjectKey) }), ErrInvalid},
		"not yet":      {iss.sign(t, func(tok jwt.Token) { _ = tok.Set(jwt.NotBeforeKey, time.Now().Add(time.Hour)) }), ErrInvalid},
		"forged":       {forged, ErrInvalid},
		"garbage":      {"not.a.token", ErrMalformed},
		"empty":        {"", ErrMalformed},
		"oversized":    {strings.Repeat("a", MaxTokenBytes+1), ErrMalformed},
		"tampered sub": {tamper(t, iss, iss.sign(t, nil)), ErrInvalid},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := v.Verify(context.Background(), tc.tok)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if tc.tok != "" && len(tc.tok) > 20 && strings.Contains(err.Error(), tc.tok[len(tc.tok)-20:]) {
				t.Errorf("the error carries the token: %v", err)
			}
		})
	}
}

// tamper swaps the payload for one naming another subject, keeping the
// header and signature.
func tamper(t *testing.T, iss *testIssuer, tok string) string {
	t.Helper()
	parts := strings.Split(tok, ".")
	other, _ := jwt.NewBuilder().Issuer(iss.URL).Subject("admin").Audience([]string{"chat-app"}).
		Expiration(time.Now().Add(time.Hour)).Build()
	b, _ := json.Marshal(other)
	parts[1] = base64.RawURLEncoding.EncodeToString(b)
	return strings.Join(parts, ".")
}

// TestVerifyFollowsKeyRotation — a token signed with a key the cached set
// lacks fetches the keys again, once.
func TestVerifyFollowsKeyRotation(t *testing.T) {
	iss := newTestIssuer(t)
	v := verifierFor(t, iss.URL+"=chat-app")
	clock := time.Now()
	v.now = func() time.Time { return clock }
	if _, err := v.Verify(context.Background(), iss.sign(t, nil)); err != nil {
		t.Fatal(err)
	}
	iss.rotate(t, "k2")
	clock = clock.Add(2 * retryAfter)
	if _, err := v.Verify(context.Background(), iss.sign(t, nil)); err != nil {
		t.Fatalf("after rotation: %v", err)
	}
	// An unknown kid inside the retry window doesn't fetch again.
	before := iss.requests.Load()
	iss.rotate(t, "k3")
	if _, err := v.Verify(context.Background(), iss.sign(t, nil)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid inside the retry window", err)
	}
	if n := iss.requests.Load() - before; n != 0 {
		t.Errorf("%d requests inside the retry window", n)
	}
}

func TestParseTrust(t *testing.T) {
	good, err := ParseTrust([]string{"https://id.example.com/=chat-app", "  ", "http://127.0.0.1:45480=chat-app|other"})
	if err != nil {
		t.Fatal(err)
	}
	if len(good) != 2 || good[0].Issuer != "https://id.example.com" || len(good[1].Audiences) != 2 {
		t.Errorf("trusts = %+v", good)
	}
	for _, bad := range []string{
		"https://id.example.com",              // no audience
		"https://id.example.com=",             // empty audience
		"https://id.example.com= | ",          // blank audiences
		"http://id.example.com=chat-app",      // plain http, not loopback
		"https://id.example.com?x=1=chat-app", // a query
		"ftp://id.example.com=chat-app",
		"id.example.com=chat-app",
	} {
		if _, err := ParseTrust([]string{bad}); err == nil {
			t.Errorf("ParseTrust(%q) accepted it", bad)
		}
	}
	if _, err := ParseTrust([]string{"https://a.example=x", "https://a.example/=y"}); err == nil {
		t.Error("an issuer listed twice was accepted")
	}
}

func TestDiscoveryMustNameTheSameIssuer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": "https://elsewhere.example", "jwks_uri": "https://elsewhere.example/jwks"})
	}))
	defer srv.Close()
	if _, err := DiscoverJWKS(context.Background(), http.DefaultClient, srv.URL); err == nil {
		t.Fatal("a discovery document naming another issuer was accepted")
	}
}
