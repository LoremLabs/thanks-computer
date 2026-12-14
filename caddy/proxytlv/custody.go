package proxytlv

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/mholt/caddy-l4/layer4"
	"github.com/mholt/caddy-l4/modules/l4proxyprotocol"
	"github.com/mholt/caddy-l4/modules/l4tls"
	"github.com/pires/go-proxyproto"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/caddy/proxytlv/internal/edgeproxy"
)

func init() {
	caddy.RegisterModule(&Custody{})
}

// Custody is a caddy-l4 handler that proxies a client's stream to an
// upstream and keeps the client's connection when the upstream lets go of
// it: an upstream node that is stopping hands the session back, and the
// handler takes it to another, without the client reconnecting. It is the
// edge's side of the chassis's custody contract
// (docs/advanced/protocols/tcp.md), and writes the same PROXY header
// proxy_tlv does, with that contract's TLV.
//
// It ends a route: it takes the place of `proxy_tlv` and `proxy`.
//
//	route {
//		tls
//		proxy_custody chassis.internal:16697
//	}
type Custody struct {
	// Upstream is the address dialled for every node: a name that
	// resolves to whichever is serving (a load balancer's, Flycast's).
	Upstream string `json:"upstream,omitempty"`
	// Wait is how long a released connection is kept while no node takes
	// it, before the client's is closed. The client hears nothing
	// meanwhile, so it stays well under a client's own timeout. Default
	// 15s.
	Wait caddy.Duration `json:"wait,omitempty"`
	// DialTimeout bounds each dial of the upstream. Default 5s.
	DialTimeout caddy.Duration `json:"dial_timeout,omitempty"`
	// MaxHeld is the most connections every proxy_custody handler in this
	// process may hold between them; one more is closed as it arrives.
	// 0: no limit.
	MaxHeld int `json:"max_held,omitempty"`

	logger  *zap.Logger
	metrics *custodyMetrics
}

// held counts the connections held by every Custody handler in the
// process. Connections outlive a config reload, so the count must too.
var held atomic.Int64

// CaddyModule returns the Caddy module information.
func (*Custody) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "layer4.handlers.proxy_custody",
		New: func() caddy.Module { return new(Custody) },
	}
}

// Provision sets up the module.
func (h *Custody) Provision(ctx caddy.Context) error {
	h.logger = ctx.Logger(h)
	h.metrics = newCustodyMetrics(ctx.GetMetricsRegistry())
	if h.Upstream == "" {
		return errors.New("proxy_custody: no upstream")
	}
	if _, _, err := net.SplitHostPort(h.Upstream); err != nil {
		return fmt.Errorf("proxy_custody: upstream %q: %w", h.Upstream, err)
	}
	return nil
}

// Handle holds the connection until it or its session ends.
func (h *Custody) Handle(cx *layer4.Connection, _ layer4.Handler) error {
	n := held.Add(1)
	defer func() { h.metrics.held.Set(float64(held.Add(-1))) }()
	if h.MaxHeld > 0 && n > int64(h.MaxHeld) {
		h.metrics.ended.WithLabelValues("full").Inc()
		h.logger.Warn("holding as many connections as proxy_custody may; closing one more", zap.Int("max_held", h.MaxHeld))
		return nil
	}
	h.metrics.held.Set(float64(n))

	// What the earlier handlers recorded on the connection, as proxy_tlv
	// reads it: the addresses a `proxy_protocol` handler learned from the
	// hop in front of Caddy, and the innermost TLS session, the client's.
	down := l4proxyprotocol.GetConn(cx)
	var cs *tls.ConnectionState
	if states := l4tls.GetConnectionStates(cx); len(states) > 0 {
		cs = states[len(states)-1]
	}
	src, dst := down.RemoteAddr(), down.LocalAddr()

	holder := &edgeproxy.Holder{
		Wait: time.Duration(h.Wait),
		Dial: func(ctx context.Context, state []byte) (net.Conn, error) { return h.dial(ctx, src, dst, cs, state) },
		Moved: func(parked time.Duration) {
			h.metrics.moved.Inc()
			h.metrics.parked.Observe(parked.Seconds())
			h.logger.Info("carried a held connection to another node",
				zap.String("remote", src.String()), zap.Duration("parked", parked))
		},
	}
	// Not the config's context: a reload must not end a connection this
	// handler exists to keep. It ends with the client, the session, or
	// the process.
	err := holder.Serve(context.Background(), cx)
	switch {
	case err == nil:
		h.metrics.ended.WithLabelValues("closed").Inc()
	case errors.Is(err, edgeproxy.ErrNoNode):
		h.metrics.ended.WithLabelValues("no_node").Inc()
		h.logger.Warn("no node took a released connection; closed it",
			zap.String("remote", src.String()), zap.String("upstream", h.Upstream))
	default:
		h.metrics.ended.WithLabelValues("error").Inc()
		if ce := h.logger.Check(zap.DebugLevel, "a held connection ended"); ce != nil {
			ce.Write(zap.String("remote", src.String()), zap.Error(err))
		}
	}
	return nil
}

