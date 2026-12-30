package web

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/admission"
	"github.com/loremlabs/thanks-computer/chassis/blob"
	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/connection"
	chdrive "github.com/loremlabs/thanks-computer/chassis/drive"
	"github.com/loremlabs/thanks-computer/chassis/edgeproxy"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/hxid"
	"github.com/loremlabs/thanks-computer/chassis/jsonx"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	websocketp "github.com/loremlabs/thanks-computer/chassis/server/personality/websocket"
	"github.com/loremlabs/thanks-computer/chassis/signedurl"
	"github.com/loremlabs/thanks-computer/chassis/surface"
	"github.com/loremlabs/thanks-computer/chassis/trace"
	"github.com/loremlabs/thanks-computer/chassis/uploads"
	"github.com/loremlabs/thanks-computer/chassis/webbody"
)

type WebController struct {
	ctx      context.Context
	pu       *processor.Unit
	sink     trace.Sink
	shutdown chan bool
	wg       sync.WaitGroup
	server   *http.Server

	// clients resolves a request's client address behind the operator's
	// HTTP proxies (--web-trusted-proxies) for the access log. The heads
	// mounted on this listener (calendar, contacts, webdav, ipp, websocket)
	// each build the same resolver from the same flag; this controller is
	// the one that reports a bad entry, once, at Start.
	clients    *edgeproxy.Clients
	badProxies []string

	// tlsConfig, when set (via SetTLSConfig), enables a second HTTPS
	// listener on --web-tls-addr that terminates TLS with the bundled cert
	// manager's certificates. Nil ⇒ HTTP-only (a front proxy terminates).
	tlsConfig *tls.Config
	tlsServer *http.Server

	// llmHandler / llmCountHandler, when set (via SetLLMGateway), serve
	// POST /v1/messages and /v1/messages/count_tokens — the AI-gateway
	// inlet. Nil ⇒ the paths fall through to the catch-all like any
	// other request.
	llmHandler      http.HandlerFunc
	llmCountHandler http.HandlerFunc

	// capHandler, when set (via SetCapGateway), serves POST /v1/cap/{name}
	// — the capability inlet, where a run this chassis dispatched to a node
	// calls back with its run grant. Nil ⇒ the path falls through to the
	// catch-all like any other request.
	capHandler http.HandlerFunc
	// sandboxHandler, when set (via SetSandboxGateway), serves POST
	// /v1/sandbox/{name}: a program on another machine opening a sandbox
	// with its run grant (chassis/server/grantgw HandleSandbox).
	sandboxHandler http.HandlerFunc

	// signedHandler, when set (via SetSignedHandler), serves GET/HEAD
	// /_txc/signed/<token>: the by-reference read of one drive document
	// (txco://drive/sign). Nil ⇒ the path falls through to the catch-all.
	signedHandler http.HandlerFunc

	// dropHandler, when set (via SetDropHandler), takes PUT and serves
	// GET/HEAD at /_txc/drop/<token>: files dropped into a shared screen,
	// kept on this node's disk (chassis/surface DiskDrops). Nil ⇒ the path
	// falls through to the catch-all.
	dropHandler http.Handler
	// uploadHandler, when set (via SetUploadHandler), takes PUT and serves
	// the uploads of --irc-uploads=disk at /_txc/upload/<token>.
	uploadHandler http.Handler

	// openBlob, when set (via SetBlobOpener), opens what txco://blob/send
	// answers with (send.go). Nil ⇒ such an answer is a 503.
	openBlob BlobOpener
	// openFile, when set (via SetDriveOpener), opens what txco://drive/send
	// answers with. Nil ⇒ such an answer is a 503.
	openFile DriveOpener

	// davMounts, when set (via MountDAV / SetCalendar), serve a DAV
	// personality — the calendar's CalDAV + ICS feeds, the contacts' CardDAV
	// — under its prefix (and its /.well-known/ path) on every hostname.
	// Empty ⇒ the paths fall through to the catch-all like any other
	// request.
	davMounts []davMount
	// hostMounts are the hostname classes a personality claims outright
	// (MountHost): matched before every path-based route.
	hostMounts []hostMount

	// ws, when set (via SetWebSocket) and enabled, makes the catch-all
	// handler stamp `_txc.websocket.upgrade` + a minted session id on every
	// WebSocket upgrade request and, after the run, hand the socket over
	// when the stack recorded an accept. Nil ⇒ upgrade requests are plain
	// HTTP requests.
	ws *websocketp.Controller

	// bound receives the plain listener's actual address once bound (tests
	// bind "127.0.0.1:0"); buffered so Start never blocks on it.
	bound chan string
}

// SetWebSocket wires the websocket personality's controller into the web
// head. Call before Start. Inert unless the controller is enabled.
func (web *WebController) SetWebSocket(c *websocketp.Controller) { web.ws = c }

// SetTLSConfig wires the bundled cert manager's TLS config into the web
// head, enabling the HTTPS listener. Call before Start. No-op effect unless
// --web-tls-addr is also set.
func (web *WebController) SetTLSConfig(c *tls.Config) { web.tlsConfig = c }

// SetLLMGateway wires the AI-gateway inlet's handlers onto POST
// /v1/messages (stack-processed) and /v1/messages/count_tokens
// (stackless transparent forward). Call before Start.
func (web *WebController) SetLLMGateway(messages, countTokens http.HandlerFunc) {
	web.llmHandler = messages
	web.llmCountHandler = countTokens
}

