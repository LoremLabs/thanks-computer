// Package client is the small HTTP client the txco CLI uses to talk to a
// running chassis admin server.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/capdecl"
	"github.com/loremlabs/thanks-computer/chassis/cli/signer"
)

// Op mirrors the wire shape used by chassis/server/admin.OpRecord. Kept
// duplicated rather than imported so the CLI doesn't pull in the server
// package transitively.
type Op struct {
	Stack   string `json:"stack"`
	Scope   int    `json:"scope"`
	Name    string `json:"name"`
	Txcl    string `json:"txcl"`
	MockReq string `json:"mock_req,omitempty"`
	MockRes string `json:"mock_res,omitempty"`
}

type ListResponse struct {
	Ops []Op `json:"ops"`
}

type ErrorResponse struct {
	Error   string         `json:"error"`
	Message string         `json:"message,omitempty"`
	Detail  map[string]any `json:"detail,omitempty"`
}

// Target is the destination chassis — URL plus optional basic auth.
// When Auth is non-nil, signed requests take precedence over basic.
//
// Auth holds a signer.Signer (interface), not a concrete struct, so
// the chosen backend (file key, ssh-agent, future hardware) plugs in
// at this seam without the client knowing which it talks to.
//
// Tenant is the slug under which tenant-scoped requests are issued.
// Empty means "talk to the legacy flat routes" — useful for
// chassis-wide endpoints (whoami, key revoke) where there's no
// tenant context, and for callers that haven't migrated yet. Phase 2
// keeps both URL shapes wired on the server.
type Target struct {
	Addr   string
	User   string
	Pass   string
	Tenant string
	Auth   signer.Signer
}

// Client wraps an *http.Client and a Target.
type Client struct {
	http   *http.Client
	target Target
	// traceAllTenants selects the chassis-wide (flat) trace endpoints instead
	// of the tenant-scoped ones. Off by default: trace reads are tenant-
	// scoped like every other CLI call. The trace command flips this on
	// automatically for a super-admin caller (who should see every tenant);
	// the flat view is super-admin-only server-side.
	traceAllTenants bool

	// cbURL/cbState carry a forwarded command's loopback callback (set by
	// SetCallback). When present they ride the /v1/cli request as headers so a
	// server command can wire them into a hosted-page return (see clicmd.Callback).
	cbURL   string
	cbState string

	// gzipDrafts is set once the chassis says it reads a gzipped file set
	// (see noteGzipDrafts); an older one never does and gets plain JSON.
	gzipDrafts atomic.Bool
}

// SetCallback attaches a loopback callback URL + state nonce to subsequent
// RunCommand calls, sent as request headers the server reads via clicmd.Callback.
func (c *Client) SetCallback(url, state string) { c.cbURL, c.cbState = url, state }

func New(t Target) *Client {
	return &Client{
		http:   &http.Client{Timeout: 30 * time.Second},
		target: t,
	}
}

// NewWithTimeout is New with a custom overall per-request timeout. Use a
// generous value for commands that push a lot of data (e.g. `apply` uploading
// many FILES); the 30s default is too short for large bundles. A non-positive
// timeout falls back to the default.
func NewWithTimeout(t Target, timeout time.Duration) *Client {
	c := New(t)
	if timeout > 0 {
		c.http.Timeout = timeout
	}
	return c
}

// SetTraceAllTenants switches trace reads to the chassis-wide (all-tenant)
// endpoints. Default (false) is tenant-scoped; the trace command turns this
// on when whoami reports the caller is a super-admin.
func (c *Client) SetTraceAllTenants(on bool) { c.traceAllTenants = on }

// tracesURL builds a trace endpoint. By default it's tenant-scoped (under
// /v1/tenants/{tenant}/traces, where the caller's membership caps apply) —
// matching the rest of the CLI. In all-tenants mode it's the flat
// /traces/{suffix} chassis-wide view (super-admin only). suffix is the
// slash-prefixed path under .../traces (e.g. "/requests.json").
func (c *Client) tracesURL(suffix string) string {
	if c.traceAllTenants {
		return strings.TrimRight(c.target.Addr, "/") + "/traces" + suffix
	}
	return c.scopedURL("/traces" + suffix)
}

// do is the single chokepoint every Client call uses to send an HTTP
// request. Wraps http.Client.Do so network-layer failures (dial
// refused, DNS miss, timeout) get translated into human-readable
// errors instead of Go's stock `Get "http://...": dial tcp …: connect:
// connection refused` text. HTTP-status errors stay where they were
// (decodeError, called by the per-endpoint methods on a non-2xx
// response) — this only catches errors that come back from the
// transport layer.
func (c *Client) do(req *http.Request) (*http.Response, error) {
	v := verboseEnabled()
	var start time.Time
	if v {
		start = time.Now()
		fmt.Fprintf(os.Stderr, "[txco] → %s %s%s\n", req.Method, req.URL.String(), authTag(req))
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if v {
			fmt.Fprintf(os.Stderr, "[txco] ✗ %v\n", err)
		}
		return nil, prettifyNetworkError(err, c.target.Addr)
	}
	if v {
		fmt.Fprintf(os.Stderr, "[txco] ← %s (%dms)\n", resp.Status, time.Since(start).Milliseconds())
		// Surface the error body (chassis JSON error, or a Cloudflare
		// 5xx HTML page) — the thing you actually need when debugging
		// a 502/"is this even prod". Buffer + restore so the normal
		// decodeError path is unaffected. Only on failures; success
		// bodies (large list/version responses) are left streaming.
		if resp.StatusCode >= 400 && resp.Body != nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(b))
			if s := strings.TrimSpace(string(b)); s != "" {
				if len(s) > 2048 {
					s = s[:2048] + "…(truncated)"
				}
				fmt.Fprintf(os.Stderr, "[txco]   body: %s\n", s)
			}
		}
	}
	return resp, nil
}

// verboseEnabled gates request tracing. Env-driven so EVERY txco
// command honours it with zero per-command wiring:
// `TXCO_VERBOSE=1 txco <anything>`. The --verbose flag on apply just
// sets this env.
func verboseEnabled() bool {
	switch os.Getenv("TXCO_VERBOSE") {
	case "1", "true", "TRUE", "yes":
		return true
	}
	return false
}

// authTag reports the auth mode for the trace line WITHOUT exposing any
// secret values (never prints Authorization/Signature contents).
func authTag(req *http.Request) string {
	if req.Header.Get("Signature-Input") != "" {
		return " (signed)"
	}
	if strings.HasPrefix(req.Header.Get("Authorization"), "Basic ") {
		return " (basic)"
	}
	return ""
}

// ListOps returns rules at-or-under the given stack prefix. Empty prefix
// returns all rules.
func (c *Client) ListOps(ctx context.Context, prefix string) ([]Op, error) {
	endpoint := c.scopedURL("/ops")
	if prefix != "" {
		endpoint += "?stack=" + url.QueryEscape(prefix)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out ListResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode list response: %w", err)
	}
	return out.Ops, nil
}

// KVListResponse mirrors admin.kvListResponse (GET /kv/{namespace}).
type KVListResponse struct {
	Namespace string   `json:"namespace"`
	Keys      []string `json:"keys"`
	Next      string   `json:"next,omitempty"`
	Count     int      `json:"count"`
}

// SourceStatus is one row of GET /v1/tenants/{tenant}/sources — a declared
// source watcher and its runtime poll state. No secret is ever included.
type SourceStatus struct {
	SourceID   string `json:"source_id"`
	Stack      string `json:"stack"`
	Pack       string `json:"pack"`
	DeclaredID string `json:"declared_id"`
	Kind       string `json:"kind"`
	Enabled    bool   `json:"enabled"`
	Retired    bool   `json:"retired"`
	Status     string `json:"status"`
	ClaimedBy  string `json:"claimed_by,omitempty"`
	Cursor     string `json:"cursor,omitempty"`
	NextPollAt string `json:"next_poll_at,omitempty"`
	LastPollAt string `json:"last_poll_at,omitempty"`
	LastError  string `json:"last_error,omitempty"`
	Attempts   int    `json:"attempts"`
}

