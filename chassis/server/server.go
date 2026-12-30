package server

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kvtools/valkeyrie/store"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/admission"
	"github.com/loremlabs/thanks-computer/chassis/allowance"
	"github.com/loremlabs/thanks-computer/chassis/artifact"
	_ "github.com/loremlabs/thanks-computer/chassis/artifact/filestore" // registers the "file" backend
	"github.com/loremlabs/thanks-computer/chassis/attach"
	"github.com/loremlabs/thanks-computer/chassis/attached"
	"github.com/loremlabs/thanks-computer/chassis/authn"
	"github.com/loremlabs/thanks-computer/chassis/bgservice"
	"github.com/loremlabs/thanks-computer/chassis/blob"
	chcal "github.com/loremlabs/thanks-computer/chassis/calendar"
	_ "github.com/loremlabs/thanks-computer/chassis/chat/openai"     // registers the "openai" ai://chat backend
	_ "github.com/loremlabs/thanks-computer/chassis/chat/openrouter" // registers the "openrouter" ai://chat backend
	"github.com/loremlabs/thanks-computer/chassis/compute"
	"github.com/loremlabs/thanks-computer/chassis/compute/storeresolver"
	_ "github.com/loremlabs/thanks-computer/chassis/compute/wazero" // registers the "wazero" engine
	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/connection"
	chcon "github.com/loremlabs/thanks-computer/chassis/contacts"
	"github.com/loremlabs/thanks-computer/chassis/continuation"
	_ "github.com/loremlabs/thanks-computer/chassis/continuation/filestore" // registers the "file" backend
	"github.com/loremlabs/thanks-computer/chassis/controlapply"
	"github.com/loremlabs/thanks-computer/chassis/controlpublish"
	cronq "github.com/loremlabs/thanks-computer/chassis/cron"
	_ "github.com/loremlabs/thanks-computer/chassis/cron/local" // registers the "local" cron queue backend
	"github.com/loremlabs/thanks-computer/chassis/dataset"
	"github.com/loremlabs/thanks-computer/chassis/dbcache"
	_ "github.com/loremlabs/thanks-computer/chassis/decide/vercel" // registers the "vercel" ai://decide backend
	chdrive "github.com/loremlabs/thanks-computer/chassis/drive"
	"github.com/loremlabs/thanks-computer/chassis/egress"
	_ "github.com/loremlabs/thanks-computer/chassis/egress/open"    // registers the "open" policy
	_ "github.com/loremlabs/thanks-computer/chassis/egress/private" // registers the "private" policy
	"github.com/loremlabs/thanks-computer/chassis/egress/wgtunnel"
	_ "github.com/loremlabs/thanks-computer/chassis/embed/ollama" // registers the "ollama" ai://embed backend
	_ "github.com/loremlabs/thanks-computer/chassis/embed/openai" // registers the "openai" ai://embed backend
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/feed"
	_ "github.com/loremlabs/thanks-computer/chassis/feed/filesource" // registers the "file" backend
	_ "github.com/loremlabs/thanks-computer/chassis/feed/nop"        // registers the "nop" backend
	"github.com/loremlabs/thanks-computer/chassis/filecas"
	_ "github.com/loremlabs/thanks-computer/chassis/filecas/filestore" // registers the "file" backend
	gitcore "github.com/loremlabs/thanks-computer/chassis/git"
	"github.com/loremlabs/thanks-computer/chassis/gitstore"
	"github.com/loremlabs/thanks-computer/chassis/hxid"
	chimap "github.com/loremlabs/thanks-computer/chassis/imap"
	chipp "github.com/loremlabs/thanks-computer/chassis/ipp"
	"github.com/loremlabs/thanks-computer/chassis/jsonx"
	kvstore "github.com/loremlabs/thanks-computer/chassis/kv"
	"github.com/loremlabs/thanks-computer/chassis/kv/redisstore"
	"github.com/loremlabs/thanks-computer/chassis/logging"
	"github.com/loremlabs/thanks-computer/chassis/mail"
	"github.com/loremlabs/thanks-computer/chassis/metrics"
	chnotebook "github.com/loremlabs/thanks-computer/chassis/notebook"
	"github.com/loremlabs/thanks-computer/chassis/ops"
	"github.com/loremlabs/thanks-computer/chassis/outlet"
	outletpg "github.com/loremlabs/thanks-computer/chassis/outlet/postgres" // registers the "postgres" outlet driver
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/ready"
	"github.com/loremlabs/thanks-computer/chassis/registry"
	"github.com/loremlabs/thanks-computer/chassis/rungrant"
	"github.com/loremlabs/thanks-computer/chassis/scheduled"
	"github.com/loremlabs/thanks-computer/chassis/search"
	_ "github.com/loremlabs/thanks-computer/chassis/search/blevestore" // registers the bundled "bleve" search backend
	"github.com/loremlabs/thanks-computer/chassis/secrets"
	"github.com/loremlabs/thanks-computer/chassis/server/admin"
	"github.com/loremlabs/thanks-computer/chassis/server/capgw"
	continuationui "github.com/loremlabs/thanks-computer/chassis/server/continuation/ui"
	"github.com/loremlabs/thanks-computer/chassis/server/grantgw"
	"github.com/loremlabs/thanks-computer/chassis/server/grantsock"
	"github.com/loremlabs/thanks-computer/chassis/server/ingress"
	"github.com/loremlabs/thanks-computer/chassis/server/llmgw"
	attachp "github.com/loremlabs/thanks-computer/chassis/server/personality/attach"
	attachlinkp "github.com/loremlabs/thanks-computer/chassis/server/personality/attachlink"
	calendarp "github.com/loremlabs/thanks-computer/chassis/server/personality/calendar"
	contactsp "github.com/loremlabs/thanks-computer/chassis/server/personality/contacts"
	cronp "github.com/loremlabs/thanks-computer/chassis/server/personality/cron"
	dnsp "github.com/loremlabs/thanks-computer/chassis/server/personality/dns"
	gitp "github.com/loremlabs/thanks-computer/chassis/server/personality/git"
	imapp "github.com/loremlabs/thanks-computer/chassis/server/personality/imap"
	ippp "github.com/loremlabs/thanks-computer/chassis/server/personality/ipp"
	_ "github.com/loremlabs/thanks-computer/chassis/server/personality/irc" // registers the "irc" tcp handler
	"github.com/loremlabs/thanks-computer/chassis/server/personality/lmtp"
	mailmapp "github.com/loremlabs/thanks-computer/chassis/server/personality/mailmap"
	scheduledp "github.com/loremlabs/thanks-computer/chassis/server/personality/scheduled"
	sourcep "github.com/loremlabs/thanks-computer/chassis/server/personality/source"
	statep "github.com/loremlabs/thanks-computer/chassis/server/personality/state"
	"github.com/loremlabs/thanks-computer/chassis/server/personality/sweep"
	"github.com/loremlabs/thanks-computer/chassis/server/personality/tcp"
	"github.com/loremlabs/thanks-computer/chassis/server/personality/web"
	webdavp "github.com/loremlabs/thanks-computer/chassis/server/personality/webdav"
	websocketp "github.com/loremlabs/thanks-computer/chassis/server/personality/websocket"
	"github.com/loremlabs/thanks-computer/chassis/server/static"
	"github.com/loremlabs/thanks-computer/chassis/signedurl"
	chsource "github.com/loremlabs/thanks-computer/chassis/source"
	_ "github.com/loremlabs/thanks-computer/chassis/source/imapsource" // registers the "imap" source kind
	chstate "github.com/loremlabs/thanks-computer/chassis/state"
	"github.com/loremlabs/thanks-computer/chassis/storeseed"
	"github.com/loremlabs/thanks-computer/chassis/storeseed/blobseed"
	"github.com/loremlabs/thanks-computer/chassis/storeseed/calseed"
	"github.com/loremlabs/thanks-computer/chassis/storeseed/conseed"
	"github.com/loremlabs/thanks-computer/chassis/storeseed/kvseed"
	"github.com/loremlabs/thanks-computer/chassis/storeseed/srcseed"
	"github.com/loremlabs/thanks-computer/chassis/storeseed/vecseed"
	"github.com/loremlabs/thanks-computer/chassis/surface"
	"github.com/loremlabs/thanks-computer/chassis/telemetry"
	_ "github.com/loremlabs/thanks-computer/chassis/telemetry/log"  // registers the "log" telemetry exporter
	_ "github.com/loremlabs/thanks-computer/chassis/telemetry/otlp" // registers the "otlp" telemetry exporter
	"github.com/loremlabs/thanks-computer/chassis/tenants"
	txtls "github.com/loremlabs/thanks-computer/chassis/tls"
	"github.com/loremlabs/thanks-computer/chassis/trace"
	"github.com/loremlabs/thanks-computer/chassis/uploads"
	"github.com/loremlabs/thanks-computer/chassis/usage"
	"github.com/loremlabs/thanks-computer/chassis/vector"
	_ "github.com/loremlabs/thanks-computer/chassis/vector/sqlitevec" // registers the bundled "sqlite" vector backend
	"github.com/loremlabs/thanks-computer/chassis/webbody"
	"github.com/loremlabs/thanks-computer/chassis/workspace"
	_ "github.com/loremlabs/thanks-computer/chassis/workspace/local" // registers the "local" workspace provider
)

// defaultEntryStage is where every request enters the chassis: the
// concrete _sys-owned `boot` stack at scope 0. It MUST be concrete
// (not a `boot/%` wildcard) so the boot pipeline runs as an ordered
// sparse-scope sequence (0=detect-tenant, optional 10=operator hooks,
// 20=unrouted 404) — a wildcard pattern resolves a single scope and
// can't chain.
const defaultEntryStage = "boot/0"

// stageNoRoute is a synthetic stage value returned by dispatchEnvelope
// in `--ingress-miss-action=reject` mode. It is the hard pre-processor
// 404 toggle: the bus loop branches on this constant and emits a clean
// 404 without running the boot pipeline at all (an operator who wants
// zero rule-engine cost for unrouted traffic). See emitNoRouteResponse.
const stageNoRoute = "__no_route__"

// dispatchEnvelope decides the per-event entry. Tenant resolution is
// NO LONGER done here in Go — it moved into the txco://detect-tenant
// op the editable _sys/boot stack invokes, so the routing decision is
// a visible, traced pipeline step. Every request is stamped with the
// reserved system tenant and enters the concrete _sys/boot pipeline
// pinned to _sys (so its ops resolve tenant-scoped exactly like a
// routed request); _sys/boot then detects the real tenant and
// re-tenants into it, or 404s an unrouted request itself.
//
// `--ingress-miss-action=reject` is retained as a hard opt-out: skip
// the processor entirely and emit a bare 404 (no boot pipeline). The
// default `fallthrough` is the all-traffic boot model.
//
// Verified=false: the trust signal is set authoritatively by
// detect-tenant once the hostname is resolved; boot/tenant rules read
// _txc.hostname_verified after that.
// detectTenantBody is the txco://detect-tenant transform — the DECIDE
// half of the boot pipeline (scope 0). It resolves the envelope to a
// route and writes it as an *inert proposal* under `_txc.route.*`. It
// deliberately does NOT set `_txc.goto`/`_txc.tenant`, so nothing jumps
// or re-tenants yet: scopes 1–99 can read/modify `_txc.route` (rate-
// limit, deny, override) for every request before `txco://route`
// (scope 100) executes it. On a miss it returns `{}` (no proposal) so
// the gated route op is skipped and _sys/boot serves the 404.
// Extracted so it is unit-testable with a stub resolver.
func detectTenantBody(resolver ingress.Resolver, in []byte) string {
	// Continuation poll. A request carrying `?_txc.continuation=<rcid>`
	// (mapped to _txc.continuation by the web inlet) is a poll for an
	// existing run, not hostname-routed. Propose a jump to the internal
	// _sys `txc-continuation` stack with NO tenant — it stays pinned to
	// _sys; the result is read by the opaque rcid, never by hostname
	// tenant. The route op promotes this to a goto at scope 100.
	// Inlet pre-routed the envelope (today: the LMTP head, which
	// resolves each RCPT independently before constructing the
	// per-(tenant,stack) envelope). Echo the existing proposal back
	// so the boot/100 route op picks it up unchanged; the chassis
	// owns the field, so a hostile inlet can't fake this.
	// One scan of the envelope for every field the branches below
	// consult (the old per-branch Gets re-scanned `in` up to 7 times).
	fields := gjson.GetManyBytes(in,
		"_txc.route.to", "_txc.continuation", "_txc.src",
		"_txc.cron.tenant", "_txc.room.tenant", "_txc.inspect.tenant",
		"_txc.scheduled.tenant", "_txc.llm.tenant", "_txc.llm.hostname_verified",
		"_txc.dns.tenant", "_txc.imap.tenant", "_txc.calendar.tenant", "_txc.contacts.tenant",
		"_txc.source.tenant", "_txc.source.stack", "_txc.ipp.tenant", "_txc.state.tenant",
		"_txc.grant.tenant", "_txc.cap.tenant",
		"_txc.cap.impl.stack", "_txc.cap.impl.to", "_txc.git.tenant")
	routeTo, continuation, src := fields[0], fields[1], fields[2]
	cronTenant, roomTenant, inspectTenant, scheduledTenant := fields[3], fields[4], fields[5], fields[6]
	llmTenant, llmVerified := fields[7], fields[8]
	dnsTenant, imapTenant, calendarTenant, contactsTenant := fields[9], fields[10], fields[11], fields[12]
	sourceTenant, sourceStack := fields[13], fields[14]
	ippTenant := fields[15]
	stateTenant := fields[16]
	grantTenant := fields[17]
	capTenant := fields[18]
	capImplStack, capImplTo := fields[19], fields[20]
	gitTenant := fields[21]

	if routeTo.String() != "" {
		return `{}`
	}
	if continuation.String() != "" {
		b := jsonx.NewObject()
		b.Set("_txc.route.to", "txc-continuation/0")
		return b.String()
	}
	// Per-tenant cron tick. The cron controller fans out one envelope
	// per tenant that authored a `_cron` stack, stamping the target
	// slug in `_txc.cron.tenant` (trusted: set by the chassis from the
	// dbcache snapshot, never client input). Propose a route into that
	// tenant's `_cron/0`; boot/100's visible `WHEN @route.to != ""`
	// promotes it and maybeRetenant performs the sanctioned _sys→tenant
	// pin — same machinery as a hostname-routed request, no bypass.
	if src.String() == "cron" {
		if ct := cronTenant.String(); ct != "" {
			b := jsonx.NewObject()
			b.Set("_txc.route.tenant", ct)
			b.Set("_txc.route.stack", "_cron")
			b.Set("_txc.route.ingress", "cron")
			b.Set("_txc.route.hostname_verified", true)
			b.Set("_txc.route.to", "_cron/0")
			return b.String()
		}
	}
	// Room message. The room inlet (admin POST /v1/tenants/{t}/rooms/{room}/
	// messages) stamps the target slug in `_txc.room.tenant` (trusted: the
	// authenticated URL tenant, never client input). Propose a route into that
	// tenant's `_room/0` — the same sanctioned _sys→tenant pin as cron and
	// hostname routing, no bypass. A tenant with no `_room` stack falls through
	// to the 404 like any unrouted request.
	if src.String() == "room" {
		if rt := roomTenant.String(); rt != "" {
			b := jsonx.NewObject()
			b.Set("_txc.route.tenant", rt)
			b.Set("_txc.route.stack", "_room")
			b.Set("_txc.route.ingress", "room")
			b.Set("_txc.route.hostname_verified", true)
			b.Set("_txc.route.to", "_room/0")
			return b.String()
		}
	}
	// Inspect request. The inspect inlet (admin POST /v1/tenants/{t}/inspect)
	// stamps the target slug in `_txc.inspect.tenant` (trusted: the
	// authenticated URL tenant, never client input). Propose a route into that
	// tenant's `_inspect/0` — the same sanctioned _sys→tenant pin as room. A
	// tenant with no `_inspect` stack falls through to the 404 like any
	// unrouted request; the inlet reports that as "no inspector answered".
	if src.String() == "inspect" {
		if it := inspectTenant.String(); it != "" {
			b := jsonx.NewObject()
			b.Set("_txc.route.tenant", it)
			b.Set("_txc.route.stack", "_inspect")
			b.Set("_txc.route.ingress", "inspect")
			b.Set("_txc.route.hostname_verified", true)
			b.Set("_txc.route.to", "_inspect/0")
			return b.String()
		}
	}
	// Scheduled event. The scheduled personality fires a claimed due event,
	// stamping the target slug in `_txc.scheduled.tenant` (trusted: from the
	// stored row's tenant, pinned at enqueue from processor.TenantScope, never
	// client input). Propose a route into that tenant's `_scheduled/0` — the
	// same sanctioned _sys→tenant pin as cron/room. The tenant's stack reads
	// the stored job off `@scheduled.payload.*`.
	if src.String() == "scheduled" {
		if st := scheduledTenant.String(); st != "" {
			b := jsonx.NewObject()
			b.Set("_txc.route.tenant", st)
			b.Set("_txc.route.stack", "_scheduled")
			b.Set("_txc.route.ingress", "scheduled")
			b.Set("_txc.route.hostname_verified", true)
			b.Set("_txc.route.to", "_scheduled/0")
			return b.String()
		}
	}
	// A request down an attach link (`txco attach`, the attachlink
	// personality). Every one enters the chassis's own `_attach` tenant, at
	// its `exec` stack: the other chassis's payload is data under
	// `_txc.attach.req`, and nothing in it can choose a stack or a tenant.
	if src.String() == "attach" {
		b := jsonx.NewObject()
		b.Set("_txc.route.tenant", "_attach")
		b.Set("_txc.route.stack", "exec")
		b.Set("_txc.route.ingress", "attach")
		b.Set("_txc.route.hostname_verified", true)
		b.Set("_txc.route.to", "exec/0")
		return b.String()
	}
	// Durable state event. The state dispatcher presents a committed
	// transition, stamping the record's tenant in `_txc.state.tenant`
	// (trusted: the stored row's tenant, pinned at transition from
	// processor.TenantScope, never client input). Propose a route into that
	// tenant's `_state/0` — the same sanctioned _sys→tenant pin as
	// scheduled. The stack reads the transition off `@state.*`.
	if src.String() == "state" {
		if st := stateTenant.String(); st != "" {
			b := jsonx.NewObject()
			b.Set("_txc.route.tenant", st)
			b.Set("_txc.route.stack", "_state")
			b.Set("_txc.route.ingress", "state")
			b.Set("_txc.route.hostname_verified", true)
			b.Set("_txc.route.to", "_state/0")
			return b.String()
		}
	}
	// Grant request. The grant gateway presents one request made with a run
	// grant — dispatched work asking to be handed a secret — stamping the
	// tenant in `_txc.grant.tenant` (trusted: resolved from the run grant's
	// own row after its token verified, never from the request). Propose a
	// route into that tenant's `_grant/0` — the same sanctioned _sys→tenant
	// pin as state. The stack reads the request and the chassis's proposed
	// answer off `@grant.*`, and may write `@grant.res`. A tenant with no
	// `_grant` stack runs no rule, and the proposal stands.
	if src.String() == "grant" {
		if gt := grantTenant.String(); gt != "" {
			b := jsonx.NewObject()
			b.Set("_txc.route.tenant", gt)
			b.Set("_txc.route.stack", "_grant")
			b.Set("_txc.route.ingress", "grant")
			b.Set("_txc.route.hostname_verified", true)
			b.Set("_txc.route.to", "_grant/0")
			return b.String()
		}
	}
	// Capability call. The capability inlet presents one call made with a
	// run grant — a run on a node asking this chassis to do something —
	// stamping the tenant in `_txc.cap.tenant` (trusted: resolved from the
	// run grant's own row after its token verified and the call was
	// allowed, never from the request). The inlet also stamps who answers:
	// the active stack that DECLARES the capability (CAPS/<name>.yaml,
	// chassis/capdecl) in `_txc.cap.impl.stack`, and where its run begins —
	// the stack's start, `<stack>/0`, or the scope its declaration names —
	// in `_txc.cap.impl.to`: it has the declarations,
	// this op has no store. Propose a route into that stack at that scope —
	// the same sanctioned _sys→tenant pin as grant. A capability no stack
	// declares goes to the tenant's `_cap/0`, the router a tenant wrote
	// before declarations existed. The stack reads the call off `@cap.*` and
	// answers at `_cap.output`; when nothing answers, the inlet says so.
	if src.String() == "cap" {
		if ct := capTenant.String(); ct != "" {
			stack, to := "_cap", "_cap/0"
			if is, it := capImplStack.String(), capImplTo.String(); is != "" &&
				strings.HasPrefix(it, is+"/") && processor.StagePartsRE.MatchString(it) {
				stack, to = is, it
			}
			b := jsonx.NewObject()
			b.Set("_txc.route.tenant", ct)
			b.Set("_txc.route.stack", stack)
			b.Set("_txc.route.ingress", "cap")
			b.Set("_txc.route.hostname_verified", true)
			b.Set("_txc.route.to", to)
			return b.String()
		}
	}
	// Remote source item. The source poller fires a fetched item, stamping the
	// target slug in `_txc.source.tenant` and the declaring app stack in
	// `_txc.source.stack` (both trusted: from the tenant_sources row, pinned by
	// the SOURCES/ materializer at apply, never client input). Propose a route
	// into that app stack's `<stack>/_source/0` — a nested channel stack like
	// `<stack>/_mail`, so a source's handler lives beside its declaration and
	// shares the app stack's KV namespace. Same sanctioned _sys→tenant pin as
	// cron/scheduled; a tenant with no `_source` stack falls through to 404.
	if src.String() == "source" {
		st, ss := sourceTenant.String(), sourceStack.String()
		if st != "" && ss != "" {
			to := ss + "/_source"
			b := jsonx.NewObject()
			b.Set("_txc.route.tenant", st)
			b.Set("_txc.route.stack", to)
			b.Set("_txc.route.ingress", "source")
			b.Set("_txc.route.hostname_verified", true)
			b.Set("_txc.route.to", to+"/0")
			return b.String()
		}
	}
	// DNS observation. The dns head taps an answered query — post-reply,
	// fire-and-forget — into the served zone's tenant, stamping the slug in
	// `_txc.dns.tenant` (trusted: the zone's tenant_id from the snapshot,
	// never client input). Propose a route into that tenant's `_dns/0` —
	// the same sanctioned _sys→tenant pin as cron/room/scheduled. The
	// head only taps zones whose tenant has an active `_dns` stack, so a
	// 404 here is a stack deleted between snapshot and dispatch.
	if src.String() == "dns" {
		if dt := dnsTenant.String(); dt != "" {
			b := jsonx.NewObject()
			b.Set("_txc.route.tenant", dt)
			b.Set("_txc.route.stack", "_dns")
			b.Set("_txc.route.ingress", "dns")
			b.Set("_txc.route.hostname_verified", true)
			b.Set("_txc.route.to", "_dns/0")
			return b.String()
		}
	}
	// IMAP mutation. The imap head dispatches a client mutation (observe
	// lane, after commit) or a policy question (answer lane, before commit)
	// into the account's tenant, stamping the slug in `_txc.imap.tenant`
	// (trusted: the account row's tenant, never client input). Propose a
	// route into that tenant's `_imap/0` — the same sanctioned _sys→tenant
	// pin as dns. The head only dispatches for tenants with an active
	// `_imap` stack, so a 404 here is a stack deleted between check and
	// dispatch (the answer lane treats that as a deny).
	if src.String() == "imap" {
		if it := imapTenant.String(); it != "" {
			b := jsonx.NewObject()
			b.Set("_txc.route.tenant", it)
			b.Set("_txc.route.stack", "_imap")
			b.Set("_txc.route.ingress", "imap")
			b.Set("_txc.route.hostname_verified", true)
			b.Set("_txc.route.to", "_imap/0")
			return b.String()
		}
	}
	// Print job. The ipp head dispatches a COMMITTED job (the document is
	// already in the CAS and owned by the tenant) into the tenant whose zone
	// the `ipp.<zone>` host named, stamping the slug in `_txc.ipp.tenant`
	// (trusted: resolved by the head from dns_zones / a verified hostname,
	// never client input). Propose a route into that tenant's `_ipp/0` — the
	// same sanctioned _sys→tenant pin as imap and dns. `@ipp.printer` is the
	// operation selector the stack reads; the head only accepts jobs for
	// tenants with an active `_ipp` stack, so a 404 here is a stack
	// deactivated between acceptance and delivery.
	if src.String() == "ipp" {
		if it := ippTenant.String(); it != "" {
			b := jsonx.NewObject()
			b.Set("_txc.route.tenant", it)
			b.Set("_txc.route.stack", "_ipp")
			b.Set("_txc.route.ingress", "ipp")
			b.Set("_txc.route.hostname_verified", true)
			b.Set("_txc.route.to", "_ipp/0")
			return b.String()
		}
	}
	// Calendar mutation. The calendar head dispatches a client mutation
	// (observe lane, after commit) or a policy question (answer lane, before
	// commit) into the account's tenant, stamping the slug in
	// `_txc.calendar.tenant` (trusted: the account row's tenant, never client
	// input). Propose a route into that tenant's `_calendar/0` — the same
	// sanctioned _sys→tenant pin as imap. The head only dispatches for
	// tenants with an active `_calendar` stack.
	if src.String() == "calendar" {
		if ct := calendarTenant.String(); ct != "" {
			b := jsonx.NewObject()
			b.Set("_txc.route.tenant", ct)
			b.Set("_txc.route.stack", "_calendar")
			b.Set("_txc.route.ingress", "calendar")
			b.Set("_txc.route.hostname_verified", true)
			b.Set("_txc.route.to", "_calendar/0")
			return b.String()
		}
	}
	// Contacts mutation: the contacts head, the same way, into `_contacts/0`.
	if src.String() == "contacts" {
		if ct := contactsTenant.String(); ct != "" {
			b := jsonx.NewObject()
			b.Set("_txc.route.tenant", ct)
			b.Set("_txc.route.stack", "_contacts")
			b.Set("_txc.route.ingress", "contacts")
			b.Set("_txc.route.hostname_verified", true)
			b.Set("_txc.route.to", "_contacts/0")
			return b.String()
		}
	}
	// A git push: the git head's two lanes (answer before the refs move,
	// observe after the reply), the same way, into `_git/0`.
	if src.String() == "git" {
		if gt := gitTenant.String(); gt != "" {
			b := jsonx.NewObject()
			b.Set("_txc.route.tenant", gt)
			b.Set("_txc.route.stack", "_git")
			b.Set("_txc.route.ingress", "git")
			b.Set("_txc.route.hostname_verified", true)
			b.Set("_txc.route.to", "_git/0")
			return b.String()
		}
	}
	// AI-gateway request. The llm inlet (web POST /v1/messages) resolves
	// the Host header against tenant_hostnames itself and stamps the
	// resolved slug in `_txc.llm.tenant` (trusted: chassis-stamped; the
	// client's bytes are confined to the `request` key). Propose a route
	// into that tenant's `_llm/0` — the same sanctioned _sys→tenant pin as
	// cron/room/scheduled. Both the request phase and the fire-and-forget
	// completion phase route here; rules distinguish them on `@llm.phase`.
	if src.String() == "llm" {
		if lt := llmTenant.String(); lt != "" {
			b := jsonx.NewObject()
			b.Set("_txc.route.tenant", lt)
			b.Set("_txc.route.stack", "_llm")
			b.Set("_txc.route.ingress", "llm")
			b.Set("_txc.route.hostname_verified", llmVerified.Bool())
			b.Set("_txc.route.to", "_llm/0")
			return b.String()
		}
	}
	target, hit, rerr := resolveForDetect(resolver, ingress.KeyFromEnvelope(string(in)))
	if rerr != nil {
		// Transient resolver failure (todo-route-resolution-404-under-load
		// fix 2): the hostname lookup ERRORED — we do not know whether it
		// routes, so falling through to the boot/1000 notfound would
		// mis-serve a real site as a 404. Shape an honest retryable 503
		// and halt — the same Go-shaped terminal response as static's
		// owned-prefix 404 and the admission gate's denials (this is
		// irreducible mechanism, not routable policy: no stack can answer
		// when routing itself is unavailable). `_txc.route.unavailable`
		// rides the envelope so the trace shows why.
		b := jsonx.NewObject()
		b.Set("_txc.route.unavailable", true)
		// The web-shaped body is for the web inlet only; another transport
		// reads `_txc.route.unavailable` itself (the TCP head closes).
		if src.String() == "http" {
			b.Set("_txc.web.res.status", 503)
			b.Set("_txc.web.res.headers.content-type.0", "text/plain; charset=utf-8")
			b.Set("_txc.web.res.headers.retry-after.0", "1")
			b.Set("_txc.web.res.body",
				base64.StdEncoding.EncodeToString([]byte("503 service unavailable\n")))
		}
		b.Set("_txc.halt", true)
		return b.String()
	}
	if !hit {
		return "{}"
	}
	b := jsonx.NewObject()
	b.Set("_txc.route.tenant", target.Tenant)
	b.Set("_txc.route.stack", target.Stack)
	b.Set("_txc.route.ingress", target.Ingress)
	b.Set("_txc.route.hostname_verified", target.Verified)
	b.Set("_txc.route.to", target.Stack+"/0")
	return b.String()
}

