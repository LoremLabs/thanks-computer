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
	"regexp"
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

	// JWKSURI, when set, is where the issuer's keys are, and no discovery
	// document is read. It is an operator's to set, like Issuer.
	JWKSURI string
	// LegacyJWKS falls back to <issuer>/jwks when discovery fails, for an
	// issuer that serves its keys there and no discovery document.
	LegacyJWKS bool
	// AnyAudience accepts a token whatever its aud. It exists for the one
	// operator setting that may name an issuer and no audience
	// (--cloud-oauth-issuer); a list of issuers never sets it.
	AnyAudience bool
	// Keys, when set, is the issuer's key set, and nothing is fetched.
	Keys jwk.Set
}

// Lookup resolves an issuer when a token names it: the Trust to verify the
// token under, or false for an issuer that is not trusted. issuer arrives
// with no trailing slash and comes from an unverified token, so a Lookup
// only ever selects among issuers an operator listed. An error means the
// list could not be read, and the token is refused.
type Lookup func(ctx context.Context, issuer string) (Trust, bool, error)

// ParseTrust reads `ISSUER=AUD[|AUD…]` entries, as a node flag carries
// them (`https://id.example.com=chat-app`). Blank entries are skipped. An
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

// NormalizeIssuer is the check an operator-supplied issuer must pass before
// it is trusted: a URL with no query, fragment or credentials, over https,
// or over http only on a loopback address. It returns the issuer with no
// trailing slash, which is the form a Trust and a Lookup carry.
func NormalizeIssuer(raw string) (string, error) { return normalizeIssuer(raw) }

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
// on: who issued it, whom it names, which of this node's audiences it was
// for, and which of the subject's devices it was issued to. No email or
// profile claims: those are personal data a protocol head has no use for.
type Claims struct {
	Issuer   string
	Subject  string
	Audience string // the trusted audience the token names
	Expiry   time.Time
	// Device is the token's device_id claim: which of the subject's
	// devices the issuer gave it to, so one device can be told from
	// another and signed out alone. Empty when the token has none. A
	// device_id that isn't one (ValidDevice) refuses the token.
	Device string
}

// DeviceClaim is the claim that names a token's device.
const DeviceClaim = "device_id"

var deviceID = regexp.MustCompile(`^[0-9a-z_-]{16,64}$`)

// ValidDevice reports whether s is a device's id: 16 to 64 of 0-9, a-z, _
// and -, so it can stand in a key or an IRC parameter as it is.
func ValidDevice(s string) bool { return deviceID.MatchString(s) }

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
	ctx   context.Context
	hc    *http.Client
	cache *jwk.Cache
	now   func() time.Time

	// lookup, when set, resolves issuers at verification time; issuers then
	// holds only the key state of the ones seen. Otherwise issuers is the
	// fixed list from NewVerifier.
	lookup Lookup

	mu      sync.Mutex // guards issuers when lookup is set
	issuers map[string]*issuer
}

// issuer is one trusted issuer as a token is verified under it: the Trust
// in force, and the key state, which outlives a change of audiences.
type issuer struct {
	trust Trust
	keys  *keyState
}

type keyState struct {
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
		v.issuers[t.Issuer] = &issuer{trust: t, keys: &keyState{}}
	}
	return v
}

// NewLookupVerifier verifies tokens from whichever issuers lookup trusts
// at the moment a token arrives, so the list can change while the node
// runs. Key sets are cached per issuer as for NewVerifier, and fetched
// again when an issuer's key source changes.
func NewLookupVerifier(ctx context.Context, lookup Lookup, hc *http.Client) *Verifier {
	v := NewVerifier(ctx, nil, hc)
	v.lookup = lookup
	return v
}

// Trusts reports how many issuers a NewVerifier verifier accepts; 0 means
// it refuses everything. A NewLookupVerifier verifier reports 0: its list
// is its Lookup's to count.
func (v *Verifier) Trusts() int {
	if v.lookup != nil {
		return 0
	}
	return len(v.issuers)
}