// ListSources returns the URL tenant's declared source watchers with runtime
// state (read-only). Backs `txco source status`.
func (c *Client) ListSources(ctx context.Context) ([]SourceStatus, error) {
	endpoint := c.scopedURL("/sources")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out struct {
		Sources []SourceStatus `json:"sources"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode sources response: %w", err)
	}
	return out.Sources, nil
}

// ListKV returns a windowed page of user keys under (tenant, namespace) in the
// op-writable KV store. `after` is the resume cursor (empty = first page);
// `limit` caps the page (0 = server default). The response's Next is the cursor
// for the following page ("" when the namespace is exhausted).
func (c *Client) ListKV(ctx context.Context, namespace, after string, limit int) (*KVListResponse, error) {
	endpoint := c.scopedURL("/kv/" + url.PathEscape(namespace))
	q := url.Values{}
	if after != "" {
		q.Set("after", after)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if enc := q.Encode(); enc != "" {
		endpoint += "?" + enc
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out KVListResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode kv list response: %w", err)
	}
	return &out, nil
}

// NotebookHead mirrors admin.notebookHeadRow (one notebook in a namespace).
type NotebookHead struct {
	Name      string `json:"name"`
	HighSeq   int64  `json:"high_seq"`
	TTLSecs   int64  `json:"ttl_secs"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// NotebookListResponse mirrors admin.notebookListResponse
// (GET /notebooks/{namespace}).
type NotebookListResponse struct {
	Namespace string         `json:"namespace"`
	Notebooks []NotebookHead `json:"notebooks"`
	Next      string         `json:"next,omitempty"`
	Count     int            `json:"count"`
}

// NotebookReadResponse mirrors admin.notebookReadResponse
// (GET /notebooks/{namespace}/{name}). Entries are kept raw: each is one
// JSON object {seq, at, type, data, object_key?} — the same line an
// NDJSON export writes — so the CLI prints them verbatim.
type NotebookReadResponse struct {
	Namespace string            `json:"namespace"`
	Name      string            `json:"name"`
	Entries   []json.RawMessage `json:"entries"`
	Next      string            `json:"next,omitempty"`
	Cursor    string            `json:"cursor,omitempty"`
	Count     int               `json:"count"`
	Truncated bool              `json:"truncated"`
}

// NotebookReadOptions is the read selection: After is an opaque cursor
// from a previous response (never a sequence number); Since/Until are
// RFC 3339; Tail selects the newest N (returned oldest first).
type NotebookReadOptions struct {
	After string
	Since string
	Until string
	Type  string
	Tail  int
	Limit int
}

func (o NotebookReadOptions) query() url.Values {
	q := url.Values{}
	if o.After != "" {
		q.Set("after", o.After)
	}
	if o.Since != "" {
		q.Set("since", o.Since)
	}
	if o.Until != "" {
		q.Set("until", o.Until)
	}
	if o.Type != "" {
		q.Set("type", o.Type)
	}
	if o.Tail > 0 {
		q.Set("tail", strconv.Itoa(o.Tail))
	}
	if o.Limit > 0 {
		q.Set("limit", strconv.Itoa(o.Limit))
	}
	return q
}

// notebookPath escapes a notebook name segment by segment so a
// hierarchical name (task/42) keeps its slashes on the wire.
func notebookPath(namespace, name string) string {
	p := "/notebooks/" + url.PathEscape(namespace)
	if name != "" {
		segs := strings.Split(name, "/")
		for i, s := range segs {
			segs[i] = url.PathEscape(s)
		}
		p += "/" + strings.Join(segs, "/")
	}
	return p
}

func (c *Client) notebookGet(ctx context.Context, endpoint string, q url.Values, accept string) (*http.Response, error) {
	if enc := q.Encode(); enc != "" {
		endpoint += "?" + enc
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, decodeError(resp)
	}
	return resp, nil
}

// ListNotebooks returns a windowed page of the notebooks under
// (tenant, namespace) whose names start with prefix. `after` is the last
// name of the previous page ("" = first page).
func (c *Client) ListNotebooks(ctx context.Context, namespace, prefix, after string, limit int) (*NotebookListResponse, error) {
	q := url.Values{}
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	if after != "" {
		q.Set("after", after)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	resp, err := c.notebookGet(ctx, c.scopedURL(notebookPath(namespace, "")), q, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out NotebookListResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode notebook list response: %w", err)
	}
	return &out, nil
}

// ReadNotebook returns one page of entries, always oldest first. Next is
// the cursor for the following page ("" when the selection is exhausted).
func (c *Client) ReadNotebook(ctx context.Context, namespace, name string, opt NotebookReadOptions) (*NotebookReadResponse, error) {
	resp, err := c.notebookGet(ctx, c.scopedURL(notebookPath(namespace, name)), opt.query(), "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out NotebookReadResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode notebook read response: %w", err)
	}
	return &out, nil
}

// ExportNotebook streams the selection as NDJSON into w and returns the
// byte count.
func (c *Client) ExportNotebook(ctx context.Context, namespace, name string, opt NotebookReadOptions, w io.Writer) (int64, error) {
	q := opt.query()
	q.Set("format", "ndjson")
	resp, err := c.notebookGet(ctx, c.scopedURL(notebookPath(namespace, name)), q, "application/x-ndjson")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return io.Copy(w, resp.Body)
}

// (ImportOps removed — the legacy /ops/import endpoint is retired.
// CLI callers push via CreateDraft + PutDraftFiles + Activate.)

// applyAuth picks the strongest configured credential and applies it.
// Signed > basic > none. For signed requests the body bytes are
// required for the Content-Digest header; callers pass them in (nil
// is fine for GETs / no-body requests).
//
// The signed branch is one polymorphic call into whichever
// signer.Signer the target carries — FileKeySigner, AgentSigner, or
// any future backend that implements the interface.
func (c *Client) applyAuth(req *http.Request, body []byte) error {
	if c.target.Auth != nil {
		// Make sure net/http can still read the body after the
		// signer hashes it: hand it a fresh reader before the call.
		if len(body) > 0 {
			req.Body = io.NopCloser(bytes.NewReader(body))
			req.ContentLength = int64(len(body))
		}
		if err := c.target.Auth.Sign(req, body); err != nil {
			return fmt.Errorf("sign request: %w", err)
		}
		// And restore the body again — Sign() must NOT touch it
		// (our canonicalizer reads body bytes directly, not from
		// req.Body), but be defensive in case a future backend does.
		if len(body) > 0 {
			req.Body = io.NopCloser(bytes.NewReader(body))
			req.ContentLength = int64(len(body))
		}
		return nil
	}
	if c.target.User != "" {
		req.SetBasicAuth(c.target.User, c.target.Pass)
	}
	return nil
}

// Addr returns the configured chassis URL. Useful for auth commands
// that want to echo the URL they're talking to without re-resolving.
func (c *Client) Addr() string { return c.target.Addr }

// TenantSlug returns the tenant this client issues tenant-scoped requests
// under ("" = legacy flat routes). Paired with Addr it identifies the
// target for per-target workspace state (state.Key).
func (c *Client) TenantSlug() string { return c.target.Tenant }

// scopedURL builds the URL for an endpoint that lives under
// /v1/tenants/{tenant}/… `suffix` is the slash-prefixed path under
// that prefix (e.g. "/ops", "/auth/invitations").
//
// When Target.Tenant is empty (e.g. tests that construct Target{}
// directly without going through ResolveTenant) the helper falls
// back to the literal "default" — same bottom rung as
// auth.ResolveTenant. This means a misconfigured caller hits the
// seeded default tenant rather than the retired flat routes.
func (c *Client) scopedURL(suffix string) string {
	tenant := c.target.Tenant
	if tenant == "" {
		tenant = "default"
	}
	return strings.TrimRight(c.target.Addr, "/") +
		"/v1/tenants/" + url.PathEscape(tenant) + suffix
}

// --- auth endpoints --------------------------------------------------------

// DevEnrollRequest is the wire body /auth/dev/enroll expects.
type DevEnrollRequest struct {
	PublicKeyB64 string `json:"public_key_b64"`
	Algorithm    string `json:"algorithm"`
	Label        string `json:"label,omitempty"`
	Kind         string `json:"kind,omitempty"`
}

// DevEnrollResponse is the wire response /auth/dev/enroll returns.
type DevEnrollResponse struct {
	ActorID      string   `json:"actor_id"`
	KeyID        string   `json:"key_id"`
	Capabilities []string `json:"capabilities"`
	// TenantSlug is the tenant the new actor was placed in. Always
	// "default" for bootstrap-local; the invitation's tenant for
	// accept. Empty if the server is older than phase 5; the CLI
	// falls back to "default" in that case.
	TenantSlug string `json:"tenant_slug,omitempty"`
	// SuperAdmin reports whether this enrolment yielded chassis-wide
	// super-admin (first-boot bootstrap only).
	SuperAdmin bool `json:"super_admin,omitempty"`
}

// DevEnroll exchanges a shared secret for an actor + key in one shot.
// Unsigned (the endpoint is unprotected); we send X-Txco-Enroll-Secret
// as the bootstrap credential.
func (c *Client) DevEnroll(ctx context.Context, secret string, body DevEnrollRequest) (*DevEnrollResponse, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(c.target.Addr, "/") + "/auth/dev/enroll"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Txco-Enroll-Secret", secret)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out DevEnrollResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode enroll response: %w", err)
	}
	return &out, nil
}

