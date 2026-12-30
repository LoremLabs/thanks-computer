package processor

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	radix "github.com/hashicorp/go-immutable-radix"
	"github.com/kvtools/valkeyrie/store"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/admission"
	"github.com/loremlabs/thanks-computer/chassis/allowance"
	"github.com/loremlabs/thanks-computer/chassis/attach"
	authregistry "github.com/loremlabs/thanks-computer/chassis/auth/registry"
	"github.com/loremlabs/thanks-computer/chassis/authn"
	"github.com/loremlabs/thanks-computer/chassis/compute"
	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/continuation"
	"github.com/loremlabs/thanks-computer/chassis/dbcache"
	"github.com/loremlabs/thanks-computer/chassis/egress"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/jsonx"
	"github.com/loremlabs/thanks-computer/chassis/logging"
	"github.com/loremlabs/thanks-computer/chassis/metrics"
	"github.com/loremlabs/thanks-computer/chassis/operation"
	"github.com/loremlabs/thanks-computer/chassis/opname"
	"github.com/loremlabs/thanks-computer/chassis/outlet"
	"github.com/loremlabs/thanks-computer/chassis/registry"
	"github.com/loremlabs/thanks-computer/chassis/resonator"
	"github.com/loremlabs/thanks-computer/chassis/secrets"
	"github.com/loremlabs/thanks-computer/chassis/surface"
	"github.com/loremlabs/thanks-computer/chassis/tenants"
	"github.com/loremlabs/thanks-computer/chassis/trace"
	"github.com/loremlabs/thanks-computer/chassis/txcguard"
	"github.com/loremlabs/thanks-computer/chassis/txcl"
	"github.com/loremlabs/thanks-computer/chassis/txcl/ast"
	"github.com/loremlabs/thanks-computer/chassis/txcl/runtime"
	"github.com/loremlabs/thanks-computer/chassis/uploads"
	"github.com/loremlabs/thanks-computer/chassis/usage"
	"github.com/loremlabs/thanks-computer/chassis/utils/filematch"
	"github.com/loremlabs/thanks-computer/chassis/workspace"
)

// normalizeSelectPath converts a txcl-style envelope path into the
// dotted form gjson/sjson expect: `@foo` → `_txc.foo`, leading `.`
// stripped. Same shape as chassis/ops/copy.go's normalizePath; kept
// local to avoid a processor→ops import dependency.
func normalizeSelectPath(p string) string {
	if strings.HasPrefix(p, "@") {
		return "_txc." + strings.TrimPrefix(p, "@")
	}
	return strings.TrimPrefix(p, ".")
}

// CREATE TABLE ops (stack TEXT, scope INTEGER, txcl TEXT, mock_req TEXT, mock_res TEXT);

// Unit is the chassis's per-process processor handle. RuntimeDB holds
// content (ops, stacks, versions, files, tenants) and is always present.
// AuthDB holds identity (actors, keys, memberships, invitations, browser
// sessions) and is nil on data-plane-only chassis where the admin
// personality isn't active.
type Unit struct {
	// detached is the detached ops running here now, for a stopping node
	// to end (detached_stop.go).
	detached detachedStops

	// frozen holds the private copies of a tenant's rules that requests
	// were moved to when their mirror retired (opstack_pin.go), so the
	// requests of one tenant share one. Guarded by frozenMu.
	frozenMu sync.Mutex
	frozen   map[frozenKey]*frozenOpstack

	Conf      config.Config
	Logger    *zap.Logger
	Kv        store.Store
	RuntimeDB *sql.DB
	// RuntimeDialect is the SQL dialect of RuntimeDB, derived once from the
	// runtime DSN. Today always SQLite (the runtime DSN is file:); it exists
	// so the runtime write path is dialect-portable ahead of the cloud
	// service moving the runtime store to Postgres. Admin direct-tx writers
	// and the control-publish pump read it via pu.RuntimeDialect; the stores
	// carry their own copy via their constructors. Note: dbcache snapshot
	// reads are always SQLite regardless of this value (the mirror is a
	// :memory: SQLite dump), so mirror/snapshot readers pass registry.SQLite,
	// not this field. See docs/todo-runtime-postgres.md.
	RuntimeDialect authregistry.Dialect
	AuthDB         *sql.DB
	Dbc            *dbcache.DbCache
	Mc             *metrics.Metrics
	mu             sync.Mutex
	Bus            chan<- *event.Envelope
	Reg            registry.Registry
	Mux            *radix.Tree
	HTTPClient     *http.Client

	// opsIdx caches the current snapshot's parsed, scope-sorted ops so
	// the per-scope hot path skips SQL and txcl re-parsing. Lazily
	// built; invalidated by snapshot-handle identity + Dbc generation.
	// See opsindex.go.
	opsIdx atomic.Pointer[opsIndex]

	// Runs is the continuation store wrapper. Used only on the barrier
	// (async) path; nil-safe — the sync fast path never touches it.
	Runs            *continuation.Runs
	CallbackBaseURL string

	// Sink spawns resume traces from background goroutines (local
	// async; future similar work). The same sink the web personality
	// uses, exposed here so chassis-internal goroutines that outlive
	// their originating request can write traces too. Nil-safe — when
	// unset, local async still functions but the resume work is
	// untraced (used in unit tests + non-server contexts).
	Sink trace.Sink

	// Work tracks pipeline work that outlives its request goroutine — a
	// continuation's detached tail, a local async op, a worker callback's
	// resume — so shutdown can let it finish before cancelling. Nil-safe.
	Work *Tracker

	// Live is the registry of the runs in flight in this process, by rid,
	// so one can be named and aborted (the admin plane's run endpoints,
	// txco://run/abort). The server registers each request goroutine's
	// run; the pin sites here keep the entry current. Nil-safe.
	Live *LiveRuns

	// MCPSessions caches server-minted `Mcp-Session-Id` values per
	// (tenant, endpoint) so hot MCP paths skip the init lifecycle
	// (3 HTTPS round-trips → 1). Nil-safe — when unset, ExecMCPHTTP
	// runs the full lifecycle every call (test default; backwards-
	// compatible).
	MCPSessions *mcpSessionCache

	// Computes runs op:// computes resolved to "compute://<alg>/<digest>".
	// nil-safe: ExecCompute fails loudly if a compute:// op fires while
	// this is unset (no engine wired). Set when the chassis is built with
	// a compute runtime.
	Computes compute.Runner

	// Workspaces runs workspace://<name>/<verb> ops: an owned, stateful
	// execution environment per (tenant, stack, name), backed by the
	// provider named by --workspace-provider. nil-safe: ExecWorkspace
	// fails loudly if a workspace:// op fires while this is unset (no
	// provider configured, or the local provider refused without
	// --workspace-allow-local).
	Workspaces *workspace.Manager

	// TreeBundles reads a stack tree's bundle by its sha256 (chassis/stackdir)
	// for a workspace exec that asks for it with `cwd = "$TXCO_STACK_DIR"`:
	// the chassis file store. nil-safe: such an exec fails in-band with
	// stack_dir_unavailable.
	TreeBundles TreeBundleSource

	// Grants hands a run grant to a command: `workspace://<name>/exec WITH
	// grant = <id>`. nil-safe: the op fails in-band when unset (this node
	// opened no identity store).
	Grants GrantHandoff

	// Caps finds who answers a capability on this chassis: the tenant's
	// active stack that declares it, and the declaration. A `cap://` whose
	// name is declared here runs in process on the call engine (cap.go);
	// one that is not goes up to the parent. nil-safe: a chassis with none
	// declares nothing here.
	Caps CapLookup

	// CallDecls finds a declared entry of a stack (CALLS/<name>.yaml): what
	// `WITH entry` on a call:// resolves through (call.go). nil-safe: a
	// chassis with none declares no entries.
	CallDecls CallLookup

	// Attachments is the registry of attached transports — a live resource
	// in a workspace (a PTY, or a workspace-local service) bound to one
	// WebSocket session for the life of a lease. The `workspace://<name>/attach`
	// and `/connect` ops create bindings here; the websocket personality
	// pumps them. nil-safe: both fail in-band when unset.
	Attachments *attach.Registry

	// Surface is the hub of shared screens (chassis/surface): sessions the
	// `txco://surface/attach` op binds to a share publish or receive its
	// frames through it, with no run per frame. The IRC personality tells
	// it who may. nil-safe: the ops fail in-band when unset.
	Surface *surface.Hub

	// Uploads are the files irc clients put for others to open by a link
	// (--irc-uploads): the irc personality makes them, and the
	// `txco://upload/open` op opens one for a stack's web rule. nil: none.
	Uploads *uploads.Uploads

	// Usage is the usage sink. nil-safe. When set, each compute or
	// workspace invocation emits a usage event (src="compute" /
	// src="workspace") alongside the per-request one.
	Usage usage.Sink

	// Allowances is the tenant-defined fuel budget store (txco://allowance/*
	// and the admin API share it, so a definition set on this node is seen
	// at once by its charges). nil when no KV store is configured.
	Allowances *allowance.Store

	// Secrets is the per-tenant secret-store Resolver. Non-nil when
	// --secret-master-key is configured AND its file loads cleanly at
	// boot; nil otherwise. PR 3 will consult this from the processor
	// splice that populates op.Secrets between WHEN/SET/SELECT/WITH
	// decoration and Exec. While Secrets is nil, any op with
	// `secrets` in its WITH clause must fail loud with
	// `secret_store_unavailable` rather than silently skip.
	Secrets *secrets.Resolver

	// Connections resolves `secrets.headers.<h>.connection = "<provider>"`
	// on an https op to the pinned principal's token at that provider
	// (chassis/connection). Set by the server; nil-safe — a ref then
	// answers txco_connection_unavailable as data.
	Connections ConnectionUse

	// Outlets runs outlet://<name>/<op>: pooled, bounded calls to external
	// services a stack declared under OUTLETS/, credentials held by the
	// chassis. nil-safe — an outlet op then reports txco_outlet_unavailable
	// as data. Set by the server (chassis/server) once the egress guard and
	// the secret resolver exist.
	Outlets *outlet.Runtime

	// Admission gates the one-time _sys -> concrete-tenant handoff: a
	// suspended/disabled tenant is denied (402/403) before its stack
	// runs. nil-safe — when unset every tenant is admitted (the test and
	// non-server default). Set by the server from a dbcache-backed
	// provider rebuilt on every reload.
	Admission admission.Provider
}

// StagePartsRE Set compile limit for stage
var StagePartsRE = regexp.MustCompile(`(.*)\/+(\d+)$`)

// ctxKeyType is unexported so it can't collide with other packages'
// context keys. We use a single value of it for the opstack snapshot.
type ctxKeyType struct{ name string }

// ctxKeyOpstackSnap carries the rules a request is served with: the
// request's *opstackPin (opstack_pin.go), or a *sql.DB of the caller's own
// (a resumed run's frozen opstack). Read it through opstackDB. See the
// comment on Run for the snapshot rationale.
var ctxKeyOpstackSnap = ctxKeyType{name: "opstack-snapshot"}

// ctxKeyTenant carries the tenant slug a request was routed to (from
// `_txc.tenant`, stamped by ingress). It is captured once on the first
// Run and pinned for the whole request — every recursive stage,
// including EXEC/goto stage jumps, resolves ops only within this
// tenant. Pinning at first Run (rather than re-reading `_txc.tenant`
// each stage) is the security property: a rule cannot mutate
// `_txc.tenant` mid-pipeline to escape into another tenant's stacks.
var ctxKeyTenant = ctxKeyType{name: "tenant-scope"}

// ctxKeySource carries the originating inlet (`_txc.src`, stamped by ingress:
// "lmtp"/"http"/"cron"/…). Pinned once on the first Run exactly like
// ctxKeyTenant, so a privileged op can trust "this request really came from
// inlet X" even if a rule rewrites `_txc.src` mid-pipeline via `SET @src`.
// See SourceScope — txco://relay gates on it.
var ctxKeySource = ctxKeyType{name: "source-scope"}

// ctxKeyStack carries the stack of the RULE being dispatched (`op.Stack`, e.g.
// "web" or its slot "web/canary"). Unlike the tenant and source pins it is
// not request-wide: it is set per op, at dispatch, because a request crosses
// stacks (boot → service, a cross-stack `_txc.goto`). It answers "whose rule
// is calling me" from the deployed rule itself — see StackScope.
var ctxKeyStack = ctxKeyType{name: "stack-scope"}

// ctxKeyResumeRun carries the identity of an already-created run while a
// continuation is being resumed. When present, suspendBarrierScope reuses
// this run (a later async barrier on the SAME run = new stage docs, not a
// new run) and skips the client 202 (no client is waiting — it already
// got its 202 on the original request).
//
// The seg* fields describe the resume SEGMENT this ctx is executing — the
// stage it resumed from, the fuel meter and envelope size at segment start,
// and the wall-clock start. The silent re-suspend branches read them to
// bill the segment's fuel delta (emitResumeSegmentUsage): a segment that
// ends by suspending again would otherwise reach the envelope meter but
// never a usage line, because the final resume's delta subtracts only the
// LAST suspend's baseline.
type resumeIdent struct {
	runID, rcid string
	segStage    string
	segFuel     int64
	segBytes    int
	segStart    time.Time
}

var ctxKeyResumeRun = ctxKeyType{name: "resume-run"}

func withResumeRun(ctx context.Context, ri resumeIdent) context.Context {
	return context.WithValue(ctx, ctxKeyResumeRun, ri)
}

func resumeRunFrom(ctx context.Context) (resumeIdent, bool) {
	ri, ok := ctx.Value(ctxKeyResumeRun).(resumeIdent)
	return ri, ok && ri.runID != ""
}

// ctxKeyDeferredRun carries the run identity once a deferred-join op has been
// dispatched (internal docs/todo-deferred-join.md). It threads forward through the
// recursive Run calls so every later scope boundary knows to consult the
// run's pending joins (the floor check) and so a later same-scope barrier on
// the SAME run reuses this identity instead of minting a second run. Absent
// on the overwhelming common path (no deferred op dispatched) ⇒ the join
// check is skipped entirely, so there is zero overhead for ordinary runs.
//
// Carries rcid as well as runID because the deferred run is created up front
// (at dispatch, while the client is still attached): a later join suspend
// emits the FIRST client 202 and needs the run-continuation id for the poll
// URL — unlike the resume identity, which already handed the client its 202.
type deferredIdent struct{ runID, rcid string }

var ctxKeyDeferredRun = ctxKeyType{name: "deferred-run"}

func withDeferredRun(ctx context.Context, runID, rcid string) context.Context {
	return context.WithValue(ctx, ctxKeyDeferredRun, deferredIdent{runID: runID, rcid: rcid})
}

func deferredRunFrom(ctx context.Context) (deferredIdent, bool) {
	di, ok := ctx.Value(ctxKeyDeferredRun).(deferredIdent)
	return di, ok && di.runID != ""
}

// WithTenant pins a tenant slug onto ctx for op resolution. Exposed for
// callers that drive Run/OpsForStage outside the normal ingress path
// (and for tests). Within the normal data plane, Run pins this itself
// from the envelope's `_txc.tenant`.
func WithTenant(ctx context.Context, slug string) context.Context {
	// Record the resolved tenant for usage attribution from immutable
	// pipeline state (see TenantObserver). No-op when no observer is attached.
	tenantObserverFromContext(ctx).observe(slug)
	// And for the live-run registry, which answers "whose run is this" to an
	// abort by the same pinned fact. No-op when the run is not registered.
	liveRunFromContext(ctx).setTenant(slug)
	return context.WithValue(ctx, ctxKeyTenant, slug)
}

// tenantScope returns the pinned tenant slug, or "" if the request is
// untenanted (boot/% fallback, system paths, tests). An empty scope
// means the op lookup is NOT tenant-filtered — preserving the legacy
// global behavior for un-routed requests, which never carry
// attacker-controlled tenant context.
func tenantScope(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyTenant).(string); ok {
		return v
	}
	return ""
}

// TenantScope exposes the pinned request tenant slug to bundled ops outside
// this package (e.g. txco://sendmail's From-domain anti-spoof check). It is
// the trusted, immutable tenant pinned at first Run — NOT the mutable
// `_txc.tenant` envelope field, which a mid-pipeline op could overwrite.
func TenantScope(ctx context.Context) string { return tenantScope(ctx) }

// WithSource pins the request's originating inlet (`_txc.src`) into context.
// Exposed for tests and out-of-band callers; the data plane pins it itself on
// the first Run (see Run).
func WithSource(ctx context.Context, src string) context.Context {
	return context.WithValue(ctx, ctxKeySource, src)
}

// sourceScope returns the pinned originating inlet, or "" if unknown
// (untenanted/system paths, tests that don't pin it).
func sourceScope(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeySource).(string); ok {
		return v
	}
	return ""
}

// SourceScope exposes the pinned originating inlet to bundled ops outside this
// package. Like TenantScope it is captured at first Run from the ingress stamp,
// so it is the trusted answer to "which inlet started this request" — NOT the
// mutable `_txc.src` envelope field, which a rule could rewrite via `SET @src`.
// Privileged egress ops (e.g. txco://relay) gate on it.
func SourceScope(ctx context.Context) string { return sourceScope(ctx) }

// RunScope exposes the id of the continuation run this request executes as
// part of — a resumed run, or the run a deferred-join op created — or ""
// on an ordinary request. It is the trusted answer to "which run is
// calling": the identity the processor pinned, never an envelope field.
// The state ops record it as a transition's cause.
func RunScope(ctx context.Context) string {
	if ri, ok := resumeRunFrom(ctx); ok {
		return ri.runID
	}
	if di, ok := deferredRunFrom(ctx); ok {
		return di.runID
	}
	return ""
}

// WithStack pins the dispatching rule's stack into context. Exposed for tests
// and out-of-band callers; the data plane pins it itself in dispatch.
func WithStack(ctx context.Context, stack string) context.Context {
	return context.WithValue(ctx, ctxKeyStack, stack)
}

// StackScope exposes the stack whose rule dispatched the running op, or "" if
// unknown. It is the trusted answer to "which stack is calling": it comes
// from the deployed rule (`op.Stack`), NOT from `_txc.op`, which is an
// envelope field — the chassis overwrites that one right before dispatch, but
// parsing it back is fragile (names contain slashes) and a handler should
// never take identity from the envelope. A slot is baked into the name
// ("web/canary"); callers that mean "the deployed stack" reduce it (see
// authn.BaseStack). The identity ops use it to stamp and check which stack
// owns a principal.
func StackScope(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyStack).(string); ok {
		return v
	}
	return ""
}

// PrincipalScope returns the id of the principal the request acts as
// (`pony:paris`, `user:usr_…`), or "" when no one signed in. It is the
// trusted answer: the head that verified the password pinned it on the
// dispatch context (authn.WithAuthenticated). `_txc.principal` is a
// read-only copy for stacks; access decisions read this.
func PrincipalScope(ctx context.Context) string {
	a, _ := authn.AuthenticatedFrom(ctx)
	return a.Principal.ID
}

// stampPrincipal makes the envelope's `_txc.principal` equal the pin: the
// principal, its kind and the credential when a head pinned one; nothing at
// all when none did. So no client, stored payload or earlier hop can bring a
// principal in — the only way one enters is a head's verified login.
func stampPrincipal(ctx context.Context, raw string) string {
	a, ok := authn.AuthenticatedFrom(ctx)
	if !ok {
		if gjson.Get(raw, "_txc.principal").Exists() {
			raw, _ = sjson.Delete(raw, "_txc.principal")
		}
		return raw
	}
	raw, _ = sjson.Set(raw, "_txc.principal", map[string]string{
		"id": a.Principal.ID, "kind": string(a.Principal.Kind), "credential": a.Credential,
	})
	return raw
}

// withPrincipalFrom re-pins the principal from a chassis-stamped envelope —
// the scope-entry envelope a continuation captured at suspend, which
// stampPrincipal wrote and no rule can (`_txc.principal` is reserved).
func withPrincipalFrom(ctx context.Context, scopeEnvelope string) context.Context {
	p := gjson.Get(scopeEnvelope, "_txc.principal")
	if !p.Exists() {
		return ctx
	}
	principal, err := authn.ParsePrincipal(p.Get("id").String())
	if err != nil {
		return ctx
	}
	return authn.WithAuthenticated(ctx, authn.Authenticated{Principal: principal, Credential: p.Get("credential").String()})
}

// tenantExists reports whether a non-revoked tenant with this slug
// exists in the opstack snapshot. Used to validate a boot re-tenant
// target before rebinding the pin.
func (pu *Unit) tenantExists(ctx context.Context, slug string) bool {
	var one int
	err := pu.opstackDB(ctx).QueryRowContext(ctx,
		`SELECT 1 FROM tenants WHERE slug = ? AND revoked_at IS NULL`, slug).Scan(&one)
	return err == nil
}

// maybeRetenant implements the one-way `_sys` -> concrete-tenant
// transition. It is the ONLY place a request's pinned tenant may
// change after the first Run.
//
// It fires only when the request is currently pinned to the system
// tenant — i.e. it arrived via the ingress-miss / boot path — and an
// operator-authored boot rule has rewritten `_txc.tenant` to a
// different, existing tenant (typically alongside an EXEC into that
// tenant's stack). Because firing rebinds the pin to a non-`_sys`
// tenant, and this gate only ever fires while pinned to `_sys`, it can
// never fire a second time for the same request: concrete->other and
// concrete->`_sys` are structurally impossible, not merely rejected.
// A real tenant's request never reaches here because it was pinned to
// that tenant at first Run and the guard below short-circuits.
func (pu *Unit) maybeRetenant(ctx context.Context, resp string) context.Context {
	if tenantScope(ctx) != tenants.SystemTenantSlug {
		return ctx // concrete tenant: pin is immutable.
	}
	target := gjson.Get(resp, "_txc.tenant").String()
	if target == "" || target == tenants.SystemTenantSlug {
		return ctx // no transition requested.
	}
	tr := trace.FromContext(ctx)
	if !pu.tenantExists(ctx, target) {
		pu.Logger.Warn("boot re-tenant rejected: unknown tenant",
			zap.String("target", target))
		tr.Event(trace.TimelineEvent{
			Ts: time.Now(), Event: "tenant.retenant_rejected",
			Fields: map[string]any{"target": target, "reason": "unknown_tenant"},
		})
		return ctx
	}
	pu.Logger.Debug("boot re-tenant",
		zap.String("from", tenants.SystemTenantSlug), zap.String("to", target))
	tr.Event(trace.TimelineEvent{
		Ts: time.Now(), Event: "tenant.retenant",
		Fields: map[string]any{"from": tenants.SystemTenantSlug, "to": target},
	})
	// The routed stack rides next to the tenant on the envelope (routeBody
	// writes both from the same proposal); record it for the same
	// out-of-band readers as the tenant pin.
	route := gjson.GetMany(resp, "_txc.stack", "_txc.ingress", "_txc.hostname_verified")
	tenantObserverFromContext(ctx).observeRoute(route[0].String(), route[1].String(), route[2].Bool())
	liveRunFromContext(ctx).setEntry(route[0].String())
	// The request's hold on its rules follows it into the tenant: a copy
	// made when its mirror retires is of this tenant's rules.
	if pin, ok := ctx.Value(ctxKeyOpstackSnap).(*opstackPin); ok {
		pin.setTenant(target)
	}
	return WithTenant(ctx, target)
}

// opstackDB returns the per-request *sql.DB snapshot attached to ctx, or
// falls back to the chassis's current dbcache. The fallback handles
// callers (mostly tests) that drive OpsForStage without going through
// Run.
func (pu *Unit) opstackDB(ctx context.Context) *sql.DB {
	switch v := ctx.Value(ctxKeyOpstackSnap).(type) {
	case *sql.DB:
		// A database of the caller's own: a resumed run's frozen opstack
		// (frame.go), or a test's.
		if v != nil {
			return v
		}
	case *opstackPin:
		// A request's hold on the mirror it began on (opstack_pin.go). nil
		// is a pin that has let go: read what is live.
		if db := v.handle(); db != nil {
			return db
		}
		return pu.Dbc.Snapshot()
	}
	return pu.Dbc.Db
}

