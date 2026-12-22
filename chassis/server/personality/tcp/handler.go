package tcp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/edgeproxy"
	"github.com/loremlabs/thanks-computer/chassis/egress"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/kv"
	"github.com/loremlabs/thanks-computer/chassis/notebook"
	"github.com/loremlabs/thanks-computer/chassis/processor"
)

// Handler speaks one protocol on a connection the head has already
// accepted. Everything before the first protocol byte is the head's:
// the accept gate and caps, the TLS handshake or the edge's PROXY header,
// the connect run that routes the connection and lets the stack refuse
// it, the per-tenant slot, drain. ServeConn gets the byte stream and the
// routing outcome, and turns protocol traffic into events with
// RoutedConn.Emit.
//
// One Handler serves every connection on every listener that names it,
// concurrently: the factory runs once per handler name, so two doors (an
// edge-only `;proxy=` listener and a dev listener, say) share one
// handler and whatever state it keeps.
// ServeConn returns when the connection is finished — nil for an ordinary
// end (the peer hung up, the protocol said goodbye), an error naming why
// otherwise; the head logs it and closes the socket either way. ctx is
// cancelled at chassis shutdown, and the head closes the socket then too,
// so a blocked Read returns.
type Handler interface {
	ServeConn(ctx context.Context, rc RoutedConn) error
}

// Drainer is a handler that can end its connections gracefully when the
// node stops: say goodbye in its protocol, spread the reconnects out, keep
// state another node will take over. Stop calls Drain after the listeners
// close and before it closes the connections that are left, with a context
// that ends after --tcp-drain-timeout. Drain returns once its connections
// have ended, or when the context does: whatever is still open then is
// closed. A handler that isn't a Drainer has its connections closed at
// once, as before.
type Drainer interface {
	Drain(ctx context.Context) error
}

// Admitter is a handler that may turn a connection away before it is its
// own: after the connect run has routed it, and before ServeConn. An
// error closes the connection with nothing said on it. It is for a
// handler whose node is the wrong place for this connection just now,
// when there is another: where an edge keeps the client's connection
// (RoutedConn.Park), the edge has not yet been told the connection
// reached a handler, so it takes it, and the state it carries, to another
// node. Admit must not act on rc.Resumed: only ServeConn does.
type Admitter interface {
	Admit(rc RoutedConn) error
}

// Unready is a handler that could be built on this node but cannot serve
// on it: it lacks something it needs, and will until the node restarts.
// Unready returns why, or "" for a handler that is fine. The head opens no
// port for a listener whose handler is unready, and the node reports
// itself not ready (chassis/ready). A factory returns such a handler,
// where it could return an error, when the fault should cost the node
// this protocol and not its start.
type Unready interface {
	Unready() string
}

// HandlerFactory builds a handler once, at Start, from the node's Env. An
// error stops the node from starting, as a port it cannot bind does.
type HandlerFactory func(pu *processor.Unit, env Env) (Handler, error)

// Env is what a handler is built with: the head's parsed knobs and the
// node's shared stores, as the server wired them (TCPController.SetDeps).
// A store is nil when the node has none configured; a handler that needs
// one says so in its factory's error.
type Env struct {
	// Name is the handler's registered name: its `@src` and, prefixed
	// with `_`, its inlet.
	Name   string
	Limits Limits
	// NodeID names this node to its peers (--fqdn, else the hostname).
	NodeID string
	Logger *zap.Logger
	// Notebook is the node's notebook store: shared across nodes on a
	// Postgres backend, node-local on the bundled SQLite one, which
	// NotebookShared tells apart. Nil when the store failed to open: a
	// handler that needs it refuses its connections rather than the node
	// refusing to start.
	Notebook       *notebook.Store
	NotebookShared bool
	// KV is the tenant-scoped key-value store, without a value cap or a
	// TTL clamp: the chassis's own view, as the websocket directory uses.
	// KVShared says it is shared across nodes (redis); a node-local one
	// (boltdb) only ever sees this node's writes.
	KV       *kv.KV
	KVShared bool
	// Egress is the node's outbound dial policy (--egress-policy), for a
	// handler that fetches on its own account, as irc does a link's
	// preview: every address it dials is checked by it. Nil: it fetches
	// nothing.
	Egress egress.Guard
}