// WhoamiResponse mirrors chassis/server/admin.whoamiResponse.
type WhoamiResponse struct {
	Source       string             `json:"source"`
	ActorID      string             `json:"actor_id,omitempty"`
	KeyID        string             `json:"key_id,omitempty"`
	Label        string             `json:"label,omitempty"`
	SuperAdmin   bool               `json:"super_admin,omitempty"`
	Capabilities []string           `json:"capabilities"`
	Memberships  []WhoamiMembership `json:"memberships,omitempty"`
}

// WhoamiMembership is one row of the per-tenant grants for the
// caller, returned alongside identity.
type WhoamiMembership struct {
	TenantID     string   `json:"tenant_id"`
	TenantSlug   string   `json:"tenant_slug"`
	Capabilities []string `json:"capabilities"`
}

// Whoami calls GET /auth/whoami with whatever credentials the target
// has configured. Useful to confirm signed-auth wiring.
func (c *Client) Whoami(ctx context.Context) (*WhoamiResponse, error) {
	endpoint := strings.TrimRight(c.target.Addr, "/") + "/auth/whoami"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out WhoamiResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode whoami response: %w", err)
	}
	return &out, nil
}

// RevokeResponse mirrors chassis/server/admin.revokeResponse.
type RevokeResponse struct {
	Revoked bool   `json:"revoked"`
	ActorID string `json:"actor_id,omitempty"`
	KeyID   string `json:"key_id,omitempty"`
}

// RevokeKey signs a POST /auth/keys/<id>/revoke.
func (c *Client) RevokeKey(ctx context.Context, keyID string) (*RevokeResponse, error) {
	endpoint := strings.TrimRight(c.target.Addr, "/") + "/auth/keys/" + url.PathEscape(keyID) + "/revoke"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out RevokeResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode revoke response: %w", err)
	}
	return &out, nil
}

// RevokeActor signs a POST /v1/tenants/{tenant}/auth/actors/{id}/revoke.
// Soft-revokes the actor (stamps actors.revoked_at) and cascades to all
// its keys. Capability gate: actor:*:revoke (super_admin). Server
// refuses self-revoke with 409.
func (c *Client) RevokeActor(ctx context.Context, actorID string) (*RevokeResponse, error) {
	suffix := "/auth/actors/" + url.PathEscape(actorID) + "/revoke"
	endpoint := c.scopedURL(suffix)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out RevokeResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode revoke-actor response: %w", err)
	}
	return &out, nil
}

// --- invitations -----------------------------------------------------------

