package processor

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A stopping node ends the detached ops still running, each with the node's
// reason as its error; one that is done is off the list; and a context that
// ended for any other cause keeps its own error.
func TestStopDetached(t *testing.T) {
	pu := &Unit{}
	running, doneRunning := pu.holdDetached(context.Background())
	defer doneRunning()
	finished, doneFinished := pu.holdDetached(context.Background())
	doneFinished()
	doneFinished() // twice is nothing

	if n := pu.StopDetached(ErrNodeStopping); n != 1 {
		t.Fatalf("StopDetached = %d, want the 1 op still running", n)
	}
	select {
	case <-running.Done():
	case <-time.After(time.Second):
		t.Fatal("a running detached op was not stopped")
	}
	if err := stoppedBy(running); !errors.Is(err, ErrNodeStopping) {
		t.Fatalf("a stopped op ends with %v, want the node's reason", err)
	}
	if err := stoppedBy(finished); errors.Is(err, ErrNodeStopping) {
		t.Fatal("an op that was done before the node stopped ends with the node's reason")
	}

	timed, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	<-timed.Done()
	if err := stoppedBy(timed); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("an op that ran out of time ends with %v, want its own error", err)
	}
	if pu.StopDetached(ErrNodeStopping) != 1 {
		t.Fatal("a stopped op is taken off the list by its own release, not by the stop")
	}
	var none *Unit
	if none.StopDetached(ErrNodeStopping) != 0 {
		t.Fatal("a nil Unit is not inert")
	}
}
