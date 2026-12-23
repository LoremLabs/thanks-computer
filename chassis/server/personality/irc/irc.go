// Package irc is the `irc` protocol handler for the TCP head
// (`;handler=irc`): a chat network a tenant serves on its own hostname,
// whose every sign-in and message runs through the stack's `_irc` rules
// before anyone sees it.
//
// The head owns everything before the first IRC byte: accept, TLS or the
// edge's PROXY header, the connect run that routes the connection, caps
// and drain. This package owns the conversation.
//
//   - Sign-in is SASL PLAIN with an OpenID Connect id_token as the
//     password, from an issuer the node trusts (--irc-oidc-issuers) and for
//     an audience listed with it; then the stack's LOGIN run must allow it.
//     An identity's nick is its account, bound on first sign-in
//     (accounts.go).
//   - A channel's log is a notebook: its order and its history
//     (history.go). What is said is delivered in log order (channel.go).
//   - Each JOIN, PRIVMSG and NOTICE is a run in `<stack>/_irc` before it
//     takes effect; a rule refuses one with `@irc.res.action = "deny"`.
//
// One node is a whole network. With --irc-relay, several nodes serve the
// same networks: what is said reaches every node's members, and presence
// is derived from each node's own connections (cluster.go).
package irc

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/kv"
	"github.com/loremlabs/thanks-computer/chassis/notebook"
	"github.com/loremlabs/thanks-computer/chassis/oidc"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/server/personality/tcp"
	"github.com/loremlabs/thanks-computer/chassis/surface"
	"github.com/loremlabs/thanks-computer/chassis/uploads"
)

// Name is the handler's name: `;handler=irc`, `@src == "irc"`, and the
// `_irc` inlet a stack opts in with.
const Name = "irc"

func init() { tcp.RegisterHandler(Name, newHandler) }

// verifier checks a SASL password; *oidc.Verifier in production.
type verifier interface {
	Verify(ctx context.Context, raw string) (oidc.Claims, error)
}

type settings struct {
	pingInterval    time.Duration // quiet this long, and we PING
	pingTimeout     time.Duration // then this long for anything back
	registerTimeout time.Duration // from accept to welcome
	sendQ           int           // lines queued for a slow client before it is dropped
	historyTTL      time.Duration // how long a channel keeps what was said
	fillWait        time.Duration // how long an early message waits for the one before it
	maxLogins       int           // failed sign-ins before the connection is closed
	limits          limits        // the caps on rooms: failsafes (rooms.go)
	roomSets        bool          // make rooms version 3, and convert version 2 as read (roomsets.go)

	// With a relay (cluster.go).
	leaseTTL    time.Duration // how long this node's lease outlives its last renewal
	leaseEvery  time.Duration // how often it is renewed, and others' checked
	resyncEvery time.Duration // how often presence is re-read in full anyway
	syncRetry   time.Duration // how soon a snapshot behind a gap is read again
	settle      time.Duration // when presence is read a second time after activating
	snapTTL     time.Duration // how long a snapshot outlives its last write
	snapEvery   time.Duration // how often an unchanged snapshot is rewritten

	// Evening out (rebalance.go).
	rebalanceAfter time.Duration // over its share this long, a node hands connections on; 0: never
	rebalanceEvery time.Duration // how often it looks
	rebalancePace  time.Duration // the pause between two it hands on
	moveHold       time.Duration // how long a connection handed on stays listed here
	moveRefuse     time.Duration // how long this node turns away one it handed on itself

	surfaceRecheck time.Duration // how often a shared room's members are re-read (surface.go); 0: the default
}

// clusterDefaults are the relay settings a node runs with.
func clusterDefaults(s *settings) {
	s.leaseTTL, s.leaseEvery = 30*time.Second, 10*time.Second
	s.resyncEvery, s.syncRetry, s.settle = 5*time.Minute, time.Second, time.Second
	s.snapTTL, s.snapEvery = 24*time.Hour, 6*time.Hour
	s.rebalanceEvery, s.rebalancePace, s.moveHold = 30*time.Second, 200*time.Millisecond, resumeTTL
	s.moveRefuse = 5 * time.Second
}