// Deps are the node's stores, handed to the controller before Start.
type Deps struct {
	NodeID         string
	Notebook       *notebook.Store
	NotebookShared bool
	KV             *kv.KV
	KVShared       bool
	Egress         egress.Guard
}

// LineHandler is the default handler: the newline-delimited protocol the
// head has always spoken.
const LineHandler = "line"

// RoutedConn is one accepted connection as a Handler sees it. Every field
// is the head's own observation or the bus loop's trusted routing outcome
// (event.DispatchResult) — a handler never parses identity out of an
// envelope, and never out of what the client sent.
type RoutedConn struct {
	// Conn is the application byte stream: decrypted on a `;tls` listener,
	// past the PROXY header on a `;proxy=` one. The head closes it when
	// ServeConn returns.
	Conn net.Conn

	// RID is the connection's id: the rid of the connect run that routed
	// it. Each Emit is a run with a rid of its own, carrying this one as
	// @tcp.conn.
	RID      string
	Listener string

	Tenant, Stack string // where the connect run routed the connection
	Host          string // @tcp.host — canonical; "" when routed by listener

	TLS              bool
	ALPN, TLSVersion string

	ClientIP              string
	RemotePort, LocalPort int

	// Route is the whole route the connect run promoted; Emit stamps it on
	// every later event.
	Route RouteStamp

	// Emit runs one event for this connection through the pipeline and
	// waits for the outcome. The event enters the stack the connection is
	// pinned to — the route is pre-stamped, not re-decided per event —
	// after the head has checked that route still stands; admission still
	// runs on every event.
	//
	// Two errors mean the connection is over: ErrRerouted (its route no
	// longer stands) and ErrStopping (the node is shutting down). The
	// rest are about this one event, and a handler may answer it in its
	// protocol's words and carry on: ErrRunTimeout, ErrRunFailed, a
	// *DeniedError (admission refused it; a handler for a protocol with
	// no way to say so closes). The line handler closes on any error.
	Emit func(ctx context.Context, ev Event) (event.DispatchResult, error)

	// AddFuel charges the connection for work the handler does itself,
	// outside any run — answering a keepalive, parsing, fan-out. The head
	// already charges the connect and every byte through Conn; all of it
	// is billed on the connection's next event (see meter). Costs follow
	// docs/advanced/fuel.md: 1 fuel ≈ 100µs of chassis work.
	AddFuel func(fuel int64)

	// Custody. An edge in front of the head may keep the client's socket
	// itself (edgeproxy/custody.go), and hand this connection on to
	// another node when this one stops, without the client reconnecting.
	// Then Park and Release are set; on a connection nobody holds they are
	// nil, and a handler ends it in its protocol's words, as before.
	//
	// Park asks for the client's input to stop. Conn.Read then returns
	// ErrParked once every byte the client had sent has been read, so the
	// handler knows where the stream stands. It may be called from any
	// goroutine, and more than once.
	//
	// Release hands the connection back, and is the last thing a handler
	// does with it: state is what the next handler needs to carry on
	// (opaque to the head and to whoever holds the socket; a handler
	// keeps it small, a reference to what it stored), and unread is what
	// was read but not acted on, part of a line or more, which the next
	// handler reads first. After an error the connection is closed, as it
	// is when a handler returns without releasing.
	Park    func(ctx context.Context) error
	Release func(state, unread []byte) error

	// Resumed is the state the handler before this one released: this
	// connection is one a client already holds. nil on a new connection.
	// It has passed through whoever holds the socket, so a handler treats
	// it as a claim to check, not a fact. The connect run has run again
	// for it, on this node, and its events say `@tcp.resumed`.
	Resumed []byte
}

// RouteStamp is a connection's pinned route: what `_txc.route.*` carries
// on each of its events.
type RouteStamp struct {
	Tenant, Stack, Ingress string
	HostnameVerified       bool
}

