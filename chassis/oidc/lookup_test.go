package oidc

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

// list is an issuer list a test can change while a verifier holds it.
type list struct {
	mu     sync.Mutex
	trusts map[string]Trust
	err    error
	asked  []string
}

func (l *list) lookup(_ context.Context, iss string) (Trust, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked = append(l.asked, iss)
	if l.err != nil {
		return Trust{}, false, l.err
	}
	t, ok := l.trusts[iss]
	return t, ok, nil
}

func (l *list) set(t Trust) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.trusts == nil {
		l.trusts = map[string]Trust{}
	}
	l.trusts[t.Issuer] = t
}

func (l *list) drop(iss string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.trusts, iss)
}

func lookupVerifier(t *testing.T, l *list) *Verifier {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return NewLookupVerifier(ctx, l.lookup, nil)
}

// TestLookupDecidesPerToken — the list is read when a token arrives, so an
// issuer added while the node runs is trusted and one removed is not, and
// each issuer's tokens are checked against its own keys.
func TestLookupDecidesPerToken(t *testing.T) {
	a, b := newTestIssuer(t), newTestIssuer(t)
	l := &list{}
	v := lookupVerifier(t, l)
	ctx := context.Background()

	if _, err := v.Verify(ctx, a.sign(t, nil)); !errors.Is(err, ErrUntrustedIssuer) {
		t.Fatalf("before listing: err = %v, want ErrUntrustedIssuer", err)
	}
	if n := a.requests.Load(); n != 0 {
		t.Fatalf("an unlisted issuer got %d requests", n)
	}

	l.set(Trust{Issuer: a.URL, Audiences: []string{"chat-app"}})
	l.set(Trust{Issuer: b.URL, Audiences: []string{"chat-app"}})
	for _, iss := range []*testIssuer{a, b} {
		c, err := v.Verify(ctx, iss.sign(t, nil))
		if err != nil || c.Issuer != iss.URL {
			t.Fatalf("listed issuer %s: claims=%+v err=%v", iss.URL, c, err)
		}
	}
	// b's key does not vouch for a token that says it is a's.
	forged := b.sign(t, func(tok jwt.Token) { _ = tok.Set(jwt.IssuerKey, a.URL) })
	if _, err := v.Verify(ctx, forged); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cross-issuer token: err = %v, want ErrInvalid", err)
	}

	// A changed audience applies to the next token, with no new key fetch.
	before := a.requests.Load()
	l.set(Trust{Issuer: a.URL, Audiences: []string{"someone-else"}})
	if _, err := v.Verify(ctx, a.sign(t, nil)); !errors.Is(err, ErrAudience) {
		t.Fatalf("after the audience changed: err = %v, want ErrAudience", err)
	}
	if n := a.requests.Load() - before; n != 0 {
		t.Errorf("an audience change cost %d requests", n)
	}

	l.drop(b.URL)
	if _, err := v.Verify(ctx, b.sign(t, nil)); !errors.Is(err, ErrUntrustedIssuer) {
		t.Fatalf("after removal: err = %v, want ErrUntrustedIssuer", err)
	}
}

// TestLookupFailureRefuses — a list that cannot be read trusts nobody.
func TestLookupFailureRefuses(t *testing.T) {
	iss := newTestIssuer(t)
	l := &list{err: errors.New("database is down")}
	v := lookupVerifier(t, l)
	if _, err := v.Verify(context.Background(), iss.sign(t, nil)); !errors.Is(err, ErrKeys) {
		t.Fatalf("err = %v, want ErrKeys", err)
	}
	if n := iss.requests.Load(); n != 0 {
		t.Errorf("the issuer got %d requests", n)
	}
}

// TestExplicitJWKSURISkipsDiscovery — with the key address given, the
// discovery document is never read.
func TestExplicitJWKSURISkipsDiscovery(t *testing.T) {
	iss := newTestIssuer(t)
	var discovery int
	keysOnly := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/keys" {
			discovery++
			http.NotFound(w, r)
			return
		}
		// Serve the test issuer's keys from another address.
		resp, err := http.Get(iss.URL + "/jwks")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(keysOnly.Close)

	l := &list{}
	l.set(Trust{Issuer: iss.URL, Audiences: []string{"chat-app"}, JWKSURI: keysOnly.URL + "/keys"})
	v := lookupVerifier(t, l)
	before := iss.requests.Load()
	if _, err := v.Verify(context.Background(), iss.sign(t, nil)); err != nil {
		t.Fatal(err)
	}
	// One request reached the issuer: the proxied key fetch, not discovery.
	if n := iss.requests.Load() - before; n != 1 {
		t.Errorf("the issuer got %d requests, want 1", n)
	}
	if discovery != 0 {
		t.Errorf("%d discovery requests at the key address", discovery)
	}
}