// CreateInvitationRequest is the wire body POST /auth/invitations expects.
//
// Capabilities is the list of 3-segment capability strings the
// resulting member receives. Empty defaults to admin:all on the
// server (back-compat with pre-phase-6 CLIs).
type CreateInvitationRequest struct {
	Label        string   `json:"label,omitempty"`
	Kind         string   `json:"kind,omitempty"`
	TTLSeconds   int      `json:"ttl_seconds,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// CreateInvitationResponse is what the server returns once the token
// is minted. Token is the one-shot raw secret — it never appears in
// the DB or in any subsequent response.
type CreateInvitationResponse struct {
	InvitationID string `json:"invitation_id"`
	Token        string `json:"token"`
	ExpiresAt    string `json:"expires_at"`
}

// Invitation mirrors the server's invitation row for listing.
type Invitation struct {
	InvitationID string   `json:"invitation_id"`
	Label        string   `json:"label,omitempty"`
	Kind         string   `json:"kind,omitempty"`
	Capabilities []string `json:"capabilities"`
	CreatedBy    string   `json:"created_by"`
	CreatedAt    string   `json:"created_at"`
	ExpiresAt    string   `json:"expires_at"`
	ConsumedAt   *string  `json:"consumed_at,omitempty"`
	ConsumedBy   string   `json:"consumed_by,omitempty"`
	RevokedAt    *string  `json:"revoked_at,omitempty"`
	Status       string   `json:"status"`
}

type listInvitationsResponse struct {
	Invitations []Invitation `json:"invitations"`
}

// ConsumeInvitationRequest is the wire body POST
// /auth/invitations/consume expects. Unsigned endpoint — the token IS
// the authentication.
type ConsumeInvitationRequest struct {
	Token        string `json:"token"`
	PublicKeyB64 string `json:"public_key_b64"`
	Algorithm    string `json:"algorithm"`
	Label        string `json:"label,omitempty"`
	Kind         string `json:"kind,omitempty"`
}

// RevokeInvitationResponse mirrors the server's revoke response shape.
type RevokeInvitationResponse struct {
	Revoked      bool   `json:"revoked"`
	InvitationID string `json:"invitation_id"`
}

// CreateInvitation mints a new invitation. Signed.
func (c *Client) CreateInvitation(ctx context.Context, req CreateInvitationRequest) (*CreateInvitationResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	endpoint := c.scopedURL("/auth/invitations")
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out CreateInvitationResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode create-invitation: %w", err)
	}
	return &out, nil
}

// ListInvitations returns all invitations (newest first). Signed.
func (c *Client) ListInvitations(ctx context.Context) ([]Invitation, error) {
	endpoint := c.scopedURL("/auth/invitations")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out listInvitationsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode list-invitations: %w", err)
	}
	return out.Invitations, nil
}

// RevokeInvitation marks an invitation revoked by id. Signed.
func (c *Client) RevokeInvitation(ctx context.Context, invitationID string) (*RevokeInvitationResponse, error) {
	suffix := "/auth/invitations/" + url.PathEscape(invitationID) + "/revoke"
	endpoint := c.scopedURL(suffix)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out RevokeInvitationResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode revoke-invitation: %w", err)
	}
	return &out, nil
}

// ConsumeInvitation redeems a token in exchange for a fresh actor +
// key. Unsigned endpoint; the token is the credential.
func (c *Client) ConsumeInvitation(ctx context.Context, req ConsumeInvitationRequest) (*DevEnrollResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(c.target.Addr, "/") + "/auth/invitations/consume"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out DevEnrollResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode consume-invitation: %w", err)
	}
	return &out, nil
}

// OAuthEnrollRequest is the body for POST /auth/oauth/enroll. IDToken is a
// bearer secret — do not log this struct.
type OAuthEnrollRequest struct {
	IDToken    string `json:"id_token"`
	PublicKey  string `json:"public_key"`
	Label      string `json:"label,omitempty"`
	Profile    string `json:"profile,omitempty"`
	TenantSlug string `json:"tenant_slug,omitempty"`
}

// OAuthEnrollResponse mirrors the enroll endpoint's success body. ChassisURL
// is the BASE admin URL to write into the CLI profile.
type OAuthEnrollResponse struct {
	ChassisURL   string   `json:"chassis_url"`
	TenantSlug   string   `json:"tenant_slug"`
	ActorID      string   `json:"actor_id"`
	KeyID        string   `json:"key_id"`
	Capabilities []string `json:"capabilities"`
}

// OAuthEnroll POSTs to the full enroll endpoint URL (resolved by the caller
// from cloud discovery / flags — the CLI never guesses the path), exchanging a
// verified id_token + ed25519 public key for a tenant + actor/key. Unsigned;
// the id_token is the credential. On a non-200 it returns *HTTPError so callers
// can branch on StatusCode/Code — e.g. a 409 `tenant_slug_required` carrying
// Detail["suggested_tenant_slug"].
func (c *Client) OAuthEnroll(ctx context.Context, endpointURL string, req OAuthEnrollRequest) (*OAuthEnrollResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out OAuthEnrollResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode oauth-enroll: %w", err)
	}
	return &out, nil
}

// OAuthReauthRequest is the body for POST /auth/oauth/reauth. IDToken is a
// bearer secret — do not log this struct.
type OAuthReauthRequest struct {
	IDToken   string `json:"id_token"`
	PublicKey string `json:"public_key"`
}

// OAuthReauthResponse mirrors the reauth endpoint's success body.
type OAuthReauthResponse struct {
	ActorID    string `json:"actor_id"`
	TenantSlug string `json:"tenant_slug"`
	SignedInAs string `json:"signed_in_as"`
}

// OAuthReauth POSTs to the full reauth endpoint URL: an already-enrolled key
// signing back in after an admin-UI sign-out. It clears the actor's re-auth
// marker and creates nothing. Unsigned; the id_token is the credential. A
// non-200 is an *HTTPError: 403 `identity_not_enrolled` / `identity_mismatch`
// carry Detail["signed_in_as"]; a 404 with no code is a chassis that predates
// the endpoint.
func (c *Client) OAuthReauth(ctx context.Context, endpointURL string, req OAuthReauthRequest) (*OAuthReauthResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out OAuthReauthResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode oauth-reauth: %w", err)
	}
	return &out, nil
}

// --- tenants ---------------------------------------------------------------

// Tenant mirrors the server's tenant row for listing.
type Tenant struct {
	TenantID  string `json:"tenant_id"`
	Slug      string `json:"slug"`
	Name      string `json:"name,omitempty"`
	CreatedAt string `json:"created_at"`
}

type listTenantsResponse struct {
	Tenants []Tenant `json:"tenants"`
}

// CreateTenantRequest is the wire body POST /v1/tenants expects.
// Slug is the durable handle and is required; Name is optional
// display text.
type CreateTenantRequest struct {
	Slug string `json:"slug"`
	Name string `json:"name,omitempty"`
}

// TenantMember is one row of GET /v1/tenants/{t}/auth/members.
type TenantMember struct {
	ActorID      string   `json:"actor_id"`
	Label        string   `json:"label,omitempty"`
	Capabilities []string `json:"capabilities"`
	CreatedAt    string   `json:"created_at"`
}

type listTenantMembersResponse struct {
	Members []TenantMember `json:"members"`
}

// ListTenants returns the tenants the caller can see. The chassis
// filters by membership (or returns all for super_admin); the client
// just renders. Signed.
func (c *Client) ListTenants(ctx context.Context) ([]Tenant, error) {
	endpoint := strings.TrimRight(c.target.Addr, "/") + "/v1/tenants"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out listTenantsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode list tenants: %w", err)
	}
	return out.Tenants, nil
}

// CreateTenant mints a new tenant. Server-side gated by super_admin
// (or basic-auth / open operator). Returns the new row including the
// generated tenant_id. Signed.
func (c *Client) CreateTenant(ctx context.Context, req CreateTenantRequest) (*Tenant, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(c.target.Addr, "/") + "/v1/tenants"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out Tenant
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode create tenant: %w", err)
	}
	return &out, nil
}

// SuspendTenantRequest optionally overrides the status/reason a suspended
// tenant's requests return. Empty fields default to 402 / "payment_required".
type SuspendTenantRequest struct {
	DenyStatus int    `json:"deny_status,omitempty"`
	DenyReason string `json:"deny_reason,omitempty"`
}

// TenantRuntimeState is the operator-visible admission state returned by
// suspend/resume.
type TenantRuntimeState struct {
	TenantID         string  `json:"tenant_id"`
	Slug             string  `json:"slug"`
	Enabled          bool    `json:"enabled"`
	Suspended        bool    `json:"suspended"`
	DenyStatus       int     `json:"deny_status"`
	DenyReason       string  `json:"deny_reason,omitempty"`
	RateLimitRPS     float64 `json:"rate_limit_rps"`
	RateBurst        int     `json:"rate_burst"`
	ConcurrencyLimit int     `json:"concurrency_limit"`
}

// SetTenantLimitsRequest patches a tenant's node-local rate/concurrency
// caps; nil fields are left unchanged server-side.
type SetTenantLimitsRequest struct {
	RPS         *float64 `json:"rps,omitempty"`
	Burst       *int     `json:"burst,omitempty"`
	Concurrency *int     `json:"concurrency,omitempty"`
}

// SetTenantLimits sets a tenant's node-local rate-limit / concurrency caps.
// super_admin. Signed.
func (c *Client) SetTenantLimits(ctx context.Context, slug string, req SetTenantLimitsRequest) (*TenantRuntimeState, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(c.target.Addr, "/") + "/v1/tenants/" + url.PathEscape(slug) + "/limits"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out TenantRuntimeState
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode tenant runtime state: %w", err)
	}
	return &out, nil
}

// SuspendTenant marks a tenant suspended so its requests are denied
// (deny_status, default 402) before its stack runs. super_admin. Signed.
func (c *Client) SuspendTenant(ctx context.Context, slug string, req SuspendTenantRequest) (*TenantRuntimeState, error) {
	return c.postTenantRuntimeState(ctx, slug, "suspend", req)
}

// ResumeTenant clears a tenant's suspension (back to admit). super_admin. Signed.
func (c *Client) ResumeTenant(ctx context.Context, slug string) (*TenantRuntimeState, error) {
	return c.postTenantRuntimeState(ctx, slug, "resume", SuspendTenantRequest{})
}

// GetTenantRuntimeState reads a tenant's current admission state (read-only) —
// enabled/suspended, the deny status+reason a denied request gets, and the
// rate/concurrency limits. super_admin. Signed.
func (c *Client) GetTenantRuntimeState(ctx context.Context, slug string) (*TenantRuntimeState, error) {
	endpoint := strings.TrimRight(c.target.Addr, "/") + "/v1/tenants/" + url.PathEscape(slug) + "/runtime"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(httpReq, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out TenantRuntimeState
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode tenant runtime state: %w", err)
	}
	return &out, nil
}

func (c *Client) postTenantRuntimeState(ctx context.Context, slug, action string, req SuspendTenantRequest) (*TenantRuntimeState, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(c.target.Addr, "/") + "/v1/tenants/" + url.PathEscape(slug) + "/" + action
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out TenantRuntimeState
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode tenant runtime state: %w", err)
	}
	return &out, nil
}

// FleetResyncRequest targets one tenant by slug for a control-plane re-emit.
type FleetResyncRequest struct {
	TenantSlug string `json:"tenant_slug"`
}

// FleetResyncCounts reports how many of each event type were queued.
type FleetResyncCounts struct {
	TenantCreated        int `json:"tenant_created"`
	HostnameBound        int `json:"hostname_bound"`
	StackActivated       int `json:"stack_activated"`
	DNSZoneUpserted      int `json:"dns_zone_upserted"`
	DNSRecordUpserted    int `json:"dns_record_upserted"`
	DNSSettingsUpserted  int `json:"dns_settings_upserted"`
	CronSettingsUpserted int `json:"cron_settings_upserted"`
	SecretChanged        int `json:"secret_changed"`
}

// FleetResyncResponse is the summary POST /v1/fleet/resync returns.
type FleetResyncResponse struct {
	FleetEnabled bool              `json:"fleet_enabled"`
	TenantSlug   string            `json:"tenant_slug,omitempty"`
	Events       FleetResyncCounts `json:"events"`
}

// FleetResync re-emits a tenant's current control-plane state (its row +
// hostnames + active stack versions) as fresh fleet-sync events so lagging
// replicas converge. Non-destructive (upserts only). Server-side gated by
// super_admin. Signed.
func (c *Client) FleetResync(ctx context.Context, req FleetResyncRequest) (*FleetResyncResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(c.target.Addr, "/") + "/v1/fleet/resync"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out FleetResyncResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode fleet-resync: %w", err)
	}
	return &out, nil
}

// GrantMemberRequest is the wire body for POST .../auth/members. The
// server treats this as an upsert: re-granting an existing member
// replaces the capability set (and clears revoked_at).
type GrantMemberRequest struct {
	ActorID      string   `json:"actor_id"`
	Capabilities []string `json:"capabilities"`
}

// GrantMember upserts a membership in the caller's target tenant.
// Server gates on actor:*:invite in the tenant. Returns the freshly-
// written row so callers can echo "granted actor_X: opstack:*:read"
// without a follow-up read.
func (c *Client) GrantMember(ctx context.Context, req GrantMemberRequest) (*TenantMember, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	endpoint := c.scopedURL("/auth/members")
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out TenantMember
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode grant member: %w", err)
	}
	return &out, nil
}

// RevokeMember soft-deletes a membership for the given actor in the
// caller's target tenant. Server gates on actor:*:invite. Idempotent
// — revoking an absent/already-revoked membership returns ok.
func (c *Client) RevokeMember(ctx context.Context, actorID string) error {
	suffix := "/auth/members/" + url.PathEscape(actorID)
	endpoint := c.scopedURL(suffix)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return decodeError(resp)
	}
	return nil
}

// ListTenantMembers returns the active membership rows for the
// caller's target tenant (set via Target.Tenant). Server enforces
// actor:read in this tenant. Signed.
func (c *Client) ListTenantMembers(ctx context.Context) ([]TenantMember, error) {
	endpoint := c.scopedURL("/auth/members")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out listTenantMembersResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode list members: %w", err)
	}
	return out.Members, nil
}

// --- hostnames -------------------------------------------------------------

// Hostname mirrors a tenant_hostnames row returned by the admin API.
type Hostname struct {
	ID         string `json:"id"`
	Hostname   string `json:"hostname"`
	TenantID   string `json:"tenant_id"`
	Stack      string `json:"stack"`
	CreatedAt  string `json:"created_at"`
	CreatedBy  string `json:"created_by,omitempty"`
	RevokedAt  string `json:"revoked_at,omitempty"`
	VerifiedAt string `json:"verified_at,omitempty"`
}

// HostnameChallenge mirrors a fresh challenge row + its operator-
// facing instructions string.
type HostnameChallenge struct {
	ID           string `json:"id"`
	Method       string `json:"method"`
	Token        string `json:"token"`
	ExpiresAt    string `json:"expires_at"`
	Instructions string `json:"instructions"`
	// Reused is true when the server returned a pre-existing active
	// challenge (idempotent path, status 200) instead of minting a new
	// one. The CLI prints a "reusing active challenge" note in that
	// case instead of implying rotation.
	Reused bool `json:"reused,omitempty"`
	// Rotated is true when the server revoked a prior active token to
	// mint this one (only when the request set force=true, status 201).
	// The CLI prints a loud "previous token revoked — update your DNS"
	// warning so the operator notices their existing TXT is now stale.
	Rotated bool `json:"rotated,omitempty"`
	// RouteTarget is the deployment's custom-domain CNAME target, when the
	// operator configured one (--custom-domain-target). Empty from an older
	// chassis or an unconfigured one.
	RouteTarget string `json:"route_target,omitempty"`
}

// HostnameStatus is the read-only state-of-the-hostname view returned
// by GET /hostnames/{hostname}/status. Lets the CLI show the current
// verify token (and verified state) WITHOUT mutating anything —
// pre-status, the only way to "see" the token was to call challenge,
// which rotated it (internal docs/todo-custom-domains.md §6a).
type HostnameStatus struct {
	Hostname
	ActiveChallenges []HostnameStatusChallenge `json:"active_challenges,omitempty"`
}

// HostnameStatusChallenge is one entry of HostnameStatus.ActiveChallenges
// — same shape as HostnameChallenge minus the issuance-only Reused /
// Rotated flags, plus diagnostic fields (expired, last error from the
// previous verify attempt).
type HostnameStatusChallenge struct {
	ID           string `json:"id"`
	Method       string `json:"method"`
	Token        string `json:"token"`
	ExpiresAt    string `json:"expires_at"`
	Expired      bool   `json:"expired,omitempty"`
	AttemptedAt  string `json:"attempted_at,omitempty"`
	LastError    string `json:"last_error,omitempty"`
	Instructions string `json:"instructions,omitempty"`
}

// HostnameVerifyResponse mirrors the /verify endpoint's success body.
type HostnameVerifyResponse struct {
	VerifiedAt string `json:"verified_at"`
	Method     string `json:"method"`
}

type listHostnamesResponse struct {
	Hostnames []Hostname `json:"hostnames"`
}

// AddHostnameRequest is the wire body POST /v1/tenants/{t}/hostnames
// expects. Hostname is canonicalized server-side; the response shows
// the canonical form back.
type AddHostnameRequest struct {
	Hostname string `json:"hostname"`
	Stack    string `json:"stack"`
}

// ListHostnames returns the active hostnames bound to the target
// tenant. `history=true` flips to all-rows mode (including revoked
// ones) for debugging "who used to own this?".
func (c *Client) ListHostnames(ctx context.Context, history bool) ([]Hostname, error) {
	endpoint := c.scopedURL("/hostnames")
	if history {
		endpoint += "?history=true"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out listHostnamesResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode list hostnames: %w", err)
	}
	return out.Hostnames, nil
}

// CapInput is one input a capability takes, or one output it answers
// with: the declaration's own field shape (chassis/capdecl), so the typed
// keys (type, enum, bounds, items, fields, schema) round-trip through
// `--json` as the admin plane sends them.
type CapInput = capdecl.Field

// Cap is one capability of the tenant's catalogue: what an active stack
// declares under CAPS/ (chassis/capdecl). Err is set, and the declaration's
// fields are empty, when the active row does not parse.
type Cap struct {
	Name        string              `json:"name"`
	Stack       string              `json:"stack"`
	Entry       int                 `json:"entry"`
	Stage       string              `json:"stage"`
	Description string              `json:"description,omitempty"`
	Input       map[string]CapInput `json:"input,omitempty"`
	Output      map[string]CapInput `json:"output,omitempty"`
	Timeout     int                 `json:"timeout,omitempty"`
	// Effect is the declaration's `effect`: read, write, or "" when it says
	// nothing.
	Effect string `json:"effect,omitempty"`
	// Parameters is the input as a JSON Schema object, derived from the
	// declaration: what a model is handed as a tool's parameters.
	Parameters json.RawMessage `json:"parameters,omitempty"`
	Err        string          `json:"err,omitempty"`
}

type listCapsResponse struct {
	Caps []Cap `json:"caps"`
}

// Call is one declared entry of a tenant's stacks: what an active stack
// declares under CALLS/ (chassis/calldecl). Err is set, and the
// declaration's fields are empty, when the active row does not parse.
type Call struct {
	Stack       string              `json:"stack"`
	Name        string              `json:"name"`
	Entry       int                 `json:"entry"`
	Stage       string              `json:"stage"`
	Description string              `json:"description,omitempty"`
	Input       map[string]CapInput `json:"input,omitempty"`
	Output      map[string]CapInput `json:"output,omitempty"`
	Timeout     int                 `json:"timeout,omitempty"`
	Err         string              `json:"err,omitempty"`
}

type listCallsResponse struct {
	Calls []Call `json:"calls"`
}

// ListCalls returns the entries the target tenant's active stacks declare.
func (c *Client) ListCalls(ctx context.Context) ([]Call, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.scopedURL("/calls"), nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out listCallsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode list calls: %w", err)
	}
	return out.Calls, nil
}

// ListCaps returns the target tenant's capability catalogue, by name.
func (c *Client) ListCaps(ctx context.Context) ([]Cap, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.scopedURL("/caps"), nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out listCapsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode list caps: %w", err)
	}
	return out.Caps, nil
}

// AddHostname claims a hostname for the target tenant against a
// specific stack. Server canonicalizes the hostname (lowercase, port-
// stripped, trailing-dot-stripped) so the returned row may differ
// from the request literal.
func (c *Client) AddHostname(ctx context.Context, req AddHostnameRequest) (*Hostname, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	endpoint := c.scopedURL("/hostnames")
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return nil, decodeError(resp)
	}
	var h Hostname
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		return nil, fmt.Errorf("decode add hostname: %w", err)
	}
	return &h, nil
}

// MintHostnameResult is the response from POST /hostnames/mint.
type MintHostnameResult struct {
	Hostname string `json:"hostname"`
	Stack    string `json:"stack"`
	URL      string `json:"url"`
}

// MintHostname mints a structured (auto-generated) hostname bound to a stack —
// verified + DKIM at mint, routable fleet-wide. Use it to give a non-web stack
// (e.g. a mail-only `_mail` channel) a reachable host with no DNS setup.
func (c *Client) MintHostname(ctx context.Context, stack string) (*MintHostnameResult, error) {
	body, err := json.Marshal(map[string]string{"stack": stack})
	if err != nil {
		return nil, err
	}
	endpoint := c.scopedURL("/hostnames/mint")
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return nil, decodeError(resp)
	}
	var out MintHostnameResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode mint hostname: %w", err)
	}
	return &out, nil
}

// AttachHostname binds an existing hostname (claimed earlier via
// AddHostname without --stack, or being re-pointed at a different
// stack) to the given stack within the active tenant.
func (c *Client) AttachHostname(ctx context.Context, hostname, stack string) (*Hostname, error) {
	body, err := json.Marshal(map[string]string{"stack": stack})
	if err != nil {
		return nil, err
	}
	endpoint := c.scopedURL("/hostnames/" + url.PathEscape(hostname) + "/attach")
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var h Hostname
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		return nil, fmt.Errorf("decode attach: %w", err)
	}
	return &h, nil
}

// CreateHostnameChallenge issues a fresh DNS-TXT or HTTP-01 challenge
// for the named hostname. Server returns the token + human-readable
// setup instructions the CLI prints verbatim.
func (c *Client) CreateHostnameChallenge(ctx context.Context, hostname, method string, force bool) (*HostnameChallenge, error) {
	body, err := json.Marshal(map[string]any{"method": method, "force": force})
	if err != nil {
		return nil, err
	}
	endpoint := c.scopedURL("/hostnames/" + url.PathEscape(hostname) + "/challenges")
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// 200 OK = idempotent reuse, 201 Created = fresh mint (incl. force
	// rotation). Decode either; the server stamps Reused/Rotated.
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, decodeError(resp)
	}
	var out HostnameChallenge
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode challenge: %w", err)
	}
	return &out, nil
}

// HostnameStatusOf reads the read-only state of a hostname (binding +
// current active/expired challenges) without rotating anything.
// Counterpart to CreateHostnameChallenge for "I just want to see what
// token is in DNS today." See internal docs/todo-custom-domains.md §6a.
func (c *Client) HostnameStatusOf(ctx context.Context, hostname string) (*HostnameStatus, error) {
	endpoint := c.scopedURL("/hostnames/" + url.PathEscape(hostname) + "/status")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out HostnameStatus
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode hostname status: %w", err)
	}
	return &out, nil
}

// VerifyHostname runs the active challenge for the named hostname
// (either DNS or HTTP method, whichever was issued). On success
// returns the verified_at timestamp; on failure decodes the server's
// "verification_failed" body so the CLI can show last_error.
func (c *Client) VerifyHostname(ctx context.Context, hostname string) (*HostnameVerifyResponse, error) {
	endpoint := c.scopedURL("/hostnames/" + url.PathEscape(hostname) + "/verify")
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(httpReq, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out HostnameVerifyResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode verify: %w", err)
	}
	return &out, nil
}

// HostnameDKIMResponse is the DKIM key of a verified hostname, and the TXT
// record that publishes it.
type HostnameDKIMResponse struct {
	Hostname  string `json:"hostname"`
	Selector  string `json:"selector"`
	PublicKey string `json:"public_key"`
	Created   bool   `json:"created"`
	Published bool   `json:"published"` // the chassis's own DNS publishes the record
	Record    struct {
		Name  string `json:"name"`
		Type  string `json:"type"`
		Value string `json:"value"`
	} `json:"record"`
}

// HostnameDKIM gives a verified hostname of the tenant a DKIM key of its
// own, if it has none, and returns it with the record to publish.
func (c *Client) HostnameDKIM(ctx context.Context, hostname string) (*HostnameDKIMResponse, error) {
	endpoint := c.scopedURL("/hostnames/" + url.PathEscape(hostname) + "/dkim")
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(httpReq, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out HostnameDKIMResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode dkim: %w", err)
	}
	return &out, nil
}

// RemoveHostname soft-deletes a hostname binding. Idempotent — the
// server returns 200 with revoked=true whether or not the row was
// present.
func (c *Client) RemoveHostname(ctx context.Context, hostname string) error {
	endpoint := c.scopedURL("/hostnames/" + url.PathEscape(hostname))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return decodeError(resp)
	}
	return nil
}

// --- traces ----------------------------------------------------------------

// TraceListResponse mirrors chassis/server/admin.traceListResponse —
// a paginated list of recent traces returned by GET /traces/requests.json.
type TraceListResponse struct {
	Traces []TraceSummary `json:"traces"`
	Total  int            `json:"total"`
}

// TraceSummary is the per-trace summary used in the list view.
type TraceSummary struct {
	RID    string `json:"rid"`
	Src    string `json:"src,omitempty"`
	Tenant string `json:"tenant,omitempty"`
	// Stack is the chassis trampoline stack the request enters at
	// (typically "boot/%/0"). Route is the destination of the first
	// stage.jump, if any — much more useful than Stack since every
	// request enters at the same trampoline.
	Stack      string `json:"stack,omitempty"`
	Route      string `json:"route,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
	DurationMs *int64 `json:"duration_ms,omitempty"`
	Status     string `json:"status"`
	// Tags name what the trace is about, in the stack's words.
	Tags map[string]string `json:"tags,omitempty"`
}

