// Per-request loop / cost guards, working as a pair.
//
//   TTL (`_txc.ttl`)        — cheap, loop-shape-specific hop counter. Decrements
//                             once per `Run` entry. Exhaustion = "this is a loop".
//   Fuel (`_txc.fuel_used`) — weighted per-action work meter. Charges differently
//                             for scope-enter, repeat-transition, EXEC, and secret
//                             materialization. Exhaustion = "this is expensive work".
//
// Both ride the envelope and propagate through goto, EXEC, continuations, and
// deferred-join fan-out the same way `_txc.tenant` does. State lives in the
// envelope (`_txc.fuel_used`, `_txc.ttl`, `_txc._seen`) and is mirrored in a
// per-request context value for atomic mid-Run accounting. The repeat-transition
// seen-set is shared by fuel's +50 charge and TTL's penalty sleep — same map,
// no duplication.
//
// The chassis defaults are loose; deployments that want per-tenant ceilings can
// tighten via config. The conditional emit on the `usage` log line is universal
// (single-tenant deployments see a `fuel=N` field they can ignore; tenant-aware
// deployments aggregate it for billing or quota).
//
// See thanks-computer-service/docs/todo-txcl-fuel-metering.md (fuel model) and
// todo-txcl-loops-and-cycles.md (loop analysis + TTL/penalty rationale).

package processor

import (
	"github.com/loremlabs/thanks-computer/chassis/jsonx"

	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/loremlabs/thanks-computer/chassis/admission"
	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/event"
)

