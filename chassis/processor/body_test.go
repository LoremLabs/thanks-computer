package processor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/continuation"
	"github.com/loremlabs/thanks-computer/chassis/continuation/filestore"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/webbody"
)

// A run's request body across a suspend (body.go). The rule under test: no
// run is suspended while its envelope names a body that is not in shared
// storage — so a run resumed anywhere, after the node that took the upload
// is gone, still reads it.

// bodyNode is one chassis node: its own processor, sharing a continuation
// store with the others as prod's nodes share a bucket.
func bodyNode(t *testing.T, store continuation.Store) *Unit {
	t.Helper()
	pu, _ := newTestUnit(t)
	pu.Runs = continuation.NewRuns(store)
	if _, err := pu.Dbc.Db.Exec(
		`INSERT INTO tenants (tenant_id, slug, name, created_at) VALUES ('tnt_acme','acme','acme','')`); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	// txco://read-body[-again] is what drive/put from_body does to find the
	// bytes: the reference from the op's input, the handle from the context.
	for name, key := range map[string]string{"txco://read-body": "read", "txco://read-body-again": "again"} {
		key := key
		pu.Handle([]byte(name), event.OpsHandlerFunc(
			func(ctx context.Context, _ string, in, _ []byte) (event.Payload, error) {
				fail := func(why string) (event.Payload, error) {
					return event.Payload{Raw: fmt.Sprintf(`{%q:{"error":%q}}`, key, why), Type: event.JSON}, nil
				}
				if _, ok := webbody.RefFrom(string(in)); !ok {
					if webbody.From(ctx) != nil {
						return fail("no reference, but a body in reach")
					}
					return fail("no reference")
				}
				b := webbody.For(ctx, string(in))
				if b == nil {
					return fail("not held")
				}
				rc, err := b.Open(ctx)
				if err != nil {
					return fail(err.Error())
				}
				defer rc.Close()
				h := sha256.New()
				n, err := io.Copy(h, rc)
				if err != nil {
					return fail(err.Error())
				}
				return event.Payload{Type: event.JSON,
					Raw: fmt.Sprintf(`{%q:{"n":%d,"sha256":%q}}`, key, n, hex.EncodeToString(h.Sum(nil)))}, nil
			}))
	}
	return pu
}

func bodyOp(t *testing.T, pu *Unit, stack string, scope int, name, rule string) {
	t.Helper()
	if _, err := pu.Dbc.Db.Exec(
		`INSERT INTO ops (tenant_id, stack, scope, name, txcl, mock_req, mock_res) VALUES ('tnt_acme', ?, ?, ?, ?, '', '')`,
		stack, scope, name, rule); err != nil {
		t.Fatalf("seed %s/%d: %v", stack, scope, err)
	}
}

// upload spools a body as the web head does and returns the request's
// context and envelope. release is the web handler letting go of the file
// as it answers; a test that never gets that far lets go at its end.
func upload(t *testing.T, content []byte) (ctx context.Context, envelope string, b *webbody.Body, release func()) {
	t.Helper()
	b, err := webbody.Spool(context.Background(), bytes.NewReader(content), 0)
	if err != nil {
		t.Fatal(err)
	}
	ref := b.Ref()
	envelope = fmt.Sprintf(`{"_txc":{"tenant":"acme","src":"http","web":{"req":{"body_ref":{"size":%d,"sha256":%q},"body_size":%d}}}}`,
		ref.Size, ref.SHA256, ref.Size)
	var once sync.Once
	release = func() { once.Do(b.Release) }
	t.Cleanup(release)
	return webbody.With(context.Background(), b), envelope, b, release
}

func spoolFiles(t *testing.T) int {
	t.Helper()
	es, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range es {
		if strings.HasPrefix(e.Name(), "txco-webbody-") {
			n++
		}
	}
	return n
}

func storedBody(t *testing.T, pu *Unit, runID string) ([]byte, error) {
	t.Helper()
	rc, _, err := pu.Runs.OpenBody(context.Background(), runID)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func waitState(t *testing.T, pu *Unit, runID, want string) {
	t.Helper()
	var st string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if st, _ = pu.Runs.RunState(context.Background(), runID); st == want {
			return
		}
	}
	t.Fatalf("run state = %q, want %q", st, want)
}

