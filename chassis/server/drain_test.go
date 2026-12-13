package server

import (
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/admission"
	"github.com/loremlabs/thanks-computer/chassis/processor"
)

func TestRefusedWhileDraining(t *testing.T) {
	for src, want := range map[string]bool{
		"http": true, "lmtp": true, "tcp": true,
		// Nobody retries these, so a draining node runs them.
		"scheduled": false, "cron": false, "source": false, "imap": false,
		"dns": false, "calendar": false, "contacts": false, "": false,
	} {
		if got := refusedWhileDraining(src); got != want {
			t.Errorf("refusedWhileDraining(%q) = %v, want %v", src, got, want)
		}
	}
}

func TestDrainBeforeStopZeroGraceSkips(t *testing.T) {
	t.Cleanup(func() { admission.SetDraining(false) })
	tr := processor.NewTracker()
	defer tr.Begin()() // busy, but a zero grace must not wait for it
	start := time.Now()
	drainBeforeStop(zap.NewNop(), "0", tr)
	if time.Since(start) > 20*time.Millisecond {
		t.Fatal("grace 0 waited")
	}
	if admission.IsDraining() {
		t.Fatal("grace 0 must keep the old shutdown: no drain")
	}
}

func TestDrainBeforeStopIdleReturnsAtOnce(t *testing.T) {
	t.Cleanup(func() { admission.SetDraining(false) })
	start := time.Now()
	drainBeforeStop(zap.NewNop(), "5s", processor.NewTracker(), nil)
	if time.Since(start) > 20*time.Millisecond {
		t.Fatal("an idle node waited")
	}
	if !admission.IsDraining() {
		t.Fatal("drain must be on so nothing new starts")
	}
}

func TestDrainBeforeStopWaitsForWork(t *testing.T) {
	t.Cleanup(func() { admission.SetDraining(false) })
	requests, detached := processor.NewTracker(), processor.NewTracker()
	endReq := requests.Begin()
	endDetached := detached.Begin()
	go func() {
		time.Sleep(60 * time.Millisecond)
		endReq()
		// A request that hands off to detached work: the drain must wait
		// for that too, not return when the request goroutine ends.
		time.Sleep(90 * time.Millisecond)
		endDetached()
	}()
	start := time.Now()
	drainBeforeStop(zap.NewNop(), "5s", requests, detached)
	if el := time.Since(start); el < 140*time.Millisecond || el > 2*time.Second {
		t.Fatalf("drain returned after %v, want once both trackers were idle (~150ms)", el)
	}
}

func TestDrainBeforeStopHonorsGrace(t *testing.T) {
	t.Cleanup(func() { admission.SetDraining(false) })
	tr := processor.NewTracker()
	defer tr.Begin()() // never ends within the grace
	start := time.Now()
	drainBeforeStop(zap.NewNop(), "120ms", tr)
	if el := time.Since(start); el < 120*time.Millisecond || el > time.Second {
		t.Fatalf("drain returned after %v, want the 120ms grace", el)
	}
}

// Work that is still running when only the wind-up of the grace is left is
// told once, and the rest of the grace is its time to end: a run told in
// time ends inside the grace and the drain returns then, not at the deadline.
func TestDrainTellsWorkThatWillNotFinish(t *testing.T) {
	t.Cleanup(func() { admission.SetDraining(false) })
	tr := processor.NewTracker()
	end := tr.Begin()
	told := 0
	tell := func() int {
		told++
		// The work ends properly once told: a detached op stops, its run is
		// taken up and its stack records what happened.
		go func() {
			time.Sleep(40 * time.Millisecond)
			end()
		}()
		return 1
	}
	start := time.Now()
	drainThenTell(zap.NewNop(), "600ms", tell, tr)
	el := time.Since(start)
	if told != 1 {
		t.Fatalf("told %d times, want once", told)
	}
	// Told at 600 − 200 = 400 ms; ended 40 ms later.
	if el < 400*time.Millisecond || el > 580*time.Millisecond {
		t.Fatalf("drain returned after %v, want soon after the work was told at ~400ms, inside the 600ms grace", el)
	}
}

// Work that finishes by itself is never told.
func TestDrainDoesNotTellWorkThatFinishes(t *testing.T) {
	t.Cleanup(func() { admission.SetDraining(false) })
	tr := processor.NewTracker()
	end := tr.Begin()
	go func() {
		time.Sleep(60 * time.Millisecond)
		end()
	}()
	told := 0
	drainThenTell(zap.NewNop(), "600ms", func() int { told++; return 0 }, tr)
	if told != 0 {
		t.Fatalf("work that finished in time was told the node is stopping")
	}
}

// The wind-up is a third of the grace and eight seconds at most.
func TestDrainWindUp(t *testing.T) {
	for _, c := range []struct{ grace, want time.Duration }{
		{25 * time.Second, 8 * time.Second},
		{60 * time.Second, 8 * time.Second},
		{6 * time.Second, 2 * time.Second},
		{600 * time.Millisecond, 200 * time.Millisecond},
	} {
		if got := drainWindUp(c.grace); got != c.want {
			t.Errorf("drainWindUp(%v) = %v, want %v", c.grace, got, c.want)
		}
	}
}