// dial opens a connection to the upstream and writes the PROXY header on
// it: proxy_tlv's, with the custody TLV carrying the state a node
// released.
func (h *Custody) dial(ctx context.Context, src, dst net.Addr, cs *tls.ConnectionState, state []byte) (net.Conn, error) {
	tlv, err := edgeproxy.CustodyTLV(state)
	if err != nil {
		return nil, err
	}
	header, err := Header(src, dst, cs, proxyproto.TLV(tlv))
	if err != nil {
		return nil, err
	}
	timeout := time.Duration(h.DialTimeout)
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", h.Upstream)
	if err != nil {
		return nil, err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(timeout))
	if _, err := conn.Write(header); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetWriteDeadline(time.Time{})
	return conn, nil
}

// custodyMetrics are the handler's Prometheus collectors, on the
// instance's registry so that they reset cleanly across config reloads.
type custodyMetrics struct {
	held   prometheus.Gauge
	moved  prometheus.Counter
	parked prometheus.Histogram
	ended  *prometheus.CounterVec
}

func newCustodyMetrics(reg *prometheus.Registry) *custodyMetrics {
	const ns, sub = "caddy", "layer4_proxy_custody"
	m := &custodyMetrics{
		held: prometheus.NewGauge(prometheus.GaugeOpts{Namespace: ns, Subsystem: sub,
			Name: "held", Help: "Client connections held now."}),
		moved: prometheus.NewCounter(prometheus.CounterOpts{Namespace: ns, Subsystem: sub,
			Name: "moved_total", Help: "Released connections another node took."}),
		parked: prometheus.NewHistogram(prometheus.HistogramOpts{Namespace: ns, Subsystem: sub,
			Name: "parked_seconds", Help: "How long a moved connection was without a node.",
			Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 15}}),
		ended: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Subsystem: sub,
			Name: "ended_total", Help: "Held connections ended, by how: closed, no_node, full, error."}, []string{"how"}),
	}
	if reg == nil {
		return m
	}
	m.held = registered(reg, m.held)
	m.moved = registered(reg, m.moved)
	m.parked = registered(reg, m.parked)
	m.ended = registered(reg, m.ended)
	return m
}

// registered registers c, or returns the equal collector another
// proxy_custody handler in the config already registered.
func registered[C prometheus.Collector](reg *prometheus.Registry, c C) C {
	if err := reg.Register(c); err != nil {
		var are prometheus.AlreadyRegisteredError
		if errors.As(err, &are) {
			if existing, ok := are.ExistingCollector.(C); ok {
				return existing
			}
		}
	}
	return c
}

// UnmarshalCaddyfile sets up the handler from Caddyfile tokens. Syntax:
//
//	proxy_custody [<upstream>] {
//		upstream     <host:port>
//		wait         <duration>
//		dial_timeout <duration>
//		max_held     <count>
//	}
func (h *Custody) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	d.Next() // consume wrapper name
	if d.NextArg() {
		h.Upstream = d.Val()
	}
	if d.NextArg() {
		return d.ArgErr()
	}
	for nesting := d.Nesting(); d.NextBlock(nesting); {
		opt := d.Val()
		if !d.NextArg() {
			return d.ArgErr()
		}
		val := d.Val()
		if d.NextArg() {
			return d.ArgErr()
		}
		switch opt {
		case "upstream":
			h.Upstream = val
		case "wait", "dial_timeout":
			dur, err := caddy.ParseDuration(val)
			if err != nil || dur <= 0 {
				return d.Errf("proxy_custody: %s %q is not a positive duration", opt, val)
			}
			if opt == "wait" {
				h.Wait = caddy.Duration(dur)
			} else {
				h.DialTimeout = caddy.Duration(dur)
			}
		case "max_held":
			n, err := strconv.Atoi(val)
			if err != nil || n < 0 {
				return d.Errf("proxy_custody: max_held %q is not a count", val)
			}
			h.MaxHeld = n
		default:
			return d.Errf("proxy_custody: unknown option %q", opt)
		}
	}
	return nil
}

// Interface guards
var (
	_ caddy.Provisioner     = (*Custody)(nil)
	_ caddyfile.Unmarshaler = (*Custody)(nil)
	_ layer4.NextHandler    = (*Custody)(nil)
)
