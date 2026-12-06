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
// This is milestone M0 of pause's docs/0003: one node. Several nodes (a
// relay, presence across nodes, drain) come next.
package irc

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/notebook"
	"github.com/loremlabs/thanks-computer/chassis/oidc"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/server/personality/tcp"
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
}

func parseSettings(conf config.Config) (settings, error) {
	s := settings{
		registerTimeout: time.Minute,
		sendQ:           conf.IRCSendQ,
		fillWait:        200 * time.Millisecond,
		maxLogins:       3,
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
	logs   *notebook.Store
	now    func() time.Time
	start  time.Time

	mu   sync.Mutex
	nets map[string]*network // by tenant
}

func newHandler(pu *processor.Unit, env tcp.Env) (tcp.Handler, error) {
	if env.Notebook == nil {
		return nil, errors.New("irc needs a notebook store: a channel's log is its order and its history")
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
	if !env.KVShared {
		log.Info("irc: the KV store is this node's own, so nick bindings are too")
	}
	// The verifier's background key refreshes live as long as the node.
	return newServer(log, cfg, env, oidc.NewVerifier(context.Background(), trusts, nil)), nil
}

func newServer(log *zap.Logger, cfg settings, env tcp.Env, v verifier) *server {
	now := time.Now
	return &server{
		log: log, cfg: cfg, lim: env.Limits, verify: v,
		accts: accounts{kv: env.KV, now: now},
		logs:  env.Notebook, now: now, start: now(),
		nets: map[string]*network{},
	}
}

func (s *server) ServeConn(ctx context.Context, rc tcp.RoutedConn) error {
	return newClient(s, ctx, rc).serve()
}