// Cost table — v1 baked-in constants. v2 may promote to config keys if real
// deployments need per-tenant ratios. The numbers anchor the §3 worked
// examples in the fuel doc; final defaults need traffic measurement.
const (
	fuelCostScopeEnter        int64 = 10
	fuelCostRepeatTransition  int64 = 50
	fuelCostExec              int64 = 25
	fuelCostSecretMaterialize int64 = 100
	// fuelCostComputePerMs charges nano-op wall-clock on top of the flat
	// 25-fuel dispatch in Exec. A 1 ms classifier pays 35 total; a 1 s
	// LLM-wrapping op pays ~10K. Anchors to the §2 calibration in the
	// fuel doc (1 unit ≈ 100 µs of typical chassis work).
	fuelCostComputePerMs int64 = 10
	// Workspace wall-clock is charged 10 fuel per second (1 per started
	// 100 ms), rounded up, minimum 1 per accounted op — see workspaceFuel.
	// A 4 s parse is 40; a 15 minute OCR is 9,000, inside the 100k
	// per-request ceiling; an 8 hour attach lease bills ~288k across its
	// heartbeats (leases bill, they do not spend a request's budget).
	//
	// The rate is a middle: still 1000× under the compute rate (10/ms),
	// because during an exec the chassis holds a goroutine and a socket
	// while the PROVIDER's CPU does the work — the compute rate made a 20 s
	// exec cost 200k fuel and exhaust the budget after the command had
	// already finished (production, 2026-09-11) — but no longer free, which
	// 1-per-30s effectively was (a 5 minute exec cost 10). It was raised
	// 300× on 2026-09-24, when a subsystem's own page and time caps were
	// relaxed: what bounds a long document now is what it costs, not an
	// arbitrary cap (onepony docs/0031). The command's real cost —
	// machine-seconds — is still carried by the usage event
	// (src="workspace", duration_ms) for the billing layer to price
	// alongside this.
	//
	// The same rate is charged for the time a provider keeps a machine up
	// and idle on a command's account (workspace.ExecResult.IdleMS: one
	// warm window for the command that starts a run, the gap since the
	// last command inside one), in one sum with the command's own time —
	// see workspaceAccount. Without it a 100 ms command cost 1 and left
	// the provider's machine up for its whole window, so a command every
	// 25 s kept a machine up all day for the price of a few seconds.
	fuelCostWorkspacePerPeriod int64 = 1
	workspaceFuelPeriodMS      int64 = 100
	// FuelCostBlobPerMiB charges txco://blob/put and blob/get per MiB of
	// bytes moved (rounded up), on top of the flat dispatch fuel every
	// EXEC pays. A 1 MiB artifact pays 100 ≈ 10 ms of chassis work —
	// decode + hash + CAS write at the §2 calibration. Exported because
	// the handlers live in package server and charge via AddFuel.
	FuelCostBlobPerMiB int64 = 100
	// FuelCostNotebookPerMiB charges txco://notebook/read and notebook/export
	// per MiB of entry bytes returned (rounded up), on top of the flat
	// dispatch fuel. Appends pay only the dispatch: the per-entry cap
	// (--notebook-max-entry-bytes) bounds bytes in. Exported because the
	// handlers live in package server and charge via AddFuel.
	FuelCostNotebookPerMiB int64 = 100
	// FuelCostOutletPerMiB charges outlet://<name>/query and /exec per MiB
	// of rows returned (rounded up), on top of the flat dispatch fuel — the
	// notebook rate. Exported for symmetry with the other per-MiB rates.
	FuelCostOutletPerMiB int64 = 100
	// FuelCostKVPerMiB charges txco://kv/mget and kv/list with values per
	// MiB of stored values returned, and kv/mset per MiB written (rounded
	// up), on top of the flat dispatch fuel, and the hash ops that move many
	// fields (kv/hset, hget, hgetall, hscan) the same. They are the only KV
	// ops that move many values at once; kv/get and kv/set move one value, bounded by
	// --kv-max-value-bytes, and pay only the dispatch. Exported because the
	// handlers live in package server and charge via AddFuel.
	FuelCostKVPerMiB int64 = 100
	// FuelCostDrivePerMiB charges txco://drive/put per MiB written and
	// drive/get per MiB returned (rounded up), on top of the flat dispatch
	// fuel — the blob rate: decode + hash + object write. The streaming
	// WebDAV head is not fuel-metered (it runs no stack); its bytes are
	// bounded by the drive limits instead. Exported because the handlers
	// live in package server and charge via AddFuel.
	FuelCostDrivePerMiB int64 = 100
	// FuelCostHTMLExtract is txco://html/extract's charge per fetch it
	// starts, on top of the flat dispatch fuel: an outbound request is
	// worth more than a local op. The bytes it downloads pay
	// FuelCostHTMLPerMiB (rounded up), and parsing and matching pay
	// FuelCostHTMLExtractPerMs of their wall-clock — the nano-op compute
	// rate, because it is the same kind of work: chassis CPU on untrusted
	// input. A 100 KB page that parses in 5 ms pays about 235 with the
	// dispatch; a dense 3 MiB page, about 2,000. Exported because the
	// handler lives in package server.
	FuelCostHTMLExtract      int64 = 50
	FuelCostHTMLPerMiB       int64 = 100
	FuelCostHTMLExtractPerMs int64 = 10
	// FuelCostWebSearch is txco://web/search's charge per request it
	// sends, on top of the flat dispatch fuel and the secret charge for
	// the tenant's key: the html/extract fetch rate, for the same reason.
	// A search is 25 + 100 + 50 = 175. Exported because the handler lives
	// in package server.
	FuelCostWebSearch int64 = 50
	// FuelCostWebFeed is txco://web/feed's charge per fetch it starts, on
	// top of the flat dispatch fuel: the html/extract fetch rate, for the
	// same reason. The bytes pay FuelCostHTMLPerMiB and the read pays
	// FuelCostHTMLExtractPerMs, as html/extract's do. Exported because the
	// handler lives in package server.
	FuelCostWebFeed int64 = 50
	// FuelCostAPNs is txco://push/apns's charge per push it sends to
	// Apple, on top of the flat dispatch fuel and the secret splice's
	// charge for the key: the web/search request rate. A push is
	// 25 + 100 + 50 = 175. Exported because the handler lives in package
	// server.
	FuelCostAPNs int64 = 50
	// FuelCostSecretMaterialize is fuelCostSecretMaterialize for handlers
	// outside the processor that read a tenant secret the way the ai://
	// ops do (txco://web/search).
	FuelCostSecretMaterialize = fuelCostSecretMaterialize
)

