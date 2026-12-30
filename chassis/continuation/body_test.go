package continuation_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/continuation"
	"github.com/loremlabs/thanks-computer/chassis/continuation/filestore"
)

func bodyRuns(t *testing.T) (*continuation.Runs, string) {
	t.Helper()
	fs, err := filestore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := continuation.NewRuns(fs)
	runID, _, err := r.CreateRun(context.Background(), "tnt", "site", "", "site/100", "rid-1", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return r, runID
}

func readBody(t *testing.T, r *continuation.Runs, runID string) ([]byte, int64, error) {
	t.Helper()
	rc, n, err := r.OpenBody(context.Background(), runID)
	if err != nil {
		return nil, 0, err
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	return b, n, err
}

func TestRunBodyStoreOpenDrop(t *testing.T) {
	ctx := context.Background()
	r, runID := bodyRuns(t)
	content := bytes.Repeat([]byte("stored beside the run\n"), 10000)

	if _, _, err := readBody(t, r, runID); !errors.Is(err, continuation.ErrNotFound) {
		t.Fatalf("before any store: err = %v", err)
	}
	if err := r.StoreBody(ctx, runID, bytes.NewReader(content), "abc", int64(len(content))); err != nil {
		t.Fatal(err)
	}
	got, n, err := readBody(t, r, runID)
	if err != nil || n != int64(len(content)) || !bytes.Equal(got, content) {
		t.Fatalf("read back %d bytes (size %d), err %v", len(got), n, err)
	}
	info, ok, err := r.ReadBodyInfo(ctx, runID)
	if err != nil || !ok || info.SHA256 != "abc" || info.Size != int64(len(content)) || info.StoredAt.IsZero() {
		t.Fatalf("info = %+v, %v, %v", info, ok, err)
	}
	// Write-once: a re-entered suspend changes nothing.
	if err := r.StoreBody(ctx, runID, strings.NewReader("other"), "def", 5); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := readBody(t, r, runID); !bytes.Equal(got, content) {
		t.Fatal("a second store replaced the body")
	}
	if _, with, err := r.ListRuns(ctx); err != nil || !with[runID] || len(with) != 1 {
		t.Fatalf("ListRuns bodies = %v, %v", with, err)
	}

	if err := r.DropBody(ctx, runID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readBody(t, r, runID); !errors.Is(err, continuation.ErrNotFound) {
		t.Fatalf("after the drop: err = %v", err)
	}
	if _, ok, _ := r.ReadBodyInfo(ctx, runID); ok {
		t.Fatal("the record outlived the body")
	}
	if ids, with, _ := r.ListRuns(ctx); len(ids) != 1 || len(with) != 0 {
		t.Fatalf("after the drop: ids %v, bodies %v", ids, with)
	}
	if err := r.DropBody(ctx, runID); err != nil {
		t.Fatalf("a second drop: %v", err)
	}
}

// A copy that came up short is not left to be read as the body.
func TestRunBodyShortCopyIsRemoved(t *testing.T) {
	r, runID := bodyRuns(t)
	err := r.StoreBody(context.Background(), runID, strings.NewReader("only this much"), "abc", 4096)
	if err == nil || !strings.Contains(err.Error(), "4096-byte") {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := readBody(t, r, runID); !errors.Is(err, continuation.ErrNotFound) {
		t.Fatalf("the short copy is still there: err = %v", err)
	}
}

// A run's purge takes its body with it.
func TestPurgeRunRemovesTheBody(t *testing.T) {
	ctx := context.Background()
	r, runID := bodyRuns(t)
	if err := r.StoreBody(ctx, runID, strings.NewReader("bytes"), "abc", 5); err != nil {
		t.Fatal(err)
	}
	if err := r.PurgeRun(ctx, runID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readBody(t, r, runID); !errors.Is(err, continuation.ErrNotFound) {
		t.Fatalf("after the purge: err = %v", err)
	}
	if ids, with, _ := r.ListRuns(ctx); len(ids) != 0 || len(with) != 0 {
		t.Fatalf("after the purge: ids %v, bodies %v", ids, with)
	}
}

// getOnly is a store with no stream read: the body comes back through Get.
type getOnly struct{ continuation.Store }

func TestRunBodyWithoutAStreamingStore(t *testing.T) {
	fs, err := filestore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := continuation.Store(fs).(continuation.Opener); !ok {
		t.Fatal("the file store should stream")
	}
	r := continuation.NewRuns(getOnly{fs})
	if err := r.StoreBody(context.Background(), "run_x", strings.NewReader("through Get"), "abc", 11); err != nil {
		t.Fatal(err)
	}
	got, n, err := readBody(t, r, "run_x")
	if err != nil || n != 11 || string(got) != "through Get" {
		t.Fatalf("%q, %d, %v", got, n, err)
	}
}

// The file store streams from an *os.File without reading it into memory
// first: what the web head's spool hands it.
func TestRunBodyFromAFile(t *testing.T) {
	r, runID := bodyRuns(t)
	f, err := os.CreateTemp(t.TempDir(), "spool-*")
	if err != nil {
		t.Fatal(err)
	}
	content := bytes.Repeat([]byte{0, 1, 2, 3, 250, 251, 252, 253}, 50000)
	if _, err := f.Write(content); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := r.StoreBody(context.Background(), runID, f, "abc", int64(len(content))); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := readBody(t, r, runID); !bytes.Equal(got, content) {
		t.Fatal("bytes differ")
	}
}
