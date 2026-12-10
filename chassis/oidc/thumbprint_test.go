package oidc

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"testing"
)

// TestKeyThumbprintIsRFC7638 — the value is the hash of the canonical JWK,
// so a platform in any language can compute the claim itself. RFC 8037
// appendix A.3 gives this key and its thumbprint.
func TestKeyThumbprintIsRFC7638(t *testing.T) {
	x := "11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo"
	pub, err := base64.RawURLEncoding.DecodeString(x)
	if err != nil {
		t.Fatal(err)
	}
	got, err := KeyThumbprint(ed25519.PublicKey(pub))
	if err != nil {
		t.Fatal(err)
	}
	if want := "kPrK_qmxVWaYVA9wwBF6Iuo3vVzz7TxHCTwXBygrS4k"; got != want {
		t.Errorf("thumbprint = %s, want %s (RFC 8037 A.3)", got, want)
	}
	// And it is exactly the canonical form's hash, members in order.
	sum := sha256.Sum256([]byte(`{"crv":"Ed25519","kty":"OKP","x":"` + x + `"}`))
	if want := base64.RawURLEncoding.EncodeToString(sum[:]); got != want {
		t.Errorf("thumbprint = %s, want the canonical JWK's hash %s", got, want)
	}
	if _, err := KeyThumbprint(ed25519.PublicKey(pub[:16])); err == nil {
		t.Error("a short key got a thumbprint")
	}
}