// TraceListQuery is which traces to list, newest first.
type TraceListQuery struct {
	// Limit is how many (<= 0: the server's default, 50; it lists at
	// most 500).
	Limit int
	// Grep keeps the traces that contain this text, case-insensitive.
	Grep string
	// Since and Until keep the traces that started in [Since, Until); a
	// zero one leaves that end open.
	Since, Until time.Time
}

// ListTraces fetches recent traces. See ListTracesETag for the
// ETag-aware variant; this thin wrapper is kept for callers that
// don't care about caching.
func (c *Client) ListTraces(ctx context.Context, q TraceListQuery) (*TraceListResponse, error) {
	resp, _, _, err := c.ListTracesETag(ctx, q, "")
	return resp, err
}

// ListTracesETag fetches recent traces, sending If-None-Match when
// ifNoneMatch is non-empty. Returns (resp, etag, notModified, err):
//   - notModified=true means the server returned 304 and resp is nil;
//     the caller should keep using its cached copy.
//   - on a fresh 200 response, etag is the server's new ETag — pass
//     it on the next call to short-circuit if nothing changed.
//
// q says which traces (TraceListQuery).
func (c *Client) ListTracesETag(ctx context.Context, q TraceListQuery, ifNoneMatch string) (*TraceListResponse, string, bool, error) {
	endpoint := c.tracesURL("/requests.json")
	params := url.Values{}
	if q.Limit > 0 {
		params.Set("limit", strconv.Itoa(q.Limit))
	}
	if q.Grep != "" {
		params.Set("grep", q.Grep)
	}
	if !q.Since.IsZero() {
		params.Set("since", q.Since.UTC().Format(time.RFC3339Nano))
	}
	if !q.Until.IsZero() {
		params.Set("until", q.Until.UTC().Format(time.RFC3339Nano))
	}
	if encoded := params.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, "", false, err
	}
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, "", false, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return nil, resp.Header.Get("ETag"), true, nil
	}
	if resp.StatusCode == http.StatusNotFound {
		// Three reasons for a 404 here:
		//   - chassis is running an older binary that doesn't have
		//     this endpoint yet (common right after upgrading);
		//   - chassis is running with --trace-mode=off, which gates
		//     the whole /traces/ subtree;
		//   - the address points somewhere that isn't a chassis.
		// The CLI can't distinguish from a 404 alone, so surface all
		// three so the user knows where to look.
		return nil, "", false, fmt.Errorf("trace list endpoint not found (404) — restart the chassis if you just upgraded, or check that --trace-mode is set")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", false, decodeError(resp)
	}
	var out TraceListResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, "", false, fmt.Errorf("decode trace list response: %w", err)
	}
	return &out, resp.Header.Get("ETag"), false, nil
}

