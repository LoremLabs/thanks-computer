package trace

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"
)

// recSink keeps what it is given, by rid.
type recSink struct {
	mu     sync.Mutex
	traces map[string]*recTrace
	order  []string
}

type recTrace struct {
	info          RequestInfo
	steps         []StepInfo
	events        []TimelineEvent
	status, final string
	ended         bool
}

func (s *recSink) Begin(info RequestInfo) RequestTracer {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.traces == nil {
		s.traces = map[string]*recTrace{}
	}
	t := &recTrace{info: info}
	s.traces[info.RID] = t
	s.order = append(s.order, info.RID)
	return &recTracer{s: s, t: t}
}

func (s *recSink) Close(context.Context) error { return nil }

type recTracer struct {
	s *recSink
	t *recTrace
}

func (r *recTracer) Step(info StepInfo) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	r.t.steps = append(r.t.steps, info)
}

func (r *recTracer) Event(ev TimelineEvent) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	r.t.events = append(r.t.events, ev)
}

func (r *recTracer) End(status, _ string, final []byte) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	r.t.status, r.t.final, r.t.ended = status, string(final), true
}

// run traces one request: two steps, the second failing if fail, and the
// usage event.
func run(s Sink, src, rid string, fail bool) {
	t := s.Begin(RequestInfo{RID: rid, Src: src, Payload: []byte(`{"text":"secret words"}`), StartedAt: time.Now()})
	t.Step(StepInfo{Name: "first", Status: "ok", Input: []byte(`{"a":1}`), Output: []byte(`{"b":22}`)})
	second := StepInfo{Name: "second", Status: "ok", Input: []byte(`{"c":333}`), Output: []byte(`{}`)}
	if fail {
		second.Status, second.Error = "error", "it broke"
	}
	t.Step(second)
	EmitUsage(t, 7, 9, "t1")
	t.End("ok", "", []byte(`{"out":"final words"}`))
}

func TestParseSample(t *testing.T) {
	got, err := ParseSample(" irc=100, web=1 ,")
	if err != nil || got["irc"] != 100 || got["web"] != 1 || len(got) != 2 {
		t.Fatalf("ParseSample = %v, %v", got, err)
	}
	for _, bad := range []string{"irc", "irc=0", "irc=-3", "=5", "irc=x"} {
		if _, err := ParseSample(bad); err == nil {
			t.Errorf("ParseSample(%q) took it", bad)
		}
	}
}

// One in N of a sampled source is kept whole, the first among them; the
// rest keep every step, event and status, and the sizes of their bodies,
// but not the bodies.
func TestSampleKeepsOneInNWhole(t *testing.T) {
	rec := &recSink{}
	s := NewSampleSink(rec, map[string]int{"irc": 3})
	for i := range 6 {
		run(s, "irc", "r"+strconv.Itoa(i), false)
	}
	for i, rid := range rec.order {
		tr := rec.traces[rid]
		whole := i%3 == 0
		if !tr.ended || tr.status != "ok" || len(tr.steps) != 2 || len(tr.events) != 1 {
			t.Fatalf("%s: %+v", rid, tr)
		}
		if whole {
			if string(tr.info.Payload) == "" || string(tr.steps[0].Input) == "" || tr.final == "" {
				t.Errorf("%s should be whole: %+v", rid, tr)
			}
			continue
		}
		if tr.info.Payload != nil || tr.final != "" {
			t.Errorf("%s kept the request's bodies", rid)
		}
		if tr.info.PayloadBytes != len(`{"text":"secret words"}`) {
			t.Errorf("%s: payload size %d", rid, tr.info.PayloadBytes)
		}
		for _, st := range tr.steps {
			if st.Input != nil || st.Output != nil {
				t.Errorf("%s/%s kept a step's bodies", rid, st.Name)
			}
		}
		if tr.steps[0].InputBytes != 7 || tr.steps[0].OutputBytes != 8 || tr.steps[1].InputBytes != 9 {
			t.Errorf("%s: step sizes %+v", rid, tr.steps)
		}
	}
}

// A failure is kept whole, whether a step failed or the request did.
func TestSampleKeepsFailuresWhole(t *testing.T) {
	rec := &recSink{}
	s := NewSampleSink(rec, map[string]int{"irc": 1000})
	run(s, "irc", "first", false) // the first is whole anyway
	run(s, "irc", "step-failed", true)
	tr := s.Begin(RequestInfo{RID: "request-failed", Src: "irc", Payload: []byte(`{}`)})
	tr.Step(StepInfo{Name: "x", Status: "ok", Input: []byte(`{"i":1}`)})
	tr.End("error", "halted", []byte(`{"f":1}`))
	run(s, "irc", "fine", false)

	for rid, whole := range map[string]bool{"step-failed": true, "request-failed": true, "fine": false} {
		got := rec.traces[rid]
		if (got.steps[0].Input != nil) != whole || (got.final != "") != whole {
			t.Errorf("%s: whole %v, but %+v", rid, whole, got)
		}
	}
}

// Other sources are passed straight through, as they happen.
func TestSampleLeavesOtherSourcesAlone(t *testing.T) {
	rec := &recSink{}
	s := NewSampleSink(rec, map[string]int{"irc": 2})
	tr := s.Begin(RequestInfo{RID: "w", Src: "web", Payload: []byte(`{}`)})
	if _, ok := rec.traces["w"]; !ok {
		t.Fatal("a web request's trace waited for its end")
	}
	tr.End("ok", "", []byte(`{"x":1}`))
	run(s, "web", "w2", false)
	run(s, "web", "w3", false)
	for _, rid := range []string{"w2", "w3"} {
		if rec.traces[rid].final == "" || rec.traces[rid].steps[0].Input == nil {
			t.Errorf("%s was sampled", rid)
		}
	}
}
