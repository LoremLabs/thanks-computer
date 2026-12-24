package irc

import (
	"context"
	"slices"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/loremlabs/thanks-computer/chassis/notebook"
)

// The handler's metrics, on the node's meter: what an operator reads to
// know when to add a node, and what sessions cost. Counts and kinds only:
// never an account, a channel, a tenant or what was said. A run's own
// timing is the node's `chassis.events.response_time` for source irc.
const (
	metricConnections = "chassis.irc.connections"     // open on this node
	metricArrivals    = "chassis.irc.arrivals"        // by how
	metricDepartures  = "chassis.irc.departures"      // by how
	metricCommands    = "chassis.irc.commands"        // by command
	metricLinesOut    = "chassis.irc.lines_out"       // written to clients
	metricBytesOut    = "chassis.irc.bytes_out"       // written to clients
	metricFrames      = "chassis.irc.relay.frames"    // by direction; in, by kind
	metricRelayBytes  = "chassis.irc.relay.bytes"     // by direction
	metricMissed      = "chassis.irc.relay.missed"    // frames may have been lost
	metricTurnedAway  = "chassis.irc.turned_away"     // a session handed on, back too soon
	metricAppend      = "chassis.irc.append.duration" // a log append, in ms
	metricSnapshot    = "chassis.irc.snapshot.bytes"  // a presence snapshot written
)

// metricNames are every metric the handler emits, for the dashboards'
// check that each panel reads one.
var metricNames = []string{
	metricConnections, metricArrivals, metricDepartures, metricCommands,
	metricLinesOut, metricBytesOut, metricFrames, metricRelayBytes,
	metricMissed, metricTurnedAway, metricAppend, metricSnapshot,
}

// How a connection arrives.
const (
	arriveSignedIn  = "signed_in"  // registered: a sign-in
	arriveCarriedOn = "carried_on" // a session another node handed on
)

// How a connection ends.
const (
	endQuit     = "quit"             // the client said QUIT
	endClosed   = "closed"           // the client went: EOF, or a read failed
	endPing     = "ping_timeout"     // silent past the PING
	endRegister = "register_timeout" // never signed in
	endRefused  = "refused"          // its sign-ins were refused
	endSendQ    = "send_queue_full"  // too slow to read what it was sent
	endRestart  = "restart"          // the node ended it, stopping
	endRemoved  = "device_removed"   // its device was removed from the account
	endHandedOn = "handed_on"        // another node carries it on
	endOther    = "other"
)

// countedCommands are the commands counted by name; any other is "other",
// so what a client sends can't make new series.
var countedCommands = []string{
	"CAP", "PING", "PONG", "QUIT", "NICK", "USER", "AUTHENTICATE",
	"JOIN", "PART", "PRIVMSG", "NOTICE", "REDACT", "NAMES", "CHATHISTORY",
	"MARKREAD", "ROOM", "SURFACE", "INVITE", "KICK", "MODE", "WHO", "TOPIC",
	"AWAY", "WHOIS", "LIST", "UPLOAD", "TAGMSG",
}

var frameKinds = []string{frameMsg, frameDM, frameMark, frameInvite, framePeople, frameSurface, frameCard, frameDevice, frameConn, frameSync}

type meters struct {
	arrivals, departures, commands, frames, relayBytes metric.Int64Counter
	missed, turnedAway                                 metric.Int64Counter
	appendMs, snapBytes                                metric.Int64Histogram

	// One attribute set for each value, made once.
	arrive, depart, command map[string]metric.AddOption
	frameIn                 map[string]metric.AddOption
	out, in                 metric.AddOption

	// Read when metrics are collected.
	linesOut, bytesOut atomic.Int64
}