// AddFuel is the exported charge point for core op handlers that do
// metered work outside the processor package (txco://blob/* per-MiB
// bytes). `stage` labels the charge for the exhaustion error — handlers
// pass the envelope's `_txc.op` stamp. Handlers charge and continue, like
// Exec's flat dispatch charge: the next scope entry reports the overshoot.
func AddFuel(ctx context.Context, cost int64, stage string) error {
	return addFuel(ctx, cost, stage)
}

// ctxKeyBudget carries the per-request budget state. Idempotent across recursive
// Run calls within the same request — loadBudget returns the existing pointer.
var ctxKeyBudget = ctxKeyType{name: "budget-state"}

// ctxKeyParentStage carries the stage that the current Run was advanced from,
// so the repeat-transition check (and its fuel + penalty) has both endpoints.
// Set by advanceAfterScope before each recursive Run.
var ctxKeyParentStage = ctxKeyType{name: "parent-stage"}

// budgetState is the live per-request accounting record. The fuel and TTL
// counters are atomic so parallel ops within a scope can charge concurrently
// without a lock. The seen-set + recent-ring use a mutex (rare write, never
// hot enough to matter).
type budgetState struct {
	fuel atomic.Int64
	ttl  atomic.Int64
	// maxFuel is the request's fuel ceiling (0 = unlimited). Atomic because
	// entering an allowance may lower it mid-request; nothing raises it.
	maxFuel   atomic.Int64
	maxTTL    int64
	penaltyMs int64

	// allowance is the tenant-defined budget the request entered
	// (txco://allowance/enter); nil until then. Write-once per name.
	allowance atomic.Pointer[allowancePin]

	mu   sync.Mutex
	seen map[string]bool
	// seenJSON is seen as the JSON list the envelope carries, in the order
	// the keys arrived, kept with the map (addSeenLocked) so a sync writes
	// it instead of encoding the whole set on every hop. Replaced, never
	// written in place: a sync reads it under mu and uses it after.
	seenJSON string
	recent   []string // ring of last 3 transitions, for the exhaustion error payload
}

// addSeenLocked records key in the seen-set and its JSON list; s.mu held.
// Each element is encoding/json's own encoding of the string, so the list is
// byte for byte what json.Marshal of the keys in that order writes.
func (s *budgetState) addSeenLocked(key string) {
	if s.seen[key] {
		return
	}
	s.seen[key] = true
	enc, _ := json.Marshal(key) // a string always encodes
	if len(s.seenJSON) <= 2 {   // "" or "[]"
		s.seenJSON = "[" + string(enc) + "]"
		return
	}
	s.seenJSON = s.seenJSON[:len(s.seenJSON)-1] + "," + string(enc) + "]"
}

// FuelExhaustedError is the structured terminal error for fuel exhaustion.
// Serialized through the same final-response path as a wall-clock cancel.
type FuelExhaustedError struct {
	MaxFuel         int64    `json:"max_fuel"`
	FuelUsed        int64    `json:"fuel_used"`
	LastStage       string   `json:"last_stage"`
	LastTransitions []string `json:"last_transitions"`
}

func (e *FuelExhaustedError) Error() string {
	return fmt.Sprintf("txco_fuel_exhausted: used %d of %d at %s", e.FuelUsed, e.MaxFuel, e.LastStage)
}

