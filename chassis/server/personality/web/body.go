package web

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/webbody"
)

// readRequestBody reads a request's body the way --web-body-inline-max says.
//
// Off (0), or a body that fits inside it: the bytes come back to be base64'd
// into the envelope, as they always were. A longer body is spooled to a
// local file and comes back as a handle; the envelope then carries its size
// and hash, and the bytes are reached through the request's context
// (chassis/webbody). The caller owns the handle's one reference.
//
// --web-max-body-bytes caps both. On a body over it the 413 is written here,
// on any other read error the 500, and ok is false: the caller stops.
func (web *WebController) readRequestBody(w http.ResponseWriter, r *http.Request) (inline []byte, spooled *webbody.Body, ok bool) {
	maxBytes := web.pu.Conf.WebMaxBodyBytes
	inlineMax := int64(web.pu.Conf.WebBodyInlineMax)
	if inlineMax <= 0 {
		inline, ok = readCappedRequestBody(w, r, maxBytes, web.pu.Logger)
		return inline, nil, ok
	}
	if maxBytes > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, int64(maxBytes))
	}

	// A body that says it is small, or does not say (chunked), is read up to
	// one byte past the threshold: ending inside it is the inline case, and
	// what was read is the head of the spool otherwise. One that declares
	// itself large goes straight to the file.
	var head []byte
	if r.ContentLength <= inlineMax {
		var err error
		head, err = io.ReadAll(io.LimitReader(r.Body, inlineMax+1))
		if err != nil {
			web.refuseBody(w, err)
			return nil, nil, false
		}
		if int64(len(head)) <= inlineMax {
			return head, nil, true
		}
	}

	// The listener's read timeout covers the whole request, so a large body
	// on a slow link would be cut off part way. Give this one a budget that
	// grows with its size, as the print head does for a document; a client
	// that only trickles headers is still held to the header timeout.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(BodyBudget(max(r.ContentLength, int64(maxBytes)))))

	b, err := webbody.Spool(r.Context(), io.MultiReader(bytes.NewReader(head), r.Body), int64(maxBytes))
	if err != nil {
		web.refuseBody(w, err)
		return nil, nil, false
	}
	// The write deadline was set when the headers were read, and the upload
	// has spent some of it. The run gets a whole one.
	if d, perr := time.ParseDuration(web.pu.Conf.OpTimeoutMax); perr == nil && d > 0 {
		_ = rc.SetWriteDeadline(time.Now().Add(d))
	}
	return nil, b, true
}

// refuseBody answers a body that could not be read: 413 over the cap, 500
// for anything else (a client that went away reads neither).
func (web *WebController) refuseBody(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	status, msg := http.StatusInternalServerError, "error reading body"
	if errors.As(err, &maxErr) || errors.Is(err, webbody.ErrTooLarge) {
		status, msg = http.StatusRequestEntityTooLarge, "request body too large"
		web.pu.Logger.Info("web request body too large", zap.Int("limit_bytes", web.pu.Conf.WebMaxBodyBytes))
	} else {
		web.pu.Logger.Info("error reading body", zap.String("err", err.Error()))
	}
	w.WriteHeader(status)
	if _, werr := w.Write([]byte(msg)); werr != nil {
		web.pu.Logger.Error("write error", zap.String("err", werr.Error()))
	}
}