// New Processor. authDB may be nil on data-plane-only chassis. guard is
// the outbound op-dial policy consulted at the dial step (see egress).
func New(conf config.Config, logger *zap.Logger, reg registry.Registry, mc *metrics.Metrics, bus chan<- *event.Envelope, kv store.Store, runtimeDB, authDB *sql.DB, dbc *dbcache.DbCache, runs *continuation.Runs, guard egress.Guard, secretsResolver *secrets.Resolver) *Unit {

	mux := radix.New()

	// HTTP client used for op dispatch. Per-op timeouts are applied
	// via context.WithTimeout in Run() and are the *real* per-call
	// control (rules can bump them via `WITH timeout = "60s"`). The
	// client-level Timeout is a coarse safety-net ceiling — it must
	// be derived from OpTimeoutMax, NOT OpTimeout, otherwise the
	// client-side hard cap silently overrides per-op WITH timeouts
	// (e.g. an LLM-backed op like MCP ask_question taking 30s).
	clientTimeout, err := time.ParseDuration(conf.OpTimeoutMax)
	if err != nil {
		// Fall back to OpTimeout, then to a minute. The fallback
		// ladder keeps an old config without OpTimeoutMax working,
		// just less generously.
		clientTimeout, err = time.ParseDuration(conf.OpTimeout)
		if err != nil {
			clientTimeout = 60 * time.Second
		}
	}

	// Clone the stdlib default transport and bump the idle-connection
	// limits. Stock defaults cap idle keep-alive at 2 per host, which
	// chokes any chassis that fans out to a handful of ops under real
	// concurrency: each request opens fresh TCP sockets to the same op
	// service instead of reusing a warm connection. The values below
	// give plenty of headroom for a typical chassis fanout while still
	// bounding total in-flight connections per host.
	//
	// otelhttp.NewTransport then wraps the tuned transport so outbound
	// calls propagate trace context.
	//
	// Egress policy is enforced at the dial step (egress.Transport):
	// Control runs after DNS resolution with the concrete IP about to be
	// connected, so it inspects the address actually dialed (DNS-rebinding
	// safe), and no environment proxy can stand in for the destination.
	// The default "open" guard permits everything.
	baseTransport := egress.Transport(guard)
	baseTransport.MaxIdleConns = 1000
	baseTransport.MaxIdleConnsPerHost = 1000
	baseTransport.MaxConnsPerHost = 0 // unlimited concurrent
	baseTransport.IdleConnTimeout = 10 * time.Second

	httpClient := &http.Client{
		Transport: otelhttp.NewTransport(baseTransport),
		Timeout:   clientTimeout,
	}

	pu := &Unit{
		Conf:            conf,
		Logger:          logger,
		Kv:              kv,
		RuntimeDB:       runtimeDB,
		RuntimeDialect:  authregistry.DialectForDSN(conf.DbRuntimeDsn),
		AuthDB:          authDB,
		Dbc:             dbc,
		Mc:              mc,
		Bus:             bus,
		Reg:             reg,
		Mux:             mux,
		HTTPClient:      httpClient,
		Runs:            runs,
		CallbackBaseURL: conf.ContinuationCallbackBaseURL,
		Secrets:         secretsResolver,
		Work:            NewTracker(),
		Live:            NewLiveRuns(),
	}

	return pu
}

// Handle Setup the internal routing table, passing off opnames starting with prefix to this handler
func (pu *Unit) Handle(prefix []byte, handler event.OpsHandler) {
	pu.mu.Lock()
	defer pu.mu.Unlock()

	mux, _, _ := pu.Mux.Insert(prefix, handler)
	pu.Mux = mux
}

// Run Execute a request.
//
// Snapshot semantics: the first call to Run pins the current dbcache
// mirror and attaches the pin to ctx. All subsequent recursive Run calls
// (for goto / next-stage advancement within the same request) reuse it. A
// `txco apply` that completes mid-request swaps pu.Dbc.Db on the chassis
// side and, 30 seconds later, closes the mirror it replaced. A request
// that is still running then is moved to a private copy of its tenant's
// rules, taken from that mirror before the close (opstack_pin.go). So the
// opstack a request sees at stage 0 is the same opstack it sees at every
// later stage in the same request, however long the request runs.
//
// Tests that drive Run directly without a snapshot in ctx still work:
// OpsForStage falls back to pu.Dbc.Db when the ctx key is absent.
func (pu *Unit) Run(ctx context.Context, raw string, stage string, resCh chan event.Payload) error {

	if ctx.Value(ctxKeyOpstackSnap) == nil {
		// Held until this, the request's outermost Run, returns.
		pin := pu.pinOpstack()
		defer pin.release()
		ctx = context.WithValue(ctx, ctxKeyOpstackSnap, pin)

		// Pin the tenant for the life of the request from the envelope
		// ingress stamped. Captured here (first Run only) so later
		// stages — including EXEC/goto jumps — stay boxed into this
		// tenant even if a rule rewrites `_txc.tenant`.
		if ctx.Value(ctxKeyTenant) == nil {
			ctx = WithTenant(ctx, gjson.Get(raw, "_txc.tenant").String())
		}
		pin.setTenant(tenantScope(ctx))

		// Pin the originating inlet too (same first-Run, same rationale as
		// tenant): a later `SET @src` can't fool a privileged op — e.g.
		// txco://relay only fires when this pinned source is "lmtp".
		if ctx.Value(ctxKeySource) == nil {
			ctx = WithSource(ctx, gjson.Get(raw, "_txc.src").String())
		}

		// The principal is the one pin NOT taken from the envelope: only a
		// head's verified login sets it (on ctx), and the envelope's copy is
		// made to match — see stampPrincipal.
		raw = stampPrincipal(ctx, raw)

		// Where an op that issues a secret notes it, so trace records of
		// this request never hold it (issued.go). A caller that records
		// the request's final payload installs it first (runWithTrace).
		ctx = WithIssuedSecrets(ctx)

		// Per-request stream sink (see stream.go): lets an op push
		// response-body chunks to the client mid-dispatch — today a
		// `workspace://` exec with `WITH stream = true` forwarding a
		// command's stdout as it is produced.
		//
		// Installed only for a LIVE HTTP request: a resumed continuation,
		// a deferred-join finalize and the async capture path all drive
		// the pipeline with nobody on the other end of resCh, so they keep
		// the buffered single-payload contract. Nil sink = "this run
		// cannot stream", which is what op code checks.
		//
		// The frame (frame.go) says whether this run may stream. A context
		// that arrives with none is the inlet's own first Run: it gets the
		// root frame, with every policy as it was before frames existed. A
		// context that arrives with one — a resume, a detached op, a call
		// made from detached work — keeps it, and its policy decides.
		fr := frameFrom(ctx)
		if fr == nil {
			src := gjson.Get(raw, "_txc.src").String()
			_, resuming := resumeRunFrom(ctx)
			_, deferred := deferredRunFrom(ctx)
			fr = rootFrame(src)
			fr.mayStream = !resuming && !deferred && src == "http"
			ctx = withFrame(ctx, fr)
		}
		if fr.mayStream && streamSinkFrom(ctx) == nil {
			ctx = withStreamSink(ctx, &streamSink{resCh: resCh})
		}
	}

	pu.Logger.Debug("RUN!", zap.String("stage", stage), zap.String("in", raw))

	// Per-request secret cache. EnsureRequestCache installs only if
	// the outer Run hasn't already — inner Runs (stage jumps within
	// the same request) reuse the outer cache for dedup across
	// stages. The cleanup is a no-op when this is an inner Run.
	// See chassis/secrets/resolver.go.
	var secretsCacheCleanup func()
	ctx, secretsCacheCleanup = secrets.EnsureRequestCache(ctx)
	defer secretsCacheCleanup()

	// Loop / cost guards: TTL (hop counter) + fuel (work meter). State rides
	// the envelope (_txc.ttl, _txc.fuel_used, _txc._seen) and is hydrated
	// into ctx once per request. Idempotent — recursive Run calls reuse the
	// state already in ctx. See chassis/processor/budget.go.
	ctx, _, _ = loadBudget(ctx, raw, pu.Conf)
	if err := decrementTTL(ctx, stage); err != nil {
		if emitBudgetExhausted(ctx, err, raw, resCh) {
			return nil
		}
		return err
	}
	if err := addFuel(ctx, fuelCostScopeEnter, stage); err != nil {
		if emitBudgetExhausted(ctx, err, raw, resCh) {
			return nil
		}
		return err
	}
	// Repeat-transition charge + per-repeat penalty sleep. The seen-set is
	// shared between fuel's +50 charge and the penalty's sleep (one map);
	// only previously-seen (from -> to) pairs pay.
	if parent, ok := ctx.Value(ctxKeyParentStage).(string); ok && parent != "" {
		penalty, err := chargeTransition(ctx, parent, stage)
		if err != nil {
			if emitBudgetExhausted(ctx, err, raw, resCh) {
				return nil
			}
			return err
		}
		if penalty > 0 {
			select {
			case <-time.After(penalty):
			case <-ctx.Done():
				return ctx.Err()
			}
			trace.FromContext(ctx).Event(trace.TimelineEvent{
				Ts:    time.Now(),
				Event: "stage.penalty",
				Fields: map[string]any{
					"from": parent,
					"to":   stage,
					"ms":   penalty.Milliseconds(),
				},
			})
		}
	}

	// Emit a stage.enter event so the trace timeline reflects every
	// recursive Run call. Goto and natural advancement both end up
	// here. The fuel/ttl fields make budget decay visible at a glance.
	postBudget := budgetFromCtx(ctx)
	trace.FromContext(ctx).Event(trace.TimelineEvent{
		Ts:    time.Now(),
		Event: "stage.enter",
		Fields: map[string]any{
			"stage":     stage,
			"fuel_used": postBudget.fuel.Load(),
			"ttl":       postBudget.ttl.Load(),
		},
	})

	ctx, span := pu.Mc.Tracer.Start(ctx, `run-`+stage)
	defer span.End()

	// get all ops for stage
	ops, err := pu.OpsForStage(ctx, stage)
	if err != nil {
		pu.Logger.Debug("RUN err", zap.String("stage", stage), zap.String("err", err.Error()))
		return err
	}

	// Deferred-join floor check (internal docs/todo-deferred-join.md). Only when a
	// deferred op has been dispatched on this request (ctx carries the run);
	// the common path skips it entirely. Resolved scope = the floor scope
	// these ops actually live at (OpsForStage returns the MIN scope ≥ stage),
	// so the floor compares against where the run truly is, not the entry
	// stage. Merging happens BEFORE ResonatingOps so this scope's WHEN
	// filters see the merged deferred result.
	if di, ok := deferredRunFrom(ctx); ok {
		curStack, curScope := pu.stageScope(stage, ops)
		merged, stop, jerr := pu.resolveDeferredJoins(ctx, di, curStack, curScope, raw, resCh)
		if jerr != nil {
			return jerr
		}
		if stop {
			// 202 emitted (suspended at the join) or a deferred op failed —
			// either way this Run is done; the worker callback (or nothing)
			// drives it from here.
			span.End()
			return nil
		}
		raw = merged
	}

	// see which ones resonate
	ctx, span2 := pu.Mc.Tracer.Start(ctx, `resonatingops`)
	ops, err = pu.ResonatingOps(raw, ops, "")
	span2.End()
	if err != nil {
		pu.Logger.Warn("resonator error", zap.String("err", err.Error()))
		return err
	}

	// Scope fast-forward (fastforward.go): nothing resonated at this
	// stage, so instead of recursing one full Run frame per populated
	// scope until something fires, hop the ladder in-place and land at
	// the first live scope (or the end of the stack). Budget accounting
	// is replayed per hop, so the envelope stays byte-identical to the
	// recursive path. Gated off for deferred runs (their join-floor
	// check runs per frame), breakpoints (break=N may halt at an empty
	// intermediate scope), and non-index lookups (wildcards, superseded
	// snapshots, continuation resumes) — those keep the frame-per-scope
	// path unchanged.
	if len(ops) == 0 {
		if _, deferredActive := deferredRunFrom(ctx); !deferredActive &&
			!gjson.Get(raw, "_txc.flag_breakpoint").Bool() &&
			pu.currentOpsIndex(pu.opstackDB(ctx)) != nil {
			var ffStopped bool
			ops, stage, raw, ffStopped, err = pu.fastForward(ctx, raw, stage, resCh)
			if err != nil {
				pu.Logger.Warn("fast-forward error", zap.String("err", err.Error()))
				return err
			}
			if ffStopped {
				// Budget exhausted mid-walk; the terminal response was
				// already emitted (same contract as the entry checks).
				return nil
			}
		}
	}

	// Inside a call, a scope that would suspend ends the call instead
	// (call.go; design §2.7): the continuation model is tail-call only, so
	// nothing could return into the caller's op afterwards. Decided here on
	// the op's resolved mode, before either classification below and apart
	// from whether this chassis has a continuation store, so a call behaves
	// the same on every chassis. The root frame refuses nothing.
	if fr := frameFrom(ctx); fr.isCall() && !fr.mayContinue {
		for _, o := range ops {
			if isAsyncOp(o) || isContinuableOp(o) {
				fr.failWith(verdictUnsupported, fmt.Sprintf("%s/%d/%s: WITH mode = %q cannot run inside a call",
					o.Stack, o.Scope, o.Name, gjson.Get(o.Meta, "mode").String()))
				span.End()
				return nil
			}
		}
	}

	// Deferred-join dispatch (internal docs/todo-deferred-join.md). Peel off async ops
	// whose join floor is a LATER scope: dispatch them now WITHOUT suspending
	// and continue. The remaining ops (sync + same-scope async) fall through
	// to the unchanged classification below. ctx gains the run identity so
	// later scope boundaries run the floor check above.
	if pu.Runs != nil {
		var derr error
		ctx, ops, derr = pu.dispatchDeferred(ctx, raw, stage, ops)
		if derr != nil {
			pu.Logger.Warn("deferred dispatch error", zap.String("err", derr.Error()))
			return derr
		}
	}

	// Get the opstack
	ctx, span4 := pu.Mc.Tracer.Start(ctx, `getopstack`)
	opstack, err := json.MarshalIndent(ops, " ", " ")
	span4.End()

	if err != nil {
		pu.Logger.Warn("opstack err 1", zap.String("err", err.Error()))
		return err
	}
	pu.Logger.Debug("opstack", zap.String("opstack", string(opstack)))

	// see if we have ops after this one (no goto here — just the natural scope+1)
	ctx, span5 := pu.Mc.Tracer.Start(ctx, `getnext`)
	ns := pu.nextStageFor(stage, "")
	nextOps, _ := pu.OpsForStage(ctx, ns)
	span5.End()
	// Pretty-printing the upcoming ops is debug-only trace; never pay
	// the MarshalIndent on the prod hot path, and a serialization
	// hiccup must not fail the request (it only feeds a log).
	if pu.Logger.Core().Enabled(zap.DebugLevel) {
		if nopstack, merr := json.MarshalIndent(nextOps, " ", " "); merr == nil {
			pu.Logger.Debug("next opstack", zap.String("stage", stage), zap.String("ns", ns), zap.String("nopstack", string(nopstack)))
		}
	}

	// Continuable classification. A scope containing any `WITH mode =
	// "continuable"` op races its upstream call against a timer; if the
	// timer wins it promotes to a continuation, otherwise it returns
	// inline. v1 requires the scope to be SOLO (one op) — mixed scopes
	// would need lazy "promote all in flight" semantics that aren't yet
	// needed. Checked BEFORE scopeHasAsync because a continuable op is
	// not classified as async (different mode value).
	// A looping op belongs to the in-request path below; one whose
	// resolved mode would send it through the async or continuable paths
	// is dropped here, loudly, before classification.
	ops = pu.dropLoopsOutsideRequest(ctx, ops)

	if pu.Runs != nil && len(ops) > 0 {
		var continuableCount int
		for i := range ops {
			if isContinuableOp(ops[i]) {
				continuableCount++
			}
		}
		if continuableCount > 0 {
			if len(ops) != 1 {
				span.End()
				return pu.failContinuableInline(ctx, resCh,
					fmt.Errorf("mode=continuable requires a solo scope (v1); scope %s has %d ops",
						ops[0].Stack+"/"+strconv.Itoa(ops[0].Scope), len(ops)))
			}
			span.End()
			return pu.runScopeContinuable(ctx, raw, stage, "", ops, nextOps, resCh)
		}
	}

	// Barrier classification. A scope with ≥1 async op (WITH mode="async"
	// on an HTTP worker) cannot complete in-request: it suspends to the
	// continuation store and the request returns 202. A scope with zero
	// async ops falls straight through to the unchanged in-memory fast
	// path below — byte-identical to the pre-continuation behavior. The
	// store is only present when configured; nil ⇒ never barrier.
	if pu.Runs != nil && len(ops) > 0 && pu.scopeHasAsync(ops) {
		span6 := trace.FromContext(ctx)
		span6.Event(trace.TimelineEvent{
			Ts: time.Now(), Event: "stage.suspend",
			Fields: map[string]any{"stage": ops[0].Stack + "/" + strconv.Itoa(ops[0].Scope)},
		})
		span.End()
		return pu.suspendBarrierScope(ctx, raw, ops, resCh)
	}

	// run them
	var wg sync.WaitGroup
	responses := make(chan *operation.Operation)
	// loopHalt is closed when a merged response at this stage carries
	// _txc.halt: looping ops (LOOP clause) watch it and stop at once
	// rather than finishing their passes — the stage's outcome is
	// decided. Single-shot ops are untouched, and a sibling's goto does
	// not close it (a goto is a later part of the stage lifecycle).
	loopHalt := make(chan struct{})
	var loopHaltOnce sync.Once
	// errCh carries a fatal op error that must HALT the request (currently
	// compute:// ops — a thrown compute is a bug, not best-effort). Buffered
	// so the first failer never blocks; later failers drop (first error wins).
	// Other transports keep the legacy best-effort behavior (error swallowed).
	errCh := make(chan error, 1)
	var meta string

	// inflight tracks ops dispatched in THIS stage that haven't yet been
	// merged. It is mutated only from this Run goroutine — populated in the
	// dispatch loop below, drained in the `case op := <-responses` branch —
	// so it needs no lock (the op goroutines never touch it). On an
	// abandonment exit (ctx cancel/deadline, or a fatal HALT) we emit a
	// trace step per still-registered op: a completed op records its own
	// step inside Exec, but an op still running when the request is
	// abandoned records NOTHING, so a slow op a client gave up on (e.g. a
	// scanner-triggered mcp+https:// call) is invisible. Keyed by OpID
	// (unique per op via operation.New); the `&op` sent on `responses`
	// carries the same OpID. See [trace error-reason fix].
	inflight := make(map[string]operation.Operation, len(ops))
	flushInflight := func(status, reason string) {
		if len(inflight) == 0 {
			return
		}
		tr := trace.FromContext(ctx)
		now := time.Now()
		for _, op := range inflight {
			exec := ""
			if op.Resonator != nil {
				exec = op.Resonator.Exec
			}
			// Zero-duration step: we only know the op was STILL RUNNING at
			// abandonment, not when it started (start time lives in the op
			// goroutine). Honest rather than guessed.
			tr.Step(trace.StepInfo{
				Stack:      op.Stack,
				Scope:      op.Scope,
				Name:       op.Name,
				Operation:  exec,
				Txcl:       op.Txcl,
				Input:      []byte(op.Input),
				StartedAt:  now,
				FinishedAt: now,
				Status:     status,
				Error:      reason,

				StackVersion: pu.tracedStackVersion(ctx, op.Stack),
			})
		}
	}
	// inflightLabels renders still-registered ops as "stack/scope exec" for
	// the request-level reason string (e.g. "test-stack/50 mcp+https://…").
	inflightLabels := func() []string {
		labels := make([]string, 0, len(inflight))
		for _, op := range inflight {
			exec := ""
			if op.Resonator != nil {
				exec = op.Resonator.Exec
			}
			labels = append(labels, op.Stack+"/"+strconv.Itoa(op.Scope)+" "+exec)
		}
		return labels
	}

	ctx, span6 := pu.Mc.Tracer.Start(ctx, `run`)
	// Where the run is now, for the live-run registry (`txco runs` shows it;
	// an abort by stack matches on it). Every op of a scope shares its
	// stack and scope.
	if len(ops) > 0 {
		liveRunFromContext(ctx).setStage(ops[0].Stack, ops[0].Stack+"/"+strconv.Itoa(ops[0].Scope))
	}
	for _, op := range ops {
		wg.Add(1)
		inflight[op.OpID] = op

		// actual stage
		stage = op.Stack + "/" + strconv.Itoa(op.Scope)

		go func(op operation.Operation) {
			// A call frame counts its ops in flight so a cancelled call can
			// wait for them (frame.go, call.go); the root frame counts
			// nothing, and for it `deliver` and `dropped` are the plain
			// hand-off and release they replace. The count closes right
			// after the op's work, before the hand-off, because the
			// hand-off blocks for as long as this Run is reading, which it
			// no longer is once the call has been cancelled; in that case
			// the op's answer is dropped and the stage released, as the
			// request path drops an abandoned op's answer.
			fr := frameFrom(ctx)
			opLabel := op.Stack + "/" + strconv.Itoa(op.Scope) + "/" + op.Name
			fr.opStarted(opLabel)
			deliver := func() {
				if fr.isCall() {
					fr.opDone(opLabel)
					select {
					case responses <- &op:
					case <-fr.ctx.Done():
						wg.Done()
					}
					return
				}
				responses <- &op
			}
			dropped := func() {
				fr.opDone(opLabel)
				wg.Done()
			}

			// op.Meta is the chassis-directives channel about this op (populated
			// from the rule's WITH clause). Read per-op timeout from there.
			// Number → milliseconds (matches "WITH timeout = 1000"). String →
			// time.ParseDuration ("500ms", "2s"). Anything else falls back to
			// the global OpTimeout default — except for ai://* ops, which
			// fall back to AIDefaultTimeout (60s) since LLM round-trips
			// routinely exceed the 5s general-op default. WITH timeout still
			// wins per-op; OpTimeoutMax still caps. Scheme-aware default,
			// not scheme-specific behavior — boring extension.
			timeout, _ := time.ParseDuration(pu.Conf.OpTimeout)
			if op.Resonator != nil && strings.HasPrefix(op.Resonator.Exec, "ai://") {
				if aiTimeout, err := time.ParseDuration(pu.Conf.AIDefaultTimeout); err == nil {
					timeout = aiTimeout
				}
			}
			// cap:// is a round trip to the parent that may run a model
			// there: the ai:// default, for the same reason.
			if op.Resonator != nil && strings.HasPrefix(op.Resonator.Exec, "cap://") {
				if aiTimeout, err := time.ParseDuration(pu.Conf.AIDefaultTimeout); err == nil {
					timeout = aiTimeout
				}
			}
			// workspace:// runs a real command in a real runtime (a build,
			// a test suite), so it gets its own default the same way ai://
			// does. WITH timeout still wins; op-timeout-max still caps.
			if op.Resonator != nil && strings.HasPrefix(op.Resonator.Exec, "workspace://") {
				if wsTimeout, err := time.ParseDuration(pu.Conf.WorkspaceDefaultTimeout); err == nil {
					timeout = wsTimeout
				}
			}
			// A LOOP clause bounds its whole loop with this one timeout,
			// so the 5s general default is too tight for a poll; same
			// boring extension as the ai:// default. WITH timeout wins.
			// A looping workspace exec keeps whichever default is longer:
			// a loop of tool runs must not be cut shorter than a single
			// tool run would be.
			if op.Resonator != nil && op.Resonator.Loop != nil {
				if loopTimeout, err := time.ParseDuration(pu.Conf.LoopTimeout); err == nil && loopTimeout > timeout {
					timeout = loopTimeout
				} else if err == nil && !strings.HasPrefix(op.Resonator.Exec, "workspace://") {
					timeout = loopTimeout
				}
			}
			// call:// runs a whole sub-flow (call.go): its own default,
			// --call-default-timeout. WITH timeout still wins, and the
			// ceiling below CLAMPS a call instead of dropping it, because a
			// call's deadline is the least of the caller's, its own and the
			// chassis maximum (design §2.9).
			isCall := op.Resonator != nil && strings.HasPrefix(op.Resonator.Exec, opname.CallScheme)
			if isCall {
				if callTimeout, err := time.ParseDuration(pu.Conf.CallDefaultTimeout); err == nil {
					timeout = callTimeout
				} else {
					timeout = callDefaultTimeout
				}
			}
			if val := gjson.Get(op.Meta, "timeout"); val.Exists() {
				switch val.Type {
				case gjson.Number:
					timeout = time.Duration(val.Int()) * time.Millisecond
				case gjson.String:
					if parsed, err := time.ParseDuration(val.String()); err == nil {
						timeout = parsed
					}
				}
			}

			// Enforce the operator-set ceiling. A rule asking for more than
			// OpTimeoutMax is treated as a config error: we don't dispatch,
			// we log loudly, and we drop the op from the merge (the request
			// proceeds without its contribution, mirroring the existing
			// exec-error path). Config validation guarantees OpTimeoutMax
			// itself parses.
			if maxDur, err := time.ParseDuration(pu.Conf.OpTimeoutMax); err == nil && timeout > maxDur {
				if isCall {
					timeout = maxDur
				} else {
					pu.Logger.Error("op timeout exceeds op-timeout-max; rejecting op",
						zap.String("stack", op.Stack),
						zap.Int("scope", op.Scope),
						zap.String("name", op.Name),
						zap.Duration("requested", timeout),
						zap.Duration("max", maxDur))
					dropped()
					return
				}
			}

			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			// Materialize secrets declared in WITH `secrets.*` before
			// Exec. Fast path: HasRefs is a single gjson hit; ops with
			// no `secrets` declaration skip entirely. Cleartext lives
			// in op.Secrets (per-op SecretBag), zeroed via defer on
			// every exit path from this goroutine — success, error,
			// timeout, panic. See internal docs/todo-secret-store.md §4.1.
			if secrets.HasRefs(op.Meta) {
				if merr := pu.materializeOpSecrets(ctx, &op); merr != nil {
					pu.Logger.Error("secret materialization failed",
						zap.String("stack", op.Stack), zap.Int("scope", op.Scope),
						zap.String("op_name", op.Name), zap.Error(merr))
					dropped()
					return
				}
				// Wipe cleartext on every exit path. Cache cleanup
				// (installed at Run head) zeros the cache's own copies;
				// this wipes the bag's view.
				defer op.Secrets.Zero()
			}

			// exec function
			if op.Resonator != nil {
				// Looping op (LOOP clause). The loop runner owns dispatch,
				// accumulation and the single trace step, and hands back
				// ONE payload — the scope merge sees this op exactly once,
				// so the scope cannot advance mid-loop. A rejected loop
				// is dropped from the merge like the timeout ceiling above.
				if op.Resonator.Loop != nil {
					max, ok := pu.loopAdmit(op)
					if !ok {
						dropped()
						return
					}
					pu.runLoop(ctx, &op, max, loopHalt)
					deliver()
					return
				}

				var output event.Payload
				var transport string
				var err error
				// A rule with no EXEC clause is semantically identical
				// to `EXEC "txco://noop"` — both produce `{}` and let
				// EMIT (if any) overlay onto it. Routing both through
				// pu.Exec also keeps trace.Step recording and the
				// _txc.mocks pattern-match interception symmetric:
				// pattern-mocking an op shouldn't require the rule
				// author to add a dummy EXEC.
				output, transport, err = pu.Exec(ctx, op)
				if err != nil {
					pu.Logger.Debug("outerr", zap.String("err", err.Error()))
				} else {
					pu.Logger.Debug("out", zap.String("out", output.String()))
				}

				// Outbound op control flow (halt, goto, ...) lives in `_txc.*`
				// in the response body, read from the merged envelope after this
				// stage completes. Op.Meta is no longer overwritten here — it
				// stays as the inbound chassis-directives channel populated by
				// WITH. The legacy `meta` accumulator is kept only for the
				// `..#.delete` reader below; the modern form is `_txc.delete`
				// on the merged envelope (authored as `EMIT @delete = [...]`),
				// applied alongside it in advanceAfterScope.
				if len(output.Meta) > 0 {
					meta = meta + output.Meta + "\n"
				}

				if err == nil {
					// op-debug strip, author-output sanitize, Null → {},
					// EMIT overlay: the shared post-exec tail.
					pu.finishOutput(ctx, &op, output, transport)
					deliver()
				} else if strings.HasPrefix(op.Resonator.Exec, "compute://") {
					// A compute throwing is a bug, not best-effort: be loud and
					// halt the request (the main loop drains errCh and emits an
					// error response). First error wins; the buffered send never
					// blocks.
					pu.Logger.Error("compute failed",
						zap.String("stack", op.Stack), zap.Int("scope", op.Scope),
						zap.String("op_name", op.Name), zap.String("err", err.Error()))
					select {
					case errCh <- err:
					default:
					}
					dropped()
				} else if strings.HasPrefix(op.Resonator.Exec, "workspace://") {
					// A workspace:// error is an AUTHORING error (no provider
					// configured, bad name, malformed ref, untenanted) — every
					// runtime failure is in-band data. Best-effort like the
					// other transports (drop the op, continue), but loud: a
					// silently dropped exec is the "why did nothing happen"
					// support ticket.
					pu.Logger.Error("workspace op dropped",
						zap.String("stack", op.Stack), zap.Int("scope", op.Scope),
						zap.String("op_name", op.Name), zap.String("err", err.Error()))
					dropped()
				} else {
					// Other transports stay best-effort: drop this op's output
					// and continue (legacy behavior).
					pu.Logger.Debug("exec-err", zap.String("err", err.Error()))
					dropped()
				}
			}
		}(op)
	}
	span6.End()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	// merge
	resp := raw
	opsDone := false
	// failRun halts the request: emit an error response and return the cause.
	failRun := func(e error) error {
		// A fatal HALT abandons any sibling ops still in flight. Record them
		// as cancelled so the trace shows what was running when we gave up.
		// (The failing op itself recorded its own error step inside Exec; it
		// may get a duplicate cancelled step here — harmless diagnostic noise.)
		flushInflight("cancelled", "halted: "+e.Error())
		if streamOpen(ctx, raw) {
			// The client already has its answer (a body flushed from an
			// earlier scope, the head locked): the error payload would be
			// dropped by the stream writers and the request would hold to
			// its deadline. End the stream; the error rides on the
			// terminator's envelope and the trace has the failed step.
			pu.Logger.Warn("run failed on an open stream; ending the stream, the client has its answer",
				zap.String("err", e.Error()))
			withErr, _ := sjson.SetRaw(raw, "error", gjson.GetBytes(failPayload(e.Error()), "error").Raw)
			pu.endStream(ctx, withErr, resCh)
		} else {
			resCh <- event.Payload{Raw: string(failPayload(e.Error())), Type: event.ErrorStr}
		}
		span.End()
		return e
	}
	for {
		select {
		case <-done:
			// A halting op error (compute) wins over emitting a final
			// response — check it before advancing, so a failure that lands
			// together with `done` still surfaces as an error.
			select {
			case e := <-errCh:
				return failRun(e)
			default:
			}
			stop, derr := pu.advanceAfterScope(ctx, stage, resp, ops, meta, nextOps, &opsDone, resCh, func() { span.End() })
			if stop {
				return derr
			}
		case e := <-errCh:
			return failRun(e)
			// Not stopped: the only non-stop path is the default branch's
			// first pass (final response emitted, opsDone now true). The
			// closed `done` channel re-selects; the next advanceAfterScope
			// hits the opsDone branch and stops. Behavior is identical to
			// the pre-refactor inline loop.
		case op := <-responses:
			delete(inflight, op.OpID)
			pu.Logger.Debug("res", zap.String("response", op.Output))
			if strings.Compare(op.Output, "{}") != 0 {
				_, span7 := pu.Mc.Tracer.Start(ctx, `merge`)
				resp, err = pu.MergeJSON(resp, op.Output)
				span7.End()

				if err != nil {
					pu.Logger.Warn("merge-err", zap.String("err", err.Error()))
				}
				// Same truthiness test advanceAfterScope applies to the
				// merged envelope, applied per response so a loop still
				// running learns the stage is decided.
				if gjson.Get(op.Output, "_txc.halt").Bool() {
					loopHaltOnce.Do(func() { close(loopHalt) })
				}
			}
			// fmt.Println("merged\n" + resp + "\n")
			wg.Done()
		case <-ctx.Done():
			// The request was abandoned (client disconnect, deadline, or
			// cancel) while ops may still be running. Flush a step per
			// still-in-flight op so the stalled op isn't invisible, and make
			// the same op list the request-level reason (the returned error
			// becomes the trace's top-level "why" in server.runWithTrace).
			status, verb := "cancelled", "canceled"
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				status, verb = "timeout", "deadline exceeded"
			}
			// An abort (LiveRuns.Abort) is a cancel somebody asked for: the
			// same stop, recorded as its own status with who asked, and a
			// client still waiting gets told so — 503 with the code, where a
			// disconnected one would hear nothing. Either answer carries the
			// pinned tenant: the trace and the usage line read it from the
			// final payload, and an answer without it files the run under
			// no tenant at all.
			response := event.Payload{Raw: `{"err":"canceled"}`, Type: event.ErrorStr}
			if ab, ok := AbortCause(ctx); ok {
				status, verb = "aborted", ab.Error()
				response.Raw = abortPayload(ab)
			}
			if tenant := tenantScope(ctx); tenant != "" {
				response.Raw, _ = sjson.Set(response.Raw, "_txc.tenant", tenant)
			}
			reason := verb
			if labels := inflightLabels(); len(labels) > 0 {
				reason = verb + " while running " + strings.Join(labels, ", ")
			}
			flushInflight(status, reason)
			resCh <- response
			return errors.New(reason)
		}
	}
}

