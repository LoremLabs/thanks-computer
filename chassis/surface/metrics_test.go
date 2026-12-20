package surface

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// measured gives a hub a meter that can be read.
func measured(h *Hub) *sdkmetric.ManualReader {
	r := sdkmetric.NewManualReader()
	h.Measure(sdkmetric.NewMeterProvider(sdkmetric.WithReader(r)).Meter("test"))
	return r
}

// readMetrics is every series, by name and direction.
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
				t.Errorf("%s is reported but not in metricNames", m.Name)
			}
			name := func(p metricdata.DataPoint[int64]) string {
				if v, ok := p.Attributes.Value("surface.direction"); ok {
					return m.Name + "/" + v.AsString()
				}
				return m.Name
			}
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					out[name(p)] = p.Value
				}
			case metricdata.Gauge[int64]:
				for _, p := range d.DataPoints {
					out[name(p)] = p.Value
				}
			default:
				t.Errorf("%s is a %T", m.Name, m.Data)
			}
		}
	}
	return out
}

// TestMetrics: a share on one node, watched there and from another,
// reports what each node holds and moves, and the relay's two ends agree.
func TestMetrics(t *testing.T) {
	_, a, b := twoNodes(t, Limits{KeyEvery: time.Millisecond, Refresh: time.Hour, QueueFrames: 64})
	ra, rb := measured(a), measured(b)

	pub := mustShare(t, a, shareGrant("matt"))
	pr := read(pub)
	pr.want(t, true, `{"type":"watchers","nicks":[]}`)
	pat := mustWatch(t, b, watchGrant("pat", "matt"))
	rp := read(pat)
	pr.want(t, true, `{"type":"watchers","nicks":["pat"]}`)
	pr.want(t, true, `{"type":"keyframe"}`)
	alex := mustWatch(t, a, watchGrant("alex", "matt"))
	ral := read(alex)
	pr.want(t, true, `{"type":"watchers","nicks":["alex","pat"]}`)

	frame := bytes.Repeat([]byte("x"), 100)
	for range 10 {
		if _, err := pub.Write(frame); err != nil {
			t.Fatal(err)
		}
	}
	for range 10 {
		rp.want(t, false, string(frame))
		ral.want(t, false, string(frame))
	}
	time.Sleep(50 * time.Millisecond) // the relay's last words land

	ma, mb := readMetrics(t, ra), readMetrics(t, rb)
	for _, c := range []struct {
		name      string
		got, want int64
	}{
		{"a shares", ma[metricShares], 1},
		{"a mirrors", ma[metricMirrors], 0},
		{"a watchers", ma[metricWatchers], 1},
		{"a bytes in", ma[metricBytesIn], 1000},
		{"a bytes out", ma[metricBytesOut], 1000},
		{"b shares", mb[metricShares], 0},
		{"b mirrors", mb[metricMirrors], 1},
		{"b watchers", mb[metricWatchers], 1},
		{"b bytes in", mb[metricBytesIn], 0},
		{"b bytes out", mb[metricBytesOut], 1000},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
	if got := ma[metricRelayBytes+"/out"]; got < 1000 {
		t.Errorf("a sent %d relay bytes, want the 10 frames' 1000 at least", got)
	}
	if got := ma[metricRelayMsgs+"/out"]; got < 10 {
		t.Errorf("a sent %d relay messages, want the 10 frames at least", got)
	}
	for _, m := range []string{metricRelayMsgs, metricRelayBytes} {
		if ma[m+"/out"] != mb[m+"/in"] || mb[m+"/out"] != ma[m+"/in"] {
			t.Errorf("%s: a sent %d and b took %d; b sent %d and a took %d",
				m, ma[m+"/out"], mb[m+"/in"], mb[m+"/out"], ma[m+"/in"])
		}
	}

	_ = alex.Close()
	_ = pub.Close()
	rp.ended(t)
	ma, mb = readMetrics(t, ra), readMetrics(t, rb)
	if ma[metricShares] != 0 || ma[metricWatchers] != 0 || mb[metricMirrors] != 0 || mb[metricWatchers] != 0 {
		t.Errorf("after the end: a shares %d watchers %d; b mirrors %d watchers %d",
			ma[metricShares], ma[metricWatchers], mb[metricMirrors], mb[metricWatchers])
	}
	if ma[metricBytesIn] != 1000 {
		t.Errorf("a's bytes in fell to %d: a counter never goes down", ma[metricBytesIn])
	}
}
