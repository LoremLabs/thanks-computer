package oidc

import (
	"crypto"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"

	"github.com/lestrrat-go/jwx/v2/jwk"
)

// KeyThumbprint is the RFC 7638 SHA-256 thumbprint of an Ed25519 public key
// as a JWK, base64url with no padding: the hash of
// {"crv":"Ed25519","kty":"OKP","x":"<key>"}.
//
// It is the one name for a key wherever a token has to name one: the
// `cnf.jkt` claim by which a platform's token says which key it enrolls
// (RFC 7800, as DPoP uses it), the `kid` of a key set, and what
// `txco auth init --thumbprint` prints. Any JOSE library computes the same
// value from the same key.
func KeyThumbprint(pub ed25519.PublicKey) (string, error) {
	if len(pub) != ed25519.PublicKeySize {
		return "", fmt.Errorf("oidc: not an ed25519 public key")
	}
	k, err := jwk.FromRaw(pub)
	if err != nil {
		return "", err
	}
	sum, err := k.Thumbprint(crypto.SHA256)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(sum), nil
}