// advanceAfterScope runs the post-merge decision for one scope: SET POST
// decoration, legacy ..#.delete, _txc.halt/_txc.goto resolution,
// breakpoint handling, then the terminal switch (halt/break → emit+stop;
// goto/next → recurse pu.Run; default → emit final). It is the single
// point that decides what happens once a scope's merged envelope (`resp`)
// is known.
//
// Extracted verbatim from Run's `case <-done:` so the synchronous path is
// behavior-identical (existing processor tests are the safety net). It is
// also the resume entry point: the continuation callback rebuilds the
// ordinal-merged envelope and calls this with endSpan = no-op.
//
// Returns stop=true when Run should return (with err); stop=false only on
// the default branch's first pass (final emitted, *opsDone set true) so
// the caller's loop re-selects the closed `done` channel and the next
// call stops via the opsDone branch — exactly the pre-refactor flow.
func (pu *Unit) advanceAfterScope(
	ctx context.Context,
	stage string,
	resp string,
	ops []operation.Operation,
	meta string,
	nextOps []operation.Operation,
	opsDone *bool,
	resCh chan event.Payload,
	endSpan func(),
) (stop bool, err error) {

	pu.Logger.Debug("done", zap.String("resp", string(resp)))

	tr := trace.FromContext(ctx)
	tr.Event(trace.TimelineEvent{
		Ts:    time.Now(),
		Event: "stage.merge",
		Fields: map[string]any{
			"stage":      stage,
			"resp_bytes": len(resp),
		},
	})

	// The `nextOps` passed in was computed against the entry-stage
	// scope (Run's caller didn't know which scope the floor-lookup
	// would auto-advance to). When the entry was sparse — e.g. a
	// goto landed at "stack/0" but the rules live at scope 100 —
	// nextOps was computed at scope > entry+1, which floor-looks
	// up the SAME scope we just executed, so the advance decision
	// below would recurse into the same scope and re-fire the
	// rule. Re-query using the actual executed scope as the floor
	// (`ranScope + 1`) so the next-stage probe sees only ops
	// strictly above what we just ran. No-op when nothing ran
	// (empty `ops`) — the original nextOps stands.
	if len(ops) > 0 {
		ranScope := 0
		for _, op := range ops {
			if op.Scope > ranScope {
				ranScope = op.Scope
			}
		}
		if curStack, _, perr := pu.StageParse(stage); perr == nil {
			corrected := curStack + "/" + strconv.Itoa(ranScope+1)
			if reOps, perr := pu.OpsForStage(ctx, corrected); perr == nil {
				nextOps = reOps
			}
		}
	}

	// Evaluate State of World. Should we continue?
	// decorate output with any POST commands from our opstack (this ensures structures exist)
	for _, op := range ops {
		if op.Resonator.SetPost != nil {
			// SET POST decorates the propagating response, so — like EMIT and
			// op output — it cannot write reserved _txc.* control fields. (SET
			// PRE is exempt: it decorates only the transient per-op input and
			// never merges, so it doubles as op-local _txc scratch.) The path
			// is normalized first so the @-aliased form (@tenant -> _txc.tenant)
			// is caught too.
			overrides := op.Resonator.SetPost.Overrides
			allowed := make([]resonator.BranchValue, 0, len(overrides))
			for _, ov := range overrides {
				if authorMayWriteTxc(normalizeEnvelopePath(ov.Path)) {
					allowed = append(allowed, ov)
				} else {
					pu.Logger.Debug("set post: dropped reserved control write",
						zap.String("path", ov.Path))
				}
			}
			out, derr := pu.DecorateInput(resp, allowed) // only if it doesn't exist
			if derr != nil {
				// SET POST resolution failed for this op. Per strict-by-default
				// semantics, the merged response is replaced with a failure
				// payload so downstream consumers see the error rather than a
				// silently-incomplete merge. PR 2 can't trigger this path
				// (literals never error); PR 3 onward must consider whether
				// per-op halt is the right granularity here.
				pu.Logger.Debug("decorate post", zap.String("op", op.Name), zap.String("err", derr.Error()))
				resp = string(failPayload(derr.Error()))
				break
			}
			resp = out
		}
	}

	// remove anything we should delete (legacy ..#.delete in op meta)
	val := gjson.Get(meta, "..#.delete")
	if len(val.Array()) > 0 {
		for _, del := range val.Array() {
			for _, b := range del.Array() {
				p := normalizeEnvelopePath(b.String())
				if p == "" {
					continue
				}
				// Authors may delete only what they may write: a reserved
				// _txc.* target (tenant, fuel_used, computed, …) is refused so
				// deletion can't indirectly clear a control field.
				if !authorMayWriteTxc(p) {
					pu.Logger.Debug("delete: refused reserved target",
						zap.String("path", p))
					continue
				}
				resp, _ = sjson.Delete(resp, p)
			}
		}
	}

	// `_txc.delete`: envelope paths to remove, authored as
	// `EMIT @delete = ["london", "tokyo"]` (or a single string). Applied
	// here, post-scope — so a later-scope op can read a value before an
	// even-later op (or the same op) deletes it (e.g. summary@100 reads
	// .london.time, then trim@200 deletes .london). It mutates the merged
	// envelope itself, so the deletion is visible to every transport AND
	// the trace's final `out`, not just the web projection. The directive
	// is stripped after applying so it neither leaks into the response nor
	// re-fires on the next scope. Supersedes the legacy `..#.delete` meta
	// channel above; both are honored. Accepts dotted paths (e.g.
	// "london.year") and `@`-prefixed `_txc.` paths via normalizeEnvelopePath.
	if dels := gjson.Get(resp, "_txc.delete"); dels.Exists() {
		for _, d := range dels.Array() {
			p := normalizeEnvelopePath(d.String())
			if p == "" {
				continue
			}
			// Authors may delete what they may write (see above) plus the
			// delete-only inbound facts (authorDeletableTxcPaths, e.g. a
			// consumed @web.req.body); any other reserved _txc.* target is
			// refused, including the @-aliased form (@tenant -> _txc.tenant
			// via normalizeEnvelopePath).
			if !authorMayDeleteTxc(p) {
				pu.Logger.Debug("delete: refused reserved target",
					zap.String("path", p))
				continue
			}
			resp, _ = sjson.Delete(resp, p)
		}
		resp, _ = sjson.Delete(resp, "_txc.delete")
	}

	// Op-set control flow lives in `_txc.*` in the merged response.
	// Read halt/goto, then strip them so they don't accumulate across
	// stages or leak into the user-facing envelope. `_txc.route` — the
	// inert routing proposal detect-tenant@0 writes and txco://route@100
	// promotes into `_txc.{goto,tenant,stack,…}` — is the same class of
	// consumed control field: spent once its goto is taken, so it's
	// stripped here too rather than riding along into the tenant stack
	// and the trace's final `out` (the promoted keys are the live copy).
	// gotoStage is captured BEFORE the strip, so the goto recursion below
	// jumps with the cleaned envelope. The gate (halt||goto) is also what
	// keeps this from firing at detect@0, where the proposal must survive
	// for route@100; a later tenant-stack goto re-runs this block but
	// _txc.route is already gone, so the extra delete is a no-op.
	ctl := gjson.GetMany(resp, "_txc.halt", "_txc.goto")
	halt := ctl[0].Bool()
	gotoStage := pu.resolveGoto(stage, ctl[1].String())
	if halt || gotoStage != "" {
		resp, _ = sjson.Delete(resp, "_txc.halt")
		resp, _ = sjson.Delete(resp, "_txc.goto")
		resp, _ = sjson.Delete(resp, "_txc.route")
	}

	// Breakpoint: only honored when _txc.flag_breakpoint is set on
	// the envelope (the chassis-level opt-in stamped by the inlet
	// when --debug-breakpoints is enabled). The break value names
	// a scope threshold; we halt AFTER the current scope's merge
	// in either case:
	//   * cur >= N — we matched (or a rule SET break to overshoot)
	//   * cur < N AND the next stage would land at scope > N —
	//     about to cross the threshold; halt here so we don't
	//     fire past it.
	// Sparse scope numbering (100, 200, 1000) therefore works
	// without the developer knowing the exact value: break=999
	// lands at scope 200 (latest scope ≤ 999) rather than running
	// through to render. break=2000 with no scope above never
	// halts — pipeline ends naturally. Setting _txc.break from a
	// rule without the flag does nothing.
	breakHere := false
	breakAt := 0
	// One scan for the three breakpoint fields; all are read before any
	// mutation in this block.
	bp := gjson.GetMany(resp, "_txc.flag_breakpoint", "_txc.break", "_txc.break_stack")
	if bp[0].Bool() {
		if br := bp[1]; br.Exists() {
			N := br.Int()
			if curStack, curScope, perr := pu.StageParse(stage); perr == nil {
				// Optional stack gate: when `_txc.break_stack` is set
				// (`?_txc.break=stack/N` form), only break when we're
				// in that stack. The value stays on the envelope
				// across scopes that don't match so it can fire
				// once we land in the target stack.
				wantStack := bp[2].String()
				stackMatches := wantStack == "" || wantStack == curStack
				var nextScope int64 = -1
				hasNext := false
				if gotoStage != "" {
					if _, gs, gerr := pu.StageParse(gotoStage); gerr == nil {
						nextScope = int64(gs)
						hasNext = true
					}
				} else {
					// `nextOps` was corrected at the top of
					// advanceAfterScope to reflect the actual scope
					// we executed (not the entry stage), so it's
					// safe to consult directly here. The previous
					// in-place re-query is now redundant.
					if len(nextOps) > 0 {
						nextScope = int64(nextOps[0].Scope)
						hasNext = true
					}
				}
				switch {
				case stackMatches && int64(curScope) >= N:
					breakHere = true
					breakAt = curScope
				case stackMatches && hasNext && nextScope > N:
					breakHere = true
					breakAt = curScope
				}
			}
		}
	}
	if breakHere {
		resp, _ = sjson.Delete(resp, "_txc.break")           // consumed
		resp, _ = sjson.Delete(resp, "_txc.break_stack")     // consumed
		resp, _ = sjson.Delete(resp, "_txc.flag_breakpoint") // internal, don't leak
		resp, _ = sjson.Set(resp, "_txc.broke_at", breakAt)
		// Enrich the response with the opstack shape — the (step,
		// ops) list for the current stack. Helps devs see what
		// rules are wired up without going to the admin API.
		if curStack, _, perr := pu.StageParse(stage); perr == nil {
			if opstackJSON, oerr := pu.buildOpstack(ctx, curStack); oerr == nil {
				resp, _ = sjson.SetRaw(resp, "_txc.opstack", opstackJSON)
			}
		}
	}

	// HTTP response streaming (explicit-body only). A `_txc.web.res.body`
	// written in a NON-terminal scope is treated as a chunk: flush it now,
	// clear it, and let the pipeline continue producing. The first flush
	// emits a StreamHead (status + headers snapshot) and locks the head —
	// later status/header edits no longer reach the client, exactly as
	// HTTP requires once the first body byte is written. A body written in
	// the terminal scope (the dominant pattern: body + `@halt` together) is
	// NOT streamed; it falls through to the normal buffered emit below,
	// which preserves Content-Length. Breakpoints pre-empt streaming
	// entirely so `_txc.broke_at` keeps dumping the whole envelope.
	// flag_breakpoint is deliberately RE-read here (not reused from the
	// batch above): the breakHere block may have just deleted it.
	sf := gjson.GetMany(resp, "_txc.flag_breakpoint", "_txc.runtime.http_stream_open", "_txc.web.res.body")
	streamingAllowed := !sf[0].Bool()
	streamOpen := sf[1].Bool()

	// A call runs its named stack and only it (call.go; design §2.2). A jump
	// to a stage outside the frame's stack — a cross-stack @goto, an
	// unschemed EXEC "<stack>/<scope>", a txco://route — ends the call with
	// txco_call_boundary; a bare-scope jump was resolved into the callee
	// above and stays. And a call may not stream (§2.7): a body written in
	// a non-terminal scope, the explicit streaming idiom, ends it with
	// txco_call_unsupported rather than riding along unflushed. Outside a
	// call every stage is inside the root frame and this block is skipped.
	if fr := frameFrom(ctx); fr.isCall() {
		continuing := !(halt || breakHere) && ((len(gotoStage) > 0) || (len(nextOps) > 0))
		switch {
		case gotoStage != "" && !halt && !breakHere && !fr.confines(gotoStage):
			fr.failWith(verdictBoundary, fmt.Sprintf("%s jumped to %s, outside the called stack %s", stage, gotoStage, fr.stack))
			tr.Event(trace.TimelineEvent{
				Ts: time.Now(), Event: "call.boundary",
				Fields: map[string]any{"from": stage, "to": gotoStage, "stack": fr.stack},
			})
			endSpan()
			return true, nil
		case !fr.mayStream && continuing && sf[2].String() != "":
			fr.failWith(verdictUnsupported, fmt.Sprintf("%s wrote @web.res.body before its last scope; a call cannot stream a body", stage))
			endSpan()
			return true, nil
		}
		if !fr.mayStream {
			streamingAllowed = false
		}
	}
	// An op may have opened the stream itself mid-dispatch (stream.go): a
	// `workspace://` exec forwarding stdout as the command produces it.
	// From here on that is indistinguishable from a scope-flushed body —
	// same head already sent, same obligation to close with a StreamEnd
	// instead of a buffered JSON response.
	sink := streamSinkFrom(ctx)
	if sink != nil && sink.Opened() {
		streamOpen = true
	}
	isContinuing := !(halt || breakHere) && ((len(gotoStage) > 0) || (len(nextOps) > 0))
	if streamingAllowed && (streamOpen || isContinuing) {
		body := sf[2].String()
		if isContinuing {
			if body != "" {
				if !streamOpen {
					resCh <- event.Payload{Raw: resp, Type: event.StreamHead}
				}
				if dec, derr := base64.StdEncoding.DecodeString(body); derr == nil {
					resCh <- event.Payload{Raw: string(dec), Type: event.StreamChunk}
				} else {
					pu.Logger.Warn("stream chunk decode", zap.String("err", derr.Error()))
				}
				resp, _ = sjson.Delete(resp, "_txc.web.res.body")
				resp, _ = sjson.Set(resp, "_txc.runtime.http_stream_open", true)
			}
			// Not terminal: fall through to the goto/next branch, which
			// recurses pu.Run with the (body-stripped) resp.
		} else if streamOpen {
			// Terminal scope while a stream is open: emit the final body (if
			// any) as the last chunk, then close the stream. Do NOT fall
			// through to the normal JSON emit. (breakHere can't reach here —
			// it requires flag_breakpoint, which disables streaming above.)
			if !*opsDone {
				if body != "" {
					if dec, derr := base64.StdEncoding.DecodeString(body); derr == nil {
						resCh <- event.Payload{Raw: string(dec), Type: event.StreamChunk}
					} else {
						pu.Logger.Warn("stream chunk decode", zap.String("err", derr.Error()))
					}
				}
				// The terminator carries the FINAL envelope. Every response writer
				// ignores a StreamEnd's Raw (the body was the chunks), but
				// the dispatch tee captures it — and without it a streamed
				// request accounts for nothing: the tee's last payload
				// would be empty, so the usage line records zero fuel and
				// zero bytes and, worse, `_txc.tenant` reads empty, which
				// drops the request out of its tenant's trace list
				// entirely. Seen in production on the first streamed day.
				// Sync the live budget first, for the same reason the
				// buffered emit below does: the tee reads _txc.fuel_used
				// off this envelope, and the final scope's charges (the
				// workspace exec's own wall-clock among them) land after
				// the last hop-time sync.
				resCh <- event.Payload{Raw: syncBudgetToEnvelope(ctx, resp), Type: event.StreamEnd}
				if sink != nil {
					// A late write from an op goroutine that outlived its
					// dispatch must not race bytes onto a finished response.
					sink.markClosed()
				}
				*opsDone = true
				// Deferred-join in-request finalize (mirrors the halt branch).
				if di, ok := deferredRunFrom(ctx); ok {
					if _, resuming := resumeRunFrom(ctx); !resuming {
						if werr := pu.Runs.WriteResult(ctx, di.runID, []byte(resp)); werr == nil {
							_ = pu.Runs.AppendEvent(ctx, di.runID, "run.completed",
								map[string]any{"stage": stage, "in_request": true, "stream": true})
						}
					}
				}
			}
			endSpan()
			return true, nil
		}
	}

	switch {
	case halt || breakHere:
		// halt or break: emit the merged response and return.
		// Both follow the same emit-and-stop pattern; the log
		// line distinguishes which one fired for diagnostics.
		if breakHere {
			pu.Logger.Debug("breakpoint", zap.String("stage", stage), zap.Int("scope", breakAt))
			tr.Event(trace.TimelineEvent{
				Ts: time.Now(), Event: "request.break",
				Fields: map[string]any{"stage": stage, "broke_at": breakAt},
			})
		} else {
			pu.Logger.Debug("halt requested by op", zap.String("stage", stage))
			tr.Event(trace.TimelineEvent{
				Ts: time.Now(), Event: "request.halt",
				Fields: map[string]any{"stage": stage},
			})
		}
		if !*opsDone {
			// Sync the live budget first, as the two other endings do (the
			// default branch below, the stream's end above): the usage line
			// reads _txc.fuel_used off this envelope, and the halting scope's
			// own charges land after the last hop-time sync. Without it a run
			// that ends by halting, which is most web answers, records none
			// of its last scope's fuel: its dispatches, and what its ops
			// charge by size (a blob or drive file sent or read).
			resp = syncBudgetToEnvelope(ctx, resp)
			resCh <- event.Payload{Raw: string(resp), Type: event.JSON}
			// Deferred-join in-request finalize (see the default branch).
			if di, ok := deferredRunFrom(ctx); ok {
				if _, resuming := resumeRunFrom(ctx); !resuming {
					if werr := pu.Runs.WriteResult(ctx, di.runID, []byte(resp)); werr == nil {
						_ = pu.Runs.AppendEvent(ctx, di.runID, "run.completed",
							map[string]any{"stage": stage, "in_request": true, "halt": true})
					}
				}
			}
		}
		endSpan()
		return true, nil
	case (len(gotoStage) > 0) || (len(nextOps) > 0):
		// Natural advancement jumps straight to the next non-empty
		// scope rather than walking scope+1, scope+2, … through gaps.
		// OpsForStage's floor lookup at scope+1 already returned the
		// MIN-scope ops at-or-above, so nextOps[0].Scope is provably
		// the next scope with any rules at all. The intermediates
		// have nothing to evaluate — walking them does the same SQL
		// + ResonatingOps + tracer-span work for an empty rule set
		// every time. For sparse scope layouts (the 0/100/1000
		// convention) that's hundreds of redundant recursive Run
		// calls per request, and the OTel span tree grows linearly
		// with the gap. The breakpoint logic above already used this
		// re-query trick locally; we apply the same insight to the
		// natural-advancement path.
		//
		// The current request's stack — not nextOps[0].Stack — is
		// preserved across the jump. OpsForStage walks stack-prefix
		// ancestry on a miss (a request at website/canary/N can
		// inherit ops from website/N), and the request must stay
		// boxed into its own stack namespace even when running rules
		// it inherited from a parent.
		var nextStage string
		if gotoStage != "" {
			nextStage = gotoStage
			pu.Logger.Debug("going to", zap.String("gotostage", gotoStage))
		} else {
			curStack, _, perr := pu.StageParse(stage)
			if perr != nil {
				// Defensive: shouldn't happen — we just ran Run on
				// this stage, so it parsed once already. Fall back
				// to the old scope+1 behavior rather than dropping
				// the request.
				nextStage = pu.nextStageFor(stage, "")
			} else {
				nextStage = curStack + "/" + strconv.Itoa(nextOps[0].Scope)
				pu.Logger.Debug("NEXT", zap.String("stage", nextStage))
			}
		}
		if pu.Logger.Core().Enabled(zap.DebugLevel) {
			pu.Logger.Debug("res", zap.String("response", string(resp)))
		}
		if gotoStage != "" {
			tr.Event(trace.TimelineEvent{
				Ts: time.Now(), Event: "stage.jump",
				Fields: map[string]any{"from": stage, "to": gotoStage},
			})
		}
		// Sync the live budget counters into resp so the successor Run
		// hydrates the up-to-date fuel/TTL/seen-set via the envelope
		// (in-process this is redundant — context state is canonical —
		// but it keeps the envelope correct for continuation suspend
		// and for cross-process EXEC). And set the parent stage on
		// runCtx so the next Run's repeat-transition check has both
		// endpoints.
		resp = syncBudgetToEnvelope(ctx, resp)
		// One-way _sys -> concrete-tenant handoff. No-op unless
		// this request is in the boot/_sys context and a boot
		// rule re-tenanted it; from a concrete tenant the pin is
		// immutable. The boot rule is responsible for also
		// EXEC-ing into the target tenant's stack — the pin
		// rebind only changes which tenant's ops resolve.
		runCtx := pu.maybeRetenant(ctx, string(resp))
		// Per-tenant admission: this is the one point where a request
		// crosses from _sys into a concrete tenant's stack. If the pin
		// changed and that tenant is denied (suspended/disabled), emit a
		// terminal 402/403 and do NOT recurse — the customer stack never
		// runs. Gating on pin-changed makes this fire exactly once per
		// request and never for _sys/boot itself. resp is already
		// budget-synced above, so ShapeDeny preserves fuel/TTL fields.
		newTen := tenantScope(runCtx)
		retenanted := newTen != tenantScope(ctx)
		if pu.Admission != nil && retenanted {
			// Emit a terminal admission denial and stop (no recurse). Shared
			// by the three checks below; first-deny-wins.
			denyAdmission := func(d admission.Decision) (bool, error) {
				if !*opsDone {
					*opsDone = true
					resCh <- event.Payload{Raw: admission.MarkDenied(string(resp), d, newTen), Type: event.JSON}
				}
				tr.Event(trace.TimelineEvent{
					Ts: time.Now(), Event: "tenant.admission_denied",
					Fields: map[string]any{"tenant": newTen, "status": d.Status, "reason": d.Reason},
				})
				endSpan()
				return true, nil
			}
			// 1. suspend / disabled → 402 / 403.
			if d := pu.Admission.Decide(newTen); !d.Admit {
				return denyAdmission(d)
			}
			// 2. node-local rate limit → 429 (+ Retry-After from the bucket).
			if ok, retry := pu.Admission.AllowRate(newTen); !ok {
				return denyAdmission(admission.Decision{Status: 429, Reason: "rate_limited", Retry: retry})
			}
			// 3. node-local concurrency cap → 429. The slot is held until the
			// bus-loop lease (carried on ctx) releases when this request's
			// goroutine returns (pipeline done OR continuation suspend).
			if !pu.Admission.AcquireConcurrency(newTen, admission.LeaseFromContext(ctx)) {
				return denyAdmission(admission.Decision{Status: 429, Reason: "at_capacity"})
			}
		}
		// Acceptance: the request is now pinned to a concrete tenant and
		// admitted, and the call below runs that tenant's stack. Tell the
		// inlet that asked (Envelope.Accepted) here, before the run, so an
		// outbox-style inlet can close its delivery claim at acceptance
		// instead of holding it open for the whole run. Same pin-changed
		// gate as admission: once per request, never for a run that stays
		// in _sys, and also on nodes with no admission provider.
		if retenanted {
			tenantObserverFromContext(runCtx).accepted()
		}
		runCtx = context.WithValue(runCtx, ctxKeyParentStage, stage)
		endSpan()
		return true, pu.Run(runCtx, string(resp), nextStage, resCh)
	default:
		if !*opsDone {
			// Sync the live budget into the response before emitting so
			// downstream consumers (server.go's UsageEvent capture) can
			// read _txc.fuel_used from the merged envelope. The server
			// strips the field before forwarding to the inlet client.
			resp = syncBudgetToEnvelope(ctx, resp)
			response := event.Payload{
				Raw:  string(resp),
				Type: event.JSON,
			}

			*opsDone = true // any future responses from this opstack will be ignored
			resCh <- response

			// Deferred-join in-request completion: a deferred op was
			// dispatched on this request and the pipeline ran to a terminal
			// without ever suspending (every join merged in-request). Persist
			// the run's terminal so the sweeper doesn't later flag the
			// already-returned run as "expired". Skipped under resume — there
			// resumeDeferredJoin owns finalization via its capture channel.
			// WriteResult is create-if-absent, so this is a no-op if a result
			// already exists. See internal docs/todo-deferred-join.md.
			if di, ok := deferredRunFrom(ctx); ok {
				if _, resuming := resumeRunFrom(ctx); !resuming {
					if werr := pu.Runs.WriteResult(ctx, di.runID, []byte(resp)); werr != nil {
						pu.Logger.Warn("deferred in-request finalize failed",
							zap.String("run", di.runID), zap.Error(werr))
					} else {
						_ = pu.Runs.AppendEvent(ctx, di.runID, "run.completed",
							map[string]any{"stage": stage, "in_request": true})
					}
				}
			}

			rid, ok := ctx.Value(config.CtxKeyRid).(string)
			if (!ok) || (rid == "") {
				rid = "unset" // TODO: an error?
			}
			if pu.Conf.LogOps != "" {
				go func() {
					err := logging.WriteOpsTop(&pu.Conf, rid, "", &response)
					if err != nil {
						pu.Logger.Warn("WriteOpsTop error", zap.String("err", err.Error()))
					}
				}()
			}
		} else {
			// Expected side-effect of a request that already finalized
			// (typically: web-inlet response timeout, ctx canceled, the
			// resCh consumer is gone). The op's work product can't be
			// delivered, so we drop it. Not a real warning — operators
			// who want to see this for diagnosis can turn on debug.
			pu.Logger.Debug("OpsDone, Ignoring response")
			return true, nil
		}
	}
	return false, nil
}

