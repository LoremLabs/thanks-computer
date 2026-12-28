package server

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"github.com/loremlabs/thanks-computer/chassis/filecas"
	"github.com/loremlabs/thanks-computer/chassis/server/static"
)

const (
	// staticWarmConcurrency is low on purpose: visitors use the same store.
	staticWarmConcurrency = 8
	// staticWarmPerStack bounds one stack's share of a pass.
	staticWarmPerStack = 10_000
	// staticWarmFailures ends a pass: the store is having trouble, and the
	// next reload tries again.
	staticWarmFailures = 20
)

// staticWarmer fetches the active versions' public files into the file
// store's disk cache, so the first visitor after a deploy, a rollback or a
// restart does not wait for the remote store. Every index rebuild starts a
// pass; files already on disk cost it a map lookup. Files no request can name
// (FILES/_…) are left to their first read: a catalogue may hold hundreds of
// thousands. nil without a disk cache; a nil warmer's kick does nothing.
type staticWarmer struct {
	index  *static.Index
	store  filecas.Store
	budget int64 // bytes one pass may cover
	log    *zap.Logger
	wake   chan struct{}
	big    sync.Map // hashes the cache will not keep: fetched once, not every pass
}

func newStaticWarmer(ix *static.Index, store filecas.Store, log *zap.Logger) *staticWarmer {
	if store == nil {
		return nil
	}
	budget := filecas.DiskCacheBudget(store)
	if budget <= 0 {
		return nil
	}
	// Half the cache, so warming never pushes out all that visitors read.
	return &staticWarmer{index: ix, store: store, budget: budget / 2, log: log, wake: make(chan struct{}, 1)}
}

// kick asks for a pass. It never blocks: it is called while the reload holds
// the lock every request takes.
func (w *staticWarmer) kick() {
	if w == nil {
		return
	}
	select {
	case w.wake <- struct{}{}:
	default: // one is already waiting, and will see this index
	}
}

func (w *staticWarmer) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
			w.pass(ctx)
		}
	}
}

// pass warms one snapshot of the index, and gives way to a newer one.
func (w *staticWarmer) pass(ctx context.Context) {
	start := time.Now()
	var covered, fetchedBytes, fetched, failed atomic.Int64
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(staticWarmConcurrency)
	for _, hash := range w.index.PublicHashes(staticWarmPerStack) {
		if gctx.Err() != nil || len(w.wake) > 0 || covered.Load() >= w.budget || failed.Load() >= staticWarmFailures {
			break
		}
		if _, skip := w.big.Load(hash); skip {
			continue
		}
		g.Go(func() error {
			n, did, err := filecas.Warm(gctx, w.store, hash)
			switch {
			case err == nil:
				covered.Add(n)
				if did {
					fetched.Add(1)
					fetchedBytes.Add(n)
				}
			case errors.Is(err, filecas.ErrTooLarge):
				w.big.Store(hash, struct{}{})
			case !errors.Is(err, filecas.ErrNotFound) && gctx.Err() == nil:
				failed.Add(1)
			}
			return nil
		})
	}
	_ = g.Wait()
	if fetched.Load() > 0 || failed.Load() > 0 {
		w.log.Info("static files warmed",
			zap.Int64("fetched", fetched.Load()), zap.Int64("bytes", fetchedBytes.Load()),
			zap.Int64("failed", failed.Load()), zap.Duration("took", time.Since(start)))
	}
}