// completeAsync is the worker's callback for the run's one waiting async op,
// then the resume, on the node `on`.
func completeAsync(t *testing.T, on *Unit, opc string) (runID string) {
	t.Helper()
	ctx := context.Background()
	lk, err := on.Runs.ResolveOpContinuation(ctx, opc)
	if err != nil {
		t.Fatalf("ResolveOpContinuation: %v", err)
	}
	if _, err := on.Runs.RecordTerminal(ctx, lk.RunID, lk.Stage, lk.Ordinal, lk.Op, "completed",
		continuation.TerminalMeta{}, []byte(`{"scanned":true}`)); err != nil {
		t.Fatalf("RecordTerminal: %v", err)
	}
	if won, _ := on.Runs.ClaimResume(ctx, lk.RunID, lk.Stage); !won {
		t.Fatal("ClaimResume should win")
	}
	if err := on.Resume(ctx, lk.RunID, lk.Stage); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	return lk.RunID
}

// The case the design exists for. A request uploads a file; the stack waits
// on an async op (a virus scan, say) before storing it; the node that took
// the upload goes away; another node resumes the run and reads the file.
func TestSuspendedRunKeepsItsBodyOnAnotherNode(t *testing.T) {
	shared, err := filestore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	first, second := bodyNode(t, shared), bodyNode(t, shared)
	stub := newAsyncStub(t)
	for _, pu := range []*Unit{first, second} {
		bodyOp(t, pu, "site", 100, "scan", `EXEC "`+stub.srv.URL+`" WITH mode = "async"`)
		bodyOp(t, pu, "site", 200, "keep", `EXEC "txco://read-body"`)
	}
	content := bytes.Repeat([]byte("an upload that outlives its node\n"), 9000) // 297 kB
	before := spoolFiles(t)
	ctx, envelope, held, release := upload(t, content)
	ref := held.Ref()

	resCh := make(chan event.Payload, 1)
	go func() { _ = first.Run(ctx, envelope, "site/100", resCh) }()
	rcid, _ := waitFor202(t, resCh)
	runID := resolveRunIDFromRcid(t, first, rcid)

	// Suspended: the body is in the store, whole, beside the run.
	got, err := storedBody(t, second, runID)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("the suspended run's body in the store: %d bytes, err %v; want %d", len(got), err, len(content))
	}
	if info, ok, _ := second.Runs.ReadBodyInfo(context.Background(), runID); !ok || info.SHA256 != ref.SHA256 || info.Size != ref.Size {
		t.Fatalf("body record = %+v, %v", info, ok)
	}
	// The envelope that was stored still carries the reference, not bytes.
	ss, _, _ := second.Runs.CurrentStage(context.Background(), runID)
	if r, ok := webbody.RefFrom(ss.ScopeEnvelope); !ok || r != ref {
		t.Fatalf("suspended envelope's reference = %+v, %v", r, ok)
	}

	// The first node is gone: its handler answered, and its disk with it.
	release()
	if n := spoolFiles(t); n != before {
		t.Fatalf("%d spool files still on the first node", n-before)
	}

	opc, _, _, _ := stub.captured()
	completeAsync(t, second, opc)
	res, ok, _ := second.Runs.ReadResult(context.Background(), runID)
	if !ok {
		t.Fatal("no result")
	}
	if gjson.GetBytes(res, "read.sha256").String() != ref.SHA256 || gjson.GetBytes(res, "read.n").Int() != ref.Size {
		t.Fatalf("the resumed run did not read its body: %s", gjson.GetBytes(res, "read").Raw)
	}
	// Over: the stored copy went with the run.
	if _, err := storedBody(t, second, runID); !errors.Is(err, continuation.ErrNotFound) {
		t.Fatalf("stored body after the run ended: err = %v", err)
	}
}

// failingBodies refuses to store a body, as a full or unreachable store would.
type failingBodies struct{ continuation.Store }

func (f failingBodies) Create(ctx context.Context, key string, r io.Reader, m continuation.Meta) (continuation.Ref, error) {
	if strings.HasSuffix(key, "/body") {
		return continuation.Ref{}, errors.New("store: no space")
	}
	return f.Store.Create(ctx, key, r, m)
}

func stagesSuspended(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Name() == "stage-suspended.json" {
			n++
		}
		return nil
	})
	return n
}

