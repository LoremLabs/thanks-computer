package processor

import (
	"context"
	"errors"
	"fmt"
	"io"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/continuation"
	"github.com/loremlabs/thanks-computer/chassis/webbody"
)

// A run's request body across a suspend.
//
// A large request body is a file on the node that took the request, reached
// through the run's context (chassis/webbody). A suspended run can resume on
// any node, and its handler — the file's first holder — returns as soon as
// the 202 is out. So:
//
//	No stage is suspended while its envelope names a body that is not in
//	shared storage.
//
// suspendStage is the one way a stage is suspended, and it enforces that:
// the body is copied into the continuation store beside the run first, and a
// suspend that cannot copy it fails — the request answers an error, never a
// 202 for a run that would resume without its upload. resumeContext then
// gives the resumed run a handle that reads the stored copy.
//
// Work that leaves the request without suspending it (a continuable op from
// its first moment, a local async or deferred op) carries the handle and
// holds its own reference to the file (detachedOpContext).

// errBodyNotHeld: the envelope names a body this context cannot reach. Every
// frame that can suspend carries its run's body, so this is a path that
// dropped it; the suspend fails here and the path is found, where a silent
// success would surface as an upload lost on another node.
var errBodyNotHeld = errors.New("suspend: the run's envelope names a request body its context does not hold")

// suspendStage stores the run's request body, when its envelope names one,
// then writes the stage's suspend record.
func (pu *Unit) suspendStage(ctx context.Context, runID, stage, scopeEnvelope, stackVersionID string, manifest []continuation.OpManifestEntry) error {
	if err := pu.keepBody(ctx, runID, scopeEnvelope); err != nil {
		// The run was created to be suspended and will not be: say so in
		// its record, so it reads as failed, not as waiting for ever.
		_ = pu.Runs.FailRun(context.WithoutCancel(ctx), runID, "body-not-kept")
		_ = pu.Runs.AppendEvent(context.WithoutCancel(ctx), runID, "run.failed",
			map[string]any{"stage": stage, "reason": err.Error()})
		return err
	}
	return pu.Runs.SuspendStage(ctx, runID, stage, scopeEnvelope, stackVersionID, manifest)
}

// keepBody copies the body the envelope names into the continuation store,
// once per run. Nothing to do for an envelope that names none: the request
// had no large body, or a rule deleted the reference and so the claim on it.
func (pu *Unit) keepBody(ctx context.Context, runID, envelope string) error {
	ref, ok := webbody.RefFrom(envelope)
	if !ok {
		return nil
	}
	b := webbody.For(ctx, envelope)
	if b == nil {
		return errBodyNotHeld
	}
	if b.IsStored() {
		return nil
	}
	rc, err := b.Open(ctx)
	if err != nil {
		return fmt.Errorf("suspend: the request's body could not be read: %w", err)
	}
	defer rc.Close()
	if err := pu.Runs.StoreBody(ctx, runID, rc, ref.SHA256, ref.Size); err != nil {
		return fmt.Errorf("suspend: the request's body could not be stored: %w", err)
	}
	b.MarkStored(pu.storedBody(runID))
	_ = pu.Runs.AppendEvent(ctx, runID, "body.stored", map[string]any{"size": ref.Size, "sha256": ref.SHA256})
	return nil
}

// storedBody reads a run's body from the continuation store.
func (pu *Unit) storedBody(runID string) webbody.Opener {
	return func(ctx context.Context) (io.ReadCloser, error) {
		rc, _, err := pu.Runs.OpenBody(ctx, runID)
		if errors.Is(err, continuation.ErrNotFound) {
			return nil, webbody.ErrGone
		}
		return rc, err
	}
}

// withStoredBody gives a resumed run its request body: a handle on the copy
// its suspend stored, when the envelope it suspended with names one. The
// reference is read from that chassis-stamped envelope, never from merged
// worker output.
func (pu *Unit) withStoredBody(ctx context.Context, scopeEnvelope, runID string) context.Context {
	ref, ok := webbody.RefFrom(scopeEnvelope)
	if !ok || runID == "" || pu.Runs == nil {
		return ctx
	}
	return webbody.With(ctx, webbody.Stored(ref, pu.storedBody(runID)))
}

// dropBody removes a finished run's stored body. scopeEnvelope is the one
// the resumed stage suspended with: only a run that suspended naming a body
// asks the store. One that deleted its reference before a later suspend is
// found by the sweeper instead.
func (pu *Unit) dropBody(ctx context.Context, runID, scopeEnvelope string) {
	if _, ok := webbody.RefFrom(scopeEnvelope); !ok || runID == "" {
		return
	}
	// The run is over; its own context may be too.
	if err := pu.Runs.DropBody(context.WithoutCancel(ctx), runID); err != nil {
		pu.Logger.Warn("stored request body not dropped; the sweeper will",
			zap.String("run", runID), zap.Error(err))
	}
}

// carryBody hands detached work the request's body and a reference of its
// own to the file, released by the returned func when that work is done.
func carryBody(dctx, ctx context.Context) (context.Context, func()) {
	b := webbody.From(ctx)
	if b == nil {
		return dctx, func() {}
	}
	b.Retain()
	return webbody.With(dctx, b), b.Release
}