// TraceResponse mirrors chassis/server/admin.traceRequestResponse — the
// aggregated view of one request returned by GET /traces/requests/{rid}.json.
type TraceResponse struct {
	RID    string `json:"rid"`
	Src    string `json:"src,omitempty"`
	Tenant string `json:"tenant,omitempty"`
	// Stack is the boot trampoline; Route is the first stage.jump's
	// destination. See TraceSummary for the rationale.
	Stack      string `json:"stack,omitempty"`
	Route      string `json:"route,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
	DurationMs *int64 `json:"duration_ms,omitempty"`
	Status     string `json:"status"`
	// Error is the request-level reason a non-ok Status occurred (the
	// pipeline error). Empty on success. Companion to Status.
	Error            string `json:"error,omitempty"`
	PayloadBytes     int64  `json:"payload_bytes,omitempty"`
	PayloadTruncated bool   `json:"payload_truncated,omitempty"`
	// Fuel is the per-request fuel consumed; BytesIn/BytesOut are the
	// request/response sizes. Promoted from the request.usage event (mirror
	// of server traceRequestResponse). Zero when absent (older/resume traces).
	Fuel      int64          `json:"fuel,omitempty"`
	BytesIn   int64          `json:"bytes_in,omitempty"`
	BytesOut  int64          `json:"bytes_out,omitempty"`
	TraceMode string         `json:"trace_mode,omitempty"`
	Steps     []TraceStep    `json:"steps"`
	In        map[string]any `json:"in,omitempty"`
	Out       any            `json:"out,omitempty"`
	// Tags name what the trace is about, in the stack's words.
	Tags map[string]string `json:"tags,omitempty"`
	// Continuation links the two halves of a suspended run.
	Continuation *TraceContinuation `json:"continuation,omitempty"`

	client *Client // set by GetTrace, for LoadStepBody
}

// TraceContinuation is the link between a request that suspended and the
// traces of what resumed it.
type TraceContinuation struct {
	Self              string        `json:"self"` // "origin" | "resume"
	RunContinuationID string        `json:"run_continuation_id,omitempty"`
	OriginRID         string        `json:"origin_rid,omitempty"`
	Resumes           []TraceResume `json:"resumes,omitempty"`
}

// TraceResume is one resumed stage of a run.
type TraceResume struct {
	RID   string `json:"rid"`
	Stage string `json:"stage"`
}

// TraceModel is what a model call was.
type TraceModel struct {
	Kind      string `json:"kind"`
	Provider  string `json:"provider,omitempty"`
	Model     string `json:"model,omitempty"`
	TokensIn  int64  `json:"tokens_in,omitempty"`
	TokensOut int64  `json:"tokens_out,omitempty"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
	Retries   int    `json:"retries,omitempty"`
	Routing   string `json:"routing,omitempty"`
	ErrorCode string `json:"error_code,omitempty"`
}