// isAsyncOp reports whether op is an async op: its WITH clause set
// mode="async" AND the EXEC scheme is one the chassis knows how to
// run asynchronously. Two flavors share this gate today:
//   - Remote async: http(s):// EXEC. Chassis POSTs a job envelope
//     to the worker and suspends; worker calls back with the result.
//   - Local async: mcp+http(s):// EXEC. Chassis runs ExecMCPHTTP
//     itself in a background goroutine and writes the terminal
//     directly — no worker, no callback URL needed. isLocalAsyncOp
//     distinguishes the two so the dispatch path can branch.
//   - Workspace async: workspace://<name>/exec. The command is handed to
//     a machine that reports its end itself (an attached machine); the
//     node holding that machine's link records the result. See
//     isWorkspaceAsyncOp and workspace_async.go.
func isAsyncOp(op operation.Operation) bool {
	if op.Resonator == nil {
		return false
	}
	if gjson.Get(op.Meta, "mode").String() != "async" {
		return false
	}
	ex := op.Resonator.Exec
	return strings.HasPrefix(ex, "http://") ||
		strings.HasPrefix(ex, "https://") ||
		strings.HasPrefix(ex, "mcp+http://") ||
		strings.HasPrefix(ex, "mcp+https://") ||
		isWorkspaceExec(ex)
}

// isWorkspaceExec reports whether ref is a workspace exec: the one
// workspace verb that can run async.
func isWorkspaceExec(ref string) bool {
	return strings.HasPrefix(ref, "workspace://") && strings.HasSuffix(ref, "/exec")
}

// isWorkspaceAsyncOp reports whether op is `workspace://…/exec WITH mode =
// "async"`: an async op with a dispatch of its own (neither a worker's
// callback nor a goroutine here).
func isWorkspaceAsyncOp(op operation.Operation) bool {
	return isAsyncOp(op) && isWorkspaceExec(op.Resonator.Exec)
}

// isLocalAsyncOp reports whether op runs in a chassis-internal
// goroutine (rather than via the remote-worker callback contract).
// Distinct from isAsyncOp: the latter is the umbrella gate; this is
// the per-op routing choice. `mode = "async"` on plain HTTP(S) uses
// the worker-callback contract; `mcp+http(s)://` skips that contract
// because MCP servers aren't expected to know about it. Upstreams that
// "take their time and return when done" without speaking the contract
// belong on `mode = "continuable"`, not here.
func isLocalAsyncOp(op operation.Operation) bool {
	if !isAsyncOp(op) {
		return false
	}
	ex := op.Resonator.Exec
	return strings.HasPrefix(ex, "mcp+http://") ||
		strings.HasPrefix(ex, "mcp+https://")
}

// isContinuableOp reports whether op is `WITH mode = "continuable"`.
// Execution semantics are op-level METADATA, not scheme allowlists: the
// suspend/promote/resume machinery dispatches through the generic Exec, so
// any transport may take the promotion path — `https://` against a slow
// plain HTTP service, `ai://chat` against a slow model, `mcp+http(s)://`,
// even schemes where the timer never plausibly wins (a sub-ms `txco://`
// op just always completes sync; no special-casing). Separate from
// isAsyncOp because the dispatch timing differs: continuable starts SYNC
// and only promotes to a continuation if the upstream takes longer than
// continue_after — while mode="async" IS the HTTP worker-callback contract
// and deliberately stays scheme-gated.
func isContinuableOp(op operation.Operation) bool {
	if op.Resonator == nil {
		return false
	}
	return gjson.Get(op.Meta, "mode").String() == "continuable"
}

// dispatchLocalAsync runs a local-async op fire-and-forget:
//
//   - Materializes any WITH `secrets.*` BEFORE detaching, against the
//     live request ctx (tenant pin + request secret cache); the detached
//     goroutine owns the bag's lifetime from there.
//   - Records a 'pending' step on the suspending request's trace
//     (synchronous; same shape as remote async's dispatch ack)
//     so the original trace shows the barrier op even though the
//     work hasn't finished.
//   - Spawns a detached goroutine under detachedOpContext — detached
//     from the request's CANCELLATION (the 202 emit ending the request
//     can't kill the in-flight op) but carrying its VALUES: tenant and
//     source pins (per-tenant MCP session cache, secret resolution),
//     rid, and a fresh envelope-seeded fuel budget so detached work
//     meters like sync work. The per-op timeout still bounds the work.
//   - On completion the goroutine writes the terminal (transport +
//     drawn fuel) and, if the stage is now fully resumable, claims and
//     Resume's it — symmetric with the remote-worker callback handler.
func (pu *Unit) dispatchLocalAsync(reqCtx context.Context, op operation.Operation, raw, runID, stage string, ordinal int, name string) {
	// Honor op-timeout-max even though the work runs detached.
	timeout, over := pu.opMetaTimeout(op)
	if over {
		pu.Logger.Error("op timeout exceeds op-timeout-max; failing op",
			zap.String("stage", stage), zap.String("op", name))
		_, _ = pu.Runs.RecordTerminal(reqCtx, runID, stage, ordinal, name, "failed",
			continuation.TerminalMeta{}, failPayload("op timeout exceeds op-timeout-max"))
		return
	}

	if secrets.HasRefs(op.Meta) {
		if merr := pu.materializeOpSecrets(reqCtx, &op); merr != nil {
			pu.Logger.Error("local-async: secret materialization failed",
				zap.String("stack", op.Stack), zap.Int("scope", op.Scope),
				zap.String("op_name", op.Name), zap.Error(merr))
			_, _ = pu.Runs.RecordTerminal(reqCtx, runID, stage, ordinal, name, "failed",
				continuation.TerminalMeta{}, failPayload(merr.Error()))
			return
		}
	}

	// 'pending' step on the original (suspending) trace so the
	// barrier scope is visible there — same shape as remote async.
	aStart := time.Now()
	ack, _ := json.Marshal(map[string]string{"status": "accepted", "transport": "async-local"})
	trace.FromContext(reqCtx).Step(trace.StepInfo{
		Stack: op.Stack, Scope: op.Scope, Name: name,
		Operation: op.Resonator.Exec, Transport: "async",
		Input:     []byte(op.Input),
		Output:    ack,
		StartedAt: aStart, FinishedAt: time.Now(),
		Status: "pending", StackVersion: pu.tracedStackVersion(reqCtx, op.Stack),
	})

	// Detach under the value-preserving ctx (built now, while the request
	// values are certainly live).
	workCtx, fuelStart, cancel := pu.detachedOpContext(reqCtx, raw, timeout)
	endWork := pu.Work.Begin() // outlives the request: shutdown waits for it
	go func() {
		defer endWork()
		defer cancel()

		// Spawn a resume trace — symmetric with continuation.go's
		// callback handler. The actual MCP call, RecordTerminal,
		// and any subsequent Resume scopes all emit step events
		// to this trace, so admin-ui shows them under one rid
		// distinct from the suspending request's rid.
		//
		// finCtx runs the record/resume sequence: workCtx bounds the op
		// and may be at (or past) its deadline by the time the terminal
		// lands — a slow upstream must not starve the resume pipeline.
		finCtx, tracer, runTenant := pu.BeginResumeTrace(carryIssued(context.Background(), workCtx), pu.Sink, runID, stage,
			ResumeTraceOptions{IdleTTL: timeout + detachedTraceSlack})
		if tracer != nil {
			workCtx = trace.WithContext(workCtx, tracer)
		}

		// The transport is persisted on the terminal so the resume merge
		// applies the same trust decision the sync path would (mcp+http is
		// author-controlled, so this output still gets sanitized there).
		out, transport, eerr := pu.Exec(workCtx, op)
		op.Secrets.Zero()
		drawnFuel := fuelUsedFromCtx(workCtx) - fuelStart
		if drawnFuel < 0 {
			drawnFuel = 0
		}
		status := "completed"
		var payload string
		if eerr != nil {
			status = "failed"
			payload = string(failPayload(eerr.Error()))
		} else {
			payload = out.Raw
			if out.Type == event.Null || payload == "" {
				payload = "{}"
			}
			if op.Resonator.Emit != nil {
				out, oerr := pu.OverlayResponseFor(workCtx, op.EnvelopeView(), payload, op.Resonator.Emit.Overrides)
				if oerr != nil {
					status = "failed"
					payload = string(failPayload(oerr.Error()))
				} else {
					payload = out
				}
			}
		}
		if _, terr := pu.Runs.RecordTerminal(finCtx, runID, stage, ordinal, name, status,
			continuation.TerminalMeta{Transport: transport, FuelUsed: drawnFuel}, []byte(payload)); terr != nil {
			pu.Logger.Error("local-async: RecordTerminal failed",
				zap.String("run", runID), zap.String("stage", stage),
				zap.String("op", name), zap.Error(terr))
			if tracer != nil {
				tracer.End("error", "local-async: RecordTerminal failed: "+terr.Error(), nil)
			}
			return
		}

		// Stage may have other async ops still pending — only
		// drive resume when this completion makes the stage
		// resumable. Symmetric with continuation.go's callback
		// handler.
		ss, sserr := pu.Runs.ReadStageSuspended(finCtx, runID, stage)
		if sserr != nil {
			if tracer != nil {
				tracer.End("error", "local-async: ReadStageSuspended failed: "+sserr.Error(), nil)
			}
			return
		}
		state, _ := pu.Runs.StageState(finCtx, runID, stage, ss.Manifest)
		if state != continuation.StateResumable {
			// Sibling ops still pending — partial completion. The
			// other op's callback will drive resume.
			if tracer != nil {
				tracer.End("ok", "", nil)
			}
			return
		}
		won, _ := pu.Runs.ClaimResume(finCtx, runID, stage)
		if !won {
			if tracer != nil {
				tracer.End("ok", "", nil)
			}
			return
		}
		rerr := pu.Resume(finCtx, runID, stage)
		if rerr != nil {
			pu.Logger.Error("local-async: Resume failed",
				zap.String("run", runID), zap.String("stage", stage), zap.Error(rerr))
		}
		if tracer != nil {
			rStatus := "ok"
			rReason := ""
			var final []byte
			if rerr != nil {
				rStatus = "error"
				rReason = "local-async: Resume failed: " + rerr.Error()
			} else if res, ok, _ := pu.Runs.ReadResult(finCtx, runID); ok {
				final = res
			}
			// Attribute the resume trace to the run's stored tenant slug (what
			// admin scoping filters on); fuel/bytes best-effort from final.
			trace.EmitUsage(tracer, FuelUsedFromEnvelope(string(final)), len(final), runTenant)
			tracer.End(rStatus, rReason, final)
		}
	}()
}

// materializeOpSecrets resolves every WITH `secrets.*` reference on op into
// op.Secrets (per-op SecretBag). Shared by the sync dispatch loop and the
// continuable path — both materialize BEFORE Exec against a ctx that carries
// the tenant pin (and, when live, the request secret cache + budget). The
// CALLER owns the bag's lifetime: Zero after the op's in-flight work
// completes — for a continuable promotion that is the detached goroutine,
// never the suspending request frame (a mid-flight wipe corrupts per-retry
// credential reads, e.g. openrouter's per-attempt Authorization build).
func (pu *Unit) materializeOpSecrets(ctx context.Context, op *operation.Operation) error {
	if pu.Secrets == nil {
		return errors.New("op declares `secrets` but the secret store is not configured (--secret-master-key unset)")
	}
	refs, perr := secrets.ParseRefs(op.Meta)
	if perr != nil {
		return fmt.Errorf("invalid `secrets` declaration: %w", perr)
	}
	tenantSlug := tenantScope(ctx)
	optional := secrets.OptionalNames(refs)
	for _, name := range secrets.DistinctNames(refs) {
		cleartext, _, merr := pu.Secrets.MaterializeForOpSlug(ctx, tenantSlug, op.Stack, name)
		if merr != nil {
			if optional[name] && errors.Is(merr, secrets.ErrSecretNotFound) {
				// Declared `secrets.<x>.optional = true`: an unset secret is
				// a state the handler interprets (bag.Get reports absence),
				// not a dispatch failure. Only "not found" is forgiven; a
				// store/key error below still fails the op.
				pu.Logger.Debug("optional secret not set; op runs without it",
					zap.String("stack", op.Stack), zap.Int("scope", op.Scope),
					zap.String("op_name", op.Name), zap.String("secret", name))
				continue
			}
			return fmt.Errorf("secret %q: %w", name, merr)
		}
		op.Secrets.Set(name, cleartext)
		// Per-reference counter (cache hits + misses). Operationally
		// useful for spotting a runaway op that re-materializes the same
		// secret thousands of times per second, and for per-tenant audit/
		// quota signals. NEVER includes the cleartext.
		pu.Mc.RecordSecretMaterialize(ctx, tenantSlug, name)
		// Fuel charge for the materialization. Err ignored; next Run-entry
		// catches overshoot (same pattern as Exec). Audit happens before
		// fuel so the audit invariant holds even if fuel exhausts mid-loop.
		_ = addFuel(ctx, fuelCostSecretMaterialize, op.Stack+"/"+strconv.Itoa(op.Scope))
	}
	return nil
}

