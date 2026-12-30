package continuation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// A run's request body.
//
// The web head keeps a large request body out of the envelope, in a file on
// the node that took the request (chassis/webbody). A suspended run may
// resume on any node, so before a stage is suspended its body is copied here,
// beside the run's own documents, and read back from here by whichever node
// resumes it. It lives exactly as long as the run can use it: dropped when
// the run ends, purged with the run, and swept if the run never ends.
//
// One body per run: a run begins as one request.

// BodyInfo is what is recorded about a stored body.
type BodyInfo struct {
	SHA256   string    `json:"sha256"`
	Size     int64     `json:"size"`
	StoredAt time.Time `json:"stored_at"`
}

func bodyKey(runID string) string     { return runDir(runID) + "/body" }
func bodyInfoKey(runID string) string { return runDir(runID) + "/body.json" }

// StoreBody copies a run's request body into the store. Write-once: a body
// already there is left as it is, so a re-entered suspend is safe. r should
// be seekable when it can be (an *os.File): a store that streams uses that
// to send it without holding it. A copy that is not size bytes long is
// removed and reported, never left to be read as the body.
func (r *Runs) StoreBody(ctx context.Context, runID string, body io.Reader, sha256 string, size int64) error {
	ref, err := r.s.Create(ctx, bodyKey(runID), body, Meta{ContentType: "application/octet-stream"})
	switch {
	case errors.Is(err, ErrExists):
	case err != nil:
		return err
	case ref.Size != size:
		_ = r.s.Delete(ctx, bodyKey(runID))
		return fmt.Errorf("continuation: stored %d bytes of a %d-byte body", ref.Size, size)
	}
	return ignoreExists(r.createJSON(ctx, bodyInfoKey(runID),
		BodyInfo{SHA256: sha256, Size: size, StoredAt: time.Now().UTC()}))
}

// OpenBody returns a run's stored request body. ErrNotFound when the run
// has none (it never stored one, or it was dropped).
func (r *Runs) OpenBody(ctx context.Context, runID string) (io.ReadCloser, int64, error) {
	if o, ok := r.s.(Opener); ok {
		return o.Open(ctx, bodyKey(runID))
	}
	b, _, err := r.s.Get(ctx, bodyKey(runID))
	if err != nil {
		return nil, 0, err
	}
	return io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
}

// ReadBodyInfo returns what was recorded when the body was stored.
// ok=false when there is no record.
func (r *Runs) ReadBodyInfo(ctx context.Context, runID string) (BodyInfo, bool, error) {
	b, _, err := r.s.Get(ctx, bodyInfoKey(runID))
	if errors.Is(err, ErrNotFound) {
		return BodyInfo{}, false, nil
	}
	if err != nil {
		return BodyInfo{}, false, err
	}
	var info BodyInfo
	if err := json.Unmarshal(b, &info); err != nil {
		return BodyInfo{}, false, err
	}
	return info, true, nil
}

// DropBody removes a run's stored request body. Idempotent. The bytes go
// first: a record with no bytes is found and finished by the next sweep,
// bytes with no record would be too, but only the bytes cost anything.
func (r *Runs) DropBody(ctx context.Context, runID string) error {
	if err := r.s.Delete(ctx, bodyKey(runID)); err != nil {
		return err
	}
	return r.s.Delete(ctx, bodyInfoKey(runID))
}

// runBodies names the runs that hold a stored body (or what is left of one)
// among the keys of a runs/ walk.
func runBodies(keys []string) map[string]bool {
	held := map[string]bool{}
	for _, k := range keys {
		parts := strings.Split(k, "/")
		if len(parts) == 3 && parts[0] == "runs" && (parts[2] == "body" || parts[2] == "body.json") {
			held[parts[1]] = true
		}
	}
	return held
}
