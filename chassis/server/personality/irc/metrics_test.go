package irc

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/server/personality/tcp"
)

// metered gives a node meters that can be read.
func metered(s *server) *sdkmetric.ManualReader {
	r := sdkmetric.NewManualReader()
	s.met = newMeters(sdkmetric.NewMeterProvider(sdkmetric.WithReader(r)).Meter("test"), s)
	return r
}

// addMeteredNode is addNode, with meters in place before the node joins
// the relay.
func (h *harness) addMeteredNode(name string) (*server, *sdkmetric.ManualReader) {
	h.t.Helper()
	s := newServer(h.zlog.With(zap.String("node", name)), h.cfg, h.env, h.verify)
	r := metered(s)
	if _, err := newCluster(s, h.hub.open, name, h.env.KV); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(s.cl.stop)
	return s, r
}

// readMetrics is every series, by name and attributes: a sum's or a
// gauge's value, or a histogram's count.
func readMetrics(t *testing.T, r *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if !slices.Contains(metricNames, m.Name) {
				t.Errorf("%s is emitted but not in metricNames", m.Name)
			}
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					out[series(m.Name, p.Attributes)] += p.Value
				}
			case metricdata.Gauge[int64]:
				for _, p := range d.DataPoints {
					out[series(m.Name, p.Attributes)] = p.Value
				}
			case metricdata.Histogram[int64]:
				for _, p := range d.DataPoints {
					out[series(m.Name, p.Attributes)] += int64(p.Count)
				}
			}
		}
	}
	return out
}

func series(name string, set attribute.Set) string {
	if set.Len() == 0 {
		return name
	}
	var kv []string
	for _, a := range set.ToSlice() {
		kv = append(kv, string(a.Key)+"="+a.Value.Emit())
	}
	return name + "{" + strings.Join(kv, ",") + "}"
}

// waitMetric waits for a series to reach at least want.
func waitMetric(t *testing.T, r *sdkmetric.ManualReader, key string, want int64) map[string]int64 {
	t.Helper()
	var got map[string]int64
	for range 300 {
		if got = readMetrics(t, r); got[key] >= want {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s = %d, want %d; all: %v", key, got[key], want, got)
	return nil
}

// TestMetricsCountASession — sign-ins, commands, lines written, a QUIT,
// and the connections open, without a word of what was said.
func TestMetricsCountASession(t *testing.T) {
	h := newHarness(t, nil)
	r := metered(h.srv)
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	alice.join("#lobby")
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	alice.send("PRIVMSG #lobby :hello", "FROB x")
	bob.expect("PRIVMSG #lobby :hello")
	alice.expect("421 alice FROB")
	alice.send("QUIT :bye")
	alice.closed()

	got := waitMetric(t, r, "chassis.irc.departures{irc.how=quit}", 1)
	for key, want := range map[string]int64{
		"chassis.irc.arrivals{irc.how=signed_in}":   2,
		"chassis.irc.commands{irc.command=JOIN}":    2,
		"chassis.irc.commands{irc.command=PRIVMSG}": 1,
		"chassis.irc.commands{irc.command=QUIT}":    1,
		"chassis.irc.commands{irc.command=other}":   1,
		"chassis.irc.connections":                   1,
	} {
		if got[key] != want {
			t.Errorf("%s = %d, want %d", key, got[key], want)
		}
	}
	if got["chassis.irc.lines_out"] < 20 || got["chassis.irc.bytes_out"] < 20*20 {
		t.Errorf("written: %d lines, %d bytes", got["chassis.irc.lines_out"], got["chassis.irc.bytes_out"])
	}
	if got["chassis.irc.append.duration"] != 1 {
		t.Errorf("%d appends timed, want 1", got["chassis.irc.append.duration"])
	}
	for key := range got {
		if strings.Contains(key, "alice") || strings.Contains(key, "lobby") || strings.Contains(key, "hello") {
			t.Errorf("a series names what it shouldn't: %s", key)
		}
	}
}

// TestMetricsCountASlowClient — a client that stops reading is dropped
// when its queue fills, and counted as that; and before then its queue
// holds only what waits.
func TestMetricsCountASlowClient(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.sendQ = 32 })
	r := metered(h.srv)
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	alice.join("#lobby")
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	// bob reads nothing more.
	for range 40 {
		alice.send("PRIVMSG #lobby :x")
	}
	alice.expect("bob!bob@user/bob QUIT")
	waitMetric(t, r, "chassis.irc.departures{irc.how=send_queue_full}", 1)
}

// TestMetricsCountAMove — a session handed from one node to another is a
// departure there and an arrival here, and the relay's frames are counted
// both ways.
func TestMetricsCountAMove(t *testing.T) {
	h := newHarness(t, clusterSettings)
	h.env.KVShared, h.env.NotebookShared = true, true
	h.hub = newHub()
	a, ra := h.addMeteredNode("node-a")
	b, rb := h.addMeteredNode("node-b")

	alice := h.dialHeld(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	h.written(a)
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	alice.send("PRIVMSG #lobby :before")
	bob.expect("PRIVMSG #lobby :before")

	alice.move(a, b)
	bob.send("PRIVMSG #lobby :after")
	alice.expect("PRIVMSG #lobby :after")

	ga := waitMetric(t, ra, "chassis.irc.departures{irc.how=handed_on}", 1)
	gb := waitMetric(t, rb, "chassis.irc.arrivals{irc.how=carried_on}", 1)
	if ga["chassis.irc.relay.frames{irc.direction=out}"] == 0 || ga["chassis.irc.relay.bytes{irc.direction=out}"] == 0 {
		t.Errorf("node a counted no frames sent: %v", ga)
	}
	if gb["chassis.irc.relay.frames{irc.direction=in,irc.kind=msg}"] == 0 {
		t.Errorf("node b counted no message frames received: %v", gb)
	}
	if ga["chassis.irc.snapshot.bytes"] == 0 {
		t.Errorf("node a counted no snapshot written: %v", ga)
	}
}

// TestMetricsCountTurningAway — a session this node just handed on, back
// too soon, is counted as turned away.
func TestMetricsCountTurningAway(t *testing.T) {
	h := newHarness(t, nil)
	r := metered(h.srv)
	h.srv.cfg.moveRefuse = time.Minute
	h.srv.sentOn(linkHash("tok"))
	if err := h.srv.Admit(tcp.RoutedConn{Resumed: []byte("tok")}); err == nil {
		t.Fatal("admitted")
	}
	if got := readMetrics(t, r)["chassis.irc.turned_away"]; got != 1 {
		t.Errorf("turned away %d, want 1", got)
	}
}