func (pu *Unit) scopeHasAsync(ops []operation.Operation) bool {
	for _, op := range ops {
		if isAsyncOp(op) {
			return true
		}
	}
	return false
}

// opIdentity is the stable per-scope op name used for ordinal sort and
// store keys. File-derived Name is the identity; legacy nameless rules
// fall back to OpID.
func opIdentity(op operation.Operation) string {
	if op.Name != "" {
		return op.Name
	}
	return op.OpID
}

func (pu *Unit) callbackURLFor(opc string) string {
	base := strings.TrimRight(pu.CallbackBaseURL, "/")
	if base == "" {
		host := pu.Conf.Fqdn
		if host == "" {
			host = "localhost"
		}
		base = "http://" + host + pu.Conf.WebAddr
	}
	return base + "/_txc/continuations/op/" + opc + "/complete"
}

func failPayload(msg string) []byte {
	b, _ := json.Marshal(map[string]any{"error": map[string]string{"message": msg}})
	return b
}

// abortPayload is what an aborted run answers its client with: the error
// with its code, and the web status a response writer renders it at (the
// continuation responses set theirs the same way). Transport-neutral
// otherwise; the inlet that has no status to render ignores it.
func abortPayload(ab *AbortError) string {
	b, _ := json.Marshal(map[string]any{
		"err":   "aborted",
		"error": map[string]string{"code": "txco_run_aborted", "message": ab.Error()},
		"_txc":  map[string]any{"web": map[string]any{"res": map[string]any{"status": 503}}},
	})
	return string(b)
}

// suspendBarrierScope is the barrier path: persist ALL durable records
// (run, stage manifest, op-created + op-continuation lookups) BEFORE any
// worker is invoked, then dispatch (sync ops execute and record their
// terminal immediately; async ops POST their worker and record accept),
// then return 202 to the client. The run resumes later via the callback
// endpoint. Resume reuses advanceAfterScope (see Phase 3).
func (pu *Unit) suspendBarrierScope(ctx context.Context, raw string, ops []operation.Operation, resCh chan event.Payload) error {
	cstage := ops[0].Stack + "/" + strconv.Itoa(ops[0].Scope)
	stack := ops[0].Stack
	tenant, _ := ctx.Value(ctxKeyTenant).(string)

	// Deterministic ordinal = position after sorting the scope's ops by
	// identity. Sort an index slice so ops itself is untouched.
	order := make([]int, len(ops))
	for i := range ops {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return opIdentity(ops[order[a]]) < opIdentity(ops[order[b]])
	})

	// expires_at = max WITH max_duration among async ops (0 ⇒ no expiry
	// in v1; the sweeper is deferred).
	var maxDur time.Duration
	for _, op := range ops {
		if !isAsyncOp(op) {
			continue
		}
		if v := gjson.Get(op.Meta, "max_duration"); v.Exists() {
			if d, derr := time.ParseDuration(v.String()); derr == nil && d > maxDur {
				maxDur = d
			}
		}
	}
	var expiresAt time.Time
	expStr := ""
	if maxDur > 0 {
		expiresAt = time.Now().UTC().Add(maxDur)
		expStr = expiresAt.Format(time.RFC3339)
	}

	// Fresh request → create the run + client handle. Resume (a later
	// async barrier on the same run) → reuse the existing identity and
	// only add this stage's docs; no new run, no client 202.
	var runID, rcid string
	resuming := false
	// Snapshot hash recorded on the run/stage docs (debug/trace only —
	// resume loads the snapshot doc by runID, not by hash). Set on first
	// suspend; "" on a re-entered (resume) suspend of the same run.
	snapHash := ""
	if ri, ok := resumeRunFrom(ctx); ok {
		runID, rcid, resuming = ri.runID, ri.rcid, true
	} else if di, ok := deferredRunFrom(ctx); ok {
		// A deferred op was already dispatched on this request, so the run
		// (and its opstack snapshot) already exist. Reuse that identity for
		// this same-scope barrier rather than minting a second run. NOT
		// resuming: the client is still attached and this is its first 202.
		runID, rcid = di.runID, di.rcid
	} else {
		var err error
		// Freeze the opstack this run resolves against into an immutable
		// continuation doc. Resume rebuilds an in-memory DB from it and
		// runs the same lookup query, so a later `txco apply` cannot
		// change what this in-flight run executes. snapshotOpstack
		// failure (or an empty/untenanted stack) degrades to "" — resume
		// then falls back to the live opstack (back-compat).
		var snapData []byte
		var snapN int
		if d, h, n, serr := pu.snapshotOpstack(ctx, tenant); serr != nil {
			pu.Logger.Warn("opstack snapshot failed; run will resume against live opstack",
				zap.String("tenant", tenant), zap.String("stack", stack), zap.Error(serr))
		} else if n > 0 {
			snapData, snapHash, snapN = d, h, n
		}
		// originRID = the suspending request's trace rid (back-pointer
		// for admin-ui trace linking). stack_version_id carries the
		// opstack-snapshot content hash.
		originRID, _ := ctx.Value(config.CtxKeyRid).(string)
		runID, rcid, err = pu.Runs.CreateRun(ctx, tenant, stack, snapHash, cstage, originRID, expiresAt)
		if err != nil {
			return err
		}
		if snapN > 0 {
			if werr := pu.Runs.WriteOpstackSnapshot(ctx, runID, snapData); werr != nil {
				pu.Logger.Warn("opstack snapshot write failed; run will resume against live opstack",
					zap.String("run", runID), zap.Error(werr))
			}
		}
		_ = pu.Runs.AppendEvent(ctx, runID, "run.created", map[string]any{
			"stack": stack, "stage": cstage, "tenant": tenant,
		})
	}

	// Mark the suspend on the current request's trace so admin-ui can
	// link it to the resume trace(s). Cheap; NoopTracer when tracing off.
	trace.FromContext(ctx).Event(trace.TimelineEvent{
		Ts:    time.Now(),
		Event: "continuation.suspend",
		Fields: map[string]any{
			"run_id":              runID,
			"run_continuation_id": rcid,
			"stage":               cstage,
		},
	})

	type asyncCred struct {
		opc   string
		token string
	}
	creds := make(map[int]asyncCred) // ordinal → cred
	manifest := make([]continuation.OpManifestEntry, 0, len(order))
	specs := make([]continuation.OpRecordSpec, 0, len(order))
	for ordinal, idx := range order {
		op := ops[idx]
		name := opIdentity(op)
		async := isAsyncOp(op)
		in := op.Input
		if in == "" {
			in = "{}"
		}
		sp := continuation.OpRecordSpec{
			Ordinal: ordinal, Op: name, Async: async,
			Input: []byte(in), ExpiresAt: expiresAt,
		}
		if async {
			opc, oerr := continuation.NewOpContinuationID()
			if oerr != nil {
				return oerr
			}
			token, hash, terr := continuation.MintToken()
			if terr != nil {
				return terr
			}
			sp.OpContinuationID = opc
			sp.TokenHash = hash
			creds[ordinal] = asyncCred{opc: opc, token: token}
		}
		manifest = append(manifest, continuation.OpManifestEntry{Ordinal: ordinal, Op: name, Async: async})
		specs = append(specs, sp)
	}

	if err := pu.suspendStage(ctx, runID, cstage, raw, snapHash, manifest); err != nil {
		return err
	}
	if err := pu.Runs.CreateOpRecords(ctx, runID, cstage, specs); err != nil {
		return err
	}
	_ = pu.Runs.AppendEvent(ctx, runID, "stage.suspended", map[string]any{
		"stage": cstage, "ops": len(manifest),
	})

	// Only now dispatch. Every durable record exists, so a worker that
	// calls back immediately (even before the 202 below) resolves fine.
	var wg sync.WaitGroup
	// settled counts async ops whose terminal was recorded during dispatch
	// itself (a workspace exec that could not be handed over, or was run in
	// place). No callback will ever arrive for those, so this function
	// drives the resume itself once the 202 is out.
	var settled atomic.Int32
	for ordinal, idx := range order {
		op := ops[idx]
		name := opIdentity(op)
		async := isAsyncOp(op)

		// Local async: detached from wg so the 202 emits immediately
		// without waiting for the (possibly slow) chassis-internal
		// op to complete. Records 'pending' on the suspending trace
		// inline, then spawns a background goroutine that runs the
		// op, writes its terminal, and triggers Resume when the
		// stage is fully complete.
		if async && isLocalAsyncOp(op) {
			pu.dispatchLocalAsync(ctx, op, raw, runID, cstage, ordinal, name)
			continue
		}

		wg.Add(1)
		go func(ordinal int, op operation.Operation, name string, async bool) {
			defer wg.Done()
			// A workspace async op has a dispatch of its own, with its own
			// reading of WITH timeout (it bounds only the handoff), so it
			// branches off before the checks below.
			if async && isWorkspaceAsyncOp(op) {
				cr := creds[ordinal]
				if pu.dispatchWorkspaceAsync(ctx, op, runID, cstage, ordinal, name, cr.opc, cr.token) {
					settled.Add(1)
				}
				return
			}
			timeout, over := pu.opMetaTimeout(op)
			if over {
				pu.Logger.Error("op timeout exceeds op-timeout-max; failing op",
					zap.String("stage", cstage), zap.String("op", name))
				_, _ = pu.Runs.RecordTerminal(ctx, runID, cstage, ordinal, name, "failed",
					continuation.TerminalMeta{}, failPayload("op timeout exceeds op-timeout-max"))
				return
			}
			octx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			if !async {
				// The transport rides the terminal so the resume merge makes
				// the same trust decision the sync path would — a trusted
				// txco://ai:// sibling in a barrier scope keeps its reserved
				// stamps; worker/mock/http output is still sanitized there.
				out, transport, eerr := pu.Exec(octx, op)
				if eerr != nil {
					_, _ = pu.Runs.RecordTerminal(ctx, runID, cstage, ordinal, name, "failed",
						continuation.TerminalMeta{Transport: transport}, failPayload(eerr.Error()))
					return
				}
				payload := out.Raw
				if out.Type == event.Null || payload == "" {
					payload = "{}"
				}
				if op.Resonator != nil && op.Resonator.Emit != nil {
					out, oerr := pu.OverlayResponseFor(octx, op.EnvelopeView(), payload, op.Resonator.Emit.Overrides)
					if oerr != nil {
						_, _ = pu.Runs.RecordTerminal(ctx, runID, cstage, ordinal, name, "failed",
							continuation.TerminalMeta{Transport: transport}, failPayload(oerr.Error()))
						return
					}
					payload = out
				}
				_, _ = pu.Runs.RecordTerminal(ctx, runID, cstage, ordinal, name, "completed",
					continuation.TerminalMeta{Transport: transport}, []byte(payload))
				return
			}

			cr := creds[ordinal]
			env := AsyncEnvelope{
				OpContinuationID:  cr.opc,
				CallbackURL:       pu.callbackURLFor(cr.opc),
				RunID:             runID,
				RunContinuationID: rcid,
				Stack:             stack,
				Stage:             cstage,
				Op:                name,
				ExpiresAt:         expStr,
			}
			aStart := time.Now()
			jobID, aerr := pu.ExecHTTPAsync(octx, op, env, cr.token)
			if aerr != nil {
				pu.Logger.Warn("async dispatch failed",
					zap.String("stage", cstage), zap.String("op", name), zap.Error(aerr))
				trace.FromContext(octx).Step(trace.StepInfo{
					Stack: op.Stack, Scope: op.Scope, Name: name,
					Operation: op.Resonator.Exec, Transport: "async",
					Input:     []byte(op.Input),
					StartedAt: aStart, FinishedAt: time.Now(),
					Status: "error", Error: aerr.Error(),
				})
				_, _ = pu.Runs.RecordTerminal(ctx, runID, cstage, ordinal, name, "failed",
					continuation.TerminalMeta{}, failPayload(aerr.Error()))
				return
			}
			_ = pu.Runs.RecordAccepted(ctx, runID, cstage, ordinal, name, jobID)
			// Surface the async op on the suspending request's trace so
			// the barrier scope is visible (not a gap between the last
			// sync scope and request.end). Status "pending": dispatched,
			// awaiting the worker callback. The completed/failed result
			// is recorded on the resume trace (see Resume).
			ack, _ := json.Marshal(map[string]string{"status": "accepted", "job_id": jobID})
			trace.FromContext(octx).Step(trace.StepInfo{
				Stack: op.Stack, Scope: op.Scope, Name: name,
				Operation: op.Resonator.Exec, Transport: "async",
				Input:     []byte(op.Input),
				Output:    ack,
				StartedAt: aStart, FinishedAt: time.Now(),
				Status: "pending",
			})
		}(ordinal, op, name, async)
	}
	wg.Wait()

	// Under resume there is no client waiting (it already got its 202 on
	// the original request); emitting here would be misread by Resume's
	// capture channel as a final result. Re-suspend is silent — except for
	// billing: this ends the resume segment, so its fuel delta is emitted
	// here (the run's eventual final resume only bills from THIS suspend
	// forward).
	if resuming {
		pu.emitResumeSegmentUsage(ctx, raw, runID)
		pu.resumeSettled(settled.Load(), runID, cstage)
		return nil
	}

	pu.emitContinuation202(ctx, raw, rcid, resCh)
	pu.resumeSettled(settled.Load(), runID, cstage)
	return nil
}

// resumeSettled drives a stage's resume when dispatch itself recorded the
// terminal of one of its async ops: no worker will call back for that op,
// so nothing else would. In the background, on its own context — the
// request's ends with the 202. ClaimResume has one winner, so a callback
// for a sibling op that lands at the same moment is harmless.
func (pu *Unit) resumeSettled(n int32, runID, stage string) {
	if n == 0 {
		return
	}
	endWork := pu.Work.Begin()
	go func() {
		defer endWork()
		pu.DriveDeferredResume(runID, stage)
	}()
}

// streamOpen reports whether the HTTP response is already streaming: a body
// flushed from a non-terminal scope (the flag the streaming block in Run
// sets on the envelope) or an op that opened the stream itself (stream.go).
func streamOpen(ctx context.Context, raw string) bool {
	if gjson.Get(raw, "_txc.runtime.http_stream_open").Bool() {
		return true
	}
	s := streamSinkFrom(ctx)
	return s != nil && s.Opened()
}

// endStream closes a streaming response in place of a payload its writers
// would drop (a promotion's 202, a failure's error): the client has its
// head and body, and the head is locked. The envelope rides on the
// terminator, as the terminal-scope close sends it, so the dispatch tee
// bills and files the request as usual.
func (pu *Unit) endStream(ctx context.Context, raw string, resCh chan event.Payload) {
	select {
	case resCh <- event.Payload{Raw: syncBudgetToEnvelope(ctx, raw), Type: event.StreamEnd}:
	case <-ctx.Done():
	}
	if s := streamSinkFrom(ctx); s != nil {
		s.markClosed()
	}
}

// emitContinuation202 synthesizes and emits the client "still running"
// response for a suspended run. The poll/deferred-response URL is the same
// request path + ?_txc.continuation=<rcid> (the dedicated GET was removed;
// this marker form flows through the normal traced pipeline —
// detectTenantBody short-circuits it to txco://continuation-result).
//
// Shared by the same-scope barrier (suspendBarrierScope) and the
// deferred-join suspend path so both emit an identical 202/303.
//
// A response already STREAMING is ended instead. A body written in a
// non-terminal scope went out as a StreamHead and its chunk at that scope's
// end (the head locked, the request kept open for the rest of the
// pipeline), so the client already has its answer; the 202 would be a JSON
// payload the stream writers (web, grant, websocket) do not handle, and no
// StreamEnd would ever come from a pipeline that suspends here — the
// request held to its deadline and was reset (seen on www.onepony.com
// 2026-10-11: the loop's early 200 to the chat, then `0501` promoting).
// The terminator carries the envelope as the terminal-scope close does, so
// the dispatch tee bills and files the request as usual.
func (pu *Unit) emitContinuation202(ctx context.Context, raw, rcid string, resCh chan event.Payload) {
	if streamOpen(ctx, raw) {
		pu.Logger.Info("continuation promoted on an open stream; ending the stream, the client has its answer",
			zap.String("rcid", rcid))
		pu.endStream(ctx, raw, resCh)
		return
	}

	reqFields := gjson.GetMany(raw,
		"_txc.web.req.url.path", "_txc.web.req.headers.Accept.0",
		"_txc.web.req.url.query.format.0")
	pollPath := reqFields[0].String()
	if pollPath == "" {
		pollPath = "/"
	}
	pollURL := pollPath + "?_txc.continuation=" + rcid
	accept := reqFields[1].String()
	format := reqFields[2].String()
	out := raw

	if format != "json" && strings.Contains(accept, "text/html") {
		// Browser: a 202+JSON Location is NOT auto-followed by browsers,
		// so a human hitting the app would just see raw JSON. Redirect
		// (303 See Other) to the poll URL — the browser GETs it and
		// lands on the branded waiting page, which then polls itself.
		// Whole arrays, not .0: this is the chassis's answer, and the web
		// head sends every value, so a stack value left at .1 would ride
		// along.
		out = jsonx.SetMany(out, []jsonx.PathVal{
			{Path: "_txc.web.res.status", Val: 303},
			{Path: "_txc.web.res.headers.location", Val: []string{pollURL}},
			{Path: "_txc.web.res.headers.content-type", Val: []string{"text/plain; charset=utf-8"}},
			{Path: "_txc.web.res.headers.cache-control", Val: []string{"no-store"}},
			// A short body, as redirects carry; the browser discards it and
			// follows Location.
			{Path: "_txc.web.res.body", Val: base64.StdEncoding.EncodeToString([]byte("redirecting…\n"))},
		})
	} else {
		// Machine / curl / programmatic poller: 202 + JSON status +
		// Location header (parsed, not auto-followed). no-store: the
		// poll URL returns different content over time, a cached 202
		// would strand the client on "running" forever.
		cbody, _ := json.Marshal(map[string]string{"status": "running", "continuation": rcid})
		out = jsonx.SetMany(out, []jsonx.PathVal{
			{Path: "_txc.web.res.status", Val: 202},
			{Path: "_txc.web.res.headers.location", Val: []string{pollURL}},
			{Path: "_txc.web.res.headers.retry-after", Val: []string{"3"}},
			{Path: "_txc.web.res.headers.content-type", Val: []string{"application/json"}},
			{Path: "_txc.web.res.headers.cache-control", Val: []string{"no-store"}},
			{Path: "_txc.web.res.body", Val: base64.StdEncoding.EncodeToString(cbody)},
		})
	}

	// A durable suspend IS acceptance: by the time this response is emitted
	// the run is persisted and will complete regardless of what the mail
	// session says. So when the originating inlet is LMTP (the PINNED
	// source, never the rewritable envelope field) and no verdict was
	// pre-emitted, synthesize 250 — the default-deny 550 would permanently
	// bounce a message the chassis is still processing, and a 4xx would be
	// worse (the sender retries and the flow runs twice). A pre-emitted
	// verdict (code or per-recipient array) always wins.
	if sourceScope(ctx) == "lmtp" &&
		!gjson.Get(out, "_txc.lmtp.res.code").Exists() &&
		!gjson.Get(out, "_txc.lmtp.res.recipients").Exists() {
		pu.Logger.Info("continuation promoted on lmtp with no verdict; synthesizing 250 accept",
			zap.String("rcid", rcid))
		vals := []jsonx.PathVal{{Path: "_txc.lmtp.res.code", Val: 250}}
		if !gjson.Get(out, "_txc.lmtp.res.msg").Exists() {
			vals = append(vals, jsonx.PathVal{Path: "_txc.lmtp.res.msg", Val: "accepted; processing continues"})
		}
		out = jsonx.SetMany(out, vals)
	}
	// Same reasoning for the IMAP answer lane: a mailbox whose policy asks
	// the stack first gets a durable suspend as "ok" — the client's APPEND
	// (or MOVE) is accepted and the flow keeps working on it. A pre-emitted
	// `_txc.imap.res` always wins. Mirrors the LMTP 250 above.
	if sourceScope(ctx) == "imap" && !gjson.Get(out, "_txc.imap.res").Exists() {
		pu.Logger.Info("continuation promoted on imap with no verdict; synthesizing ok",
			zap.String("rcid", rcid))
		out = jsonx.SetMany(out, []jsonx.PathVal{
			{Path: "_txc.imap.res.ok", Val: true},
			{Path: "_txc.imap.res.msg", Val: "accepted; processing continues"},
		})
	}

	select {
	case resCh <- event.Payload{Raw: out, Type: event.JSON}:
	case <-ctx.Done():
	}
}

