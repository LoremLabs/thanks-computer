package config

import (
	"fmt"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/loremlabs/thanks-computer/chassis/hxid"
	"github.com/loremlabs/thanks-computer/chassis/utils/fqdn"
)

type ctxKey string

const (
	CtxKeyVersion ctxKey = "v"
	CtxKeyService ctxKey = "service"
	CtxKeyTeam    ctxKey = "team"
	CtxKeyRepo    ctxKey = "repo"
	CtxKeyProject ctxKey = "project"
	CtxKeySubsys  ctxKey = "subsys"
	CtxKeyIsPull  ctxKey = "isPull"
	CtxKeyRef     ctxKey = "ref"
	CtxKeyRid     ctxKey = "rid"
)

// BuildIdentity is the process build identity, set programmatically by
// app.Run at boot (NOT from flags/env — no `id` tag, so the flag loader
// skips it) and surfaced by the admin /healthz JSON. Kept on Config so it
// reaches server/admin via processor.Unit.Conf without a chassis/cli import
// cycle (files under chassis/cli import chassis/server).
type BuildIdentity struct {
	Version        string
	Commit         string
	Chassis        string
	BuildTimestamp string
	InstallMethod  string
}

// Command Line Flags / Environment variables to configure runtime environment
type Config struct {
	// Build is set by app.Run after Load (no `id` tag ⇒ ignored by the flag
	// loader); see BuildIdentity.
	Build BuildIdentity

	AdminAddr                    string   `id:"admin-addr" default:":8081" desc:"The port to listen on for the admin web server (:8081)"`
	AdminPass                    string   `id:"admin-pass" default:"" desc:"Basic Auth password ()"`
	AdminUser                    string   `id:"admin-user" default:"" desc:"User for basic auth ()"`
	AdminIdleTimeout             int      `id:"admin-idle-timeout" default:"60" desc:"Idle timeout, seconds (60)"`
	AdminReadTimeout             int      `id:"admin-read-timeout" default:"15" desc:"Read timeout, seconds (15)"`
	AdminStaticRoot              string   `id:"admin-root-dir" default:"./chassis/data/admin/static" desc:"What is the root directory for the admin web server? (./chassis/data/admin/static)"`
	AdminWriteTimeout            int      `id:"admin-write-timeout" default:"15" desc:"Write timeout, seconds (15)"`
	AdminCorsOrigins             []string `id:"admin-cors-origins" default:"" desc:"Comma-separated browser Origin allowlist (scheme+host[:port], e.g. https://admin.example.com) for cookie-authed admin mutations. Empty keeps only the built-in dev/self origins. Set this when serving the admin UI at a public hostname so it is full mutate-capable instead of read-only."`
	AuthMode                     string   `id:"auth-mode" default:"both" desc:"Admin API authentication mode: {basic, signed, both} (both)"`
	AdminAllowOpen               bool     `id:"admin-allow-open" default:"false" desc:"Allow the admin API to run WITHOUT authentication (grants admin:all to any caller) when no --admin-user/--admin-pass are set and --auth-mode is basic/both. Off by default → fail closed. Implied true when --env starts with 'dev' (local convenience). NEVER enable in a network-reachable production environment. (false)"`
	AuthDevEnrollSecret          string   `id:"auth-dev-enroll-secret" default:"" desc:"When set on a non-prod chassis, enables POST /auth/dev/enroll. NEVER set this in production."`
	CloudOAuthIssuer             string   `id:"cloud-oauth-issuer" default:"" desc:"OIDC issuer URL whose id_tokens this chassis trusts for POST /auth/oauth/enroll; its discovery doc resolves the JWKS (oidc-provider /jwks fallback). This is the issuer for people; a platform's issuer is added with txco admin issuer add. Empty (default) trusts no issuer for people, and with no platform issuer either the endpoint answers 404 — open-core trusts no external issuer until an operator opts in."`
	CloudOAuthAudience           string   `id:"cloud-oauth-audience" default:"" desc:"When set, the id_token aud must contain this value (the OAuth client_id). Empty skips the aud check."`
	CloudChassisURL              string   `id:"cloud-chassis-url" default:"" desc:"Public admin BASE URL echoed to OAuth-enrolled clients in chassis_url (written to the CLI profile). Empty defaults to the request scheme+host."`
	RegistryTokenKeyPath         string   `id:"registry-token-key" default:"" desc:"Path to the PEM ECDSA P-256 private key (PKCS#8 or SEC1) that signs package-registry tokens (POST /v1/tenants/{t}/registry/token). The endpoint is enabled only when the key, the certificate, --registry-token-issuer and --registry-token-service are all set. Empty (default) disables it."`
	RegistryTokenKeyB64          string   `id:"registry-token-key-b64" default:"" desc:"Base64 of the PEM private key for package-registry tokens; takes precedence over --registry-token-key. For a secret store that holds a value, not a file."`
	RegistryTokenCertPath        string   `id:"registry-token-cert" default:"" desc:"Path to the PEM certificate for the registry token key: the SAME certificate the registry trusts as its rootcertbundle. Sent in every token's x5c header."`
	RegistryTokenCertB64         string   `id:"registry-token-cert-b64" default:"" desc:"Base64 of the PEM certificate for package-registry tokens; takes precedence over --registry-token-cert. Public."`
	RegistryTokenIssuer          string   `id:"registry-token-issuer" default:"" desc:"The iss claim of package-registry tokens; must equal the registry's auth.token.issuer."`
	RegistryTokenService         string   `id:"registry-token-service" default:"" desc:"The registry this chassis mints tokens for, as host[:port] (e.g. registry.example.com): the aud claim, equal to the registry's auth.token.service. A token request naming any other service is refused."`
	RegistryTokenTTL             int      `id:"registry-token-ttl" default:"300" desc:"Lifetime of a package-registry token, seconds; clamped to 60–900 (300)."`
	RegistryTokenPlatformNS      []string `id:"registry-token-platform-namespaces" default:"" desc:"Comma-separated namespace=tenant_id pairs (e.g. txco=tnt_abc123) pinning the platform's own registry namespaces to one tenant by ID. A token for a platform name (txco, txco-*, library, …) is minted only when the tenant asking both holds that slug AND is the tenant pinned here; an unpinned platform name is refused for everyone. A mistyped ID therefore grants the namespace to no one (the boot log prints the pins as read)."`
	ClientVersionLatest          string   `id:"client-version-latest" default:"" desc:"Latest txco CLI version this server advertises (no leading v, e.g. 0.2.6), surfaced in the admin /healthz JSON for client self-sync. Empty omits it."`
	ClientVersionMinimum         string   `id:"client-version-minimum" default:"" desc:"Minimum supported txco CLI version (no leading v). Clients older than this are warned (warn-only; never blocked) via the /healthz policy. Empty disables the warning."`
	ClientVersionCritical        bool     `id:"client-version-critical" default:"false" desc:"When true, the advertised client-version update is flagged critical in the /healthz policy so out-of-date CLIs warn more loudly. Still warn-only."`
	SecretMasterKeyPath          string   `id:"secret-master-key" default:"./chassis/data/secrets/txco-master.key" desc:"Path to the host-local master-key file for the per-tenant secret store. Auto-minted on first boot if absent (same convention as the runtime DB). File is 32 bytes with 0600 perms. Set to empty to disable the feature entirely (library / embedder opt-out)."`
	SecretMasterKeyB64           string   `id:"secret-master-key-b64" default:"" desc:"Base64-encoded 32-byte master key for the per-tenant secret store, shared across the WHOLE fleet. When set it takes precedence over the per-node --secret-master-key file, so secrets replicated via fleet-sync decrypt on every node. Put the SAME value in every node's env (e.g. /data/secrets/txco/.env). Empty (default) keeps the per-node auto-minted file (single-node)."`
	DemoMode                     bool     `id:"demo-mode" default:"false" desc:"Register the /v1/demo/* execution-hop endpoints (the txcl learning environment served by 'txco demo'). Default false: a normal chassis / 'txco dev' exposes no demo surface, so the admin UI loads the standard interface. 'txco demo' sets TXCO_DEMO_MODE=true. NEVER enable in production."`
	DebugBreakpoints             bool     `id:"debug-breakpoints" default:"false" desc:"Enable breakpoint debugging: inlet stamps _txc.flag_breakpoint=true on every event and reads ?_txc.break=<scope> from HTTP query strings. NEVER enable in production."`
	DebugPrivate                 bool     `id:"debug-private" default:"false" desc:"Inlet stamps _txc.flag_private=true on every event. When set, the response to the client keeps private (underscore-prefixed) fields like _txc that would otherwise be stripped. Useful for development; leave off in production."`
	TraceMode                    string   `id:"trace-mode" default:"off" desc:"Request tracing: {off, summary, full} (off). Writes per-request artifacts under --trace-dir."`
	TraceStore                   string   `id:"trace-store" default:"file" desc:"Trace sink + reader backend: {noop, file}. file folds per-request artifacts under --trace-dir. trace-mode=off forces noop regardless. (file)"`
	TraceDir                     string   `id:"trace-dir" default:"./data/trace" desc:"Directory for trace artifacts when --trace-mode != off, for the file backend (./data/trace)"`
	TraceAsync                   bool     `id:"trace-async" default:"false" desc:"Buffer trace writes through an async worker so the request path never blocks on disk I/O. Recommended in production when tracing is on."`
	TraceBufferSize              int      `id:"trace-buffer-size" default:"1024" desc:"Size of the async trace event queue. When full, additional events are dropped (request path is never blocked). Applies only with --trace-async (1024)."`
	TraceBodyCapBytes            int      `id:"trace-body-cap-bytes" default:"65536" desc:"Maximum bytes kept per body (request payload, step in/out, final response) when --trace-async is on. Larger bodies are truncated; meta.json records the original size (65536, ~64KB)."`
	TraceDetachedBytes           int      `id:"trace-detached-bytes" default:"268435456" desc:"Most bytes of step bodies kept for one continuable op's work, the rules a detached call runs (268435456, 256 MiB). Past it a step keeps its sizes and timings and loses its bodies. 0 keeps metadata only."`
	TraceSample                  string   `id:"trace-sample" default:"" desc:"Sources whose requests are traced whole only one in N, and whenever one fails: comma-separated src=N, as irc=100. The rest keep what summary mode keeps, without their bodies. Only what is recorded changes. Empty: every request as --trace-mode says."`
	TraceNoScrub                 bool     `id:"trace-no-scrub" default:"false" desc:"Stop removing credential headers, cookies and raw mail from traces, to debug auth or mail. Stack redact/omit hints still apply. On by default in txco dev; never set this where traces hold real credentials."`
	TraceStreamLongPollMS        int      `id:"trace-stream-longpoll-ms" default:"30000" desc:"Maximum ms to hold a /traces/stream long-poll request open server-side before returning 202 so the client can re-poll with the same cursor (30000). Auto-clamped to stay under the web-write-timeout. Only meaningful when the trace store registers a live-stream Armable (e.g. the NATS overlay)."`
	TraceStreamRingSize          int      `id:"trace-stream-ring-size" default:"1024" desc:"Per-subscription buffer hint for live trace streams. Backends may clamp; oversubscribed buffers drop the oldest events (best-effort live tail, not durable replay) (1024)."`
	CronPeriod                   int      `id:"cron-period" default:"60" desc:"Seconds between cron ticks, seconds (60)"`
	CronQueue                    string   `id:"cron-queue" default:"local" desc:"Cron dispatch queue backend: {local}. local is an in-process channel + worker pool (single node). (local)"`
	CronMaxInflight              int      `id:"cron-max-inflight" default:"32" desc:"Max concurrent cron dispatches the queue runs at once; bounds the per-tick fan-out (32). Backends that bound concurrency their own way may reuse this value."`
	CronSystemTick               bool     `id:"cron-system-tick" default:"false" desc:"Emit a system-wide cron tick (job=default, no tenant) each period, for scheduled work hooked in _sys/boot or routed by a 'default' cron-job ingress binding. Off by default. The per-tenant _cron fan-out runs independently."`
	ScheduledPeriod              int      `id:"scheduled-period" default:"20" desc:"Seconds between scheduled-event poll passes (the 'scheduled' personality). Each pass reclaims stale claims, claims due rows (schedule_at <= now), and fires them into the tenant's _scheduled/0 stack (20). Worst-case firing latency past schedule_at is one period."`
	ScheduledMaxInflight         int      `id:"scheduled-max-inflight" default:"32" desc:"Max concurrent scheduled-event dispatches per poll pass; bounds the fan-out when many events come due at once (32)."`
	ScheduledStaleAfter          int      `id:"scheduled-stale-after" default:"600" desc:"Seconds a claimed scheduled event may sit before the reclaim sweep resets it to pending so another node retries — crash recovery for a node that died mid-fire (600)."`
	ScheduledRetention           int      `id:"scheduled-retention" default:"604800" desc:"Seconds to keep terminal (done/failed) scheduled-event rows before the poller purges them (604800 = 7d)."`
	DbRuntimeDsn                 string   `id:"db-runtime-dsn" default:"file:$db-root-dir/runtime-$env.db" desc:"DSN for runtime database — ops, stacks, versions, files, tenants (file:./chassis/data/db/runtime-$env.db)"`
	DbAuthDsn                    string   `id:"db-auth-dsn" default:"file:$db-root-dir/auth-$env.db" desc:"DSN for auth database. Two planes share it: the account plane (actors, keys, memberships, invitations, browser sessions), used only when the admin personality is active; and the stack-plane identity tables (users, principal bindings, credentials — txco://user/*, txco://credential/*), opened on every node. A node without the admin personality that cannot open it keeps serving and those ops answer txco_user_disabled. Default is a local SQLite file (file:./chassis/data/db/auth-$env.db);"`
	ScheduledStore               string   `id:"scheduled-store" default:"sqlite" desc:"Backend for the scheduled_events queue (txco://schedule + the 'scheduled' personality): {sqlite}. sqlite is the bundled SQLite file at --scheduled-db-path. (sqlite)"`
	ScheduledDBPath              string   `id:"scheduled-db-path" default:"./chassis/data/scheduled.db" desc:"Path to the bundled scheduled_events SQLite store (used by --scheduled-store=sqlite). Its parent dir is created on boot. (./chassis/data/scheduled.db)"`
	StateStore                   string   `id:"state-store" default:"sqlite" desc:"Backend for the state store (txco://state/*: durable state records, and the transition outbox the 'state' personality presents into each tenant's _state stack): sqlite (bundled), or a backend an overlay registers (the hosted build: postgres, reading TXCO_DB_STATE_DSN, else TXCO_DB_AUTH_DSN). sqlite is a per-node file at --state-db-path and opens only with the 'state' personality; a shared backend opens on every node. (sqlite)"`
	StateDBPath                  string   `id:"state-db-path" default:"./chassis/data/state.db" desc:"Path to the bundled state SQLite file (used by --state-store=sqlite; ignored by other backends). Its parent dir is created on boot. (./chassis/data/state.db)"`
	StatePeriod                  int      `id:"state-period" default:"5" desc:"Seconds between state-event poll passes (the 'state' personality). A node that commits a transition presents it at once; the period is the worst case for an event another node committed. (5)"`
	StateMaxInflight             int      `id:"state-max-inflight" default:"32" desc:"Max concurrent state-event presentations per poll pass. (32)"`
	StateAcceptTimeout           int      `id:"state-accept-timeout" default:"30" desc:"Seconds the state dispatcher waits for the chassis to accept a presented event (routed into the tenant and admitted) before returning it to the queue with an attempt counted; an event accepted late is presented twice. (30)"`
	StateRunTimeout              int      `id:"state-run-timeout" default:"600" desc:"Seconds a _state run may take once accepted. The dispatcher does not wait for it; this bounds the run itself. (600)"`
	StateStaleAfter              int      `id:"state-stale-after" default:"300" desc:"Seconds a claimed state event may sit before the reclaim sweep returns it to pending so another node presents it — crash recovery for a node that died mid-presentation. Must exceed --state-accept-timeout. (300)"`
	StateMaxAttempts             int      `id:"state-max-attempts" default:"5" desc:"Presentations of one state event that may time out or be reclaimed before it is marked dead (the crash-loop guard); admission denials do not count. (5)"`
	StateRetention               int      `id:"state-retention" default:"2592000" desc:"Seconds to keep terminal (done/skipped/dead) state-event rows before the dispatcher purges them; pending rows are never purged. (2592000 = 30d)"`
	StateMaxDataBytes            int      `id:"state-max-data-bytes" default:"65536" desc:"Byte cap for one state record's data (txco://state/create and /transition). 0 = unlimited. (65536)"`
	SourcePeriod                 int      `id:"source-period" default:"30" desc:"Seconds between source-watcher poll passes (the 'source' personality). Each pass reclaims stale claims, claims due sources (next_poll_at <= now), polls each for new items, fires them into the source's <stack>/_source/0, then reschedules the source its own interval out (30)."`
	SourceMaxInflight            int      `id:"source-max-inflight" default:"8" desc:"Max concurrent source connections a poll pass opens; bounds fan-out (and outbound sockets) when many sources come due at once (8)."`
	SourceStaleAfter             int      `id:"source-stale-after" default:"600" desc:"Seconds a claimed source may sit before the reclaim sweep returns it to idle so another node retries — crash recovery for a node that died mid-poll (600)."`
	SourceBatch                  int      `id:"source-batch" default:"50" desc:"Max items one source yields per poll pass, so a first sync of a large mailbox drains over several passes instead of one huge fetch (50)."`
	SourceDispatchTimeout        int      `id:"source-dispatch-timeout" default:"60" desc:"Seconds to wait for one fetched item's run to complete before treating it as failed (the item is not acked/advanced and is retried next pass) (60)."`
	DbRoot                       string   `id:"db-root-dir" default:"./chassis/data/db" desc:"What is the root directory for any local databases? (./chassis/data/db)"`
	DbMirrorMode                 string   `id:"db-mirror-mode" default:"memory" desc:"Where the read mirror (the SQLite snapshot of the runtime store every request path reads from) lives: 'memory' (default) keeps it in anonymous RAM; 'file' keeps it as a disposable SQLite file under --db-root-dir (mirror-<pid>-<gen>.db, journaling to RAM, no fsync), so its pages are reclaimable page cache and a reload builds the next generation on disk instead of holding two mirrors in RAM. Trades cold-page reads for a much smaller, elastic footprint — meant for a small node such as a dedicated DNS head. Stale files are swept at boot; the superseded generation is removed after the reload grace window. (memory)"`
	DbSchemaDir                  string   `id:"db-schema-dir" default:"./db/schema/sqlite" desc:"What directory contains the db schema? (./db/schema/sqlite)"`
	DialTimeout                  string   `id:"dial-timeout" default:"100ms" desc:"Default rpc dial timeout (100ms)"`
	DockerBuild                  bool     `id:"docker-build" default:"true" desc:"Attempt to build Dockerfile on push? (true)"`
	DockerRemote                 string   `id:"docker-remote" default:"localhost:5001" desc:"Remote docker host (localhost.5001)"`
	DockerRemoteUser             string   `id:"docker-remote-user" default:"admin" desc:"Remote docker user (admin)"`
	DockerRemotePass             string   `id:"docker-remote-pass" default:"" desc:"Remote docker user ()"`
	DockerTmp                    string   `id:"docker-tmp" default:"./chassis/data/tmp/docker" desc:"Temporary space for building docker (./chassis/data/tmp/docker)"`
	DockerTmpClean               bool     `id:"docker-tmp-clean" default:"true" desc:"Cleanup temporary tar after build? (true)"`
	DockerApiVersion             string   `id:"docker-api-version" default:"1.39" desc:"Default Docker API version (1.39)"`
	Environment                  string   `id:"env" default:"dev" desc:"Runtime Environment: {dev, stage, prod, myenv} (dev)"` //  export TXCOMP_ENV=dev-mm
	EtcdEndpointAddrs            []string `id:"etcd-endpoint-addrs" default:"localhost:2379" desc:"Etcd endpoint addresses Ex: :2379 (:2379)"`
	Fqdn                         string   `id:"fqdn" default:"" desc:"Set our fully qualified domain name"`
	IngressConfigPath            string   `id:"ingress-config" default:"" desc:"Path to ingress YAML mapping (hostname/listener/job) → (tenant, stack). Empty disables ingress routing; events fall through to boot/%/0."`
	RequireHostnameVerification  bool     `id:"require-hostname-verification" default:"false" desc:"When true, the data-plane router filters out unverified tenant_hostnames rows so they don't route. Default permissive (false): unverified rows still route, the chassis logs a WARN once per row. Set true in production to gate routing on proof-of-ownership."`
	CustomDomainTarget           string   `id:"custom-domain-target" default:"" desc:"The hostname a tenant points a custom domain at to route its traffic here (e.g. 'custom.example.com'), as a CNAME target. When set, the hostname challenge answer carries it and the CLI prints the exact record; when empty, the CLI tells the user to ask the operator."`
	StructuredHostSuffix         string   `id:"structured-host-suffix" default:"" desc:"When set (e.g. '.stacks.example.com'), the chassis auto-mints one tenant_hostnames row per activated stack at '<stack>-<rand><suffix>' so a freshly-applied stack is reachable with no manual binding. Empty (default) disables minting — embedders unchanged. txco dev injects '.localhost' for zero-flag local use."`
	StructuredDNSSelf            bool     `id:"structured-dns-self" default:"false" desc:"When true (and the 'admin' personality is enabled + --structured-host-suffix set), the chassis seeds + serves an authoritative WILDCARD zone for the suffix (its own A/MX/SPF + per-host DKIM/DMARC), instead of relying on upstream DNS. Off by default; turn on at cutover, once the suffix's NS is delegated to this chassis (e.g. NS stacks.thanks.computer -> ns1/ns2.thanks.computer). (false)"`
	VerifyAllowPrivateAddresses  bool     `id:"verify-allow-private-addresses" default:"false" desc:"When true, the HTTP-01 hostname verifier accepts hostnames that resolve to private/loopback/link-local IPs. Default false (production-safe, SSRF defense). txco dev flips it true so localhost-style workflows function."`
	VerifyHTTPPort               string   `id:"verify-http-port" default:"" desc:"The port the HTTP-01 hostname verifier fetches http://<hostname>/.well-known/txco-verify/<token> on. Empty (default) takes the port of --web-addr, right when this chassis serves the hostname itself. Set 80 when a proxy or edge takes the hostname's plain HTTP on :80 and passes that path to this chassis."`
	IngressMissAction            string   `id:"ingress-miss-action" default:"fallthrough" desc:"What happens when no tenant_hostnames row matches the incoming request: 'fallthrough' (default) dispatches to boot/%/0 so operator-authored boot rules can catch-all; 'reject' returns a clean HTTP 404 without invoking the processor. Set 'reject' in production deployments that route everything via tenant_hostnames."`
	K8sNamespace                 string   `id:"k8s-namespace" default:"default" desc:"Kubernetes Namespace (default)"`
	KubeConfig                   string   `id:"kube-config" default:"$USER/.kube/config" desc:"What path to use for Kubernetes Config? ($USER/.kube/config)"`
	KubeCheckInCluster           bool     `id:"kube-check-incluster" default:"true" desc:"Use to prefer in cluster service account over kube config. Tests if we're running inside a cluster? (true)"`
	KVStore                      string   `id:"kvstore" default:"boltdb" desc:"Backend for the op-writable KV (txco://kv/*): {boltdb, redis}. boltdb is an embedded on-disk store; redis is a shared networked store (native TTL + atomic ops). (boltdb)"`
	KVStoreAddrs                 []string `id:"kvstore-addrs" default:"./chassis/data/kv" desc:"KVStore address(es). For redis: a bare host:port (plaintext), or a redis://|rediss:// URL — the rediss scheme selects TLS and the URL's userinfo carries the username/password (e.g. a managed Redis: rediss://default:<token>@<db>.upstash.io:6379). For boltdb: the on-disk file path. (./chassis/data/kv)"`
	KVStoreBucket                string   `id:"kvstore-bucket" default:"txco" desc:"KVStore bucket (boltdb only) (txco)"`
	KVStorePassword              string   `id:"kvstore-password" default:"" desc:"Password for the redis KV backend. Empty (default) sends no AUTH — correct for boltdb or an unauthenticated redis on a trusted private network. Set it to match the redis 'requirepass' to authenticate the redis KV. A password in a rediss://user:pass@… kvstore-addrs URL takes precedence over this. ()"`
	KVMaxValueBytes              int      `id:"kv-max-value-bytes" default:"65536" desc:"Per-value byte cap for the txco://kv/* ops; a larger value errors. 0 = unlimited. Guards the store + envelope against oversized values (65536, 64KiB)."`
	KVMaxTTL                     int      `id:"kv-max-ttl" default:"0" desc:"Ceiling (seconds) on a txco://kv/set or kv/incr TTL; a larger requested ttl is clamped down to it. 0 = unlimited. Per-key TTL is opt-in — the default is a persistent key (no expiry)."`
	BlobMaxBytes                 int      `id:"blob-max-bytes" default:"33554432" desc:"Decoded byte cap for a txco://blob/put value and a blob/get read into the envelope; larger errors as blob.error too_large. 0 = unlimited. BLOBS/ seed packs stream over the blob plane and are bounded by --dataset-max-file-bytes instead (33554432, 32MiB)."`
	Logger                       string   `id:"logger" default:"env" desc:"Set Log display type: {env, production, dev, dev-plain} (env)"`
	LogLevel                     string   `id:"log-level" default:"" desc:"Set Logging Level: {debug, info, warn, error, dpanic, panic, and fatal} (info)"`
	LogOps                       string   `id:"log-ops" default:"disabled" desc:"Log operations to {logger,disabled,dir} (disabled)"`
	LogOpsDir                    string   `id:"log-ops-dir" default:"./chassis/data/logs" desc:"Directory to log operations to (./chassis/data/logs)"`
	OpPayloadMax                 int      `id:"op-payload-max" default:"4194304" desc:"maximum message that operations can send/receive in bytes (4194304)"`
	OpMetricsRegex               string   `id:"op-metrics-regex" default:".*" desc:"Regex must match opname to include in Prometheus Logs. Default matches all. Empty string matches none. (.*)"`
	OpTimeout                    string   `id:"op-timeout" default:"5s" desc:"Default operation timeout (5s)"`
	OpTimeoutMax                 string   `id:"op-timeout-max" default:"10m" desc:"Hard cap on per-op SYNC call timeout. WITH timeout overrides exceeding this are rejected at dispatch. Does NOT cap async ops. (10m)"`
	MaxFuelPerRequest            int      `id:"max-fuel-per-request" default:"100000" desc:"Per-request fuel ceiling. Each accounted action (scope-enter=10, repeat-transition=50, EXEC=25, secret-materialize=100, nano-op compute=10/ms, workspace wall-clock=10/s) accrues weighted cost; exhaustion halts the request with a structured txco_fuel_exhausted error. Catches expensive non-loop work (wide fan-out, secret floods). Set to 0 to disable enforcement (metering continues). (100000)"`
	FuelComputePerMs             int      `id:"fuel-compute-per-ms" default:"10" desc:"Fuel charged for each millisecond a sandboxed compute (op://) runs, on top of its dispatch. 10 makes one unit of fuel 100 µs of chassis work, the calibration the other costs share. It was set when a compute had 250 ms; a node that gives its computes seconds (--compute-max-wall) and bills fuel may want less: at 10, one compute that runs 2 s costs 20,000, a fifth of the default per-request ceiling. At least 1; 0 or less reads as 10. (10)"`
	OpScopeTTLMax                int      `id:"op-scope-ttl-max" default:"500" desc:"Per-request stage-hop ceiling (a call frame has a countdown of its own, from the same ceiling). Each Run entry decrements _txc.ttl; exhaustion halts with a structured txcl_scope_ttl_exhausted error. The cheap, loop-shape-specific system guard; catches tight loops and cross-stack ping-pongs faster than fuel can. Set to 0 to disable. (500)"`
	OpLoopMax                    int      `id:"op-loop-max" default:"1000" desc:"Hard cap on LOOP … MAX, the per-op pass ceiling for a LOOP clause. An op asking for more is rejected at dispatch and dropped from the merge for that request. 0 = no cap. (1000)"`
	LoopTimeout                  string   `id:"loop-timeout" default:"60s" desc:"Default per-op timeout for a rule with a LOOP clause when WITH timeout is absent; it bounds the whole loop, every pass and pause included. Replaces the chassis-wide op-timeout (default 5s), which is too tight for a poll. Still capped by op-timeout-max. (60s)"`
	OpRepeatPenaltyMs            int      `id:"op-repeat-penalty-ms" default:"20" desc:"Sleep penalty in milliseconds when a request repeats a (from_stage, to_stage) transition. Throttles CPU consumption inside the TTL window. Set to 0 to disable. (20)"`
	AIChatEnvFallback            bool     `id:"ai-chat-env-fallback" default:"true" desc:"When an ai://chat backend's required secret (e.g., OPENROUTER_KEY) is not found in the per-tenant secret store, fall back to a chassis-wide environment-variable lookup of the same name. Default true for developer convenience ('export OPENROUTER_KEY=...' just works); set false on shared deployments to enforce per-tenant isolation — tenants must provision their own keys. (true)"`
	AIDefaultTimeout             string   `id:"ai-default-timeout" default:"60s" desc:"Default per-op timeout for ai://* EXEC dispatches when WITH timeout is absent. Replaces the chassis-wide op-timeout (default 5s) which is too tight for LLM round-trips. Still capped by op-timeout-max. (60s)"`
	CallDefaultTimeout           string   `id:"call-default-timeout" default:"60s" desc:"Default timeout for an EXEC \"call://<stack>\" when WITH timeout is absent: a whole sub-flow, so the chassis-wide op-timeout is too tight. A call's deadline is the least of its caller's remaining deadline, this (or WITH timeout) and op-timeout-max; a call asking for more than the maximum is clamped to it, not dropped. (60s)"`
	CallDepthMax                 int      `id:"call-depth-max" default:"8" desc:"How deep call:// may nest. The chassis limit is 8; this can lower it, never raise it. A call over the limit answers txco_call_depth. (8)"`
	CallStopGrace                string   `id:"call-stop-grace" default:"2s" desc:"How long a cancelled or timed-out call waits for the callee's ops to return before answering with stopped: false and the ops still running. Ops that honour their context stop well inside it; one that ignores cancellation (a write already handed to a database, a command already running) may outlive it, and its effects may land after the call has returned. (2s)"`
	EmbedOllamaBaseURL           string   `id:"embed-ollama-base-url" default:"http://localhost:11434" desc:"Base URL for the ai://embed ollama backend (local, keyless). nomic-embed-text and other local embedding models are reached at <base>/api/embed. Point this at a reachable Ollama on shared deployments, or use the OpenAI-direct backend instead. (http://localhost:11434)"`
	DecideZeroDataRetention      bool     `id:"decide-zero-data-retention" default:"true" desc:"Ask the ai://decide provider not to retain request data. (true)"`
	VectorDBPath                 string   `id:"vector-db-path" default:"./chassis/data/vector.db" desc:"Path to the bundled vector store (SQLite + sqlite-vec) backing the txco://vector/* ops. Its parent dir is created on boot. A separate file from the runtime DB so large, independently-changing vectors never bloat the config-reload dump. (./chassis/data/vector.db)"`
	VectorStore                  string   `id:"vector-store" default:"sqlite" desc:"Backend for the txco://vector/* ops: {sqlite}. sqlite is the bundled SQLite + sqlite-vec file at --vector-db-path. (sqlite)"`
	SearchStore                  string   `id:"search-store" default:"bleve" desc:"Backend for the txco://search/* lexical search ops: {bleve,none}. bleve is the bundled Bleve engine, one index per collection under --search-path. none turns lexical search off, and the ops answer txco_search_disabled. (bleve)"`
	SearchPath                   string   `id:"search-path" default:"./chassis/data/search" desc:"Root directory of the bundled lexical search store. Created on boot. Each (tenant, collection) is its own index directory beneath it, named by hash. (./chassis/data/search)"`
	SearchMaxOpenIndexes         int      `id:"search-max-open-indexes" default:"64" desc:"How many collection indexes the bundled lexical search store holds open at once. Beyond it the least recently used idle index is closed and reopens on its next use. (64)"`
	DevAutoVerifyLocalHostnames  bool     `id:"dev-auto-verify-local-hostnames" default:"true" desc:"When true, hostname claims for dev-local patterns (localhost, *.localhost, *.local, *.local.thanks.computer) are auto-stamped with verified_at on creation, skipping the DNS-TXT round-trip. Removes a UX speed bump from the every-new-feature smoke loop on a developer machine. Set false on shared deployments so all hostnames go through proof-of-ownership. (true)"`
	AsyncRuntimeDefault          string   `id:"async-runtime-default" default:"10m" desc:"Default runtime budget for an async op (WITH mode=async) when WITH timeout is omitted; seeds the continuation's expiry. Not capped by op-timeout-max. (10m)"`
	AsyncAckTimeout              string   `id:"async-ack-timeout" default:"5s" desc:"How long to wait for an async worker's 202 handoff ack (not the worker's runtime). (5s)"`
	ContinueAfterDefault         string   `id:"continue-after-default" default:"5s" desc:"Default deadline before a WITH mode=continuable op promotes from sync to continuation. Overridable per-op via WITH continue_after. Must be > 0 and < the op's effective timeout. (5s)"`
	ContinuableTimeoutDefault    string   `id:"continuable-timeout-default" default:"10m" desc:"Default runtime budget for a WITH mode=continuable op when WITH timeout is omitted. Bounds the upstream work both pre- and post-promotion. Not capped by op-timeout-max. (10m)"`
	DeferredJoinSlack            string   `id:"deferred-join-slack" default:"60s" desc:"Flat pad added to a deferred-join op's runtime budget when computing the run's reap deadline, covering downstream synchronous scopes. (60s)"`
	ComputeMaxMemoryMB           int      `id:"compute-max-memory-mb" default:"32" desc:"Per-invocation memory cap for a sandboxed compute (op://) in MB. (32)"`
	ComputeMaxWall               string   `id:"compute-max-wall" default:"500ms" desc:"Per-invocation wall-clock cap for a sandboxed compute (op://); the guest is killed if it exceeds this. (500ms)"`
	WorkspaceProvider            string   `id:"workspace-provider" default:"" desc:"Backend for workspace:// ops: {local, <overlay providers>}. Empty = workspace:// disabled (ops fail loudly). ()"`
	WorkspaceAllowLocal          bool     `id:"workspace-allow-local" default:"false" desc:"Permit the local workspace provider (commands run as the chassis uid on this host, no isolation). Never implied by --env; must be set explicitly. (false)"`
	WorkspaceLocalRoot           string   `id:"workspace-local-root" default:"./chassis/data/workspaces" desc:"Root directory for local workspaces: <root>/<tenant>/<stack>/<name>. (./chassis/data/workspaces)"`
	WorkspaceDefaultTimeout      string   `id:"workspace-default-timeout" default:"5m" desc:"Default per-op timeout for a workspace:// exec when WITH timeout is absent — the whole dispatch (create/wake/run/capture); the command is killed when it expires. Sized for compiles, test suites and tool runs, not request/response calls. Capped by op-timeout-max. (5m)"`
	WorkspaceMaxOutputBytes      int      `id:"workspace-max-output-bytes" default:"1048576" desc:"Cap on captured stdout and stderr (each) per workspace exec; excess is dropped and flagged *_truncated. (1048576 = 1 MiB)"`
	WorkspaceReap                string   `id:"workspace-reap" default:"720h" desc:"Idle window after which the workspace reaper (a background service, where enabled) destroys a workspace: its files are gone and the next exec starts fresh. (720h = 30 days)"`
	WorkspaceAttachMaxDuration   string   `id:"workspace-attach-max-duration" default:"8h" desc:"Ceiling on how long one workspace://<name>/attach binding (an interactive terminal on a WebSocket session) may live; the op's WITH max_duration defaults to this and cannot exceed it. When it expires the lease ends, the process is killed and the socket is told. (8h)"`
	WorkspaceConnectMaxDuration  string   `id:"workspace-connect-max-duration" default:"8h" desc:"Ceiling on how long one workspace://<name>/connect binding (a workspace-local service on a WebSocket session) may live; the op's WITH max_duration defaults to this and cannot exceed it. When it expires the lease ends, the connection is closed and the socket is told. (8h)"`
	WorkspaceServices            []string `id:"workspace-services" default:"" desc:"Extra services the connect verb may bind, as name=port entries on the workspace's own loopback (comma-separated), added to the built-in table (browser=5900). Operator-declared only: a stack names a service, never a port. ()"`
	RunGrantTTLDefault           int      `id:"run-grant-ttl-default" default:"600" desc:"Seconds a run grant lasts when txco://delegate/mint gives no ttl. A run grant is what one piece of dispatched work may ask this chassis for; when it expires the work's next request is refused. (600)"`
	RunGrantTTLMax               int      `id:"run-grant-ttl-max" default:"3600" desc:"Ceiling, in seconds, on the ttl a stack may give a run grant. Longer work mints again: a grant is never extended. At most 86400. (3600)"`
	RunGrantBudgetDefault        int      `id:"run-grant-budget-default" default:"50" desc:"Requests a run grant may make when txco://delegate/mint gives no budget. (50)"`
	RunGrantBudgetMax            int      `id:"run-grant-budget-max" default:"1000" desc:"Ceiling on the budget, in requests, a stack may give a run grant. At most 1000000. (1000)"`
	GrantSocket                  string   `id:"grant-socket" default:"" desc:"Path of the Unix socket the launcher ('txco sandbox') reaches this chassis on, for the 'grant' personality. At most 100 bytes. Its directory is made this user's own (0700). Empty puts it in a directory of its own under the system's temp dir, named for --db-root-dir. ()"`
	GrantDecideTimeout           string   `id:"grant-decide-timeout" default:"5s" desc:"How long a tenant's _grant stack may take to decide one request made with a run grant. Past it the request is refused. (5s)"`
	ParentURL                    string   `id:"parent-url" default:"" desc:"Base URL of this node's PARENT chassis, the one that dispatched the run it is working on and answers its capability calls: a rule's EXEC \"cap://<name>\" POSTs to <parent-url>/v1/cap/<name> with the run grant the request arrived with. Empty (default) means this chassis has no parent and every cap:// call answers cap.error txco_cap_unconfigured. ()"`
	GrantRefusalWindow           string   `id:"grant-refusal-window" default:"5s" desc:"How long a refused request is answered from memory, so a program asking again and again cannot run the tenant's _grant stack without end. Only refusals are remembered. A change that would now allow the request takes up to this long to be seen. 0 turns it off. (5s)"`
	Personalities                string   `id:"personalities" default:"cron,tcp,web,admin" desc:"Head types to start. Comma delimited. {cron,tcp,web,admin,lmtp,dns,mailmap,scheduled,imap,websocket,calendar,contacts,webdav,git,source,ipp,state,grant,attach,attachlink} (cron,tcp,web,admin)"`
	ShutdownGrace                string   `id:"shutdown-grace" default:"25s" desc:"On SIGTERM/SIGINT, how long in-flight runs get to finish before they are cancelled. The node drains first — new web requests get 503, new LMTP deliveries 451, the scheduled and source pollers claim nothing new — then waits for its requests and detached continuation work. 0 cancels at once. Give the container a stop timeout above this. (25s)"`
	RestartToRecover             bool     `id:"restart-to-recover" default:"false" desc:"A node that started without something it was meant to run (a store whose database it couldn't reach) asks now and then whether it could start it now, and when it could, stops with exit code 75 so that its supervisor starts it again, whole: after 10 to 60 seconds, at random, so that nodes that recovered together restart apart, and never within 2 minutes of its start. Only under a supervisor that restarts a process that fails (Fly's on-failure, systemd's Restart=on-failure, Docker's --restart on-failure); without one the node would stay stopped. Off: what didn't start stays off until someone restarts the node. (false)"`
	Repl                         bool     `id:"repl" default:"false" desc:"Run REPL mode"`
	PromNamespace                string   `id:"prom-namespace" default:"txco" desc:"Set the Prometheus namespace (txco)"`
	PromPeriod                   int      `id:"prom-period" default:"5" desc:"Set the Prometheus reporting period (5)"`
	PushActionTimeout            int      `id:"push-action-timeout" default:"300" desc:"Timeout for push actions, in seconds (300)"`
	RegistryFixed                []string `id:"registry-fixed" default:"" desc:"Set to use a fixed operation name registry. Prefix:Address:Port ex: *:localhost:5858 ()"`
	ContinuationStore            string   `id:"continuation-store" default:"file" desc:"Continuation/run store backend: {file} (file). s3 is a reserved enterprise seam."`
	ContinuationStoreFileDir     string   `id:"continuation-store-file-dir" default:"./chassis/data/continuations" desc:"Root directory for the file continuation store (./chassis/data/continuations)"`
	ContinuationStoreS3Bucket    string   `id:"continuation-store-s3-bucket" default:"" desc:"Reserved: S3-compatible continuation store bucket (enterprise seam; unused in open core)"`
	ContinuationStoreS3Prefix    string   `id:"continuation-store-s3-prefix" default:"" desc:"Reserved: S3-compatible continuation store key prefix (enterprise seam; unused in open core)"`
	ContinuationCallbackBaseURL  string   `id:"continuation-callback-base-url" default:"" desc:"Base URL workers POST continuation results back to. Empty derives from --fqdn / web addr."`
	ContinuationSweepPeriod      int      `id:"continuation-sweep-period" default:"900" desc:"Seconds between continuation store sweeps; 0 disables the sweeper (900)"`
	ContinuationRetention        int      `id:"continuation-retention" default:"604800" desc:"Seconds after a run's expiry before its docs are purged (604800 = 7d)"`
	ContinuationStaleResumeAfter int      `id:"continuation-stale-resume-after" default:"600" desc:"Seconds a resume-claim may sit before the run is failed as resumer-stale (600)"`
	ArtifactStore                string   `id:"artifact-store" default:"file" desc:"Snapshot/event artifact store backend: {file} (file)"`
	ArtifactStoreFileDir         string   `id:"artifact-store-file-dir" default:"./chassis/data/artifacts" desc:"Root directory for the file artifact store (./chassis/data/artifacts)"`
	FileCASStore                 string   `id:"filecas-store" default:"file" desc:"Tenant FILES/ content-addressed store backend: {file} (file). s3 is the fleet overlay seam."`
	FileCASStoreFileDir          string   `id:"filecas-store-file-dir" default:"./chassis/data/filecas" desc:"Root directory for the file content-addressed store (./chassis/data/filecas)"`
	FileCASStoreS3Bucket         string   `id:"filecas-store-s3-bucket" default:"" desc:"Reserved: S3-compatible filecas bucket (fleet overlay; unused in open core)"`
	FileCASStoreS3Prefix         string   `id:"filecas-store-s3-prefix" default:"" desc:"Reserved: S3-compatible filecas key prefix (fleet overlay; unused in open core)"`
	FileCASCacheBytes            int      `id:"filecas-cache-bytes" default:"67108864" desc:"In-memory LRU budget (bytes) fronting filecas Get (64MiB). 0 disables the cache."`
	StaticReadTimeout            string   `id:"static-read-timeout" default:"2s" desc:"Budget for one read of a FILES/ asset's bytes from the file store by txco://static. A read that fails or runs past it is tried once more while the op has time; then the request answers 503 with Retry-After, never a 404 (2s)."`
	FileCASMaxFileBytes          int      `id:"filecas-max-file-bytes" default:"10485760" desc:"Largest FILES/ asset the file store's memory cache keeps (10MiB); a larger one is still served, read from the store each time."`
	FileCASDiskCacheDir          string   `id:"filecas-disk-cache-dir" default:"./chassis/data/filecas-cache" desc:"Directory of the file store's disk cache, used when --filecas-disk-cache-bytes is set and the store is remote. Losing it costs only the fetches to fill it again."`
	FileCASDiskCacheBytes        int      `id:"filecas-disk-cache-bytes" default:"0" desc:"Disk budget (bytes) for keeping deployed files (FILES/) near a remote file store: a page the memory cache has dropped is read from disk, and a new version's public files are fetched ahead of the first visitor. Mail, git and printed documents are never kept. Ignored by the file backend, which is already local. 0 disables it."`
	DatasetCacheDir              string   `id:"dataset-cache-dir" default:"./chassis/data/datasets" desc:"Node-local materialise cache for DATASETS/ artifacts (one <hash>.sqlite per content hash) fronting the filecas backend. Fleet nodes point this at persistent disk (e.g. /data/datasets)."`
	DatasetCacheBytes            int      `id:"dataset-cache-bytes" default:"4294967296" desc:"Disk budget (bytes) for the dataset materialise cache; LRU eviction closes the read handle and removes the cached file (4GiB). 0 = unbounded."`
	DatasetMaxFileBytes          int      `id:"dataset-max-file-bytes" default:"4294967296" desc:"Max size of a single DATASETS/ artifact accepted by the blob upload endpoint and enforced again at activation (4GiB)."`
	DatasetMaxRows               int      `id:"dataset-max-rows" default:"200" desc:"Hard cap on rows a txco://dataset query returns; a query's manifest max_rows and the rule's WITH limit clamp under it (200)."`
	OutletMaxRows                int      `id:"outlet-max-rows" default:"500" desc:"Row ceiling for one outlet://<name>/query or /exec result on this node; an outlet's declared max_rows can only tighten it. Crossing it returns txco_outlet_result_too_large with no rows (never a prefix). (500)"`
	OutletMaxBytes               int      `id:"outlet-max-bytes" default:"1048576" desc:"Byte ceiling for one outlet result, measured while rows stream; crossing it returns txco_outlet_result_too_large with no rows (1MiB)."`
	OutletPoolMaxConns           int      `id:"outlet-pool-max-conns" default:"4" desc:"Max connections one outlet's pool holds on this node; the minimum is always 0. A customer database sees roughly nodes × this many connections. (4)"`
	OutletPoolIdle               string   `id:"outlet-pool-idle" default:"60s" desc:"How long an outlet pool keeps an unused connection open before closing it (60s)."`
	OutletIdleClose              string   `id:"outlet-idle-close" default:"5m" desc:"How long an outlet pool that no op has used stays open before the chassis closes it; the next call reopens it (5m)."`
	OutletEgress                 string   `id:"outlet-egress" default:"direct" desc:"How an outlet dials when its declaration sets no egress: direct (from this node's own address) or relay (through --outlet-egress-relays, so connections originate from the relays' addresses). A declaration's egress field overrides it. (direct)"`
	OutletEgressRelays           []string `id:"outlet-egress-relays" default:"" desc:"SOCKS5 relays for outlet egress: relay — ip:port on the fleet's private network (or on the tunnel, with --outlet-egress-wg-config), tried in order. Empty means relay egress is unavailable on this node: an outlet asking for it fails with txco_outlet_connect_failed. ()"`
	OutletPGExecMode             string   `id:"outlet-pg-exec-mode" default:"describe-exec" desc:"pgx execution mode for the postgres outlet driver: describe-exec (default; a describe round trip per statement, never stale, safe behind any pooler) or cache-describe (descriptions cached per connection; one round trip per statement). Both use the extended protocol. (describe-exec)"`
	OutletEgressWGConfig         string   `id:"outlet-egress-wg-config" default:"" desc:"Path to a WireGuard configuration (wg-quick INI: [Interface] PrivateKey/Address, [Peer] PublicKey/Endpoint/AllowedIPs) the chassis brings up in-process — no kernel interface, no root — to reach --outlet-egress-relays by their tunnel addresses. Empty: relays are reached over the host network. The file holds a private key; keep it readable by the chassis only. ()"`
	HTMLExtractTimeout           string   `id:"html-extract-timeout" default:"5s" desc:"Ceiling on one txco://html/extract or html/read call: the fetch (dial, TLS, redirects, headers, body) and the parse together; the op's own deadline can only shorten it (5s)."`
	HTMLExtractMaxBytes          int      `id:"html-extract-max-bytes" default:"3145728" desc:"Largest page txco://html/extract or html/read downloads; a longer body fails with txco_html_response_too_large and nothing is extracted (3145728, 3MiB)."`
	HTMLExtractConcurrency       int      `id:"html-extract-concurrency" default:"16" desc:"txco://html/extract and html/read fetches in flight on this node, across tenants; a call waits for a slot until its deadline (16)."`
	HTMLExtractParseConcurrency  int      `id:"html-extract-parse-concurrency" default:"2" desc:"txco://html/extract and html/read parses running at once on this node; each can hold about 70 MB and a second of CPU on a 3 MiB page, so keep it near the node's CPU count (2)."`
	HTMLExtractTenantConcurrency int      `id:"html-extract-tenant-concurrency" default:"4" desc:"txco://html/extract and html/read calls one tenant may have in flight on this node; one more fails at once with txco_html_busy (4)."`
	HTMLExtractRatePerMin        int      `id:"html-extract-rate-per-min" default:"60" desc:"txco://html/extract and html/read calls one tenant may start per minute on this node; more fail with txco_html_rate_limited. 0 = unlimited (60)."`
	WebSearch                    bool     `id:"web-search" default:"true" desc:"Serve txco://web/search. Off, the op answers txco_web_disabled and sends nothing; the tenant's key is untouched. (true)"`
	WebSearchBraveURL            string   `id:"web-search-brave-url" default:"https://api.search.brave.com/res/v1" desc:"Brave Search API root txco://web/search sends queries under, with the tenant's BRAVE_SEARCH_KEY: /web/search for kind web, /news/search for kind news. The operator points it at a stand-in for tests; a rule never chooses it. (https://api.search.brave.com/res/v1)"`
	WebSearchTimeout             string   `id:"web-search-timeout" default:"5s" desc:"Ceiling on one txco://web/search call: the provider request and its answer; the op's own deadline can only shorten it (5s)."`
	WebSearchConcurrency         int      `id:"web-search-concurrency" default:"16" desc:"txco://web/search requests in flight on this node, across tenants; a call waits for a slot until its deadline (16)."`
	WebSearchTenantConcurrency   int      `id:"web-search-tenant-concurrency" default:"4" desc:"txco://web/search calls one tenant may have in flight on this node; one more fails at once with txco_web_busy (4)."`
	WebSearchRatePerMin          int      `id:"web-search-rate-per-min" default:"60" desc:"txco://web/search calls one tenant may start per minute on this node; more fail with txco_web_rate_limited. 0 = unlimited (60)."`
	APNs                         bool     `id:"apns" default:"true" desc:"Serve txco://push/apns. Off, the op answers txco_apns_disabled and sends nothing. (true)"`
	APNsProductionURL            string   `id:"apns-production-url" default:"https://api.push.apple.com" desc:"Apple's push API txco://push/apns sends to for environment production. The operator points it at a stand-in for tests; an op never chooses it. (https://api.push.apple.com)"`
	APNsDevelopmentURL           string   `id:"apns-development-url" default:"https://api.sandbox.push.apple.com" desc:"Apple's sandbox push API txco://push/apns sends to for environment development (the device tokens of development builds). A stand-in for tests, as --apns-production-url. (https://api.sandbox.push.apple.com)"`
	APNsTimeout                  string   `id:"apns-timeout" default:"5s" desc:"Ceiling on one txco://push/apns call: the connection, Apple's answer; the op's own deadline can only shorten it (5s)."`
	APNsConcurrency              int      `id:"apns-concurrency" default:"64" desc:"txco://push/apns requests in flight on this node, across tenants; a call waits for a slot until its deadline (64)."`
	APNsTenantConcurrency        int      `id:"apns-tenant-concurrency" default:"16" desc:"txco://push/apns calls one tenant may have in flight on this node; one more fails at once with txco_apns_busy (16)."`
	APNsRatePerMin               int      `id:"apns-rate-per-min" default:"600" desc:"txco://push/apns calls one tenant may start per minute on this node; more fail with txco_apns_rate_limited. 0 = unlimited (600)."`
	JWTSignMaxTTL                string   `id:"jwt-sign-max-ttl" default:"1h" desc:"Longest a token txco://jwt/sign makes may live; a WITH ttl over it fails with txco_jwt_ttl_too_long. A signed token is a bearer credential, so keep this short. (1h)"`
	WebFeed                      bool     `id:"web-feed" default:"true" desc:"Serve txco://web/feed. Off, the op answers txco_feed_disabled and fetches nothing. (true)"`
	WebFeedTimeout               string   `id:"web-feed-timeout" default:"5s" desc:"Ceiling on one txco://web/feed call: the fetch (dial, TLS, redirects, headers, body) and the read together; the op's own deadline can only shorten it (5s)."`
	WebFeedMaxBytes              int      `id:"web-feed-max-bytes" default:"3145728" desc:"Largest document txco://web/feed downloads; a longer body fails with txco_feed_response_too_large and nothing is read (3145728, 3MiB)."`
	WebFeedConcurrency           int      `id:"web-feed-concurrency" default:"16" desc:"txco://web/feed fetches in flight on this node, across tenants; a call waits for a slot until its deadline (16)."`
	WebFeedTenantConcurrency     int      `id:"web-feed-tenant-concurrency" default:"4" desc:"txco://web/feed calls one tenant may have in flight on this node; one more fails at once with txco_feed_busy (4)."`
	WebFeedRatePerMin            int      `id:"web-feed-rate-per-min" default:"60" desc:"txco://web/feed calls one tenant may start per minute on this node; more fail with txco_feed_rate_limited. 0 = unlimited (60)."`
	SnapshotBootstrapRef         string   `id:"snapshot-bootstrap-ref" default:"" desc:"If set AND the runtime DB is fresh, fetch this artifact ref and bootstrap-restore it before serving. Empty (default) = no bootstrap."`
	FeedSource                   string   `id:"feed-source" default:"nop" desc:"Control-event feed source: {nop, file}. nop (default) disables the applier; single-node unchanged."`
	FeedSourceFileDir            string   `id:"feed-source-file-dir" default:"./chassis/data/feed" desc:"Root directory for the file feed source (./chassis/data/feed)"`
	FeedPollPeriod               int      `id:"feed-poll-period" default:"15" desc:"Seconds between control-event feed polls; applies when feed-source != nop (15)"`
	FeedSink                     string   `id:"feed-sink" default:"nop" desc:"Control-event feed sink (producer): {nop, file}. nop (default) means admin mutations stay local; no events emitted."`
	FeedSinkBatchSize            int      `id:"feed-sink-batch-size" default:"64" desc:"Max outbox rows drained per pump tick when feed-sink != nop (64)"`
	RoomRelay                    string   `id:"room-relay" default:"" desc:"Cross-node room-message relay: empty (default) = in-process only (single node). ()"`
	EgressPolicy                 string   `id:"egress-policy" default:"private" desc:"Outbound op dial policy: {open, private}. private (default) blocks loopback/private/link-local/CGNAT/cloud-metadata and any egress-deny-cidrs — the SSRF-safe default for a chassis that runs tenant-authored ops. open allows any address; set it (e.g. --egress-policy=open, or an egress-allow-cidrs escape hatch) only when your own rules must reach internal/localhost services. 'txco dev' and start.sh opt into open for local development."`
	EgressDenyCIDRs              []string `id:"egress-deny-cidrs" default:"" desc:"Extra CIDRs the 'private' egress policy also blocks (comma-separated); for deployment-specific internal ranges. ()"`
	EgressAllowCIDRs             []string `id:"egress-allow-cidrs" default:"" desc:"CIDRs the 'private' egress policy allows even if otherwise blocked (comma-separated); explicit escape hatch for a trusted internal op endpoint. ()"`
	SystemOpstacksDir            string   `id:"system-opstacks-dir" default:"" desc:"Optional workspace dir containing an OPS/ tree whose _-prefixed stacks (OPS/_sys/...) overlay the embedded system default. Empty uses the embedded default only (txco serve). txco dev points this at the workspace."`
	SystemOpstacksWatch          bool     `id:"system-opstacks-watch" default:"false" desc:"Watch the system-opstacks dir's OPS/ tree and hot-recompile on change. Off for serve (static after boot); txco dev enables it."`
	ReadFileMaxBytes             int      `id:"read-file-max-bytes" default:"1048576" desc:"Per-file byte cap for the txco://read-file op. Files larger than this are truncated (entry marked truncated) unless the op runs with strict=true, which errors instead. Guards the envelope against oversized inlined content (1048576, 1MiB)."`
	ServerId                     string   `id:"sid" default:"" desc:"Set the Server Id ()"`
	LMTPListenAddrs              []string `id:"lmtp-listen-addrs" default:":2424" desc:"LMTP listen addresses. Comma list of 'unix:/path' or ':port'. Default :2424 (mirrors the chassis convention of high-port defaults; the well-known LMTP port is 24 but that needs root). Set to empty to explicitly disable the head even when 'lmtp' is in --personalities. (:2424)"`
	LMTPMaxMsgBytes              int      `id:"lmtp-max-msg-bytes" default:"26214400" desc:"Max accepted DATA message size in bytes. Postfix rejects with 552 on overflow. (26214400 ~= 25 MiB)"`
	LMTPMaxRecipients            int      `id:"lmtp-max-recipients" default:"50" desc:"Max RCPT TO addresses per LMTP transaction. (50)"`
	LMTPReadTimeout              string   `id:"lmtp-read-timeout" default:"30s" desc:"Per-command read timeout for the LMTP listener. (30s)"`
	LMTPDataTimeout              string   `id:"lmtp-data-timeout" default:"60s" desc:"DATA phase read timeout for the LMTP listener. (60s)"`
	LMTPRespTimeout              string   `id:"lmtp-resp-timeout" default:"30s" desc:"Pipeline response timeout (envelope dispatch → rule verdict) for an LMTP delivery. (30s)"`
	LMTPHostname                 string   `id:"lmtp-hostname" default:"" desc:"Greeting hostname for the LMTP server. Empty (default) uses os.Hostname(). ()"`
	LMTPDefaultHosts             []string `id:"lmtp-default-hosts" default:"" desc:"Comma list of hosts the chassis answers Strategy A on (tenant.stack[+mod]@<host> parses to <tenant>/<stack>). Empty (default) disables Strategy A. Multiple hosts allowed for operators running several MX-receiving names. ()"`
	AttachListenAddrs            []string `id:"attach-listen-addrs" default:"" desc:"Give the attach head (the HTTP routes a machine dials with 'txco attach') a listener of its own: comma list of ':port'/'host:port'. Empty (default) = no listener; the head is then served by the web head on the hostname of --attach-public-url, with no port of its own. Needs 'attach' in --personalities either way. ()"`
	AttachHome                   string   `id:"attach-home" default:"" desc:"The folder 'txco attach' keeps on a machine: its credentials, its detached jobs and the owner's own _attach rules. Set by 'txco attach' itself; it is what the 'owner' workspace provider and the 'attachlink' personality read. ()"`
	AttachRelay                  string   `id:"attach-relay" default:"" desc:"Cross-node delivery for attached workspaces: empty (default) = a machine is reachable only from the node holding its link. Names a registered relay backend; needs a shared --kvstore (redis), which records the node holding each link. ()"`
	AttachPublicURL              string   `id:"attach-public-url" default:"" desc:"The address machines dial to attach, scheme and host (e.g. https://attach.example.com). It is appended to a code made by txco://attach/invite as '<code>@<host>', so 'txco attach <code>' knows where to go. With no --attach-listen-addrs, its hostname is also the one the web head hands to the attach head: every request for that host goes to it and to no stack. ()"`
	MailMapListenAddrs           []string `id:"mailmap-listen-addrs" default:"" desc:"Listen addresses for the mailmap head: a Postfix tcp_table(5) responder that answers the edge MTA's relay_domains lookup ('is <domain> an accepted mail domain?') against tenant_hostnames. Comma list of ':port'/'host:port'/'unix:/path'. Empty (default) disables the head even when 'mailmap' is in --personalities. Bind only where the co-located Postfix reaches it (e.g. the compose network); never a public interface — the responder is unauthenticated. ()"`
	MailMapReadTimeout           string   `id:"mailmap-read-timeout" default:"5s" desc:"Per-request read timeout for the mailmap tcp_table responder. (5s)"`
	MailRelayAddr                string   `id:"mail-relay-addr" default:"" desc:"SMTP submission address the txco://sendmail op hands outbound mail to (host:port), e.g. the edge txco-mail Postfix on the private net. Empty (default) disables sending — the op returns a clear 'no relay configured' error. ()"`
	MailRelayTLS                 string   `id:"mail-relay-tls" default:"none" desc:"TLS mode dialing the mail relay: {none, starttls}. Default 'none' for a trusted private-net relay (same posture as the LMTP inlet); 'starttls' encrypts the hop but doesn't verify the relay's certificate (a private relay's is self-signed). (none)"`
	MailDialTimeoutMS            int      `id:"mail-dial-timeout-ms" default:"5000" desc:"Dial+submit timeout for the mail relay, milliseconds. A down relay fails the send fast rather than hanging the request. (5000)"`
	MailMaxRecipients            int      `id:"mail-max-recipients" default:"50" desc:"Max recipients per txco://sendmail call (one personalized message + relay submit each, synchronously). Over the cap the op errors rather than truncating; bulk/async is a later story. (50)"`
	MailRateLimits               string   `id:"mail-rate-limits" default:"" desc:"Per-tenant outbound send caps as comma-separated <count>/<duration> rules, e.g. \"100/2m,200/4h\". A send is allowed only if EVERY rule is under its cap; over-limit recipients are skipped (reason rate_limited). In-memory, so PER NODE — fleet total is roughly cap×nodes (a runaway-loop safety valve, not fleet-wide accounting). Empty disables. ()"`
	MailSpamThresholds           string   `id:"mail-spam-thresholds" default:"suspicious=5,spam=10" desc:"Score bands for the inbound-mail spam verdict the LMTP inlet derives from an upstream Rspamd milter's headers, as \"suspicious=<score>,spam=<score>\". Sets _txc.mail.spam.verdict to clean/suspicious/spam from _txc.mail.spam.score (which is also exposed raw so txcl can band it independently). When Rspamd added no headers the score is unavailable and the verdict is \"unknown\". (suspicious=5,spam=10)"`
	TCPListenAddrs               []string `id:"tcp-listen-addrs" default:":5050" desc:"Listen addresses for the TCP head. Comma list of 'name=addr' or bare 'addr'. A named entry sets _txc.tcp.listener to that name for ingress routing (e.g. 'webhooks=:5050,iot=:5051'); a bare entry keeps the back-compat name 'default'. Every envelope also carries _txc.tcp.local.{ip,port} for rules that want to route on the raw bound port. Per-listener options follow the address, ';'-separated: ';tls' terminates TLS with the bundled cert manager and makes the SNI hostname the routing fact (.host, matched against verified tenant hostnames); ';self-signed' serves the dev certificate instead (implies tls; never for a public deployment); ';proxy=CIDR|CIDR' makes it an edge-only door behind a TLS-terminating proxy — a PROXY v2 header (AUTHORITY/ALPN/SSL TLVs) is required from those networks and fills the same .host/.tls facts, anyone else is closed; never with tls. e.g. 'irc=:6697;tls,raw=:5050' or 'edge=:16697;proxy=172.16.0.0/12|fdaa::/8'. (:5050) ';handler=NAME' picks the protocol spoken on accepted connections (default 'line'; 'echo' is the built-in example) and with it the inlet a hostname routes into: <stack>/_tcp for line, <stack>/_NAME otherwise."`
	TCPConnectRespTimeout        string   `id:"tcp-connect-resp-timeout" default:"3s" desc:"Time that backends must accept a new connection before dropping it. (3s)"`
	TCPMaxIdleTimeout            string   `id:"tcp-max-idle-timeout" default:"5s" desc:"Max idle time between commands. May be set lower at runtime. (5s)"`
	TCPRespTimeout               string   `id:"tcp-resp-timeout" default:"10s" desc:"Max time for us to respond to command. (10s)"`
	TCPMaxConns                  int      `id:"tcp-max-conns" default:"0" desc:"Max open TCP-head connections on this node, all listeners; past the cap a new connection is answered with one '503 too many connections' line and closed. 0 disables the cap. (0)"`
	TCPDrainTimeout              string   `id:"tcp-drain-timeout" default:"5s" desc:"On shutdown a handler that can end its connections gracefully (irc: ERROR :Server restarting, spread out) gets this long to, then every open TCP-head connection left is closed and the chassis waits up to this long again for their handlers to unwind. (5s)"`
	TCPMaxConnsPerTenant         int      `id:"tcp-max-conns-per-tenant" default:"0" desc:"Max open TCP-head connections per tenant on this node, counted once the connect run has routed; past it the connection is answered with one '503 too many connections' line and closed. 0 disables the cap. (0)"`
	TCPConnFuel                  int      `id:"tcp-conn-fuel" default:"100" desc:"Fuel charged for accepting one TCP-head connection, pre-stamped on its connect run so it lands on that run's usage event (the routed tenant's; _sys for an unrouted connection). Bytes a connection moves outside a run are charged separately at the blob/KV rate (100 per MiB) on its next event. 0 disables the connect charge. (100)"`
	TCPHandshakeTimeout          string   `id:"tcp-handshake-timeout" default:"5s" desc:"Bound on the TLS handshake for a ';tls' listener in --tcp-listen-addrs (a client that stalls its ClientHello is dropped), and on the PROXY header for a ';proxy=' one. (5s)"`
	IRCOIDCIssuers               []string `id:"irc-oidc-issuers" default:"" desc:"The OpenID Connect issuers whose id_tokens the irc protocol handler (';handler=irc' in --tcp-listen-addrs) accepts as a SASL PLAIN password, each with the audiences (OAuth client ids) it is accepted for: comma list of 'ISSUER=AUD|AUD', e.g. 'https://id.example.com=chat-app'. https only, or http on a loopback address for a development issuer. Keys are fetched only from issuers listed here, and a token for an unlisted audience is refused before any run. Empty: every sign-in is refused. ()"`
	IRCOIDCDeviceRevokeURL       string   `id:"irc-oidc-device-revoke-url" default:"" desc:"Where the irc handler asks an issuer to end one device's sign-in, when an account removes that device (DEVICE REMOVE; the device a token names is its device_id claim): POST, 'Authorization: Bearer' and --irc-oidc-device-revoke-secret, a JSON body {client_id, sub, device_id}, answered 2xx. Only for devices that signed in with an issuer at this URL's scheme and host. https only, or http on a loopback address. Empty: a removed device's connections end and it is refused here, but its sign-in at the issuer goes on. ()"`
	IRCOIDCDeviceRevokeSecret    string   `id:"irc-oidc-device-revoke-secret" default:"" desc:"The bearer secret for --irc-oidc-device-revoke-url, which the issuer gave this service. Keep it out of shell history; prefer the env var TXCO_IRC_OIDC_DEVICE_REVOKE_SECRET. ()"`
	IRCPingInterval              string   `id:"irc-ping-interval" default:"30s" desc:"An irc connection quiet this long is sent a PING. (30s)"`
	IRCPingTimeout               string   `id:"irc-ping-timeout" default:"30s" desc:"...and closed if nothing comes back within this. (30s)"`
	IRCSendQ                     int      `id:"irc-sendq" default:"1024" desc:"Lines queued for a slow irc client before the connection is dropped. (1024)"`
	IRCRelay                     string   `id:"irc-relay" default:"" desc:"How irc nodes serving the same networks reach each other: the name of a relay backend a build registers (thanks-computer-service: nats). Needs a shared KV store (--kvstore redis) and notebook store. Empty: this node is the whole network. ()"`
	IRCHistoryTTL                string   `id:"irc-history-ttl" default:"720h" desc:"How long an irc channel keeps what was said, for CHATHISTORY. (720h)"`
	IRCUploads                   string   `id:"irc-uploads" default:"" desc:"Where images an irc client uploads to show in a chat are kept (UPLOAD, with the thanks.computer/upload capability): the client puts the bytes straight to the store, by a URL it is given, and the chat gets a link that opens them until --irc-upload-ttl passes or the message holding it is deleted. The link is the _irc stack's to make (@irc.res.link), on a host whose web rules answer it with txco://upload/open. Empty (default) or \"off\" = nowhere: UPLOAD is refused as disabled. \"disk\" = this node's disk (--irc-uploads-dir), put and fetched through its web head at /_txc/upload/ on --signed-url-base: for a server on its own. Otherwise names a registered uploads store backend. ()"`
	IRCUploadsDir                string   `id:"irc-uploads-dir" default:"./chassis/data/irc-uploads" desc:"The directory --irc-uploads=disk keeps uploads in. What is there when the node starts is deleted."`
	IRCUploadMax                 int      `id:"irc-upload-max" default:"10485760" desc:"Bytes in one irc upload. (10485760, 10 MiB)"`
	IRCUploadsDay                int      `id:"irc-uploads-day" default:"50" desc:"irc uploads one account may make in a day (UTC), counted in KV, across the nodes that share it. -1 = any number. (50)"`
	IRCUploadDayBytes            int      `id:"irc-upload-day-bytes" default:"209715200" desc:"Bytes one account may upload in a day (UTC), as --irc-uploads-day counts. -1 = any number. (209715200, 200 MiB)"`
	IRCUploadTTL                 string   `id:"irc-upload-ttl" default:"24h" desc:"How long an irc upload's link opens it. (24h)"`
	IRCRebalanceAfter            string   `id:"irc-rebalance-after" default:"5m" desc:"With --irc-relay: a node that has held more than its share of a network's connections for this long hands the excess on to the other nodes, where an edge keeps the clients' connections (docs/advanced/protocols/tcp.md); the clients don't reconnect. 0 or off: never. (5m)"`
	DNSListenAddrs               []string `id:"dns-listen-addrs" default:":5354" desc:"Authoritative-DNS listen addresses. Comma list; a bare ':port' or 'host:port' binds UDP AND TCP on that address; a 'udp:host:port' or 'tcp:host:port' entry binds that ONE transport (for a front that delivers the two on different addresses — Fly needs 'udp:fly-global-services:53,tcp:0.0.0.0:53'). DNS requires both transports to reach the head one way or another; a one-transport bind logs a warning. NOTE: the 'udp:'/'tcp:' prefixes used to be ignored (both transports bound); they are now honoured. Default :5354 — deliberately NOT :5353 (that's mDNS on macOS and clashes); the well-known DNS port 53 needs root/CAP_NET_BIND_SERVICE or a front LB. Set empty to disable the head even when 'dns' is in --personalities. (:5354)"`
	DNSChallengeStore            string   `id:"dns-challenge-store" default:"" desc:"Where the transient _acme-challenge TXT records of an ACME DNS-01 solve are kept while a certificate issues: '' or 'memory' (default) = in this process, correct when it is the ONLY authoritative nameserver; 'kv' = the shared --kvstore (requires --kvstore=redis; refused otherwise), so a challenge written on any head — by the bundled solver or the RFC2136 receiver — is served by every head, which a CA validating against a multi-nameserver NS set requires. Makes heads SERVE one challenge; it does not coordinate certificate issuance between them (that is --cert-storage-dsn). ()"`
	DNSRRLPerSec                 int      `id:"dns-rrl-per-sec" default:"0" desc:"Per-source-IP DNS response-rate-limit (queries/sec); over-limit queries are dropped (anti-amplification). 0 (default) disables. (0)"`
	DNSNameservers               []string `id:"dns-nameservers" default:"" desc:"Authoritative nameserver hostnames advertised in synthesized zone NS records (and printed as delegation instructions on 'txco dns zone create'). Comma list, e.g. 'ns1.txco.io,ns2.txco.io'. Empty disables NS synthesis. ()"`
	DNSEdgeIPs                   []string `id:"dns-edge-ips" default:"" desc:"Edge IPv4/IPv6 addresses synthesized as the A/AAAA target for a delegated zone's apex and per-stack hosts. Comma list, e.g. '203.0.113.10'. Empty disables A/AAAA synthesis. ()"`
	DNSMXHost                    string   `id:"dns-mx-host" default:"" desc:"Mail exchanger hostname synthesized as the MX target for delegated-zone hosts (the chassis LMTP head's public name). Empty disables MX synthesis. ()"`
	DNSMXPriority                int      `id:"dns-mx-priority" default:"10" desc:"Preference value for synthesized MX records. (10)"`
	DNSSynthTTL                  int      `id:"dns-synth-ttl" default:"60" desc:"TTL (seconds) applied to synthesized pattern records. (60)"`
	DNSSPF                       string   `id:"dns-spf" default:"" desc:"Override the apex SPF TXT synthesized for delegated mail zones. Empty (default) auto-derives 'v=spf1 ip4:<edge-ips> mx ~all' (softfail) so outbound from the relay passes. Only emitted when --dns-mx-host is set. ()"`
	DNSDMARC                     string   `id:"dns-dmarc" default:"v=DMARC1; p=none" desc:"DMARC policy TXT synthesized at _dmarc.<zone> for delegated mail zones. Default p=none (monitor, no rejection) with no rua (no automated report mailbox yet). Empty disables. Only emitted when --dns-mx-host is set. (v=DMARC1; p=none)"`
	DNSIMAPSPort                 int      `id:"dns-imaps-port" default:"0" desc:"Port advertised in synthesized RFC 6186 _imaps._tcp SRV records for delegated zones — at the apex and every per-stack host, target = the name itself; the default-suffix wildcard zone advertises imap.<suffix> (one target under the wildcard certificate) — for mail clients that implement RFC 6186 discovery (Thunderbird does not — it fetches the /.well-known/autoconfig XML a stack can serve; see docs/advanced/protocols/imap.md). 0 (default) emits no SRV. Set 993 only when an IMAPS front door serves every hostname of the zone. (0)"`
	DNSCalDAVSPort               int      `id:"dns-caldavs-port" default:"0" desc:"Port advertised in synthesized RFC 6764 _caldavs._tcp SRV records for delegated zones (at the apex and every per-stack host, target = the name itself, with a TXT \"path=/.well-known/caldav\" beside it; the default-suffix wildcard zone advertises caldav.<suffix>) — for calendar clients that discover a server from an e-mail address. 0 (default) emits no SRV. Set 443 when the 'calendar' personality serves every hostname of the zone. (0)"`
	DNSCardDAVSPort              int      `id:"dns-carddavs-port" default:"0" desc:"Port advertised in synthesized RFC 6764 _carddavs._tcp SRV records for delegated zones (at the apex and every per-stack host, target = the name itself, with a TXT \"path=/.well-known/carddav\" beside it; never on the default-suffix wildcard) — for contacts apps that discover a server from an e-mail address. 0 (default) emits no SRV. Set 443 when the 'contacts' personality serves every hostname of the zone. (0)"`
	DNSIPP                       bool     `id:"dns-ipp" default:"false" desc:"Synthesize ipp.<zone> A/AAAA (the edge IPs) for every delegated pattern zone — the hostname the 'ipp' personality answers on (ipps://ipp.<zone>/p/<printer>). Computed at snapshot build, so zones created before the flag was set get the name on the next reload. false (default) emits nothing. Set true when the 'ipp' personality serves the fleet. (false)"`
	DNSTenantZoneManagement      bool     `id:"dns-tenant-zone-management" default:"false" desc:"Escape hatch: allow tenants holding the dns:* capability to manage their OWN delegated zones + override records (and render). Default false — DNS zone management is operator-only (super-admin), since delegating zone control to tenants is a sharp edge we don't encourage. The chassis-global synthesis config (--dns-* / 'dns config set') is always super-admin regardless."`
	DNSRequireZoneVerification   bool     `id:"dns-require-zone-verification" default:"false" desc:"Require a delegated zone's NS to resolve to --dns-nameservers before it confers ANY authority (DKIM signing, verified-sender, inbound routing, authoritative serving). Default false — a created zone is trusted immediately (dev / single-operator). Set true for multi-tenant self-service: 'txco dns zone create' leaves the zone PENDING until 'txco dns zone verify' confirms the NS delegation, closing the squatting hole. (false)"`
	DNSUpdateTSIGKeyName         string   `id:"dns-update-tsig-key-name" default:"" desc:"TSIG key name authorizing RFC2136 dynamic UPDATE of _acme-challenge TXT records (lets an external ACME client, e.g. Caddy's caddy-dns/rfc2136, inject DNS-01 challenges into this authoritative server). Empty disables the UPDATE path entirely — every UPDATE is refused. Both this and --dns-update-tsig-secret must be set to enable it. ()"`
	DNSUpdateTSIGSecret          string   `id:"dns-update-tsig-secret" default:"" desc:"Base64-encoded shared secret for the --dns-update-tsig-key-name TSIG key (same value configured in the ACME client). Keep it out of shell history; prefer the env var TXCO_DNS_UPDATE_TSIG_SECRET. ()"`
	DNSObserveSample             int      `id:"dns-observe-sample" default:"1" desc:"DNS observe tap: after a query in a delegated zone is answered on the wire, a compact record of it (question, client, reply) is dispatched fire-and-forget into the zone tenant's _dns stack — the stack's existence is the subscription, like _cron. 1 (default) taps every answered query; N taps one in N; 0 disables the tap. Queries the head refuses (unserved names), drops (RRL), or receives as RFC2136 UPDATEs are never tapped. Each tapped query is a normal (fuel-metered) run of the tenant's _dns stack. (1)"`
	DNSObserveMaxInflight        int      `id:"dns-observe-max-inflight" default:"8" desc:"Max concurrent observe-tap dispatches into _dns stacks. Tapped queries wait in a bounded in-memory queue; when it is full the tap drops (chassis.dns.observe outcome=dropped) rather than ever delaying a wire reply. (8)"`
	DNSStackDeadlineMs           int      `id:"dns-stack-deadline-ms" default:"1500" desc:"Stack-answered zones (txco dns zone set <origin> --answer stack): how long the head waits for the tenant's _dns stack to EMIT @dns.res before answering with the zone's fallback (proposal or servfail). The run is not cancelled at the deadline — a late answer still warms the answer cache. Resolvers retry at ~1-2s, so keep this well under that. (1500)"`
	DNSStackDispatchPerSec       int      `id:"dns-stack-dispatch-per-sec" default:"20" desc:"Per-zone ceiling on _dns stack dispatches per second for stack-answered zones; queries over the limit answer with the zone's fallback instead of queueing (a random-subdomain flood defeats the answer cache by construction, so this is the real cost ceiling). 0 disables the limiter (dev). (20)"`
	IMAPListenAddrs              []string `id:"imap-listen-addrs" default:"" desc:"Plaintext IMAP listen addresses for the 'imap' personality. Comma list of ':port' or 'host:port'. Empty (default) — no default port: a front proxy (edge Caddy layer4, nginx stream) terminates TLS and forwards here, or use --imap-tls-addrs. The head stays silent when both lists are empty even with 'imap' in --personalities. ()"`
	IMAPTLSAddrs                 []string `id:"imap-tls-addrs" default:"" desc:"Implicit-TLS (IMAPS) listen addresses, e.g. ':993'. The certificate comes from --imap-tls-cert-file/--imap-tls-key-file when set, else from the bundled cert manager (ACME DNS-01 against the 'dns' head; --imap-hostname is added to the managed set). Empty (default) disables IMAPS. ()"`
	IMAPHostname                 string   `id:"imap-hostname" default:"" desc:"Public hostname of the IMAP head (e.g. imap.example.com). Added to the bundled cert manager's managed names when --imap-tls-addrs is set without cert files. ()"`
	IMAPTLSCertFile              string   `id:"imap-tls-cert-file" default:"" desc:"PEM certificate chain for --imap-tls-addrs, obtained by anything else (certbot, a same-host Caddy). With --imap-tls-key-file it bypasses the bundled cert manager. ()"`
	IMAPTLSKeyFile               string   `id:"imap-tls-key-file" default:"" desc:"PEM private key matching --imap-tls-cert-file. ()"`
	IMAPSelfSigned               bool     `id:"imap-self-signed" default:"false" desc:"Serve a self-signed certificate (minted in memory at boot; loopback + the dev-local hostname patterns + --imap-hostname) when no cert files and no bundled cert manager apply — so a desktop mail client, which refuses LOGIN over plaintext, can connect with STARTTLS on --imap-listen-addrs or IMAPS on --imap-tls-addrs and trust the certificate once. txco dev --imap turns this on. Never for a public deployment. (false)"`
	IMAPWireDebug                bool     `id:"imap-wire-debug" default:"false" desc:"Log every IMAP command and response line at DEBUG (chassis.imap.wire). Includes credentials in the clear — for diagnosing a mail client on a dev machine only. (false)"`
	IMAPStore                    string   `id:"imap-store" default:"sqlite" desc:"Backend for the IMAP mailbox index (accounts, mailboxes, message rows; bytes live in the content store): sqlite (bundled), or a backend an overlay registers (the hosted build: postgres, reading TXCO_DB_AUTH_DSN). sqlite is a per-node file at --imap-db-path, opened only when 'imap' is in --personalities — never the runtime DB. Any other backend is SHARED and is opened on every node, so txco://imap/* on any node project into the one index the head serves; if it fails to open on a node without the head, the ops answer txco_imap_disabled there until restart. (sqlite)"`
	IMAPDBPath                   string   `id:"imap-db-path" default:"./chassis/data/imap.db" desc:"Path to the bundled IMAP index SQLite file (used by --imap-store=sqlite; ignored by other backends). Its parent dir is created on boot. (./chassis/data/imap.db)"`
	NotebookStore                string   `id:"notebook-store" default:"sqlite" desc:"Backend for the notebook store (txco://notebook/*: append-only records per tenant/namespace/name): sqlite (bundled), or a backend an overlay registers (the hosted build: postgres, reading TXCO_DB_NOTEBOOK_DSN, else TXCO_DB_AUTH_DSN). sqlite is a per-node file at --notebook-db-path — never the runtime DB. The store opens on every node; a non-sqlite backend that fails to open answers txco_notebook_disabled until restart. (sqlite)"`
	NotebookDBPath               string   `id:"notebook-db-path" default:"./chassis/data/notebook.db" desc:"Path to the bundled notebook SQLite file (used by --notebook-store=sqlite; ignored by other backends). Its parent dir is created on boot. (./chassis/data/notebook.db)"`
	NotebookMaxEntryBytes        int      `id:"notebook-max-entry-bytes" default:"65536" desc:"Per-entry byte cap for the data of a txco://notebook/append; a larger value errors as txco_notebook_too_large. 0 = unlimited. (65536, 64KiB)"`
	NotebookMaxReadRows          int      `id:"notebook-max-read-rows" default:"1000" desc:"Page ceiling for txco://notebook/read and the admin read endpoint; a WITH limit clamps under it. The default page (no limit given) is 100. (1000)"`
	NotebookMaxTTL               int      `id:"notebook-max-ttl" default:"0" desc:"Upper bound in seconds for a notebook entry TTL (WITH ttl, or a head default); longer requests are clamped. 0 = unlimited. (0)"`
	NotebookMaxExportBytes       int      `id:"notebook-max-export-bytes" default:"8388608" desc:"Byte cap for one txco://notebook/export response body; the export stops on a line boundary, reports truncated, and returns a cursor to resume from. 0 = unlimited. (8388608, 8MiB)"`
	NotebookSweepPeriod          string   `id:"notebook-sweep-period" default:"10m" desc:"How often each node deletes expired notebook entries, in batches of --notebook-sweep-batch. Expired entries are already invisible to reads; the sweep reclaims space. 0 disables. (10m)"`
	NotebookSweepBatch           int      `id:"notebook-sweep-batch" default:"1000" desc:"Rows deleted per notebook sweep statement; a sweep repeats until a batch comes back short. (1000)"`
	IMAPInsecureAuth             bool     `id:"imap-insecure-auth" default:"false" desc:"Accept LOGIN on a plaintext connection. For txco dev (loopback) and behind-a-proxy deployments where TLS terminates upstream; leave false when clients reach the plaintext port directly. (false)"`
	IMAPMaxConnsPerAccount       int      `id:"imap-max-conns-per-account" default:"16" desc:"Max simultaneous authenticated IMAP connections per account (desktop clients open 5-10 per wake). 0 disables the cap. (16)"`
	IMAPLoginRate                int      `id:"imap-login-rate" default:"10" desc:"Max IMAP LOGIN commands per minute, applied per client IP and per username independently, before any lookup: a flood guard for the command itself; attempts over the limit answer NO [LIMIT]. Password checks are limited separately, across every head, by --login-rate. 0 disables. (10)"`
	IMAPRefuseBareUsernames      bool     `id:"imap-refuse-bare-usernames" default:"false" desc:"Refuse an IMAP LOGIN whose username has no @. By default a bare local part (\"paris\") signs in when it names exactly one account on the whole chassis — mail clients send it when the address domain and the server name line up — but that lookup cannot be scoped to a tenant (the IMAP head knows no hostname at login). Each such login is logged with bare=true: read that before turning this on, because every client that relies on it must then be given its full address. A later release turns it on by default. (false)"`
	LoginRate                    int      `id:"login-rate" default:"30" desc:"Max password checks per minute, per client IP and per principal, shared by every head that signs in with a credential (imap, calendar, contacts, webdav, ipp): a guess over CalDAV spends the same budget as one over IMAP. Counted only on verified-login-cache misses (a DAV client sends its password with every request; hits cost nothing). Over the limit answers 429 (DAV, IPP) or NO [LIMIT] (IMAP) without touching the password. Behind a front proxy the DAV and IPP heads see the proxy's address, so every client it fronts shares one per-IP bucket, unless --web-trusted-proxies names the proxy. 0 disables. (30)"`
	IMAPSyncInterval             string   `id:"imap-sync-interval" default:"15s" desc:"How often the IMAP head re-reads the modseq of every SELECTed mailbox from the index and delivers what changed (EXISTS / EXPUNGE / FETCH FLAGS, including to IDLE clients). Writes made in this process are delivered at once; the tick covers writes from other nodes against a shared index (ops elsewhere, a second head). One indexed point read per selected mailbox per tick, a full re-read only when the modseq moved. 0 disables the tick: remote changes then surface on a client's next command only. (15s)"`
	IMAPRespTimeout              string   `id:"imap-resp-timeout" default:"30s" desc:"Answer lane: how long the IMAP head waits for the tenant's _imap stack to EMIT @imap.res before answering NO [UNAVAILABLE] for a mailbox whose policy says 'stack'. The run keeps its own 60s context; a late answer is discarded. (30s)"`
	IMAPObserveSample            int      `id:"imap-observe-sample" default:"1" desc:"Observe lane: after a client mutation commits (append, move, copy, expunge, create, delete, rename; flags only where a mailbox opts in), a record of it is dispatched fire-and-forget into the account tenant's _imap stack — the stack's existence is the subscription, like _dns. 1 (default) observes every mutation; N one in N; 0 disables the lane. Each observed mutation is a normal (fuel-metered) run. (1)"`
	IMAPObserveMaxInflight       int      `id:"imap-observe-max-inflight" default:"8" desc:"Max concurrent observe-lane dispatches into _imap stacks; over the bounded queue the observation is dropped (chassis.imap.observe outcome=dropped) rather than ever delaying the client. (8)"`
	IMAPProxyProtocol            []string `id:"imap-proxy-protocol" default:"" desc:"CIDRs of front proxies allowed to prefix connections with a PROXY protocol (v1/v2) header — the real client IP then survives a TLS-terminating edge (Caddy layer4, haproxy) for throttles and the envelope's _txc.client.ip. Connections from other addresses are served as-is (a header from them is not honoured). Empty (default) disables. ()"`
	WebTrustedProxies            []string `id:"web-trusted-proxies" default:"" desc:"CIDRs (or bare IPs) of the HTTP proxies in front of the web head. When a request's socket peer is one of them, the client address is read from X-Forwarded-For: the first address from the right that is not itself a trusted proxy, so nothing a client types into the header is ever reached. It is what the calendar, contacts, webdav and ipp heads key their per-IP login limits on (and log), what the websocket head records, and the ip in the web access log. From any other peer the header is ignored. Empty (the default) trusts nobody: the client is the socket peer, which behind a proxy is the proxy — every client then shares one per-IP login budget. Several entries may be separated by spaces or commas. The HTTP counterpart of --imap-proxy-protocol. (none)"`
	IMAPAppendMaxBytes           int      `id:"imap-append-max-bytes" default:"33554432" desc:"Max rendered message size a txco://imap/append may store. Bytes go to the content store and only references ride the envelope, so this matches --blob-max-bytes rather than an envelope cap. (33554432, 32 MiB)"`
	CalendarStore                string   `id:"calendar-store" default:"sqlite" desc:"Backend for the calendar index (accounts, calendars, iCalendar objects — the objects live here, never the blob CAS): sqlite (bundled), or a backend an overlay registers (the hosted build: postgres, reading TXCO_DB_AUTH_DSN). sqlite is a per-node file at --calendar-db-path, opened only when 'calendar' is in --personalities — never the runtime DB. Any other backend is SHARED and is opened on every node, so txco://calendar/* on any node project into the one index the head serves; if it fails to open on a node without the head, the ops answer txco_calendar_disabled there until restart. (sqlite)"`
	CalendarDBPath               string   `id:"calendar-db-path" default:"./chassis/data/calendar.db" desc:"Path to the bundled calendar index SQLite file (used by --calendar-store=sqlite; ignored by other backends). Its parent dir is created on boot. (./chassis/data/calendar.db)"`
	CalendarPathPrefix           string   `id:"calendar-path-prefix" default:"/dav" desc:"URL prefix the 'calendar' personality reserves on EVERY hostname the web head serves (plus /.well-known/caldav, which redirects into it): CalDAV under <prefix>/<username>/…, ICS feeds under <prefix>/feed/<token>.ics. Requests here are answered from the calendar index and never run a stack. Move it when a tenant's own routes need /dav. (/dav)"`
	CalendarInsecureAuth         bool     `id:"calendar-insecure-auth" default:"false" desc:"Accept Basic authentication on a plaintext request. Off (default), a request must arrive over TLS — the chassis's own --web-tls-addr listener, or X-Forwarded-Proto: https from a front proxy that terminates TLS (the same trust the admin surface extends). For txco dev only. (false)"`
	CalendarRespTimeout          string   `id:"calendar-resp-timeout" default:"30s" desc:"Answer lane: how long the calendar head waits for the tenant's _calendar stack to EMIT @calendar.res before answering 403 for a calendar whose policy says 'stack'. The run keeps its own 60s context; a late answer is discarded. (30s)"`
	CalendarObserveSample        int      `id:"calendar-observe-sample" default:"1" desc:"Observe lane: after a client mutation commits (put, delete, mkcalendar, remove, proppatch where the calendar's policy says observe), a record of it is dispatched fire-and-forget into the account tenant's _calendar stack — the stack's existence is the subscription, like _imap. 1 (default) observes every mutation; N one in N; 0 disables the lane. Each observed mutation is a normal (fuel-metered) run. (1)"`
	CalendarObserveMaxInflight   int      `id:"calendar-observe-max-inflight" default:"8" desc:"Max concurrent observe-lane dispatches into _calendar stacks; over the bounded queue the observation is dropped (chassis.calendar.observe outcome=dropped) rather than ever delaying the client. (8)"`
	CalendarObjectMaxBytes       int      `id:"calendar-object-max-bytes" default:"1048576" desc:"Size cap for one iCalendar object, for txco://calendar/put and a client PUT (413 over it; also advertised as CALDAV:max-resource-size). Objects live in the index, so keep this small. (1048576, 1 MiB)"`
	CalendarFeedMaxAge           int      `id:"calendar-feed-max-age" default:"300" desc:"Cache-Control max-age (seconds) on ICS feed responses, so a subscription poller (Google Calendar, Outlook) that respects it re-reads at most this often. The feed carries an ETag either way. (300)"`
	ContactsStore                string   `id:"contacts-store" default:"sqlite" desc:"Backend for the contacts index (accounts, address books, vCard objects — the objects live here, never the blob CAS): sqlite (bundled), or a backend an overlay registers (the hosted build: postgres, reading TXCO_DB_AUTH_DSN). sqlite is a per-node file at --contacts-db-path, opened only when 'contacts' is in --personalities — never the runtime DB. Any other backend is SHARED and is opened on every node, so txco://contacts/* on any node project into the one index the head serves; if it fails to open on a node without the head, the ops answer txco_contacts_disabled there until restart. (sqlite)"`
	ContactsDBPath               string   `id:"contacts-db-path" default:"./chassis/data/contacts.db" desc:"Path to the bundled contacts index SQLite file (used by --contacts-store=sqlite; ignored by other backends). Its parent dir is created on boot. (./chassis/data/contacts.db)"`
	ContactsPathPrefix           string   `id:"contacts-path-prefix" default:"/carddav" desc:"URL prefix the 'contacts' personality reserves on EVERY hostname the web head serves (plus /.well-known/carddav, which redirects into it): CardDAV under <prefix>/<username>/addressbooks/…. Requests here are answered from the contacts index and never run a stack. Must differ from --calendar-path-prefix. Move it when a tenant's own routes need /carddav. (/carddav)"`
	ContactsInsecureAuth         bool     `id:"contacts-insecure-auth" default:"false" desc:"Accept Basic authentication on a plaintext request. Off (default), a request must arrive over TLS — the chassis's own --web-tls-addr listener, or X-Forwarded-Proto: https from a front proxy that terminates TLS (the same trust the admin surface extends). For txco dev only. (false)"`
	ContactsRespTimeout          string   `id:"contacts-resp-timeout" default:"30s" desc:"Answer lane: how long the contacts head waits for the tenant's _contacts stack to EMIT @contacts.res before answering 403 for an address book whose policy says 'stack'. The run keeps its own 60s context; a late answer is discarded. (30s)"`
	ContactsObserveSample        int      `id:"contacts-observe-sample" default:"1" desc:"Observe lane: after a client mutation commits (put, delete, mkaddressbook, remove, proppatch where the address book's policy says observe), a record of it is dispatched fire-and-forget into the account tenant's _contacts stack — the stack's existence is the subscription, like _calendar. 1 (default) observes every mutation; N one in N; 0 disables the lane. Each observed mutation is a normal (fuel-metered) run. (1)"`
	ContactsObserveMaxInflight   int      `id:"contacts-observe-max-inflight" default:"8" desc:"Max concurrent observe-lane dispatches into _contacts stacks; over the bounded queue the observation is dropped (chassis.contacts.observe outcome=dropped) rather than ever delaying the client. (8)"`
	ContactsObjectMaxBytes       int      `id:"contacts-object-max-bytes" default:"1048576" desc:"Size cap for one vCard object, for txco://contacts/put and a client PUT (413 over it; also advertised as CARDDAV:max-resource-size). A contact photo is a few hundred KB; objects live in the index, so keep this small. (1048576, 1 MiB)"`
	DriveStore                   string   `id:"drive-store" default:"sqlite" desc:"Backend for the drive INDEX (collections, accounts, resource rows — names, versions, hierarchy; the bytes live in --drive-objects): sqlite (bundled), or a backend an overlay registers (the hosted build: postgres, reading TXCO_DB_AUTH_DSN). sqlite is a per-node file at --drive-db-path, opened only when 'webdav' is in --personalities — never the runtime DB. Any other backend is SHARED and is opened on every node, so txco://drive/* on any node project into the one index the head serves; if it fails to open on a node without the head, the ops answer txco_drive_disabled there until restart. (sqlite)"`
	DriveDBPath                  string   `id:"drive-db-path" default:"./chassis/data/drive.db" desc:"Path to the bundled drive index SQLite file (used by --drive-store=sqlite; ignored by other backends). Its parent dir is created on boot. (./chassis/data/drive.db)"`
	DriveObjects                 string   `id:"drive-objects" default:"file" desc:"Object store for drive resource BYTES: file (bundled, a directory at --drive-objects-file-dir), or a backend an overlay registers (the hosted build: s3). Every node that opens the drive index opens this too. (file)"`
	DriveObjectsFileDir          string   `id:"drive-objects-file-dir" default:"./chassis/data/drive" desc:"Root directory for the bundled file drive object store (used by --drive-objects=file). One immutable file per stored version under <tenant>/<collection>/<resource>/<version>. (./chassis/data/drive)"`
	DrivePathPrefix              string   `id:"drive-path-prefix" default:"/drive" desc:"URL prefix the 'webdav' personality reserves on EVERY hostname the web head serves: the mount URL is https://<host><prefix>/ and the authenticated account's collection is its root. Requests here are answered from the drive index and never run a stack. Must differ from --calendar-path-prefix and --contacts-path-prefix. Move it when a tenant's own routes need /drive. (/drive)"`
	DriveInsecureAuth            bool     `id:"drive-insecure-auth" default:"false" desc:"Accept Basic authentication on a plaintext request. Off (default), a request must arrive over TLS — the chassis's own --web-tls-addr listener, or X-Forwarded-Proto: https from a front proxy that terminates TLS (the same trust the admin surface extends). For txco dev only. (false)"`
	DriveMaxFileBytes            int      `id:"drive-max-file-bytes" default:"4294967296" desc:"Size cap for one drive file, for a client PUT (413 over it) and txco://drive/put. Bytes stream to the object store, so this bounds storage, not memory. 0 = unlimited. (4294967296, 4 GiB)"`
	DriveMaxCollectionBytes      int      `id:"drive-max-collection-bytes" default:"0" desc:"Cap on a collection's total live bytes; a write past it answers 507 (WebDAV) or txco_drive_quota (ops). 0 = unlimited. (0)"`
	DriveMaxResources            int      `id:"drive-max-resources" default:"0" desc:"Cap on a collection's live files + directories; a create past it answers 507 (WebDAV) or txco_drive_quota (ops). 0 = unlimited. (0)"`
	DriveHistoryMax              int      `id:"drive-history-max" default:"2592000" desc:"The longest, in seconds, a drive collection may keep what it was: a stack asks with txco://drive/collection keep=<seconds>, and a longer ask is brought down to this. A collection that keeps can be read as it was at a time, under .snapshot/<time>/ on the WebDAV head. 0 = no collection keeps anything. (2592000, 30 days)"`
	DriveHistoryMaxBytes         int      `id:"drive-history-max-bytes" default:"1073741824" desc:"Cap on the bytes a collection's kept past holds beyond its live files (replaced and deleted versions; they are outside --drive-max-collection-bytes). Over it, the sweeper shortens that collection's past from the far end until it fits. 0 = unlimited. (1073741824, 1 GiB)"`
	DriveOpMaxBytes              int      `id:"drive-op-max-bytes" default:"33554432" desc:"Cap on the bytes txco://drive/put accepts from the envelope and txco://drive/get returns into it (both are buffered JSON, unlike the streaming head). A larger file is stored and served by the head but read by an op only up to this cap (txco_drive_too_large). 0 = unlimited. (33554432, 32 MiB)"`
	SignedURLBase                string   `id:"signed-url-base" default:"" desc:"Public origin (scheme://host[:port], no path) that txco://drive/sign mints its URLs on; the web head serves them at /_txc/signed/<token> on every hostname, so any name that reaches it works. Empty derives from --continuation-callback-base-url, then --fqdn / web addr."`
	DriveSweepPeriod             int      `id:"drive-sweep-period" default:"900" desc:"Seconds between drive sweeps on a node running the 'webdav' head: superseded versions and the objects of failed writes are reclaimed, tombstones past --drive-tombstone-retention hard-deleted. Idempotent, so several heads sweeping is wasteful, not wrong. 0 disables. (900)"`
	DriveSweepGrace              int      `id:"drive-sweep-grace" default:"3600" desc:"Seconds an object must be older than before the sweeper may reclaim it — covers a put whose bytes landed before its index row and a reader still streaming a version that was just replaced. (3600)"`
	DriveTombstoneRetention      int      `id:"drive-tombstone-retention" default:"604800" desc:"Seconds a deleted resource's tombstone row stays, so a txco://drive/list since=<modseq> consumer can learn of the deletion; the sweeper hard-deletes older ones. Bytes are reclaimed after --drive-sweep-grace regardless. (604800 = 7d)"`
	GitPathPrefix                string   `id:"git-path-prefix" default:"/git" desc:"URL prefix the 'git' personality reserves on EVERY hostname the web head serves: a repository is cloned from https://<host><prefix>/<repo>.git with a credential whose scopes cover git:<repo>:fetch (and git:<repo>:push to push). Smart HTTP only; requests here never run a stack except a push's lanes into the tenant's _git stack. Must differ from the other DAV prefixes. (/git)"`
	GitInsecureAuth              bool     `id:"git-insecure-auth" default:"false" desc:"Accept Basic authentication on a plaintext request. Off (default), a request must arrive over TLS — the chassis's own --web-tls-addr listener, or X-Forwarded-Proto: https from a front proxy that terminates TLS. For txco dev only. (false)"`
	GitMaxPackBytes              int      `id:"git-max-pack-bytes" default:"16777216" desc:"Cap on one git request body: a push's pack, a fetch's negotiation. A larger push is refused with 'pack too large' in its report. 0 = unlimited. (16777216, 16 MiB)"`
	GitMaxObjectBytes            int      `id:"git-max-object-bytes" default:"1048576" desc:"Cap on one git object (a file's bytes) a push may deliver; the push is refused naming the path and the size. 0 = unlimited. (1048576, 1 MiB)"`
	GitMaxObjects                int      `id:"git-max-objects" default:"5000" desc:"Cap on the objects one push's pack may carry, read from the pack header before anything is inflated. 0 = unlimited. (5000)"`
	GitMaxRepoBytes              int      `id:"git-max-repo-bytes" default:"67108864" desc:"Cap on a repository's stored objects, a push's new ones included; a push past it is refused. 0 = unlimited. (67108864, 64 MiB)"`
	GitRespTimeout               string   `id:"git-resp-timeout" default:"10s" desc:"Answer lane: how long the git head waits for the tenant's _git stack to EMIT @git.res before refusing a push to a repository whose policy says 'stack'. Runs after the objects are stored and the response headers are out, so a front proxy's time-to-headers never counts it; keep it under the client's patience. The run keeps its own 60s context; a late answer is discarded. (10s)"`
	GitObserveSample             int      `id:"git-observe-sample" default:"1" desc:"Observe lane: after a push is accepted, a record of it is dispatched fire-and-forget into the tenant's _git stack — the stack's existence is the subscription. 1 (default) observes every push; N one in N; 0 disables the lane. Each observed push is a normal (fuel-metered) run. (1)"`
	GitObserveMaxInflight        int      `id:"git-observe-max-inflight" default:"8" desc:"Max concurrent observe-lane dispatches into _git stacks; over the bounded queue the observation is dropped (chassis.git.observe outcome=dropped) rather than ever delaying the client. (8)"`
	GitStore                     string   `id:"git-store" default:"sqlite" desc:"Backend for the git INDEX (repositories, their objects' ids and sizes, their refs; the objects' content lives in the filecas store): sqlite (bundled), or a backend an overlay registers (the hosted build: postgres, reading TXCO_DB_AUTH_DSN). sqlite is a per-node file at --git-db-path, opened only when 'git' is in --personalities — never the runtime DB. Any other backend is SHARED and is opened on every node, so txco://repo/* on any node project into the one index the head serves. (sqlite)"`
	GitDBPath                    string   `id:"git-db-path" default:"./chassis/data/git.db" desc:"Path to the bundled git index SQLite file (used by --git-store=sqlite; ignored by other backends). Its parent dir is created on boot. (./chassis/data/git.db)"`
	GitTextOnly                  bool     `id:"git-text-only" default:"true" desc:"Refuse a push that adds or changes a file which is not text (valid UTF-8 without a NUL byte), a symlink, an executable or a submodule, naming the path. Configuration repositories hold text; turn it off for a repository of anything else. (true)"`
	WebsocketMaxConns            int      `id:"websocket-max-conns" default:"8192" desc:"Max open WebSocket sessions on this node, all tenants; an upgrade past the cap answers 503 with Retry-After. A memory guard, not a throughput limit: an idle session costs ~50 KB and no processor time, and message work is bounded by tenant admission. Keep it under the process's file-descriptor limit and under any front proxy's connection cap. 0 disables the cap. Needs 'websocket' (with 'web') in --personalities. (8192)"`
	WebsocketMaxConnsPerTenant   int      `id:"websocket-max-conns-per-tenant" default:"2048" desc:"Max open WebSocket sessions per tenant on this node; past it an upgrade answers 503 with Retry-After. Stops one tenant from taking a node's whole session budget. 0 disables the cap. (2048)"`
	WebsocketMaxMessageBytes     int      `id:"websocket-max-message-bytes" default:"262144" desc:"Max bytes of one complete WebSocket message, inbound (a larger one closes the session with 1009) and outbound (txco://websocket/send answers txco_websocket_message_too_large). Text and binary alike; a stack may lower it per session at accept. (262144, 256 KiB)"`
	WebsocketInboundQueue        int      `id:"websocket-inbound-queue" default:"16" desc:"Complete inbound messages a session may hold while its previous message is still running (runs are strictly serialized per session). When the queue is full the session is closed with 1013 rather than growing memory. (16)"`
	WebsocketRunTimeout          string   `id:"websocket-run-timeout" default:"60s" desc:"Deadline for the processor run one inbound WebSocket message makes (<stack>/_websocket/0). A late result is discarded; the session stays open. (60s)"`
	WebsocketIdleTimeout         string   `id:"websocket-idle-timeout" default:"5m" desc:"Close a session (1000) after this long without an application message in either direction; ping/pong does not count. A stack may set a longer one per session at accept, up to --websocket-max-idle-timeout. (5m)"`
	WebsocketMaxIdleTimeout      string   `id:"websocket-max-idle-timeout" default:"1h" desc:"Ceiling for a per-session idle_timeout a stack asks for at accept. (1h)"`
	WebsocketPingInterval        string   `id:"websocket-ping-interval" default:"25s" desc:"Chassis-level liveness: a ping frame every interval, and the pong must arrive before the next; a silent peer is closed (1011). Keep it under any proxy's HTTP idle timeout on the path (fly-proxy: ~60s). (25s)"`
	WebsocketWriteTimeout        string   `id:"websocket-write-timeout" default:"10s" desc:"Deadline for one outbound write (a txco://websocket/send or reply). A peer that does not read within it has its session closed (1011) — messages are never silently dropped. (10s)"`
	WebsocketDrainTimeout        string   `id:"websocket-drain-timeout" default:"5s" desc:"On shutdown every session is closed with 1001 (going away); this bounds how long the chassis waits for those close handshakes. (5s)"`
	WebsocketRelay               string   `id:"websocket-relay" default:"" desc:"Cross-node delivery for txco://websocket/send, reply and close: empty (default) = a session is reachable only on the node holding its socket. Names a registered relay backend; needs a shared --kvstore (redis), which records the node owning each session. ()"`
	SurfaceAsks                  int      `id:"surface-asks" default:"60" desc:"Tickets one account may ask for (to share a screen, to watch one, to list who is sharing) in 5 minutes on this node; past it the ask is refused until the 5 minutes are over. Counted in memory, on each node by itself. -1 = any number. (60)"`
	SurfaceWatchConns            int      `id:"surface-watch-conns" default:"2" desc:"Connections one account may watch one shared screen from on this node. One more, and its oldest is ended as replaced: so one account can't take every place a share has. (2)"`
	SurfaceShares                int      `id:"surface-shares" default:"64" desc:"Screens one account may share at once through this node, with rooms and with itself together. One more is refused in-band by txco://surface/attach (txco_surface_too_many) until one of them ends. Counted in memory, on each node by itself. (64)"`
	SurfaceDayBytes              int      `id:"surface-day-bytes" default:"1073741824" desc:"Bytes one account may publish to shared screens in a day (UTC) on this node, over all its shares; past it the share is ended with 'allowance' and no other is started until the day is over. Counted in memory, on each node by itself. -1 = any number. (1073741824, 1 GiB)"`
	SurfaceMaxAge                string   `id:"surface-max-age" default:"8h" desc:"How long a grant to share or watch a screen lasts. Then it is ended as something to ask for again (the share as 'ended', a watcher's part as 'lost'), which a client answers by asking for a ticket: so a grant outlives the reason it was given by no more than this. A negative duration = for ever. (8h)"`
	SurfaceRate                  int      `id:"surface-rate" default:"262144" desc:"Bytes a second one shared screen's publisher may send, on average; one that sends more is ended with 'too fast'. A sealed share's publisher is told it, to keep inside it. (262144, 256 KiB)"`
	SurfaceInput                 bool     `id:"surface-input" default:"false" desc:"Let the publisher of a shared screen hand its keyboard to one watcher: what that watcher types is carried to the publisher, sealed between the two and unread here, and so are the publisher's notes back. Off (default), a session that sends any of it is told the message type is unknown, and a publisher is not told it may. (false)"`
	SurfaceSelf                  bool     `id:"surface-self" default:"false" desc:"Let an account share a screen with itself: its other connections, signed in as the same account, may watch it, and nobody else. The connections themselves decide which of them are given the screen's key (a client might keep a list of its owner's machines); here it is only that the account is the same, and that the tenant's rules allow it. Off (default), SURFACE SHARE @ and SURFACE WATCH @ are refused as unavailable. (false)"`
	SurfaceDrops                 string   `id:"surface-drops" default:"" desc:"Where files dropped into a shared screen are kept, between the watcher typing on it and its publisher (pasting an image, dropping a file: pause docs/0021): sealed by the watcher, unread here, for minutes. Empty (default) or \"off\" = nowhere, and a publisher isn't told it may. \"disk\" = this node's disk (--surface-drops-dir), put and fetched through its web head at /_txc/drop/ on --signed-url-base: for a server on its own, since a drop is only on the node that made its place. Otherwise names a registered drop store backend. Needs --surface-input. ()"`
	SurfaceDropsDir              string   `id:"surface-drops-dir" default:"./chassis/data/surface-drops" desc:"The directory --surface-drops=disk keeps drops in. What is there when the node starts is deleted."`
	SurfaceDropMax               int      `id:"surface-drop-max" default:"20971520" desc:"Bytes in one file dropped into a shared screen. (20971520, 20 MiB)"`
	SurfaceDropsDay              int      `id:"surface-drops-day" default:"100" desc:"Files one account's shared screens may be given in a day (UTC) on this node. Counted in memory, on each node by itself. -1 = any number. (100)"`
	SurfaceDropDayBytes          int      `id:"surface-drop-day-bytes" default:"524288000" desc:"Bytes of the files one account's shared screens may be given in a day (UTC) on this node, as --surface-drops-day counts them. -1 = any number. (524288000, 500 MiB)"`
	SurfaceRelay                 string   `id:"surface-relay" default:"" desc:"Cross-node delivery for shared screens (txco://surface/attach): empty (default) = a share can be watched only through the node holding its publisher's WebSocket. Names a registered relay backend; needs a shared --kvstore (redis), where the directory of shares lives. Opened only on a node with the websocket personality, whose sessions are a share's ends: on any other node the flag does nothing. ()"`
	IPPStore                     string   `id:"ipp-store" default:"sqlite" desc:"Backend for the ipp personality's JOB store (one row per print job: receiving → committed → delivered): {sqlite}. sqlite is the bundled SQLite file at --ipp-db-path; a downstream overlay can register a shared backend so a job committed on one node is handed to the bus by another. Documents are never stored here — they stream into the file CAS. (sqlite)"`
	IPPDBPath                    string   `id:"ipp-db-path" default:"./chassis/data/ipp.db" desc:"Path to the bundled ipp job store SQLite file (used by --ipp-store=sqlite; ignored by other backends). Its parent dir is created on demand. (./chassis/data/ipp.db)"`
	IPPFormats                   []string `id:"ipp-formats" default:"application/pdf" desc:"Document formats every printer advertises (document-format-supported) and accepts, first = the default. A job's declared format must be listed AND the first bytes of the document must look like it. application/postscript is never accepted whatever is listed. (application/pdf)"`
	IPPMaxJobBytes               int      `id:"ipp-max-job-bytes" default:"268435456" desc:"Size cap for one printed document. Bytes stream into the file CAS, so this bounds a job, not memory. Over it the job is refused with client-error-request-entity-too-large and nothing is stored. (268435456 = 256 MiB)"`
	IPPMaxInflight               int      `id:"ipp-max-inflight" default:"4" desc:"Max documents one tenant may be uploading at once; over it a new job gets server-error-busy (print clients retry). 0 = unlimited. (4)"`
	IPPInsecureAuth              bool     `id:"ipp-insecure-auth" default:"false" desc:"Accept Basic authentication on a plaintext request. Off (default), a request must arrive over TLS — the chassis's own --web-tls-addr, or a front proxy that sets X-Forwarded-Proto: https. Dev only. (false)"`
	IPPAnonymousAttributes       bool     `id:"ipp-anonymous-attributes" default:"false" desc:"Answer Get-Printer-Attributes without credentials. Off (default): NOTHING on an ipp host is answered without the password — a bare request is challenged (401) before its body is read, and the client authenticates and asks again. Turn on only if a print client cannot add the printer otherwise (some query a printer's capabilities while ADDING it, before they have a password to offer); the anonymous answer carries nothing tenant-specific (the fixed capability set + the printer label from the URL), but it does confirm that a printer exists at that hostname. Every other operation always authenticates. (false)"`
	IPPPollInterval              int      `id:"ipp-poll-interval" default:"1" desc:"Seconds between dispatcher passes that hand committed print jobs to the bus. A freshly committed job also nudges the dispatcher, so this is the retry cadence, not the delivery latency. (1)"`
	IPPDispatchTimeout           int      `id:"ipp-dispatch-timeout" default:"10" desc:"Seconds the dispatcher waits for the bus to ACCEPT one job's envelope before releasing it for a later pass. It never waits for the stack's run. (10)"`
	IPPLeaseStaleAfter           int      `id:"ipp-lease-stale-after" default:"600" desc:"Seconds a dispatcher's lease on a committed job may sit before another node may take it — crash recovery for a node that died mid-handoff. (600)"`
	IPPMaxAttempts               int      `id:"ipp-max-attempts" default:"20" desc:"Delivery attempts before a committed job the bus never accepted is marked failed. 0 = retry forever. (20)"`
	IPPReceiveTimeout            int      `id:"ipp-receive-timeout" default:"600" desc:"Seconds a job may sit in 'receiving' with no document (a Create-Job never followed by Send-Document, or an upload whose node died) before it is failed. Advertised as multiple-operation-time-out. (600)"`
	IPPRetention                 int      `id:"ipp-retention" default:"604800" desc:"Seconds to keep terminal (delivered/canceled/failed) job rows before the dispatcher purges them. The documents stay in the CAS. (604800 = 7d)"`
	IPPWireDebug                 bool     `id:"ipp-wire-debug" default:"false" desc:"Log every IPP request's operation and the NAMES of the attributes it carried and requested (never their values: job names and user names are private). For recording what a print client actually sends. (false)"`
	WebTLSSelfSigned             bool     `id:"web-tls-self-signed" default:"false" desc:"Serve --web-tls-addr with a self-signed certificate (minted once under --web-tls-self-signed-cert-dir; loopback + the dev-local hostname patterns + --web-tls-self-signed-hosts) instead of the ACME certificate manager. Dev only: a print client or browser must be told to trust it. (false)"`
	WebTLSSelfSignedCertDir      string   `id:"web-tls-self-signed-cert-dir" default:"./chassis/data" desc:"Directory holding web-selfsigned.crt/.key for --web-tls-self-signed; kept across restarts so the certificate is trusted once. (./chassis/data)"`
	WebTLSSelfSignedHosts        []string `id:"web-tls-self-signed-hosts" default:"" desc:"Extra DNS names for the --web-tls-self-signed certificate, beyond localhost, *.localhost and *.local.thanks.computer."`
	WebTLSAddr                   string   `id:"web-tls-addr" default:"" desc:"HTTPS listen address for the bundled TLS terminator (e.g. ':8443'). Empty (default) means the chassis serves plain HTTP on --web-addr and a front proxy terminates TLS. When set, the chassis terminates TLS itself, obtaining + renewing wildcard certificates for delegated zones via ACME DNS-01 against its own authoritative DNS head — requires the 'dns' personality and --acme-email. ()"`
	ACMEEmail                    string   `id:"acme-email" default:"" desc:"ACME account contact email for the bundled cert manager (recommended by CAs for expiry notices). Required when --web-tls-addr is set against a public CA. ()"`
	ACMECA                       string   `id:"acme-ca" default:"" desc:"ACME directory URL. Empty (default) uses Let's Encrypt production. Point at LE staging while testing, or a local Pebble/step-ca directory (e.g. https://localhost:14000/dir) for an offline smoke test. ()"`
	ACMECARootFile               string   `id:"acme-ca-root-file" default:"" desc:"Path to a PEM root-CA bundle to trust as the ACME CA's root, for a CA not in the system trust store (Pebble/step-ca). Empty (default) uses the system roots — correct for Let's Encrypt. ()"`
	ACMEDNSResolvers             []string `id:"acme-dns-resolvers" default:"" desc:"DNS resolvers the bundled cert manager uses for zone discovery + DNS-01 propagation checks. Empty (default) queries the zone's authoritative servers directly (correct in production). Point at this chassis's own DNS head (e.g. 127.0.0.1:5354) for an offline/localhost solve. ()"`
	CertStorageDSN               string   `id:"cert-storage-dsn" default:"" desc:"Storage backend for issued certificates + the ACME account. Empty (default) stores them on the local filesystem at --cert-storage-path (single-node). A recognised scheme (e.g. postgres://...) uses a shared backend so any node loads the same certs and issuance is serialised. ()"`
	CertStoragePath              string   `id:"cert-storage-path" default:"acme" desc:"Filesystem directory for the bundled cert/account store when --cert-storage-dsn is empty. (acme)"`
	WebAddr                      string   `id:"web-addr" default:":8080" desc:"The port to listen on for the web server (:8080)"`
	WebPass                      string   `id:"web-pass" default:"" desc:"Basic Auth password ()"`
	WebUser                      string   `id:"web-user" default:"" desc:"User for basic auth ()"`
	WebIdleTimeout               int      `id:"web-idle-timeout" default:"60" desc:"Idle timeout, seconds (60)"`
	WebReadTimeout               int      `id:"web-read-timeout" default:"15" desc:"Read timeout, seconds (15)"`
	WebWriteTimeout              int      `id:"web-write-timeout" default:"15" desc:"Write timeout, seconds (15)"`
	WebMaxBodyBytes              int      `id:"web-max-body-bytes" default:"31457280" desc:"Max web-inlet request-body size in bytes; a larger body is rejected with 413 before it is buffered into the envelope (bounds unauthenticated memory use, since the read happens ahead of admission/rate-limiting). 0 disables the cap (embedder opt-out). (31457280, 30 MiB)"`
	WebBodyInlineMax             int      `id:"web-body-inline-max" default:"0" desc:"Largest web-inlet request body, in bytes, that rides the envelope as base64 (_txc.web.req.body). A larger one is spooled to a local file and the envelope carries _txc.web.req.body_ref {size, sha256} instead; txco://drive/put and txco://blob/put read it with from_body=true. A stack that reads a larger body inline stops seeing it. 0 = every body inline. (0)"`
	LLMUpstreamURL               string   `id:"llm-upstream-url" default:"https://api.anthropic.com" desc:"Base URL the AI-gateway inlet (POST /v1/messages) forwards to after the tenant's _llm stack runs. Point at a local fake for dev/testing. A stack may override per request via _txc.llm.upstream.url; the chassis egress policy applies to both. (https://api.anthropic.com)"`
	LLMContextMaxTokens          int      `id:"llm-context-max-tokens" default:"2000" desc:"Hard cap on estimated tokens (bytes/4) of _txc.llm.context items the AI-gateway inlet injects as system blocks per request, guard block included; items beyond the budget are dropped and recorded in _txc.llm.context_result. Context injection is enabled only when BOTH this and --llm-context-max-items are positive; 0 disables injection entirely. (2000)"`
	LLMContextMaxItems           int      `id:"llm-context-max-items" default:"8" desc:"Hard cap on the number of _txc.llm.context items the AI-gateway inlet injects per request. Context injection is enabled only when BOTH this and --llm-context-max-tokens are positive; 0 disables injection entirely. (8)"`
	ContinuationLongPollMS       int      `id:"continuation-longpoll-ms" default:"12000" desc:"Max ms to hold a continuation status poll open server-side before returning 202 (adaptive long-poll). Auto-clamped to stay under web-write-timeout; 0 = legacy single-shot poll."`
	WebDebug                     string   `id:"web-debug" default:"" desc:"Debug flags: SHOW_PRIVATE_VARS, HIDE_PRIVATE_VARS"`
	WebMockHeader                bool     `id:"web-mock-header" default:"false" desc:"Honor the X-Txco-Mocks request header and map it into _txc.mocks (caller-driven mock interception). Dev convenience; leave off in production."`
	UsageEnabled                 bool     `id:"usage-enabled" default:"true" desc:"Emit one structured 'usage' log line per completed request (rid, tenant, sizes, timing, status) for downstream accounting. On by default; set --usage-enabled=false to disable."`
	UsageSink                    string   `id:"usage-sink" default:"zap" desc:"Usage sink backend: {zap}. zap folds each event into the structured 'usage' log line. usage-enabled=false disables usage entirely regardless of this. (zap)"`
	TelemetryEnabled             bool     `id:"telemetry-enabled" default:"true" desc:"Tenant telemetry: process _txc.telemetry.metrics intents at request end and export them. A tenant is only live once it sets its TELEMETRY_ENDPOINT secret; without it intents are dropped. (true)"`
	TelemetryExporter            string   `id:"telemetry-exporter" default:"otlp" desc:"Telemetry exporter backend: {otlp, log}. otlp ships OTLP/HTTP to the tenant-configured endpoint; log writes each metric as a chassis log line (dev). (otlp)"`
	BackgroundServices           string   `id:"background-services" default:"" desc:"Comma-list of long-running background services to run (chassis-owned loops, started/stopped with the controllers). Empty by default. ()"`
}