func (e *FuelExhaustedError) AsJSON() string {
	b, _ := json.Marshal(struct {
		Code            string   `json:"code"`
		MaxFuel         int64    `json:"max_fuel"`
		FuelUsed        int64    `json:"fuel_used"`
		LastStage       string   `json:"last_stage"`
		LastTransitions []string `json:"last_transitions"`
	}{"txco_fuel_exhausted", e.MaxFuel, e.FuelUsed, e.LastStage, e.LastTransitions})
	return string(b)
}

// computeFuel is the fuel a compute's wall clock costs: --fuel-compute-per-ms
// a millisecond, on top of its dispatch. The rate was a constant until
// 2026-12-13. Measured on a tenant whose stacks are mostly compute (an agent
// loop: 135 compute steps, 8 s, in a 98 s run), it was 56% of the run's
// fuel, where 55 s on the workspace was under 1% and the model calls, at 25
// each, were nothing: what a tenant is billed followed its plumbing, not
// its work. A setting lets an operator weigh it without a release. A rate
// of 0 or less is the built-in one: a Config with no defaults applied (a
// test's literal) charges what the chassis always did.
func computeFuel(conf config.Config, wallMS int64) int64 {
	rate := int64(conf.FuelComputePerMs)
	if rate <= 0 {
		rate = fuelCostComputePerMs
	}
	return wallMS * rate
}

// TTLExhaustedError is the structured terminal error for hop-budget exhaustion.
// Distinct code from fuel exhaustion so operators can see "this is a loop" vs
// "this is expensive work" at a glance.
type TTLExhaustedError struct {
	MaxTTL          int64    `json:"max_ttl"`
	Consumed        int64    `json:"consumed"`
	LastStage       string   `json:"last_stage"`
	LastTransitions []string `json:"last_transitions"`
}

func (e *TTLExhaustedError) Error() string {
	return fmt.Sprintf("txcl_scope_ttl_exhausted: consumed %d of %d at %s", e.Consumed, e.MaxTTL, e.LastStage)
}

func (e *TTLExhaustedError) AsJSON() string {
	b, _ := json.Marshal(struct {
		Code            string   `json:"code"`
		MaxTTL          int64    `json:"max_ttl"`
		Consumed        int64    `json:"consumed"`
		LastStage       string   `json:"last_stage"`
		LastTransitions []string `json:"last_transitions"`
	}{"txcl_scope_ttl_exhausted", e.MaxTTL, e.Consumed, e.LastStage, e.LastTransitions})
	return string(b)
}

// loadBudget hydrates the per-request budget state from the envelope, attaches
// it to ctx under ctxKeyBudget, and returns the current fuel + TTL values for
// trace stamping. Idempotent: if ctx already carries a state, returns it
// unchanged.
//
// The envelope may carry `_txc.fuel_used` (counter, default 0), `_txc.ttl`
// (countdown, default OpScopeTTLMax), and `_txc._seen` (array of "from->to"
// strings, default empty). All three propagate through goto / EXEC / fan-out
// because they live on the envelope.
func loadBudget(ctx context.Context, raw string, conf config.Config) (context.Context, int64, int64) {
	if existing, ok := ctx.Value(ctxKeyBudget).(*budgetState); ok && existing != nil {
		return ctx, existing.fuel.Load(), existing.ttl.Load()
	}
	s := &budgetState{
		maxTTL:    int64(conf.OpScopeTTLMax),
		penaltyMs: int64(conf.OpRepeatPenaltyMs),
		seen:      map[string]bool{},
		seenJSON:  "[]",
	}
	s.maxFuel.Store(int64(conf.MaxFuelPerRequest))
	if v := gjson.Get(raw, "_txc.fuel_used"); v.Exists() {
		s.fuel.Store(v.Int())
	}
	restoreAllowance(s, raw)
	if v := gjson.Get(raw, "_txc.ttl"); v.Exists() {
		s.ttl.Store(v.Int())
	} else {
		// First Run for this request — seed TTL from config. 0 means
		// disabled, so we still store 0 and decrementTTL becomes a no-op.
		s.ttl.Store(int64(conf.OpScopeTTLMax))
	}
	if arr := gjson.Get(raw, "_txc._seen"); arr.IsArray() {
		for _, e := range arr.Array() {
			s.addSeenLocked(e.String()) // not yet shared: no lock needed
		}
	}
	ctx = context.WithValue(ctx, ctxKeyBudget, s)
	return ctx, s.fuel.Load(), s.ttl.Load()
}

