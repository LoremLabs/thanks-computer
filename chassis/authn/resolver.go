package authn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/apppass"
	"github.com/loremlabs/thanks-computer/chassis/auth/throttle"
)

// The Resolver is the one login path for every head that signs someone in
// with a password: IMAP, CalDAV, CardDAV and WebDAV. Each head still owns
// its protocol — TLS, parsing the credentials, finding the account the
// username names, the account's own status, admission, the tenant match —
// and hands the resolver the part they share:
//
//	username ──binding──▶ principal ──short id──▶ credential ──argon2──▶ verified
//	                                                   │
//	                          scope must cover the door the head opens
//
// One resolver serves all four heads, so they share one login cache and
// one set of throttles. A guess made over CalDAV counts against the same
// budget as one made over IMAP; four heads do not give four times the
// guesses.

// Outcome is how a login ended, for the head's reply and its log line.
type Outcome string

const (
	OutcomeOK Outcome = "ok"
	// OutcomeFailed: an unknown username, a wrong password, a password the
	// chassis never issued (it has no credential id), or a revoked one. The
	// client learns only that it failed.
	OutcomeFailed Outcome = "failed"
	// OutcomeThrottled: over --login-rate for this client IP or principal.
	OutcomeThrottled Outcome = "throttled"
	// OutcomeScope: the right password for the wrong door — a credential
	// whose scopes do not cover what the head opens. Answered like a wrong
	// password; logged apart so an operator can see it.
	OutcomeScope Outcome = "scope"
	// OutcomeDisabled: the principal is a user who has been disabled.
	OutcomeDisabled Outcome = "disabled"
	// OutcomeError: the store failed. Answer "try again later", not "wrong
	// password" — a client that believes its password is wrong asks for it.
	OutcomeError Outcome = "error"
)

// Attempt is one login a head asks about.
type Attempt struct {
	// Tenant is the tenant SLUG the account belongs to — what the protocol
	// stores key on. The resolver turns it into the tenant id.
	Tenant string
	// Username is the account's login name, which an email binding resolves
	// to the principal. It is ignored when Principal is set.
	Username string
	// Principal, when set, IS the identity: the credential is looked up
	// against it directly and no binding is read. It is for a door whose
	// address already says whose it is — a printer's row names the one
	// principal that may print there, so the username a print client sends
	// adds nothing, and asking a person to type an address into a phone
	// costs more than it proves. The password alone authenticates, exactly
	// as a password-only AirPrint printer does.
	Principal string
	Password  string
	IP        string
	// Want is the door: imap:<username>:login, drive:<collection-id>:login…
	Want Scope
	// Or names other scopes that open the same door: the login passes when
	// the credential covers Want or any of these. A door with more than one
	// way in uses it (the drive: a credential that may only read,
	// drive:<id>:read, and one that may do everything, drive:<id>:login) and
	// reads Result.Scopes to see which it was let in by.
	Or []Scope
}

// Result is the answer to an Attempt.
type Result struct {
	Outcome Outcome
	// Who is set when Outcome is OutcomeOK.
	Who Authenticated
	// Cached: the password was verified recently on this node, so no argon2
	// ran. A head uses it to log one line per check, not one per request.
	Cached bool
	// Scopes is the credential's own scope list, set when Outcome is
	// OutcomeOK: a door that takes more than one scope (Attempt.Or) reads
	// here what this credential may do once inside.
	Scopes Scopes
	// Err is set when Outcome is OutcomeError.
	Err error
}

// ResolverConfig configures a Resolver.
type ResolverConfig struct {
	// Rate is the most password checks a minute, per client IP and per
	// principal, across every head (--login-rate). A cache hit is not a
	// check. 0 disables throttling.
	Rate int
	// TenantID resolves a tenant slug to the id the identity tables key on.
	TenantID func(ctx context.Context, slug string) (string, error)
}

const (
	// loginCacheTTL: how long a verified password is remembered on a node.
	// Revocation does not wait for it — every login reads the credential
	// row — so this bounds only how often argon2 runs.
	loginCacheTTL = 5 * time.Minute
	// loginCacheMax holds the four heads' clients together.
	loginCacheMax = 40000
)