// HasPersonality reports whether the given head/personality is enabled. It
// splits Personalities on commas and matches the whole token — unlike a bare
// strings.Contains, so "admin" does not match "notadmin" or a future
// "admin-readonly". Prefer this over strings.Contains(Personalities, …) for new
// checks. (Many existing call sites still use strings.Contains; those match only
// because none of the current personality names is a substring of another.)
func (c Config) HasPersonality(name string) bool {
	for _, p := range strings.Split(c.Personalities, ",") {
		if strings.TrimSpace(p) == name {
			return true
		}
	}
	return false
}

func Load() (Config, error) {
	config := Config{}

	if err := loadFromFlagsAndEnv(&config); err != nil {
		return config, err
	}

	// setup runtime with our serverid (unique per process lifetime)
	if config.ServerId == "" {
		config.ServerId = hxid.New().String()
	}

	// get our FQDN
	if config.Fqdn == "" {
		fqdn, err := fqdn.Get()
		if err != nil {
			log.Fatalf("Error getting Fqdn %v", err)
		}
		config.Fqdn = fqdn
	}

	// expand relative paths to absolute for KeyValue Config
	dir, err := os.Getwd()
	if err != nil {
		log.Fatalf("Unable to deterimine project root for kv store")
	}
	for i, kvaddr := range config.KVStoreAddrs {
		if strings.HasPrefix(kvaddr, ".") {
			// convert to absolute path

			config.KVStoreAddrs[i] = path.Join(dir, kvaddr)
			// The addr is the boltdb DB FILE path (valkeyrie opens it as a
			// file) — create its PARENT, not the addr itself: MkdirAll on the
			// addr left a directory where bolt expects a file, so every
			// txco://kv/* op on a fresh default-flag chassis failed with
			// "is a directory".
			err = os.MkdirAll(filepath.Dir(config.KVStoreAddrs[i]), os.ModePerm)
			if err != nil {
				log.Fatalf("unable to make directory %s %q", filepath.Dir(config.KVStoreAddrs[i]), err)
			}
		}
	}

	// artifact store (snapshot/event artifacts) — same idiom as repo store
	if config.ArtifactStore == "file" {
		if len(config.ArtifactStoreFileDir) > 0 {
			if strings.HasPrefix(config.ArtifactStoreFileDir, ".") {
				p, _ := os.Getwd()
				config.ArtifactStoreFileDir = filepath.Join(p, config.ArtifactStoreFileDir)
			}
			if err = os.MkdirAll(config.ArtifactStoreFileDir, os.ModePerm); err != nil {
				log.Fatalf("unable to make directory %s", config.ArtifactStoreFileDir)
			}
		}
	}

	// filecas store (tenant FILES/ content-addressed) — same idiom as artifact store
	if config.FileCASStore == "file" {
		if len(config.FileCASStoreFileDir) > 0 {
			if strings.HasPrefix(config.FileCASStoreFileDir, ".") {
				p, _ := os.Getwd()
				config.FileCASStoreFileDir = filepath.Join(p, config.FileCASStoreFileDir)
			}
			if err = os.MkdirAll(config.FileCASStoreFileDir, os.ModePerm); err != nil {
				log.Fatalf("unable to make directory %s", config.FileCASStoreFileDir)
			}
		}
	}

	// feed source — same idiom as artifact store
	if config.FeedSource == "file" {
		if len(config.FeedSourceFileDir) > 0 {
			if strings.HasPrefix(config.FeedSourceFileDir, ".") {
				p, _ := os.Getwd()
				config.FeedSourceFileDir = filepath.Join(p, config.FeedSourceFileDir)
			}
			if err = os.MkdirAll(config.FeedSourceFileDir, os.ModePerm); err != nil {
				log.Fatalf("unable to make directory %s", config.FeedSourceFileDir)
			}
		}
	}

	if len(config.OpMetricsRegex) > 0 {
		regexp.MustCompile(config.OpMetricsRegex)
	}

	if len(config.AdminStaticRoot) > 0 {
		if strings.HasPrefix(config.AdminStaticRoot, ".") {
			// convert to absolute path
			p, _ := os.Getwd()
			config.AdminStaticRoot = filepath.Join(p, config.AdminStaticRoot)
		}
		err = os.MkdirAll(config.AdminStaticRoot, os.ModePerm)
		if err != nil {
			log.Fatalf("unable to make directory %s", config.AdminStaticRoot)
		}
	}

	if len(config.LogOpsDir) > 0 {
		if strings.HasPrefix(config.LogOpsDir, ".") {
			// convert to absolute path
			p, _ := os.Getwd()
			config.LogOpsDir = filepath.Join(p, config.LogOpsDir)
		}
		err = os.MkdirAll(config.LogOpsDir, os.ModePerm)
		if err != nil {
			log.Fatalf("unable to make directory %s", config.LogOpsDir)
		}
	}

	if len(config.DbSchemaDir) > 0 {
		// convert relative db schema to absolute
		if strings.HasPrefix(config.DbSchemaDir, ".") {
			p, _ := os.Getwd()
			config.DbSchemaDir = filepath.Join(p, config.DbSchemaDir)
		}
	}

	// convert relative db root to absolute
	if strings.HasPrefix(config.DbRoot, ".") {
		p, _ := os.Getwd()
		config.DbRoot = filepath.Join(p, config.DbRoot)
	}

	// Expand $db-root-dir, leading ./, and $env in both DSNs the same way.
	// Both DSNs (runtime + auth) flow through the same normaliser so the
	// only thing that differs is the filename portion.
	config.DbRuntimeDsn = expandDbDsn(config.DbRuntimeDsn, config.DbRoot, config.Environment)
	config.DbAuthDsn = expandDbDsn(config.DbAuthDsn, config.DbRoot, config.Environment)

	// Ensure DbRoot exists if either DSN is file-backed.
	if strings.HasPrefix(config.DbRuntimeDsn, "file:") || strings.HasPrefix(config.DbAuthDsn, "file:") {
		if err := os.MkdirAll(config.DbRoot, os.ModePerm); err != nil {
			log.Fatalf("unable to make directory %s", config.DbRoot)
		}
	}
	if strings.Contains(config.K8sNamespace, "$env") {
		config.K8sNamespace = strings.ReplaceAll(config.K8sNamespace, "$env", config.Environment)
	}

	// check that we can parse OpTimeout
	t := fmt.Sprintf("%v", config.OpTimeout)
	opTimeoutDur, err := time.ParseDuration(t)
	if err != nil {
		log.Fatalf("unable to parse op timeout %s", config.OpTimeout)
	}

	// check that we can parse OpTimeoutMax and that the default fits under it
	t = fmt.Sprintf("%v", config.OpTimeoutMax)
	opTimeoutMaxDur, err := time.ParseDuration(t)
	if err != nil {
		log.Fatalf("unable to parse op timeout max %s", config.OpTimeoutMax)
	}
	if opTimeoutDur > opTimeoutMaxDur {
		log.Fatalf("op-timeout (%s) must be <= op-timeout-max (%s)", config.OpTimeout, config.OpTimeoutMax)
	}

	// loop-timeout must parse and fit under op-timeout-max: a LOOP rule
	// with no WITH timeout inherits it, and the dispatch ceiling would
	// otherwise reject every such rule.
	loopTimeoutDur, err := time.ParseDuration(fmt.Sprintf("%v", config.LoopTimeout))
	if err != nil {
		log.Fatalf("unable to parse loop-timeout %s", config.LoopTimeout)
	}
	if loopTimeoutDur > opTimeoutMaxDur {
		log.Fatalf("loop-timeout (%s) must be <= op-timeout-max (%s)", config.LoopTimeout, config.OpTimeoutMax)
	}

	// workspace-default-timeout: same contract as loop-timeout — a
	// workspace:// rule with no WITH timeout inherits it, so it must fit
	// under the dispatch ceiling or every such rule would be rejected.
	wsTimeoutDur, err := time.ParseDuration(fmt.Sprintf("%v", config.WorkspaceDefaultTimeout))
	if err != nil {
		log.Fatalf("unable to parse workspace-default-timeout %s", config.WorkspaceDefaultTimeout)
	}
	if wsTimeoutDur > opTimeoutMaxDur {
		log.Fatalf("workspace-default-timeout (%s) must be <= op-timeout-max (%s)", config.WorkspaceDefaultTimeout, config.OpTimeoutMax)
	}
	if _, err = time.ParseDuration(fmt.Sprintf("%v", config.WorkspaceReap)); err != nil {
		log.Fatalf("unable to parse workspace-reap %s", config.WorkspaceReap)
	}

	// call-default-timeout and call-stop-grace must parse. The default
	// timeout need not fit under op-timeout-max: a call over the ceiling is
	// clamped to it at dispatch, never dropped.
	if _, err = time.ParseDuration(fmt.Sprintf("%v", config.CallDefaultTimeout)); err != nil {
		log.Fatalf("unable to parse call-default-timeout %s", config.CallDefaultTimeout)
	}
	if _, err = time.ParseDuration(fmt.Sprintf("%v", config.CallStopGrace)); err != nil {
		log.Fatalf("unable to parse call-stop-grace %s", config.CallStopGrace)
	}
	if config.CallDepthMax < 0 {
		log.Fatalf("call-depth-max (%d) must be 0 (the chassis limit) or a positive depth", config.CallDepthMax)
	}
	if d, err := time.ParseDuration(fmt.Sprintf("%v", config.WorkspaceAttachMaxDuration)); err != nil || d <= 0 {
		log.Fatalf("unable to parse workspace-attach-max-duration %s (want a positive duration)", config.WorkspaceAttachMaxDuration)
	}
	if d, err := time.ParseDuration(fmt.Sprintf("%v", config.WorkspaceConnectMaxDuration)); err != nil || d <= 0 {
		log.Fatalf("unable to parse workspace-connect-max-duration %s (want a positive duration)", config.WorkspaceConnectMaxDuration)
	}
	// Run grants: each default must fit under its ceiling, and the ceilings
	// under the store's own (authn.MaxRunTTL, authn.MaxRunBudget), or every
	// mint that leaned on a default would be refused.
	if config.RunGrantTTLDefault < 1 || config.RunGrantTTLMax < config.RunGrantTTLDefault || config.RunGrantTTLMax > 86400 {
		log.Fatalf("run-grant-ttl-default (%d) and run-grant-ttl-max (%d) are seconds: want 1 <= default <= max <= 86400",
			config.RunGrantTTLDefault, config.RunGrantTTLMax)
	}
	if config.RunGrantBudgetDefault < 1 || config.RunGrantBudgetMax < config.RunGrantBudgetDefault || config.RunGrantBudgetMax > 1000000 {
		log.Fatalf("run-grant-budget-default (%d) and run-grant-budget-max (%d) are requests: want 1 <= default <= max <= 1000000",
			config.RunGrantBudgetDefault, config.RunGrantBudgetMax)
	}
	if d, err := time.ParseDuration(fmt.Sprintf("%v", config.GrantDecideTimeout)); err != nil || d <= 0 {
		log.Fatalf("unable to parse grant-decide-timeout %s (want a positive duration)", config.GrantDecideTimeout)
	}
	if d, err := time.ParseDuration(fmt.Sprintf("%v", config.GrantRefusalWindow)); err != nil || d < 0 {
		log.Fatalf("unable to parse grant-refusal-window %s (want a duration, or 0)", config.GrantRefusalWindow)
	}
	// Syntax only; the workspace package builds the table and refuses a
	// redefined built-in or a duplicate at boot (server wiring).
	for _, e := range config.WorkspaceServices {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		name, port, ok := strings.Cut(e, "=")
		if p, perr := strconv.Atoi(strings.TrimSpace(port)); !ok || strings.TrimSpace(name) == "" || perr != nil || p < 1 || p > 65535 {
			log.Fatalf("workspace-services entry %q: want name=port with port 1-65535", e)
		}
	}

	// async-runtime-default and async-ack-timeout must parse. They are
	// deliberately NOT bounded by op-timeout-max — async ops are the
	// long-running path (see internal docs/todo-deferred-join.md).
	if _, err = time.ParseDuration(fmt.Sprintf("%v", config.AsyncRuntimeDefault)); err != nil {
		log.Fatalf("unable to parse async-runtime-default %s", config.AsyncRuntimeDefault)
	}
	if _, err = time.ParseDuration(fmt.Sprintf("%v", config.AsyncAckTimeout)); err != nil {
		log.Fatalf("unable to parse async-ack-timeout %s", config.AsyncAckTimeout)
	}
	if _, err = time.ParseDuration(fmt.Sprintf("%v", config.DeferredJoinSlack)); err != nil {
		log.Fatalf("unable to parse deferred-join-slack %s", config.DeferredJoinSlack)
	}

	// continue-after-default and continuable-timeout-default. The default
	// must satisfy `continue_after > 0` and `continue_after < timeout` so a
	// promotion can fire before the op itself errors out; flag misconfigs
	// early at boot rather than at first dispatch.
	contAfter, err := time.ParseDuration(fmt.Sprintf("%v", config.ContinueAfterDefault))
	if err != nil {
		log.Fatalf("unable to parse continue-after-default %s", config.ContinueAfterDefault)
	}
	if contAfter <= 0 {
		log.Fatalf("continue-after-default must be > 0, got %s", config.ContinueAfterDefault)
	}
	contTimeout, err := time.ParseDuration(fmt.Sprintf("%v", config.ContinuableTimeoutDefault))
	if err != nil {
		log.Fatalf("unable to parse continuable-timeout-default %s", config.ContinuableTimeoutDefault)
	}
	if contTimeout <= contAfter {
		log.Fatalf("continuable-timeout-default (%s) must be > continue-after-default (%s) — promotion would never fire",
			config.ContinuableTimeoutDefault, config.ContinueAfterDefault)
	}

	t = fmt.Sprintf("%v", config.DialTimeout)
	_, err = time.ParseDuration(t)
	if err != nil {
		log.Fatalf("unable to parse dial timeout %s", config.DialTimeout)
	}

	t = fmt.Sprintf("%v", config.TCPConnectRespTimeout)
	_, err = time.ParseDuration(t)
	if err != nil {
		log.Fatalf("unable to parse tcp connect resp timeout %s", config.TCPConnectRespTimeout)
	}

	// Validate the ingress-miss-action enum at boot. Silent typos
	// here would be dangerous: an operator setting --ingress-miss-
	// action=rejct (typo) would silently get fallthrough behavior
	// instead of the intended security-tightening reject mode.
	switch config.IngressMissAction {
	case "fallthrough", "reject":
		// ok
	default:
		log.Fatalf("invalid --ingress-miss-action %q: must be one of {fallthrough, reject}", config.IngressMissAction)
	}

	t = fmt.Sprintf("%v", config.TCPRespTimeout)
	_, err = time.ParseDuration(t)
	if err != nil {
		log.Fatalf("unable to parse tcp resp timeout %s", config.TCPRespTimeout)
	}

	t = fmt.Sprintf("%v", config.TCPMaxIdleTimeout)
	_, err = time.ParseDuration(t)
	if err != nil {
		log.Fatalf("unable to parse max idle timeout %s", config.TCPMaxIdleTimeout)
	}

	if _, err = time.ParseDuration(config.OutletPoolIdle); err != nil {
		log.Fatalf("unable to parse --outlet-pool-idle %q", config.OutletPoolIdle)
	}
	if _, err = time.ParseDuration(config.OutletIdleClose); err != nil {
		log.Fatalf("unable to parse --outlet-idle-close %q", config.OutletIdleClose)
	}
	if d, err := time.ParseDuration(config.HTMLExtractTimeout); err != nil || d <= 0 {
		log.Fatalf("unable to parse --html-extract-timeout %q (want a positive duration)", config.HTMLExtractTimeout)
	} else if d > opTimeoutMaxDur {
		log.Fatalf("html-extract-timeout (%s) must be <= op-timeout-max (%s)", config.HTMLExtractTimeout, config.OpTimeoutMax)
	}
	if config.HTMLExtractMaxBytes <= 0 || config.HTMLExtractConcurrency <= 0 || config.HTMLExtractParseConcurrency <= 0 ||
		config.HTMLExtractTenantConcurrency <= 0 || config.HTMLExtractRatePerMin < 0 {
		log.Fatalf("--html-extract-max-bytes, -concurrency, -parse-concurrency and -tenant-concurrency must be positive, and -rate-per-min not negative")
	}
	if d, err := time.ParseDuration(config.StaticReadTimeout); err != nil || d <= 0 {
		log.Fatalf("unable to parse --static-read-timeout %q (want a positive duration)", config.StaticReadTimeout)
	} else if d > opTimeoutMaxDur {
		log.Fatalf("static-read-timeout (%s) must be <= op-timeout-max (%s)", config.StaticReadTimeout, config.OpTimeoutMax)
	}
	if d, err := time.ParseDuration(config.WebSearchTimeout); err != nil || d <= 0 {
		log.Fatalf("unable to parse --web-search-timeout %q (want a positive duration)", config.WebSearchTimeout)
	} else if d > opTimeoutMaxDur {
		log.Fatalf("web-search-timeout (%s) must be <= op-timeout-max (%s)", config.WebSearchTimeout, config.OpTimeoutMax)
	}
	if config.WebSearchConcurrency <= 0 || config.WebSearchTenantConcurrency <= 0 || config.WebSearchRatePerMin < 0 {
		log.Fatalf("--web-search-concurrency and -tenant-concurrency must be positive, and -rate-per-min not negative")
	}
	if d, err := time.ParseDuration(config.APNsTimeout); err != nil || d <= 0 {
		log.Fatalf("unable to parse --apns-timeout %q (want a positive duration)", config.APNsTimeout)
	} else if d > opTimeoutMaxDur {
		log.Fatalf("apns-timeout (%s) must be <= op-timeout-max (%s)", config.APNsTimeout, config.OpTimeoutMax)
	}
	if config.APNsConcurrency <= 0 || config.APNsTenantConcurrency <= 0 || config.APNsRatePerMin < 0 {
		log.Fatalf("--apns-concurrency and -tenant-concurrency must be positive, and -rate-per-min not negative")
	}
	if d, err := time.ParseDuration(config.JWTSignMaxTTL); err != nil || d <= 0 {
		log.Fatalf("unable to parse --jwt-sign-max-ttl %q (want a positive duration)", config.JWTSignMaxTTL)
	}
	if d, err := time.ParseDuration(config.WebFeedTimeout); err != nil || d <= 0 {
		log.Fatalf("unable to parse --web-feed-timeout %q (want a positive duration)", config.WebFeedTimeout)
	} else if d > opTimeoutMaxDur {
		log.Fatalf("web-feed-timeout (%s) must be <= op-timeout-max (%s)", config.WebFeedTimeout, config.OpTimeoutMax)
	}
	if config.WebFeedMaxBytes <= 0 || config.WebFeedConcurrency <= 0 || config.WebFeedTenantConcurrency <= 0 || config.WebFeedRatePerMin < 0 {
		log.Fatalf("--web-feed-max-bytes, -concurrency and -tenant-concurrency must be positive, and -rate-per-min not negative")
	}
	switch config.OutletEgress {
	case "direct", "relay":
	default:
		log.Fatalf("invalid --outlet-egress %q: must be direct or relay", config.OutletEgress)
	}
	switch config.OutletPGExecMode {
	case "", "describe-exec", "cache-describe":
	default:
		log.Fatalf("invalid --outlet-pg-exec-mode %q: must be describe-exec or cache-describe", config.OutletPGExecMode)
	}

	// registry fixed
	if len(config.RegistryFixed) != 0 {
		for _, serviceDef := range config.RegistryFixed {
			s := strings.Split(serviceDef, ":")
			if len(s) != 3 {
				// so sorry we were looking for key:address:port
				log.Fatalf("RegistryFixed did not find key:address:port, got %s\n", config.RegistryFixed)
			}
		}
	}

	// docker tmp
	if len(config.DockerTmp) > 0 {
		if strings.HasPrefix(config.DockerTmp, ".") {
			// convert to absolute path
			p, _ := os.Getwd()
			config.DockerTmp = filepath.Join(p, config.DockerTmp)
		}
		err = os.MkdirAll(config.DockerTmp, os.ModePerm)
		if err != nil {
			log.Fatalf("unable to make directory %s", config.DockerTmp)
		}
	}

	// debug flags
	if len(config.WebDebug) != 0 {
		// if we have debug flags, set dev defaults, obeying anything set
		if strings.HasPrefix(config.Environment, "dev") && !strings.Contains(config.WebDebug, "HIDE_PRIVATE_VARS") {
			config.WebDebug = config.WebDebug + " SHOW_PRIVATE_VARS " // may duplicate but that's ok
		}
	} else if strings.HasPrefix(config.Environment, "dev") {
		// otherwise for dev, default to show
		config.WebDebug = "SHOW_PRIVATE_VARS"
	}

	// kubernetes config
	if len(config.KubeConfig) > 0 {
		if strings.HasPrefix(config.KubeConfig, ".") {
			// convert to absolute path
			p, _ := os.Getwd()
			config.KubeConfig = filepath.Join(p, config.KubeConfig)
		}
		if strings.HasPrefix(config.KubeConfig, "$USER/.kube/config") {
			home := homeDir()
			config.KubeConfig = filepath.Join(home, ".kube", "config")
		}
	}

	return config, nil
}

