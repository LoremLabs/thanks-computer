package ready

import (
	"context"
	"math/rand/v2"
	"sort"
	"time"

	"go.uber.org/zap"
)

// Recovery is how a node gets back what it started without: it starts
// again. Every part keeps the store it was handed at start, so a store that
// becomes reachable later is no use to them; a node that starts again opens
// it with the rest. Watch tells when.
type Recovery struct {
	// Every is how long it waits before asking again whether a part would
	// come up, at first; each time none would, twice as long, to Most.
	// Each wait is spread a quarter either way, so nodes that failed
	// together don't all ask the database at once.
	Every, Most time.Duration
	// Settle and Spread: once a part would come up, the node restarts
	// after Settle and a random part of Spread, so that nodes that
	// recovered together restart one after another. Every part is asked
	// again then, and a node that would gain nothing doesn't restart.
	Settle, Spread time.Duration
	// MinUp: never sooner than this after the node started, so a database
	// that comes and goes can't have a node restart over and over. A
	// supervisor gives up on a process that fails too often (Fly: ten
	// times in five minutes).
	MinUp   time.Duration
	Started time.Time

	Log *zap.Logger
}

// DefaultRecovery is what a node runs with.
func DefaultRecovery(started time.Time, log *zap.Logger) Recovery {
	return Recovery{
		Every: 10 * time.Second, Most: 2 * time.Minute,
		Settle: 10 * time.Second, Spread: 50 * time.Second,
		MinUp: 2 * time.Minute, Started: started, Log: log,
	}
}

// Watch asks each part that is down, and has a probe, whether it would
// come up now, and calls restart once one would and the wait above is
// over, with the names of those that would. It returns then, or when ctx
// ends. It asks one part at a time, so a database that doesn't answer
// holds up only this.
func Watch(ctx context.Context, r Recovery, restart func(recovered []string)) {
	log := r.Log
	if log == nil {
		log = zap.NewNop()
	}
	wait := r.Every
	said := false
	for {
		if !sleep(ctx, spread(wait)) {
			return
		}
		parts := probing()
		if len(parts) == 0 {
			wait = r.Most
			continue
		}
		if !said {
			log.Info("ready: this node started without parts it may get back; it will restart when it can",
				zap.Strings("down", names(parts)))
			said = true
		}
		back := probeAll(ctx, parts)
		if len(back) == 0 {
			wait = min(wait*2, r.Most)
			continue
		}
		delay := r.Settle
		if r.Spread > 0 {
			delay += rand.N(r.Spread)
		}
		if early := r.MinUp - time.Since(r.Started); early > delay {
			delay = early
		}
		log.Warn("ready: what this node started without can be reached again; restarting it, after a wait",
			zap.Strings("back", back), zap.Duration("in", delay))
		if !sleep(ctx, delay) {
			return
		}
		// Asked again: what came back in the meantime comes too, and a
		// node that would gain nothing now stays as it is.
		if back = probeAll(ctx, probing()); len(back) == 0 {
			log.Warn("ready: not restarting: what came back is gone again")
			wait = r.Every
			continue
		}
		restart(back)
		return
	}
}

// probeAll asks each part, in name order, and lists those that would come
// up.
func probeAll(ctx context.Context, parts map[string]Probe) []string {
	var back []string
	for _, name := range names(parts) {
		if ctx.Err() != nil {
			return nil
		}
		if parts[name](ctx) == nil {
			back = append(back, name)
		}
	}
	return back
}

func names(parts map[string]Probe) []string {
	out := make([]string, 0, len(parts))
	for name := range parts {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// spread is d, a quarter either way at random.
func spread(d time.Duration) time.Duration {
	if d < 4 {
		return d
	}
	return d*3/4 + rand.N(d/2)
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