type TraceStep struct {
	Name            string `json:"name"`
	Operation       string `json:"operation,omitempty"`
	Transport       string `json:"transport,omitempty"`
	Stack           string `json:"stack,omitempty"`
	Scope           int    `json:"scope"`
	StartedAt       string `json:"started_at,omitempty"`
	FinishedAt      string `json:"finished_at,omitempty"`
	DurationMs      int64  `json:"duration_ms"`
	Status          string `json:"status"`
	InputBytes      int64  `json:"input_bytes"`
	OutputBytes     int64  `json:"output_bytes"`
	InputTruncated  bool   `json:"input_truncated,omitempty"`
	OutputTruncated bool   `json:"output_truncated,omitempty"`
	Error           string `json:"error,omitempty"`
	In              any    `json:"in,omitempty"`
	Out             any    `json:"out,omitempty"`
	Passes          int    `json:"passes,omitempty"`
	StopReason      string `json:"stop_reason,omitempty"`
	// BodyRef says In and Out are not in the document: LoadStepBody fetches
	// them. Opaque, and only ever handed back.
	BodyRef string      `json:"body_ref,omitempty"`
	Model   *TraceModel `json:"model,omitempty"`
	// StackVersion is the version of Stack this step's rule came from.
	StackVersion int64 `json:"stack_version,omitempty"`
}

// TraceNotFoundError marks a 404 from the trace endpoint so the caller
// can produce a friendly "no trace for rid …" message instead of the
// raw HTTP error.
type TraceNotFoundError struct{ RID string }

func (e *TraceNotFoundError) Error() string {
	return fmt.Sprintf("no trace for rid %q", e.RID)
}

// GetTrace fetches the aggregate trace document for rid. When full is
// true the response also embeds in/out payloads (only present when the
// chassis is running with --trace-mode=full).
//
// Returns *TraceNotFoundError if the server returns 404 — handlers can
// type-assert to print a friendlier error.
//
// Also returns the raw response bytes so callers that want to emit the
// untouched JSON (e.g. `txco trace --json`) don't have to re-encode.
func (c *Client) GetTrace(ctx context.Context, rid string, full bool) (*TraceResponse, []byte, error) {
	endpoint := c.tracesURL("/requests/" + url.PathEscape(rid) + ".json")
	if full {
		endpoint += "?include=full"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil, &TraceNotFoundError{RID: rid}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, decodeError(resp)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("read trace response: %w", err)
	}
	var out TraceResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, nil, fmt.Errorf("decode trace response: %w", err)
	}
	out.client = c
	return &out, body, nil
}