// Event is what a handler contributes to one run. The envelope's source
// is the handler's own name (`@src == "irc"` for a handler registered as
// "irc"; "tcp" for the line handler), its facts land under that name, and
// the connection's `@tcp.*` facts, `@client.ip` and the route ride along,
// chassis-stamped. A handler cannot write anywhere else in `_txc`.
type Event struct {
	// Body is the raw protocol unit (a line, a frame) → `@client.body`,
	// base64. nil leaves the field off.
	Body []byte
	// Facts are the handler's parsed view of it → `@<src>.<key>`. A key may
	// be a dotted path. The line handler has none: `@tcp.*` is the head's.
	Facts map[string]any
}

// ErrRerouted ends a connection whose route no longer stands: its inlet
// was deactivated, its hostname revoked or re-bound, its tenant removed.
var ErrRerouted = errors.New("rerouted")

// The other errors Emit returns. ErrStopping ends the connection too;
// ErrRunTimeout and ErrRunFailed are about one event (see RoutedConn.Emit).
var (
	ErrStopping   = errors.New("shutdown")
	ErrRunTimeout = errors.New("response timeout")
	ErrRunFailed  = errors.New("run failed")
)

// ErrParked is what Conn.Read returns after RoutedConn.Park: the client's
// input has stopped, and every byte of it has been read.
var ErrParked = edgeproxy.ErrParked

// DeniedError is the admission gate refusing one event (a suspended
// tenant, a rate limit). The handler says so in its protocol's words and
// closes.
type DeniedError struct {
	Status int
	Reason string
}

func (e *DeniedError) Error() string { return "denied: " + strconv.Itoa(e.Status) + " " + e.Reason }

var handlerRegistry = map[string]HandlerFactory{}

// reservedHandlerNames would collide with an inlet or an event source
// another head owns: a handler's name is its `@src` and, prefixed with
// `_`, the nested stack that opts into it.
var reservedHandlerNames = map[string]bool{
	"tcp": true, "sys": true, "http": true, "web": true, "admin": true,
	"lmtp": true, "mail": true, "imap": true, "dns": true, "llm": true,
	"cron": true, "scheduled": true, "source": true, "room": true, "inspect": true,
	"calendar": true, "contacts": true, "webdav": true, "websocket": true,
	"state": true, "grant": true, "git": true,
}

// RegisterHandler adds a named protocol handler, selectable per listener
// with `;handler=NAME`. Called from init() in the handler's package. The
// name is load-bearing twice over: events the handler emits carry it as
// `@src`, and a hostname-routed connection enters `<stack>/_NAME`, so a
// stack opts into the protocol by declaring that inlet. A bad, reserved
// or duplicate name is a programming error and panics at init.
func RegisterHandler(name string, f HandlerFactory) {
	if !validHandlerName(name) || reservedHandlerNames[name] {
		panic(fmt.Sprintf("tcp: handler name %q is invalid or reserved (want [a-z][a-z0-9-]*)", name))
	}
	if _, dup := handlerRegistry[name]; dup {
		panic(fmt.Sprintf("tcp: handler %q registered twice", name))
	}
	if f == nil {
		panic(fmt.Sprintf("tcp: handler %q has no factory", name))
	}
	handlerRegistry[name] = f
}

func validHandlerName(name string) bool {
	if name == "" || name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for _, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-':
		default:
			return false
		}
	}
	return true
}

// lookupHandler resolves a `;handler=` name; an unknown one lists what
// this build has.
func lookupHandler(name string) (HandlerFactory, error) {
	if f, ok := handlerRegistry[name]; ok {
		return f, nil
	}
	avail := make([]string, 0, len(handlerRegistry))
	for k := range handlerRegistry {
		avail = append(avail, k)
	}
	sort.Strings(avail)
	return nil, fmt.Errorf("unknown handler %q (available: %v)", name, avail)
}

// handlerSrc is the `@src` of the events a handler emits: its name,
// except the line handler, which has always been "tcp".
func handlerSrc(name string) string {
	if name == LineHandler {
		return "tcp"
	}
	return name
}

// handlerInlet is the nested stack a hostname-routed connection enters on
// a listener with this handler: `_tcp` for line, `_NAME` otherwise.
func handlerInlet(name string) string { return "_" + handlerSrc(name) }