// TestLegacyJWKSFallback — an issuer with no discovery document is read at
// <issuer>/jwks, only when its Trust says so.
func TestLegacyJWKSFallback(t *testing.T) {
	iss := newTestIssuer(t)
	bare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/jwks" {
			http.NotFound(w, r)
			return
		}
		resp, err := http.Get(iss.URL + "/jwks")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(bare.Close)
	tok := iss.sign(t, func(tok jwt.Token) { _ = tok.Set(jwt.IssuerKey, bare.URL) })

	strict := &list{}
	strict.set(Trust{Issuer: bare.URL, Audiences: []string{"chat-app"}})
	if _, err := lookupVerifier(t, strict).Verify(context.Background(), tok); !errors.Is(err, ErrKeys) {
		t.Fatalf("without the fallback: err = %v, want ErrKeys", err)
	}
	legacy := &list{}
	legacy.set(Trust{Issuer: bare.URL, Audiences: []string{"chat-app"}, LegacyJWKS: true})
	if _, err := lookupVerifier(t, legacy).Verify(context.Background(), tok); err != nil {
		t.Fatalf("with the fallback: %v", err)
	}
}

// TestAnyAudienceAndPinnedKeys — the two escapes a single-issuer setting
// needs: no audience named, and a key set handed over with nothing fetched.
func TestAnyAudienceAndPinnedKeys(t *testing.T) {
	iss := newTestIssuer(t)
	set := jwk.NewSet()
	iss.mu.Lock()
	for _, k := range iss.keys {
		_ = set.AddKey(k)
	}
	iss.mu.Unlock()

	l := &list{}
	l.set(Trust{Issuer: "https://pinned.example", AnyAudience: true, Keys: set})
	v := lookupVerifier(t, l)
	tok := iss.sign(t, func(tok jwt.Token) {
		_ = tok.Set(jwt.IssuerKey, "https://pinned.example")
		_ = tok.Remove(jwt.AudienceKey)
	})
	c, err := v.Verify(context.Background(), tok)
	if err != nil || c.Audience != "" || c.Subject != "user-1" {
		t.Fatalf("claims=%+v err=%v", c, err)
	}
	if n := iss.requests.Load(); n != 0 {
		t.Errorf("pinned keys still cost %d requests", n)
	}
	// Without AnyAudience the same token is refused.
	l.set(Trust{Issuer: "https://pinned.example", Audiences: []string{"chat-app"}, Keys: set})
	if _, err := v.Verify(context.Background(), tok); !errors.Is(err, ErrAudience) {
		t.Fatalf("err = %v, want ErrAudience", err)
	}
}

// TestVerifyTokenReturnsTheOtherClaims — a caller that acts on a private
// claim reads it from the verified token, and gets no token on a failure.
func TestVerifyTokenReturnsTheOtherClaims(t *testing.T) {
	iss := newTestIssuer(t)
	v := verifierFor(t, iss.URL+"=chat-app")
	raw := iss.sign(t, func(tok jwt.Token) {
		_ = tok.Set(jwt.JwtIDKey, "id-1")
		_ = tok.Set("cnf", map[string]any{"jkt": "abc"})
	})
	c, tok, err := v.VerifyToken(context.Background(), raw)
	if err != nil || c.Subject != "user-1" {
		t.Fatalf("claims=%+v err=%v", c, err)
	}
	if tok.JwtID() != "id-1" {
		t.Errorf("jti = %q", tok.JwtID())
	}
	cnf, _ := tok.Get("cnf")
	if m, _ := cnf.(map[string]any); m["jkt"] != "abc" {
		t.Errorf("cnf = %#v", cnf)
	}

	bad := iss.sign(t, func(tok jwt.Token) { _ = tok.Set(jwt.AudienceKey, []string{"someone-else"}) })
	if _, tok, err := v.VerifyToken(context.Background(), bad); err == nil || tok != nil {
		t.Fatalf("a refused token came back: tok=%v err=%v", tok, err)
	}
}

func TestCheckJWKSURI(t *testing.T) {
	for _, tc := range []struct {
		issuer, uri string
		ok          bool
	}{
		{"https://i.example", "https://i.example/jwks", true},
		{"https://i.example", "https://elsewhere.example/keys", true},
		{"https://i.example", "http://i.example/jwks", false},
		{"https://i.example", "http://127.0.0.1:9/jwks", false},
		{"http://127.0.0.1:9", "http://127.0.0.1:9/jwks", true},
		{"http://localhost:9", "http://example.com/jwks", false},
		{"https://i.example", "", false},
		{"https://i.example", "/jwks", false},
	} {
		if err := CheckJWKSURI(tc.issuer, tc.uri); (err == nil) != tc.ok {
			t.Errorf("CheckJWKSURI(%q, %q) = %v, want ok=%v", tc.issuer, tc.uri, err, tc.ok)
		}
	}
}