func parseSettings(conf config.Config) (settings, error) {
	s := settings{
		registerTimeout: time.Minute,
		sendQ:           conf.IRCSendQ,
		fillWait:        200 * time.Millisecond,
		maxLogins:       3,
		limits:          defaultLimits,
		roomSets:        convertRooms,
	}
	var err error
	for _, d := range []struct {
		flag, v string
		def     time.Duration
		into    *time.Duration
	}{
		{"irc-ping-interval", conf.IRCPingInterval, 30 * time.Second, &s.pingInterval},
		{"irc-ping-timeout", conf.IRCPingTimeout, 30 * time.Second, &s.pingTimeout},
		{"irc-history-ttl", conf.IRCHistoryTTL, 30 * 24 * time.Hour, &s.historyTTL},
	} {
		*d.into = d.def
		if v := strings.TrimSpace(d.v); v != "" {
			if *d.into, err = time.ParseDuration(v); err != nil || *d.into <= 0 {
				return s, errors.New("irc: --" + d.flag + " " + v + " is not a positive duration")
			}
		}
	}
	if s.sendQ <= 0 {
		s.sendQ = 1024
	}
	clusterDefaults(&s)
	switch v := strings.TrimSpace(conf.IRCRebalanceAfter); v {
	case "":
		s.rebalanceAfter = 5 * time.Minute
	case "0", "off":
	default:
		if s.rebalanceAfter, err = time.ParseDuration(v); err != nil || s.rebalanceAfter < 0 {
			return s, errors.New("irc: --irc-rebalance-after " + v + " is not a duration, 0 or off")
		}
	}
	return s, nil
}

// server is the handler: one per node, shared by every listener that
// names it, holding each tenant's network.
type server struct {
	log    *zap.Logger
	cfg    settings
	lim    tcp.Limits
	verify verifier
	accts  accounts
	topics topics
	kv     *kv.KV // peer indexes (dm.go) and read markers (read.go)
	logs   *notebook.Store
	now    func() time.Time
	start  time.Time
	cl     *cluster // nil: this node is the whole network
	met    *meters
	unf    unfurls // link previews (unfurl.go)
	// uploads: images put to show in a chat (upload.go); nil, none here.
	uploads *uploads.Uploads
	// revoke asks the issuer to end a removed device's sign-in
	// (device.go); nil: nobody does.
	revoke revoker

	// Sharing a screen with a room (surface.go): the hub the frames move
	// through, nil where there is none, and the grants being watched.
	surf    *surface.Hub
	watches surfaceWatches

	// draining: the node is stopping, and says nothing more about who
	// leaves it, to its own clients or the other nodes. Each of them may be
	// back through another node before anyone needs to know.
	draining atomic.Bool

	mu      sync.Mutex
	nets    map[string]*network // by tenant
	clients map[*client]struct{}
	// sent are the tickets this node made for connections it handed on to
	// even things out, by the token's hash, each until it would take the
	// connection back (rebalance.go).
	sent map[string]time.Time
}

func newHandler(pu *processor.Unit, env tcp.Env) (tcp.Handler, error) {
	if env.Notebook == nil {
		// The store failed to open at start (a Postgres one that couldn't
		// be reached; the bundled SQLite one stops the node instead), and
		// stays off until a restart. Chat can't run without a channel's
		// log, but that is no reason to stop everything else this node
		// serves.
		env.Logger.Error("irc: no notebook store on this node, so its irc connections are refused until it restarts")
		return unavailable{}, nil
	}
	if env.KV == nil {
		return nil, errors.New("irc needs a KV store, for the nicks bound to identities")
	}
	cfg, err := parseSettings(pu.Conf)
	if err != nil {
		return nil, err
	}
	trusts, err := oidc.ParseTrust(pu.Conf.IRCOIDCIssuers)
	if err != nil {
		return nil, err
	}
	log := env.Logger
	if len(trusts) == 0 {
		log.Warn("irc: no --irc-oidc-issuers, so every sign-in will be refused")
	}
	for _, t := range trusts {
		log.Info("irc: trusting id_tokens", zap.String("issuer", t.Issuer), zap.Strings("audiences", t.Audiences))
	}
	var open RelayConstructor
	if name := strings.TrimSpace(pu.Conf.IRCRelay); name != "" {
		if !env.KVShared {
			return nil, errors.New("irc: --irc-relay " + name + " needs a KV store the nodes share (--kvstore redis): presence and nick bindings live there")
		}
		if !env.NotebookShared {
			return nil, errors.New("irc: --irc-relay " + name + " needs a notebook store the nodes share (--notebook-store postgres): each channel's log is its order and its history")
		}
		if open, err = lookupRelay(name); err != nil {
			return nil, err
		}
	} else if !env.KVShared {
		log.Info("irc: the KV store is this node's own, so nick bindings are too")
	}
	// The verifier's background key refreshes live as long as the node.
	s := newServer(log, cfg, env, oidc.NewVerifier(context.Background(), trusts, nil))
	if env.Egress != nil {
		// Links' previews are fetched through the node's egress guard, as
		// every op's dial is; a node without one previews nothing.
		p, err := newFetchPreviewer(env.Egress)
		if err != nil {
			return nil, err
		}
		s.unf.prev = p
	}
	if pu.Mc != nil && pu.Mc.Meter != nil {
		s.met = newMeters(pu.Mc.Meter, s)
	}
	switch u, secret := strings.TrimSpace(pu.Conf.IRCOIDCDeviceRevokeURL), strings.TrimSpace(pu.Conf.IRCOIDCDeviceRevokeSecret); {
	case u != "":
		r, err := newHTTPRevoker(u, secret, log)
		if err != nil {
			return nil, err
		}
		s.revoke = r
		log.Info("irc: a removed device's sign-in is ended at its issuer", zap.String("issuer", r.origin))
	case secret != "":
		return nil, errors.New("irc: --irc-oidc-device-revoke-secret without --irc-oidc-device-revoke-url")
	}
	s.uploads = pu.Uploads
	if pu.Surface != nil {
		// This node's IRC is what grants shares of a screen, and says when a
		// grant ends. Installed before any connection is taken.
		s.surf = pu.Surface
		pu.Surface.SetGrants(surfaceGrants{s})
	}
	if open != nil {
		cl, err := newCluster(s, open, env.NodeID, env.KV)
		if err != nil {
			return nil, err
		}
		log.Info("irc: sharing networks with other nodes", zap.String("relay", pu.Conf.IRCRelay), zap.String("instance", cl.inst))
	}
	return s, nil
}