// Resume merges all op-terminal outputs for (runID, stage) in ascending
// ordinal onto the stage's scope-entry envelope, then drives the opstack
// forward via advanceAfterScope (the same engine the sync path uses).
// Called by the winning continuation callback. Writes result.json on
// terminal completion; if the pipeline re-suspends at a later async
// barrier nothing is written here — that stage's callbacks drive it. A
// failed sibling op fails the stage (design: a failed sibling fails the
// scope). Runs in the caller's ctx, not the dead request ctx.
func (pu *Unit) Resume(ctx context.Context, runID, stage string) error {
	start := time.Now() // resume-segment wall-clock, for the billing usage line
	ss, err := pu.Runs.ReadStageSuspended(ctx, runID, stage)
	if err != nil {
		return err
	}

	// Deferred-join resume diverges from the same-scope barrier. A same-scope
	// barrier's manifest entries ARE the suspended scope's own ops (they ran
	// as the scope), so the resume merges their terminals and calls
	// advanceAfterScope (post-scope decision). A deferred-join suspend's
	// manifest entries are ops dispatched at an EARLIER scope; the join
	// scope's own ops (the SELECT … that consumes the result) have NOT run.
	// So the deferred path merges the deferred terminals then RE-RUNS the
	// join scope. Detected by manifest entries carrying OpContinuationID.
	if isDeferredJoinManifest(ss.Manifest) {
		return pu.resumeDeferredJoin(ctx, runID, stage, ss)
	}

	merged := ss.ScopeEnvelope
	if merged == "" {
		merged = "{}"
	}

	// Parsed once for the per-op trace steps below, so the barrier scope
	// (e.g. 300) shows on the resume trace with each async op's worker
	// result — the other side of the suspend-trace's "pending" steps.
	rStack, rScope, _ := pu.StageParse(stage)

	entries := append([]continuation.OpManifestEntry(nil), ss.Manifest...)
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Ordinal < entries[j].Ordinal })
	// Fuel the detached op(s) charged to their own budget while running
	// outside the request (continuable promotion) — folded into the merged
	// envelope below so the resumed segment bills it. 0 for worker terminals.
	var detachedFuel int64
	for _, e := range entries {
		term, terr := pu.Runs.ReadOpTerminal(ctx, runID, stage, e.Ordinal, e.Op)
		if terr != nil {
			return terr
		}
		// Show the transport that actually produced the terminal when it was
		// recorded (chassis-dispatched ops); worker callbacks and legacy docs
		// carry "" and keep the historical "async" label.
		stepTransport := term.Transport
		if stepTransport == "" {
			stepTransport = "async"
		}
		// How long the op took, when whoever ran it could say. A worker's
		// callback can't: all that is known is when it was waited on.
		stepStart, stepFinish := ss.SuspendedAt, term.RecordedAt
		if !term.StartedAt.IsZero() && !term.FinishedAt.IsZero() {
			stepStart, stepFinish = term.StartedAt, term.FinishedAt
		}
		if term.Status == "failed" {
			var eb []byte
			if term.ErrorKey != "" {
				eb, _ = pu.Runs.Get(ctx, term.ErrorKey)
			}
			trace.FromContext(ctx).Step(trace.StepInfo{
				Stack: rStack, Scope: rScope, Name: e.Op, Operation: term.Operation, Transport: stepTransport,
				Output: eb, StartedAt: stepStart, FinishedAt: stepFinish, Model: term.Model,
				Status: "error", Error: "op failed", StackVersion: term.StackVersion,
			})
			_ = pu.Runs.FailStage(ctx, runID, stage, "op-failed:"+e.Op)
			pu.dropBody(ctx, runID, ss.ScopeEnvelope)
			_ = pu.Runs.AppendEvent(ctx, runID, "stage.failed",
				map[string]any{"stage": stage, "op": e.Op})
			return nil
		}
		var ob []byte
		if term.OutputKey != "" {
			var gerr error
			ob, gerr = pu.Runs.Get(ctx, term.OutputKey)
			if gerr != nil {
				return gerr
			}
		}
		trace.FromContext(ctx).Step(trace.StepInfo{
			Stack: rStack, Scope: rScope, Name: e.Op, Operation: term.Operation, Transport: stepTransport,
			Output: ob, StartedAt: stepStart, FinishedAt: stepFinish, Model: term.Model,
			Status: "completed", StackVersion: term.StackVersion,
		})
		detachedFuel += term.FuelUsed
		if s := string(ob); s != "" && s != "{}" {
			// Stored terminal output is projected by the trust of the
			// transport that produced it (persisted on the terminal doc).
			// Worker-callback and legacy terminals carry no transport ⇒
			// author-controlled ⇒ full strip, so a hostile/buggy worker
			// cannot forge tenant/computed/budget on resume. A trusted
			// chassis transport (ai://, txco://) keeps its reserved stamps
			// (`_txc.chat.*`, `_txc.computed.*`) — but even trusted bytes
			// are projected: the unforgeable core (tenant/fuel/ttl/rid/src)
			// can never be replayed out of the store.
			s = sanitizeTerminalOutput(term.Transport, s)
			if m, merr := pu.MergeJSON(merged, s); merr == nil {
				merged = m
			} else {
				pu.Logger.Warn("resume merge error",
					zap.String("run", runID), zap.String("op", e.Op), zap.Error(merr))
			}
		}
	}
	if detachedFuel > 0 {
		// Runtime-owned write (op output can never set this — the projection
		// above strips it): the detached op's fuel joins the envelope meter,
		// so the recursed Run's loadBudget and the resume billing delta
		// (emitResumeUsage) both see it.
		merged, _ = sjson.Set(merged, "_txc.fuel_used",
			FuelUsedFromEnvelope(merged)+detachedFuel)
	}

	// Reconstruct ops/nextOps exactly as Run's prelude does, against the
	// merged envelope. rctx carries the run identity so a later async
	// barrier reuses this run (multi-stage) instead of minting a new one.
	//
	// Pin the tenant from the suspended SCOPE-ENTRY envelope, mirroring
	// Run's pin (the `ctxKeyTenant` set at processor.go:278 from
	// `_txc.tenant`). Resume is called with the web controller's ctx,
	// which has no tenant pinned; without this OpsForStage is scoped to
	// "" and finds zero ops, so the run completes stuck at the barrier
	// scope.
	//
	// SECURITY: read from ss.ScopeEnvelope (the chassis-stamped envelope
	// captured at suspend, BEFORE any worker output was merged), NOT from
	// `merged`. `merged` has the workers' op outputs deep-merged in; a
	// hostile/buggy worker returning {"_txc":{"tenant":"…"}} would
	// otherwise overwrite the pin and escape into another tenant's
	// stacks. The tenant must come only from chassis-origin data, never
	// from worker-supplied output — same invariant Run enforces by
	// pinning once from the original `raw`.
	//
	// The source and the principal are re-pinned from the same envelope: a
	// resumed scope runs under a fresh context (every resume caller starts
	// from Background), and Run's first-Run pin block is skipped once the
	// opstack snapshot is attached — so without this, SourceScope(ctx) is
	// "" after a suspend and every op that gates on the pinned source
	// (txco://websocket/reply, txco://relay) refuses. resumeContext
	// (frame.go) is the one place both resume paths build this.
	rctx := pu.resumeContext(ctx, ss.ScopeEnvelope, resumeIdent{
		runID:    runID,
		segStage: stage, segFuel: FuelUsedFromEnvelope(ss.ScopeEnvelope),
		segBytes: len(ss.ScopeEnvelope), segStart: start,
	})

	// Resume against the opstack frozen at suspend, not the live one, held
	// for the whole synchronous resume (attachResumeSnapshot, frame.go).
	rctx, releaseSnap := pu.attachResumeSnapshot(ctx, rctx, runID)
	defer releaseSnap()

	ops, err := pu.OpsForStage(rctx, stage)
	if err != nil {
		return err
	}
	ops, err = pu.ResonatingOps(merged, ops, "")
	if err != nil {
		return err
	}
	nextOps, _ := pu.OpsForStage(rctx, pu.nextStageFor(stage, ""))

	capCh := make(chan event.Payload, 1)
	opsDone := false
	if _, aerr := pu.advanceAfterScope(rctx, stage, merged, ops, "", nextOps, &opsDone, capCh, func() {}); aerr != nil {
		return aerr
	}

	select {
	case p := <-capCh:
		// A payload here is a genuine terminal result (halt/default, or a
		// synchronous continuation that ran to completion). Re-suspend is
		// silent under resume, so this is never a 202.
		if werr := pu.Runs.WriteResult(ctx, runID, []byte(p.Raw)); werr != nil {
			return werr
		}
		_ = pu.Runs.AppendEvent(ctx, runID, "run.completed", map[string]any{"stage": stage})
		pu.dropBody(ctx, runID, ss.ScopeEnvelope)
		pu.emitResumeUsage(ss, []byte(p.Raw), runID, stage, time.Since(start))
	default:
		// Re-suspended at a later async barrier; the new stage's docs
		// (and its callbacks) drive the run forward. The fuel it consumed
		// is billed when the run finally completes (its segment's delta).
	}
	return nil
}

// emitResumeUsage bills the resumed segment's fuel to the usage Sink — the
// billing line the main convergence (server.go) writes for a normal request,
// here for the resume half that bypasses that path. Per-segment delta:
// fuel(final) − fuel(suspend envelope); the suspend already billed its
// pre-suspend portion, so this covers only the post-suspend work. Nil-safe.
//
// NOTE: ss.ScopeEnvelope carries scope-ENTRY fuel while the suspend billed up
// to the 202, so the delta slightly over-counts the suspend scope's own
// charges (~tens of fuel per suspended request) — an accepted v1 imprecision.
// This is the BILLING usage.UsageEvent, distinct from the request.usage TRACE
// event (trace.EmitUsage) emitted on the same paths.
func (pu *Unit) emitResumeUsage(ss continuation.StageSuspended, finalRaw []byte, runID, stage string, dur time.Duration) {
	if pu.Usage == nil {
		return
	}
	delta := FuelUsedFromEnvelope(string(finalRaw)) - FuelUsedFromEnvelope(ss.ScopeEnvelope)
	if delta < 0 {
		delta = 0
	}
	stack := gjson.Get(ss.ScopeEnvelope, "_txc.stack").String()
	if stack == "" {
		stack = stage
	}
	pu.Usage.WriteEvent(usage.UsageEvent{
		RID:        continuation.ResumeTraceRID(runID, stage),
		Tenant:     TenantFromEnvelope(ss.ScopeEnvelope), // slug, matches the suspend's line
		Principal:  gjson.Get(ss.ScopeEnvelope, "_txc.principal.id").String(),
		Src:        "continuation",
		Stack:      stack,
		DurationMS: dur.Milliseconds(),
		Status:     "ok",
		BytesIn:    len(ss.ScopeEnvelope),
		BytesOut:   len(finalRaw),
		Fuel:       delta,
		Billable:   true,
		// The suspended envelope still carries the request that started
		// the run, so a resumed segment bills against the same hostname.
		WebHost:   WebHostFromEnvelope(ss.ScopeEnvelope),
		Allowance: cmp.Or(AllowanceFromEnvelope(string(finalRaw)), AllowanceFromEnvelope(ss.ScopeEnvelope)),
	})
}

// emitResumeSegmentUsage bills a resume segment that ended by RE-SUSPENDING
// rather than completing: delta = fuel(envelope being suspended now) −
// fuel(segment-start envelope, carried on the resume ident). Called from the
// silent re-suspend branches (same-scope barrier, continuable promotion,
// deferred join) — without it, a middle segment of a multi-suspend run
// reaches the envelope meter but never a usage line, because the final
// resume's delta subtracts only the LAST suspend's baseline. No-op when
// usage is disabled or ctx carries no resume segment (a first suspend bills
// through the original request's convergence line instead). Same RID as the
// segment's resume trace, so billing and trace stay 1:1.
func (pu *Unit) emitResumeSegmentUsage(ctx context.Context, suspendEnvelope, runID string) {
	if pu.Usage == nil {
		return
	}
	ri, ok := resumeRunFrom(ctx)
	if !ok || ri.segStage == "" {
		return
	}
	delta := FuelUsedFromEnvelope(suspendEnvelope) - ri.segFuel
	if delta < 0 {
		delta = 0
	}
	stack := gjson.Get(suspendEnvelope, "_txc.stack").String()
	if stack == "" {
		stack = ri.segStage
	}
	pu.Usage.WriteEvent(usage.UsageEvent{
		RID:        continuation.ResumeTraceRID(runID, ri.segStage),
		Tenant:     TenantFromEnvelope(suspendEnvelope),
		Principal:  PrincipalScope(ctx),
		Src:        "continuation",
		Stack:      stack,
		DurationMS: time.Since(ri.segStart).Milliseconds(),
		Status:     "ok",
		BytesIn:    ri.segBytes,
		BytesOut:   len(suspendEnvelope),
		Fuel:       delta,
		Billable:   true,
		WebHost:    WebHostFromEnvelope(suspendEnvelope),
		Allowance:  cmp.Or(AllowanceFromEnvelope(suspendEnvelope), AllowanceScope(ctx)),
	})
}

// MergeJSON iterate through top level keys, add them to other struct, return it

// ExecCore on core execution (vs remote)
func (pu *Unit) ExecCore(ctx context.Context, op operation.Operation) (event.Payload, error) {
	opName := op.Resonator.Exec
	pu.Logger.Debug("ExecCore", zap.String("opname", opName))

	root := pu.Mux.Root()
	_, handler, found := root.LongestPrefix([]byte(opName))
	if !found {
		err := errors.New("op not found in core")
		return event.Payload{
			Raw: `{}`,
			//		Raw:  string(opstack),
			Type: event.Null,
			Meta: `{"error":["dial-core-lookup-err"]}`,
		}, err
	}

	var out []byte
	in := []byte(op.Input)

	// Plumb the per-op SecretBag + Meta onto ctx so chassis-core
	// handlers (txco://hmac-sign, txco://basic-auth-encode, future
	// signing ops) can read materialized cleartext AND their WITH-
	// clause parameters. ExecHTTP gets `op` directly; core handlers
	// only get (ctx, opName, in, out), so both travel via ctx.
	// An op that DECLARED `secrets.*` gets its bag even when every
	// declared name was optional and unset (bag empty), so a handler can
	// tell "declared, absent" (bag present, Get reports !ok) from "no
	// secret plumbing at all" (nil bag → a config error in the handler).
	if op.Secrets.Len() > 0 || secrets.HasRefs(op.Meta) {
		ctx = secrets.WithBag(ctx, &op.Secrets)
	}
	if op.Meta != "" {
		ctx = operation.WithMeta(ctx, op.Meta)
	}

	ep, err := handler.(event.OpsHandler).Route(ctx, opName, in, out)
	if err != nil {
		pu.Logger.Debug("event payload error", zap.String("err", err.Error()))
		return event.Payload{
			Raw: `{}`,
			//		Raw:  string(opstack),
			Type: event.Null,
			Meta: `{"error":["processing-err"]}`,
		}, err
	}
	return ep, err
}

// dispatchesToHandler reports whether opName is a transport that hands the
// op's input envelope to a handler, and so gets the runtime identity stamp
// (_txc.op/_txc.step) on that input. The stamp is for the receiver: it says
// which op called.
//
// This is an allowlist. A new transport is NOT stamped until it is named
// here, so decide it when adding one. What is left out today, and why:
//
//   - ai:// and mcp+http(s)://: deliberate. The stamp would leak identity
//     into the ai template env, and mcp argument extraction strips _txc
//     anyway.
//   - outlet://, workspace:// and cap://: no envelope leaves the chassis.
//     The receiver gets only what the op wrote in WITH (a statement and its
//     bound values, a command, a capability's arguments).
//   - call://: the callee starts from a fresh envelope the chassis frames
//     (frameEnvelope), never the caller's, and its own ops are stamped as
//     they dispatch.
//   - Stage jumps (goto:// and the bare stage form) and unsupported
//     schemes never reach a handler.
//
// None of those branches needs the stamp to know who fired: each reads
// op.Stack, op.Scope and op.Name directly, as the trace step does. The
// visible effect is only that a trace's recorded input for such a step
// carries no _txc.op/_txc.step.
//
// SELECT projection applies to ALL transports regardless; only the identity
// stamp is scheme-gated.
func dispatchesToHandler(opName string) bool {
	switch {
	case strings.HasPrefix(opName, "txco://"):
		return true
	case strings.HasPrefix(opName, "http://"):
		return true
	case strings.HasPrefix(opName, "https://"):
		return true
	case strings.HasPrefix(opName, "compute://"):
		return true
	}
	return false
}

// shouldMockByPattern reads `_txc.mocks` from the envelope and reports
// whether the firing op's canonical id (`<stack>/<scope>/<name>`)
// matches one of the patterns. Forward-slash globs with `!` prefix for
// exclusion; semantics come from chassis/utils/filematch (last match
// wins). Accepts a single string OR an array of strings for ergonomics.
// Returns false if `_txc.mocks` is absent, malformed, or empty.
func (pu *Unit) shouldMockByPattern(op operation.Operation) bool {
	// EnvelopeView, not Input: `_txc.mocks` is chassis control state
	// and must keep working when a SELECT projected the wire view.
	raw := gjson.Get(op.EnvelopeView(), "_txc.mocks")
	if !raw.Exists() {
		return false
	}
	var patterns []string
	if raw.IsArray() {
		raw.ForEach(func(_, v gjson.Result) bool {
			if s := v.String(); s != "" {
				patterns = append(patterns, s)
			}
			return true
		})
	} else if raw.Type == gjson.String {
		if s := raw.String(); s != "" {
			patterns = []string{s}
		}
	}
	if len(patterns) == 0 {
		return false
	}
	pm, err := filematch.NewPatternMatcher(patterns)
	if err != nil {
		pu.Logger.Warn("_txc.mocks pattern parse failed", zap.Error(err))
		return false
	}
	id := fmt.Sprintf("%s/%d/%s", op.Stack, op.Scope, op.Name)
	ok, _ := pm.Matches(id)
	return ok
}

// injectRuntimeIdentity stamps the firing rule's identity onto the
// envelope bytes that are about to be handed to a handler.
//
//	_txc.op   = "<stack>/<name>"   (e.g. "hello-world/canary/hello")
//	_txc.step = <scope>            (integer)
//
// Shape mirrors OLD's runtime operation name ($Env-$Service-$Slot-$OpName)
// minus step (its own field) and minus environment (not strongly modeled
// in v2). Slot is already baked into stack via the prefix-fallback
// overlay, so slot-canary rules naturally produce "stack/canary/name".
// Already-present values are overwritten — the rule firing now is
// authoritative; stale identity from a prior stage must not leak.
func injectRuntimeIdentity(body, stack, name string, scope int) string {
	if body == "" {
		body = "{}"
	}
	body, _ = sjson.Set(body, "_txc.op", stack+"/"+name)
	body, _ = sjson.Set(body, "_txc.step", scope)
	return body
}

// Exec Execute an operation at this step
// Exec dispatches an operation to its transport and returns the produced
// payload plus the transport string the dispatch switch actually took
// ("txco", "https", "ai", "mock", …). Callers derive the trust decision via
// transportAuthorControlled(transport) and MUST sanitizeAuthorOutput the
// output before merging it into the envelope when that reports true, so an
// untrusted producer (remote HTTP, sandboxed compute, an MCP tool, or a
// rule-author mock) cannot forge reserved `_txc.*` control fields (tenant,
// computed auth, budget, …). Callers that STORE the output (continuation
// terminals) persist the transport with it so the later resume merge can
// make the same decision.
func (pu *Unit) Exec(ctx context.Context, op operation.Operation) (event.Payload, string, error) {
	r := pu.dispatch(ctx, op)
	pu.recordStep(ctx, op, r, trace.StepInfo{})
	return r.payload, r.transport, r.err
}

// execResult is what one dispatch of an op produced, before its trace
// step is recorded. input is the envelope exactly as the handler saw it
// (after the runtime-identity stamp) so the step records the same bytes.
type execResult struct {
	payload    event.Payload
	transport  string
	err        error
	input      string
	startedAt  time.Time
	finishedAt time.Time
	model      *trace.ModelFacts // set on a model call
}

// dispatch runs the op ONCE: fuel charge, OTel span, identity stamp,
// mock interception, the transport switch, op logging and metrics. It
// records no trace step — Exec pairs it with recordStep for the
// single-shot case; the repeat loop (repeat.go) calls it once per pass
// and records one step for the whole loop.
func (pu *Unit) dispatch(ctx context.Context, op operation.Operation) execResult {

	execStart := time.Now()

	// are we invoking an operation, or changing steps?
	opName := op.Resonator.Exec
	pu.Logger.Debug("Exec", zap.String("opname", opName))

	// Charge fuel for the dispatch. Skip noop rules (no EXEC clause —
	// they pay only the scope-enter floor), except one that writes
	// `@goto`: its jump is its dispatch, so it pays what `EXEC "goto://…"`
	// and the unschemed stage jump pay, and the three spellings of a jump
	// cost the same. Errors are intentionally
	// ignored at this site: ops fire in parallel goroutines whose error
	// returns are swallowed; the next Run entry catches the overshoot
	// and emits a structured exhaustion error there. (A repeating op
	// probes the ceiling between passes — fuelExceeded — so a loop
	// stops at the overshoot instead of running to MAX.)
	if opName != "" || writesGoto(op.Resonator) {
		_ = addFuel(ctx, fuelCostExec, op.Stack+"/"+strconv.Itoa(op.Scope))
	}

	ctx, span := pu.Mc.Tracer.Start(ctx, `exec-`+opName)
	defer span.End()

	// Pin the firing rule's stack for the handler (StackScope). ctx is this
	// dispatch's own, so parallel ops of different stacks never share it.
	ctx = WithStack(ctx, op.Stack)

	// Stamp the firing op's identity on the envelope before any handler
	// sees it. One site for every stamped transport, but which transports
	// are stamped is dispatchesToHandler's allowlist (txco://, http(s)://,
	// compute://): a transport added to the switch below is not stamped
	// until it is named there. See that function for what is left out.
	if dispatchesToHandler(opName) {
		op.Input = injectRuntimeIdentity(op.Input, op.Stack, op.Name, op.Scope)
	}

	var payload event.Payload
	var err error = nil
	var transport string
	var model *trace.ModelFacts

	// Caller-driven mock interception. If the inbound envelope set
	// `_txc.mocks` to a list of glob patterns and this op's canonical
	// id (`<stack>/<scope>/<name>`) matches one, short-circuit to the
	// stored mock_res. Empty mock_res → fall through to real exec;
	// the caller said "mock these" but the rule author didn't supply
	// a fixture, so running real beats silently returning {}.
	mockByPattern := pu.shouldMockByPattern(op) && len(op.MockRes) > 0

	switch {
	case mockByPattern:
		payload = pu.MakeMockResponse(op, "_txc.mocks-pattern-match")
		transport = "mock"
	case opName == "":
		// Rule with no EXEC clause — same shape as `EXEC "txco://noop"`.
		// Returns `{}` so EMIT (if any) has something to overlay onto
		// and the merge sees this op like any other. Symmetric with the
		// explicit noop case: trace step still recorded, _txc.mocks
		// still considered above.
		payload = event.Payload{Raw: `{}`, Type: event.JSON}
		transport = "noop"
	// Scheme-prefixed forms first so a URL ending in /<digits> (e.g.
	// "http://example.com/op/100") isn't mis-classified as a stage jump.
	case strings.HasPrefix(opName, "txco://mock"):
		// Rule-author-driven mock interception. Loud failure on missing
		// mock_res so the author notices: they explicitly opted in.
		if len(op.MockRes) == 0 {
			err = fmt.Errorf("txco://mock used but no mock_res defined for %s/%d/%s",
				op.Stack, op.Scope, op.Name)
			payload = event.Payload{Raw: `{}`, Type: event.JSON}
		} else {
			payload = pu.MakeMockResponse(op, "txco://mock")
		}
		transport = "mock"
	case strings.HasPrefix(opName, "txco://"):
		payload, err = pu.ExecCore(ctx, op)
		transport = "txco"
	case strings.HasPrefix(opName, "http://"):
		payload, err = pu.ExecHTTP(ctx, op)
		transport = "http"
	case strings.HasPrefix(opName, "https://"):
		payload, err = pu.ExecHTTP(ctx, op)
		transport = "https"
	case strings.HasPrefix(opName, "compute://"):
		// Sandboxed local compute. `op://name` is resolved at apply time to
		// `compute://<alg>/<digest>`; here we load the content-addressed
		// artifact and run it on its engine. Output flows the identical
		// post-EXEC path (EMIT overlay, merge, _txc.goto/halt) as the other
		// transports — see the shared tail below + advanceAfterScope.
		payload, err = pu.ExecCompute(ctx, op)
		transport = "compute"
	case strings.HasPrefix(opName, "mcp+http://"),
		strings.HasPrefix(opName, "mcp+https://"):
		// MCP-over-HTTP: framed JSON-RPC `tools/call`. URL fragment
		// carries the tool name; the per-op session lifecycle
		// (initialize → notifications/initialized → tools/call) is
		// performed every call in v0 (correct, not optimized).
		payload, err = pu.ExecMCPHTTP(ctx, op)
		transport = "mcp+http"
	case strings.HasPrefix(opName, "ai://"):
		// ai:// is a chassis-owned namespace for AI integrations:
		// chat, embed, transcribe, image. v1 dispatches "chat" via a
		// pluggable backend registry (OpenRouter ships; OpenAI-direct,
		// Anthropic-direct, local-vllm are follow-up PRs). The chassis
		// owns secret materialization (per-tenant store → env fallback),
		// leak prevention, fuel accounting, and tracing — raw HTTP
		// wouldn't enforce any of that. See chassis/chat and chassis/
		// processor/aichat.go.
		aictx, note := withModelNote(ctx)
		payload, err = pu.ExecAI(aictx, op)
		transport = "ai"
		model = note.facts(op.Resonator.Exec, payload)
	case strings.HasPrefix(opName, "workspace://"):
		// An owned, stateful execution environment (a directory on this
		// host in dev; a fleet machine in production) addressed by name;
		// the verb after the last "/" says what to do in it. Exit codes
		// are data: the result merges under `WITH into` and transport
		// failures merge as `workspace.error`, so the op is dropped only
		// on authoring errors. See chassis/workspace and processor/
		// workspace.go.
		payload, err = pu.ExecWorkspace(ctx, op)
		transport = "workspace"
	case strings.HasPrefix(opName, "cap://"):
		// A capability of this node's PARENT chassis, called with the run
		// grant the request arrived with (processor/cap.go). The parent
		// decides and runs it; the answer merges under `WITH into`, and
		// every failure is data at `cap.error`. The output is the parent's,
		// not a rule's: it is sanitized like any remote transport's.
		payload, err = pu.ExecCap(ctx, op)
		transport = "cap"
	case strings.HasPrefix(opName, outlet.SchemePrefix):
		// A declared external service (OUTLETS/<name>.yaml) reached
		// through a chassis-owned pool: the op writes its statement and
		// binds values through args; the chassis holds the DSN, bounds
		// rows, bytes and time, and reports every failure as data under
		// `WITH into`. See chassis/outlet and processor/outlet.go.
		payload, err = pu.ExecOutlet(ctx, op)
		transport = "outlet"
	case strings.HasPrefix(opName, opname.CallScheme):
		// `EXEC "call://<stack>[/<scope>]"` runs another stack in process,
		// inside this request, and answers one result object under `WITH
		// into` (processor/call.go). Every failure is data in that object;
		// only a malformed target is an authoring error that drops the op.
		// Before `StagePartsRE`: "call://x/100" is a call, not a jump to a
		// stack named "call://x".
		payload, err = pu.ExecCall(ctx, op)
		transport = "call"
	case strings.HasPrefix(opName, opname.GotoScheme):
		// `EXEC "goto://<stack>/<scope>"` or `"goto://<scope>"` is the
		// stage jump written as a scheme. It is `EMIT @goto` exactly: it
		// writes the same `_txc.goto`, a bare scope is in the current
		// stack, and the run's stack identity (`_txc.stack`) does not
		// move. The parser refuses a bad target at apply time; this is the
		// same check at dispatch.
		if target, gerr := opname.GotoTarget(opName); gerr != nil {
			err = gerr
			payload = pu.MakeMockResponse(op, "bad-goto-target")
			transport = "unsupported"
		} else {
			payload = stageJumpPayload(target)
			transport = "goto"
		}
	case StagePartsRE.MatchString(opName):
		// Unschemed `EXEC "<stack>/<scope>"` is a stage jump. We
		// synthesize a JSON response that sets `_txc.goto` so the
		// post-stage merge picks up the jump via the same machinery
		// that handles `_txc.goto` from any other op response. This
		// is the canonical "boot → service" pattern: a boot stack
		// fires once, EXECs into the service's stack, and the chassis
		// continues there.
		payload = stageJumpPayload(opName)
		transport = "goto"
	default:
		// gRPC was removed in this revision. Any non-recognized scheme is a
		// rule authoring error — fail loudly so it's spotted at first match
		// rather than silently dispatched somewhere.
		err = errors.New(`unsupported EXEC value; use "txco://...", "http(s)://...", "mcp+http(s)://host/path#tool", "workspace://<name>/<verb>", "outlet://<name>/<op>", "cap://<name>", "call://<stack>", or a stage like "goto://stack/scope" or "stack/scope"`)
		payload = pu.MakeMockResponse(op, "unsupported-scheme")
		transport = "unsupported"
	}

	execTime := int64(time.Since(execStart) / time.Millisecond)
	span.SetAttributes(attribute.String("transport", transport))

	rid, ok := ctx.Value(config.CtxKeyRid).(string)
	if (!ok) || (rid == "") {
		rid = "unset" // TODO: an error?
	}

	// see if we should log this, and if so how
	if pu.Conf.LogOps != "" {
		go func() {
			err := logging.WriteOps(pu.Logger, &pu.Conf, rid, opName, op, payload, execTime)
			if err != nil {
				// TODO: error handling
				pu.Logger.Error("WriteOps error", zap.String("err", err.Error()))
			}
		}()
	}

	// record exec time if we need to
	if len(pu.Conf.OpMetricsRegex) > 0 {
		opRE := regexp.MustCompile(pu.Conf.OpMetricsRegex)
		if opRE.MatchString(opName) {
			pu.Mc.RecordOp(ctx, opName, execTime)
		}
	}

	if err != nil {
		pu.Logger.Debug("Exec error", zap.String("err", err.Error()))
	}

	return execResult{
		payload:    payload,
		transport:  transport,
		err:        err,
		input:      op.Input,
		startedAt:  execStart,
		finishedAt: time.Now(),
		model:      model,
	}
}