// SetCapGateway wires the capability inlet's handler onto POST
// /v1/cap/{name}. Call before Start.
func (web *WebController) SetCapGateway(h http.HandlerFunc) { web.capHandler = h }

// SetSandboxGateway mounts the network form of `txco sandbox`.
func (web *WebController) SetSandboxGateway(h http.HandlerFunc) { web.sandboxHandler = h }

// SetSignedHandler wires the signed-URL endpoint onto GET/HEAD
// /_txc/signed/<token>. Call before Start. The token is the whole
// authorization, so the route bypasses the operator BasicAuth wrapper and
// the opstack bus like the continuation callback does; the access log
// redacts the token (redactURI).
func (web *WebController) SetSignedHandler(h http.HandlerFunc) { web.signedHandler = h }

// SetDropHandler mounts h at /_txc/drop/ (surface.DropPath): the token in
// the path is the authorization, so like the signed route it bypasses the
// operator BasicAuth wrapper and the opstack bus, its body is never
// buffered here, and the access log redacts the token. Call before Start.
func (web *WebController) SetDropHandler(h http.Handler) { web.dropHandler = h }

// SetUploadHandler mounts h at /_txc/upload/ (uploads.Path), as
// SetDropHandler mounts its own: the token in the path is the
// authorization, and the access log redacts it. Call before Start.
func (web *WebController) SetUploadHandler(h http.Handler) { web.uploadHandler = h }

// hostMount is one personality's claim on a whole CLASS of hostnames — the
// inverse of a davMount, which claims a path on every hostname.
type hostMount struct {
	match   func(host string) bool
	handler http.Handler
}

// MountHost sends EVERY request whose Host satisfies match to h, whatever
// the path, and none whose Host does not. It exists for a protocol that has
// a hostname of its own rather than a path on everyone's: the ipp head
// answers on `ipp.<zone>` and nowhere else, so a tenant's own `/p/…` routes
// on its ordinary hostnames are untouched. Call before Start.
//
// match runs on every web request, so it must be a pure, allocation-light
// predicate over the Host header — no lookups. Like a DAV mount the handler
// bypasses the operator BasicAuth wrapper (it authenticates itself) and the
// envelope path entirely: the request body is never buffered by the web
// head, which is the point for a protocol whose body is a document.
func (web *WebController) MountHost(match func(host string) bool, h http.Handler) {
	if match == nil || h == nil {
		return
	}
	web.hostMounts = append(web.hostMounts, hostMount{match: match, handler: h})
}

// davMount is one DAV personality's reservation on every hostname.
type davMount struct {
	wellKnown string // "/.well-known/caldav" | "/.well-known/carddav"
	prefix    string // no trailing slash, e.g. "/dav"
	handler   http.Handler
}

// MountDAV mounts a DAV personality's handler on prefix (no trailing
// slash) and on its well-known path. Call before Start. The handler
// answers from its own store and never runs a stack for a read; it
// bypasses the operator BasicAuth wrapper (it has its own account-table
// Basic auth) exactly as the AI gateway does. Two mounts must not share a
// prefix (app.go refuses to start when they do).
func (web *WebController) MountDAV(wellKnown, prefix string, h http.Handler) {
	prefix = strings.TrimSuffix(prefix, "/")
	if h == nil || prefix == "" {
		return
	}
	web.davMounts = append(web.davMounts, davMount{wellKnown: wellKnown, prefix: prefix, handler: h})
}

// SetCalendar mounts the calendar personality's handler on prefix and on
// /.well-known/caldav (MountDAV with the CalDAV well-known path).
func (web *WebController) SetCalendar(h http.Handler, prefix string) {
	web.MountDAV("/.well-known/caldav", prefix, h)
}

// splitMocksHeader splits an X-Txco-Mocks header value into a clean
// pattern list: comma-separated, whitespace-trimmed, empties dropped.
// Returns nil for an empty / whitespace-only header so callers can
// skip the sjson.Set when there's nothing to store.
// isNoBodyStatus reports whether the response status forbids a body
// per RFC 7230 §3.3.3: 1xx informational, 204 No Content, 304 Not
// Modified. Writing a body in any of these cases is a Go stdlib error
// ("http: request method or response status code does not allow body")
// — harmless to the client (headers + status went out fine) but noisy
// in the log.
func isNoBodyStatus(status int) bool {
	if status >= 100 && status < 200 {
		return true
	}
	return status == 204 || status == 304
}

// canWriteBody is true when the response shape allows a body. HEAD
// responses must omit the body (the body bytes would be silently
// dropped by Go's stdlib, but a w.Write call still produces a noisy
// error log).
func canWriteBody(r *http.Request, status int) bool {
	return r.Method != http.MethodHead && !isNoBodyStatus(status)
}

// readCappedRequestBody reads r.Body with an optional size cap
// (maxBytes; 0 disables the cap). On success it returns the bytes and
// ok=true. On an over-limit body it writes 413 and returns ok=false; on
// any other read error it writes 500 and returns ok=false — in both
// failure cases the caller must stop processing the request. The cap
// matters because the web inlet buffers the whole body into the envelope
// before admission/rate-limiting runs, so an unbounded unauthenticated
// body is a memory-exhaustion vector.
func readCappedRequestBody(w http.ResponseWriter, r *http.Request, maxBytes int, log *zap.Logger) ([]byte, bool) {
	if maxBytes > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, int64(maxBytes))
	}
	body, err := io.ReadAll(r.Body)
	if err == nil {
		return body, true
	}
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		log.Info("web request body too large", zap.Int("limit_bytes", maxBytes))
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		if _, werr := w.Write([]byte("request body too large")); werr != nil {
			log.Error("write error", zap.String("err", werr.Error()))
		}
		return nil, false
	}
	log.Info("error reading body", zap.Reflect("err", err))
	w.WriteHeader(http.StatusInternalServerError)
	if _, werr := w.Write([]byte("error reading body")); werr != nil {
		log.Error("write error", zap.String("err", werr.Error()))
	}
	return nil, false
}

