package admin

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"strings"
)

// A draft's file set is one JSON body, mostly markup, which gzip shrinks about
// tenfold. Sending it compressed is negotiated by RFC 7694's response header:
// the draft response says `Accept-Encoding: gzip`, so a client never has to
// guess, and one talking to an older chassis goes on sending plain JSON.
//
// The request signature covers the body as sent (RFC 9530), so it has been
// verified by the time anything is inflated.

// maxInflatedBody caps what a gzipped body may unpack to: a small request
// must not be able to fill the chassis's memory. A var so a test can lower it.
var maxInflatedBody int64 = 256 << 20

var errBodyTooLarge = errors.New("request body too large once decompressed")

func advertiseGzipBody(w http.ResponseWriter) { w.Header().Set("Accept-Encoding", "gzip") }

// draftFilesBody returns r's body, decompressed when it says it is gzipped.
// On ok=false the response has been written.
func draftFilesBody(w http.ResponseWriter, r *http.Request) (io.Reader, bool) {
	switch strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))) {
	case "", "identity":
		return r.Body, true
	case "gzip":
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_gzip", map[string]any{"err": err.Error()})
			return nil, false
		}
		return &cappedReader{r: zr, left: maxInflatedBody}, true
	default:
		advertiseGzipBody(w)
		writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_content_encoding",
			map[string]any{"content_encoding": r.Header.Get("Content-Encoding")})
		return nil, false
	}
}

// cappedReader fails with errBodyTooLarge past left bytes, where
// io.LimitReader would report a clean end.
type cappedReader struct {
	r    io.Reader
	left int64
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if int64(len(p)) > c.left+1 {
		p = p[:c.left+1]
	}
	n, err := c.r.Read(p)
	if c.left -= int64(n); c.left < 0 {
		return 0, errBodyTooLarge
	}
	return n, err
}