func homeDir() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	return os.Getenv("USERPROFILE") // windows
}

// expandDbDsn applies the three substitutions shared by every DSN field:
//   - "file:$db-root-dir/..." becomes "file:<absolute db root>/..."
//   - "file:./..." becomes "file:<cwd>/..."
//   - "$env" becomes the configured environment name
func expandDbDsn(dsn, dbRoot, env string) string {
	const prefix = "file:$db-root-dir"
	if strings.HasPrefix(dsn, prefix) {
		dsn = "file:" + dbRoot + dsn[len(prefix):]
	}
	if strings.HasPrefix(dsn, "file:./") {
		p, _ := os.Getwd()
		dsn = "file:" + p + "/" + dsn[len("file:./"):]
	}
	if strings.Contains(dsn, "$env") {
		dsn = strings.ReplaceAll(dsn, "$env", env)
	}
	return dsn
}

// RedactDSN masks the password in a URL-shaped DSN so it can be logged.
// A shared-Postgres auth DSN (postgres://user:secret@host/db) carries a
// credential; file: SQLite DSNs have none and pass through unchanged.
// On any parse failure it returns a safe constant rather than risk
// leaking the raw string.
func RedactDSN(dsn string) string {
	if !strings.Contains(dsn, "://") {
		return dsn // file:… and other non-URL DSNs carry no secret
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return "[redacted-dsn]"
	}
	if u.User != nil {
		if _, hasPass := u.User.Password(); hasPass {
			u.User = url.UserPassword(u.User.Username(), "***")
		}
	}
	return u.String()
}