// errAwareResolver is the optional failure channel a Resolver may
// expose (DBResolver does): err non-nil means the lookup FAILED
// transiently — distinct from a miss, which stays (zero, false, nil).
type errAwareResolver interface {
	ResolveErr(key ingress.RouteKey) (ingress.RouteTarget, bool, error)
}

// resolveForDetect resolves with the error channel when the resolver
// offers one; plain Resolvers (YAML-only, test stubs) can never report
// a transient failure, so their misses pass through unchanged.
func resolveForDetect(resolver ingress.Resolver, key ingress.RouteKey) (ingress.RouteTarget, bool, error) {
	if er, ok := resolver.(errAwareResolver); ok {
		return er.ResolveErr(key)
	}
	t, ok := resolver.Resolve(key)
	return t, ok, nil
}

// nodeReadyBody is the txco://node/ready transform: the node's readiness
// as `_txc.node.*`, for a run pinned to `_sys`, and nothing for any other.
func nodeReadyBody(pinned string) string {
	if pinned != "" && pinned != tenants.SystemTenantSlug {
		return "{}"
	}
	names := []string{}
	for _, it := range ready.State() {
		names = append(names, it.Name)
	}
	b, _ := json.Marshal(map[string]any{"_txc": map[string]any{"node": map[string]any{
		"ready": len(names) == 0, "down": names,
	}}})
	return string(b)
}

// routeBody is the txco://route transform — the EXECUTE half of the
// boot pipeline (scope 100). It is pure mechanism: promote the inert
// `_txc.route.*` proposal into the active control keys the processor
// acts on. The route-or-not *decision* lives in the visible
// `WHEN @route.to != ""` gate on the boot/100 rule, not here — this
// op only runs once that gate has fired. The defensive empty-route
// return keeps it safe even if an operator edits the WHEN away.
//
// Faithful parity: emits exactly the `_txc.*` keys detect-tenant used
// to set directly, so tenant stacks and the trace see an unchanged
// envelope (modulo the intended extra boot/100 step). `_txc.tenant` is
// emitted only when the proposal carries one — the continuation route
// has none, so the pin stays `_sys` and txc-continuation/0 resolves
// under `_sys`. Parity keys are carried only when present in the
// proposal (continuation polls get just the goto, as before).
//
// The spent `_txc.route.*` proposal is NOT removed here (op output is
// merged, which can only add) — the chassis strips it when this op's
// `_txc.goto` is consumed (processor.advanceAfterScope, alongside the
// halt/goto strip), so the promoted keys above are the single surviving
// copy rather than a duplicate riding next to the inert proposal.
func routeBody(in []byte) string {
	fields := gjson.GetManyBytes(in,
		"_txc.route.to", "_txc.route.tenant", "_txc.tenant",
		"_txc.route.stack", "_txc.route.ingress", "_txc.route.hostname_verified")
	to := fields[0].String()
	if to == "" {
		return "{}"
	}
	b := jsonx.NewObject()
	b.Set("_txc.goto", to)
	// Tenant is ESTABLISHED once — at the _sys→concrete boot handoff — and may
	// only be re-affirmed afterward. A (tenant) op can re-run route to re-pin the
	// STACK for cross-stack dispatch, but it must NOT be able to SWITCH the tenant
	// via `SET @route.tenant=other`. route is the only path that can set
	// `_txc.tenant` (EMIT + untrusted op output are blocked).
	//
	// The "unestablished" current value is EITHER empty OR the system tenant:
	// dispatchEnvelope stamps `_txc.tenant=_sys` on every request before the boot
	// pipeline, so at boot/100 `cur` is "_sys", not "". Promoting from "" or `_sys`
	// is the one-way _sys→concrete handoff maybeRetenant relies on; a CONCRETE
	// `cur` that differs from the proposal is a switch attempt, so it's omitted and
	// the per-scope merge keeps the established value. (Allowing only cur=="" here
	// silently dropped the boot promotion and broke ALL tenant routing.)
	if tn := fields[1]; tn.Exists() && tn.String() != "" {
		if cur := fields[2].String(); cur == "" || cur == tenants.SystemTenantSlug || cur == tn.String() {
			b.Set("_txc.tenant", tn.String())
		}
	}
	if s := fields[3]; s.Exists() {
		b.Set("_txc.stack", s.String())
	}
	if ig := fields[4]; ig.Exists() {
		b.Set("_txc.ingress", ig.String())
	}
	if hv := fields[5]; hv.Exists() {
		b.Set("_txc.hostname_verified", hv.Bool())
	}
	return b.String()
}

// continuationResultBody is the txco://continuation-result transform: a
// poll/deferred-response for an existing run, reached via the
// `?_txc.continuation=<rcid>` short-circuit in detectTenantBody. It reads
// the run ONLY by the opaque rcid (a 128-bit capability — possession is
// authorization, the same trust model as the removed dedicated GET); no
// worker- or hostname-supplied tenant influences it. It returns an
// envelope shaped for the normal web response path (_txc.web.res.*):
// completed → the stored result's web response (the deferred page), or
// the JSON status doc when ?format=json; waiting/resumable → 202 +
// Retry-After; failed → 502; unknown → 404.
func continuationResultBody(ctx context.Context, runs *continuation.Runs, longPollMS int, in []byte) string {
	resp := func(status int, retryAfter, bodyJSON string) string {
		env := "{}"
		env, _ = sjson.Set(env, "_txc.web.res.status", status)
		env, _ = sjson.Set(env, "_txc.web.res.headers.content-type.0", "application/json")
		// The poll URL changes over time (202/404/502/200); never let a
		// shared or browser cache pin a transient answer.
		env, _ = sjson.Set(env, "_txc.web.res.headers.cache-control.0", "no-store")
		if retryAfter != "" {
			env, _ = sjson.Set(env, "_txc.web.res.headers.retry-after.0", retryAfter)
		}
		env, _ = sjson.Set(env, "_txc.web.res.body",
			base64.StdEncoding.EncodeToString([]byte(bodyJSON)))
		return env
	}
	statusDoc := func(rcid, state string) string {
		d := "{}"
		d, _ = sjson.Set(d, "continuation", rcid)
		d, _ = sjson.Set(d, "status", state)
		return d
	}

	rcid := gjson.GetBytes(in, "_txc.continuation").String()
	format := gjson.GetBytes(in, "_txc.web.req.url.query.format.0").String()
	if runs == nil || rcid == "" {
		return resp(404, "", `{"error":"unknown_continuation","reason":"empty_or_missing_rcid"}`)
	}

	runID, err := runs.ResolveRunContinuation(ctx, rcid)
	if err == continuation.ErrNotFound {
		// Two ways to land here: the rcid was never minted (typo,
		// stale link, bot probe) OR the run completed and the sweep
		// purged it past retention (continuation/sweep). We can't
		// distinguish them from disk state alone — the purge deletes
		// the rcid→runID lookup unconditionally — but we can give
		// the caller the rcid back + a hint they can grep with.
		hint := "unknown_or_expired"
		if !strings.HasPrefix(rcid, "rc_") {
			// Caller-side typo: real rcids always start with rc_.
			// Flag this distinctly so log grep separates malformed
			// inputs from purged runs.
			hint = "malformed_rcid"
		}
		bodyJSON, _ := json.Marshal(map[string]string{
			"error":  "unknown_continuation",
			"reason": hint,
			"rcid":   rcid,
		})
		return resp(404, "", string(bodyJSON))
	}
	if err != nil {
		return resp(500, "", `{"error":"lookup_failed"}`)
	}
	state, err := runs.RunState(ctx, runID)
	if err != nil {
		return resp(500, "", `{"error":"state failed"}`)
	}

	// Adaptive long-poll: rather than answering 202 immediately and
	// letting the client re-poll on a fixed grid, hold the JSON poll
	// open and re-derive state until it goes terminal or the budget
	// runs out. Browsers asking for the HTML wait page still get it
	// instantly — they only reach here via ?format=json. The wait is
	// bounded by the request deadline (the web inlet caps the request
	// at WebWriteTimeout), so a still-waiting run falls through to the
	// same 202 as before; longPollMS == 0 restores single-shot polls.
	if longPollMS > 0 && format == "json" &&
		(state == continuation.StateWaiting || state == continuation.StateResumable) {
		state = awaitTerminalState(ctx, runs, runID, state, longPollMS)
	}

	switch state {
	case continuation.StateCompleted:
		res, ok, _ := runs.ReadResult(ctx, runID)
		if !ok {
			return resp(500, "", `{"error":"result missing"}`)
		}
		if format == "json" {
			d := "{}"
			d, _ = sjson.Set(d, "continuation", rcid)
			d, _ = sjson.Set(d, "status", "completed")
			d, _ = sjson.SetRaw(d, "result", string(res))
			return resp(200, "", d)
		}
		// Deferred page: surface ONLY the stored result's web response
		// (status/headers/base64 body) — not the whole stored envelope —
		// so another run's fields/tenant never merge into this poll.
		if wr := gjson.GetBytes(res, "_txc.web.res"); wr.Exists() {
			env := "{}"
			env, _ = sjson.SetRaw(env, "_txc.web.res", wr.Raw)
			// The result is fetched via an unguessable one-shot poll
			// handle, not a stable resource — keep it out of shared
			// caches. Set-if-absent: if the app's pipeline deliberately
			// set its own Cache-Control, that intent wins.
			if !gjson.Get(env, "_txc.web.res.headers.cache-control.0").Exists() {
				env, _ = sjson.Set(env, "_txc.web.res.headers.cache-control.0", "no-store")
			}
			// A body sent by reference (txco://blob/send, txco://drive/send)
			// comes along. The run stored it, so its tenant was checked when
			// it was made; a drive file's reference names its tenant itself.
			if s, ok := blob.SentFrom(string(res)); ok {
				env, _ = sjson.Set(env, blob.SentPath, s.String())
			} else if s, ok := chdrive.SentFrom(string(res)); ok {
				env, _ = sjson.Set(env, chdrive.SentPath, s.String())
			}
			return env
		}
		// Completed run with no web response (non-HTTP result): return
		// the raw result as the JSON body.
		return resp(200, "", string(res))
	case continuation.StateWaiting, continuation.StateResumable:
		// Content negotiation: a browser (Accept: text/html, not
		// ?format=json) gets the branded Svelte waiting page; everything
		// else (curl, the page's own fetch poll, ?format=json) gets the
		// JSON 202. No `Refresh` response header: the page owns refresh
		// (smooth fetch poll + a <noscript> meta-refresh fallback); a
		// server Refresh header would hard-reload and fight the JS
		// poller. Retry-After stays (semantic; harmless to browsers).
		accept := gjson.GetBytes(in, "_txc.web.req.headers.Accept.0").String()
		if format != "json" && strings.Contains(accept, "text/html") {
			page, _ := continuationui.WaitPage()
			env := "{}"
			env, _ = sjson.Set(env, "_txc.web.res.status", 202)
			env, _ = sjson.Set(env, "_txc.web.res.headers.content-type.0", "text/html; charset=utf-8")
			env, _ = sjson.Set(env, "_txc.web.res.headers.cache-control.0", "no-store")
			env, _ = sjson.Set(env, "_txc.web.res.headers.retry-after.0", "3")
			env, _ = sjson.Set(env, "_txc.web.res.body", base64.StdEncoding.EncodeToString(page))
			return env
		}
		return resp(202, "3", statusDoc(rcid, state))
	case continuation.StateFailed:
		return resp(502, "", statusDoc(rcid, "failed"))
	default:
		return resp(500, "", `{"error":"unknown state"}`)
	}
}

// awaitTerminalState holds a continuation JSON poll open, re-deriving
// run state on a ~1s cadence until it reaches a terminal state
// (completed/failed) or the budget expires. The budget is the smaller
// of the configured cap and the request's own deadline minus 1.5s, so
// we always return in time for the caller to emit a clean 202 before
// the web inlet's WebWriteTimeout kills the request context. ctx
// cancellation (client disconnect / shutdown) returns immediately. On
// a transient RunState error it returns the last known state so the
// caller falls through to the normal 202 and the client re-polls.
func awaitTerminalState(ctx context.Context, runs *continuation.Runs, runID, state string, maxMS int) string {
	budget := time.Duration(maxMS) * time.Millisecond
	if dl, ok := ctx.Deadline(); ok {
		if d := time.Until(dl) - 1500*time.Millisecond; d < budget {
			budget = d
		}
	}
	if budget <= 0 {
		return state
	}

	deadline := time.After(budget)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return state
		case <-deadline:
			return state
		case <-ticker.C:
			s, err := runs.RunState(ctx, runID)
			if err != nil {
				return state
			}
			state = s
			if state == continuation.StateCompleted || state == continuation.StateFailed {
				return state
			}
		}
	}
}

// staticResultBody is the txco://static transform: pure mechanism, and
// pure in-memory — the Index holds the bytes, so this never touches the
// filesystem on the request path. boot/50 EXECs it unconditionally; the
// gate IS the index. It resolves the request path layered against the
// routed stack's FILES (the inert _txc.route.stack proposal from
// detect-tenant@0, available at scope 50), then chassis-wide, then the
// embedded default.
//
//   - exact file → 200 (+ strong ETag, or 304 on If-None-Match match),
//     halt;
//   - an indexed file whose bytes the store did not give back in time, or
//     at all (anything but "not found") → 503 + Retry-After, no-store,
//     halt. The file exists, so the request must not fall through to the
//     app's not-found: a 404 for an asset that is there breaks the page,
//     and a browser may keep it (2026-10-18, a hung R2 read);
//   - no file but under a static-owned directory prefix (e.g. an
//     `assets/` dir exists) → 404, no-store, halt — static owns that
//     subtree, the request must NOT fall through to the app;
//   - otherwise → "{}" (no _txc.web.res, no halt) so the request keeps
//     flowing through scope 100 (route) / 1000 (404) as before.
//
// Only GET and HEAD are static's: any other method falls through "{}" to
// the stack, so a POST to /login reaches the app instead of login.html. A
// request with no method (an internal caller) counts as GET. A path with a
// "_"-prefixed segment is private unless its layer marks it public; Lookup
// enforces that, and falls through on a private path without leaking it.
//
// Admission: static answers at scope 50, before route@100 hands the request to
// its tenant, and the processor checks admission only at that handoff. So
// whenever static is about to answer a request routed to a tenant, it asks
// adm first, and a denied tenant gets the same transport-neutral denial the
// handoff would have given it (402 or 403, with its reason) instead of the
// file. Without this a suspended or out-of-credit tenant's FILES/ kept
// answering 200 while its rules answered 402 (seen on the hosted fleet
// 2026-12-10). The check is on every answer static gives for that hostname,
// the chassis-wide and embedded layers included, and before any bytes are
// read. Requests static passes through are left to the handoff. Only the
// suspend/disable decision is applied here; a tenant's rate and concurrency
// limits still count only the requests that reach its stack. adm may be nil.
func staticResultBody(ctx context.Context, ix *static.Index, fcas filecas.Store, adm admission.Provider, in []byte) string {
	if m := gjson.GetBytes(in, "_txc.web.req.method").String(); m != "" && m != http.MethodGet && m != http.MethodHead {
		return "{}"
	}
	reqPath := gjson.GetBytes(in, "_txc.web.req.url.path").String()
	stack := gjson.GetBytes(in, "_txc.route.stack").String()
	tenant := gjson.GetBytes(in, "_txc.route.tenant").String()

	// A markdown inlet (`<stack>/_markdown`, entered by negotiation) serves
	// .md files only. Anywhere else a .md path the stack lacks may be its
	// markdown inlet's: the URL an HTML answer advertises (Link
	// rel=alternate) serves whatever the request's Accept says.
	var r static.Result
	if static.IsMarkdownStack(stack) {
		r = ix.LookupMarkdown(tenant, stack, reqPath)
	} else {
		r = ix.Lookup(tenant, stack, reqPath)
		if !r.Found && stack != "" && strings.HasSuffix(reqPath, ".md") {
			if md := ix.MarkdownFile(tenant, stack+"/"+static.MarkdownInlet, reqPath); md.Found {
				r = md
			}
		}
	}

	// Terminal helper: every static answer halts the pipeline (same
	// mechanism _sys/boot/1000/notfound.txcl relies on).
	halt := func(env string) string {
		env, _ = sjson.Set(env, "_txc.halt", true)
		return env
	}

	// A denied tenant gets its denial, not the file (see the doc comment).
	// MarkDenied names the tenant, so the usage record of the refusal is the
	// tenant's own, at no fuel, as a refusal at the handoff is.
	if (r.Found || r.Owned) && adm != nil && tenant != "" {
		if d := adm.Decide(tenant); !d.Admit {
			return halt(admission.MarkDenied("{}", d, tenant))
		}
	}

	// Cache policy: HTML is the entry point that references content-hashed assets, so
	// it must revalidate — otherwise a deploy's new HTML (and thus the new asset URLs)
	// isn't picked up until the cache lapses. `max-age=0, must-revalidate` makes the
	// browser check every time; the strong ETag makes that check a cheap 304. Other
	// assets stay cacheable for an hour, or a year when their layer marks them
	// immutable (content-hashed names, which change whenever the bytes do).
	cacheControl := "public, max-age=3600"
	switch {
	case strings.HasPrefix(r.Ctype, "text/html"), strings.HasPrefix(r.Ctype, "text/markdown"):
		// Markdown is the same page in another form, so it revalidates too.
		cacheControl = "max-age=0, must-revalidate"
	case r.Immutable:
		cacheControl = "public, max-age=31536000, immutable"
	}

	// Conditional GET applies to any Found result (inline or CAS) and is
	// checked before fetching bytes — a 304 never touches the CAS/LRU.
	if r.Found {
		if ifNoneMatches(in, r.ETag) {
			env := "{}"
			env, _ = sjson.Set(env, "_txc.web.res.status", 304)
			env, _ = sjson.Set(env, "_txc.web.res.headers.etag.0", r.ETag)
			env, _ = sjson.Set(env, "_txc.web.res.headers.cache-control.0", cacheControl)
			return halt(env)
		}
	}

	serve := func(body []byte) string {
		env := "{}"
		env, _ = sjson.Set(env, "_txc.web.res.status", 200)
		env, _ = sjson.Set(env, "_txc.web.res.headers.content-type.0", r.Ctype)
		env, _ = sjson.Set(env, "_txc.web.res.headers.cache-control.0", cacheControl)
		env, _ = sjson.Set(env, "_txc.web.res.headers.etag.0", r.ETag)
		env, _ = sjson.Set(env, "_txc.web.res.body", base64.StdEncoding.EncodeToString(body))
		return halt(env)
	}

	switch {
	case r.Found && r.Hash != "":
		// Tenant CAS entry: resolve bytes lazily by content hash. A nil store
		// or an object the store doesn't have falls through "{}" rather than
		// hard-failing the page — the metadata index can briefly lead the
		// CAS. Any other failure (a timeout, the store down) is the store's,
		// not the file's: 503, which nothing should keep.
		if fcas == nil {
			return "{}"
		}
		start := time.Now()
		body, err := fcas.Get(ctx, r.Hash)
		switch {
		case err == nil:
			return serve(body)
		case errors.Is(err, filecas.ErrNotFound):
			return "{}"
		}
		emitStaticUnavailable(ctx, stack, r.Hash, err, time.Since(start))
		env := "{}"
		env, _ = sjson.Set(env, "_txc.web.res.status", 503)
		env, _ = sjson.Set(env, "_txc.web.res.headers.content-type.0", "text/plain; charset=utf-8")
		env, _ = sjson.Set(env, "_txc.web.res.headers.cache-control.0", "no-store")
		env, _ = sjson.Set(env, "_txc.web.res.headers.retry-after.0", "1")
		env, _ = sjson.Set(env, "_txc.web.res.body",
			base64.StdEncoding.EncodeToString([]byte("503 the file could not be read in time; try again\n")))
		return halt(env)
	case r.Found:
		// Inline (operator) layer — bytes are already in the index.
		return serve(r.Body)
	case r.Owned:
		// The directory prefix is static's; don't let the app see it. Never
		// kept: an asset that is missing now may be there on the next try
		// (a deploy in flight), and a remembered 404 breaks the page.
		env := "{}"
		env, _ = sjson.Set(env, "_txc.web.res.status", 404)
		env, _ = sjson.Set(env, "_txc.web.res.headers.content-type.0", "text/plain; charset=utf-8")
		env, _ = sjson.Set(env, "_txc.web.res.headers.cache-control.0", "no-store")
		env, _ = sjson.Set(env, "_txc.web.res.body",
			base64.StdEncoding.EncodeToString([]byte("404 not found\n")))
		return halt(env)
	default:
		return "{}"
	}
}

