package surface

import (
	"context"
	"sync/atomic"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// The hub's metrics, on the node's meter: what shared screens cost a node,
// in connections, bytes and the relay between nodes. Counts and sizes
// only: never an account, a room or a tenant.
const (
	metricShares     = "chassis.surface.shares"         // published from this node, now
	metricMirrors    = "chassis.surface.mirrors"        // published on another node and watched here, now
	metricWatchers   = "chassis.surface.watchers"       // watchers' connections on this node, now
	metricBytesIn    = "chassis.surface.bytes_in"       // publishers' frames taken
	metricBytesOut   = "chassis.surface.bytes_out"      // frames given to watchers on this node
	metricRelayMsgs  = "chassis.surface.relay.messages" // by surface.direction
	metricRelayBytes = "chassis.surface.relay.bytes"    // the messages' bodies, by surface.direction
)

// metricNames are every metric the hub reports, for the dashboards' check
// that each panel reads one.
var metricNames = []string{
	metricShares, metricMirrors, metricWatchers, metricBytesIn, metricBytesOut,
	metricRelayMsgs, metricRelayBytes,
}

// meters counts what the hub moves. The counts are kept whether or not a
// meter reads them: an add to each, on the frame's path.
type meters struct {
	bytesIn, bytesOut   atomic.Int64
	relayOut, relayIn   atomic.Int64 // messages
	relayOutB, relayInB atomic.Int64 // their bodies' bytes
}

// Measure reports the hub's metrics on meter. Call it once, as the node
// starts.
func (h *Hub) Measure(meter metric.Meter) {
	if meter == nil {
		return
	}
	shares, _ := meter.Int64ObservableGauge(metricShares,
		metric.WithDescription("Shared screens published from this node"), metric.WithUnit("1"))
	mirrors, _ := meter.Int64ObservableGauge(metricMirrors,
		metric.WithDescription("Shared screens published on another node and watched on this one"), metric.WithUnit("1"))
	watchers, _ := meter.Int64ObservableGauge(metricWatchers,
		metric.WithDescription("Connections watching a shared screen on this node"), metric.WithUnit("1"))
	bytesIn, _ := meter.Int64ObservableCounter(metricBytesIn,
		metric.WithDescription("Bytes of frames publishers sent this node"), metric.WithUnit("By"))
	bytesOut, _ := meter.Int64ObservableCounter(metricBytesOut,
		metric.WithDescription("Bytes of frames given to watchers on this node"), metric.WithUnit("By"))
	msgs, _ := meter.Int64ObservableCounter(metricRelayMsgs,
		metric.WithDescription("Relay messages this node sent and received, by direction"), metric.WithUnit("1"))
	bytes, _ := meter.Int64ObservableCounter(metricRelayBytes,
		metric.WithDescription("Bytes of relay message bodies this node sent and received, by direction"), metric.WithUnit("By"))
	out := metric.WithAttributeSet(attribute.NewSet(attribute.String("surface.direction", "out")))
	in := metric.WithAttributeSet(attribute.NewSet(attribute.String("surface.direction", "in")))
	_, _ = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		published, mirrored, watching := h.counts()
		o.ObserveInt64(shares, int64(published))
		o.ObserveInt64(mirrors, int64(mirrored))
		o.ObserveInt64(watchers, int64(watching))
		o.ObserveInt64(bytesIn, h.met.bytesIn.Load())
		o.ObserveInt64(bytesOut, h.met.bytesOut.Load())
		o.ObserveInt64(msgs, h.met.relayOut.Load(), out)
		o.ObserveInt64(msgs, h.met.relayIn.Load(), in)
		o.ObserveInt64(bytes, h.met.relayOutB.Load(), out)
		o.ObserveInt64(bytes, h.met.relayInB.Load(), in)
		return nil
	}, shares, mirrors, watchers, bytesIn, bytesOut, msgs, bytes)
}

// counts is how many shares are published here, how many published
// elsewhere are mirrored here, and how many connections here watch one.
func (h *Hub) counts() (published, mirrored, watching int) {
	h.mu.Lock()
	all := make([]*share, 0, len(h.shares)+len(h.mirrors))
	for _, s := range h.shares {
		all = append(all, s)
	}
	for _, s := range h.mirrors {
		all = append(all, s)
	}
	published, mirrored = len(h.shares), len(h.mirrors)
	h.mu.Unlock()
	for _, s := range all {
		s.mu.Lock()
		watching += len(s.subs)
		s.mu.Unlock()
	}
	return published, mirrored, watching
}