// budgetFromCtx is an internal accessor used by the charging helpers.
func budgetFromCtx(ctx context.Context) *budgetState {
	if s, ok := ctx.Value(ctxKeyBudget).(*budgetState); ok {
		return s
	}
	return nil
}

// fuelUsedFromCtx returns the live fuel counter from the ctx's budget
// state, or 0 when accounting isn't initialized. Used by the continuable
// path to measure the fuel a detached op drew on its own budget
// (fuel-at-finish − fuel-at-start).
func fuelUsedFromCtx(ctx context.Context) int64 {
	if s := budgetFromCtx(ctx); s != nil {
		return s.fuel.Load()
	}
	return 0
}

// addFuel bumps the request's fuel counter by `cost`. Returns a
// *FuelExhaustedError if the new total exceeds MaxFuelPerRequest > 0.
// `stage` is the current stage, threaded onto the error so operators see
// where the request gave up.
func addFuel(ctx context.Context, cost int64, stage string) error {
	s := budgetFromCtx(ctx)
	if s == nil {
		return nil // accounting not initialized — pre-Run callers (rare); silently allow
	}
	return s.overBudget(s.fuel.Add(cost), stage)
}

// overBudget is the one exhaustion rule addFuel and fuelExceeded share. A
// request that entered a spent allowance is refused at its next check; a
// request over its ceiling is refused as the allowance's when the allowance
// set that ceiling, else as plain fuel exhaustion.
func (s *budgetState) overBudget(used int64, stage string) error {
	p := s.allowance.Load()
	if p != nil && p.denied {
		return p.exhausted(used, stage)
	}
	max := s.maxFuel.Load()
	if max <= 0 || used <= max {
		return nil
	}
	if p != nil && p.cap > 0 && p.cap == max {
		return p.exhausted(used, stage)
	}
	s.mu.Lock()
	recent := append([]string(nil), s.recent...)
	s.mu.Unlock()
	return &FuelExhaustedError{
		MaxFuel:         max,
		FuelUsed:        used,
		LastStage:       stage,
		LastTransitions: recent,
	}
}

// fuelExceeded reports whether the request is already over its fuel
// ceiling, without charging anything. The in-op repeat loop probes it
// after every pass: each pass paid the EXEC cost inside dispatch, where
// the overshoot is deliberately swallowed (see Exec), so this is the
// point at which a looping op notices and stops instead of spinning
// until the next Run entry catches it. Same *FuelExhaustedError shape
// as addFuel so callers can treat the two alike.
func fuelExceeded(ctx context.Context, stage string) error {
	s := budgetFromCtx(ctx)
	if s == nil {
		return nil
	}
	return s.overBudget(s.fuel.Load(), stage)
}

// decrementTTL decrements the hop counter — the request's, or inside a call
// the frame's own — by 1. Returns a
// *TTLExhaustedError if the result <= 0 and the cap is enabled (> 0).
// A cap of 0 means "disabled"; loadBudget stored 0 in that case, so this
// would fire immediately — we explicitly skip the check.
func decrementTTL(ctx context.Context, stage string) error {
	s := budgetFromCtx(ctx)
	if s == nil {
		return nil
	}
	// 0 from config = disabled. The store at load time also wrote 0; we
	// keep counting down (informational) but never raise.
	// Inside a call the hop is the frame's own (frame.go ttl): the request's
	// countdown is not touched by a sub-flow's hops.
	var current int64
	if fr := frameFrom(ctx); fr.isCall() {
		current = fr.ttl.Add(-1)
	} else {
		current = s.ttl.Add(-1)
	}
	original := current + 1
	// If the original (pre-decrement) was 0 OR negative, the cap is disabled
	// (or this request was seeded that way from a chained system).
	if original <= 0 {
		return nil
	}
	if current <= 0 {
		s.mu.Lock()
		recent := append([]string(nil), s.recent...)
		s.mu.Unlock()
		return &TTLExhaustedError{
			MaxTTL:          s.maxTTL,
			Consumed:        s.maxTTL,
			LastStage:       stage,
			LastTransitions: recent,
		}
	}
	return nil
}