// recordStep writes the trace step for a dispatch. Same chokepoint as
// the _txc.op/_txc.step injection (per feedback_http_local_symmetry):
// HTTP, txco://, stage-jump, and unsupported branches all produce
// identical trace shape. NoopTracer makes this a no-op when tracing is
// disabled.
//
// info carries the caller's overrides — the repeat loop passes the
// accumulated Output, its own span of time, Passes and StopReason —
// and every field left zero is filled from op and r exactly as the
// single-shot path always has.
func (pu *Unit) recordStep(ctx context.Context, op operation.Operation, r execResult, info trace.StepInfo) {
	opName := op.Resonator.Exec
	info.Tenant = tenantScope(ctx)
	info.Stack = op.Stack
	info.Scope = op.Scope
	info.Name = op.Name
	info.Operation = opName
	info.Transport = r.transport
	info.Txcl = op.Txcl
	info.Input = []byte(r.input)
	info.Model = r.model
	info.StackVersion = pu.tracedStackVersion(ctx, op.Stack)
	if info.StartedAt.IsZero() {
		info.StartedAt = r.startedAt
	}
	if info.FinishedAt.IsZero() {
		info.FinishedAt = r.finishedAt
	}
	if info.Status == "" {
		info.Status = "ok"
		if r.err != nil {
			info.Status = "error"
			info.Error = r.err.Error()
		}
	}
	if info.Output == nil {
		// Trace the op's output AS THE OP PRODUCED IT — i.e. with any EMIT
		// overlay applied. The caller (Run / the deferred paths) applies the
		// same OverlayResponse to op.Output before the per-scope merge; we
		// mirror it here so the step shows the op's actual contribution. An
		// EMIT-only op returns `{}` from exec, so without this the step's
		// output would be empty and hide the emitted fields. Trace-only: the
		// returned `payload` is unchanged — the caller still owns the overlay
		// that feeds the merge.
		tracedOutput := r.payload.Raw
		if r.err == nil && op.Resonator != nil && op.Resonator.Emit != nil {
			base := r.payload.Raw
			if r.payload.Type == event.Null || base == "" {
				base = "{}"
			}
			// The envelope view the dispatch saw: the pre-projection
			// envelope when SELECT projected, else the stamped input.
			env := op.FullInput
			if env == "" {
				env = r.input
			}
			if ov, oerr := pu.OverlayResponseFor(ctx, env, base, op.Resonator.Emit.Overrides); oerr == nil {
				tracedOutput = ov
			}
		}
		info.Output = []byte(tracedOutput)
	}
	noteTraceSecrets(ctx, op, info.Output)
	trace.FromContext(ctx).Step(info)
}

// finishOutput is the post-exec tail shared by the single-shot dispatch
// and the repeat loop. It turns a successful dispatch's payload into the
// op's contribution to the merge, on op.Output: chassis-wide op-debug
// strip, author-output sanitize, Null → `{}`, then the EMIT overlay.
func (pu *Unit) finishOutput(ctx context.Context, op *operation.Operation, output event.Payload, transport string) {
	// Chassis-wide op-debug strip. Any handler that stamps
	// `_txc_op_debug` on its response gets the field captured by the
	// pre-strip step-output trace (recordStep fires BEFORE this line).
	// We then strip the field from `output.Raw` so it never reaches
	// the envelope merge — rules cannot read debug content and cannot
	// accidentally come to depend on it. No separate timeline event
	// needed: debug content lives in the per-step `out.json` trace
	// file, grep-friendly across step files. Same shape as `_txc.goto`
	// / `_txc.halt` extraction in advanceAfterScope: handler-stamped
	// fields the chassis owns and consumes before propagation.
	if stripped, present := extractOpDebug(output.Raw); present {
		output.Raw = stripped
	}

	if output.Type == event.JSON {
		raw := output.Raw
		if transportAuthorControlled(transport) {
			// Untrusted producer (remote HTTP, compute, MCP,
			// or a rule-author mock): strip reserved _txc.*
			// control fields before EMIT + merge so it cannot
			// forge tenant/computed-auth/budget. Trusted core/
			// ai output (e.g. _txc.computed.*, _txc.chat.*)
			// passes through untouched. The workspace transport
			// keeps its chassis-authored `_txc.workspace.*` stamp.
			raw = sanitizeAuthorOutputFor(transport, raw)
		}
		op.Output = raw
	}
	if output.Type == event.Null {
		op.Output = `{}`
	}

	// EMIT overlays values onto THIS op's response before it reaches
	// the per-scope merge. Overwrite semantics (not the set-if-absent
	// behavior of SET POST on the merged response). Lets a rule
	// contribute literal fields without needing a real handler — pair
	// with EXEC for "enrich the response", or write EMIT alone for a
	// synthetic emitter (no EXEC needed; dispatch synthesized "{}").
	if op.Resonator.Emit != nil {
		out, oerr := pu.OverlayResponseFor(ctx, op.EnvelopeView(), op.Output, op.Resonator.Emit.Overrides)
		if oerr != nil {
			pu.Logger.Debug("emit overlay", zap.String("err", oerr.Error()))
			op.Output = string(failPayload(oerr.Error()))
		} else {
			op.Output = out
		}
	}
	// Again here, after recordStep's: this overlay is evaluated apart from the
	// one the step shows, so `EMIT ._sess.sid = &uuid()` has its real value
	// only now, and that is the one the rest of the request carries.
	noteTraceSecrets(ctx, *op, []byte(op.Output))
}

// resolveWith materializes a rule's WITH clause into the op's Meta
// document against env. Built via sjson.Set so dotted keys
// (`secrets.headers.authorization.secret`) explode into nested objects,
// matching what gjson reads on the consumer side. A plain json.Marshal
// would produce a flat map with literal-dot keys — breaking gjson path
// navigation and the secrets walker (see chassis/secrets/refs.go and
// internal docs/todo-secret-store.md §4). Flat keys (`timeout = 1000`)
// round-trip byte-for-byte; only dotted keys differ in shape.
//
// The first key that fails to resolve fails the clause: the error names
// it and Meta comes back as "{}". Called once per op by ResonatingOps
// and once per pass by the repeat loop (against the accumulated view).
func (pu *Unit) resolveWith(res *resonator.Resonator, env runtime.Env) (string, error) {
	meta := "{}"
	unwrappedWith := make(map[string]interface{}, len(res.With))
	for k, v := range res.With {
		resolved, rerr := runtime.Resolve(v, env)
		if rerr != nil {
			return meta, fmt.Errorf("WITH %s: %w", k, rerr)
		}
		unwrappedWith[k] = resolved
	}
	for k, v := range unwrappedWith {
		var serr error
		meta, serr = txcguard.BoundedSet(meta, k, v)
		if errors.Is(serr, txcguard.ErrArrayPad) {
			// A WITH key is a path too (`WITH a.2000000 = 1`). Fail the
			// clause like an unresolvable value, rather than fall back to
			// the flat marshal below and run the op with mangled params.
			return "{}", fmt.Errorf("WITH %s: %w", k, serr)
		}
		if serr != nil {
			// Fall back to flat marshal for this op so
			// existing semantics aren't worse than before.
			if withData, jerr := json.Marshal(unwrappedWith); jerr == nil {
				meta = string(withData)
			}
			break
		}
	}
	return meta, nil
}

// computeLogWriter routes a sandboxed compute's diagnostic output (console.*,
// written to the guest's stderr) to the chassis logger, tagged with the op id.
type computeLogWriter struct {
	logger *zap.Logger
	id     string
}

func (w computeLogWriter) Write(p []byte) (int, error) {
	if w.logger != nil {
		w.logger.Info("compute log", zap.String("op", w.id),
			zap.String("msg", strings.TrimRight(string(p), "\n")))
	}
	return len(p), nil
}

// ExecCompute runs a `compute://<alg>/<digest>` op: it resolves the
// content-addressed artifact and invokes it on its engine, returning the
// output as a JSON payload. The output is handed back to Exec's shared tail,
// so it flows the identical post-EXEC processing (EMIT overlay, per-scope
// merge, _txc.goto/halt) as http:// and txco:// — the compute transport is
// not a special case downstream.
func (pu *Unit) ExecCompute(ctx context.Context, op operation.Operation) (event.Payload, error) {
	ref, ok := compute.ParseRef(op.Resonator.Exec)
	if !ok {
		return event.Payload{Raw: `{}`, Type: event.JSON},
			fmt.Errorf("malformed compute ref %q; want compute://<alg>/<digest>", op.Resonator.Exec)
	}
	if pu.Computes == nil {
		return event.Payload{Raw: `{}`, Type: event.JSON},
			errors.New("compute:// op fired but no compute runtime configured")
	}
	// Seed the guest's wall clock with the real time at the moment this op
	// runs, so Date.now() reflects "now". (The request-ingress time is still
	// available to the compute as the envelope's _ts.)
	rctx := compute.WithNow(ctx, time.Now())
	opID := fmt.Sprintf("%s/%d/%s", op.Stack, op.Scope, op.Name)
	// Route the guest's console.* output to the chassis logger so it's visible.
	if pu.Logger != nil {
		rctx = compute.WithLogWriter(rctx, computeLogWriter{logger: pu.Logger, id: opID})
	}
	// Capture per-invocation runtime metrics (wall/memory/status) so they can
	// ride the usage event emitted after Run returns. (No separate "compute
	// metrics" log line / trace event — the usage line below carries the same
	// data plus tenant + bytes, so a second sink would just be duplication.)
	var cm compute.Metrics
	rctx = compute.WithMetricsSink(rctx, func(m compute.Metrics) { cm = m })

	rid, _ := ctx.Value(config.CtxKeyRid).(string)
	out, err := pu.Computes.Run(rctx, ref, computeStdin(op, opID, rid))

	// Usage event (src="compute"), mirroring the per-request usage line so
	// compute cost shows up in the same stream — keyed by tenant + the
	// compute's stack/scope/name.
	if pu.Usage != nil {
		ustatus := "ok"
		if err != nil {
			ustatus = "error"
		}
		pu.Usage.WriteEvent(usage.UsageEvent{
			RID:        rid,
			Tenant:     tenantScope(ctx),
			Src:        "compute",
			Stack:      opID,
			DurationMS: cm.WallMS,
			Status:     ustatus,
			BytesIn:    len(op.Input),
			BytesOut:   len(out),
			MemBytes:   int(cm.MemoryBytes),
			Allowance:  AllowanceScope(ctx),
		})
	}
	// Fuel charge for compute wall-clock, on top of the flat 25-fuel EXEC
	// dispatch in Exec. A 1 ms classifier registers as ~10 fuel; a slow
	// LLM-wrapping op pays proportionally. Charged regardless of err so
	// a long-running failed compute still bills its CPU. Err ignored —
	// same pattern as the other in-Run charges; next Run-entry catches
	// overshoot.
	if cm.WallMS > 0 {
		_ = addFuel(ctx, computeFuel(pu.Conf, cm.WallMS), opID)
	}
	if err != nil {
		return event.Payload{Raw: `{}`, Type: event.JSON}, err
	}
	raw := string(out)
	if raw == "" {
		raw = "{}"
	}
	return event.Payload{Raw: raw, Type: event.JSON}, nil
}

// computeStdin builds the ABI-v2 stdin envelope a compute reads:
//
//	{ "input": <op input>, "meta": {…}, "env": <op config>, "secrets": {NAME: cleartext} }
//
// stdout stays the bare output envelope so downstream merge/EMIT/goto are
// transport-agnostic. meta is the trace identity; env is the op's non-secret
// config — the WITH-clause channel (op.Meta), the one per-op config already
// plumbed to runtime, so @txco/op's ctx.env reads the same value an http://
// worker would receive in its meta. secrets carries the per-op materialized
// secrets by name — the same SecretBag an http:// op splices into its request,
// here handed to the in-process compute as ctx.secrets.<NAME>. (Reading the bag
// via Get is the deliberate, documented extraction path — the bag's panic-on-
// marshal guard stops cleartext reaching any envelope/trace/log/continuation,
// not this transient sandbox stdin.)
func computeStdin(op operation.Operation, opID, rid string) []byte {
	var input any = map[string]any{}
	if s := strings.TrimSpace(op.Input); s != "" {
		if json.Unmarshal([]byte(s), &input) != nil {
			input = op.Input // not JSON → pass the raw string through
		}
	}
	var env any = map[string]any{}
	if s := strings.TrimSpace(op.Meta); s != "" {
		_ = json.Unmarshal([]byte(s), &env) // best-effort; leave {} on failure
	}
	secretsMap := map[string]string{}
	for _, name := range op.Secrets.Names() {
		if v, ok := op.Secrets.Get(name); ok {
			secretsMap[name] = string(v)
		}
	}
	b, _ := json.Marshal(map[string]any{
		"input": input,
		"meta": map[string]any{
			"rid": rid, "op": opID, "stack": op.Stack, "scope": op.Scope, "name": op.Name,
		},
		"env":     env,
		"secrets": secretsMap,
	})
	return b
}

// NodeForOp Given an operation description, find matching node.
//
// Now that gRPC is removed and HTTP rules dispatch directly to op.Resonator.Exec,
// this is only consulted for txco:// (local) operations that route by the fixed
// registry. Kept around because the ExecCore path may still want logical-name
// resolution in the future; today it's effectively a passthrough.
func (pu *Unit) NodeForOp(ctx context.Context, op operation.Operation) (*registry.Node, error) {
	_, span := pu.Mc.Tracer.Start(ctx, `nodeforop`)
	defer span.End()

	return pu.Reg.NodeByFixed(op)
}

// stageJumpPayload is the response a stage jump synthesizes: `_txc.goto` set
// to target, which the post-stage merge takes like any other op's goto. The
// target is written as a JSON value, never spliced into JSON text: the goto
// transport is trusted, so its output merges raw, and a quote in a target
// must not be able to add fields beside `goto`.
func stageJumpPayload(target string) event.Payload {
	raw, _ := sjson.Set(`{}`, "_txc.goto", target)
	return event.Payload{Raw: raw, Type: event.JSON}
}

// writesGoto reports whether a rule writes the stage jump itself: an EMIT, or
// a SET after the SELECT, naming `@goto`. A SET before it does not count: it
// decorates the op's input, and a rule with no EXEC answers `{}`, so it never
// jumps. It reads the rule, not the run: a rule that writes `@goto` pays for
// the jump whether or not the value it computes this time is empty, the way
// an EXEC pays whatever it answers.
func writesGoto(r *resonator.Resonator) bool {
	if r == nil {
		return false
	}
	for _, set := range []*resonator.Set{r.SetPost, r.Emit} {
		if set == nil {
			continue
		}
		for _, ov := range set.Overrides {
			if txcguard.IsGotoPath(ov.Path) {
				return true
			}
		}
	}
	return false
}

// resolveGoto turns the raw `_txc.goto` value into a fully-qualified stage.
// A value containing a slash (e.g. "boot/foo/3") is treated as already
// fully-qualified. A bare number (e.g. "3") is interpreted as a scope
// within the current stack. An empty value or an unparseable current stage
// returns "".
func (pu *Unit) resolveGoto(currentStage, raw string) string {
	if raw == "" {
		return ""
	}
	if StagePartsRE.MatchString(raw) {
		return raw
	}
	stack, _, err := pu.StageParse(currentStage)
	if err != nil {
		pu.Logger.Warn("goto resolve: bad current stage", zap.String("err", err.Error()))
		return ""
	}
	return stack + "/" + raw
}

// nextStageFor returns the stage to run next: the explicit goto if one was
// supplied, otherwise the current scope advanced by one.
func (pu *Unit) nextStageFor(currentStage, gotoStage string) string {
	if gotoStage != "" {
		pu.Logger.Debug("going to", zap.String("gotostage", gotoStage))
		return gotoStage
	}
	stack, scope, err := pu.StageParse(currentStage)
	if err != nil {
		pu.Logger.Warn("stage parse err", zap.String("err", err.Error()))
		return ""
	}
	nextStage := stack + "/" + strconv.Itoa(scope+1)
	pu.Logger.Debug("NEXT", zap.String("stage", nextStage))
	return nextStage
}

func (pu *Unit) StageParse(stage string) (stack string, scope int, err error) {

	if StagePartsRE.MatchString(stage) {
		matches := StagePartsRE.FindStringSubmatch(stage)

		if len(matches) > 0 {
			stack = matches[1]
			scope, err = strconv.Atoi(matches[2])
		} else {
			err = errors.New("invalid stage")
		}
	} else {
		err = errors.New("invalid stage, doesn't match: " + stage)
	}

	if err != nil {
		pu.Logger.Debug("StageParse error", zap.String("err", err.Error()))
	}

	return stack, scope, err
}