func splitMocksHeader(h string) []string {
	if h == "" {
		return nil
	}
	parts := strings.Split(h, ",")
	cleaned := parts[:0]
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			cleaned = append(cleaned, p)
		}
	}
	if len(cleaned) == 0 {
		return nil
	}
	return cleaned
}

func NewController(ctx context.Context, pu *processor.Unit, sink trace.Sink) *WebController {

	web := &WebController{
		ctx:      ctx,
		pu:       pu,
		sink:     sink,
		shutdown: make(chan bool),
		bound:    make(chan string, 1),
	}
	if pu != nil {
		web.clients, web.badProxies = edgeproxy.NewClients(pu.Conf.WebTrustedProxies)
	}

	return web
}

func (web *WebController) Start() {

	// stats.Record(wac.ctx, metrics.ServerRestarts.M(1))
	if strings.Contains(web.pu.Conf.Personalities, "web") {

		go func() {
			web.pu.Logger.Info("web controller started")
			for _, entry := range web.badProxies {
				web.pu.Logger.Warn("web: ignoring unparseable --web-trusted-proxies entry (it is NOT trusted)", zap.String("entry", entry))
			}
			if web.clients.Trusts() {
				web.pu.Logger.Info("web: client addresses come from X-Forwarded-For when the peer is a trusted proxy",
					zap.Strings("trusted", web.clients.Networks()))
			}

			r := mux.NewRouter()

			r.Use(web.CtxMiddleware)
			r.Use(web.LoggingMiddleware)

			// z-page, but what if we want to overwrite it?
			r.PathPrefix("/healthz").HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// While draining (SIGUSR1), report unhealthy so the load
				// balancer pulls this node from rotation; SIGUSR2 restores 200.
				if admission.IsDraining() {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusServiceUnavailable)
					if _, err := w.Write([]byte("draining\n")); err != nil {
						web.pu.Logger.Error("write error", zap.String("err", err.Error()))
					}
					return
				}
				w.WriteHeader(200)
				_, err := w.Write([]byte("ok\n"))
				if err != nil {
					web.pu.Logger.Error("write error", zap.String("err", err.Error()))
				}
			})

			// HTTP-01 hostname verification: serve the challenge
			// token at the well-known path so the chassis can fetch
			// itself externally and confirm DNS-points-at-chassis +
			// end-to-end-serving. Registered BEFORE the catch-all
			// so it bypasses the rule dispatch entirely — an
			// unverified hostname can't route, but we still need to
			// answer this specific URL.
			r.Path("/.well-known/txco-verify/{token}").HandlerFunc(web.handleVerifyToken).Methods(http.MethodGet)

			// Worker callback: a dedicated, token-authed POST registered
			// BEFORE the catch-all so it bypasses the opstack bus
			// entirely (single-use bearer; not behind BasicAuth; the
			// attacker-influenced worker body never enters the tenant
			// pipeline). The client poll/status is NOT here — it is the
			// same app URL + `?_txc.continuation=<rcid>`, handled through
			// the normal traced pipeline via txco://continuation-result
			// (see detectTenantBody short-circuit).
			r.Path("/_txc/continuations/op/{opc}/complete").
				HandlerFunc(web.handleContinuationComplete).Methods(http.MethodPost)

			// AI-gateway inlet: Anthropic Messages requests proxied through
			// the tenant's _llm stack. Registered BEFORE the catch-all —
			// bypasses BasicAuth (the gateway authenticates per-tenant) and
			// the opstack render path (the gateway owns the SSE transport;
			// the stack owns request policy). Every hostname answers here;
			// tenants without an _llm stack get an Anthropic-shaped 404.
			// count_tokens is a stackless transparent forward — without it
			// the path would fall through to the tenant's web stack and
			// answer with something that isn't a token count.
			if web.llmHandler != nil {
				r.Path("/v1/messages").HandlerFunc(web.llmHandler).Methods(http.MethodPost)
			}
			if web.llmCountHandler != nil {
				r.Path("/v1/messages/count_tokens").HandlerFunc(web.llmCountHandler).Methods(http.MethodPost)
			}

			// Capability inlet: a run on a node, dispatched by this chassis,
			// asking it to do something with the run's grant
			// (chassis/server/capgw). Registered BEFORE the catch-all for the
			// AI gateway's reasons: the token is the authorization, and the
			// inlet shapes its own JSON answers.
			if web.capHandler != nil {
				r.Path("/v1/cap/{name}").HandlerFunc(web.capHandler).Methods(http.MethodPost)
			}
			// The sandbox inlet beside it: a program on another machine
			// opening a sandbox (or one file of it) with its run grant.
			if web.sandboxHandler != nil {
				r.Path("/v1/sandbox/{name}").HandlerFunc(web.sandboxHandler).Methods(http.MethodPost)
			}

			// Host-claimed personalities (ipp: `ipp.<zone>`): the whole
			// hostname belongs to the head. Registered BEFORE the DAV prefixes
			// and the catch-all so nothing else answers on such a host.
			for _, m := range web.hostMounts {
				match := m.match
				r.MatcherFunc(func(req *http.Request, _ *mux.RouteMatch) bool {
					return match(req.Host)
				}).Handler(m.handler)
			}

			// Signed URLs (txco://drive/sign): a capability in the path, served
			// on every ORDINARY hostname — after the host mounts, so a host a
			// personality claims outright stays entirely that head's.
			if web.signedHandler != nil {
				r.PathPrefix(signedurl.PathPrefix).HandlerFunc(web.signedHandler).
					Methods(http.MethodGet, http.MethodHead)
			}
			if web.dropHandler != nil {
				r.PathPrefix(surface.DropPath).Handler(web.dropHandler).
					Methods(http.MethodGet, http.MethodHead, http.MethodPut)
			}
			if web.uploadHandler != nil {
				r.PathPrefix(uploads.Path).Handler(web.uploadHandler).
					Methods(http.MethodGet, http.MethodHead, http.MethodPut)
			}

			// DAV personalities (calendar: CalDAV + ICS feeds; contacts:
			// CardDAV): a reserved prefix each on every hostname, registered
			// BEFORE the catch-all so PROPFIND / REPORT / MKCALENDAR reach it
			// (no .Methods() filter) and the operator BasicAuth wrapper is
			// bypassed — each head authenticates against its own account
			// table. Reads never touch the bus.
			for _, m := range web.davMounts {
				if m.wellKnown != "" {
					r.Path(m.wellKnown).Handler(m.handler)
				}
				r.Path(m.prefix).Handler(m.handler)
				r.PathPrefix(m.prefix + "/").Handler(m.handler)
			}

			r.PathPrefix("/").HandlerFunc(web.BasicAuth(func(w http.ResponseWriter, r *http.Request) {

				web.wg.Add(1)
				defer web.wg.Done()

				// Per-request pipeline-response-wait ceiling. Derived
				// from OpTimeoutMax (the chassis's ceiling on per-op
				// timeouts), NOT from WebWriteTimeout — those are two
				// different concerns and conflating them breaks any
				// long-running op (LLM-backed MCP calls,
				// continuation-style work) whose `WITH timeout` is
				// generous but greater than WebWriteTimeout. The
				// http.Server.WriteTimeout setting at the listener
				// level still uses WebWriteTimeout for its
				// slowloris-style connection defense.
				maxWait, perr := time.ParseDuration(web.pu.Conf.OpTimeoutMax)
				if perr != nil || maxWait <= 0 {
					// Fall back to the legacy behavior if OpTimeoutMax
					// is misconfigured: at least the request gets bounded.
					maxWait = time.Duration(web.pu.Conf.WebWriteTimeout) * time.Second
				}
				ctx, cancel := context.WithTimeout(r.Context(), maxWait)
				defer cancel()

				now := time.Now()
				// The run's rid is always the chassis's own: it names the
				// run's trace, its usage line and its registry entry, and a
				// client can send any X-Request-ID, another run's included.
				// The client's id stays a request header and rides on the
				// run as a label, so `txco abort <its id>` still reaches it.
				rid := hxid.NewTimeSort().String()
				w.Header().Set("X-Request-ID", rid)
				ctx = context.WithValue(ctx, config.CtxKeyRid, rid)
				ctx = processor.WithClientRequestID(ctx, r.Header.Get("X-Request-ID"))
				web.pu.Logger.Debug("web rid", zap.String("rid", rid))

				// create the payload (single-serialize builder; the old
				// per-Set sjson chain re-copied the growing envelope —
				// headers + base64 body — a dozen-plus times per request)
				pb := jsonx.New()
				pb.Set("_txc.src", "http")
				pb.Set("_txc.rid", rid)
				// A run grant's token, when a parent chassis dispatched this
				// request to us as a node, goes into the run's CONTEXT and
				// nowhere else: not the envelope, so no rule and no trace
				// sees it; `cap://` reads it from there (processor/cap.go).
				var headers http.Header
				ctx, headers = intakeRunGrant(ctx, r.Header)
				pb.Set("_txc.web.req.headers", headers)
				pb.Set("_txc.web.req.host", r.Host)
				// The client's address, as every other head stamps it: the
				// socket peer, or — behind --web-trusted-proxies — the client
				// the proxies recorded. A rule that keys a rate limit on the
				// raw X-Forwarded-For header is keying on something the
				// client wrote; this is the one it could not.
				pb.Set("_txc.client.ip", web.clients.IP(r))
				pb.Set("_txc.web.req.proto", r.Proto)
				pb.Set("_txc.web.req.method", r.Method)

				// WebSocket upgrade request: stamp the fact and mint the
				// session id the stack's txco://websocket/accept op will
				// record against. The path, auth, and Origin decisions are
				// the stack's, in its ordinary web ops; the chassis only
				// says "this request asked to upgrade". The sid stays a
				// handler local — the handoff below reads nothing from the
				// result envelope.
				wsSID := ""
				if web.ws != nil && web.ws.Enabled() && websocketp.IsUpgrade(r) {
					wsSID = web.ws.NewSessionID()
					pb.Set("_txc.websocket.upgrade", true)
					pb.Set("_txc.websocket.session.id", wsSID)
					if sp := websocketp.RequestedSubprotocols(r); len(sp) > 0 {
						pb.Set("_txc.websocket.subprotocols", sp)
					}
				}

				// Header-driven mock interception. Gated by WebMockHeader so
				// production chassis can't be coerced into mocking by a hostile
				// caller; flip it on per-environment in dev.
				if web.pu.Conf.WebMockHeader {
					if patterns := splitMocksHeader(r.Header.Get("X-Txco-Mocks")); len(patterns) > 0 {
						pb.Set("_txc.mocks", patterns)
					}
				}

				rawCookies := r.Cookies()
				if len(rawCookies) > 0 {
					cookies := make(map[string][]interface{})

					for _, cookie := range rawCookies {
						cur, ok := cookies[cookie.Name]
						if ok {
							// existing
							cookies[cookie.Name] = append(cur, cookie.Value)
						} else {
							// new
							var c []interface{}
							cookies[cookie.Name] = append(c, cookie.Value)
						}
					}
					pb.Set("_txc.web.req.cookies", cookies)
				}
				pb.Set("_txc.web.req.url.full", r.URL.String())
				if r.URL.Scheme != "" {
					pb.Set("_txc.web.req.url.scheme", r.URL.Scheme)
				}
				if r.URL.Path != "" {
					pb.Set("_txc.web.req.url.path", r.URL.Path)
				}
				if r.URL.User != nil {
					pb.Set("_txc.web.req.url.user", r.URL.User.Username)
				}
				if r.URL.Hostname() != "" {
					pb.Set("_txc.web.req.url.hostname", r.URL.Hostname())
				}
				if r.URL.Port() != "" {
					pb.Set("_txc.web.req.url.port", r.URL.Port())
				}
				if r.URL.RawQuery != "" {
					qp, err := url.ParseQuery(r.URL.RawQuery)
					if err != nil {
						web.pu.Logger.Info("fatal query parser error")
						w.WriteHeader(http.StatusInternalServerError)
						_, err := w.Write([]byte("query error"))
						if err != nil {
							// TODO: error handling
							web.pu.Logger.Error("write error", zap.String("err", err.Error()))
						}
						cancel() // shut down the request
						return
					}
					pb.Set("_txc.web.req.url.query", qp)
					pb.Set("_txc.web.req.url.query.raw", r.URL.RawQuery)
				}

				// Read the request body, capped at --web-max-body-bytes.
				// This read is unauthenticated and runs ahead of admission/
				// rate-limiting, so an unbounded body is a memory-exhaustion
				// vector. readCappedRequestBody writes the 413/500 itself; we
				// just tear the request down when it says so.
				// A body over --web-body-inline-max does not enter the
				// envelope at all: it is spooled, and the run carries its
				// size and hash (chassis/webbody).
				if connection.IsPastedKey(r.Header) {
					body, ok := readCappedRequestBody(w, r, web.pu.Conf.WebMaxBodyBytes, web.pu.Logger)
					if !ok {
						cancel() // shut down the request
						return
					}
					// A pasted key goes into the request's CONTEXT and nowhere
					// else, as a run grant's token does: no rule and no trace
					// sees it. txco://connection/put reads it from there.
					ctx = connection.WithPastedKey(ctx, []byte(body))
				} else {
					body, spooled, ok := web.readRequestBody(w, r)
					if !ok {
						cancel() // shut down the request
						return
					}
					switch {
					case spooled != nil:
						// This handler's reference. The run takes its own, and
						// so does any op that outlives the request, so the file
						// goes with the last of them.
						defer spooled.Release()
						ctx = webbody.With(ctx, spooled)
						ref := spooled.Ref()
						pb.Set(webbody.RefPath+".size", ref.Size)
						pb.Set(webbody.RefPath+".sha256", ref.SHA256)
						pb.Set(webbody.SizePath, ref.Size)
					case len(body) > 0:
						pb.Set(webbody.InlinePath, base64.StdEncoding.EncodeToString(body))
						pb.Set(webbody.SizePath, len(body))
					}
				}

				pb.Set("_ts", now.Format(time.RFC3339))

				// Breakpoint plumbing: when --debug-breakpoints is on,
				// stamp the gating flag and pull ?_txc.break=N from the
				// query string into the envelope. Production chassis
				// don't set DebugBreakpoints, so the query param is a
				// no-op there (defense in depth: even if a rule SETs
				// _txc.break, the processor ignores it without the flag).
				if web.pu.Conf.DebugBreakpoints {
					pb.Set("_txc.flag_breakpoint", true)
					if bs := r.URL.Query().Get("_txc.break"); bs != "" {
						// Two accepted forms:
						//   ?_txc.break=N            — any stack, break at scope ≥ N
						//   ?_txc.break=stack/N      — only inside <stack>
						// Stack names can contain `/` (e.g. _sys/boot),
						// so split on the LAST `/`.
						breakStack := ""
						scopeStr := bs
						if i := strings.LastIndex(bs, "/"); i >= 0 {
							breakStack = bs[:i]
							scopeStr = bs[i+1:]
						}
						if n, parseErr := strconv.Atoi(scopeStr); parseErr == nil {
							pb.Set("_txc.break", n)
							if breakStack != "" {
								pb.Set("_txc.break_stack", breakStack)
							}
						}
					}
				}

				// Continuation poll: `?_txc.continuation=<rcid>` marks a
				// poll/deferred-response for a suspended run. Read the
				// named param explicitly into `_txc.continuation` (same
				// pattern as ?_txc.break above; the generic query map uses
				// a dotted key that's awkward to address). detectTenantBody
				// short-circuits on this to the internal txc-continuation
				// stack — so the poll flows through the normal traced
				// pipeline. Not debug-gated: this is a product feature.
				if rc := r.URL.Query().Get("_txc.continuation"); rc != "" {
					pb.Set("_txc.continuation", rc)
				}

				// Private-fields plumbing: when --debug-private is on,
				// stamp _txc.flag_private=true so getOutput keeps the
				// underscore-prefixed fields in the response body. The
				// default in production (no flag set) strips them so
				// the response is a clean public interface — survives
				// stage merging without leaking chassis internals.
				if web.pu.Conf.DebugPrivate {
					pb.Set("_txc.flag_private", true)
				}

				// TODO: create a goroutine/channel to get os.Stat(host + path)

				// send event for processing
				payload := pb.String()
				var resCh = make(chan event.Payload) // response channel
				var envelope = event.PackageJSON(ctx, payload, resCh, "http")
				web.pu.Bus <- envelope

				// wait for response
				select {
				case res := <-resCh:

					// Streamed response: the processor flushed a body chunk
					// from a non-terminal scope. The first message is a
					// StreamHead (status + headers); take over and write
					// chunks incrementally as they arrive.
					if res.Type == event.StreamHead {
						web.writeStream(ctx, cancel, w, r, rid, res, resCh)
						return
					}

					// Full response-body dump — debug only; at Info it
					// drowns prod logs (esp. every 15s health probe).
					web.pu.Logger.Debug("web res", zap.String("response", res.Raw))

					if !gjson.Valid(res.Raw) {
						w.WriteHeader(http.StatusInternalServerError)
						w.Header().Set("Content-Type", "text/plain")
						if canWriteBody(r, http.StatusInternalServerError) {
							if _, err := w.Write([]byte("processing failed")); err != nil {
								web.pu.Logger.Error("write error", zap.String("err", err.Error()))
							}
						}
						web.pu.Logger.Info("web fail", zap.Reflect("bad parse", res.Raw))
						return
					}

					// Breakpoint response: when the processor halted at a
					// requested scope, it stamps _txc.broke_at on the
					// envelope. Return the raw merged envelope as JSON so
					// devs can inspect data flowing between stages, bypassing
					// the normal _txc.web.res.* render path entirely.
					if brokeAt := gjson.Get(res.Raw, "_txc.broke_at"); brokeAt.Exists() {
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set("X-Txc-Break-At", brokeAt.String())
						w.WriteHeader(http.StatusOK)
						if canWriteBody(r, http.StatusOK) {
							if _, werr := w.Write([]byte(res.Raw)); werr != nil {
								web.pu.Logger.Error("write error", zap.String("err", werr.Error()))
							}
						}
						return
					}

					// WebSocket handoff: the stack accepted this upgrade
					// (txco://websocket/accept recorded against the sid we
					// minted). Upgrade writes the 101 — or its own refusal —
					// and takes the socket; the request handler is done. An
					// upgrade request with no recorded accept renders as
					// ordinary HTTP below (the stack's 404/401, or the default
					// projection): a refused upgrade is a normal HTTP response.
					if wsSID != "" {
						if acc, claimed := web.ws.Claim(wsSID); claimed {
							web.ws.Upgrade(w, r, wsSID, acc)
							return
						}
					}

					output := res.Raw // is this doubling the allocation?

					// A run that failed answers as a failure: 500 (or its own
					// status), not cached, the error alone (response.go).
					if res.Type == event.ErrorStr {
						output = failureResponse(output)
					}

					// Shared admission gate denials arrive transport-neutral
					// (_txc.admission.*); render them as this personality's HTTP
					// status/body before the normal _txc.web.res.* path.
					output = applyAdmission(output)

					// after processing, we need to check: status, content-type, headers, body (in that order)
					output, status := checkStatus(output)
					output = checkContentType(output)
					output = applyNegotiation(output)

					// output every header value the stack wrote
					web.warnHeaderConflicts(writeResHeaders(w.Header(), output), rid, r)

					// txco://blob/send, txco://drive/send: the body is a blob
					// or a drive file, by reference. An answer the chassis made
					// instead (a failed run, a denied tenant) is that answer.
					if res.Type != event.ErrorStr && !gjson.Get(output, "_txc.admission.denied").Bool() {
						if sent, ok := blob.SentFrom(output); ok {
							web.writeSentBlob(ctx, w, r, status, sent, rid)
							return
						}
						if sent, ok := chdrive.SentFrom(output); ok {
							web.writeSentFile(ctx, w, r, status, sent, rid)
							return
						}
					}

					// if body, then return body
					// if no body, then return json
					hidePrivate := !strings.Contains(web.pu.Conf.WebDebug, "SHOW_PRIVATE_VARS")

					outputBytes, err := getOutput(output, hidePrivate)
					if err != nil {
						web.pu.Logger.Warn("error getting output", zap.Reflect("err", err))
						status = http.StatusInternalServerError
						outputBytes = []byte("output error")
					}

					w.WriteHeader(status)
					if canWriteBody(r, status) {
						if _, err = w.Write(outputBytes); err != nil {
							web.pu.Logger.Error("write error", zap.String("err", err.Error()))
						}
					}
				case <-ctx.Done():
					// Include rid + method + path so a timeout line maps
					// directly to the request (and to its trace, if trace
					// mode is on) without cross-referencing the later "web"
					// access-log line by sid. The pipeline was still
					// running when the deadline fired — pull the rid's
					// trace to see which stage blocked.
					web.pu.Logger.Info("web response timeout",
						zap.String("rid", rid),
						zap.String("method", r.Method),
						zap.String("url", r.URL.Path))
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					if canWriteBody(r, http.StatusServiceUnavailable) {
						if _, err := w.Write([]byte("timeout")); err != nil {
							web.pu.Logger.Error("write error", zap.String("err", err.Error()))
						}
					}
					cancel()
				case <-web.ctx.Done():
					web.pu.Logger.Info("web service shutdown")
					w.WriteHeader(http.StatusServiceUnavailable)
					if canWriteBody(r, http.StatusServiceUnavailable) {
						if _, err := w.Write([]byte("shutting down")); err != nil {
							web.pu.Logger.Error("write error", zap.String("err", err.Error()))
						}
					}
					cancel() // shut down the request
				}

			},
				web.pu.Conf.WebUser,
				web.pu.Conf.WebPass,
				"auth"))

			// Go's http.Server.WriteTimeout starts when request
			// headers are read (not when writing begins), so it is
			// effectively the total post-headers request budget at
			// the listener level. We derive it from OpTimeoutMax
			// (the chassis-wide ceiling on per-op timeouts) so a
			// rule legitimately running close to OpTimeoutMax isn't
			// cut off by a tighter listener timeout. Slowloris-
			// style defense moves onto ReadHeaderTimeout
			// (WebWriteTimeout seconds), which bounds only the
			// header-read phase — a hostile slow client can't hold
			// a connection open by trickling headers.
			httpWriteTimeout, perr := time.ParseDuration(web.pu.Conf.OpTimeoutMax)
			if perr != nil || httpWriteTimeout <= 0 {
				httpWriteTimeout = time.Duration(web.pu.Conf.WebWriteTimeout) * time.Second
			}
			web.server = &http.Server{
				Addr:              web.pu.Conf.WebAddr,
				Handler:           r,
				ReadHeaderTimeout: time.Duration(web.pu.Conf.WebWriteTimeout) * time.Second,
				WriteTimeout:      httpWriteTimeout,
				ReadTimeout:       time.Duration(web.pu.Conf.WebReadTimeout) * time.Second,
				IdleTimeout:       time.Duration(web.pu.Conf.WebIdleTimeout) * time.Second,
				MaxHeaderBytes:    1 << 18,
			}

			// Optional HTTPS listener: bundled TLS termination. Same handler,
			// same timeouts; certificates come from the cert manager's
			// TLSConfig (GetCertificate by SNI). Served in its own goroutine —
			// the plain HTTP serve below still blocks this outer goroutine, as
			// before. Off unless --web-tls-addr is set AND a TLS config was
			// wired in (SetTLSConfig).
			if addr := strings.TrimSpace(web.pu.Conf.WebTLSAddr); addr != "" && web.tlsConfig != nil {
				web.tlsServer = &http.Server{
					Addr:              addr,
					Handler:           r,
					TLSConfig:         web.tlsConfig,
					ReadHeaderTimeout: time.Duration(web.pu.Conf.WebWriteTimeout) * time.Second,
					WriteTimeout:      httpWriteTimeout,
					ReadTimeout:       time.Duration(web.pu.Conf.WebReadTimeout) * time.Second,
					IdleTimeout:       time.Duration(web.pu.Conf.WebIdleTimeout) * time.Second,
					MaxHeaderBytes:    1 << 18,
				}
				tlsLn, terr := net.Listen("tcp", addr)
				if terr != nil {
					web.pu.Logger.Fatal("web TLS port already in use (or otherwise unbindable)",
						zap.String("addr", addr), zap.String("err", terr.Error()),
						zap.String("hint", fmt.Sprintf("lsof -iTCP%s -sTCP:LISTEN", addr)))
				}
				web.pu.Logger.Info("Listening on web TLS port", zap.String("port", addr))
				web.wg.Add(1)
				go func() {
					defer web.wg.Done()
					// Empty cert/key paths → ServeTLS uses TLSConfig.GetCertificate.
					if err := web.tlsServer.ServeTLS(tlsLn, "", ""); err != nil && err != http.ErrServerClosed {
						web.pu.Logger.Error("web TLS server stopped", zap.String("error", err.Error()))
					}
				}()
			}

			// Pre-bind synchronously so a port conflict surfaces with a
			// clear, actionable error BEFORE we log "Listening on..."
			// and BEFORE the chassis ever appears "ready". Without this
			// step, ListenAndServe's bind error arrives asynchronously
			// after the misleading "Listening" line, and a second
			// chassis racing for the same port appears to start
			// successfully from the operator's terminal.
			listener, err := net.Listen("tcp", web.pu.Conf.WebAddr)
			if err != nil {
				web.pu.Logger.Fatal("web port already in use (or otherwise unbindable)",
					zap.String("addr", web.pu.Conf.WebAddr),
					zap.String("err", err.Error()),
					zap.String("hint", fmt.Sprintf("lsof -iTCP%s -sTCP:LISTEN", web.pu.Conf.WebAddr)))
			}

			web.pu.Logger.Info("Listening on web port", zap.String("port", web.pu.Conf.WebAddr))
			select {
			case web.bound <- listener.Addr().String():
			default:
			}
			web.wg.Add(1)
			if err := web.server.Serve(listener); err != nil && err != http.ErrServerClosed {
				// Error starting or closing listener
				web.pu.Logger.Fatal("could not start webserver", zap.String("error", err.Error()))
			}
			web.pu.Logger.Info("Web shutdown")
			web.wg.Done()
			web.Stop()
		}()
	}
}

