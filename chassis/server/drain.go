package server

import (
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/admission"
	"github.com/loremlabs/thanks-computer/chassis/processor"
)

// drainPollInterval is how often drainBeforeStop re-checks the trackers.
const drainPollInterval = 50 * time.Millisecond

// refusedWhileDraining reports whether a draining node answers a new envelope
// from this inlet with the drain denial instead of running it. Only peers that
// come back on their own are refused: a web client or load balancer goes
// elsewhere on 503 + Retry-After, an MTA requeues on LMTP's 451, a TCP client
// reconnects. Everything else has nobody to retry it — the scheduled inlet,
// for one, marks its row done on any answer — so it runs, and the pollers
// stop claiming new rows while draining instead.
func refusedWhileDraining(src string) bool {
	switch src {
	case "http", "lmtp", "tcp":
		return true
	}
	return false
}

// drainWindUp is the last part of the grace, kept for work that had to be
// told the node is stopping: a third of the grace, eight seconds at most.
// Long enough for a detached op to stop, its run to be taken up again and
// its stack's next scopes to record what happened (a call's stop grace is
// two seconds; a return path is a few writes).
func drainWindUp(grace time.Duration) time.Duration {
	w := grace / 3
	if w > 8*time.Second {
		w = 8 * time.Second
	}
	return w
}

// drainBeforeStop lets in-flight work finish before shutdown cancels the
// context it runs on. It turns the node's drain on — new web requests get 503,
// new LMTP deliveries 451, the schedulers claim nothing new — then waits, up
// to grace, until no tracked work is in flight: the bus loop's requests and
// the processor's detached work (a continuation's tail, a local async op, a
// worker callback's resume). A grace of 0 or an unparsable one skips it all:
// the old cancel-at-once shutdown. Work still running at the deadline is
// cancelled by the caller, as before.
func drainBeforeStop(logger *zap.Logger, grace string, trackers ...*processor.Tracker) {
	drainThenTell(logger, grace, nil, trackers...)
}

// drainThenTell is drainBeforeStop with one thing more. Work that is still
// running when only the wind-up of the grace is left (drainWindUp) will not
// finish by itself: tell is called once, to end it, and the rest of the
// grace is its time to end properly.
//
// Why (2026-12-13): a run that hands off to a continuable op and goes on
// for minutes, an agent's for one, is detached work on a context of its
// own. Shutdown's cancel does not reach it and the process does not wait
// for it past the grace, so every deploy cut such a run where it stood,
// with nothing recorded: its run stayed "waiting" for ever, and the stack
// that started it learned nothing until a lease of its own ran out, half
// an hour later for one tenant. Told, the op ends as an aborted op, the
// run is taken up at its next scope with that error, and the stack records
// it and tries again elsewhere within a minute or two.
func drainThenTell(logger *zap.Logger, grace string, tell func() int, trackers ...*processor.Tracker) {
	d, err := time.ParseDuration(grace)
	if err != nil || d <= 0 {
		return
	}
	admission.SetDraining(true)
	busy := func() int {
		n := 0
		for _, t := range trackers {
			n += t.Count()
		}
		return n
	}
	if busy() == 0 {
		return
	}
	logger.Info("draining in-flight work before shutdown",
		zap.Int("in_flight", busy()), zap.Duration("grace", d))
	deadline := time.Now().Add(d)
	tellAt := deadline.Add(-drainWindUp(d))
	tick := time.NewTicker(drainPollInterval)
	defer tick.Stop()
	for range tick.C {
		n := busy()
		if n == 0 {
			logger.Info("drained")
			return
		}
		if tell != nil && time.Now().After(tellAt) {
			told := tell()
			tell = nil
			logger.Warn("shutdown: detached work still running was stopped, for its run to be taken up",
				zap.Int("in_flight", n), zap.Int("ops_stopped", told),
				zap.Duration("left", time.Until(deadline).Round(time.Millisecond)))
		}
		if time.Now().After(deadline) {
			logger.Warn("shutdown grace expired; cancelling in-flight work",
				zap.Int("in_flight", n), zap.Duration("grace", d))
			return
		}
	}
}