// chargeTransition records that the request went from `from` to `to`. If
// this transition has been seen before in this request, charges
// fuelCostRepeatTransition and returns the configured repeat penalty for
// the caller to sleep on (context-cancelable). Either way, appends to the
// recent ring and adds to the seen-set.
//
// The seen-set is the request's, except inside a call: a call frame keeps
// its own (frame.go), so a sub-flow called twice in one request pays no
// repeat penalty for being the same sub-flow, while a tight loop inside one
// call still does. The recent ring stays the request's: it is diagnostic,
// and an exhaustion wants the last hops wherever they were.
func chargeTransition(ctx context.Context, from, to string) (time.Duration, error) {
	s := budgetFromCtx(ctx)
	if s == nil {
		return 0, nil
	}
	key := from + "->" + to
	fr := frameFrom(ctx)
	s.mu.Lock()
	var repeat bool
	if fr.isCall() {
		repeat = fr.sawTransition(key)
	} else {
		repeat = s.seen[key]
		s.addSeenLocked(key)
	}
	s.recent = append(s.recent, key)
	if len(s.recent) > 3 {
		s.recent = s.recent[len(s.recent)-3:]
	}
	penalty := time.Duration(0)
	if repeat && s.penaltyMs > 0 {
		penalty = time.Duration(s.penaltyMs) * time.Millisecond
	}
	s.mu.Unlock()
	if repeat {
		if err := addFuel(ctx, fuelCostRepeatTransition, to); err != nil {
			return 0, err
		}
	}
	return penalty, nil
}

// syncBudgetToEnvelope writes the live fuel + TTL + seen-set back into the
// envelope JSON so the successor `Run` (after goto / EXEC / fan-out) sees
// the updated values. Called just before each recursive Run propagation.
func syncBudgetToEnvelope(ctx context.Context, raw string) string {
	s := budgetFromCtx(ctx)
	if s == nil {
		return raw
	}
	s.mu.Lock()
	seen := s.seenJSON
	s.mu.Unlock()
	if seen == "" {
		seen = "[]"
	}
	// All under `_txc`: SetMany finds the paths inside that object alone and
	// writes the envelope once, and after the first sync every path exists.
	// The seen list goes in as it is (seenJSON is the bytes json.Marshal
	// writes for the list), so a hop no longer re-encodes the whole set.
	sets := []jsonx.PathVal{
		{Path: "_txc.fuel_used", Val: s.fuel.Load()},
		{Path: "_txc.ttl", Val: s.ttl.Load()},
		{Path: "_txc._seen", Val: jsonx.RawJSON(seen)},
	}
	if p := s.allowance.Load(); p != nil {
		sets = append(sets, jsonx.PathVal{Path: "_txc.allowance", Val: p.envelope()})
	}
	return jsonx.SetMany(raw, sets)
}

// StripBudgetFromOutbound deletes the chassis-internal budget fields from
// the response delivered to the inlet. Called by server.go just before
// forwarding the payload to the inlet client. Mirrors the existing
// `_txc.halt` / `_txc.goto` strip; exported so the server package (which
// owns the convergence between chassis emit and inlet write) can apply it
// after capturing the fuel value for UsageEvent.
func StripBudgetFromOutbound(raw string) string {
	out := raw
	out, _ = sjson.Delete(out, "_txc.fuel_used")
	out, _ = sjson.Delete(out, "_txc.ttl")
	out, _ = sjson.Delete(out, "_txc._seen")
	return out
}

