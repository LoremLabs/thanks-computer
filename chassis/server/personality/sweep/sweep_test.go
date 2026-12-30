package sweep

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/continuation"
	"github.com/loremlabs/thanks-computer/chassis/continuation/filestore"
	"github.com/loremlabs/thanks-computer/chassis/processor"
)

func harness(t *testing.T, cfg config.Config) (*SweeperController, *continuation.Runs) {
	t.Helper()
	fs, err := filestore.New(t.TempDir())
	if err != nil {
		t.Fatalf("filestore.New: %v", err)
	}
	runs := continuation.NewRuns(fs)
	pu := &processor.Unit{Conf: cfg, Logger: zap.NewNop(), Runs: runs}
	return NewController(context.Background(), pu, nil), runs
}

func mustState(t *testing.T, r *continuation.Runs, id, want string) {
	t.Helper()
	got, err := r.RunState(context.Background(), id)
	if err != nil {
		t.Fatalf("RunState(%s): %v", id, err)
	}
	if got != want {
		t.Fatalf("RunState(%s) = %q, want %q", id, got, want)
	}
}

func TestSweepExpiresAbandonedRun(t *testing.T) {
	ctx := context.Background()
	sc, r := harness(t, config.Config{ContinuationSweepPeriod: 1, ContinuationRetention: 604800, ContinuationStaleResumeAfter: 600})

	id, _, _ := r.CreateRun(ctx, "acme", "boot", "", "boot/0", "", time.Now().Add(-time.Minute))
	if err := r.SuspendStage(ctx, id, "boot/300", "{}", "", []continuation.OpManifestEntry{{Ordinal: 0, Op: "x", Async: true}}); err != nil {
		t.Fatalf("SuspendStage: %v", err)
	}
	mustState(t, r, id, continuation.StateWaiting)

	sc.sweep(ctx)
	mustState(t, r, id, continuation.StateFailed)
	// Idempotent: a second pass changes nothing.
	sc.sweep(ctx)
	mustState(t, r, id, continuation.StateFailed)
}

func TestSweepFailsStaleResumer(t *testing.T) {
	ctx := context.Background()
	// staleResumeAfter=0 ⇒ any existing claim is treated as crashed.
	sc, r := harness(t, config.Config{ContinuationSweepPeriod: 1, ContinuationRetention: 604800, ContinuationStaleResumeAfter: 0})

	id, _, _ := r.CreateRun(ctx, "acme", "boot", "", "boot/0", "", time.Now().Add(time.Hour))
	stage := "boot/300"
	if err := r.SuspendStage(ctx, id, stage, "{}", "", []continuation.OpManifestEntry{{Ordinal: 0, Op: "x", Async: true}}); err != nil {
		t.Fatalf("SuspendStage: %v", err)
	}
	if _, err := r.RecordTerminal(ctx, id, stage, 0, "x", "completed", continuation.TerminalMeta{}, []byte("{}")); err != nil {
		t.Fatalf("RecordTerminal: %v", err)
	}
	mustState(t, r, id, continuation.StateResumable)
	won, err := r.ClaimResume(ctx, id, stage)
	if err != nil || !won {
		t.Fatalf("ClaimResume: won=%v err=%v", won, err)
	}
	time.Sleep(2 * time.Millisecond) // ensure now-claimedAt > 0

	sc.sweep(ctx)
	mustState(t, r, id, continuation.StateFailed)
}

func TestSweepPurgesDeadRun(t *testing.T) {
	ctx := context.Background()
	sc, r := harness(t, config.Config{ContinuationSweepPeriod: 1, ContinuationRetention: 0, ContinuationStaleResumeAfter: 600})

	id, _, _ := r.CreateRun(ctx, "acme", "boot", "", "boot/0", "rid", time.Now().Add(-time.Minute))
	if err := r.WriteResult(ctx, id, []byte(`{"ok":true}`)); err != nil {
		t.Fatalf("WriteResult: %v", err)
	}
	mustState(t, r, id, continuation.StateCompleted)

	sc.sweep(ctx)
	if _, err := r.ReadRunCreated(ctx, id); err != continuation.ErrNotFound {
		t.Fatalf("ReadRunCreated after purge = %v, want ErrNotFound", err)
	}
}