// Resolver verifies logins against the identity store.
type Resolver struct {
	store     *Store
	tenantID  func(ctx context.Context, slug string) (string, error)
	cache     *apppass.LoginCache
	byIP      *throttle.Throttle
	bySubject *throttle.Throttle
}

// NewResolver builds the resolver the heads share.
func NewResolver(store *Store, cfg ResolverConfig) *Resolver {
	return &Resolver{
		store:     store,
		tenantID:  cfg.TenantID,
		cache:     apppass.NewLoginCache(loginCacheTTL, loginCacheMax),
		byIP:      throttle.New(cfg.Rate, time.Minute),
		bySubject: throttle.New(cfg.Rate, time.Minute),
	}
}

// allow spends one password check from the client IP's budget and the
// subject's (a principal, or an unbound username).
func (r *Resolver) allow(ip, subject string) bool {
	if ip != "" {
		if ok, _ := r.byIP.Allow(ip); !ok {
			return false
		}
	}
	if ok, _ := r.bySubject.Allow(subject); !ok {
		return false
	}
	return true
}

// Miss answers a login for a username the head found no account for. It
// costs what a real check costs — the throttles, then one argon2 verify —
// so a reply's timing does not say whether an account exists.
func (r *Resolver) Miss(ip, username, password string) Outcome {
	if r == nil {
		apppass.VerifyDummy(password)
		return OutcomeFailed
	}
	if !r.allow(ip, "u:"+strings.ToLower(username)) {
		return OutcomeThrottled
	}
	apppass.VerifyDummy(password)
	return OutcomeFailed
}

// Login verifies one attempt.
func (r *Resolver) Login(ctx context.Context, a Attempt) Result {
	if r == nil || r.store == nil || r.tenantID == nil {
		return Result{Outcome: OutcomeError, Err: errors.New("authn: no identity store on this node")}
	}
	tenantID, err := r.tenantID(ctx, a.Tenant)
	if err != nil || tenantID == "" {
		return Result{Outcome: OutcomeError, Err: fmt.Errorf("authn: tenant %q: %v", a.Tenant, err)}
	}
	// A password the chassis did not issue has no credential id (shortID is
	// ""): the principal is still resolved, so it spends the same throttle
	// budget and fails like a wrong password, after the same work.
	shortID, _ := ShortIDOf(a.Password)

	var (
		row     loginRow
		missSub = a.Username
	)
	if a.Principal != "" {
		missSub = a.Principal
		row, err = r.store.principalRow(ctx, tenantID, a.Principal, shortID)
	} else {
		var username string
		if username, err = NormalizeEmail(a.Username); err != nil {
			return Result{Outcome: r.Miss(a.IP, a.Username, a.Password)}
		}
		missSub = username
		row, err = r.store.loginRow(ctx, tenantID, username, shortID)
	}
	switch {
	case errors.Is(err, ErrNotFound):
		// No binding: the account exists but was never given a principal
		// (an account made before the chassis bound usernames), or the
		// binding was revoked.
		return Result{Outcome: r.Miss(a.IP, tenantID+"/"+missSub, a.Password)}
	case err != nil:
		return Result{Outcome: OutcomeError, Err: err}
	}
	subject := "p:" + tenantID + "/" + row.principal.ID

	if row.credential.ID == "" {
		if !r.allow(a.IP, subject) {
			return Result{Outcome: OutcomeThrottled}
		}
		apppass.VerifyDummy(a.Password)
		return Result{Outcome: OutcomeFailed}
	}

	key := apppass.LoginKey(row.credential.ID, row.secretHash, a.Password)
	cached := r.cache.Hit(key)
	if !cached {
		if !r.allow(a.IP, subject) {
			return Result{Outcome: OutcomeThrottled}
		}
		match, err := apppass.VerifyPassword(row.secretHash, a.Password)
		if err != nil {
			return Result{Outcome: OutcomeError, Err: fmt.Errorf("authn: credential %s has an unreadable hash: %w", row.credential.ID, err)}
		}
		if !match {
			return Result{Outcome: OutcomeFailed}
		}
		r.cache.Put(key)
		// Once per check, not per request: a DAV client sends its password
		// with every request, and a cache hit is that same client.
		r.store.touchCredential(ctx, row.credential.ID)
	}
	if !row.credential.Scopes.Cover(a.Want) && !coversAny(row.credential.Scopes, a.Or) {
		return Result{Outcome: OutcomeScope, Cached: cached}
	}
	if row.userStatus != "" && row.userStatus != StatusActive {
		return Result{Outcome: OutcomeDisabled, Cached: cached}
	}
	return Result{
		Outcome: OutcomeOK,
		Who:     Authenticated{Principal: row.principal, Credential: row.credential.ID},
		Cached:  cached,
		Scopes:  row.credential.Scopes,
	}
}