// ResonatingOps returns the subset of ops whose WHEN clause matches the input.
// If any matching op has Priority > 0, only the highest-priority op is returned;
// otherwise all matching ops are returned (parallel execution at this stage).
//
// Clause evaluation order on a single rule: WHEN match, PRIORITY filter,
// PRE-SET (set-if-absent input decoration), WITH (resolved against the FULL
// pre-projection input — chassis directives may reference anything), then
// SELECT (copy + input projection), then dispatch. POST-SET is NOT applied
// here — it overlays the merged envelope after the scope completes
// (advanceAfterScope). WITH carries per-call metadata; PRIORITY picks the
// highest-priority rule set; EXEC is the dispatch target.
func (pu *Unit) ResonatingOps(input string, ops []operation.Operation, hashSeed string) ([]operation.Operation, error) {

	highestPriority := int64(0)

	// short circuit, no ops
	if len(ops) == 0 {
		return ops, nil
	}

	// iterate through ops, convert txcl to resonator, evaluate resonator for input
	var i = 0

	for _, op := range ops {
		// get resonator for op.Txcl
		if op.Resonator == nil {
			res, errs := txcl.Resonator(op.Txcl)
			if res == nil || errs != nil {
				if errs != nil {
					pu.Logger.Debug("res error", zap.String("err", errs.Error()))
				}
				return ops, errs
			}
			op.Resonator = res
		}

		if op.Resonator.WhenMatches(input) {
			op.Input = input
			ops[i] = op
			i++

			if op.Resonator.Priority > highestPriority {
				highestPriority = op.Resonator.Priority
			}
		}
	}

	if i != 0 && len(ops) != 0 {
		// resize to be matches only
		ops = ops[:i]
	} else {
		return nil, nil
	}

	if highestPriority != 0 {
		// choose resonator with the highest priority
		// if any operation in the stage has a priority, then we return only one op
		// otherwise we return all
		i = 0
		for _, op := range ops {
			if op.Resonator.Priority == highestPriority {
				ops[i] = op
				i++
			}
		}
		if i != 0 && len(ops) != 0 {
			ops = ops[:i]
		}

		// if we have more than one match and are using priority, use hashSeed(RID?) to pick
		if len(ops) > 1 && len(hashSeed) != 0 {
			h := fnv.New32a()
			h.Write([]byte(hashSeed)) // nolint: errcheck
			shuffle := h.Sum32()

			ops[0] = ops[shuffle%uint32(len(ops))]
		}
		// Exactly one op survives a positive-priority scope (the
		// hashSeed pick above, or the first highest-priority match).
		// Was `ops[:0]` — a typo that silently dropped EVERY op in
		// any scope carrying a PRIORITY > 0 rule.
		ops = ops[:1]
	}

	// decorate matching ops
	for j, op := range ops {
		// The scope's input, before PRE-SET: what its outputs merge into.
		scopeIn := op.Input

		// PRE-SET
		// debug, _ := json.MarshalIndent(best, "", " ")

		// fmt.Printf("resonator %s\n\n", debug)

		if op.Resonator.SetPre != nil {
			out, derr := pu.DecorateInput(op.Input, op.Resonator.SetPre.Overrides)
			if derr != nil {
				// SET PRE resolution failed for this op. Strict-by-default:
				// the op's Input becomes a failure payload so its EXEC sees
				// the error (and most ops will short-circuit to noop on a
				// payload they can't interpret). PR 2 can't trigger this
				// path; PR 3 onward may prefer to also short-circuit the
				// EXEC dispatch here.
				pu.Logger.Debug("decorate pre", zap.String("op", op.Name), zap.String("err", derr.Error()))
				op.Input = string(failPayload(derr.Error()))
			} else {
				op.Input = out
			}
		}

		if op.Resonator.With != nil {
			// Resolve every WITH value against the current op.Input
			// envelope into the Meta document (see resolveWith for the
			// sjson shaping). A resolution failure is strict-by-default,
			// matching SET PRE above and SET POST / EMIT elsewhere: the
			// op's Input becomes a failure payload so the failure is
			// visible. Previously this dropped the whole clause and
			// dispatched with Meta "{}" — the op ran with NO directives
			// at all: default timeout, no `mode`, no `redact`, and no
			// `secrets.*`, so a rule whose credential rode a WITH ref
			// would send an UNAUTHENTICATED request upstream and look
			// like it merely got a bad response. Only a FunctionCall
			// can fail: a missing path resolves to nil without error
			// (runtime.Resolve, PathRef case), so this fires on the
			// documented strict-function contract — `&json` on a
			// malformed body, `&substr` past the end — which
			// docs/advanced/txcl/txcl.md says halts the resonator.
			meta, werr := pu.resolveWith(op.Resonator, runtime.JSONEnv(op.Input))
			if werr != nil {
				pu.Logger.Debug("with resolve",
					zap.String("op", op.Name),
					zap.Error(werr))
				op.Input = string(failPayload(werr.Error()))
			}
			op.Meta = meta
		}

		// SELECT (input projection with optional DEFAULT).
		// For each `<src> [AS <dst>] [DEFAULT <lit>]` assignment:
		//   1. Read From off the full envelope view (op.Input). When
		//      the source path is missing or resolves to "",
		//      substitute Default if one was supplied. (No DEFAULT →
		//      the destination is written as "" — a selected key has
		//      a stable at-least-empty presence on the wire.)
		//   2. Copy: write the value into op.Input (so chained
		//      assignments can read earlier destinations) AND into a
		//      fresh `projected` doc built from "{}".
		//   3. Post-overlay: synthesize an EMIT entry so the writes
		//      persist into the merged scope response even when the
		//      rule has no EXEC (or noop'd it). User-authored EMIT
		//      entries layer ON TOP of SELECT's synthetic ones so an
		//      explicit EMIT can override a SELECT'd path. None for a
		//      value the scope's input already holds at that path
		//      (`SELECT .x AS .x`): the merge appends arrays, so
		//      writing it back doubled every list in it, and the copy
		//      overwrote the op's own answer under the same key.
		//   4. Project: swap op.Input for `projected` (plus `_ts`
		//      carried forward — it is stamped only at inlets), and
		//      stash the full view on op.FullInput for
		//      chassis-internal readers (op.EnvelopeView()). The
		//      dispatched input is therefore ONLY the assigned
		//      destinations plus envelope identity; the runtime
		//      `_txc.op`/`_txc.step` stamp composes later in Exec.
		// `SELECT *` (Star, zero assignments) skips the whole block:
		// explicit everything, projection no-op, byte-identical
		// dispatch.
		if op.Resonator.Select != nil && len(op.Resonator.Select.Assignments) > 0 {
			synthetic := make([]resonator.BranchValue, 0, len(op.Resonator.Select.Assignments))
			projected := "{}"
			for _, asn := range op.Resonator.Select.Assignments {
				srcPath := normalizeSelectPath(asn.From)
				dstPath := normalizeSelectPath(asn.To)
				val := gjson.Get(op.Input, srcPath)
				useDefault := !val.Exists() ||
					(val.Type == gjson.String && val.String() == "")
				var (
					goVal  interface{}
					rawVal string
				)
				if useDefault && asn.HasDefault {
					resolved, rerr := runtime.Resolve(asn.Default, runtime.JSONEnv(op.Input))
					if rerr != nil {
						pu.Logger.Debug("select default resolve", zap.String("path", asn.To), zap.String("err", rerr.Error()))
						goVal = ""
					} else {
						goVal = resolved
					}
				} else if useDefault {
					goVal = ""
				} else {
					goVal = val.Value()
					rawVal = val.Raw
				}
				// Pre-overlay onto op.Input. SetRaw preserves the
				// source's JSON shape (objects/arrays) when we have
				// the raw bytes; fall back to the Go value for the
				// default-substitution case (which is always a
				// literal we can json-marshal cleanly).
				if rawVal != "" {
					if altered, err := txcguard.BoundedSetRaw(op.Input, dstPath, rawVal); err == nil {
						op.Input = altered
					}
					if altered, err := txcguard.BoundedSetRaw(projected, dstPath, rawVal); err == nil {
						projected = altered
					}
				} else {
					if altered, err := txcguard.BoundedSet(op.Input, dstPath, goVal); err == nil {
						op.Input = altered
					}
					if altered, err := txcguard.BoundedSet(projected, dstPath, goVal); err == nil {
						projected = altered
					}
				}
				if selectHolds(scopeIn, dstPath, rawVal, goVal) {
					continue
				}
				synthetic = append(synthetic, resonator.BranchValue{
					Path:  "." + dstPath,
					Value: ast.Literal{V: goVal},
				})
			}
			// Merge into Emit so the writes survive into the
			// post-EXEC overlay. User-authored EMIT (if any) goes
			// last → wins on conflict. The parsed rule is shared by
			// every request that runs it (opsindex: read-only by
			// contract), so the merge goes on THIS op's shallow copy
			// of it, never the rule: written there, the first
			// request's literals came last and won for every later
			// request, and the list grew on each one.
			merged := synthetic
			if op.Resonator.Emit != nil {
				merged = append(merged, op.Resonator.Emit.Overrides...)
			}
			own := *op.Resonator
			own.Emit = &resonator.Set{Overrides: merged}
			op.Resonator = &own
			// Carry `_ts` forward — inlets stamp it once; nothing
			// downstream re-creates it on the dispatched view.
			if ts := gjson.Get(op.Input, "_ts"); ts.Exists() {
				if altered, err := sjson.SetRaw(projected, "_ts", ts.Raw); err == nil {
					projected = altered
				}
			}
			op.FullInput = op.Input
			op.Input = projected
		}

		ops[j] = op
	}

	// TODO: check Execs to make sure all of same type/one Jump, etc.

	return ops, nil
}

// selectHolds reports whether env already holds, at path, exactly the
// value a SELECT assignment writes there (raw when read off the
// envelope, else the marshalled default or ""). A value that differs in
// any byte is written as before.
func selectHolds(env, path, raw string, val interface{}) bool {
	cur := gjson.Get(env, path)
	if !cur.Exists() {
		return false
	}
	if raw != "" {
		return cur.Raw == raw
	}
	b, err := json.Marshal(val)
	return err == nil && cur.Raw == string(b)
}

// DecorateInput overrides input with preset values, but only if
// the target path doesn't already exist (set-if-absent semantics —
// used by SET PRE / SET POST).
//
// Each override.Value flows through runtime.Resolve so future Value
// shapes (PathRef, FunctionCall) plumb through without touching
// this function. On a resolution error the call returns the
// partially-updated input plus the error; per the strict-by-default
// semantics in internal docs/todo-txcl-expressions.md §5, callers MUST treat
// the error as a rule-halt signal (silently dropping the SET would
// hide protocol errors).
func (pu *Unit) DecorateInput(input string, overrides []resonator.BranchValue) (string, error) {
	for _, override := range overrides {
		branch := strings.TrimPrefix(override.Path, ".")

		cur := gjson.Get(input, branch)
		if !cur.Exists() {
			val, err := runtime.Resolve(override.Value, runtime.JSONEnv(input))
			if err != nil {
				return input, fmt.Errorf("decorate %s: %w", override.Path, err)
			}
			// BoundedSet: an author path is also a size (a numeric key pads an
			// array out to its index). A refused or malformed path leaves the
			// input as it was — it used to blank it.
			altered, serr := txcguard.BoundedSet(input, branch, val)
			if serr != nil {
				pu.Logger.Debug("set: dropped write", zap.String("path", override.Path), zap.String("err", serr.Error()))
				continue
			}
			input = altered
		}
		// exists, no change
	}

	return input, nil
}

// OverlayResponse writes branch values onto a JSON document with
// overwrite semantics — the EMIT clause's runtime. Sibling to
// DecorateInput, which is set-if-absent.
//
// Two distinct documents flow through here:
//   - env: the envelope to RESOLVE PathRef / FunctionCall args against.
//     Typically op.Input — the envelope the op saw at dispatch, so
//     EMIT's PathRefs like `@web.req.body` read live envelope state.
//   - output: the WRITE accumulator. EMIT's resolved values are
//     sjson-set onto this; the merger picks it up after the op
//     returns. Empty/missing becomes "{}" so callers don't need to
//     special-case EMIT-only rules.
//
// Splitting env from output is load-bearing: if both were the same
// document (the EMIT accumulator), `EMIT @x = @env.field` couldn't
// see the envelope at all — `@env.field` would resolve against the
// initially-empty accumulator and come back nil. The two-arg form
// is a fix for that.
//
// Each override.Value flows through runtime.Resolve. Resolution
// errors halt and propagate up (strict-by-default); sjson write
// errors (path unwritable) keep the existing log-and-continue
// behavior because the path syntax is a programming bug rather
// than a value-computation failure.
//
// This exported form applies AUTHOR provenance (fail-closed): reserved
// `_txc.*` writes outside the author allowlist are dropped. Pipeline call
// sites use OverlayResponseFor, which derives the provenance from the run's
// pinned tenant so system-authored boot rules keep their route-proposal
// capability.
func (pu *Unit) OverlayResponse(env, output string, overrides []resonator.BranchValue) (string, error) {
	return pu.overlayResponse(env, output, overrides, false)
}

// OverlayResponseFor is OverlayResponse with the writer's provenance derived
// from ctx: a run pinned to the `_sys` tenant (the boot pipeline — see
// systemMayWriteTxc for why the pin is unforgeable) is SYSTEM-authored and
// may additionally EMIT `_txc.route.*`. Callers on detached paths must pass
// the tenant-preserving work ctx (detachedOpContext), not a bare Background
// ctx — getting it wrong fails closed (drops to author provenance).
func (pu *Unit) OverlayResponseFor(ctx context.Context, env, output string, overrides []resonator.BranchValue) (string, error) {
	return pu.overlayResponse(env, output, overrides,
		tenantScope(ctx) == tenants.SystemTenantSlug)
}

func (pu *Unit) overlayResponse(env, output string, overrides []resonator.BranchValue, systemAuthored bool) (string, error) {
	if output == "" {
		output = "{}"
	}
	// Compose the EMIT resolution context. EMIT runs after EXEC, before
	// the per-scope merge, and writes onto `output`. A rule's value
	// expressions need to see BOTH the freshly-produced EXEC output
	// (so `EMIT @reply = .text` projects the handler's reply — the
	// canonical "pair with EXEC for enrich the response" pattern from
	// the godoc above) AND the scope input envelope (so
	// `EMIT @copy = @web.req.body` still reaches the input).
	//
	// Precedence: output FIRST. The EXEC just produced this data; if a
	// path matches both, the fresh output is what the rule meant by
	// "now". Input is the fallback for scope-context fields the EXEC
	// didn't (or wouldn't) produce.
	envForResolve := runtime.MultiEnv{
		runtime.JSONEnv(output),
		runtime.JSONEnv(env),
	}
	for _, override := range overrides {
		branch := strings.TrimPrefix(override.Path, ".")
		val, rerr := runtime.Resolve(override.Value, envForResolve)
		if rerr != nil {
			return output, fmt.Errorf("overlay %s: %w", override.Path, rerr)
		}
		// _txc.ttl follows the IP-TTL idiom: a rule may LOWER its sub-budget
		// (handy for guarded sub-flows) but never raise it. This is the one
		// reserved control field an author may touch, and only downward.
		if branch == "_txc.ttl" {
			var requested int64
			switch v := val.(type) {
			case int64:
				requested = v
			case int:
				requested = int64(v)
			case float64:
				requested = int64(v)
			default:
				continue
			}
			clamped := clampTTL(env, requested)
			altered, err := sjson.Set(output, "_txc.ttl", clamped)
			if err == nil {
				output = altered
			}
			continue
		}
		// SYSTEM-authored rules (boot pipeline, `_sys` pin) may propose
		// routes — the operator-hook contract. See systemMayWriteTxc.
		if systemAuthored && systemMayWriteTxc(branch) {
			altered, err := txcguard.BoundedSet(output, branch, val)
			if err == nil {
				output = altered
			}
			continue
		}
		// Reserved control fields (tenant, src, rid, route.* [system-
		// authored excepted, above], cron.*, computed.*, chat.*, fuel_used,
		// _seen, …) are not author-writable.
		// `branch` is the post-@-expansion path (the lexer maps @tenant ->
		// _txc.tenant), so an aliased EMIT is caught here too. Silently
		// dropped — same posture as the previous fuel/_seen drop.
		if !authorMayWriteTxc(branch) {
			pu.Logger.Debug("emit overlay: dropped reserved control write",
				zap.String("path", branch))
			continue
		}
		altered, err := txcguard.BoundedSet(output, branch, val)
		if err != nil {
			pu.Logger.Debug("emit overlay", zap.String("path", override.Path), zap.String("err", err.Error()))
			continue
		}
		output = altered
	}
	return output, nil
}

// OpsForStage lookup operations for given stage. If no rows match the requested
// stack, the lookup falls back along stack-prefix boundaries: a request at
// `website/canary/100` that finds nothing tries `website/100`, then “. This
// implements the overlay model — a sparse `website/canary` tree inherits any
// scope it doesn't explicitly override from the parent stack. Wildcard stacks
// (containing `%`, the one SQL LIKE metacharacter a pattern may carry) skip
// the fallback walk; they already match across stacks at one level.
//
// The walk stops at a `_`-prefixed segment: `<stack>/_mail` is a CHANNEL, not
// a specialization, and must not inherit its parent's HTTP rules. See
// peelParent.
func (pu *Unit) OpsForStage(ctx context.Context, stage string) ([]operation.Operation, error) {
	ctx, span := pu.Mc.Tracer.Start(ctx, `opsforstage`)
	defer span.End()

	ops := make([]operation.Operation, 0)
	stack, scope, err := pu.StageParse(stage)
	if err != nil {
		pu.Logger.Debug("stack error", zap.String("err", err.Error()))
		return ops, err
	}

	pu.Logger.Debug("ops-for-stage", zap.String("stage", stage), zap.String("stack", stack), zap.Int("scope", scope))

	tenant := tenantScope(ctx)
	// `%` is the ONLY LIKE metacharacter a stack pattern may carry: `boot/%`
	// is the real ingress-miss fallthrough (config.IngressMissAction). `_` is
	// escaped to a literal by escapeLikeLiterals — opname permits it in every
	// stack-name segment, so treating it as a wildcard both matched foreign
	// stacks and pushed every `_mail`/`_cron`/`_llm` request off the ops index.
	wildcard := strings.Contains(stack, "%")

	// Hot path: resolve from the in-memory ops index — no SQL, no txcl
	// re-parse (see opsindex.go). Only for non-wildcard patterns on the
	// CURRENT snapshot; wildcard lookups, superseded-snapshot requests,
	// and continuation resumes (frozen opstack DBs) fall through to the
	// SQL loop below, which is byte-identical to the pre-index behavior.
	if !wildcard {
		if idx := pu.currentOpsIndex(pu.opstackDB(ctx)); idx != nil {
			return idx.opsForStage(ctx, pu, tenant, stack, scope)
		}
	}

	// A call frame's lookups never peel (call.go; design §2.2): the callee's
	// own stack, exactly, and when it has no scope left the call ends. The
	// root frame walks as it always has.
	peel := frameFrom(ctx).mayPeel()
	prefix := stack
	for {
		rows, err := pu.lookupOpsExact(ctx, prefix, scope, tenant)
		if err != nil {
			return ops, err
		}
		if len(rows) > 0 {
			if prefix != stack {
				pu.Logger.Debug("ops-for-stage fallback", zap.String("stack", stack), zap.String("matched", prefix), zap.Int("scope", scope))
			}
			if pu.Logger.Core().Enabled(zap.DebugLevel) {
				if opsJson, err := json.MarshalIndent(rows, "", "\t"); err == nil {
					pu.Logger.Debug("opsforstage result", zap.String("ops", string(opsJson)))
				}
			}
			return rows, nil
		}
		if wildcard || !peel {
			return ops, nil
		}
		next, ok := peelParent(prefix)
		if !ok {
			return ops, nil
		}
		prefix = next
	}
}

// tenantPredicate builds the SQL fragment + bind args that scope an
// `ops` query to a tenant. There is NO unfiltered path: a non-empty
// slug resolves to its tenant_id via the tenants table in the same
// opstack snapshot; an empty slug matches only the `tenant_id IS NULL`
// bucket (legacy/test rows that predate tenant attribution). In
// production every request is pinned to a real tenant or to the
// reserved `_sys` tenant on the ingress-miss path, so the IS NULL
// bucket is never hit by live traffic — it only keeps direct
// OpsForStage callers (tests) working. The same fragment is applied to
// the inner MIN(scope) subquery so the scope floor is computed
// within-tenant, not from some other tenant's rows.
func tenantPredicate(tenant string) (string, []any) {
	if tenant == "" {
		return " AND tenant_id IS NULL", nil
	}
	return " AND tenant_id = (SELECT tenant_id FROM tenants WHERE slug = ?)", []any{tenant}
}

// lookupOpsExact runs the underlying SQL against a single stack pattern. The
// scope arg is the requested floor; the inner SELECT picks the minimum scope
// at-or-above it (so authors don't have to fill every scope number).
//
// tenant is the pinned request tenant slug; the lookup is always
// tenant-scoped via tenantPredicate — this is the cross-tenant
// isolation boundary, so a stage jump by bare stack name can only ever
// land in the requesting tenant's stacks.
func (pu *Unit) lookupOpsExact(ctx context.Context, stack string, scope int, tenant string) ([]operation.Operation, error) {
	ops := make([]operation.Operation, 0)

	tenantPred, tenantArgs := tenantPredicate(tenant)
	query := fmt.Sprintf(`SELECT stack, scope, name, txcl, mock_res FROM ops WHERE stack LIKE ? ESCAPE '\'%s AND scope = (SELECT MIN(scope) AS scope FROM ops WHERE scope >= ? AND stack LIKE ? ESCAPE '\'%s);`, tenantPred, tenantPred)
	pattern := escapeLikeLiterals(stack)
	args := []any{pattern}
	args = append(args, tenantArgs...)
	args = append(args, scope, pattern)
	args = append(args, tenantArgs...)

	rows, err := pu.opstackDB(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		pu.Logger.Debug("rows error", zap.String("err", err.Error()))
		return ops, err
	}
	defer rows.Close()
	for rows.Next() {
		op := operation.New()
		err = rows.Scan(&op.Stack, &op.Scope, &op.Name, &op.Txcl, &op.MockRes)
		if err != nil {
			pu.Logger.Debug("scan error", zap.String("err", err.Error()))
			return ops, err
		}
		ops = append(ops, *op)
	}
	if err := rows.Err(); err != nil {
		pu.Logger.Debug("rows error", zap.String("err", err.Error()))
		return ops, err
	}
	return ops, nil
}

// likeEscapeChar is the ESCAPE character every ops lookup declares. It is not
// a legal stack-name character (opname.seg is [A-Za-z0-9_-]), so it can never
// collide with real data.
const likeEscapeChar = `\`

// escapeLikeLiterals makes `_` match literally in a stack LIKE pattern.
//
// `_` is a SQL LIKE single-character wildcard, and opname.seg PERMITS it in
// every stack-name segment — the channel convention (`_mail`, `_cron`, `_llm`,
// `_room`, `_inspect`, `_scheduled`, `_source`, nested `<stack>/_mail`) is built on it,
// and tenants may pick names like `my_book`. Unescaped, a lookup for `_mail`
// also returns every same-length stack ending in "mail" (`email`, `gmail`),
// merged into the same scope — an unrelated stack's rules executing on the
// mail path.
//
// `%` is deliberately NOT escaped: `boot/%` is the real ingress-miss
// fallthrough pattern (config.IngressMissAction), the one place a caller means
// LIKE semantics. The escape character is doubled first so it cannot be
// smuggled in ahead of the `_` pass.
func escapeLikeLiterals(pattern string) string {
	pattern = strings.ReplaceAll(pattern, likeEscapeChar, likeEscapeChar+likeEscapeChar)
	return strings.ReplaceAll(pattern, "_", likeEscapeChar+"_")
}

// peelParent is the overlay walk's step: stackParent, except it refuses to
// peel ACROSS a `_`-prefixed segment.
//
// A `_`-prefixed segment marks a CHANNEL (`<stack>/_mail`, see
// ingress.DBResolver.lookupMailDomain) or a system namespace — not a
// specialization. `www/canary` is a sparse override of `www` and should
// inherit it; `www/_mail` is a different ingress into the same stack and must
// NOT fall back to `www`'s HTTP rules, or an inbound message would execute the
// website's request handlers. Before the LIKE fix this was enforced by
// accident, because any `_` marked the whole pattern a wildcard and wildcards
// skip the walk; it is now enforced on purpose.
func peelParent(stack string) (string, bool) {
	parent, ok := stackParent(stack)
	if !ok {
		return "", false
	}
	if strings.HasPrefix(stack[len(parent)+1:], "_") {
		return "", false
	}
	return parent, true
}

// stackParent peels the trailing slash-segment off a stack name. Returns the
// parent prefix and ok=true if there's any prefix left. An empty string or a
// stack with no slashes has no parent (ok=false).
func stackParent(stack string) (string, bool) {
	if stack == "" {
		return "", false
	}
	idx := strings.LastIndex(stack, "/")
	if idx < 0 {
		return "", false
	}
	return stack[:idx], true
}

// buildOpstack returns a JSON array describing the operations registered
// for `stack`, grouped by scope: [{"step":100,"ops":["hello","world"]},
// {"step":200,"ops":["sort"]}, ...]. Used to enrich breakpoint responses
// so developers can see what rules exist at each step from the response
// alone, without round-tripping to the admin API. Reads from the per-
// request opstack snapshot so the shape matches what the request saw.
func (pu *Unit) buildOpstack(ctx context.Context, stack string) (string, error) {
	tenantPred, tenantArgs := tenantPredicate(tenantScope(ctx))
	args := append([]any{stack}, tenantArgs...)
	rows, err := pu.opstackDB(ctx).QueryContext(ctx,
		fmt.Sprintf(`SELECT scope, name FROM ops WHERE stack = ?%s ORDER BY scope, name`, tenantPred), args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	type entry struct {
		Step int      `json:"step"`
		Ops  []string `json:"ops"`
	}
	byStep := map[int][]string{}
	var order []int
	for rows.Next() {
		var scope int
		var name string
		if err := rows.Scan(&scope, &name); err != nil {
			return "", err
		}
		if _, seen := byStep[scope]; !seen {
			order = append(order, scope)
		}
		byStep[scope] = append(byStep[scope], name)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	out := make([]entry, 0, len(order))
	for _, s := range order {
		out = append(out, entry{Step: s, Ops: byStep[s]})
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
