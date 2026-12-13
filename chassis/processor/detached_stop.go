package processor

import (
	"context"
	"errors"
	"sync"
)

// ErrNodeStopping is why a detached op was stopped by a node that is
// shutting down (StopDetached). It is the op's failure, not the run's end:
// the run is taken up at its next scope with this as the op's error, so the
// stack that started the work records it and can start it again elsewhere.
// The code leads the message so a stack can tell it from any other failure.
var ErrNodeStopping = errors.New("txco_node_stopping: this node is stopping, and the work was not finished")

// detachedStops is the detached ops running on this node now, each by the
// func that stops it. A detached op (a promoted continuable op, a local
// async op) runs on a context of its own that the server's shutdown cancel
// does not reach, so the node needs its own way to stop them.
type detachedStops struct {
	mu   sync.Mutex
	next int
	m    map[int]context.CancelCauseFunc
}

// holdDetached makes ctx stoppable by StopDetached and returns the func
// that takes it off the list (call it when the op is done).
func (pu *Unit) holdDetached(ctx context.Context) (context.Context, func()) {
	ctx, stop := context.WithCancelCause(ctx)
	d := &pu.detached
	d.mu.Lock()
	if d.m == nil {
		d.m = make(map[int]context.CancelCauseFunc)
	}
	d.next++
	id := d.next
	d.m[id] = stop
	d.mu.Unlock()
	return ctx, func() {
		d.mu.Lock()
		delete(d.m, id)
		d.mu.Unlock()
		stop(nil)
	}
}

// StopDetached stops every detached op running on this node, with cause as
// each one's error, and reports how many. For a node that is stopping: an
// op that will not finish before the process exits is ended while there is
// still time for its run to be taken up and for its stack's next scopes to
// record what happened. A process that simply exits leaves the run waiting
// for an op that no longer exists, and its stack none the wiser.
//
// Not an abort (LiveRuns.Abort): an abort ends the run, and anything that
// then attaches to it is cancelled at once, the taking-up included.
func (pu *Unit) StopDetached(cause error) int {
	if pu == nil {
		return 0
	}
	d := &pu.detached
	d.mu.Lock()
	stops := make([]context.CancelCauseFunc, 0, len(d.m))
	for _, stop := range d.m {
		stops = append(stops, stop)
	}
	d.mu.Unlock()
	for _, stop := range stops {
		stop(cause)
	}
	return len(stops)
}

// stoppedBy is the error a detached op that was stopped ends with: the
// node's reason when the node stopped it, else the context's own.
func stoppedBy(ctx context.Context) error {
	if c := context.Cause(ctx); errors.Is(c, ErrNodeStopping) {
		return c
	}
	return ctx.Err()
}