// emitStaticUnavailable records a static read that did not come back on the
// trace timeline: the stack, a short content hash, whether it ran out of
// time, how many attempts and how long. Never the path's query or the bytes.
func emitStaticUnavailable(ctx context.Context, stack, hash string, err error, took time.Duration) {
	tr := trace.FromContext(ctx)
	if tr == nil {
		return
	}
	fields := map[string]any{
		"stack":       stack,
		"hash":        shortHash(hash),
		"attempts":    1,
		"timeout":     errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled),
		"duration_ms": took.Milliseconds(),
	}
	var re *staticReadError
	if errors.As(err, &re) {
		fields["attempts"], fields["timeout"] = re.Attempts, re.Timeout
	}
	tr.Event(trace.TimelineEvent{Ts: time.Now(), Event: "static.unavailable", Fields: fields})
}

// ifNoneMatches reports whether the request's If-None-Match names etag (a
// quoted strong ETag). Every value of the header counts, and every entry of
// a list in each. The comparison is weak, as RFC 9110 requires, so a `W/`
// tag (what a compressing proxy may turn a strong one into) still matches.
func ifNoneMatches(in []byte, etag string) bool {
	var vals []string
	gjson.GetBytes(in, "_txc.web.req.headers.If-None-Match").ForEach(func(_, v gjson.Result) bool {
		vals = append(vals, v.String())
		return true
	})
	if len(vals) == 0 {
		return false
	}
	return chdrive.NoneMatch(strings.Join(vals, ", "), strings.Trim(etag, `"`))
}

func dispatchEnvelope(raw, missAction string) (string, string) {
	// reject mode hard-404s unrouted ingress without the boot pipeline —
	// but only for HTTP. A non-HTTP source (the cron system tick, tcp,
	// lmtp) has no business getting a web 404, so it falls through into the
	// boot pipeline (whose scope-1000 notfound is likewise HTTP-gated) and
	// halts quietly instead of emitting a web-shaped 404 for a non-web
	// transport.
	if missAction == "reject" && gjson.Get(raw, "_txc.src").String() == "http" {
		return raw, stageNoRoute
	}
	raw = ingress.StampEnvelope(raw, ingress.RouteTarget{
		Tenant:   tenants.SystemTenantSlug,
		Stack:    "boot",
		Ingress:  "ingress",
		Verified: false,
	})
	return raw, defaultEntryStage
}

// emitNoRouteResponse writes a synthetic HTTP 404 response directly
// to the envelope's ResCh, bypassing the processor. The envelope is
// shaped to match what stack-emitted responses look like
// (_txc.web.res.status, _txc.web.res.headers.content-type.0,
// _txc.web.res.body) so the web inlet's response-writer renders it
// the same way it renders any other response — see
// chassis/server/personality/web/response.go.
//
// The client-facing body is intentionally minimal — same shape as
// `http.NotFound`. Internal context (the request's Host header, the
// chassis flag, etc.) goes to the chassis log via the caller, not
// the response, so we don't leak routing config to arbitrary HTTP
// clients.
//
// Used when `--ingress-miss-action=reject` is set and no
// tenant_hostnames row matches the incoming request.
func emitNoRouteResponse(envelope *event.Envelope) {
	raw := envelope.Payload.Raw
	if raw == "" {
		raw = "{}"
	}
	raw, _ = sjson.Set(raw, "_txc.web.res.status", 404)
	raw, _ = sjson.Set(raw, "_txc.web.res.headers.content-type.0", "text/plain; charset=utf-8")
	raw, _ = sjson.Set(raw, "_txc.web.res.body",
		base64.StdEncoding.EncodeToString([]byte("404 not found\n")))

	respond(envelope, event.Payload{Raw: raw, Type: event.JSON})
}

// emitDrainResponse answers an envelope with a 503 "draining" response
// while the node is bleeding out of its load balancer (SIGUSR1). Like
// emitNoRouteResponse it bypasses the processor and shapes the envelope
// so the web inlet renders it the same way it renders any stack-emitted
// response (admission.DrainResponse sets _txc.web.res.* + Retry-After).
func emitDrainResponse(envelope *event.Envelope) {
	raw := envelope.Payload.Raw
	if raw == "" {
		raw = "{}"
	}
	raw = admission.DrainResponse(raw)
	respond(envelope, event.Payload{Raw: raw, Type: event.JSON})
}

// respond delivers a chassis-built payload (no-route 404, drain 503) to
// the inlet: as an unrouted DispatchResult on ResultCh when the inlet
// asked for the trusted outcome, else on ResCh. Drops it if the caller
// already gave up.
func respond(envelope *event.Envelope, p event.Payload) {
	if envelope.ResultCh != nil {
		select {
		case envelope.ResultCh <- event.DispatchResult{Payload: p}:
		case <-envelope.Ctx.Done():
		}
		return
	}
	select {
	case envelope.ResCh <- p:
	case <-envelope.Ctx.Done():
	}
}

// runPipeline dispatches the processor and, when capture is set, tees
// the final response so the caller learns the response bytes (for
// usage sizing + the resolved `_txc.tenant`, which the pipeline pins in
// context and never writes back to the inlet envelope). The tee adds a
// goroutine + buffered channel per request; when neither tracing nor
// usage needs the payload (capture=false, the production default with
// both off) we skip it entirely and hand the inlet's ResCh straight to
// the processor — zero overhead, the original behavior.
// abortAnswerWait bounds the delivery of an aborted run's answer to the
// inlet that is still waiting for it: an abort cancels the run, not the
// request, so the relay that would stop at a cancelled context delivers
// anyway — for this long, in case the client left in the meantime.
const abortAnswerWait = 2 * time.Second

func runPipeline(
	ctx context.Context,
	pu *processor.Unit,
	envelope *event.Envelope,
	raw, stage string,
	capture bool,
) (finalPayload []byte, fuelUsed int64, err error) {
	if !capture {
		return nil, 0, pu.Run(ctx, raw, stage, envelope.ResCh)
	}

	teeCh := make(chan event.Payload, 1)
	teeDone := make(chan struct{})
	// answered is whether the run has given its inlet anything. Written by
	// relay only: in the tee goroutine while the run goes, and here once
	// that goroutine is done.
	answered := false
	// Forward every payload from the processor to the inlet's ResCh
	// until teeCh closes. A non-streaming request sends exactly one
	// payload (one iteration, then close) — behavior-identical to the
	// previous single-receive form. A streamed response sends
	// StreamHead + N×StreamChunk + StreamEnd; we relay them all and
	// capture the head (or the lone JSON payload) as finalPayload for
	// usage sizing + the resolved _txc.tenant. Raw chunk bytes are not
	// captured (streamed-body sizing is out of scope for v0 usage).
	relay := func(p event.Payload) {
		answered = true
		if p.Type != event.StreamChunk {
			// Read fuel BEFORE strip so the meter survives the
			// cleanup, then strip the chassis-internal budget
			// fields so the client never sees them. finalPayload
			// captures the post-strip bytes so BytesOut on the
			// usage line reflects what the inlet actually wrote.
			fuelUsed = processor.FuelUsedFromEnvelope(p.Raw)
			p.Raw = processor.StripBudgetFromOutbound(p.Raw)
			finalPayload = []byte(p.Raw)
		}
		if envelope.ResCh == nil {
			// ResultCh inlet: the bus loop answers once, after the
			// run, with the captured payload (see respond/DispatchResult).
			return
		}
		// An abort cancels the run, not the request: its client is
		// still waiting, so the processor's answer (503, the code) is
		// delivered with a bound, where a client that went away or a
		// deadline leaves nobody to deliver to.
		if _, aborted := processor.AbortCause(ctx); aborted {
			select {
			case envelope.ResCh <- p:
			case <-time.After(abortAnswerWait):
			}
			return
		}
		select {
		case envelope.ResCh <- p:
		case <-ctx.Done():
			// Nobody is waiting; the answer still counts (it names
			// the tenant the trace is filed under) if it is taken now.
			select {
			case envelope.ResCh <- p:
			default:
			}
		}
	}
	go func() {
		defer close(teeDone)
		for {
			select {
			case p, ok := <-teeCh:
				if !ok {
					return
				}
				relay(p)
			case <-ctx.Done():
				// The run's context ended. The processor sends its answer
				// on the way out and Run closes the channel right after:
				// relay until then, so the final payload (the tenant, the
				// size) is captured for the trace and the usage line, and
				// an aborted run's client gets its answer.
				for p := range teeCh {
					relay(p)
				}
				return
			}
		}
	}()

	err = pu.Run(ctx, raw, stage, teeCh)
	close(teeCh)
	<-teeDone
	// A RUN THAT FAILED WITHOUT ANSWERING. Run answers its inlet itself on
	// the ends it knows (a cancel, an abort, the fuel or the hops spent).
	// Any other error it returns bare: until 2026-12-13 nothing was then
	// sent to the inlet at all. A web client waited out its own timeout, a
	// scheduled event waited its minute and was marked failed, and the
	// trace, whose tenant is read from the final payload, was filed under
	// no tenant, where nobody looked for it. Found when a run died of a
	// closed rules mirror: its client heard nothing for 110 seconds. So the
	// inlet is answered here, with a code, a 500 and the run's tenant.
	if err != nil && !answered {
		relay(event.Payload{Raw: failedRunPayload(processor.ObservedTenant(ctx), envelope.Rid), Type: event.ErrorStr})
	}
	return finalPayload, fuelUsed, err
}

// failedRunPayload is what a run that failed without answering tells its
// inlet: the code, a web status for a response writer, the request's id to
// find its trace by, and the tenant the run was pinned to so the trace and
// the usage line are filed under it. The error's own words stay in the
// trace and the log: they are the chassis's, not the client's.
func failedRunPayload(tenant, rid string) string {
	doc := map[string]any{
		"err": "failed",
		"error": map[string]string{
			"code":    "txco_run_failed",
			"message": "the run failed before it answered; its trace says why",
			"rid":     rid,
		},
		"_txc": map[string]any{"web": map[string]any{"res": map[string]any{"status": 500}}},
	}
	if tenant != "" {
		doc["_txc"].(map[string]any)["tenant"] = tenant
	}
	b, _ := json.Marshal(doc)
	return string(b)
}

// runWithTrace dispatches the processor through runPipeline and, when
// tracing is enabled, records the request to the trace sink. The tee
// now lives in runPipeline rather than here: usage logging and tenant
// telemetry need the final payload in production where the trace sink
// is NoopSink, so the capture decision is `tracing OR usage OR
// telemetry`, not `tracing` alone. The captured final payload is
// returned so the bus loop can size the response, read the resolved
// tenant for the usage event, and hand metric intents to the telemetry
// processor.
func runWithTrace(
	ctx context.Context,
	pu *processor.Unit,
	sink trace.Sink,
	envelope *event.Envelope,
	raw, stage string,
	usageEnabled bool,
	telemetryEnabled bool,
) (finalPayload []byte, fuelUsed int64, err error) {
	_, isNoop := sink.(trace.NoopSink)
	capture := !isNoop || usageEnabled || telemetryEnabled || envelope.ResultCh != nil

	if isNoop {
		return runPipeline(ctx, pu, envelope, raw, stage, capture)
	}

	// The secrets an op issues this request (credential/create's password)
	// are noted on ctx and scrubbed from every trace record of it — steps
	// and the final payload alike — by the wrapper below.
	ctx = processor.WithIssuedSecrets(ctx)
	tracer := sink.Begin(trace.RequestInfo{
		RID:       envelope.Rid,
		Src:       envelope.Src,
		Tenant:    gjson.Get(raw, "_txc.tenant").String(),
		Principal: processor.PrincipalScope(ctx),
		Stack:     stage,
		StartedAt: time.Now(),
		Payload:   []byte(raw),
	})
	tracer = processor.ScrubbingTracer(ctx, tracer)
	trace.EmitTags(tracer, runTags(envelope.Src, raw))
	ctx = trace.WithContext(ctx, tracer)

	finalPayload, fuelUsed, err = runPipeline(ctx, pu, envelope, raw, stage, capture)

	status := "ok"
	reason := ""
	if err != nil {
		status = "error"
		// The pipeline error is the request-level "why". processor.Run
		// enriches the abandon/halt error with the stalled op (e.g.
		// "canceled while running test-stack/50 mcp+https://…"), so this
		// one line answers "why is it an error?" at the top of the trace.
		reason = err.Error()
		// A run somebody aborted is recorded as that, not as an error of
		// the stack's: the reason already names who asked.
		if _, aborted := processor.AbortCause(ctx); aborted {
			status = "aborted"
		}
	}
	// Surface the per-request usage primitives (fuel, response size, resolved
	// tenant) into the trace via the shared request.usage event so the admin
	// detail view + tenant-scoping read them. Uses the authoritative fuelUsed
	// return value (not the strippable _txc.fuel_used); the resolved tenant
	// (not the `_sys` entry tenant) comes from the final envelope. Rides the
	// generic timeline Event, written in every mode.
	trace.EmitUsage(tracer, fuelUsed, len(finalPayload)+sentBytes(string(finalPayload)), processor.TenantFromEnvelope(string(finalPayload)))
	tracer.End(status, reason, finalPayload)
	return finalPayload, fuelUsed, err
}

type controller interface {
	Start()
	Stop()
}

// idle is the controller of a personality this node does not run.
type idle struct{}

func (idle) Start() {}
func (idle) Stop()  {}

// personalityOn reports whether name is one of the comma-separated
// personalities, by whole name.
func personalityOn(personalities, name string) bool {
	for _, p := range strings.Split(personalities, ",") {
		if strings.TrimSpace(p) == name {
			return true
		}
	}
	return false
}

// surfaceRelayWanted says whether this node opens the relay of shared
// screens named by --surface-relay: only with the websocket personality,
// whose sessions are a share's ends, and then only over a shared KV
// store, where the directory of shares is; without one the flag is a
// misconfiguration.
func surfaceRelayWanted(relay, personalities string, kvShared bool) (bool, error) {
	switch {
	case relay == "", !personalityOn(personalities, "websocket"):
		return false, nil
	case !kvShared:
		return false, fmt.Errorf("--surface-relay=%s needs a shared --kvstore (redis); the directory of shares cannot live in a node-local store", relay)
	}
	return true, nil
}

// Deps is everything app.go opens before the personalities start: the
// tenant KV, the runtime and auth databases, the dbcache mirror, the
// secrets resolver and one handle per store. A nil store means "this
// node opened none": its ops answer disabled and its controller (if it
// has one) is not started, exactly as before this struct existed. New
// stores are one field here, not one more positional parameter.
type Deps struct {
	KV        store.Store
	RuntimeDB *sql.DB
	AuthDB    *sql.DB
	Dbc       *dbcache.DbCache
	Secrets   *secrets.Resolver

	Scheduled *scheduled.Store
	Source    *chsource.Store
	IMAP      *chimap.Store
	Calendar  *chcal.Store
	Contacts  *chcon.Store
	Workspace *workspace.Store
	Attach    *attached.Store // codes and credentials of machines that dialed in (chassis/attached)
	Notebook  *chnotebook.Store
	Drive     *chdrive.Store
	IPP       *chipp.Store
	Identity  *authn.Store
	State     *chstate.Store
	// Git is the repository index (chassis/gitstore); the objects' content
	// is in the filecas store. nil ⇒ the git head is off and txco://repo/*
	// answer txco_repo_disabled.
	Git *gitstore.Store
}

