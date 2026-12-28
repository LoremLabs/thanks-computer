package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/blob"
)

var errNoBlobStore = errors.New("this node has no blob store")

// BlobOpener opens the blob an answer sends (txco://blob/send): its bytes and
// their exact size. A reader that can also seek is served with ranges.
type BlobOpener func(ctx context.Context, s blob.Sent) (io.ReadCloser, int64, error)

// SetBlobOpener wires the store behind txco://blob/send. Call before Start.
func (web *WebController) SetBlobOpener(o BlobOpener) { web.openBlob = o }

// writeSent answers with the blob s. The head (status and headers) is on w
// already, unwritten: the bytes are opened first, so a store that fails is a
// 503 nobody keeps and not a broken file. By then the run is over, and its
// stack can't answer instead.
//
// ctx bounds the opening and the reading both: a private blob is read from
// the store as it is written.
func (web *WebController) writeSent(ctx context.Context, w http.ResponseWriter, r *http.Request, status int, s blob.Sent, rid string) {
	h := w.Header()
	if !canWriteBody(r, status) {
		if !isNoBodyStatus(status) {
			h.Set("Content-Length", strconv.FormatInt(s.Size, 10))
		}
		w.WriteHeader(status)
		return
	}

	var body io.ReadCloser
	size := int64(-1)
	err := errNoBlobStore
	if web.openBlob != nil {
		body, size, err = web.openBlob(ctx, s)
	}
	if err != nil {
		web.pu.Logger.Warn("blob send failed", zap.String("rid", rid), zap.String("path", r.URL.Path),
			zap.String("sha256", s.SHA256), zap.Error(err))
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

	// A whole answer from a seekable reader: net/http does ranges. Any other
	// status is the stack's own, and gets the whole blob under it.
	if rs, ok := body.(io.ReadSeeker); ok && status == http.StatusOK {
		http.ServeContent(w, r, "", time.Time{}, rs)
		return
	}
	if size >= 0 {
		h.Set("Content-Length", strconv.FormatInt(size, 10))
	}
	w.WriteHeader(status)
	if _, err := io.Copy(w, body); err != nil {
		web.pu.Logger.Debug("blob send write error", zap.String("rid", rid), zap.Error(err))
	}
}