// warnHeaderConflicts logs the single-value headers a response carried two
// values for (writeResHeaders). Both are sent; the warning is how the
// stack's bug gets found.
func (web *WebController) warnHeaderConflicts(conflicts []string, rid string, r *http.Request) {
	if len(conflicts) == 0 {
		return
	}
	web.pu.Logger.Warn("response has two values for a single-value header — the stack set it from more than one op",
		zap.Strings("headers", conflicts), zap.String("rid", rid), zap.String("path", r.URL.Path))
}

// writeStream serves a streamed HTTP response. The processor sends a
// StreamHead (status + headers snapshot), then zero or more StreamChunk
// messages (raw body bytes), then a StreamEnd. We write the head once,
// then write+flush each chunk as it arrives so bytes reach the client
// incrementally. No Content-Length is set, so net/http uses chunked
// transfer encoding. Each receive unblocks the processor's blocking send
// on the next chunk — natural backpressure. If the writer can't flush,
// bytes still go out buffered (correct, just not incremental).
func (web *WebController) writeStream(
	ctx context.Context,
	cancel context.CancelFunc,
	w http.ResponseWriter,
	r *http.Request,
	rid string,
	head event.Payload,
	resCh chan event.Payload,
) {
	status, conflicts := applyResponseHead(w, head.Raw)
	web.warnHeaderConflicts(conflicts, rid, r)
	w.WriteHeader(status)
	writeBody := canWriteBody(r, status)
	rc := http.NewResponseController(w)

	for {
		select {
		case msg := <-resCh:
			switch msg.Type {
			case event.StreamChunk:
				if !writeBody {
					// HEAD/204/304: drain chunks so the processor unblocks,
					// but write nothing.
					continue
				}
				if _, err := w.Write([]byte(msg.Raw)); err != nil {
					web.pu.Logger.Debug("stream write error", zap.String("err", err.Error()))
					cancel()
					return
				}
				_ = rc.Flush() // unsupported flusher → buffered, still correct
			case event.StreamEnd:
				return
			}
		case <-ctx.Done():
			cancel()
			return
		case <-web.ctx.Done():
			cancel()
			return
		}
	}
}