// A suspend that cannot keep the body does not happen: no 202, and no
// suspended stage for anything to resume.
func TestSuspendFailsWhenTheBodyCannotBeKept(t *testing.T) {
	for name, c := range map[string]struct {
		store func(continuation.Store) continuation.Store
		ctx   func(context.Context) context.Context
		want  string
	}{
		"the store refuses it": {
			store: func(s continuation.Store) continuation.Store { return failingBodies{s} },
			ctx:   func(ctx context.Context) context.Context { return ctx },
			want:  "could not be stored",
		},
		"the context lost it": {
			store: func(s continuation.Store) continuation.Store { return s },
			ctx:   func(context.Context) context.Context { return context.Background() },
			want:  "does not hold",
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fs, err := filestore.New(dir)
			if err != nil {
				t.Fatal(err)
			}
			pu := bodyNode(t, c.store(fs))
			stub := newAsyncStub(t)
			bodyOp(t, pu, "site", 100, "scan", `EXEC "`+stub.srv.URL+`" WITH mode = "async"`)
			ctx, envelope, _, _ := upload(t, []byte("an upload"))

			resCh := make(chan event.Payload, 1)
			err = pu.Run(c.ctx(ctx), envelope, "site/100", resCh)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Run error = %v, want one saying %q", err, c.want)
			}
			select {
			case p := <-resCh:
				if gjson.Get(p.Raw, "_txc.web.res.status").Int() == 202 {
					t.Fatalf("answered 202 for a run that cannot resume: %s", p.Raw)
				}
			default:
			}
			if n := stagesSuspended(t, dir); n != 0 {
				t.Fatalf("%d stages suspended", n)
			}
			if opc, _, _, _ := stub.captured(); opc != "" {
				t.Fatal("the async op was dispatched")
			}
		})
	}
}

// A run that says it no longer wants the body (it deleted the reference)
// suspends without storing anything, and reads none afterwards.
func TestSuspendStoresNothingOnceTheReferenceIsDeleted(t *testing.T) {
	fs, err := filestore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pu := bodyNode(t, fs)
	stub := newAsyncStub(t)
	bodyOp(t, pu, "site", 50, "done-with-it", `EMIT @delete = "@web.req.body_ref"`)
	bodyOp(t, pu, "site", 100, "scan", `EXEC "`+stub.srv.URL+`" WITH mode = "async"`)
	bodyOp(t, pu, "site", 200, "keep", `EXEC "txco://read-body"`)
	ctx, envelope, _, _ := upload(t, []byte("not wanted"))

	resCh := make(chan event.Payload, 1)
	go func() { _ = pu.Run(ctx, envelope, "site/50", resCh) }()
	rcid, _ := waitFor202(t, resCh)
	runID := resolveRunIDFromRcid(t, pu, rcid)
	if _, err := storedBody(t, pu, runID); !errors.Is(err, continuation.ErrNotFound) {
		t.Fatalf("a body was stored for a run that deleted its reference: err = %v", err)
	}
	opc, _, _, _ := stub.captured()
	completeAsync(t, pu, opc)
	res, _, _ := pu.Runs.ReadResult(context.Background(), runID)
	if got := gjson.GetBytes(res, "read.error").String(); got != "no reference" {
		t.Fatalf("after the resume: %s", gjson.GetBytes(res, "read").Raw)
	}
}

// A run that suspends twice stores its body once, and reads it after each.
func TestBodySurvivesASecondSuspend(t *testing.T) {
	shared, err := filestore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	first, second, third := bodyNode(t, shared), bodyNode(t, shared), bodyNode(t, shared)
	scan, check := newAsyncStub(t), newAsyncStub(t)
	for _, pu := range []*Unit{first, second, third} {
		bodyOp(t, pu, "site", 100, "scan", `EXEC "`+scan.srv.URL+`" WITH mode = "async"`)
		bodyOp(t, pu, "site", 200, "peek", `EXEC "txco://read-body"`)
		bodyOp(t, pu, "site", 300, "check", `EXEC "`+check.srv.URL+`" WITH mode = "async"`)
		bodyOp(t, pu, "site", 400, "keep", `EXEC "txco://read-body-again"`)
	}
	content := bytes.Repeat([]byte("twice suspended\n"), 5000)
	ctx, envelope, held, release := upload(t, content)
	ref := held.Ref()

	resCh := make(chan event.Payload, 1)
	go func() { _ = first.Run(ctx, envelope, "site/100", resCh) }()
	rcid, _ := waitFor202(t, resCh)
	runID := resolveRunIDFromRcid(t, first, rcid)
	release() // the first node is gone

	opc, _, _, _ := scan.captured()
	completeAsync(t, second, opc) // runs 200, suspends again at 300
	waitState(t, second, runID, continuation.StateWaiting)
	if got, err := storedBody(t, third, runID); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("between the suspends the store holds %d bytes, err %v", len(got), err)
	}

	opc, _, _, _ = check.captured()
	completeAsync(t, third, opc)
	res, ok, _ := third.Runs.ReadResult(context.Background(), runID)
	if !ok {
		t.Fatal("no result")
	}
	for _, key := range []string{"read", "again"} {
		if gjson.GetBytes(res, key+".sha256").String() != ref.SHA256 {
			t.Errorf("%s = %s", key, gjson.GetBytes(res, key).Raw)
		}
	}
	if _, err := storedBody(t, third, runID); !errors.Is(err, continuation.ErrNotFound) {
		t.Fatalf("stored body after the run ended: err = %v", err)
	}
}