func Start(ctx context.Context, conf config.Config, logger *zap.Logger, deps Deps) (modCtx context.Context, stop func(reason string), err error) {
	// Local names for the rest of this (long) function; the body reads
	// exactly as it did when these were parameters.
	kv := deps.KV
	runtimeDB, authDB := deps.RuntimeDB, deps.AuthDB
	dbc := deps.Dbc
	secretsResolver := deps.Secrets
	scheduledStore := deps.Scheduled
	sourceStore := deps.Source
	imapStore := deps.IMAP
	calendarStore := deps.Calendar
	contactsStore := deps.Contacts
	workspaceStore := deps.Workspace
	notebookStore := deps.Notebook
	driveStore := deps.Drive
	ippStore := deps.IPP
	identityStore := deps.Identity
	stateStore := deps.State

	ctx, cancel := context.WithCancel(ctx)

	// Setup Metrics Collection
	mc := metrics.New(ctx, conf, logger)

	// Setup Registry
	reg := registry.New(conf, logger)

	// Load the ingress resolver. YAML entries always win for backward
	// compatibility; on a miss the DB resolver is consulted against the
	// dbcache mirror (hostname → (tenant_slug, stack) via
	// tenant_hostnames). A configured-but-broken YAML is a startup
	// error — fail loudly rather than silently dropping ingress
	// routing.
	yamlResolver, err := ingress.LoadResolverFromFile(
		conf.IngressConfigPath,
		ingress.WithDefaultMailHosts(conf.LMTPDefaultHosts),
	)
	if err != nil {
		cancel()
		return ctx, nil, err
	}
	if yamlResolver != nil {
		logger.Info("ingress router loaded", zap.String("path", conf.IngressConfigPath))
	}
	// dbc.Snapshot (not dbc.Db): Reload() swaps the mirror handle, so a
	// captured pointer would only ever see boot-time hostname rows —
	// post-boot binds/mints (operator or auto-minted) would 404 until
	// restart. Snapshot returns the live handle per request.
	resolver := ingress.NewDBResolverFunc(yamlResolver, dbc.Snapshot, logger, conf.RequireHostnameVerification)

	// Host→stack route cache (todo-route-resolution-404-under-load
	// fix 1): the per-request hostname lookup becomes an O(1) read of an
	// in-process map rebuilt on every dbcache reload, so the data-plane
	// hot path never queues on the mirror's single :memory: connection.
	// Completeness rides the mirror's own contract — every
	// tenant_hostnames mutation (admin write or fleet control event)
	// funnels through a reload. Rebuild failure keeps the previous map
	// serving (or, before the first successful build, the resolver's
	// per-request SQL fallback).
	if dbc != nil {
		hostRoutes := ingress.NewHostRouteCache()
		if rerr := hostRoutes.Rebuild(dbc.Snapshot()); rerr != nil {
			logger.Warn("host route cache initial build failed",
				zap.String("err", rerr.Error()))
		}
		prevOnReload := dbc.OnReload
		dbc.OnReload = func(db *sql.DB) error {
			var perr error
			if prevOnReload != nil {
				perr = prevOnReload(db)
			}
			if rerr := hostRoutes.Rebuild(db); rerr != nil {
				logger.Warn("host route cache reload failed",
					zap.String("err", rerr.Error()))
			}
			return perr
		}
		resolver.SetHostRouteCache(hostRoutes)
	}

	// Redact/omit registry: per-(tenant, stack) lists harvested from
	// every rule's WITH clause. The trace sink consults it on the
	// worker thread to mask or delete configured paths before they
	// land on disk. Built once at startup; rebuilt on every dbcache
	// reload via the OnReload chain below (so `txco apply` picks up
	// hint changes without a chassis restart).
	redactReg := newRedactRegistry(logger)
	if dbc != nil {
		if rerr := redactReg.Rebuild(dbc.Snapshot()); rerr != nil {
			logger.Warn("redact registry initial build failed",
				zap.String("err", rerr.Error()))
		}
		prevOnReload := dbc.OnReload
		dbc.OnReload = func(db *sql.DB) error {
			var perr error
			if prevOnReload != nil {
				perr = prevOnReload(db)
			}
			if rerr := redactReg.Rebuild(db); rerr != nil {
				logger.Warn("redact registry reload failed",
					zap.String("err", rerr.Error()))
			}
			return perr
		}
	}

	// Per-tenant admission state (tenant_runtime_state): an in-memory
	// snapshot read on the request path, rebuilt on every dbcache reload
	// via the OnReload chain (so an operator edit or a fleet-sync
	// entitlement.updated apply takes effect without a restart). Inert
	// until a row denies a tenant — a tenant with no row is admitted.
	admissionProv := admission.NewSQLiteProvider(logger)
	if dbc != nil {
		if rerr := admissionProv.Rebuild(dbc.Snapshot()); rerr != nil {
			logger.Warn("admission provider initial build failed",
				zap.String("err", rerr.Error()))
		}
		prevOnReload := dbc.OnReload
		dbc.OnReload = func(db *sql.DB) error {
			var perr error
			if prevOnReload != nil {
				perr = prevOnReload(db)
			}
			if rerr := admissionProv.Rebuild(db); rerr != nil {
				logger.Warn("admission provider reload failed",
					zap.String("err", rerr.Error()))
			}
			return perr
		}
	}

	// Load the trace sink. NoopSink (mode=off) is the zero-cost default.
	// FileSink writes the per-request artifact tree; failure to create
	// the trace dir is a startup error. When --trace-async is set, the
	// FileSink gets wrapped so the request path doesn't block on disk
	// I/O — events queue through a worker goroutine that drains on
	// shutdown.
	//
	// Redaction is applied BELOW the AsyncSink layer (so it runs on
	// the async worker, off the request hot path) and ABOVE the file
	// sink (so the masked bytes are what hit disk). When async is off,
	// redaction wraps the file sink directly and runs on the request
	// goroutine just before the disk write.
	var traceSink trace.Sink = trace.NoopSink{}
	if mode := trace.ParseMode(conf.TraceMode); mode != trace.ModeOff {
		// mode!=off ⇒ build the configured backend (default "file"; an
		// out-of-tree shipper self-registers and is selected by
		// --trace-store). mode=off keeps the zero-cost NoopSink and
		// constructs nothing.
		base, berr := trace.Open(conf.TraceStore, trace.StoreConfig{Dir: conf.TraceDir, Mode: mode})
		if berr != nil {
			cancel()
			return ctx, nil, berr
		}
		if conf.TraceNoScrub {
			base = trace.NewHintOnlySink(base, redactReg.Hints)
			logger.Warn("trace scrubbing is off (--trace-no-scrub): credentials and raw mail are being written to traces")
		} else {
			base = trace.NewRedactingSink(base, redactReg.Hints)
		}
		if conf.TraceAsync {
			traceSink = trace.NewAsyncSink(base, trace.AsyncOpts{
				BufferSize:   conf.TraceBufferSize,
				BodyCapBytes: conf.TraceBodyCapBytes,
				NoScrub:      conf.TraceNoScrub,
			})
			logger.Info("trace sink loaded",
				zap.String("store", conf.TraceStore),
				zap.String("dir", conf.TraceDir),
				zap.String("mode", string(mode)),
				zap.Bool("async", true),
				zap.Int("buffer_size", conf.TraceBufferSize),
				zap.Int("body_cap_bytes", conf.TraceBodyCapBytes))
		} else {
			traceSink = base
			logger.Info("trace sink loaded",
				zap.String("store", conf.TraceStore),
				zap.String("dir", conf.TraceDir),
				zap.String("mode", string(mode)),
				zap.Bool("async", false))
		}
		if strings.TrimSpace(conf.TraceSample) != "" {
			every, serr := trace.ParseSample(conf.TraceSample)
			if serr != nil {
				cancel()
				return ctx, nil, serr
			}
			traceSink = trace.NewSampleSink(traceSink, every)
			logger.Info("traces sampled", zap.Any("one_in", every))
		}
	}

	// Usage sink. On by default — every completed request is folded
	// into a structured "usage" log line through the existing logger
	// (the bundled default); --usage-enabled=false opts out for the
	// zero-cost path (nil sink, no response tee). The Sink interface
	// lets a file/Kafka/OTEL transport drop in later without touching
	// the bus loop.
	var usageSink usage.Sink
	if conf.UsageEnabled {
		// Epoch is a dedicated per-boot mint, NOT conf.ServerId: an
		// out-of-tree cumulative sink keys its counters on the epoch as a
		// reset boundary, and conf.ServerId (--sid) is a pinnable knob, so
		// reusing it could collide a fresh-from-zero local store with a
		// prior cumulative and undercount. A fresh mint per boot guarantees
		// a new series every boot. sid is logged for correlation.
		usageEpoch := hxid.New().String()
		s, uerr := usage.Open(conf.UsageSink, usage.SinkConfig{
			Epoch:   usageEpoch,
			NodeID:  resolveUsageNodeID(conf.Fqdn),
			DataDir: conf.DbRoot,
			Logger:  logger,
		})
		if uerr != nil {
			cancel()
			return ctx, nil, uerr
		}
		usageSink = s
		logger.Info("usage sink loaded",
			zap.String("sink", usageSink.Name()),
			zap.String("epoch", usageEpoch),
			zap.String("sid", conf.ServerId))
	}

	// Allowances (txco://allowance/*): a tenant's own fuel budgets, kept in
	// the tenant's KV under reserved namespaces. The store's KV view has no
	// TTL ceiling — a month window's counter must outlive --kv-max-ttl. The
	// tee charges each allowance from the usage path, so they are metered
	// only while usage is on.
	var allowStore *allowance.Store
	if kv != nil {
		allowStore = allowance.NewStore(kvstore.New(kv, conf.KVMaxValueBytes, 0))
		if usageSink != nil {
			usageSink = allowance.NewTee(usageSink, allowStore, logger)
		}
	}

	// Continuation store: durable, immutable, derived-state storage for
	// suspended (async) runs. The file backend is the bundled default
	// and self-registers via the blank import. Construction failure is a
	// startup error. Only the barrier (async) path touches it; the sync
	// fast path never does.
	cstore, cerr := continuation.Open(conf.ContinuationStore, continuation.StoreConfig{
		FileDir:  conf.ContinuationStoreFileDir,
		S3Bucket: conf.ContinuationStoreS3Bucket,
		S3Prefix: conf.ContinuationStoreS3Prefix,
	})
	if cerr != nil {
		cancel()
		return ctx, nil, cerr
	}
	runs := continuation.NewRuns(cstore)
	logger.Info("continuation store loaded",
		zap.String("backend", cstore.Name()),
		zap.String("dir", conf.ContinuationStoreFileDir))

	// Artifact store: content-addressed home for snapshot/event artifacts
	// (the bytes a control event references; see
	// internal docs/todo-architecture-saas-fleet.md §3.1). The file backend
	// self-registers via the blank import. The serving path never reads
	// it; it backs the snapshot bootstrap (CLI / --snapshot-bootstrap-ref)
	// and the control-event applier.
	astore, aerr := artifact.Open(conf.ArtifactStore, artifact.StoreConfig{
		FileDir: conf.ArtifactStoreFileDir,
	})
	if aerr != nil {
		cancel()
		return ctx, nil, aerr
	}
	logger.Info("artifact store loaded",
		zap.String("backend", astore.Name()),
		zap.String("dir", conf.ArtifactStoreFileDir))

	// filecas: content-addressed store for tenant FILES/ assets. The file
	// backend self-registers via the blank import; the fleet uses the S3
	// overlay backend. txco://static resolves tenant file bytes through it
	// (lazily, behind an LRU); the metadata (path → hash) lives in the
	// static index. Empty FileCASStore ⇒ nil ⇒ tenant assets fall through.
	var fcas filecas.Store
	if conf.FileCASStore != "" {
		var fcerr error
		fcas, fcerr = filecas.Open(conf.FileCASStore, filecas.StoreConfig{
			FileDir:        conf.FileCASStoreFileDir,
			S3Bucket:       conf.FileCASStoreS3Bucket,
			S3Prefix:       conf.FileCASStoreS3Prefix,
			CacheBytes:     int64(conf.FileCASCacheBytes),
			MaxEntryBytes:  int64(conf.FileCASMaxFileBytes),
			DiskCacheDir:   conf.FileCASDiskCacheDir,
			DiskCacheBytes: int64(conf.FileCASDiskCacheBytes),
			Logger:         logger,
		})
		if fcerr != nil {
			cancel()
			return ctx, nil, fcerr
		}
		logger.Info("filecas store loaded",
			zap.String("backend", fcas.Name()),
			zap.String("dir", conf.FileCASStoreFileDir))
		if budget := filecas.DiskCacheBudget(fcas); budget > 0 {
			files, bytes := filecas.DiskCacheUsage(fcas)
			logger.Info("filecas disk cache ready",
				zap.String("dir", conf.FileCASDiskCacheDir), zap.Int64("budget_bytes", budget),
				zap.Int("files", files), zap.Int64("bytes", bytes))
		}
	}

	// Dataset cache: node-local materialise + read-only handle cache for
	// DATASETS/ artifacts (chassis/dataset), resolving misses from filecas.
	// Powers the txco://dataset op, the deep activation gate, and the fleet
	// applier's post-commit warm. Requires a filecas store; without one the
	// op stays unregistered and dataset-bearing versions refuse activation.
	var dsCache *dataset.Cache
	if fcas != nil {
		var dcErr error
		dsCache, dcErr = dataset.NewCache(conf.DatasetCacheDir, fcas, int64(conf.DatasetCacheBytes))
		if dcErr != nil {
			logger.Error("dataset cache init failed; txco://dataset disabled",
				zap.String("dir", conf.DatasetCacheDir), zap.Error(dcErr))
			ready.Down("dataset cache", dcErr.Error(), nil) // a local directory
		} else {
			logger.Info("dataset cache ready",
				zap.String("dir", conf.DatasetCacheDir),
				zap.Int("budget_bytes", conf.DatasetCacheBytes))
		}
	}

	// Control-event feed source. Default "nop" yields nothing, so the
	// applier controller is inert and single-node behaviour is unchanged.
	fsrc, ferr := feed.Open(conf.FeedSource, feed.SourceConfig{
		FileDir: conf.FeedSourceFileDir,
	})
	if ferr != nil {
		cancel()
		return ctx, nil, ferr
	}
	logger.Info("control-event feed source loaded",
		zap.String("source", fsrc.Name()))

	// Control-event feed sink (producer side). Default "nop" discards;
	// the pump checks --feed-sink != nop and skips starting if so.
	// Single-node behaviour is unchanged.
	fsink, sinkErr := feed.OpenSink(conf.FeedSink, feed.SourceConfig{
		FileDir: conf.FeedSourceFileDir,
	})
	if sinkErr != nil {
		cancel()
		return ctx, nil, sinkErr
	}
	logger.Info("control-event feed sink loaded",
		zap.String("sink", fsink.Name()))

	// Cron dispatch queue. Default "local" is the in-process channel +
	// worker pool, so single-node behaviour is unchanged. An overlay
	// registers e.g. "nats" via blank import and is selected with
	// --cron-queue.
	//
	// A queue that can't be constructed (unknown backend, or a broker
	// backend missing its auth/URL) must NOT take down the chassis: cron is
	// a non-critical, opt-in personality, and the data plane / admin / web
	// heads have nothing to do with it. Log loudly and run with cron
	// DISABLED (nil queue → the controller no-ops). We deliberately do NOT
	// fall back to the "local" queue, because on a fleet that would
	// reintroduce duplicate firing. Fix the config and restart to enable.
	cq, cqErr := cronq.Open(conf.CronQueue, cronq.Config{
		MaxInflight: conf.CronMaxInflight,
		Period:      conf.CronPeriod,
	})
	if cqErr != nil {
		logger.Error("cron queue failed to load; cron disabled (data plane unaffected)",
			zap.String("queue", conf.CronQueue), zap.Error(cqErr))
		ready.Down("cron queue", cqErr.Error(), nil) // a configuration
		cq = nil
	} else {
		logger.Info("cron queue loaded", zap.String("queue", cq.Name()))
	}

	// Outbound op-dial policy. The default, "private", refuses dials into
	// loopback/private/internal address space; "open" allows everything
	// (`txco dev` sets it). A bad CIDR fails loudly here at boot rather
	// than at first dial.
	guard, gerr := egress.Open(conf.EgressPolicy, egress.Config{
		DenyCIDRs:  conf.EgressDenyCIDRs,
		AllowCIDRs: conf.EgressAllowCIDRs,
	})
	if gerr != nil {
		cancel()
		return ctx, nil, gerr
	}
	logger.Info("egress policy loaded",
		zap.String("policy", guard.Name()))

	// Tenant telemetry: the request-end processor that turns
	// _txc.telemetry.metrics intents into exports. A tenant goes live by
	// setting its TELEMETRY_ENDPOINT secret; the node just provides the
	// machinery. The exporter gets its OWN egress-guarded client (same
	// DialControl as op dials, no otelhttp wrap — the chassis shouldn't
	// trace its own telemetry egress) because the destination is
	// tenant-supplied.
	var telemetryProc *telemetry.Processor
	if conf.TelemetryEnabled {
		tTransport := egress.Transport(guard)
		dropped := func(tenant, reason string, n int64) {
			mc.RecordTelemetryDrop(context.Background(), tenant, reason, n)
		}
		texp, terr := telemetry.Open(conf.TelemetryExporter, telemetry.ExporterConfig{
			NodeID:      resolveUsageNodeID(conf.Fqdn),
			Environment: conf.Environment,
			Logger:      logger,
			HTTPClient:  &http.Client{Transport: tTransport, Timeout: 30 * time.Second},
			Secrets:     telemetrySecretSource(secretsResolver),
			Dropped:     dropped,
		})
		if terr != nil {
			cancel()
			return ctx, nil, terr
		}
		telemetryProc = telemetry.NewProcessor(texp, logger, dropped)
		logger.Info("telemetry exporter loaded",
			zap.String("exporter", texp.Name()))
	}

	// create communications channel
	bus := make(chan *event.Envelope)

	// Track in-flight bus-loop request goroutines so shutdown waits for
	// them: first for their runs to finish (drainBeforeStop, before the
	// cancel), then for them to call tracer.End before we drain and close
	// the trace sink. Without this, async traces of mid-flight requests are
	// lost on SIGINT — the AsyncSink's Close runs before End is enqueued.
	// A Tracker, not a WaitGroup: the drain admits internal work while it
	// waits, which a WaitGroup forbids at a zero count.
	inflight := processor.NewTracker()

	pu := processor.New(conf, logger, reg, mc, bus, kv, runtimeDB, authDB, dbc, runs, guard, secretsResolver)

	// Expose the trace sink on the processor so background goroutines
	// (local-async ExecMCPHTTP + the Resume they trigger) can spawn
	// resume traces — symmetric with what continuation.go does for
	// remote worker callbacks.
	pu.Sink = traceSink

	// Per-tenant admission gate (built above, rebuilt on dbcache reload).
	pu.Admission = admissionProv

	// outlet://<name>/<op>: pooled, bounded calls to external services a
	// stack declares under OUTLETS/. The runtime needs the egress guard for
	// every driver dial and the secret resolver for the DSN; declarations
	// are read from the dbcache snapshot (inline) or the CAS (fleet rows).
	// Nothing opens until an op runs, and an idle pool closes itself.
	var egressTunnel *wgtunnel.Tunnel
	{
		poolIdle, _ := time.ParseDuration(conf.OutletPoolIdle)
		idleClose, _ := time.ParseDuration(conf.OutletIdleClose)
		odeps := outlet.Deps{
			Guard:  guard,
			Decls:  &outletDeclSource{dbc: dbc, fcas: fcas},
			Logger: logger.Named("outlet"),
			Limits: outlet.Limits{
				MaxRows:      conf.OutletMaxRows,
				MaxBytes:     int64(conf.OutletMaxBytes),
				PoolMaxConns: conf.OutletPoolMaxConns,
				PoolIdle:     poolIdle,
				IdleClose:    idleClose,
			},
			Egress: outlet.EgressConfig{Default: conf.OutletEgress, Relays: conf.OutletEgressRelays},
		}
		if err := outletpg.SetExecMode(conf.OutletPGExecMode); err != nil {
			logger.Fatal("outlet: " + err.Error())
		}
		if conf.OutletEgress == outlet.EgressRelay && len(conf.OutletEgressRelays) == 0 {
			logger.Warn("outlet: --outlet-egress=relay with no --outlet-egress-relays; every outlet that relies on the default will report txco_outlet_connect_failed")
		}
		// An in-process WireGuard tunnel to the relays' private network. A
		// file that is missing or doesn't parse disables relay egress on
		// this node with a loud warning — the workspace idiom — rather than
		// stopping the chassis: every other personality on the node keeps
		// serving, and an outlet asking for the relay reports
		// txco_outlet_connect_failed as data. An endpoint that doesn't
		// resolve right now is not even that: the tunnel retries on first use.
		if conf.OutletEgressWGConfig != "" {
			tn, terr := wgtunnel.OpenFile(conf.OutletEgressWGConfig, logger.Named("wgtunnel"))
			if terr != nil {
				logger.Warn("outlet egress tunnel disabled: " + terr.Error() +
					" — relays in --outlet-egress-relays are unreachable from this node until the file is fixed and the chassis restarts")
			} else {
				egressTunnel = tn
				odeps.Egress.Forward = tn
			}
		}
		if secretsResolver != nil {
			odeps.Secrets = secretsResolver
		} else {
			logger.Warn("outlet: no secret store (--secret-master-key unset); every outlet op reports txco_outlet_missing_secret")
		}
		pu.Outlets = outlet.NewRuntime(odeps)
		pu.Outlets.Start(ctx)
		logger.Info("outlet runtime loaded",
			zap.Strings("drivers", outlet.Registered()),
			zap.Int("max_rows", conf.OutletMaxRows),
			zap.Int("max_bytes", conf.OutletMaxBytes),
			zap.Int("pool_max_conns", conf.OutletPoolMaxConns),
			zap.String("idle_close", conf.OutletIdleClose),
			zap.String("pg_exec_mode", conf.OutletPGExecMode),
			zap.String("egress", conf.OutletEgress),
			zap.Int("egress_relays", len(conf.OutletEgressRelays)),
			zap.Bool("egress_tunnel", egressTunnel != nil))
	}

	// In-process MCP session cache. Per (tenant, endpoint), 5min TTL.
	// Drops 3 HTTPS round-trips per MCP call to 1 on hot paths by
	// reusing the server-minted Mcp-Session-Id across calls. Per-
	// chassis (HA replicas don't share); swap to a shared backend in
	// v0.6 if monitoring shows the duplication cost is real.
	pu.EnableMCPSessionCache(5 * time.Minute)

	// Sandboxed-compute runtime. `op://name` rules resolve at apply time to
	// `compute://<alg>/<digest>`; at runtime the processor loads that
	// content-addressed wasm from the artifact store and runs it on the
	// registered engine (wazero, blank-imported above). Per-invocation limits
	// come from config. nil-safe everywhere — if this weren't set, a compute://
	// op would fail loudly rather than silently no-op.
	computeWall, werr := time.ParseDuration(conf.ComputeMaxWall)
	if werr != nil || computeWall <= 0 {
		computeWall = 500 * time.Millisecond
		if werr != nil {
			logger.Warn("invalid compute-max-wall; using default",
				zap.String("value", conf.ComputeMaxWall), zap.Duration("default", computeWall))
		}
	}
	pu.Computes = compute.NewManager(
		storeresolver.New(astore),
		compute.Limits{MaxMemoryMB: conf.ComputeMaxMemoryMB, MaxWall: computeWall},
	)
	// Per-compute usage events (src="compute") ride the same usage sink as
	// per-request usage. nil-safe when usage is disabled.
	pu.Usage = usageSink
	pu.Allowances = allowStore
	logger.Info("compute runtime loaded",
		zap.Int("max_memory_mb", conf.ComputeMaxMemoryMB),
		zap.Duration("max_wall", computeWall))

	// Attached transports (workspace://<name>/attach and /connect): the
	// registry those ops bind into and the websocket personality pumps.
	// Cheap, so always built; the ops fail in-band when no workspace
	// provider is on.
	pu.Attachments = attach.NewRegistry()

	// Workspace runtime (workspace://<name>/<verb>): an owned, stateful
	// execution environment per (tenant, stack, name). Off unless
	// --workspace-provider names a backend; the `local` backend runs
	// commands as THIS process's uid with no isolation, so it additionally
	// demands --workspace-allow-local and announces itself loudly. On any
	// refusal pu.Workspaces stays nil and a workspace:// op fails loudly at
	// dispatch (vector idiom: warn, don't crash).
	if conf.WorkspaceProvider != "" {
		switch {
		case conf.WorkspaceProvider == "local" && !conf.WorkspaceAllowLocal:
			logger.Warn("workspace:// disabled: local provider requires --workspace-allow-local")
		default:
			wsProv, werr := workspace.Open(conf.WorkspaceProvider, workspace.Config{
				LocalRoot:      conf.WorkspaceLocalRoot,
				MaxOutputBytes: int64(conf.WorkspaceMaxOutputBytes),
				AttachHome:     conf.AttachHome,
			})
			if werr != nil {
				logger.Warn("workspace:// disabled: " + werr.Error())
			} else {
				// The identity table (workspaces, in the runtime DB) makes
				// (tenant, stack, name) → provider ref durable across
				// restarts and shared across nodes; nil falls back to a
				// per-process cache (tests, non-server contexts).
				pu.Workspaces = workspace.NewManager(wsProv, workspace.Limits{MaxOutputBytes: int64(conf.WorkspaceMaxOutputBytes)}, workspaceStore)
				// An exec that asks for its stack tree (`cwd =
				// "$TXCO_STACK_DIR"`) reads the bundle from the file store.
				if fcas != nil {
					pu.TreeBundles = fcas
				}
				// The connect verb's name table: the built-ins plus the
				// operator's --workspace-services. Config checked the
				// syntax; a redefined built-in or a duplicate is still a
				// misconfiguration, and misconfiguration is fatal here as
				// it is for a bad duration.
				svcs, serr := workspace.NewServices(conf.WorkspaceServices)
				if serr != nil {
					logger.Fatal("workspace: --workspace-services: " + serr.Error())
				}
				pu.Workspaces.SetServices(svcs)
				if conf.WorkspaceProvider == "local" {
					logger.Warn("workspace: LOCAL provider ENABLED — commands run as the chassis uid on this host; dev/self-host only",
						zap.String("root", conf.WorkspaceLocalRoot))
					logger.Warn("workspace: a rule author on this chassis can run any command this process can; never expose this chassis to untrusted tenants")
				}
				logger.Info("workspace runtime loaded",
					zap.String("provider", wsProv.Name()),
					zap.Strings("capabilities", wsProv.Capabilities()),
					zap.Strings("services", svcs.Names()),
					zap.String("default_timeout", conf.WorkspaceDefaultTimeout),
					zap.Int("max_output_bytes", conf.WorkspaceMaxOutputBytes))
			}
		}
	}

	// Attached workspaces (chassis/attached): a name held by a machine that
	// dialed in with `txco attach`. The Manager consults this for a row whose
	// provider is "attached", and never hands such a name to its provider.
	// It needs the three things an attachment lives in: the workspace
	// Manager, the runtime DB (who may hold a name) and the KV (who holds it
	// now). Without them the ops answer txco_attach_disabled.
	var attachSvc *attached.Service
	if pu.Workspaces != nil && deps.Attach != nil && workspaceStore != nil && kv != nil {
		attachSvc = attached.NewService(deps.Attach, attached.NewClaims(kvstore.New(kv, 0, 0)), resolveUsageNodeID(conf.Fqdn))
		attachSvc.PublicURL = conf.AttachPublicURL
		// The end of a command an async workspace op started, as its
		// machine reports it up the link. The machine's payload is read
		// into typed fields here and goes no further as JSON; the processor
		// decides whether this machine may deliver it and builds the op's
		// result itself (processor/workspace_async.go).
		attachLim := workspace.Limits{MaxOutputBytes: int64(conf.WorkspaceMaxOutputBytes)}
		attachSvc.Hub.Complete = func(ctx context.Context, cred *attached.Credential, opc, token string, raw json.RawMessage) error {
			res, err := attached.AsyncResultOf(raw, attachLim)
			if err != nil {
				return err
			}
			return pu.CompleteWorkspaceAsync(ctx, cred.Tenant, cred.WorkspaceID, cred.ID, opc, token, res)
		}
		// The hop between nodes (--attach-relay). The claim that says which
		// node holds a link lives in the KV, so the KV must be the shared
		// one: with a node-local store every other node would read "away".
		if conf.AttachRelay != "" {
			if conf.KVStore != redisstore.StoreName {
				cancel()
				return ctx, nil, fmt.Errorf("--attach-relay=%s needs a shared --kvstore (redis); the claim that names a link's node cannot live in a node-local store", conf.AttachRelay)
			}
			relay, rerr := attached.OpenRelay(conf.AttachRelay, attached.RelayConfig{
				NodeID:  resolveUsageNodeID(conf.Fqdn),
				Logger:  logger,
				Handler: attachSvc.Local(),
			})
			if rerr != nil {
				cancel()
				return ctx, nil, fmt.Errorf("attach relay %q: %w", conf.AttachRelay, rerr)
			}
			attachSvc.SetRelay(relay)
			logger.Info("attach relay enabled", zap.String("relay", conf.AttachRelay))
		}
		pu.Workspaces.SetAttached(attachSvc)
	}
	registerAttachOps(pu, attachDeps{svc: attachSvc})

	// Register built-in core ops. `txco://noop` is the no-op handler:
	// rule authors use it as a placeholder EXEC when their rule's
	// purpose is to mutate the envelope via SET/SELECT rather than
	// dispatch to an external service. It just returns `{}`.
	//
	// `txco://echo` was removed — its only legitimate use was the
	// SET-PRE+EXEC-echo commit idiom, which EMIT now expresses more
	// precisely (literal-RHS overlay applied to op.Output, no leak of
	// the full input back into the merge). Any rule still using
	// `EXEC "txco://echo"` will surface the standard "op not found"
	// dispatch error.
	pu.Handle([]byte("txco://noop"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return event.Payload{Raw: "{}", Type: event.JSON}, nil
		}))

	// `txco://detect-tenant` is the hostname/listener/job → tenant
	// resolver, formerly hardcoded in dispatchEnvelope. It is the DECIDE
	// half of the editable _sys/boot pipeline (scope 0): it reuses the
	// exact same resolver (YAML-first, then the tenant_hostnames DB
	// lookup) and writes the result as an inert `_txc.route.*` proposal
	// — no jump, no re-tenant yet — so scopes before 100 can inspect or
	// override it for every request. On a miss it returns `{}` and
	// _sys/boot/1000 serves the 404.
	//
	// negotiateMarkdown then moves a page request that prefers markdown into
	// the hostname stack's `_markdown` inlet, when it has one (negotiate.go).
	// It reads staticIndex, assigned below, only at request time.
	var mdFiles markdownFiles
	pu.Handle([]byte("txco://detect-tenant"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return event.Payload{Raw: negotiateMarkdown(detectTenantBody(resolver, in), in, resolver, mdFiles), Type: event.JSON}, nil
		}))

	// `txco://node/ready` says whether everything this node was meant to
	// run is running (chassis/ready): `@node.ready`, and `@node.down`, the
	// names of what isn't. It is the fact the `_sys` boot stack's health
	// op decides on; what the answer is, and whether a node that isn't
	// ready says so with a 503, is that op's to say, in txcl. Only a run
	// still pinned to `_sys` is told: what is down on a node is not a
	// tenant's to know.
	pu.Handle([]byte("txco://node/ready"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return event.Payload{Raw: nodeReadyBody(processor.TenantScope(ctx)), Type: event.JSON}, nil
		}))

	// `txco://route` is the EXECUTE half (scope 100): pure mechanism
	// that promotes the `_txc.route.*` proposal into the active
	// `_txc.goto`/`_txc.tenant`(+parity) keys, triggering the one-way
	// _sys→tenant re-tenant gate + jump. The route-or-not decision is
	// the visible `WHEN @route.to != ""` gate on the boot/100 rule, not
	// in this op. Needed in Go only because txcl SET RHS is literal-only
	// (no path→path copy).
	pu.Handle([]byte("txco://route"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return event.Payload{Raw: routeBody(in), Type: event.JSON}, nil
		}))

	// `txco://continuation-result` is the poll/deferred-response handler
	// for the `?_txc.continuation=<rcid>` short-circuit (see
	// detectTenantBody / the internal _sys `txc-continuation` stack).
	// Like detect-tenant it's an explicit, trace-visible pipeline step:
	// the poll now shows in the trace list as a normal request instead
	// of the old bus-bypassing dedicated GET.
	pu.Handle([]byte("txco://continuation-result"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return event.Payload{Raw: continuationResultBody(ctx, runs, conf.ContinuationLongPollMS, in), Type: event.JSON}, nil
		}))

	// `txco://static` serves a layered (per-stack → chassis → embedded)
	// static file. boot/50 EXECs it unconditionally; the op self-gates
	// via an in-memory index, so a non-static request returns "{}" with
	// zero filesystem access. The index is built now and rebuilt on
	// every dbcache reload (stack activation, hostname change, fs-watch)
	// — never on the request path.
	staticIndex := static.NewIndex(conf.SystemOpstacksDir, logger)
	mdFiles = staticIndex
	if dbc != nil {
		// Initial tenant FILES/ metadata build (path → content hash) from the
		// live snapshot; mirrors admission's Rebuild(dbc.Snapshot()).
		if rerr := staticIndex.RebuildTenant(dbc.Snapshot()); rerr != nil {
			logger.Warn("static tenant index initial build failed", zap.Error(rerr))
		}
		// Only a node that serves pages fetches them ahead of time.
		warmer := newStaticWarmer(staticIndex, fcas, logger)
		if warmer != nil && conf.HasPersonality("web") {
			go warmer.run(ctx)
			warmer.kick()
		}
		prevOnReload := dbc.OnReload
		dbc.OnReload = func(db *sql.DB) error {
			var err error
			if prevOnReload != nil {
				err = prevOnReload(db)
			}
			staticIndex.Rebuild()             // operator/disk + embedded layers
			_ = staticIndex.RebuildTenant(db) // tenant FILES/ metadata (hashes only)
			warmer.kick()
			return err
		}
	}
	// Static reads its bytes through a bounded store: a budget per attempt
	// and one retry inside the op's deadline (static_read.go). A nil store
	// stays nil (tenant assets fall through).
	var staticStore filecas.Store
	if fcas != nil {
		readBudget, _ := time.ParseDuration(conf.StaticReadTimeout) // validated at config load
		staticStore = boundedReads{Store: fcas, budget: readBudget, log: logger}
	}
	pu.Handle([]byte("txco://static"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return event.Payload{Raw: staticResultBody(ctx, staticIndex, staticStore, pu.Admission, in), Type: event.JSON}, nil
		}))

	// `txco://read-file` reads the routed stack's static FILES/ assets into
	// the envelope as DATA (vs `txco://static`, which serves a file as an
	// HTTP response). Same in-memory index + filecas, so it never touches
	// the filesystem on the request path; it CAN read `_`-private assets
	// (the FILES/_mail/ templating case). See chassis/server/readfile.go.
	pu.Handle([]byte("txco://read-file"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return readFile(ctx, staticIndex, fcas, in, conf.ReadFileMaxBytes)
		}))

	// Op-writable tenant KV (txco://kv/get|set|delete|incr|cas|mget|mset|mdelete|list) — the only
	// ops that persist across requests. Backed by the configured KV store (boltdb or
	// redis, via --kvstore). Tenant-scoped via processor.TenantScope; namespace
	// defaults to the routed stack. See chassis/server/kv.go + chassis/kv.
	kvHandle := kvstore.New(kv, conf.KVMaxValueBytes, time.Duration(conf.KVMaxTTL)*time.Second)
	// Tenant-defined fuel budgets (txco://allowance/enter|get|set|delete|list).
	// See chassis/server/allowance.go + chassis/allowance.
	for op, h := range map[string]func(context.Context, *allowance.Store, []byte) (event.Payload, error){
		"enter": allowanceEnter, "get": allowanceGet, "set": allowanceSet,
		"delete": allowanceDelete, "list": allowanceList,
	} {
		pu.Handle([]byte("txco://allowance/"+op), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return h(ctx, allowStore, in)
			}))
	}
	pu.Handle([]byte("txco://kv/get"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return kvGet(ctx, kvHandle, in)
		}))
	pu.Handle([]byte("txco://kv/set"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return kvSet(ctx, kvHandle, in)
		}))
	pu.Handle([]byte("txco://kv/delete"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return kvDelete(ctx, kvHandle, in)
		}))
	pu.Handle([]byte("txco://kv/incr"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return kvIncr(ctx, kvHandle, in)
		}))
	pu.Handle([]byte("txco://kv/cas"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return kvCAS(ctx, kvHandle, in)
		}))
	pu.Handle([]byte("txco://kv/mget"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return kvMGet(ctx, kvHandle, in)
		}))
	pu.Handle([]byte("txco://kv/mset"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return kvMSet(ctx, kvHandle, in)
		}))
	pu.Handle([]byte("txco://kv/mdelete"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return kvMDelete(ctx, kvHandle, in)
		}))
	pu.Handle([]byte("txco://kv/list"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return kvList(ctx, kvHandle, in)
		}))
	// Hashes: many fields under one key, each read and written on its own.
	// See chassis/server/kv_hash.go.
	for op, h := range map[string]func(context.Context, *kvstore.KV, []byte) (event.Payload, error){
		"hset": kvHSet, "hadd": kvHAdd, "hget": kvHGet, "hgetall": kvHGetAll,
		"hscan": kvHScan, "hincr": kvHIncr, "hlen": kvHLen, "hdel": kvHDel, "hdrop": kvHDrop,
	} {
		pu.Handle([]byte("txco://kv/"+op), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return h(ctx, kvHandle, in)
			}))
	}

	// Runtime blob store (txco://blob/{put,get,send,stat,list,delete}): a mutable,
	// permissioned NAME layer over the filecas CAS — stacks' /var/lib, where
	// FILES/ is /usr/share. Bytes ride the same filecas as FILES/ + DATASETS/
	// (shared R2 on the fleet); the name index lives in the reserved
	// `_txc.blob` KV namespaces, so it is exactly as shared as the KV store.
	// Registered unconditionally — without a filecas the ops answer
	// blob.error txco_blob_disabled rather than "op not found", so a stack
	// can branch. See chassis/server/blob.go + chassis/blob + docs/advanced/blobs.md.
	blobIndex := blob.NewKVIndex(kvHandle)
	blobD := blobDeps{fcas: fcas, ix: blobIndex, maxBytes: int64(conf.BlobMaxBytes)}
	pu.Handle([]byte("txco://blob/put"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return blobPut(ctx, blobD, in)
		}))
	pu.Handle([]byte("txco://blob/get"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return blobGet(ctx, blobD, in)
		}))
	pu.Handle([]byte("txco://blob/send"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return blobSend(ctx, blobD, in)
		}))
	pu.Handle([]byte("txco://blob/stat"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return blobStat(ctx, blobD, in)
		}))
	pu.Handle([]byte("txco://blob/list"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return blobList(ctx, blobD, in)
		}))
	pu.Handle([]byte("txco://blob/delete"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return blobDelete(ctx, blobD, in)
		}))

	// Notebook store ops (txco://notebook/{append,read,export,list,delete}):
	// an append-only record per (tenant, namespace, name) — task history,
	// conversation history, audit breadcrumbs — read back by cursor, time
	// window or tail, always ascending, and exported as NDJSON. Registered
	// unconditionally so a node without the store answers
	// `_notebook.error txco_notebook_disabled` and a stack can branch. See
	// chassis/server/notebook.go + chassis/notebook + docs/advanced/notebooks.md.
	notebookD := notebookDeps{store: notebookStore, maxExportBytes: int64(conf.NotebookMaxExportBytes)}
	for name, fn := range map[string]func(context.Context, notebookDeps, []byte) (event.Payload, error){
		"txco://notebook/append": notebookAppend,
		"txco://notebook/read":   notebookRead,
		"txco://notebook/export": notebookExport,
		"txco://notebook/list":   notebookList,
		"txco://notebook/delete": notebookDelete,
	} {
		fn := fn
		pu.Handle([]byte(name), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return fn(ctx, notebookD, in)
			}))
	}
	// State ops (txco://state/{create,get,transition}): durable state records
	// with a compare-and-swap transition that writes an event in the same
	// transaction; the `state` personality presents each event into the
	// tenant's `_state/0`. Registered unconditionally so a node without the
	// store answers `_state.error txco_state_disabled` and a stack can branch.
	// The wake channel lets a transition committed on this node be presented
	// at once. See chassis/server/state.go + chassis/state +
	// docs/advanced/protocols/state.md.
	stateWake := make(chan struct{}, 1)
	stateD := stateDeps{store: stateStore, wake: stateWake}
	for name, fn := range map[string]func(context.Context, stateDeps, []byte) (event.Payload, error){
		"txco://state/create":     stateCreate,
		"txco://state/get":        stateGet,
		"txco://state/transition": stateTransition,
	} {
		fn := fn
		pu.Handle([]byte(name), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return fn(ctx, stateD, in)
			}))
	}
	// Expired entries are invisible to reads from the moment they expire;
	// the per-node sweep only reclaims their rows. Every node runs it — the
	// batched DELETE is idempotent, so overlap is harmless.
	if notebookStore != nil {
		if period, perr := time.ParseDuration(strings.TrimSpace(conf.NotebookSweepPeriod)); perr == nil && period > 0 {
			go notebookSweeper(ctx, logger, notebookStore, period, conf.NotebookSweepBatch)
		} else if perr != nil && strings.TrimSpace(conf.NotebookSweepPeriod) != "0" {
			logger.Warn("invalid --notebook-sweep-period; expired notebook entries stay invisible but are not reclaimed",
				zap.String("value", conf.NotebookSweepPeriod))
		}
	}

	// Stack-plane identity ops (txco://user/{create,get,disable},
	// txco://credential/{create,list,revoke}, txco://grant/{put,list,revoke}):
	// the users, bindings, credentials and standing grants a tenant's stacks
	// manage, in auth.db (chassis/authn). The
	// app opens that store on every node — not only with the admin
	// personality — and registers the ops unconditionally, so a node where it
	// failed to open answers `txco_user_disabled` and a stack can branch.
	// The tenant comes from the pinned scope (resolved to its id against the
	// mirror snapshot); the calling stack from processor.StackScope, which is
	// what stamps and enforces "only the creating stack manages a principal".
	// See chassis/server/identity.go.
	identityD := identityDeps{store: identityStore, snap: dbc.Snapshot}
	for name, fn := range map[string]func(context.Context, identityDeps, []byte) (event.Payload, error){
		"txco://user/create":       userCreate,
		"txco://user/get":          userGet,
		"txco://user/disable":      userDisable,
		"txco://credential/create": credentialCreate,
		"txco://credential/list":   credentialList,
		"txco://credential/revoke": credentialRevoke,
		// Standing grants (grant.go): what a principal may ever ask for.
		"txco://grant/put":    grantPut,
		"txco://grant/list":   grantList,
		"txco://grant/revoke": grantRevoke,
	} {
		fn := fn
		pu.Handle([]byte(name), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return fn(ctx, identityD, in)
			}))
	}

	// Connections (txco://connection/{start,finish,list,revoke}): a
	// principal's identities at outside services (chassis/connection), in
	// the identity store, sealed under the secret store's master key; the
	// state signer is keyed from it like the drive's and the run grants'.
	// Both are needed: without either, the ops answer
	// txco_connection_disabled and an https op naming a connection answers
	// txco_connection_unavailable, as data. See chassis/server/connection.go.
	var connSvc *connection.Service
	if identityStore != nil && secretsResolver != nil && secretsResolver.Store() != nil {
		if key, ver, kerr := secrets.DeriveKey(secretsResolver.Store().MK, connection.KeyLabel); kerr != nil {
			pu.Logger.Warn("connections disabled: " + kerr.Error())
		} else if signer, serr := connection.NewSigner(key, ver); serr != nil {
			pu.Logger.Warn("connections disabled: " + serr.Error())
		} else {
			store := connection.NewStore(identityStore.DB, identityStore.Dialect, secretsResolver.Store().MK)
			svc, cerr := connection.New(store, &connectionDeclSource{dbc: dbc, fcas: fcas}, connectionSecrets{secretsResolver}, signer, connection.Config{
				Node: guard, Open: conf.EgressPolicy == "open",
				SlugToID:  func(ctx context.Context, slug string) (string, error) { return lookupTenantID(ctx, dbc.Snapshot, slug) },
				UserAgent: "txco", Logger: pu.Logger,
			})
			if cerr != nil {
				pu.Logger.Warn("connections disabled: " + cerr.Error())
			} else {
				connSvc = svc
				pu.Connections = svc
				// Flows past expiry are deleted; every node may sweep.
				go func() {
					t := time.NewTicker(10 * time.Minute)
					defer t.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case <-t.C:
							_, _ = svc.SweepFlows(ctx)
						}
					}
				}()
			}
		}
	}
	connD := connectionDeps{identityDeps: identityD, svc: connSvc}
	for name, fn := range map[string]func(context.Context, connectionDeps, []byte) (event.Payload, error){
		"txco://connection/start":  connectionStart,
		"txco://connection/finish": connectionFinish,
		"txco://connection/put":    connectionPut,
		"txco://connection/list":   connectionList,
		"txco://connection/revoke": connectionRevoke,
	} {
		fn := fn
		pu.Handle([]byte(name), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return fn(ctx, connD, in)
			}))
	}

	// Run grants (txco://delegate/{mint,get,revoke,close}): what one piece of
	// dispatched work may ask this chassis for. Rows in the identity store,
	// so they are registered the way the identity ops are. See
	// chassis/server/delegate.go.
	runGrantD := newRunGrantDeps(identityD, &sandboxDeclSource{dbc: dbc, fcas: fcas}, conf)
	for name, fn := range map[string]func(context.Context, runGrantDeps, []byte) (event.Payload, error){
		"txco://delegate/mint":   delegateMint,
		"txco://delegate/get":    delegateGet,
		"txco://delegate/revoke": delegateRevoke,
		"txco://delegate/close":  delegateClose,
	} {
		fn := fn
		pu.Handle([]byte(name), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return fn(ctx, runGrantD, in)
			}))
	}

	// The capability catalogue (txco://caps/list): what the tenant's active
	// stacks declare under CAPS/ (chassis/capdecl), by name. One source for
	// the op and for the capability inlet below, which routes a call by it.
	// Registered unconditionally: a chassis with no declarations answers an
	// empty catalogue. See chassis/server/caps.go.
	capDecls := &capDeclSource{dbc: dbc, fcas: fcas}
	// A `cap://` whose name a stack of the request's tenant declares runs
	// here, in process, on the call engine (processor/cap.go); the rest go
	// up to the parent.
	pu.Caps = capDecls
	pu.Handle([]byte("txco://caps/list"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return capsList(ctx, capsDeps{decls: capDecls}, in)
		}))
	// A JSON value against a JSON Schema (chassis/server/schema_check.go):
	// what an executor runs on a model's tool-call arguments against the
	// tool's parameters before the cap://. Pure; no deps.
	pu.Handle([]byte("txco://schema/check"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return schemaCheck(ctx, in)
		}))
	// The entries the tenant's stacks declare under CALLS/ (chassis/calldecl):
	// what `WITH entry` on a call:// resolves through, and the list a rule
	// reads.
	callDecls := &callDeclSource{dbc: dbc, fcas: fcas}
	pu.CallDecls = callDecls
	pu.Handle([]byte("txco://calls/list"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return callsList(ctx, callsDeps{decls: callDecls}, in)
		}))

	// txco://run/abort: end a run in flight on this chassis — the calling
	// tenant's own — from a rule, so a stack can build its own stop with
	// its bookkeeping first. See chassis/server/runabort.go.
	pu.Handle([]byte("txco://run/abort"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return runAbort(ctx, pu.Live, in)
		}))

	// IMAP mailbox store ops (txco://imap/{account,append}): provisioning
	// for the `imap` personality — an argon2id account with its INBOX, and
	// a message RECORD materialized into a mailbox (CAS by sha + index row;
	// the head renders RFC 5322 on FETCH). Registered unconditionally so a
	// node without the store answers `_imap.error txco_imap_disabled` and a
	// stack can branch. With a shared backend (--imap-store=postgres in the
	// hosted build) every node opens the store, head or not, so an op here
	// projects into the index another node's head serves. Tenant pinned from ctx; the username's domain must
	// pass the sendmail ownership rule against the mirror snapshot. See
	// chassis/server/imap.go + chassis/imap.
	imapD := imapDeps{store: imapStore, ids: identityStore, fcas: fcas, ix: blobIndex, snap: dbc.Snapshot,
		maxBytes: int64(conf.IMAPAppendMaxBytes)} // nil dialect ⇒ SQLite (the mirror)
	pu.Handle([]byte("txco://imap/account"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return imapAccount(ctx, imapD, in)
		}))
	pu.Handle([]byte("txco://imap/append"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return imapAppend(ctx, imapD, in)
		}))
	for name, fn := range map[string]func(context.Context, imapDeps, []byte) (event.Payload, error){
		"txco://imap/mailbox":  imapMailbox,
		"txco://imap/remove":   imapRemove,
		"txco://imap/move":     imapMove,
		"txco://imap/flags":    imapFlags,
		"txco://imap/list":     imapList,
		"txco://imap/messages": imapMessages,
		"txco://imap/get":      imapGet,
	} {
		fn := fn
		pu.Handle([]byte(name), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return fn(ctx, imapD, in)
			}))
	}

	// Calendar store ops (txco://calendar/{account,calendar,put,get,list,
	// delete}): provisioning for the `calendar` personality — an argon2id
	// account, a calendar with its policy and feed token, and iCalendar
	// objects materialized by UID. Registered unconditionally so a node
	// without the store answers `_calendar.error txco_calendar_disabled`.
	// With a shared backend every node opens the store, head or not. Tenant
	// pinned from ctx; the username's domain must pass the sendmail
	// ownership rule. See chassis/server/calendar.go + chassis/calendar.
	calD := calendarDeps{store: calendarStore, ids: identityStore, snap: dbc.Snapshot,
		maxBytes: int64(conf.CalendarObjectMaxBytes), prefix: conf.CalendarPathPrefix}
	for name, fn := range map[string]func(context.Context, calendarDeps, []byte) (event.Payload, error){
		"txco://calendar/account":  calendarAccount,
		"txco://calendar/calendar": calendarCalendar,
		"txco://calendar/put":      calendarPut,
		"txco://calendar/get":      calendarGet,
		"txco://calendar/list":     calendarList,
		"txco://calendar/delete":   calendarDelete,
	} {
		fn := fn
		pu.Handle([]byte(name), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return fn(ctx, calD, in)
			}))
	}

	// Contacts store ops (txco://contacts/{account,addressbook,put,get,list,
	// delete,sync}): provisioning for the `contacts` personality — an
	// argon2id account, an address book with its policy, vCard objects
	// materialized by UID, and a bounded batch. Registered unconditionally
	// so a node without the store answers `_contacts.error
	// txco_contacts_disabled`. See chassis/server/contacts.go + chassis/contacts.
	conD := contactsDeps{store: contactsStore, ids: identityStore, snap: dbc.Snapshot,
		maxBytes: int64(conf.ContactsObjectMaxBytes), prefix: conf.ContactsPathPrefix}
	for name, fn := range map[string]func(context.Context, contactsDeps, []byte) (event.Payload, error){
		"txco://contacts/account":     contactsAccount,
		"txco://contacts/addressbook": contactsAddressbook,
		"txco://contacts/put":         contactsPut,
		"txco://contacts/get":         contactsGet,
		"txco://contacts/list":        contactsList,
		"txco://contacts/delete":      contactsDelete,
		"txco://contacts/sync":        contactsSync,
	} {
		fn := fn
		pu.Handle([]byte(name), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return fn(ctx, conD, in)
			}))
	}

	// Signed URLs (txco://drive/sign → GET /_txc/signed/<token>): keyed from
	// the secret store's master key, so every node of a fleet that shares the
	// key verifies every other node's URLs with nothing to provision. No
	// master key ⇒ no signer: the op answers txco_drive_sign_unavailable and
	// the route stays unmounted.
	var driveSigner *signedurl.Signer
	if secretsResolver != nil && secretsResolver.Store() != nil {
		if key, ver, kerr := secrets.DeriveKey(secretsResolver.Store().MK, signedurl.KeyLabel); kerr != nil {
			pu.Logger.Warn("txco://drive/sign disabled: " + kerr.Error())
		} else if driveSigner, kerr = signedurl.New(key, ver); kerr != nil {
			pu.Logger.Warn("txco://drive/sign disabled: " + kerr.Error())
		}
	}

	// The grant gateway: where every request made with a run grant is
	// decided (chassis/server/grantgw), and what hands a grant to a command
	// (`workspace://…/exec WITH grant`). It needs the identity store; its
	// token signer is keyed from the master key like the drive's, under a
	// label of its own, so every node of a fleet that shares the key checks
	// every other node's tokens. No master key: no token is signed, and a
	// grant can be handed to no command.
	var grantGateway *grantgw.Gateway
	if identityStore != nil {
		var runSigner *rungrant.Signer
		if secretsResolver != nil && secretsResolver.Store() != nil {
			if key, ver, kerr := secrets.DeriveKey(secretsResolver.Store().MK, rungrant.KeyLabel); kerr != nil {
				pu.Logger.Warn("run grant tokens disabled: " + kerr.Error())
			} else if runSigner, kerr = rungrant.New(key, ver); kerr != nil {
				pu.Logger.Warn("run grant tokens disabled: " + kerr.Error())
			}
		}
		decide, _ := time.ParseDuration(conf.GrantDecideTimeout)
		window, _ := time.ParseDuration(conf.GrantRefusalWindow)
		gcfg := grantgw.Config{DecideTimeout: decide, RefusalWindow: window}
		if connSvc != nil {
			// A sandbox's connection:<provider> releases the principal's
			// token through the same service the https op uses.
			gcfg.Connections = connSvc
		}
		grantGateway = grantgw.New(ctx, pu, identityStore, runSigner, gcfg)
		pu.Grants = grantGateway
	}

	// Drive store ops (txco://drive/{collection,account,put,get,stat,list,
	// delete,mkdir,move,copy,sign,send}): the mutable document store the `webdav`
	// personality serves — a stack provisions a collection + login, writes
	// and reads files, and lists changes since a sync token. Registered
	// unconditionally so a node without the store answers `_drive.error
	// txco_drive_disabled`. See chassis/server/drive.go + chassis/drive +
	// docs/advanced/drive.md.
	drvD := driveDeps{store: driveStore, ids: identityStore, snap: dbc.Snapshot, ix: blobIndex, fcas: fcas,
		maxBytes: int64(conf.DriveOpMaxBytes), prefix: conf.DrivePathPrefix, // nil dialect ⇒ SQLite (the mirror)
		signer: driveSigner, signBase: signedURLBase(conf)}
	for name, fn := range map[string]func(context.Context, driveDeps, []byte) (event.Payload, error){
		"txco://drive/collection":  driveCollection,
		"txco://drive/collections": driveCollections,
		"txco://drive/account":     driveAccount,
		"txco://drive/put":         drivePut,
		"txco://drive/get":         driveGet,
		"txco://drive/stat":        driveStat,
		"txco://drive/list":        driveList,
		"txco://drive/delete":      driveDelete,
		"txco://drive/mkdir":       driveMkdir,
		"txco://drive/move":        driveMove,
		"txco://drive/copy":        driveCopy,
		"txco://drive/sign":        driveSign,
		"txco://drive/send":        driveSend,
	} {
		fn := fn
		pu.Handle([]byte(name), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return fn(ctx, drvD, in)
			}))
	}

	// Repositories (txco://repo/{create,remove,refs,read,commit,log,diff,
	// ref/update,policy}): a stack's door to what the `git` personality serves.
	// Registered unconditionally so a node without the git store answers
	// `_repo.error txco_repo_disabled`. See chassis/server/repo_ops.go.
	var gitRepos *gitcore.StoreRepos
	if deps.Git != nil && fcas != nil {
		gitRepos = gitcore.NewStoreRepos(deps.Git, fcas, gitp.LimitsFromConfig(conf))
	}
	repoD := repoDeps{repos: gitRepos, now: func() time.Time { return time.Now().UTC() }}
	for name, fn := range map[string]func(context.Context, repoDeps, []byte) (event.Payload, error){
		"txco://repo/create":     repoCreate,
		"txco://repo/remove":     repoRemove,
		"txco://repo/refs":       repoRefs,
		"txco://repo/read":       repoRead,
		"txco://repo/commit":     repoCommit,
		"txco://repo/log":        repoLog,
		"txco://repo/diff":       repoDiff,
		"txco://repo/ref/update": repoRefUpdate,
		"txco://repo/policy":     repoPolicy,
	} {
		fn := fn
		pu.Handle([]byte(name), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return fn(ctx, repoD, in)
			}))
	}

	// Printer registry (txco://ipp/printer): the row the `ipp` personality
	// reads on every request — a printer's label, the principal that may
	// print to it, its display name. Registered unconditionally so a node
	// without the store (the ipp personality off) answers
	// `_printer.error txco_ipp_disabled`. See chassis/server/ipp_ops.go.
	ippD := ippDeps{store: ippStore, ids: identityStore, snap: dbc.Snapshot}
	pu.Handle([]byte("txco://ipp/printer"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return ippPrinter(ctx, ippD, in)
		}))

	// Durable tenant vector store (txco://vector/{collection,upsert,search,
	// get,update,delete}). The backend is selected by --vector-store (default "sqlite",
	// the bundled SQLite + sqlite-vec file). Tenant-scoped via
	// processor.TenantScope; collections are tenant-level (shared across
	// stacks), unlike the per-stack KV namespace. On open failure the ops stay
	// unregistered (report "op not found") rather than crash the chassis.
	vstore, verr := vector.Open(conf.VectorStore, vector.Config{DBPath: conf.VectorDBPath})
	// storeSeedMaterializers accumulates the store-seed materializers for the
	// stores that opened successfully; the Reconciler is built from them below
	// and injected into the admin controller so `txco apply` can declaratively
	// seed VECTORS/ (and, later, KV/) packs. See chassis/storeseed.
	var storeSeedMaterializers []storeseed.Materializer
	if verr != nil {
		pu.Logger.Warn("txco://vector disabled: " + verr.Error())
	} else {
		pu.Handle([]byte("txco://vector/collection"), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return vectorCollection(ctx, vstore, in)
			}))
		pu.Handle([]byte("txco://vector/upsert"), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return vectorUpsert(ctx, vstore, in)
			}))
		pu.Handle([]byte("txco://vector/search"), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return vectorSearch(ctx, vstore, in)
			}))
		pu.Handle([]byte("txco://vector/get"), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return vectorGet(ctx, vstore, in)
			}))
		pu.Handle([]byte("txco://vector/delete"), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return vectorDelete(ctx, vstore, in)
			}))
		pu.Handle([]byte("txco://vector/update"), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return vectorUpdate(ctx, vstore, in)
			}))
		storeSeedMaterializers = append(storeSeedMaterializers, vecseed.New(vstore, vstore.Shared()))
	}

	// Durable tenant lexical search (txco://search/{collection,upsert,query,
	// delete,update}). The backend is selected by --search-store (default
	// "bleve", one index per collection under --search-path; "none" turns it
	// off). Tenant-scoped via processor.TenantScope; collections are
	// tenant-level, like vector's. Unlike the vector ops, these are registered
	// whatever happens: with no store (off, or a failed open) they answer
	// txco_search_disabled, so a stack fusing two retrieval lanes can branch on
	// it instead of failing on an unknown op.
	sstore, serr := search.Open(conf.SearchStore, search.Config{Path: conf.SearchPath, MaxOpenIndexes: conf.SearchMaxOpenIndexes})
	if serr != nil {
		pu.Logger.Warn("txco://search disabled: " + serr.Error())
		sstore = nil
	}
	for name, h := range map[string]func(context.Context, search.Store, []byte) (event.Payload, error){
		"collection": searchCollection,
		"upsert":     searchUpsert,
		"query":      searchQuery,
		"delete":     searchDelete,
		"update":     searchUpdate,
	} {
		pu.Handle([]byte("txco://search/"+name), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return h(ctx, sstore, in)
			}))
	}

	// txco://dataset — named-query lookups against the routed stack's
	// DATASETS/ SQLite artifacts (chassis/dataset). Tenant-scoped via
	// processor.TenantScope like kv/vector; per-stack like read-file.
	// Registered only when the dataset cache initialised (needs filecas);
	// otherwise the op reports "op not found" rather than half-working.
	if dsCache != nil {
		pu.Handle([]byte("txco://dataset"), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return datasetQuery(ctx, pu.Dbc, dsCache, fcas, in, conf.DatasetMaxRows)
			}))
	}

	// KV store-seed materializer (KV/<namespace>.jsonl packs). kvHandle is
	// always constructed above, so this is unconditional. redis = fleet-shared
	// (reconcile once on the origin); boltdb (default) = per-node.
	kvShared := conf.KVStore == redisstore.StoreName
	storeSeedMaterializers = append(storeSeedMaterializers, kvseed.New(kvHandle, kvShared))
	// BLOBS/ store-seed materializer: seeds name → sha pointers into the blob
	// index (in KV, hence kvShared) for bytes the CLI already streamed into
	// the filecas. Nil-fcas nodes register it too and error at reconcile.
	storeSeedMaterializers = append(storeSeedMaterializers, blobseed.New(blobIndex, fcas, kvShared))
	// CALENDARS/ packs seed the calendar store when this node opened one
	// (the head, or a shared backend named by --calendar-store). Shared ⇔
	// reconciled once on the origin, like the other shared stores.
	if calendarStore != nil {
		storeSeedMaterializers = append(storeSeedMaterializers, calseed.New(calendarStore, conf.CalendarStore != "sqlite"))
	}
	// CONTACTS/ packs, the same way, into the contacts store.
	if contactsStore != nil {
		storeSeedMaterializers = append(storeSeedMaterializers, conseed.New(contactsStore, conf.ContactsStore != "sqlite"))
	}
	// SOURCES/ packs declare remote-source watchers into the tenant_sources
	// runtime table. Always registered (the store is the shared runtime DB, so
	// Shared()==true reconciles once on the activation origin — the admin
	// node); the poller that acts on the rows is a separate personality.
	if sourceStore != nil {
		storeSeedMaterializers = append(storeSeedMaterializers, srcseed.New(sourceStore))
	}

	// Computed-secret core ops. These consume cleartext from
	// op.Secrets (plumbed onto ctx by processor.ExecCore) and emit
	// the **non-secret derived value** (HMAC digest / base64-encoded
	// credential) at output_path on the response envelope.
	// See internal docs/todo-secret-store.md §4.2 + chassis/ops/.
	pu.Handle([]byte("txco://hmac-sign"), event.OpsHandlerFunc(ops.HMACSign))
	pu.Handle([]byte("txco://hmac-verify"), event.OpsHandlerFunc(ops.HMACVerify))
	pu.Handle([]byte("txco://basic-auth-encode"), event.OpsHandlerFunc(ops.BasicAuthEncode))
	pu.Handle([]byte("txco://basic-auth-verify"), event.OpsHandlerFunc(ops.BasicAuthVerify))

	// Signed claims: sign with an Ed25519 key from the secret store,
	// publish its public half, check a token against a key set. The same
	// secret splice as the ops above; they live in this package because
	// sign reads a node setting (--jwt-sign-max-ttl). See jwt_ops.go.
	jwtD, jwtDepsErr := newJWTDeps(conf)
	if jwtDepsErr != nil {
		cancel()
		return ctx, nil, jwtDepsErr
	}
	pu.Handle([]byte("txco://jwt/sign"), jwtHandler(jwtD, "txco://jwt/sign", jwtSign, jwtSignDefaultInto))
	pu.Handle([]byte("txco://jwt/jwks"), jwtHandler(jwtD, "txco://jwt/jwks", jwtJWKS, jwtJWKSDefaultInto))
	pu.Handle([]byte("txco://jwt/verify"), jwtHandler(jwtD, "txco://jwt/verify", jwtVerify, jwtVerifyDefaultInto))

	// Envelope-shape core ops. `txco://copy` is the path→path
	// primitive that closes the "txcl SET RHS is literal-only" gap
	// (same reason `txco://route` exists in Go). `txco://web-render`
	// composes that with the web-response shape — read a source path,
	// optionally render to HTML, set _txc.web.res.* + halt. Together
	// they cover the "scope N takes scope M's output and returns it
	// as the HTTP response" pattern without an external service.
	pu.Handle([]byte("txco://copy"), event.OpsHandlerFunc(ops.Copy))
	pu.Handle([]byte("txco://web-render"), event.OpsHandlerFunc(ops.WebRender))

	// `txco://html/extract`: one public HTML page in, the values CSS
	// selectors pick out of it as JSON. The fetch dials through the same
	// egress guard as every op dial; per-node fetch and parse slots, a
	// per-tenant in-flight cap and a per-tenant rate bound it (the
	// --html-extract-* flags). See chassis/server/html_extract.go.
	hxDeps, hxErr := newHTMLExtractDeps(conf, guard)
	if hxErr != nil {
		cancel()
		return ctx, nil, hxErr
	}
	pu.Handle([]byte("txco://html/extract"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return htmlExtract(ctx, hxDeps, in)
		}))
	// `txco://html/read`: the same page, as Markdown, a part at a time —
	// the page's text rather than values picked out of it. It shares
	// html/extract's fetcher, document bounds, slots and per-tenant limits
	// (the one tenant allowance covers both). See chassis/server/html_read.go.
	pu.Handle([]byte("txco://html/read"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return htmlRead(ctx, hxDeps, in)
		}))

	// `txco://web/search`: one question to a public search engine under
	// the tenant's own key (BRAVE_SEARCH_KEY, found the way the ai:// ops
	// find theirs), answered with titles, addresses and snippets. The
	// request goes through the same safe fetcher as html/extract, with no
	// redirects, and is bounded the same way (the --web-search-* flags).
	// Never register a bare `txco://web`: builtins resolve by longest
	// prefix, and it would catch every unregistered txco://web/… name.
	// See chassis/server/web_search.go.
	wsDeps, wsErr := newWebSearchDeps(conf, guard, secretsResolver, mc)
	if wsErr != nil {
		cancel()
		return ctx, nil, wsErr
	}
	pu.Handle([]byte("txco://web/search"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return webSearch(ctx, wsDeps, opName, in)
		}))

	// `txco://push/apns`: one Apple push notification to one device,
	// signed with the tenant's own .p8 key (the secret splice, as
	// txco://jwt/sign's). A connection pool and a token per tenant,
	// environment, team and key on this node; every dial through the
	// egress policy; bounded by the --apns-* flags. Never register a bare
	// `txco://push`: builtins resolve by longest prefix. See
	// chassis/server/push_apns.go and chassis/apns.
	apnsD, apnsErr := newAPNsDeps(conf, guard, mc)
	if apnsErr != nil {
		cancel()
		return ctx, nil, apnsErr
	}
	pu.Handle([]byte(apnsName), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return pushAPNs(ctx, apnsD, opName, in)
		}))

	// `txco://web/feed`: one public feed (RSS, Atom, JSON Feed) in, its
	// newest items as JSON. The same safe fetcher as html/extract, any
	// media type (the reader decides from the bytes), bounded by the
	// --web-feed-* flags. See chassis/server/web_feed.go.
	wfDeps, wfErr := newWebFeedDeps(conf, guard)
	if wfErr != nil {
		cancel()
		return ctx, nil, wfErr
	}
	pu.Handle([]byte("txco://web/feed"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return webFeed(ctx, wfDeps, opName, in)
		}))

	// `txco://sendmail`: render + submit an outbound email from the
	// `_sendmail` envelope contract a rule assembled. Struct-based op (needs
	// the real runtime DB for the campaign guard, the mirror snapshot for the
	// per-send From-domain/DKIM reads, the usage sink, and the relay config).
	// The closure passes the PINNED tenant (processor.TenantScope) — the
	// From-domain anti-spoof check must not trust the mutable `_txc.tenant`
	// envelope field.
	mailer := mail.NewMailer(pu.RuntimeDB, pu.RuntimeDialect, pu.Dbc.Snapshot, pu.Usage, logger, mail.Config{
		RelayAddr:     conf.MailRelayAddr,
		RelayTLS:      conf.MailRelayTLS,
		DialTimeout:   time.Duration(conf.MailDialTimeoutMS) * time.Millisecond,
		MaxRecipients: conf.MailMaxRecipients,
		RateLimits:    conf.MailRateLimits,
	})
	// `_sendmail.retain = true` keeps each delivered message's bytes in the
	// content store under the tenant (the reference a later
	// txco://imap/append from_sha adopts). Same byte plane as blob/put and
	// the IMAP head; charged like blob/put, per MiB retained.
	mailer.SetContentStore(fcas, blobIndex)
	pu.Handle([]byte("txco://sendmail"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			p, err := mailer.Send(ctx, processor.TenantScope(ctx), in)
			var retained int64
			for _, r := range gjson.Get(p.Raw, "_sendmail.result.recipients").Array() {
				retained += r.Get("size").Int()
			}
			if retained > 0 {
				blobChargeBytes(ctx, retained, in)
			}
			return p, err
		}))

	// `txco://relay`: the `.forward` primitive — re-send an inbound message
	// VERBATIM (`_relay.raw`) to a new recipient, no re-compose/re-sign, so the
	// original DKIM survives. Shares the sendmail Mailer (same relay transport +
	// campaign guard + From-domain check). Passes BOTH the pinned tenant AND the
	// pinned SOURCE (processor.SourceScope): relay ships arbitrary bytes out
	// under a verified return-path, so it must run only from the inbound-mail
	// path — Relay refuses unless the source is "lmtp".
	pu.Handle([]byte("txco://relay"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return mailer.Relay(ctx, processor.TenantScope(ctx), processor.SourceScope(ctx), in)
		}))

	// `txco://schedule`: enqueue (or cancel/reschedule) a future event into the
	// scheduled_events store. Registered on every node: with no store open
	// (no scheduled personality and no shared --scheduled-store) it answers
	// `_schedule.error` txco_schedule_disabled rather than "op not found" or
	// nothing, so a rule can see that nothing was armed. The closure passes
	// the PINNED tenant (processor.TenantScope) — a scheduled event must fire
	// for the tenant that enqueued it, never a mutable `_txc.tenant`. See
	// chassis/server/schedule.go.
	// The wake channel lets an event put with `promptly` and already due be
	// fired by this node's scheduler at once, as stateWake does for state.
	scheduledWake := make(chan struct{}, 1)
	pu.Handle([]byte("txco://schedule"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return scheduleOp(ctx, scheduledStore, scheduledWake, in)
		}))

	// WebSocket sessions (txco://websocket/{accept,send,reply,close}): the
	// stack's side of a connection the `websocket` personality owns after the
	// web head's Upgrade handoff. Registered unconditionally — on a node
	// without the personality every op answers `_websocket.error
	// txco_websocket_disabled` rather than "op not found", so a stack can
	// branch. Tenant pinned from ctx; `reply` also gates on the pinned source.
	// See chassis/server/websocket_ops.go + personality/websocket.
	wsCtrl := websocketp.NewController(ctx, pu)
	// Cross-node delivery (--websocket-relay): the directory of session
	// owners lives in the shared KV store, the messages ride the named relay
	// backend. Both must be there or the flag is a misconfiguration — fail
	// the boot rather than serve a node that silently answers
	// session_not_found for every session on another node.
	if conf.WebsocketRelay != "" {
		if !kvShared {
			cancel()
			return ctx, nil, fmt.Errorf("--websocket-relay=%s needs a shared --kvstore (redis); the session directory cannot live in a node-local store", conf.WebsocketRelay)
		}
		relay, rerr := websocketp.OpenRelay(conf.WebsocketRelay, websocketp.RelayConfig{
			NodeID:  resolveUsageNodeID(conf.Fqdn),
			Logger:  logger,
			Handler: wsCtrl.Local(),
		})
		if rerr != nil {
			cancel()
			return ctx, nil, fmt.Errorf("websocket relay %q: %w", conf.WebsocketRelay, rerr)
		}
		// A dedicated handle with no TTL clamp: --kv-max-ttl guards authors'
		// keys and must not shorten a session lease.
		wsCtrl.SetRelay(relay, websocketp.NewKVDirectory(kvstore.New(kv, 0, 0), 0))
		logger.Info("websocket relay enabled",
			zap.String("relay", conf.WebsocketRelay), zap.String("node", relay.Node()))
	}
	wsD := websocketDeps{reg: wsCtrl}
	for name, fn := range map[string]func(context.Context, websocketDeps, []byte) (event.Payload, error){
		"txco://websocket/accept": websocketAccept,
		"txco://websocket/send":   websocketSend,
		"txco://websocket/reply":  websocketReply,
		"txco://websocket/close":  websocketClose,
	} {
		fn := fn
		pu.Handle([]byte(name), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return fn(ctx, wsD, in)
			}))
	}

	// Shared screens (txco://surface/{redeem,attach}): a WebSocket session
	// becomes one end of a share, and its frames then move through the hub
	// with no run. Always built, like the attachment registry it binds
	// into: the ops refuse in-band until a personality that grants shares
	// (irc) installs itself in the hub. See chassis/server/surface_ops.go.
	surfaceLim := surface.Limits{
		Asks: conf.SurfaceAsks, PerAccount: conf.SurfaceWatchConns, Shares: conf.SurfaceShares, DayBytes: int64(conf.SurfaceDayBytes), Rate: conf.SurfaceRate,
		Input:   conf.SurfaceInput,
		Self:    conf.SurfaceSelf,
		DropMax: int64(conf.SurfaceDropMax), DropsDay: conf.SurfaceDropsDay, DropDayBytes: int64(conf.SurfaceDropDayBytes),
	}
	if v := strings.TrimSpace(conf.SurfaceMaxAge); v != "" {
		d, derr := time.ParseDuration(v)
		if derr != nil || d == 0 {
			cancel()
			return ctx, nil, fmt.Errorf("--surface-max-age=%q is not a duration", v)
		}
		surfaceLim.MaxAge = d
	}
	pu.Surface = surface.New(kvstore.New(kv, 0, 0), resolveUsageNodeID(conf.Fqdn), surfaceLim, logger)
	if mc != nil {
		pu.Surface.Measure(mc.Meter)
	}
	// Files dropped into a shared screen (--surface-drops): kept beside the
	// share, by URLs the hub gives its publisher. On this node's disk, the
	// web head takes and serves them; anywhere else, the backend does.
	var surfaceDisk *surface.DiskDrops
	switch name := strings.TrimSpace(conf.SurfaceDrops); {
	case name == "", name == "off":
	case !conf.SurfaceInput:
		logger.Warn("surface drops not opened: they need --surface-input", zap.String("drops", name))
	case name == "disk":
		d, derr := surface.NewDiskDrops(conf.SurfaceDropsDir, signedURLBase(conf), logger)
		if derr != nil {
			cancel()
			return ctx, nil, fmt.Errorf("surface drops on disk: %w", derr)
		}
		surfaceDisk = d
		pu.Surface.SetDrops(d)
		logger.Info("surface drops on this node's disk", zap.String("dir", conf.SurfaceDropsDir), zap.String("base", signedURLBase(conf)))
	default:
		d, derr := surface.OpenDropStore(name, surface.DropStoreConfig{Logger: logger})
		if derr != nil {
			cancel()
			return ctx, nil, fmt.Errorf("surface drops %q: %w", name, derr)
		}
		pu.Surface.SetDrops(d)
		logger.Info("surface drops enabled", zap.String("drops", name))
	}
	// Images irc clients put to show in a chat (--irc-uploads): kept by a
	// store, by URLs it signs, and opened by links the _irc stack makes
	// (txco://upload/open). On this node's disk, the web head takes and
	// serves them; anywhere else, the backend does.
	var uploadsDisk *uploads.Disk
	if name := strings.TrimSpace(conf.IRCUploads); name != "" && name != "off" {
		ttl, terr := time.ParseDuration(conf.IRCUploadTTL)
		if terr != nil || ttl <= 0 {
			cancel()
			return ctx, nil, fmt.Errorf("--irc-upload-ttl=%q is not a duration", conf.IRCUploadTTL)
		}
		if kv == nil {
			cancel()
			return ctx, nil, errors.New("--irc-uploads needs a KV store: uploads' records are kept there")
		}
		var store uploads.Store
		if name == "disk" {
			d, derr := uploads.NewDisk(conf.IRCUploadsDir, signedURLBase(conf), ttl+time.Hour, logger)
			if derr != nil {
				cancel()
				return ctx, nil, fmt.Errorf("irc uploads on disk: %w", derr)
			}
			uploadsDisk, store = d, d
		} else {
			s, serr := uploads.Open(name, uploads.StoreConfig{Logger: logger})
			if serr != nil {
				cancel()
				return ctx, nil, fmt.Errorf("irc uploads %q: %w", name, serr)
			}
			store = s
		}
		pu.Uploads = uploads.New(store, kvstore.New(kv, 0, 0), "_txc.uploads", uploads.Limits{
			Max: int64(conf.IRCUploadMax), PerDay: int64(conf.IRCUploadsDay), BytesPerDay: int64(conf.IRCUploadDayBytes), TTL: ttl,
		}, logger)
		logger.Info("irc uploads enabled", zap.String("store", name), zap.Duration("ttl", ttl))
	}
	uploadD := uploadDeps{up: pu.Uploads, log: logger}
	pu.Handle([]byte("txco://upload/open"), event.OpsHandlerFunc(
		func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
			return uploadOpen(ctx, uploadD, in)
		}))

	// Between nodes (--surface-relay): the directory of shares is in the
	// shared KV store and the frames ride the named relay backend. As for
	// --websocket-relay, a node-local store makes the flag a
	// misconfiguration, and the boot fails rather than serve a node that
	// can't find a share another node publishes.
	//
	// Only a node with the websocket personality opens it: a share's ends
	// are WebSocket sessions, so no other node can publish or watch one,
	// and the relay is a broker connection a fleet has only so many of.
	switch open, serr := surfaceRelayWanted(conf.SurfaceRelay, conf.Personalities, kvShared); {
	case serr != nil:
		cancel()
		return ctx, nil, serr
	case open:
		if rerr := pu.Surface.OpenRelay(conf.SurfaceRelay); rerr != nil {
			cancel()
			return ctx, nil, fmt.Errorf("surface relay %q: %w", conf.SurfaceRelay, rerr)
		}
		logger.Info("surface relay enabled", zap.String("relay", conf.SurfaceRelay))
	case conf.SurfaceRelay != "":
		logger.Info("surface relay not opened: this node has no websocket personality", zap.String("relay", conf.SurfaceRelay))
	}
	surfaceD := surfaceDeps{hub: pu.Surface, reg: pu.Attachments, usage: pu.Usage, node: resolveUsageNodeID(conf.Fqdn), log: logger}
	for name, fn := range map[string]func(context.Context, surfaceDeps, []byte) (event.Payload, error){
		"txco://surface/redeem": surfaceRedeem,
		"txco://surface/attach": surfaceAttach,
	} {
		fn := fn
		pu.Handle([]byte(name), event.OpsHandlerFunc(
			func(ctx context.Context, opName string, in, out []byte) (event.Payload, error) {
				return fn(ctx, surfaceD, in)
			}))
	}

	// start controllers
	adminCtrl := admin.NewController(ctx, pu)
	// Wire the artifact store into the admin controller so its
	// mutating handlers can publish event payloads when fleet-sync
	// producer is enabled. Nil-safe; handlers gate on FeedSink != nop.
	adminCtrl.SetArtifactStore(astore)
	// Wire the filecas store so activation can persist FILES/ asset bytes
	// content-addressed. Nil-safe (gated on a configured store).
	adminCtrl.SetFileCAS(fcas)
	adminCtrl.SetDatasetCache(dsCache)
	// Blob name index for the stack-blobs inspect endpoint (drift check +
	// `txco data pull`). Same index the runtime ops write.
	adminCtrl.SetBlobIndex(blobIndex)
	// Read-only `txco notebook …` window over the notebook store. Nil-safe.
	adminCtrl.SetNotebookStore(notebookStore)
	adminCtrl.SetConnections(connSvc)
	// Wire the declarative store-seed reconciler so activation materialises
	// VECTORS/ (+ later KV/) packs into the runtime stores. Built from whatever
	// seedable stores opened above; nil-safe when none did.
	if len(storeSeedMaterializers) > 0 {
		adminCtrl.SetStoreReconciler(storeseed.NewReconciler(storeSeedMaterializers...))
	}
	// Wire the vector store for the inspect/teardown endpoints (`txco vector
	// ls/show/diff/rm`). Only when the store opened (verr == nil).
	if verr == nil {
		adminCtrl.SetVectorStore(vstore)
	}
	// Read-only `txco source status` window over the runtime source store.
	adminCtrl.SetSourceStore(sourceStore)
	// Cross-node room fan-out (fleet). Empty --room-relay keeps rooms in-process
	// (single node). A relay-open failure degrades to in-process rather than
	// crashing — room chat is best-effort, unlike trace/control.
	if conf.RoomRelay != "" {
		if rerr := adminCtrl.EnableRoomRelay(conf.RoomRelay); rerr != nil {
			logger.Warn("room relay disabled — rooms stay single-node",
				zap.String("relay", conf.RoomRelay), zap.String("err", rerr.Error()))
		} else {
			logger.Info("room relay enabled", zap.String("relay", conf.RoomRelay))
		}
	}
	// LMTP head needs a MailResolver for per-recipient routing. The
	// data-plane resolver (`*DBResolver` wrapping the yamlResolver)
	// implements MailResolver directly. Assigning through the
	// interface lets a nil concrete resolver convert cleanly — the
	// LMTP head's per-rcpt loop nil-checks before calling, so an
	// embedder without ingress configured still gets a functional
	// head that default-denies every delivery.
	var mailResolver ingress.MailResolver = resolver

	webCtrl := web.NewController(ctx, pu, traceSink)
	// The web head mints a session id on every upgrade request and, when the
	// run recorded an accept, hands the socket to the websocket controller.
	webCtrl.SetWebSocket(wsCtrl)
	// --dns-challenge-store: the shared backend needs the shared KV or each
	// nameserver would serve only the challenges it wrote itself — fail the
	// boot, on EVERY node (a typo in a fleet-wide env var should not wait
	// for the dns node to restart), rather than serve a head that answers
	// half the CA's validations. Same shape as the --websocket-relay guard
	// above; the selector is the one NewController uses.
	if _, cerr := dnsp.ChallengeBackend(conf.DNSChallengeStore, kvShared); cerr != nil {
		cancel()
		return ctx, nil, cerr
	}
	if strings.EqualFold(strings.TrimSpace(conf.DNSChallengeStore), dnsp.ChallengeBackendKV) && kv == nil {
		cancel()
		return ctx, nil, fmt.Errorf("--dns-challenge-store=kv: this node opened no KV store")
	}
	dnsCtrl := dnsp.NewController(ctx, pu)
	if strings.Contains(conf.Personalities, "dns") && strings.TrimSpace(conf.DNSChallengeStore) != "" {
		logger.Info("dns challenge store selected", zap.String("store", conf.DNSChallengeStore))
	}

	// AI-gateway inlet (POST /v1/messages on the web head): one stack
	// round-trip, then a byte-transparent proxy to the configured
	// Anthropic-compatible upstream. Self-gates per tenant on the
	// existence of an _llm stack; a bad --llm-upstream-url fails loudly
	// here at boot rather than at first request.
	llmGateway, lerr := llmgw.New(ctx, pu, resolver, guard)
	if lerr != nil {
		cancel()
		return ctx, nil, lerr
	}
	// The serving half of txco://blob/send.
	if fcas != nil {
		webCtrl.SetBlobOpener(sentOpener(staticStore, fcas, int64(conf.FileCASMaxFileBytes)))
	}
	webCtrl.SetLLMGateway(llmGateway.HandleMessages, llmGateway.HandleCountTokens)

	// Capability inlet (POST /v1/cap/{name} on the web head): a run this
	// chassis dispatched to a node calls back with its run grant; the grant
	// gateway decides it and the stack that declares the capability runs it
	// (the tenant's `_cap` stack when none does). Only where there is a
	// gateway to decide (an identity store).
	if grantGateway != nil {
		webCtrl.SetCapGateway(capgw.New(ctx, pu, grantGateway, capDecls).Handle)
		// …and the sandbox inlet beside it (POST /v1/sandbox/{name}): a
		// command on another machine opens a sandbox with the same token.
		webCtrl.SetSandboxGateway(grantGateway.HandleSandbox)
	}

	// The serving half of txco://drive/send.
	if driveStore != nil {
		webCtrl.SetDriveOpener(driveSentOpener(driveStore))
	}
	// The serving half of txco://drive/sign. Mounted only when this node can
	// both verify a token and read the store — otherwise the path is an
	// ordinary one the catch-all answers.
	if driveStore != nil && driveSigner != nil {
		webCtrl.SetSignedHandler(signedHandler(driveStore, driveSigner, pu.Admission, pu.Logger))
	}
	// And of --surface-drops=disk: where a shared screen's drops are put
	// and fetched.
	if surfaceDisk != nil {
		webCtrl.SetDropHandler(surfaceDisk)
	}
	// And of --irc-uploads=disk: where an upload is put and fetched.
	if uploadsDisk != nil {
		webCtrl.SetUploadHandler(uploadsDisk)
	}

	// The login resolver (chassis/authn) the four credential heads share —
	// IMAP, CalDAV, CardDAV, WebDAV: one login cache and one set of
	// throttles (--login-rate), so a guess over one head spends the same
	// budget as a guess over another. nil when the identity store did not
	// open on this node; every login then answers "temporary failure".
	var logins *authn.Resolver
	if identityStore != nil {
		logins = authn.NewResolver(identityStore, authn.ResolverConfig{
			Rate: conf.LoginRate,
			TenantID: func(ctx context.Context, slug string) (string, error) {
				return lookupTenantID(ctx, dbc.Snapshot, slug)
			},
		})
	}

	// Calendar personality (CalDAV + ICS feeds on the web head under
	// --calendar-path-prefix). The controller owns the store, the login
	// cache/throttles and the `_calendar` lanes; the web head mounts its
	// handler. Off (a 404 on the prefix) unless `calendar` is in
	// --personalities and the store opened.
	calCtrl := calendarp.NewController(ctx, pu, calendarStore, resolver)
	calCtrl.SetAuth(logins)
	if calCtrl.Enabled() {
		webCtrl.SetCalendar(calCtrl.Handler(), calCtrl.Prefix())
	}
	// Contacts personality (CardDAV on the web head under
	// --contacts-path-prefix), the calendar's sibling: same shape, its own
	// store, lanes and prefix.
	conCtrl := contactsp.NewController(ctx, pu, contactsStore, resolver)
	conCtrl.SetAuth(logins)
	if conCtrl.Enabled() {
		webCtrl.MountDAV("/.well-known/carddav", conCtrl.Prefix(), conCtrl.Handler())
	}
	// WebDAV personality (the drive store on the web head under
	// --drive-path-prefix): a plain file tree per account, no well-known
	// path (WebDAV has no discovery — the mount URL is the prefix itself).
	wdCtrl := webdavp.NewController(ctx, pu, driveStore, resolver)
	wdCtrl.SetAuth(logins)
	if wdCtrl.Enabled() {
		webCtrl.MountDAV("", wdCtrl.Prefix(), wdCtrl.Handler())
	}
	// Git personality (smart HTTP on the web head under --git-path-prefix):
	// clone, fetch and push of a tenant's repositories by a stock git
	// client, signed in through the same login resolver with
	// git:<repo>:fetch|push scopes. The repositories are rows in the git
	// index (deps.Git) and objects in the filecas store; the loader is the
	// one the txco://repo/* ops above use.
	var gitLoader gitp.RepoLoader
	if gitRepos != nil {
		gitLoader = gitRepos
	}
	gitCtrl := gitp.NewController(ctx, pu, gitLoader, resolver)
	gitCtrl.SetAuth(logins)
	if gitCtrl.Enabled() {
		webCtrl.MountDAV("", gitCtrl.Prefix(), gitCtrl.Handler())
	}
	// IPP personality (a stack presented as a PRINTER): it claims whole
	// hostnames — `ipp.<zone>` — rather than a path on everyone's, so it is a
	// host mount, not a DAV mount. Documents stream into the file CAS; a
	// client signs in through the same login resolver as the heads above,
	// as the principal its printer row (txco://ipp/printer) is granted to.
	ippCtrl := ippp.NewController(ctx, pu, ippStore, resolver)
	ippCtrl.SetFileCAS(fcas)
	ippCtrl.SetBlobIndex(blobIndex)
	ippCtrl.SetAuth(logins)
	if ippCtrl.Enabled() {
		webCtrl.MountHost(ippp.IsIPPHost, ippCtrl.Handler())
	}

	// attach: the head a machine dials with `txco attach`. With no listener
	// of its own (--attach-listen-addrs empty) it is served by the web head
	// on exactly the hostname of --attach-public-url, as ipp is on its own:
	// no port, and no stack ever sees a request for that host.
	attachCtrl := attachp.NewController(ctx, pu, attachSvc)
	if host := attachCtrl.MountHost(); host != "" {
		webCtrl.MountHost(attachp.MatchHost(host), attachCtrl.Handler())
	}

	// Bundled TLS: when --web-tls-addr is set the chassis terminates TLS
	// itself, obtaining + renewing wildcard certs for delegated zones via
	// in-process ACME DNS-01 against its OWN authoritative DNS head (the
	// solver writes the _acme-challenge into the dns head's challenge store,
	// which that head serves). Requires the 'dns' personality.
	//
	// The IMAP head shares the manager: with `imap` active, --imap-tls-addrs
	// set and no cert files given, the manager is built even when
	// --web-tls-addr is empty, and --imap-hostname joins the managed set.
	// The TCP head shares the manager as well: a `;tls` listener in
	// --tcp-listen-addrs without `;self-signed` serves managed certificates
	// by SNI (see tcp.ListenerSpec).
	tcpCtrl := tcp.NewController(ctx, pu)
	// The resolver detect-tenant routes the connect run with: the head
	// asks it again before each later event, so a connection does not
	// outlive its inlet (tcp.pin).
	tcpCtrl.SetResolver(resolver)
	// What protocol handlers are built with (tcp.Env): the notebook store
	// and a KV handle with no TTL clamp (--kv-max-ttl guards authors'
	// keys, not the chassis's own leases), as the websocket directory has.
	tcpDeps := tcp.Deps{
		NodeID:   resolveUsageNodeID(conf.Fqdn),
		Notebook: notebookStore,
		// Every backend but the bundled SQLite one is a database the nodes share.
		NotebookShared: notebookStore != nil && conf.NotebookStore != "sqlite",
		KVShared:       conf.KVStore == redisstore.StoreName,
		// A handler's own fetches (irc's link previews) dial through the
		// same guard as every op's.
		Egress: guard,
	}
	if kv != nil {
		tcpDeps.KV = kvstore.New(kv, 0, 0)
	}
	tcpCtrl.SetDeps(tcpDeps)
	tcpWantsManagedCert := tcpCtrl.WantsManagedTLS()
	imapCtrl := imapp.NewController(ctx, pu, imapStore)
	imapCtrl.SetAuth(logins)
	imapCtrl.SetFileCAS(fcas)
	imapCtrl.SetBlobIndex(blobIndex)
	// --imap-self-signed (txco dev) mints its own certificate in the head
	// and must not pull the ACME manager in — in dev there is no dns head
	// or CA behind it, and a managed config with no certificate fails every
	// handshake.
	imapWantsManagedCert := strings.Contains(conf.Personalities, "imap") &&
		len(nonEmptyStrings(conf.IMAPTLSAddrs)) > 0 && !conf.IMAPSelfSigned &&
		strings.TrimSpace(conf.IMAPTLSCertFile) == "" && strings.TrimSpace(conf.IMAPTLSKeyFile) == ""
	if strings.TrimSpace(conf.IMAPTLSCertFile) != "" || strings.TrimSpace(conf.IMAPTLSKeyFile) != "" {
		cert, cerr := tls.LoadX509KeyPair(conf.IMAPTLSCertFile, conf.IMAPTLSKeyFile)
		if cerr != nil {
			cancel()
			return nil, nil, fmt.Errorf("imap TLS cert files: %w", cerr)
		}
		imapCtrl.SetTLSConfig(&tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	}
	// --web-tls-self-signed (txco dev --ipp) serves --web-tls-addr with a
	// certificate minted on disk and, like --imap-self-signed, must not pull
	// the ACME manager in: in dev there is no dns head or CA behind it. The
	// file is kept across restarts so a print client trusts it ONCE.
	webWantsManagedCert := strings.TrimSpace(conf.WebTLSAddr) != "" && !conf.WebTLSSelfSigned
	if strings.TrimSpace(conf.WebTLSAddr) != "" && conf.WebTLSSelfSigned {
		dir := strings.TrimSpace(conf.WebTLSSelfSignedCertDir)
		if dir == "" {
			dir = "./chassis/data"
		}
		if merr := os.MkdirAll(dir, 0o755); merr != nil {
			cancel()
			return nil, nil, fmt.Errorf("web self-signed TLS: %w", merr)
		}
		hosts := append(append([]string{}, txtls.DevSelfSignedHosts...), nonEmptyStrings(conf.WebTLSSelfSignedHosts)...)
		t, minted, serr := txtls.LoadOrMintSelfSigned(filepath.Join(dir, "web-selfsigned.crt"), filepath.Join(dir, "web-selfsigned.key"), hosts)
		if serr != nil {
			cancel()
			return nil, nil, fmt.Errorf("web self-signed TLS: %w", serr)
		}
		t.NextProtos = []string{"h2", "http/1.1"}
		webCtrl.SetTLSConfig(t)
		logger.Warn("web head is serving a SELF-SIGNED certificate (--web-tls-self-signed): dev only — a client must be told to trust it",
			zap.String("cert", filepath.Join(dir, "web-selfsigned.crt")), zap.Bool("minted", minted), zap.Strings("hosts", hosts))
	}
	var certMgr *txtls.Manager
	if webWantsManagedCert || imapWantsManagedCert || tcpWantsManagedCert {
		if !strings.Contains(conf.Personalities, "dns") {
			logger.Warn("bundled TLS requested without the 'dns' personality: ACME DNS-01 has no authoritative server to answer challenges — enable 'dns', terminate TLS at a front proxy, or (imap) pass cert files")
		}
		m, mErr := txtls.NewManager(txtls.Options{
			// Captured as an interface VALUE: the controller's store must
			// already be final here (NewController selects it), or the
			// solver writes to one store while the head reads another.
			Publisher:   dnsCtrl.ChallengeStore(),
			Email:       conf.ACMEEmail,
			CA:          conf.ACMECA,
			CARootFile:  conf.ACMECARootFile,
			StorageDSN:  conf.CertStorageDSN,
			StoragePath: conf.CertStoragePath,
			Resolvers:   conf.ACMEDNSResolvers,
			Logger:      logger,
		})
		if mErr != nil {
			cancel()
			return nil, nil, fmt.Errorf("bundled TLS: %w", mErr)
		}
		certMgr = m
		if webWantsManagedCert {
			webCtrl.SetTLSConfig(certMgr.TLSConfig())
		}
		if imapWantsManagedCert {
			// A copy with no ALPN: the web config advertises h2, which an
			// IMAP client must never be offered.
			t := certMgr.TLSConfig().Clone()
			t.NextProtos = nil
			imapCtrl.SetTLSConfig(t)
		}
		if tcpWantsManagedCert {
			// No ALPN either: a raw protocol client is not an HTTP client.
			t := certMgr.TLSConfig().Clone()
			t.NextProtos = nil
			tcpCtrl.SetTLSConfig(t)
		}
	}

	// grant: the Unix socket the launcher (`txco sandbox`) asks on. Listed
	// and unable to listen is fatal: a node that was meant to answer and
	// does not is worse than one that will not start.
	var grantSock controller = idle{}
	if personalityOn(conf.Personalities, "grant") {
		if grantGateway == nil {
			cancel()
			return nil, nil, errors.New("the 'grant' personality needs the identity store, and this node opened none (auth.db failed to open at boot; see the log)")
		}
		path := strings.TrimSpace(conf.GrantSocket)
		if path == "" {
			path = grantsock.DefaultPath(conf.DbRoot)
		}
		sock, serr := grantsock.New(ctx, logger, grantGateway, path)
		if serr == nil {
			serr = sock.Listen()
		}
		if serr != nil {
			cancel()
			return nil, nil, serr
		}
		grantSock = sock
	}

	controllers := []controller{
		grantSock,
		cronp.NewController(ctx, pu, cq),
		scheduledp.NewController(ctx, pu, scheduledStore, scheduledWake),
		// state: presents committed state transitions into each tenant's
		// _state/0 (the 'state' personality); closes each claim at
		// acceptance, not completion.
		statep.NewController(ctx, pu, stateStore, stateWake),
		// source: polls remote mailboxes (the 'source' personality). Off unless
		// 'source' is in --personalities; shares the egress guard so a source
		// can't be pointed at private space.
		sourcep.NewController(ctx, pu, sourceStore, guard),
		tcpCtrl,
		webCtrl,
		// websocket: no listener of its own — sessions arrive through the web
		// head's Upgrade handoff. Off unless 'websocket' AND 'web' are in
		// --personalities; Stop() is the only drain hijacked sockets get.
		wsCtrl,
		adminCtrl,
		sweep.NewController(ctx, pu, driveStore),
		lmtp.NewController(ctx, pu, mailResolver),
		// mailmap: a Postfix tcp_table responder answering the edge MTA's
		// relay_domains lookup against tenant_hostnames. Shares the SAME
		// mailResolver as the LMTP head so an accept decision can never
		// drift from a route decision. Off unless 'mailmap' is in
		// --personalities AND --mailmap-listen-addrs is set.
		mailmapp.NewController(ctx, pu, mailResolver),
		// attach: the listener a machine dials with `txco attach`. Off
		// unless 'attach' is in --personalities AND --attach-listen-addrs
		// is set.
		attachCtrl,
		// attachlink: this chassis as an attached machine. No listener: it
		// dials out. Off unless 'attachlink' is in --personalities AND
		// --attach-home is set, as `txco attach` sets them.
		attachlinkp.NewController(ctx, pu),
		dnsCtrl,
		imapCtrl,
		calCtrl,
		conCtrl,
		wdCtrl,
		gitCtrl,
		ippCtrl,
		controlapply.NewController(ctx, pu, adminCtrl, fsrc, astore),
		controlpublish.NewController(ctx, pu, fsink),
	}

	// Background services: overlay-registered long-running loops the chassis
	// owns (started/stopped with the controllers above). Inert when none are
	// named (single-node default). They drive per-tenant admission state
	// through the admin controller's Gate; each reads its own backend config
	// (e.g. a shared-Postgres DSN) from its env in its constructor.
	bgsvcs, bgerr := bgservice.Open(conf.BackgroundServices, bgservice.Config{
		Logger: logger,
		Gate:   adminCtrl,
		NodeID: resolveUsageNodeID(conf.Fqdn),
	})
	if bgerr != nil {
		// Nothing has started, but the socket is made: take it down rather
		// than leave it for the next boot.
		grantSock.Stop()
		cancel()
		return ctx, nil, bgerr
	}
	for _, svc := range bgsvcs {
		controllers = append(controllers, svc)
	}

	// Start all controllers.
	for _, c := range controllers {
		c.Start()
	}

	// Self-serve the structured-host suffix's DNS: seed (idempotent) the
	// system-owned wildcard zone for --structured-host-suffix so the chassis is
	// authoritative for e.g. stacks.thanks.computer, and backfill per-host DKIM
	// keys for structured hosts minted before the 0017 columns. Runs AFTER
	// Start() — the admin controller's tenants store and the dns head's OnReload
	// are wired there; EnsureStructuredSuffixZone / Backfill reload the mirror,
	// so the dns snapshot rebuilds with the zone + per-host records. Control-
	// plane only (admin personality) + opt-in (--structured-dns-self); data-
	// plane nodes skip it and pick up the zone via fleet-sync.
	if conf.StructuredDNSSelf && strings.TrimSpace(conf.StructuredHostSuffix) != "" &&
		strings.Contains(conf.Personalities, "admin") {
		if err := adminCtrl.EnsureStructuredSuffixZone(ctx); err != nil {
			logger.Error("seed structured-suffix DNS zone failed", zap.Error(err))
		}
		if n, err := adminCtrl.BackfillStructuredHostDKIM(ctx); err != nil {
			logger.Error("backfill structured-host DKIM keys failed", zap.Error(err))
		} else if n > 0 {
			logger.Info("backfilled per-host DKIM keys", zap.Int("count", n))
		}
	}

	// Bundled TLS: with the dns head's initial zone snapshot now built,
	// obtain/renew the apex + wildcard cert per delegated zone, and recompute
	// that set whenever zones change — chained AFTER the dns head's own
	// snapshot rebuild on the same OnReload, so origins are already fresh.
	// manageCerts reads the atomic snapshot only (no Dbc lock), so it's safe
	// inside the OnReload hook (which runs while Dbc.Mu is held).
	if certMgr != nil {
		// certMu serializes cert passes so two reloads can't run overlapping
		// ACME obtains; Manage itself is idempotent (valid certs → fast).
		var certMu sync.Mutex
		manageCerts := func() {
			certMu.Lock()
			defer certMu.Unlock()
			domains := txtls.WildcardDomains(dnsCtrl.Origins())
			if imapWantsManagedCert && strings.TrimSpace(conf.IMAPHostname) != "" {
				domains = append(domains, strings.TrimSuffix(strings.TrimSpace(conf.IMAPHostname), "."))
			}
			if err := certMgr.Manage(ctx, domains); err != nil {
				logger.Error("bundled TLS manage failed",
					zap.Strings("domains", domains), zap.String("err", err.Error()))
			}
		}
		go manageCerts() // initial obtain off the boot path
		if dbc != nil {
			prev := dbc.OnReload
			dbc.OnReload = func(db *sql.DB) error {
				var err error
				if prev != nil {
					err = prev(db)
				}
				// ACME is network-bound — a DNS-01 obtain for a freshly minted
				// host can take tens of seconds. The OnReload chain runs off
				// Dbc.Mu now, but it still gates the mirror swap (readers keep
				// the PREVIOUS snapshot until every hook returns), so a
				// synchronous Manage here would delay every reload by a whole
				// obtain. Run it in the background; certMu serializes passes.
				go manageCerts()
				return err
			}
		}
	}

	go func() {

		for {
			stop := false
			select {
			case envelope := <-bus:
				if envelope != nil {
					eventRaw := envelope.Payload.Raw
					if logger.Core().Enabled(zap.DebugLevel) {
						logger.Debug("✉️", zap.String("raw", eventRaw))
					}

					// Drain: while this node is bleeding out of its load
					// balancer (SIGUSR1; SIGUSR2 to resume) or shutting down
					// (drainBeforeStop), refuse new work from peers that
					// retry or fail over — web 503 + Retry-After, LMTP 451 —
					// before dispatch. Internal work (a claimed scheduled
					// event, a cron job, an IMAP lane) still runs: refused,
					// it would be lost rather than retried. In-flight
					// requests finish normally; /healthz reports 503 so the
					// LB stops routing new traffic here.
					if admission.IsDraining() && refusedWhileDraining(envelope.Src) {
						emitDrainResponse(envelope)
						continue
					}

					// Every event enters the editable _sys/boot pipeline
					// (pinned to _sys); detect-tenant resolves the real
					// tenant and re-tenants into it, or _sys/boot 404s an
					// unrouted request. --ingress-miss-action=reject is the
					// hard opt-out: bare 404 without the boot pipeline.
					raw, stage := dispatchEnvelope(envelope.Payload.Raw, conf.IngressMissAction)
					// The envelope's rid is the run's name everywhere — the
					// trace, the usage line, the live-run registry, `@rid` in
					// a rule. Most inlets stamp it on the payload and the
					// context themselves; for one that minted it in
					// PackageJSON alone (inspect), stamp it here, so a run is
					// nameable whichever door it came in by.
					if !gjson.Get(raw, "_txc.rid").Exists() {
						raw, _ = sjson.Set(raw, "_txc.rid", envelope.Rid)
					}
					if v, _ := envelope.Ctx.Value(config.CtxKeyRid).(string); v == "" {
						envelope.Ctx = context.WithValue(envelope.Ctx, config.CtxKeyRid, envelope.Rid)
					}
					envelope.Payload.Raw = raw

					if stage == stageNoRoute {
						// reject mode: bypass the processor and emit a
						// chassis-built 404 directly. The web inlet's
						// response writer reads the synthetic envelope
						// the same way it reads any stack-emitted
						// response. Log here (not in
						// emitNoRouteResponse) so operators see *which*
						// Host got rejected without firing up a trace.
						logger.Info("ingress reject (no_route)",
							zap.String("req_host", gjson.Get(raw, "_txc.web.req.host").String()),
							zap.String("rid", envelope.Rid),
							zap.String("src", gjson.Get(raw, "_txc.src").String()),
							zap.String("path", gjson.Get(raw, "_txc.web.req.url.path").String()))
						emitNoRouteResponse(envelope)
						continue
					}

					// A spooled request body (chassis/webbody) is held by the
					// run for as long as it runs: the handler that spooled it
					// may give up first (a deadline, a client gone) while a
					// scope is still reading the file.
					reqBody := webbody.From(envelope.Ctx)
					if reqBody != nil {
						reqBody.Retain()
					}
					endInflight := inflight.Begin()
					go func() {
						defer endInflight()
						if reqBody != nil {
							defer reqBody.Release()
						}
						// Per-request admission lease: the concurrency gate
						// (processor) registers its slot-release on this lease;
						// the defer frees it when the request goroutine returns
						// (pipeline done OR continuation suspend). Nil-safe +
						// idempotent, so deferring unconditionally is fine.
						lease := admission.NewLease()
						defer lease.Release()
						reqCtx := admission.WithLease(envelope.Ctx, lease)
						// The live-run registry: this run, by rid, for as long
						// as this goroutine runs it, on a context an abort
						// (`txco abort`, txco://run/abort) can cancel. The
						// processor's pin sites keep the entry current.
						reqCtx, endLive := pu.Live.Register(reqCtx, envelope.Rid, envelope.Src)
						defer endLive()
						// Usage attribution reads the tenant from immutable
						// pipeline state, not the mutable response envelope: an
						// author-controlled stack can rewrite `_txc.tenant`, so
						// billing trusts the pinned tenant the processor records
						// into this observer instead. See processor.TenantObserver.
						tenantObs := processor.NewTenantObserver()
						// An inlet that delivers from a durable outbox asks
						// to hear the moment the run is accepted for a
						// tenant (routed + admitted, before the stack
						// runs); the processor sends it through the same
						// observer. Nil for every other inlet.
						tenantObs.NotifyAccepted(envelope.Accepted)
						reqCtx = processor.WithTenantObserver(reqCtx, tenantObs)
						// kick off processor at the resolved entry stage.
						// runWithTrace wraps pu.Run with the per-request
						// tracer when tracing is enabled (mode != off); when
						// off, it's a direct call into pu.Run.
						reqStart := time.Now()
						finalPayload, fuelUsed, runErr := runWithTrace(reqCtx, pu, traceSink, envelope, raw, stage, usageSink != nil, telemetryProc != nil)
						if runErr != nil {
							logger.Warn("error adding event", zap.String("err", runErr.Error()))
						}
						// Trusted outcome for an inlet that asked for it: tenant +
						// stack come from the observer the processor pinned into,
						// never from the envelope a stack could rewrite.
						if envelope.ResultCh != nil {
							tenant, _ := tenantObs.Tenant()
							stack, _ := tenantObs.Stack()
							ingressKey, verified := tenantObs.Route()
							result := event.DispatchResult{
								Payload:          event.Payload{Raw: string(finalPayload), Type: event.JSON},
								Tenant:           tenant,
								Stack:            stack,
								Ingress:          ingressKey,
								HostnameVerified: verified,
								Err:              runErr,
							}
							// An aborted run's context is done, but its inlet
							// is still waiting to hear how it ended (so a
							// durable outbox marks it, rather than retries it).
							if _, aborted := processor.AbortCause(reqCtx); aborted {
								select {
								case envelope.ResultCh <- result:
								case <-time.After(abortAnswerWait):
								}
							} else {
								select {
								case envelope.ResultCh <- result:
								case <-reqCtx.Done():
								}
							}
						}

						// calculate response time
						resTime := int64(time.Since(reqStart) / time.Millisecond)

						// Usage event. This is the single convergence
						// point for every source; the processor emits
						// its response from several branches, but they
						// all funnel back here. The tenant is read from
						// the immutable observer the processor pinned —
						// NOT the response envelope, whose `_txc.tenant`
						// an author-controlled stack can rewrite. Fall
						// back to the ingress-stamped request (`_sys` for
						// unrouted) when nothing was pinned.
						if usageSink != nil {
							status := "ok"
							if runErr != nil {
								status = "error"
							}
							tenant, pinned := tenantObs.Tenant()
							if !pinned || tenant == "" {
								tenant = gjson.Get(raw, "_txc.tenant").String()
							}
							// Stack: the routed customer stack the request ran
							// (stamped onto the envelope by ingress routing,
							// next to _txc.tenant), so usage attributes to the
							// tenant's stack — not the _sys/boot entry stage. Fall
							// back to the entry stage for unrouted/_sys traffic
							// (no customer stack was stamped).
							stack := gjson.GetBytes(finalPayload, "_txc.stack").String()
							if stack == "" {
								stack = stage
							}
							denied, reason, billable := admissionBilling(finalPayload)
							fuel := fuelUsed
							if !billable {
								fuel = 0
							}
							usageSink.WriteEvent(usage.UsageEvent{
								RID:    envelope.Rid,
								Tenant: tenant,
								// The head's verified login, pinned on the
								// context it dispatched with — never the
								// envelope's copy.
								Principal:  processor.PrincipalScope(reqCtx),
								Src:        envelope.Src,
								Stack:      stack,
								DurationMS: resTime,
								Status:     status,
								BytesIn:    len(eventRaw) + int(requestBodyBytes(reqBody)),
								BytesOut:   len(finalPayload) + sentBytes(string(finalPayload)),
								// From eventRaw (what ingress built), not
								// finalPayload (what the stack returned).
								WebHost:         processor.WebHostFromEnvelope(eventRaw),
								Fuel:            fuel,
								AdmissionDenied: denied,
								AdmissionReason: reason,
								Billable:        billable,
								Allowance:       processor.AllowanceFromEnvelope(string(finalPayload)),
							})
						}
						// Tenant telemetry: hand _txc.telemetry.metrics
						// intents to the exporter. Same trust rule as
						// usage — the tenant comes from the immutable
						// observer — but STRICTER: no envelope fallback,
						// because export runs against the tenant's own
						// configured endpoint, so an unpinned request has
						// no identity to attribute that egress to (the
						// processor drops those, counted). Runs after the
						// response was written; context.WithoutCancel so
						// an already-canceled request ctx can't fail the
						// exporter's cold-start secret read.
						if telemetryProc != nil {
							tTenant, tPinned := tenantObs.Tenant()
							if !tPinned {
								tTenant = ""
							}
							tStack := gjson.GetBytes(finalPayload, "_txc.stack").String()
							if tStack == "" {
								tStack = stage
							}
							telemetryProc.Process(context.WithoutCancel(reqCtx), finalPayload, tTenant, tStack, envelope.Src)
						}
						if conf.LogOps != "" {
							go func() {
								err := logging.WriteOpsTop(&conf, envelope.Rid, envelope.Payload.Raw, nil)
								if err != nil {
									// TODO: error handling
									pu.Logger.Error("WriteOpsTop error", zap.String("err", err.Error()))
								}
							}()
						}

						// record event processed
						mc.RecordEvent(envelope.Ctx, envelope.Src, resTime)
					}()
				}
			case <-ctx.Done():
				logger.Info("Context done")
				stop = true
			}
			if stop {
				logger.Info("Server main loop stopping")
				break
			}
		}

	}()

	// Return a function that will stop all controllers.
	return ctx, func(reason string) {
		logger.Info("calling shutdown")
		// Let in-flight runs finish before cancelling the context they run
		// on — without this a deploy's SIGTERM cuts every run mid-flight.
		// Bounded by --shutdown-grace; 0 keeps the cancel-at-once behavior.
		// A detached op still going when only the grace's wind-up is left
		// is stopped with the node's reason (drainThenTell), so its run is
		// taken up and its stack hears of it, instead of the work vanishing
		// with the process.
		drainThenTell(logger, conf.ShutdownGrace, func() int {
			return pu.StopDetached(processor.ErrNodeStopping)
		}, inflight, pu.Work)
		cancel()

		var wg sync.WaitGroup
		for _, c := range controllers {
			wg.Add(1)
			go func(c controller) {
				defer wg.Done()
				c.Stop()
			}(c)
		}
		wg.Wait()
		pu.Surface.Close() // after the sessions that held its ends
		// What the control feed and the cron queue hold open (a broker
		// connection each, in a fleet) is closed here, their controllers
		// having stopped: left to the process's exit, a connection is the
		// broker's to notice gone.
		for what, v := range map[string]any{"feed source": fsrc, "feed sink": fsink, "cron queue": cq} {
			var err error
			switch c := v.(type) {
			case interface{ Close(context.Context) error }:
				cctx, ccancel := context.WithTimeout(context.Background(), 3*time.Second)
				err = c.Close(cctx)
				ccancel()
			case interface{ Close() error }:
				err = c.Close()
			}
			if err != nil {
				logger.Warn(what+" close error", zap.Error(err))
			}
		}
		close(bus)
		// Wait for in-flight request goroutines spawned from the bus
		// loop. Without this, their tracer.End calls race against
		// traceSink.Close and async traces get lost on shutdown. 5s
		// ceiling so a deadlocked request doesn't stall shutdown.
		select {
		case <-inflight.Idle():
		case <-time.After(5 * time.Second):
			logger.Warn("inflight wait timed out; trace records may be incomplete")
		}
		// A search index must be closed to flush what it holds. Closed after
		// the in-flight wait, so no running op loses its store under it.
		if sstore != nil {
			if err := sstore.Close(); err != nil {
				logger.Warn("search store close error", zap.Error(err))
			}
		}
		// Outlet pools close after the in-flight wait for the same reason;
		// the egress tunnel after them, since pools dial through it.
		if pu.Outlets != nil {
			pu.Outlets.Close()
		}
		if egressTunnel != nil {
			_ = egressTunnel.Close()
		}
		// Drain the trace sink (async wrapper waits for queued writes;
		// sync sinks are a no-op).
		traceFlushCtx, cancelTraceFlush := context.WithTimeout(context.Background(), 5*time.Second)
		if err := traceSink.Close(traceFlushCtx); err != nil {
			logger.Warn("trace sink shutdown error", zap.Error(err))
		}
		cancelTraceFlush()
		// Drain the usage sink. The default ZapSink is a no-op Close;
		// a future buffered/remote sink uses this to flush in-flight
		// events within the deadline.
		if usageSink != nil {
			usageFlushCtx, cancelUsageFlush := context.WithTimeout(context.Background(), 5*time.Second)
			if err := usageSink.Close(usageFlushCtx); err != nil {
				logger.Warn("usage sink shutdown error", zap.Error(err))
			}
			cancelUsageFlush()
		}
		// Drain tenant telemetry: flush every tenant's pending metric
		// aggregations. Runs after the inflight wait above, so every
		// bus-loop Process call has already handed its events over.
		if telemetryProc != nil {
			tFlushCtx, cancelTFlush := context.WithTimeout(context.Background(), 5*time.Second)
			if err := telemetryProc.Close(tFlushCtx); err != nil {
				logger.Warn("telemetry exporter shutdown error", zap.Error(err))
			}
			cancelTFlush()
		}
		// flush any pending OTel telemetry before exit
		flushCtx, cancelFlush := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelFlush()
		if err := mc.Shutdown(flushCtx); err != nil {
			logger.Warn("OTel shutdown error", zap.Error(err))
		}
		logger.Info("--thanks computer chassis shutdown--", zap.String("reason", reason))
	}, nil

}