// FuelUsedFromEnvelope reads the live fuel value from an envelope. Used at
// the UsageEvent construction site (server.go:1010) where the merged
// envelope is available but the per-request context is not.
func FuelUsedFromEnvelope(raw string) int64 {
	return gjson.Get(raw, "_txc.fuel_used").Int()
}

// TenantFromEnvelope reads the resolved tenant slug from an envelope's
// `_txc.tenant`. Mirrors FuelUsedFromEnvelope; used at the trace-usage emit
// sites (main + resume paths) to attribute a trace to its tenant — the slug
// admin tenant-scoping filters on.
func TenantFromEnvelope(raw string) string {
	return gjson.Get(raw, "_txc.tenant").String()
}

// WebHostFromEnvelope reads the client's Host header from an envelope's
// `_txc.web.req.host`, which the web personality stamps at ingress. Read it
// from the INGRESS envelope, never from a finished payload: the stack can
// EMIT over `_txc.web.req.*`, and a usage line attributing a request to a
// hostname of the stack's choosing is worse than no field at all. Empty for
// every non-HTTP source, which the sinks omit rather than log blank.
func WebHostFromEnvelope(raw string) string {
	return gjson.Get(raw, "_txc.web.req.host").String()
}

// clampTTL implements the IP-TTL idiom for rule writes: a rule may
// voluntarily lower its sub-budget (`EMIT @ttl = N`) but may not raise it.
// Called from OverlayResponse when an override targets `_txc.ttl`.
func clampTTL(envelope string, requested int64) int64 {
	current := gjson.Get(envelope, "_txc.ttl").Int()
	if requested < current {
		return requested
	}
	return current
}

// emitBudgetExhausted serializes an exhaustion error into the final response
// payload and pushes it through resCh. Returns true if the error was a
// budget exhaustion (caller swallows the error in that case), false
// otherwise (caller bubbles up). raw is the envelope the request was
// running with when it gave up.
func emitBudgetExhausted(ctx context.Context, err error, raw string, resCh chan event.Payload) bool {
	var body string
	switch e := err.(type) {
	case *FuelExhaustedError:
		body = e.AsJSON()
	case *TTLExhaustedError:
		body = e.AsJSON()
	case *AllowanceExhaustedError:
		// A spent allowance is refused like a tenant over its rate limit:
		// the shared admission marker, which each head renders in its own
		// protocol (web 429 + Retry-After, LMTP 451).
		body = admission.MarkDenied(e.AsJSON(), admission.Decision{
			Status: 429, Reason: AllowanceDenyReason, Retry: e.RetryAfter(time.Now()),
		}, "")
	default:
		return false
	}
	resCh <- event.Payload{Raw: withBillingFields(ctx, body, raw), Type: event.JSON}
	return true
}

// withBillingFields stamps what the usage line reads off a final payload onto
// an exhaustion body: the fuel burned (the live counter), the allowance it ran
// under, and the routed tenant and stack, copied from the envelope. Without
// them a request that hit the cap — the most expensive kind — bills zero fuel
// against the entry stage. server.go strips `_txc.fuel_used` before the
// client sees the body.
func withBillingFields(ctx context.Context, body, raw string) string {
	sets := []jsonx.PathVal{{Path: "_txc.fuel_used", Val: fuelUsedFromCtx(ctx)}}
	if s := budgetFromCtx(ctx); s != nil {
		if p := s.allowance.Load(); p != nil {
			sets = append(sets, jsonx.PathVal{Path: "_txc.allowance", Val: p.envelope()})
		}
	}
	for _, p := range []string{"_txc.tenant", "_txc.stack"} {
		if v := gjson.Get(raw, p); v.Exists() {
			sets = append(sets, jsonx.PathVal{Path: p, Val: v.String()})
		}
	}
	return jsonx.SetMany(body, sets)
}