// handleVerifyToken serves the HTTP-01 hostname verification challenge.
// The hostname-verification flow stores a token in
// tenant_hostname_challenges and the chassis self-fetches this URL
// (via the dialer-pinned client in chassis/tenants/verifier.go). If
// the token matches an active, non-expired challenge, we return the
// token as plain text — anything else is 404.
//
// Throttled and lookup-by-token-only: the token IS the secret. We
// never disclose hostnames or surface 4xx-vs-5xx differences that
// would help an attacker enumerate.
func (web *WebController) handleVerifyToken(w http.ResponseWriter, r *http.Request) {
	token := mux.Vars(r)["token"]
	if token == "" {
		http.NotFound(w, r)
		return
	}
	// Look up against the dbcache mirror so we don't hit on-disk
	// runtime.db on a request that anyone on the public internet can
	// trigger. The Lookup* methods in chassis/tenants use whichever
	// *sql.DB they were constructed with; here we construct a
	// short-lived store against the mirror specifically.
	ctx, cancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
	defer cancel()
	var storedToken string
	var expiresAt string
	err := web.pu.Dbc.Db.QueryRowContext(ctx,
		`SELECT token, expires_at FROM tenant_hostname_challenges
		  WHERE token = ?
		    AND verified_at IS NULL AND revoked_at IS NULL`, token).
		Scan(&storedToken, &expiresAt)
	if err != nil {
		// sql.ErrNoRows or any other error: opaque 404.
		http.NotFound(w, r)
		return
	}
	// Expiry check (string compare on RFC3339 is OK for this purpose).
	if expiresAt != "" && expiresAt < time.Now().UTC().Format(time.RFC3339) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, storedToken)
}

func (web *WebController) Stop() {
	if strings.Contains(web.pu.Conf.Personalities, "web") {
		web.pu.Logger.Info("calling web controller stop")

		// shut down workers
		if err := web.server.Shutdown(web.ctx); err != nil {
			// Error from closing listeners, or context timeout:
			web.pu.Logger.Error("web server shutdown", zap.String("error", err.Error()))
		}
		if web.tlsServer != nil {
			if err := web.tlsServer.Shutdown(web.ctx); err != nil {
				web.pu.Logger.Error("web TLS server shutdown", zap.String("error", err.Error()))
			}
		}
	}
}

// intakeRunGrant moves a run grant's token, when the request carries one,
// out of the headers the envelope will hold and into the run's context.
// The headers come back as they were when there is no token, and as a copy
// without it when there is: the request's own map is never changed.
func intakeRunGrant(ctx context.Context, h http.Header) (context.Context, http.Header) {
	tok := h.Get(processor.RunGrantHeader)
	if tok == "" {
		return ctx, h
	}
	out := h.Clone()
	out.Del(processor.RunGrantHeader)
	return processor.WithRunGrant(ctx, tok), out
}
