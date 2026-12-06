// Package oidc verifies OpenID Connect id_tokens from issuers the node
// operator listed, for the audiences listed with them. It is the check a
// protocol head runs on a token a client presents as its password (the
// irc handler's SASL PLAIN), so it fails closed throughout:
//
//   - An issuer not on the list is refused before any network request:
//     the node never fetches keys from a URL a client chose.
//   - Every trusted issuer names the audiences it is trusted for. A
//     token genuinely signed by a trusted issuer but meant for another
//     application is refused here, not left to a tenant's rules.
//   - exp and sub are required; a signature must match a key the
//     issuer publishes under the token's kid.
//
// A raw token is a bearer secret. Nothing here logs one or puts one in an
// error, and callers must not either.
package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jws"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

// MaxTokenBytes bounds a token before any parsing: an id_token is a few
// KiB, and a client's password field is not a place for megabytes.
const MaxTokenBytes = 16 << 10

// Trust is one issuer this node accepts id_tokens from, and the audiences
// (OAuth client ids) it accepts them for. A token must name at least one.
type Trust struct {
	Issuer    string
	Audiences []string
}

// ParseTrust reads `ISSUER=AUD[|AUD…]` entries, as a node flag carries
// them (`https://auth.ident.agency=pause`). Blank entries are skipped. An
// issuer must be https, or http on a loopback address for a development
// issuer; an entry without an audience is an error, not "any audience".
func ParseTrust(entries []string) ([]Trust, error) {
	var out []Trust
	seen := map[string]bool{}
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		// An issuer has no query or fragment (OIDC Discovery §3), so it
		// has no "=": the first one ends it.
		iss, auds, ok := strings.Cut(e, "=")
		if !ok {
			return nil, fmt.Errorf("oidc: %q names no audience (want ISSUER=AUDIENCE)", e)
		}
		iss, err := normalizeIssuer(iss)
		if err != nil {
			return nil, err
		}
		if seen[iss] {
			return nil, fmt.Errorf("oidc: issuer %s listed twice", iss)
		}
		seen[iss] = true
		t := Trust{Issuer: iss}
		for _, a := range strings.Split(auds, "|") {
			if a = strings.TrimSpace(a); a != "" {
				t.Audiences = append(t.Audiences, a)
			}
		}
		if len(t.Audiences) == 0 {
			return nil, fmt.Errorf("oidc: issuer %s names no audience", iss)
		}
		out = append(out, t)
	}
	return out, nil
}

func normalizeIssuer(raw string) (string, error) {
	iss := strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(iss)
	if err != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", fmt.Errorf("oidc: issuer %q is not a URL without query, fragment or credentials", raw)
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && isLoopback(u.Hostname()):
	default:
		return "", fmt.Errorf("oidc: issuer %s must be https (http only on a loopback address)", iss)
	}
	return iss, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Claims is what a verified token says, and only what a caller should act
// on: who issued it, whom it names, and which of this node's audiences it
// was for. No email or profile claims: those are personal data a protocol
// head has no use for.
type Claims struct {
	Issuer   string
	Subject  string
	Audience string // the trusted audience the token names
	Expiry   time.Time
}

// Errors Verify wraps. None of them carries any of the token.
var (
	ErrMalformed       = errors.New("oidc: not a well-formed id_token")
	ErrUntrustedIssuer = errors.New("oidc: issuer not trusted")
	ErrAudience        = errors.New("oidc: token is not for an accepted audience")
	ErrInvalid         = errors.New("oidc: token did not verify")
	ErrKeys            = errors.New("oidc: issuer keys unavailable")
)

// Verifier checks id_tokens against the trusted issuers. Keys are fetched
// lazily, on the first token from each issuer, so a node starts while an
// issuer is unreachable; they are cached and refreshed in the background,
// and fetched again (at most once a minute) when a token names a key id
// the cached set lacks, which is what a key rotation looks like.
type Verifier struct {
	ctx     context.Context
	hc      *http.Client
	cache   *jwk.Cache
	issuers map[string]*issuer
	now     func() time.Time
}

type issuer struct {
	trust Trust

	mu          sync.Mutex
	jwksURI     string // "" until discovered
	set         jwk.Set
	triedAt     time.Time // last discovery attempt that failed
	refreshedAt time.Time // last on-demand refresh
}

// retryAfter spaces failed discoveries and on-demand refreshes, so a
// stream of bad tokens can't turn the node into a client hammering the
// issuer.
const retryAfter = time.Minute

// skew is the leeway on exp, nbf and iat for clocks that disagree.
const skew = 30 * time.Second

// NewVerifier verifies tokens from trusts. ctx bounds the background key
// refreshes; hc nil means a client with a 10 s timeout.
func NewVerifier(ctx context.Context, trusts []Trust, hc *http.Client) *Verifier {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	v := &Verifier{
		ctx: ctx, hc: hc, cache: jwk.NewCache(ctx),
		issuers: map[string]*issuer{}, now: time.Now,
	}
	for _, t := range trusts {
		v.issuers[t.Issuer] = &issuer{trust: t}
	}
	return v
}