func TestSweepLeavesLiveRun(t *testing.T) {
	ctx := context.Background()
	sc, r := harness(t, config.Config{ContinuationSweepPeriod: 1, ContinuationRetention: 604800, ContinuationStaleResumeAfter: 600})

	id, _, _ := r.CreateRun(ctx, "acme", "boot", "", "boot/0", "", time.Now().Add(time.Hour))
	if err := r.SuspendStage(ctx, id, "boot/300", "{}", "", []continuation.OpManifestEntry{{Ordinal: 0, Op: "x", Async: true}}); err != nil {
		t.Fatalf("SuspendStage: %v", err)
	}

	sc.sweep(ctx)
	mustState(t, r, id, continuation.StateWaiting)
}

func TestDisabledSweeperStartStopNoop(t *testing.T) {
	sc, _ := harness(t, config.Config{ContinuationSweepPeriod: 0})
	if sc.enabled() {
		t.Fatal("enabled() = true with period 0, want false")
	}
	// Must not block or panic when disabled.
	sc.Start()
	sc.Stop()
}

// A stored request body (continuation/body.go) is dropped once its run can
// no longer use it, and never while the run could still resume and read it.
func TestSweepDropsASpentBody(t *testing.T) {
	ctx := context.Background()
	waiting := []continuation.OpManifestEntry{{Ordinal: 0, Op: "x", Async: true}}
	hasBody := func(r *continuation.Runs, id string) bool {
		rc, _, err := r.OpenBody(ctx, id)
		if err != nil {
			return false
		}
		rc.Close()
		return true
	}
	week := config.Config{ContinuationSweepPeriod: 1, ContinuationRetention: 604800, ContinuationStaleResumeAfter: 600}
	none := config.Config{ContinuationSweepPeriod: 1, ContinuationRetention: 0, ContinuationStaleResumeAfter: 600}

	for _, c := range []struct {
		name      string
		cfg       config.Config
		expires   time.Time // zero: a run with no expiry (a promoted continuable)
		finish    bool
		wantBody  bool
		wantState string
	}{
		{"a run that can still resume keeps it", week, time.Now().Add(time.Hour), false, true, continuation.StateWaiting},
		{"a run with no expiry keeps it through the retention", week, time.Time{}, false, true, continuation.StateWaiting},
		{"a finished run", week, time.Now().Add(time.Hour), true, false, continuation.StateCompleted},
		{"a finished run with no expiry, which nothing purges", week, time.Time{}, true, false, continuation.StateCompleted},
		{"a run past its expiry", week, time.Now().Add(-time.Minute), false, false, continuation.StateFailed},
		{"a run with no expiry, kept past the retention", none, time.Time{}, false, false, continuation.StateWaiting},
	} {
		t.Run(c.name, func(t *testing.T) {
			sc, r := harness(t, c.cfg)
			id, _, err := r.CreateRun(ctx, "acme", "site", "", "site/100", "", c.expires)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.StoreBody(ctx, id, strings.NewReader("an upload"), "abc", 9); err != nil {
				t.Fatal(err)
			}
			if err := r.SuspendStage(ctx, id, "site/100", "{}", "", waiting); err != nil {
				t.Fatal(err)
			}
			if c.finish {
				if err := r.WriteResult(ctx, id, []byte(`{}`)); err != nil {
					t.Fatal(err)
				}
			}
			time.Sleep(2 * time.Millisecond) // now is after stored_at
			sc.sweep(ctx)
			sc.sweep(ctx) // and again: nothing more to do
			if got := hasBody(r, id); got != c.wantBody {
				t.Errorf("body held = %v, want %v", got, c.wantBody)
			}
			mustState(t, r, id, c.wantState)
			if _, with, _ := r.ListRuns(ctx); with[id] != c.wantBody {
				t.Errorf("ListRuns says body = %v, want %v", with[id], c.wantBody)
			}
		})
	}
}
