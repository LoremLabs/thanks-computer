package trace

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// ParseSample reads --trace-sample: comma-separated src=N, each a source
// whose requests are traced whole only one in N.
func ParseSample(s string) (map[string]int, error) {
	every := map[string]int{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		src, n, ok := strings.Cut(part, "=")
		src = strings.TrimSpace(src)
		v, err := strconv.Atoi(strings.TrimSpace(n))
		if !ok || src == "" || err != nil || v < 1 {
			return nil, fmt.Errorf("trace: --trace-sample %q: want src=N, N a whole number from 1", part)
		}
		every[src] = v
	}
	return every, nil
}

// NewSampleSink keeps the requests of the sources in every whole only one
// in N, and whenever one fails. The others keep what summary mode keeps:
// each step, its timing and its status, and the request's, without the
// request's body, the steps' inputs and outputs, or the final payload.
// Their sizes stay. Sources not in every are traced as next traces them.
//
// Only what is recorded changes: the requests run as they would anyway.
// A sampled source's trace reaches next when its request ends, whole or
// not, since only then is it known to have failed.
func NewSampleSink(next Sink, every map[string]int) Sink {
	s := &sampleSink{next: next, every: every, seen: map[string]*atomic.Uint64{}}
	for src := range every {
		s.seen[src] = new(atomic.Uint64)
	}
	return s
}

type sampleSink struct {
	next  Sink
	every map[string]int
	seen  map[string]*atomic.Uint64 // fixed at construction
}

func (s *sampleSink) Begin(info RequestInfo) RequestTracer {
	n := s.every[info.Src]
	if n <= 1 {
		return s.next.Begin(info)
	}
	if (s.seen[info.Src].Add(1)-1)%uint64(n) == 0 {
		return s.next.Begin(info)
	}
	return &heldTrace{next: s.next, info: info}
}

func (s *sampleSink) Close(ctx context.Context) error { return s.next.Close(ctx) }

// heldTrace keeps a request's records until it ends, to pass them on
// whole if it failed, and without their bodies if not.
type heldTrace struct {
	next   Sink
	info   RequestInfo
	mu     sync.Mutex
	recs   []heldRecord
	failed bool
}

type heldRecord struct {
	step  *StepInfo
	event TimelineEvent
}

func (t *heldTrace) Step(info StepInfo) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.recs = append(t.recs, heldRecord{step: &info})
	if info.Status == "error" || info.Error != "" {
		t.failed = true
	}
}

func (t *heldTrace) Event(ev TimelineEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.recs = append(t.recs, heldRecord{event: ev})
}

func (t *heldTrace) End(status, reason string, final []byte) {
	t.mu.Lock()
	recs, whole := t.recs, t.failed || status != "ok"
	t.recs = nil
	t.mu.Unlock()
	info := t.info
	if !whole {
		info.PayloadBytes = sizeOf(info.PayloadBytes, info.Payload)
		info.Payload = nil
		final = nil
	}
	tr := t.next.Begin(info)
	for _, r := range recs {
		if r.step == nil {
			tr.Event(r.event)
			continue
		}
		step := *r.step
		if !whole {
			step.InputBytes = sizeOf(step.InputBytes, step.Input)
			step.OutputBytes = sizeOf(step.OutputBytes, step.Output)
			step.Input, step.Output = nil, nil
		}
		tr.Step(step)
	}
	tr.End(status, reason, final)
}

// sizeOf is a body's original size: as a wrapper below recorded it, else
// its length.
func sizeOf(recorded int, body []byte) int {
	if recorded > 0 {
		return recorded
	}
	return len(body)
}
