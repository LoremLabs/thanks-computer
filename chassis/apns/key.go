package apns

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strings"
	"time"
)

// ParseKey reads an Apple push key: the .p8 file as Apple issues it (a PEM
// PRIVATE KEY block), or its base64 body on one line. Either must be
// PKCS#8 holding an EC P-256 key. An error never quotes the value.
func ParseKey(b []byte) (*ecdsa.PrivateKey, error) {
	s := strings.TrimSpace(string(b))
	var der []byte
	if strings.HasPrefix(s, "-----BEGIN") {
		blk, _ := pem.Decode([]byte(s))
		switch {
		case blk == nil:
			return nil, errors.New("its PEM block does not parse")
		case blk.Type != "PRIVATE KEY":
			return nil, errors.New("an Apple push key is a PEM PRIVATE KEY block, as the .p8 file holds")
		}
		der = blk.Bytes
	} else {
		var err error
		der, err = base64.StdEncoding.DecodeString(strings.Join(strings.Fields(s), ""))
		if err != nil {
			return nil, errors.New("it is neither the .p8 file nor its base64 body")
		}
	}
	k, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, errors.New("it is not a PKCS#8 private key, as an Apple push key is")
	}
	ec, ok := k.(*ecdsa.PrivateKey)
	if !ok || ec.Curve != elliptic.P256() {
		return nil, errors.New("it is not an EC P-256 key, as an Apple push key is")
	}
	return ec, nil
}

// fingerprint names a key's bytes without holding them: a pool made with
// one key is never used with another.
func fingerprint(b []byte) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(string(b))))
	return hex.EncodeToString(sum[:16])
}

// signToken makes Apple's provider token: a JWS, header {alg: ES256, kid},
// claims {iss: team, iat}, signed with the fixed-width R‖S signature JWS
// uses (RFC 7518 §3.4), not ASN.1.
func signToken(key *ecdsa.PrivateKey, kid, team string, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	hdr, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": kid})
	claims, _ := json.Marshal(map[string]any{"iss": team, "iat": now.Unix()})
	signing := enc.EncodeToString(hdr) + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signing + "." + enc.EncodeToString(sig), nil
}
