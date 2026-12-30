package cloud

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

// signingKey returns a new RSA key with the kid every test token names.
func signingKey(t *testing.T) jwk.Key {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	key, err := jwk.FromRaw(priv)
	if err != nil {
		t.Fatal(err)
	}
	_ = key.Set(jwk.KeyIDKey, "key-1")
	_ = key.Set(jwk.AlgorithmKey, jwa.RS256)
	return key
}

// A sign-in is checked within moments of the token being issued, so a clock
// slightly behind the issuer's must not refuse it — and the leeway must not
// become a way around the time checks or the signature.
func TestVerifyIDTokenClockSkew(t *testing.T) {
	key := signingKey(t)
	pub, err := key.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	set := jwk.NewSet()
	_ = set.AddKey(pub)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(set)
	}))
	defer srv.Close()

	tests := []struct {
		name     string
		iat, exp time.Duration // from now
		key      jwk.Key
		ok       bool
	}{
		{"clocks agree", 0, time.Hour, key, true},
		{"our clock a little behind", 5 * time.Second, time.Hour, key, true},
		{"our clock far behind", 2 * time.Minute, time.Hour, key, false},
		{"our clock a little ahead", -time.Hour, -5 * time.Second, key, true},
		{"expired", -time.Hour, -2 * time.Minute, key, false},
		{"another key", 0, time.Hour, signingKey(t), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			tok, err := jwt.NewBuilder().Subject("u1").Claim("email", "ann@example.org").
				IssuedAt(now.Add(tc.iat)).Expiration(now.Add(tc.exp)).Build()
			if err != nil {
				t.Fatal(err)
			}
			raw, err := jwt.Sign(tok, jwt.WithKey(jwa.RS256, tc.key))
			if err != nil {
				t.Fatal(err)
			}
			sub, email, err := verifyIDToken(context.Background(), srv.Client(), srv.URL, string(raw))
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok = %v", err, tc.ok)
			}
			if tc.ok && (sub != "u1" || email != "ann@example.org") {
				t.Errorf("got %q, %q", sub, email)
			}
		})
	}
}