// A continuable op runs on a context of its own from its first moment, and
// may still be reading when the handler has answered and let go of the file.
func TestContinuableOpReadsTheBody(t *testing.T) {
	content := bytes.Repeat([]byte("read by a detached op\n"), 4000)
	sum := sha256.Sum256(content)
	want := hex.EncodeToString(sum[:])

	t.Run("in time", func(t *testing.T) {
		fs, _ := filestore.New(t.TempDir())
		pu := bodyNode(t, fs)
		bodyOp(t, pu, "site", 100, "keep", `EXEC "txco://read-body" WITH mode = "continuable", continue_after = "2s", timeout = "5s"`)
		ctx, envelope, _, _ := upload(t, content)
		resCh := make(chan event.Payload, 1)
		go func() { _ = pu.Run(ctx, envelope, "site/100", resCh) }()
		select {
		case p := <-resCh:
			if gjson.Get(p.Raw, "read.sha256").String() != want {
				t.Fatalf("answer = %s", p.Raw)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no answer")
		}
	})

	t.Run("promoted", func(t *testing.T) {
		fs, _ := filestore.New(t.TempDir())
		pu := bodyNode(t, fs)
		proceed := make(chan struct{})
		pu.Handle([]byte("txco://slow-keep"), event.OpsHandlerFunc(
			func(ctx context.Context, _ string, in, _ []byte) (event.Payload, error) {
				// Still working when the client has its 202 and the handler
				// has returned.
				select {
				case <-proceed:
				case <-ctx.Done():
					return event.Payload{Raw: `{"slow":{"error":"cancelled"}}`, Type: event.JSON}, nil
				}
				b := webbody.For(ctx, string(in))
				if b == nil {
					return event.Payload{Raw: `{"slow":{"error":"not held"}}`, Type: event.JSON}, nil
				}
				rc, err := b.Open(ctx)
				if err != nil {
					return event.Payload{Raw: fmt.Sprintf(`{"slow":{"error":%q}}`, err.Error()), Type: event.JSON}, nil
				}
				defer rc.Close()
				h := sha256.New()
				_, _ = io.Copy(h, rc)
				return event.Payload{Raw: fmt.Sprintf(`{"slow":{"sha256":%q}}`, hex.EncodeToString(h.Sum(nil))), Type: event.JSON}, nil
			}))
		bodyOp(t, pu, "site", 100, "keep", `EXEC "txco://slow-keep" WITH mode = "continuable", continue_after = "50ms", timeout = "5s"`)
		bodyOp(t, pu, "site", 200, "after", `EXEC "txco://read-body"`)
		before := spoolFiles(t)
		ctx, envelope, _, release := upload(t, content)

		resCh := make(chan event.Payload, 2)
		go func() { _ = pu.Run(ctx, envelope, "site/100", resCh) }()
		rcid, _ := waitFor202(t, resCh)
		runID := resolveRunIDFromRcid(t, pu, rcid)
		release() // the handler answers and lets go
		if n := spoolFiles(t); n != before+1 {
			t.Fatalf("the detached op's hold on the file: %d spool files, want 1", n-before)
		}
		close(proceed)
		waitState(t, pu, runID, continuation.StateCompleted)
		res, _, _ := pu.Runs.ReadResult(context.Background(), runID)
		if gjson.GetBytes(res, "slow.sha256").String() != want {
			t.Errorf("the detached op read %s", gjson.GetBytes(res, "slow").Raw)
		}
		if gjson.GetBytes(res, "read.sha256").String() != want {
			t.Errorf("the scope after the resume read %s", gjson.GetBytes(res, "read").Raw)
		}
		// Every holder done: the file is gone, and so is the stored copy.
		for deadline := time.Now().Add(2 * time.Second); spoolFiles(t) != before && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
		}
		if n := spoolFiles(t); n != before {
			t.Errorf("%d spool files left", n-before)
		}
		if _, err := storedBody(t, pu, runID); !errors.Is(err, continuation.ErrNotFound) {
			t.Errorf("stored body after the run ended: err = %v", err)
		}
	})
}