// resolve returns the issuer entry a token naming iss is verified under.
func (v *Verifier) resolve(ctx context.Context, iss string) (*issuer, error) {
	key := strings.TrimRight(iss, "/")
	if v.lookup == nil {
		e, ok := v.issuers[key]
		if !ok {
			return nil, ErrUntrustedIssuer
		}
		return e, nil
	}
	t, ok, err := v.lookup(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("%w: issuer list unavailable", ErrKeys)
	}
	if !ok {
		return nil, ErrUntrustedIssuer
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	cur, seen := v.issuers[t.Issuer]
	if seen && cur.trust.JWKSURI == t.JWKSURI && cur.trust.LegacyJWKS == t.LegacyJWKS && cur.trust.Keys == t.Keys {
		// The same key source: keep its fetched keys, under the audiences
		// the list names now.
		e := &issuer{trust: t, keys: cur.keys}
		v.issuers[t.Issuer] = e
		return e, nil
	}
	e := &issuer{trust: t, keys: &keyState{}}
	v.issuers[t.Issuer] = e
	return e, nil
}

// Verify checks raw and returns its claims. Every failure wraps one of the
// Err values above.
func (v *Verifier) Verify(ctx context.Context, raw string) (Claims, error) {
	c, _, err := v.VerifyToken(ctx, raw)
	return c, err
}

// VerifyToken is Verify for a caller that also acts on the token's other
// claims, and it returns the verified token beside them. Nothing in the
// token is to be trusted when err is not nil. A caller that logs or stores
// anything from the token answers for what is in it: an id_token may carry
// personal data, which is why Claims leaves it out.
func (v *Verifier) VerifyToken(ctx context.Context, raw string) (Claims, jwt.Token, error) {
	if raw == "" || len(raw) > MaxTokenBytes {
		return Claims{}, nil, ErrMalformed
	}
	// Read iss and kid unverified, only to pick the issuer and key: nothing
	// is trusted until the signature checks.
	peek, err := jwt.ParseInsecure([]byte(raw))
	if err != nil {
		return Claims{}, nil, ErrMalformed
	}
	iss, err := v.resolve(ctx, peek.Issuer())
	if err != nil {
		return Claims{}, nil, err
	}
	if peek.Issuer() != iss.trust.Issuer {
		return Claims{}, nil, ErrUntrustedIssuer
	}
	msg, err := jws.Parse([]byte(raw))
	if err != nil || len(msg.Signatures()) != 1 {
		return Claims{}, nil, ErrMalformed
	}
	kid := msg.Signatures()[0].ProtectedHeaders().KeyID()
	if kid == "" {
		return Claims{}, nil, fmt.Errorf("%w: no kid", ErrInvalid)
	}
	set, err := v.keys(ctx, iss, kid)
	if err != nil {
		return Claims{}, nil, err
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
		return Claims{}, nil, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	aud := ""
	for _, want := range iss.trust.Audiences {
		for _, got := range tok.Audience() {
			if got == want {
				aud = want
			}
		}
	}
	if aud == "" && !iss.trust.AnyAudience {
		return Claims{}, nil, ErrAudience
	}
	device := ""
	if v, ok := tok.Get(DeviceClaim); ok {
		if device, _ = v.(string); !ValidDevice(device) {
			return Claims{}, nil, fmt.Errorf("%w: its %s is not a device's id", ErrInvalid, DeviceClaim)
		}
	}
	return Claims{Issuer: iss.trust.Issuer, Subject: tok.Subject(), Audience: aud, Expiry: tok.Expiration(), Device: device}, tok, nil
}

// keys returns iss's key set, discovering it on first use and refreshing
// it once when kid is missing from it.
func (v *Verifier) keys(ctx context.Context, iss *issuer, kid string) (jwk.Set, error) {
	if iss.trust.Keys != nil {
		return iss.trust.Keys, nil
	}
	ks := iss.keys
	ks.mu.Lock()
	defer ks.mu.Unlock()
	if ks.set == nil {
		if !ks.triedAt.IsZero() && v.now().Sub(ks.triedAt) < retryAfter {
			return nil, fmt.Errorf("%w: discovery failed recently", ErrKeys)
		}
		uri, err := iss.trust.JWKSURI, error(nil)
		if uri == "" {
			uri, err = DiscoverJWKS(ctx, v.hc, iss.trust.Issuer)
			if err != nil && iss.trust.LegacyJWKS {
				uri, err = iss.trust.Issuer+"/jwks", nil
			}
		}
		if err == nil {
			err = v.cache.Register(uri, jwk.WithHTTPClient(v.hc), jwk.WithMinRefreshInterval(15*time.Minute))
		}
		if err == nil {
			// The first fetch, now: a set that can't load is a failed
			// discovery, retried later, not a cached empty set.
			_, err = v.cache.Refresh(ctx, uri)
		}
		if err != nil {
			ks.triedAt = v.now()
			return nil, fmt.Errorf("%w: %s", ErrKeys, err.Error())
		}
		ks.jwksURI, ks.set, ks.refreshedAt = uri, jwk.NewCachedSet(v.cache, uri), v.now()
	}
	if _, ok := ks.set.LookupKeyID(kid); !ok && v.now().Sub(ks.refreshedAt) >= retryAfter {
		ks.refreshedAt = v.now()
		// A failed refresh leaves the cached set; the signature check then
		// fails on the unknown kid, which is the right answer.
		_, _ = v.cache.Refresh(ctx, ks.jwksURI)
	}
	return ks.set, nil
}

// CheckJWKSURI is the rule a key-set address must pass, whether an operator
// gave it or a discovery document did: https, or http on a loopback address
// when the issuer itself is an http one.
func CheckJWKSURI(issuer, uri string) error {
	u, err := url.Parse(uri)
	if err != nil || u.Host == "" {
		return errors.New("no usable jwks_uri")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !strings.HasPrefix(issuer, "http://") || !isLoopback(u.Hostname())) {
		return fmt.Errorf("jwks_uri %s is not https", uri)
	}
	return nil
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
	if err := CheckJWKSURI(issuer, doc.JwksURI); err != nil {
		return "", fmt.Errorf("discovery: %w", err)
	}
	return doc.JwksURI, nil
}