// coversAny reports whether the granted scopes cover at least one of wants.
func coversAny(granted Scopes, wants []Scope) bool {
	for _, w := range wants {
		if granted.Cover(w) {
			return true
		}
	}
	return false
}

// Live reports whether who may still be signed in: its credential is not
// revoked and, for a user principal, the user is active. It is for a head
// that holds a connection open after the login (IMAP): Login re-reads the
// credential on every request, but a session that logged in once never asks
// again, so without this a revoked password keeps an open mailbox open.
//
// One indexed read, no password and no throttle. It does NOT see a revoked
// binding or a deleted account — those end a session at its next login. An
// error means "could not tell"; the caller keeps the session, so a database
// blip does not drop every mail client at once.
func (r *Resolver) Live(ctx context.Context, who Authenticated) (bool, error) {
	if r == nil || r.store == nil {
		return false, errors.New("authn: no identity store on this node")
	}
	if who.IsZero() || who.Credential == "" {
		return false, nil
	}
	return r.store.CredentialLive(ctx, who.Credential)
}

// CredentialLive is Resolver.Live's read.
func (s *Store) CredentialLive(ctx context.Context, credentialID string) (bool, error) {
	var (
		revoked    sql.NullString
		expires    sql.NullString
		pid        string
		userStatus sql.NullString
	)
	err := s.qr(ctx, s.DB, `
		SELECT c.revoked_at, c.expires_at, c.principal_id, u.status
		  FROM credentials c
		  LEFT JOIN users u
		    ON c.principal_id LIKE 'user:%' AND u.id = substr(c.principal_id, 6) AND u.tenant_id = c.tenant_id
		 WHERE c.id = ?`, credentialID).Scan(&revoked, &expires, &pid, &userStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if revoked.Valid && revoked.String != "" {
		return false, nil
	}
	if expires.Valid && expires.String != "" && expires.String <= s.stamp() {
		return false, nil // its own lifetime ran out: an open session ends as a revoked one's does
	}
	if strings.HasPrefix(pid, "user:") && userStatus.String != StatusActive {
		return false, nil // disabled, or the users row is gone
	}
	return true, nil
}

// principalRow is loginRow for a door that already knows its principal: the
// credential with this short id, and the user's status when the principal is
// a user. A principal with no such credential comes back with none, and the
// login then fails like a wrong password, after the same work.
func (s *Store) principalRow(ctx context.Context, tenantID, principalID, shortID string) (loginRow, error) {
	kind, _, _ := strings.Cut(principalID, ":")
	row := loginRow{principal: Principal{ID: principalID, Kind: PrincipalKind(kind)}}
	var (
		cID, cShort, cKind, cScopes, cLabel     sql.NullString
		cBy, cCreated, cUsed, cHash, userStatus sql.NullString
	)
	err := s.qr(ctx, s.DB, `
		SELECT c.id, c.short_id, c.kind, c.scopes, c.label, c.created_by, c.created_at, c.last_used_at, c.secret_hash,
		       u.status
		  FROM credentials c
		  LEFT JOIN users u
		    ON c.principal_id LIKE 'user:%' AND u.id = substr(c.principal_id, 6) AND u.tenant_id = c.tenant_id
		 WHERE c.tenant_id = ? AND c.principal_id = ? AND c.short_id = ? AND c.revoked_at IS NULL
		   AND (c.expires_at IS NULL OR c.expires_at > ?)`,
		tenantID, principalID, shortID, s.stamp()).
		Scan(&cID, &cShort, &cKind, &cScopes, &cLabel, &cBy, &cCreated, &cUsed, &cHash, &userStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return row, nil
	}
	if err != nil {
		return loginRow{}, err
	}
	row.userStatus = userStatus.String
	if row.principal.Kind == KindUser && !userStatus.Valid {
		row.userStatus = StatusDisabled
	}
	scopes, err := decodeScopes(cScopes.String)
	if err != nil {
		return loginRow{}, fmt.Errorf("authn: credential %s: %w", cID.String, err)
	}
	row.credential = Credential{
		ID: cID.String, TenantID: tenantID, Principal: row.principal, ShortID: cShort.String,
		Kind: CredentialKind(cKind.String), Scopes: scopes, Label: cLabel.String, CreatedBy: cBy.String,
		CreatedAt: parseStamp(cCreated.String), LastUsedAt: parseStampPtr(cUsed),
	}
	row.secretHash = cHash.String
	return row, nil
}

// loginRow is what one login reads.
type loginRow struct {
	principal  Principal
	credential Credential // zero ID: no live credential with that short id
	secretHash string
	userStatus string // "" unless the principal is a user
}

// loginRow reads, in one query, the principal a username is bound to, that
// principal's live credential with the given short id (if any), and — for a
// user principal — the user's status. ErrNotFound when no live binding.
func (s *Store) loginRow(ctx context.Context, tenantID, username, shortID string) (loginRow, error) {
	var (
		pid                                     string
		cID, cShort, cKind, cScopes, cLabel     sql.NullString
		cBy, cCreated, cUsed, cHash, userStatus sql.NullString
	)
	err := s.qr(ctx, s.DB, `
		SELECT b.principal_id,
		       c.id, c.short_id, c.kind, c.scopes, c.label, c.created_by, c.created_at, c.last_used_at, c.secret_hash,
		       u.status
		  FROM principal_bindings b
		  LEFT JOIN credentials c
		    ON c.tenant_id = b.tenant_id AND c.principal_id = b.principal_id
		   AND c.short_id = ? AND c.revoked_at IS NULL
		   AND (c.expires_at IS NULL OR c.expires_at > ?)
		  LEFT JOIN users u
		    ON b.principal_id LIKE 'user:%' AND u.id = substr(b.principal_id, 6) AND u.tenant_id = b.tenant_id
		 WHERE b.tenant_id = ? AND b.kind = 'email' AND COALESCE(b.issuer, '') = ''
		   AND b.subject = ? AND b.revoked_at IS NULL`,
		shortID, s.stamp(), tenantID, username).
		Scan(&pid, &cID, &cShort, &cKind, &cScopes, &cLabel, &cBy, &cCreated, &cUsed, &cHash, &userStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return loginRow{}, ErrNotFound
	}
	if err != nil {
		return loginRow{}, err
	}
	kind, _, _ := strings.Cut(pid, ":")
	row := loginRow{principal: Principal{ID: pid, Kind: PrincipalKind(kind)}, userStatus: userStatus.String}
	if row.principal.Kind == KindUser && !userStatus.Valid {
		// A user principal whose users row is gone: nobody to sign in.
		row.userStatus = StatusDisabled
	}
	if !cID.Valid {
		return row, nil
	}
	scopes, err := decodeScopes(cScopes.String)
	if err != nil {
		return loginRow{}, fmt.Errorf("authn: credential %s: %w", cID.String, err)
	}
	row.credential = Credential{
		ID: cID.String, TenantID: tenantID, Principal: row.principal, ShortID: cShort.String,
		Kind: CredentialKind(cKind.String), Scopes: scopes, Label: cLabel.String, CreatedBy: cBy.String,
		CreatedAt: parseStamp(cCreated.String), LastUsedAt: parseStampPtr(cUsed),
	}
	row.secretHash = cHash.String
	return row, nil
}

// touchCredential records a verified use. Best effort: a login that
// succeeded does not fail because a timestamp could not be written.
func (s *Store) touchCredential(ctx context.Context, id string) {
	_, _ = s.ex(ctx, s.DB, `UPDATE credentials SET last_used_at = ? WHERE id = ?`, s.stamp(), id)
}