// Trusts reports how many issuers the verifier accepts; 0 means it
// refuses everything.
func (v *Verifier) Trusts() int { return len(v.issuers) }

// Verify checks raw and returns its claims. Every failure wraps one of the
// Err values above.
func (v *Verifier) Verify(ctx context.Context, raw string) (Claims, error) {
	if raw == "" || len(raw) > MaxTokenBytes {
		return Claims{}, ErrMalformed
	}
	// Read iss and kid unverified, only to pick the issuer and key: nothing
	// is trusted until the signature checks.
	peek, err := jwt.ParseInsecure([]byte(raw))
	if err != nil {
		return Claims{}, ErrMalformed
	}
	iss, ok := v.issuers[strings.TrimRight(peek.Issuer(), "/")]
	if !ok || peek.Issuer() != iss.trust.Issuer {
		return Claims{}, ErrUntrustedIssuer
	}
	msg, err := jws.Parse([]byte(raw))
	if err != nil || len(msg.Signatures()) != 1 {
		return Claims{}, ErrMalformed
	}
	kid := msg.Signatures()[0].ProtectedHeaders().KeyID()
	if kid == "" {
		return Claims{}, fmt.Errorf("%w: no kid", ErrInvalid)
	}
	set, err := v.keys(ctx, iss, kid)
	if err != nil {
		return Claims{}, err
	}
	tok, err := jwt.Parse([]byte(raw),
		jwt.WithContext(ctx),
		jwt.WithKeySet(set),
		jwt.WithValidate(true),
		jwt.WithClock(jwt.ClockFunc(v.now)),
		jwt.WithAcceptableSkew(skew),
		jwt.WithIssuer(iss.trust.Issuer),
		jwt.WithRequiredClaim(jwt.ExpirationKey),
		jwt.WithRequiredClaim(jwt.SubjectKey),
	)
	if err != nil {
		// jwx names the failed check ("exp" not satisfied, could not
		// verify message…), never the token's content.
		return Claims{}, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	aud := ""
	for _, want := range iss.trust.Audiences {
		for _, got := range tok.Audience() {
			if got == want {
				aud = want
			}
		}
	}
	if aud == "" {
		return Claims{}, ErrAudience
	}
	return Claims{Issuer: iss.trust.Issuer, Subject: tok.Subject(), Audience: aud, Expiry: tok.Expiration()}, nil
}

// keys returns iss's key set, discovering it on first use and refreshing
// it once when kid is missing from it.
func (v *Verifier) keys(ctx context.Context, iss *issuer, kid string) (jwk.Set, error) {
	iss.mu.Lock()
	defer iss.mu.Unlock()
	if iss.set == nil {
		if !iss.triedAt.IsZero() && v.now().Sub(iss.triedAt) < retryAfter {
			return nil, fmt.Errorf("%w: discovery failed recently", ErrKeys)
		}
		uri, err := DiscoverJWKS(ctx, v.hc, iss.trust.Issuer)
		if err == nil {
			err = v.cache.Register(uri, jwk.WithHTTPClient(v.hc), jwk.WithMinRefreshInterval(15*time.Minute))
		}
		if err == nil {
			// The first fetch, now: a set that can't load is a failed
			// discovery, retried later, not a cached empty set.
			_, err = v.cache.Refresh(ctx, uri)
		}
		if err != nil {
			iss.triedAt = v.now()
			return nil, fmt.Errorf("%w: %s", ErrKeys, err.Error())
		}
		iss.jwksURI, iss.set, iss.refreshedAt = uri, jwk.NewCachedSet(v.cache, uri), v.now()
	}
	if _, ok := iss.set.LookupKeyID(kid); !ok && v.now().Sub(iss.refreshedAt) >= retryAfter {
		iss.refreshedAt = v.now()
		// A failed refresh leaves the cached set; the signature check then
		// fails on the unknown kid, which is the right answer.
		_, _ = v.cache.Refresh(ctx, iss.jwksURI)
	}
	return iss.set, nil
}

// DiscoverJWKS reads issuer's discovery document for its jwks_uri. The
// document must name the same issuer (OIDC Discovery §4.3), and the keys
// must be served over https unless the issuer itself is a loopback http
// one.
func DiscoverJWKS(ctx context.Context, hc *http.Client, issuer string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("discovery: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("discovery: %s", resp.Status)
	}
	var doc struct {
		Issuer  string `json:"issuer"`
		JwksURI string `json:"jwks_uri"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return "", fmt.Errorf("discovery: %w", err)
	}
	if strings.TrimRight(doc.Issuer, "/") != strings.TrimRight(issuer, "/") {
		return "", fmt.Errorf("discovery: document names issuer %q", doc.Issuer)
	}
	u, err := url.Parse(doc.JwksURI)
	if err != nil || u.Host == "" {
		return "", errors.New("discovery: no usable jwks_uri")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !strings.HasPrefix(issuer, "http://") || !isLoopback(u.Hostname())) {
		return "", fmt.Errorf("discovery: jwks_uri %s is not https", doc.JwksURI)
	}
	return doc.JwksURI, nil
}