// LoadStepBody fills a step's In and Out when they are not in the document. A
// step that has them, or never had any, is left alone. A body that did not
// survive (a run the chassis shut down on writes its document first) is an
// error the caller can show.
func (r *TraceResponse) LoadStepBody(ctx context.Context, step *TraceStep) error {
	if step.BodyRef == "" || step.In != nil || step.Out != nil || r.client == nil {
		return nil
	}
	endpoint := r.client.tracesURL("/requests/" + url.PathEscape(r.RID) + "/body?ref=" + url.QueryEscape(step.BodyRef))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if err := r.client.applyAuth(req, nil); err != nil {
		return err
	}
	resp, err := r.client.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("this step's bodies are not available")
	}
	if resp.StatusCode != http.StatusOK {
		return decodeError(resp)
	}
	var body struct {
		In  any `json:"in"`
		Out any `json:"out"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return fmt.Errorf("decode step body: %w", err)
	}
	step.In, step.Out = body.In, body.Out
	return nil
}

// HTTPError captures a server-side JSON error response in a typed
// form so callers can branch on status (`errors.As`) without parsing
// the rendered string. The `Code` field is the `error` value the
// chassis writes (e.g. `base_hash_mismatch`, `file_not_found`); the
// `Detail` map carries actionable context (current_hash, path, etc.).
type HTTPError struct {
	StatusCode int
	Status     string
	Code       string
	Message    string
	Detail     map[string]any
	Raw        string
	// Server and CFRay are captured from the response headers so a 5xx can be
	// attributed to the layer that produced it: a Cloudflare edge 502/504 (the
	// worker may still be running, just slow — the apply usually lands anyway)
	// vs a real worker 5xx like `database is locked`. Error() surfaces them on
	// every 5xx so the failure line is self-describing without TXCO_VERBOSE.
	Server string
	CFRay  string
}

// edge reports whether this response was generated by the Cloudflare edge
// (cf-ray header present, or Server: cloudflare) rather than the origin worker.
func (e *HTTPError) edge() bool {
	return e.CFRay != "" || strings.Contains(strings.ToLower(e.Server), "cloudflare")
}

// originTag annotates a 5xx with where it came from — the single most useful
// fact when an `apply` fails: did the edge time out in front of a working
// worker, or did the worker itself error? Empty for <500 (the tag would just
// be noise on a 4xx the caller already understands).
func (e *HTTPError) originTag() string {
	if e.StatusCode < 500 {
		return ""
	}
	where := "origin=worker"
	if e.edge() {
		where = "origin=cloudflare-edge"
	}
	tag := " [" + where
	if e.CFRay != "" {
		tag += " cf-ray=" + e.CFRay
	}
	if e.Server != "" {
		tag += " server=" + e.Server
	}
	return tag + "]"
}

func (e *HTTPError) Error() string {
	var base string
	if e.Code == "" {
		base = fmt.Sprintf("%s: %s", e.Status, e.Raw)
	} else {
		// Lead with code, then the human message (the server's humanMessage) —
		// previously dropped, which is why a 403 read as a bare "capability_denied
		// (detail=map[])". Append detail only when present.
		msg := e.Code
		if e.Message != "" {
			msg += ": " + e.Message
		}
		if len(e.Detail) > 0 {
			base = fmt.Sprintf("%s: %s (detail=%v)", e.Status, msg, e.Detail)
		} else {
			base = fmt.Sprintf("%s: %s", e.Status, msg)
		}
	}
	return base + e.originTag()
}

// IsRetryable reports whether err is a transient failure worth retrying with
// backoff: a 5xx or 429 response (gateway timeouts, `database is locked`,
// overload), or a transport-layer network error (dial refused, TLS, timeout).
// Fatal 4xx (validation, auth, not-found) and a caller-canceled context are
// NOT retryable.
func IsRetryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var he *HTTPError
	if errors.As(err, &he) {
		return he.StatusCode == http.StatusTooManyRequests ||
			(he.StatusCode >= 500 && he.StatusCode <= 599)
	}
	// Not an HTTP-status error → it came back from the transport layer
	// (prettifyNetworkError wraps dial/TLS/timeout). Worth a retry.
	return true
}

func decodeError(resp *http.Response) error {
	body, _ := io.ReadAll(resp.Body)
	out := &HTTPError{
		StatusCode: resp.StatusCode,
		Status:     resp.Status,
		Raw:        strings.TrimSpace(string(body)),
		Server:     resp.Header.Get("Server"),
		CFRay:      resp.Header.Get("Cf-Ray"),
	}
	var er ErrorResponse
	if json.Unmarshal(body, &er) == nil && er.Error != "" {
		out.Code = er.Error
		out.Message = er.Message
		out.Detail = er.Detail
	}
	return out
}

// ---------- Per-tenant secret store ----------
//
// Wire shapes mirror chassis/server/admin/secret_endpoints.go. Two
// response shapes: `Secret` (metadata-only — for list, show, create,
// patch, rotate, revoke) and `SecretWithValue` (carries cleartext —
// ONLY for generate and rotate-generated; value is base64-url no-pad).
// See internal docs/todo-secret-store.md §5-§6.

// Secret is the metadata view of a tenant_secrets row. NEVER contains
// a value field — the only paths that return cleartext are
// GenerateSecret and RotateSecretGenerated, both via SecretWithValue.
type Secret struct {
	SecretID      string `json:"secret_id"`
	TenantID      string `json:"tenant_id"`
	Stack         string `json:"stack,omitempty"`
	Name          string `json:"name"`
	Description   string `json:"description,omitempty"`
	CreatedAt     string `json:"created_at"`
	CreatedBy     string `json:"created_by,omitempty"`
	LastRotatedAt string `json:"last_rotated_at,omitempty"`
	KeyVersion    int    `json:"key_version"`
	VersionNo     int    `json:"version_no"`
	// Pull is the pull policy: "none", "reviewed" or "any". Empty from a
	// chassis that predates it, which is "none".
	Pull string `json:"pull,omitempty"`
}

// SecretWithValue is the response shape from GenerateSecret and
// RotateSecretGenerated — the only two paths that return cleartext.
// `Value` is base64-url no-padding encoded random bytes.
type SecretWithValue struct {
	Secret Secret `json:"secret"`
	Value  string `json:"value"`
}

// CreateSecretRequest mirrors the JSON shape POST /secrets accepts.
// Value is the operator-supplied cleartext; the server NEVER returns
// it back in any response.
type CreateSecretRequest struct {
	Name        string `json:"name"`
	Value       string `json:"value"`
	Description string `json:"description,omitempty"`
	Stack       string `json:"stack,omitempty"`
}

// GenerateSecretRequest is the body for POST /secrets/generate. The
// server mints ByteLen random bytes (default 32) and returns the
// base64-url encoded value exactly once.
type GenerateSecretRequest struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Stack       string `json:"stack,omitempty"`
	ByteLen     int    `json:"byte_len,omitempty"`
}

type listSecretsResponse struct {
	Secrets []Secret `json:"secrets"`
}

type secretResponse struct {
	Secret Secret `json:"secret"`
}

// ListSecrets returns active secrets in the active tenant (both
// tenant-wide and stack-scoped). Metadata only — the wire never
// carries a value field on this path.
func (c *Client) ListSecrets(ctx context.Context) ([]Secret, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.scopedURL("/secrets"), nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out listSecretsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode list secrets: %w", err)
	}
	return out.Secrets, nil
}

// GetSecret returns metadata for one secret. `stack` selects the
// stack-scoped row; empty string selects the tenant-wide row.
func (c *Client) GetSecret(ctx context.Context, name, stack string) (*Secret, error) {
	endpoint := c.scopedURL("/secrets/" + url.PathEscape(name))
	if stack != "" {
		endpoint += "?stack=" + url.QueryEscape(stack)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out secretResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode get secret: %w", err)
	}
	return &out.Secret, nil
}

// CreateSecret stores an operator-supplied value. Server returns
// metadata only — the operator already has the cleartext.
func (c *Client) CreateSecret(ctx context.Context, req CreateSecretRequest) (*Secret, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.scopedURL("/secrets"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return nil, decodeError(resp)
	}
	var out secretResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode create secret: %w", err)
	}
	return &out.Secret, nil
}

// GenerateSecret mints a fresh random value server-side and returns
// it once. The caller is responsible for surfacing the value to the
// operator (e.g. printing to terminal) — no other endpoint can
// retrieve it later.
func (c *Client) GenerateSecret(ctx context.Context, req GenerateSecretRequest) (*SecretWithValue, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.scopedURL("/secrets/generate"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return nil, decodeError(resp)
	}
	var out SecretWithValue
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode generate secret: %w", err)
	}
	return &out, nil
}

// UpdateSecretDescription PATCHes the description only. The server
// rejects any body that includes a `name` field (immutable per
// design §1.7).
func (c *Client) UpdateSecretDescription(ctx context.Context, name, stack, newDescription string) (*Secret, error) {
	body, err := json.Marshal(map[string]string{"description": newDescription})
	if err != nil {
		return nil, err
	}
	endpoint := c.scopedURL("/secrets/" + url.PathEscape(name))
	if stack != "" {
		endpoint += "?stack=" + url.QueryEscape(stack)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out secretResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode patch secret: %w", err)
	}
	return &out.Secret, nil
}

// SetSecretPolicy sets a secret's pull policy ("none", "reviewed" or "any")
// and nothing else: whether work dispatched somewhere else may be handed
// the secret itself.
func (c *Client) SetSecretPolicy(ctx context.Context, name, stack, pull string) (*Secret, error) {
	body, err := json.Marshal(map[string]string{"pull": pull})
	if err != nil {
		return nil, err
	}
	endpoint := c.scopedURL("/secrets/" + url.PathEscape(name) + "/policy")
	if stack != "" {
		endpoint += "?stack=" + url.QueryEscape(stack)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out secretResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode secret policy: %w", err)
	}
	return &out.Secret, nil
}

// RotateSecret writes a new version under the same name with an
// operator-supplied value.
func (c *Client) RotateSecret(ctx context.Context, name, stack, newValue string) (*Secret, error) {
	body, err := json.Marshal(map[string]string{"value": newValue})
	if err != nil {
		return nil, err
	}
	endpoint := c.scopedURL("/secrets/" + url.PathEscape(name) + "/rotate")
	if stack != "" {
		endpoint += "?stack=" + url.QueryEscape(stack)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out secretResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode rotate secret: %w", err)
	}
	return &out.Secret, nil
}

// RotateSecretGenerated mints a fresh random value, writes a new
// version under the same name, and returns the value once.
func (c *Client) RotateSecretGenerated(ctx context.Context, name, stack string, byteLen int) (*SecretWithValue, error) {
	body, err := json.Marshal(map[string]int{"byte_len": byteLen})
	if err != nil {
		return nil, err
	}
	endpoint := c.scopedURL("/secrets/" + url.PathEscape(name) + "/rotate-generated")
	if stack != "" {
		endpoint += "?stack=" + url.QueryEscape(stack)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.applyAuth(httpReq, body); err != nil {
		return nil, err
	}
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out SecretWithValue
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode rotate-generated: %w", err)
	}
	return &out, nil
}

// RevokeSecret soft-deletes the active row. Returns nil on 204.
func (c *Client) RevokeSecret(ctx context.Context, name, stack string) error {
	endpoint := c.scopedURL("/secrets/" + url.PathEscape(name))
	if stack != "" {
		endpoint += "?stack=" + url.QueryEscape(stack)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return decodeError(resp)
	}
	return nil
}

// Connection is one of a tenant's connections (chassis/connection): a
// principal's identity at an outside service. Metadata only; no endpoint
// returns material.
type Connection struct {
	ID               string   `json:"id"`
	Principal        string   `json:"principal"`
	Provider         string   `json:"provider"`
	Label            string   `json:"label,omitempty"`
	Kind             string   `json:"kind"`
	Subject          string   `json:"subject,omitempty"`
	Account          string   `json:"account,omitempty"`
	Status           string   `json:"status"`
	Scopes           []string `json:"scopes"`
	Generation       int64    `json:"generation"`
	ExpiresAt        string   `json:"expires_at,omitempty"`
	RefreshExpiresAt string   `json:"refresh_expires_at,omitempty"`
	CreatedBy        string   `json:"created_by"`
	CreatedAt        string   `json:"created_at"`
	UpdatedAt        string   `json:"updated_at"`
}

type listConnectionsResponse struct {
	Connections []Connection `json:"connections"`
}

// ListConnections lists a principal's connections, or a provider's: pass
// one of them.
func (c *Client) ListConnections(ctx context.Context, principal, provider string) ([]Connection, error) {
	q := url.Values{}
	if principal != "" {
		q.Set("principal", principal)
	}
	if provider != "" {
		q.Set("provider", provider)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.scopedURL("/connections?"+q.Encode()), nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError(resp)
	}
	var out listConnectionsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode list connections: %w", err)
	}
	return out.Connections, nil
}

// RevokeConnection removes a principal's connection at a provider.
func (c *Client) RevokeConnection(ctx context.Context, principal, provider string) error {
	q := url.Values{"principal": {principal}, "provider": {provider}}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.scopedURL("/connections?"+q.Encode()), nil)
	if err != nil {
		return err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return decodeError(resp)
	}
	return nil
}