// newMeters makes the handler's instruments on meter; nil, a meter that
// records nothing.
func newMeters(meter metric.Meter, s *server) *meters {
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("")
	}
	m := &meters{}
	counter := func(name, desc, unit string) metric.Int64Counter {
		c, _ := meter.Int64Counter(name, metric.WithDescription(desc), metric.WithUnit(unit))
		return c
	}
	histogram := func(name, desc, unit string, bounds ...float64) metric.Int64Histogram {
		h, _ := meter.Int64Histogram(name, metric.WithDescription(desc), metric.WithUnit(unit),
			metric.WithExplicitBucketBoundaries(bounds...))
		return h
	}
	m.arrivals = counter(metricArrivals, "IRC connections arriving on this node, by how", "1")
	m.departures = counter(metricDepartures, "IRC connections ending on this node, by how", "1")
	m.commands = counter(metricCommands, "IRC commands received, by command", "1")
	m.frames = counter(metricFrames, "Relay frames this node sent and received, by direction, and kind for those received", "1")
	m.relayBytes = counter(metricRelayBytes, "Relay frame bytes this node sent and received, by direction", "By")
	m.missed = counter(metricMissed, "Times the relay said frames may have been lost, so presence and logs were read again", "1")
	m.turnedAway = counter(metricTurnedAway, "Sessions turned away because this node had just handed them on", "1")
	m.appendMs = histogram(metricAppend, "How long a channel's or conversation's log took to take a line", "ms",
		1, 2, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000)
	m.snapBytes = histogram(metricSnapshot, "Size of a presence snapshot this node wrote", "By",
		1<<10, 4<<10, 16<<10, 64<<10, 256<<10, 1<<20, 4<<20)

	set := func(key string, values []string) map[string]metric.AddOption {
		out := make(map[string]metric.AddOption, len(values)+1)
		for _, v := range slices.Concat(values, []string{endOther}) {
			out[v] = metric.WithAttributeSet(attribute.NewSet(attribute.String(key, v)))
		}
		return out
	}
	m.arrive = set("irc.how", []string{arriveSignedIn, arriveCarriedOn})
	m.depart = set("irc.how", []string{endQuit, endClosed, endPing, endRegister, endRefused, endSendQ, endRestart, endRemoved, endHandedOn})
	m.command = set("irc.command", countedCommands)
	m.frameIn = make(map[string]metric.AddOption, len(frameKinds)+1)
	for _, k := range slices.Concat(frameKinds, []string{endOther}) {
		m.frameIn[k] = metric.WithAttributeSet(attribute.NewSet(
			attribute.String("irc.direction", "in"), attribute.String("irc.kind", k)))
	}
	m.out = metric.WithAttributeSet(attribute.NewSet(attribute.String("irc.direction", "out")))
	m.in = metric.WithAttributeSet(attribute.NewSet(attribute.String("irc.direction", "in")))

	conns, _ := meter.Int64ObservableGauge(metricConnections,
		metric.WithDescription("IRC connections open on this node"), metric.WithUnit("1"))
	lines, _ := meter.Int64ObservableCounter(metricLinesOut,
		metric.WithDescription("IRC lines written to clients"), metric.WithUnit("1"))
	bytes, _ := meter.Int64ObservableCounter(metricBytesOut,
		metric.WithDescription("IRC bytes written to clients"), metric.WithUnit("By"))
	_, _ = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		s.mu.Lock()
		n := len(s.clients)
		s.mu.Unlock()
		o.ObserveInt64(conns, int64(n))
		o.ObserveInt64(lines, m.linesOut.Load())
		o.ObserveInt64(bytes, m.bytesOut.Load())
		return nil
	}, conns, lines, bytes)
	return m
}

func pick(by map[string]metric.AddOption, v string) metric.AddOption {
	if o, ok := by[v]; ok {
		return o
	}
	return by[endOther]
}

func (m *meters) arrived(how string) { m.arrivals.Add(context.Background(), 1, pick(m.arrive, how)) }
func (m *meters) departed(how string) {
	m.departures.Add(context.Background(), 1, pick(m.depart, how))
}
func (m *meters) received(cmd string) { m.commands.Add(context.Background(), 1, pick(m.command, cmd)) }

func (m *meters) wrote(n int) {
	m.linesOut.Add(1)
	m.bytesOut.Add(int64(n))
}

func (m *meters) published(n int) {
	m.frames.Add(context.Background(), 1, m.out)
	m.relayBytes.Add(context.Background(), int64(n), m.out)
}

func (m *meters) delivered(kind string, n int) {
	m.frames.Add(context.Background(), 1, pick(m.frameIn, kind))
	m.relayBytes.Add(context.Background(), int64(n), m.in)
}

// countedRelay counts what the node publishes.
type countedRelay struct {
	Relay
	m *meters
}

func (r countedRelay) Publish(tenant string, frame []byte) {
	r.m.published(len(frame))
	r.Relay.Publish(tenant, frame)
}

// appendLog appends to a channel's or conversation's log, timed.
func (s *server) appendLog(ctx context.Context, req notebook.AppendReq) (notebook.AppendResult, error) {
	start := time.Now()
	res, err := s.logs.Append(ctx, req)
	s.met.appendMs.Record(context.Background(), time.Since(start).Milliseconds())
	return res, err
}
