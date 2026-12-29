package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/blob"
	chdrive "github.com/loremlabs/thanks-computer/chassis/drive"
)

var (
	errNoBlobStore  = errors.New("this node has no blob store")
	errNoDriveStore = errors.New("this node has no drive store")
)

// SentFileCSP is the Content-Security-Policy of every drive file sent as an
// answer (txco://drive/send), the signed door's own: the file may be anything
// somebody uploaded, and it answers on the stack's origin.
const SentFileCSP = "sandbox; default-src 'none'"

// BlobOpener opens the blob an answer sends (txco://blob/send): its bytes and
// their exact size. A reader that can also seek is served with ranges.
type BlobOpener func(ctx context.Context, s blob.Sent) (io.ReadCloser, int64, error)

// SetBlobOpener wires the store behind txco://blob/send. Call before Start.
func (web *WebController) SetBlobOpener(o BlobOpener) { web.openBlob = o }

// DriveOpener opens the drive file an answer sends (txco://drive/send): the
// bytes the reference names (its Offset and Length), and their count. It must
// refuse a file that is no longer the one the reference names (another
// tenant's collection, other bytes): the answer's ETag is already decided. It
// must not return a seeker: the op decided the range, and was charged for it.
type DriveOpener func(ctx context.Context, s chdrive.Sent) (io.ReadCloser, int64, error)

// SetDriveOpener wires the store behind txco://drive/send. Call before Start.
func (web *WebController) SetDriveOpener(o DriveOpener) { web.openFile = o }

// BodyBudget is the write deadline for streaming size bytes: the listener's
// global write timeout would cut a large download short.
func BodyBudget(size int64) time.Duration {
	b := time.Minute + time.Duration(size>>20)*time.Second
	if b > 2*time.Hour {
		b = 2 * time.Hour
	}
	return b
}

// writeSentBlob answers with the blob s (txco://blob/send).
func (web *WebController) writeSentBlob(ctx context.Context, w http.ResponseWriter, r *http.Request, status int, s blob.Sent, rid string) {
	web.writeSent(ctx, w, r, status, s.Size, rid, zap.String("sha256", s.SHA256),
		func(ctx context.Context) (io.ReadCloser, int64, error) {
			if web.openBlob == nil {
				return nil, 0, errNoBlobStore
			}
			return web.openBlob(ctx, s)
		})
}

// writeSentFile answers with the drive file s (txco://drive/send). Whatever
// the run's headers say, the answer is inert: an attachment, never sniffed,
// sandboxed. The op writes those headers itself, but a rule beside it in the
// same scope could write over them, and this is a tenant's document on the
// stack's own origin.
func (web *WebController) writeSentFile(ctx context.Context, w http.ResponseWriter, r *http.Request, status int, s chdrive.Sent, rid string) {
	h := w.Header()
	if cd := h.Values("Content-Disposition"); len(cd) != 1 || !isAttachment(cd[0]) {
		h.Set("Content-Disposition", "attachment")
	}
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", SentFileCSP)
	web.writeSent(ctx, w, r, status, s.Length, rid, zap.String("resource_id", s.Resource),
		func(ctx context.Context) (io.ReadCloser, int64, error) {
			if web.openFile == nil {
				return nil, 0, errNoDriveStore
			}
			return web.openFile(ctx, s)
		})
}

// isAttachment reports whether a Content-Disposition value's type is
// `attachment`.
func isAttachment(v string) bool {
	kind, _, _ := strings.Cut(v, ";")
	return strings.EqualFold(strings.TrimSpace(kind), "attachment")
}

// writeSent answers with bytes sent by reference. The head (status and
// headers) is on w already, unwritten: the bytes are opened first, so a store
// that fails is a 503 nobody keeps and not a broken file. By then the run is
// over, and its stack can't answer instead.
//
// ctx bounds the opening and the reading both: what is not cached is read
// from the store as it is written.
func (web *WebController) writeSent(ctx context.Context, w http.ResponseWriter, r *http.Request, status int, size int64, rid string, what zap.Field,
	open func(context.Context) (io.ReadCloser, int64, error)) {
	h := w.Header()
	if !canWriteBody(r, status) {
		if !isNoBodyStatus(status) {
			h.Set("Content-Length", strconv.FormatInt(size, 10))
		}
		w.WriteHeader(status)
		return
	}

	body, n, err := open(ctx)
	if err != nil {
		web.pu.Logger.Warn("send failed", zap.String("rid", rid), zap.String("path", r.URL.Path), what, zap.Error(err))
		for _, k := range []string{"Etag", "Content-Disposition", "Content-Encoding", "Content-Length"} {
			h.Del(k)
		}
		h.Set("Content-Type", "text/plain; charset=utf-8")
		h.Set("Cache-Control", "no-store")
		h.Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "503 the file could not be read in time; try again\n")
		return
	}
	defer body.Close()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(BodyBudget(n)))

	// A whole answer from a seekable reader: net/http does ranges. Any other
	// status is the stack's own, and gets the whole file under it.
	if rs, ok := body.(io.ReadSeeker); ok && status == http.StatusOK {
		http.ServeContent(w, r, "", time.Time{}, rs)
		return
	}
	if n >= 0 {
		h.Set("Content-Length", strconv.FormatInt(n, 10))
	}
	w.WriteHeader(status)
	if _, err := io.Copy(w, body); err != nil {
		web.pu.Logger.Debug("send write error", zap.String("rid", rid), zap.Error(err))
	}
}