// A deferred join suspends at the join scope, not where the op was
// dispatched; the body is stored then.
func TestDeferredJoinKeepsTheBody(t *testing.T) {
	shared, err := filestore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	first, second := bodyNode(t, shared), bodyNode(t, shared)
	stub := newAsyncStub(t)
	for _, pu := range []*Unit{first, second} {
		bodyOp(t, pu, "site", 100, "scan", `EXEC "`+stub.srv.URL+`" WITH mode = "async", join_at_scope = 200`)
		bodyOp(t, pu, "site", 150, "meanwhile", `EMIT .meanwhile = true`)
		bodyOp(t, pu, "site", 200, "keep", `EXEC "txco://read-body"`)
	}
	content := bytes.Repeat([]byte("joined later\n"), 6000)
	ctx, envelope, held, release := upload(t, content)
	ref := held.Ref()

	resCh := make(chan event.Payload, 1)
	go func() { _ = first.Run(ctx, envelope, "site/100", resCh) }()
	rcid, _ := waitFor202(t, resCh)
	runID := resolveRunIDFromRcid(t, first, rcid)
	release()

	opc, _, _, _ := stub.captured()
	bg := context.Background()
	stage, exists, err := second.Runs.ReadDeferredSuspendedAt(bg, runID, opc)
	if err != nil || !exists {
		t.Fatalf("ReadDeferredSuspendedAt = %q, %v, %v", stage, exists, err)
	}
	if rec, err := second.Runs.RecordDeferredTerminal(bg, runID, opc, "completed", continuation.TerminalMeta{}, []byte(`{"scanned":true}`)); err != nil || !rec {
		t.Fatalf("RecordDeferredTerminal = %v, %v", rec, err)
	}
	second.DriveDeferredResume(runID, stage)
	waitState(t, second, runID, continuation.StateCompleted)
	res, _, _ := second.Runs.ReadResult(bg, runID)
	if gjson.GetBytes(res, "read.sha256").String() != ref.SHA256 {
		t.Fatalf("after the join: %s", gjson.GetBytes(res, "read").Raw)
	}
	if _, err := storedBody(t, second, runID); !errors.Is(err, continuation.ErrNotFound) {
		t.Fatalf("stored body after the run ended: err = %v", err)
	}
}

// A request's body belongs to the request, not to a call it makes.
func TestCalleeDoesNotReachTheCallersBody(t *testing.T) {
	fs, _ := filestore.New(t.TempDir())
	pu := bodyNode(t, fs)
	bodyOp(t, pu, "site", 100, "mine", `EXEC "txco://read-body"`)
	bodyOp(t, pu, "site", 200, "call", `EXEC "call://site/helper" WITH into = "helper"`)
	bodyOp(t, pu, "site/helper", 100, "theirs", `EXEC "txco://read-body-again"`)
	bodyOp(t, pu, "site/helper", 200, "answer", `EMIT ._call.output.again = .again`)
	ctx, envelope, held, _ := upload(t, []byte("the caller's upload"))

	resCh := make(chan event.Payload, 1)
	go func() { _ = pu.Run(ctx, envelope, "site/100", resCh) }()
	select {
	case p := <-resCh:
		if gjson.Get(p.Raw, "read.sha256").String() != held.Ref().SHA256 {
			t.Fatalf("the request's own scope read %s", gjson.Get(p.Raw, "read").Raw)
		}
		// Not "no reference, but a body in reach": the context is clear too.
		if got := gjson.Get(p.Raw, "helper.output.again.error").String(); got != "no reference" {
			t.Fatalf("the callee: %s (answer %s)", gjson.Get(p.Raw, "helper").Raw, p.Raw)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
	}
}