// unavailable is the handler on a node without its notebook store: each
// connection is told so, and can try again, perhaps through another node.
type unavailable struct{}

// Unready keeps the node from opening the irc port at all (tcp.Unready):
// a connection sent here, a session another node is handing on above all,
// is better sent to a node that can serve it.
func (unavailable) Unready() string { return "no notebook store on this node" }

func (unavailable) ServeConn(_ context.Context, rc tcp.RoutedConn) error {
	_ = rc.Conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := io.WriteString(rc.Conn, "ERROR :Closing link: Chat is unavailable on this server; try again\r\n")
	return err
}

func newServer(log *zap.Logger, cfg settings, env tcp.Env, v verifier) *server {
	now := time.Now
	s := &server{
		log: log, cfg: cfg, lim: env.Limits, verify: v,
		accts: accounts{kv: env.KV, now: now}, topics: topics{kv: env.KV}, kv: env.KV,
		logs: env.Notebook, now: now, start: now(),
		nets: map[string]*network{}, clients: map[*client]struct{}{},
		sent: map[string]time.Time{}, unf: newUnfurls(nil),
	}
	s.met = newMeters(nil, s)
	return s
}

func (s *server) ServeConn(ctx context.Context, rc tcp.RoutedConn) error {
	c := newClient(s, ctx, rc)
	s.mu.Lock()
	s.clients[c] = struct{}{}
	s.mu.Unlock()
	// The head's context ends when the node starts shutting down, before
	// Drain: from then on, connections ending are the node going away.
	stop := context.AfterFunc(ctx, s.shuttingDown)
	defer func() {
		stop()
		s.mu.Lock()
		delete(s.clients, c)
		s.mu.Unlock()
		close(c.ended)
	}()
	return c.serve()
}

func (s *server) shuttingDown() {
	s.draining.Store(true)
	if s.cl != nil {
		s.cl.draining.Store(true)
	}
}

// Drain ends every connection with `ERROR :Server restarting`, spread over
// most of the drain window so the clients don't all reconnect at once,
// and waits for them to go. With a relay, the node says nothing about
// them to the other nodes: its snapshot stands until its lease runs out,
// so a client back on another node by then was never seen to leave.
//
// A connection whose socket something in front of the node holds is
// handed on instead, at the same pace, and its client never reconnects
// (resume.go).
func (s *server) Drain(ctx context.Context) error {
	s.shuttingDown()
	if s.cl != nil {
		s.cl.stop()
	}
	s.mu.Lock()
	clients := make([]*client, 0, len(s.clients))
	for c := range s.clients {
		clients = append(clients, c)
	}
	s.mu.Unlock()
	window := 3 * time.Second
	if d, ok := ctx.Deadline(); ok {
		window = time.Until(d) * 3 / 5
	}
	var step time.Duration
	if len(clients) > 1 {
		step = window / time.Duration(len(clients)-1)
	}
	for i, c := range clients {
		if !c.park(ctx) {
			c.kick("Server restarting")
		}
		if i < len(clients)-1 && step > 0 {
			select {
			case <-time.After(step):
			case <-ctx.Done():
				step = 0
			}
		}
	}
	for _, c := range clients {
		select {
		case <-c.ended:
		case <-ctx.Done():
		}
	}
	if s.cl != nil {
		return s.cl.relay.Close()
	}
	return nil
}