// telemetrySecretSource adapts the chassis secret resolver to the
// telemetry seam: tenant-wide scope only (stack ""), with the store's
// not-found error mapped to the seam's sentinel so telemetry backends
// never import chassis/secrets. A nil resolver (some embedders/tests)
// reads as "no tenant has telemetry configured".
func telemetrySecretSource(r *secrets.Resolver) telemetry.SecretSource {
	return func(ctx context.Context, tenantSlug, name string) ([]byte, error) {
		if r == nil {
			return nil, telemetry.ErrSecretNotFound
		}
		cleartext, _, err := r.MaterializeForOpSlug(ctx, tenantSlug, "", name)
		if errors.Is(err, secrets.ErrSecretNotFound) {
			return nil, telemetry.ErrSecretNotFound
		}
		return cleartext, err
	}
}

// resolveUsageNodeID picks a stable identity for THIS chassis to stamp on
// usage rows, so a many-node store can attribute counters to a node.
// Prefers the operator-set FQDN; falls back to the OS hostname (distinct
// per container in a fleet); "local" as a last resort. Mirrors the cron
// head's resolveNodeID (unexported there).
func resolveUsageNodeID(fqdn string) string {
	if fqdn != "" {
		return fqdn
	}
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "local"
}

// nonEmptyStrings drops blank entries from a []string flag value.
func nonEmptyStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		if strings.TrimSpace(v) != "" {
			out = append(out, v)
		}
	}
	return out
}

// admissionBilling reads a final payload's admission marker for the usage
// line. A request the admission gate denied (suspend / rate / concurrency /
// drain) is non-usage: the customer stack never ran, so it is not billable
// and its fuel is zeroed regardless of any boot-stage accrual. A spent
// allowance is the one denial that comes after the stack ran: what the
// request burned before entering the allowance is real usage and bills.
func admissionBilling(finalPayload []byte) (denied bool, reason string, billable bool) {
	denied = gjson.GetBytes(finalPayload, "_txc.admission.denied").Bool()
	reason = gjson.GetBytes(finalPayload, "_txc.admission.reason").String()
	return denied, reason, !denied || reason == processor.AllowanceDenyReason
}
