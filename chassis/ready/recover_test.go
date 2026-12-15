package ready

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// flaky is a part that would come up once told it can.
type flaky struct {
	can   atomic.Bool
	asked atomic.Int32
}

func (f *flaky) probe(context.Context) error {
	f.asked.Add(1)
	if f.can.Load() {
		return nil
	}
	return errors.New("connection refused")
}

func quick(started time.Time) Recovery {
	return Recovery{Every: 10 * time.Millisecond, Most: 40 * time.Millisecond,
		Settle: 50 * time.Millisecond, Spread: 50 * time.Millisecond, Started: started}
}

// watched runs Watch, and reports each restart it asks for.
func watched(t *testing.T, r Recovery) (restarts chan []string, done chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	restarts, done = make(chan []string, 1), make(chan struct{})
	go func() {
		defer close(done)
		Watch(ctx, r, func(back []string) { restarts <- back })
	}()
	return restarts, done
}

// TestWatchRestartsOnceAPartWouldComeUp — nothing happens while the part
// is unreachable; once it is, the node restarts after the settle and
// spread, not before, naming what came back and not what can't.
func TestWatchRestartsOnceAPartWouldComeUp(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	nb, st := &flaky{}, &flaky{}
	Down("notebook store", "dial tcp: i/o timeout", nb.probe)
	Down("state store", "dial tcp: i/o timeout", st.probe)
	Down("cron queue", "unknown queue", nil)
	restarts, done := watched(t, quick(time.Now()))

	time.Sleep(150 * time.Millisecond)
	select {
	case back := <-restarts:
		t.Fatalf("restarted with nothing reachable: %v", back)
	default:
	}
	if nb.asked.Load() < 2 {
		t.Fatalf("asked %d times in 150ms", nb.asked.Load())
	}
	nb.can.Store(true)
	began := time.Now()
	select {
	case back := <-restarts:
		if d := time.Since(began); d < 50*time.Millisecond {
			t.Errorf("restarted %v after the part came back, before the settle", d)
		}
		if !slices.Equal(back, []string{"notebook store"}) {
			t.Errorf("restarted for %v", back)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("never restarted")
	}
	<-done
}

// TestWatchWaitsForMinUp — a node that started moments ago waits out its
// minimum time up before restarting, however soon the part came back.
func TestWatchWaitsForMinUp(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	nb := &flaky{}
	nb.can.Store(true)
	Down("notebook store", "timeout", nb.probe)
	r := quick(time.Now())
	r.MinUp = 400 * time.Millisecond
	restarts, _ := watched(t, r)
	select {
	case <-restarts:
		if up := time.Since(r.Started); up < r.MinUp {
			t.Errorf("restarted %v after start; the minimum is %v", up, r.MinUp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("never restarted")
	}
}

// TestWatchDoesNotRestartForWhatWentAgain — a part that came back and went
// again before the wait was over is no reason to restart; the node keeps
// asking, and restarts once it is back to stay.
func TestWatchDoesNotRestartForWhatWentAgain(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	nb := &flaky{}
	Down("notebook store", "timeout", nb.probe)
	r := quick(time.Now())
	r.Settle, r.Spread = 200*time.Millisecond, 0
	restarts, _ := watched(t, r)
	nb.can.Store(true)
	for nb.asked.Load() == 0 || !nb.can.Load() {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(60 * time.Millisecond) // within the settle
	nb.can.Store(false)
	select {
	case back := <-restarts:
		t.Fatalf("restarted for %v, which had gone again", back)
	case <-time.After(400 * time.Millisecond):
	}
	nb.can.Store(true)
	select {
	case <-restarts:
	case <-time.After(2 * time.Second):
		t.Fatal("never restarted once it was back to stay")
	}
}

// TestWatchWithNothingToGetBack — parts a restart wouldn't bring back are
// never a reason to restart.
func TestWatchWithNothingToGetBack(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	Down("cron queue", "unknown queue", nil)
	Down("dataset cache", "permission denied", nil)
	restarts, _ := watched(t, quick(time.Now()))
	select {
	case back := <-restarts:
		t.Fatalf("restarted for %v", back)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestNodesThatRecoveredTogetherRestartApart — two nodes whose part came
// back at the same moment restart at different times: the spread is
// random per node.
func TestNodesThatRecoveredTogetherRestartApart(t *testing.T) {
	r := quick(time.Now())
	r.Settle, r.Spread = 0, 400*time.Millisecond
	var mu sync.Mutex
	var at []time.Duration
	for range 6 {
		began := time.Now()
		done := make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		parts := map[string]Probe{"notebook store": func(context.Context) error { return nil }}
		// Each node is its own process; here, its own register.
		Reset()
		Down("notebook store", "timeout", parts["notebook store"])
		go Watch(ctx, r, func([]string) {
			mu.Lock()
			at = append(at, time.Since(began))
			mu.Unlock()
			close(done)
		})
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("never restarted")
		}
		cancel()
	}
	Reset()
	slices.Sort(at)
	if at[len(at)-1]-at[0] < 50*time.Millisecond {
		t.Errorf("six nodes restarted within %v of each other: %v", at[len(at)-1]-at[0], at)
	}
}