// loadFromFlagsAndEnv populates c from CLI flags and TXCO_* environment
// variables, driven by the `id`, `default`, and `desc` struct tags on Config.
// Replaces github.com/stevenroose/gonfig with the de-facto standard
// pflag + viper pair.
//
// Precedence (highest first): flag > env (TXCO_<UPPER_SNAKE>) > default.
func loadFromFlagsAndEnv(c *Config) error {
	fs := pflag.NewFlagSet("chassis", pflag.ExitOnError)
	v := viper.New()
	v.SetEnvPrefix("TXCO")
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	v.AutomaticEnv()

	t := reflect.TypeOf(*c)
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		id := f.Tag.Get("id")
		if id == "" {
			continue
		}
		def := f.Tag.Get("default")
		desc := f.Tag.Get("desc")

		switch f.Type.Kind() {
		case reflect.String:
			fs.String(id, def, desc)
		case reflect.Int:
			n, _ := strconv.Atoi(def)
			fs.Int(id, n, desc)
		case reflect.Bool:
			fs.Bool(id, def == "true", desc)
		case reflect.Slice:
			if f.Type.Elem().Kind() != reflect.String {
				return fmt.Errorf("config: unsupported slice element kind %v for %s", f.Type.Elem().Kind(), id)
			}
			var defs []string
			if def != "" {
				defs = strings.Split(def, ",")
			}
			fs.StringSlice(id, defs, desc)
		default:
			return fmt.Errorf("config: unsupported field kind %v for %s", f.Type.Kind(), id)
		}

		if err := v.BindPFlag(id, fs.Lookup(id)); err != nil {
			return fmt.Errorf("config: bind %s: %w", id, err)
		}
	}

	if err := fs.Parse(os.Args[1:]); err != nil {
		return err
	}

	val := reflect.ValueOf(c).Elem()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		id := f.Tag.Get("id")
		if id == "" {
			continue
		}
		switch f.Type.Kind() {
		case reflect.String:
			val.Field(i).SetString(v.GetString(id))
		case reflect.Int:
			val.Field(i).SetInt(int64(v.GetInt(id)))
		case reflect.Bool:
			val.Field(i).SetBool(v.GetBool(id))
		case reflect.Slice:
			val.Field(i).Set(reflect.ValueOf(splitListEntries(v.GetStringSlice(id))))
		}
	}

	return nil
}

// splitListEntries normalizes a list-valued setting so the documented
// comma form works no matter where the value came from. A CLI flag
// (pflag StringSlice) already splits "a,b" into two entries, but an env
// value reaches viper as one string and is split on WHITESPACE only
// (cast.ToStringSlice → strings.Fields), so TXCO_X="a,b" arrived as the
// single entry "a,b" — an unparseable CIDR, an unbindable address. Every
// slice field holds addresses, CIDRs, hostnames or origins, none of which
// contain a comma, so re-splitting each entry on commas (and dropping
// blanks) is safe for all of them. Whitespace-separated env values keep
// working as before.
func splitListEntries(in []string) []string {
	var out []string
	for _, e := range in {
		for _, p := range strings.Split(e, ",") {
			if t := strings.TrimSpace(p); t != "" {
				out = append(out, t)
			}
		}
	}
	return out
}
