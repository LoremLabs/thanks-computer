package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/blob"
	chdrive "github.com/loremlabs/thanks-computer/chassis/drive"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/jsonx"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/server/personality/web"
)

// drive_send.go is the drive's by-reference answer: txco://drive/send makes
// a drive file the body of the HTTP response without putting it in the
// envelope, as txco://blob/send does for a blob (blob_send.go). The op
// decides — which file, under what name, how long a client keeps it — and
// leaves a reference (chdrive.SentPath); the web head opens the bytes through
// driveSentOpener and writes them (personality/web/send.go).
//
// `drive/sign` stays the way to hand a file to something outside the chassis.
// This is for a file the request's own client is to receive: one request
// where a signed link is two, an ETag the client can keep, and a 304 that
// opens no bytes.
//
// The answer is always inert: an attachment, never sniffed, sandboxed. A
// drive file is whatever somebody put there, and this answers on the stack's
// own origin, where an HTML or SVG file shown inline would run as the site.
// An <img> still draws it.

// errSentFileChanged: the file is not the one the op answered for.
var errSentFileChanged = errors.New("the file changed after the run answered")

// driveSend answers the request with one file of the pinned tenant and halts.
// WITH `collection` + (`path` | `resource_id`), optional `filename` (as
// drive/sign: the name the download is served under, the document's own
// otherwise) and optional `cache_control` (default blobSendCacheControl: the
// client's own to keep, checked by ETag each time). The node keeps nothing
// of a drive file, whatever `cache_control` says.
//
// A file that is missing, or a directory, is `<into>.error` without a halt,
// so a later scope can answer instead.
//
// A range request is decided here, not by the web head: the op has the size
// and the ETag, so it answers the 206, names the exact bytes in the reference,
// and is charged for those bytes alone. The head then writes what was priced
// and nothing else. See driveSendRange for which requests get a part.
//
// Charged as the read it is (the bytes sent, per MiB), except for a HEAD, a
// 304 or a 416.
func driveSend(ctx context.Context, d driveDeps, in []byte) (event.Payload, error) {
	tenant, meta, into, ep, ok := drivePrelude(ctx, d)
	if !ok {
		return ep, nil
	}
	switch {
	case processor.SourceScope(ctx) != "http":
		return driveErr(into, "txco_drive_unsupported", "drive/send answers a web request; use drive/get for the bytes or drive/sign for a link"), nil
	case processor.InCall(ctx):
		return driveErr(into, "txco_drive_unsupported", "drive/send can't answer from inside a call"), nil
	case processor.ResponseStreaming(ctx, in):
		return driveErr(into, "txco_drive_unsupported", "the response has already started"), nil
	}
	coll, ep, ok := driveCollectionFor(ctx, d, tenant, meta, into)
	if !ok {
		return ep, nil
	}
	path, id, ep, ok := driveAddress(meta, into)
	if !ok {
		return ep, nil
	}
	filename, ep, ok := driveFilename(meta, into)
	if !ok {
		return ep, nil
	}
	cc := strings.TrimSpace(gjson.GetBytes(meta, "cache_control").String())
	if cc == "" {
		cc = blobSendCacheControl
	}
	res, found, err := driveStatFor(ctx, d, coll.ID, path, id)
	if err != nil {
		return driveStoreErr(into, err), nil
	}
	if !found {
		return driveErr(into, "txco_drive_not_found", "no such resource"), nil
	}
	if res.IsDir() {
		return driveErr(into, "txco_drive_is_directory", "resource is a directory; only a file can be sent"), nil
	}

	etag := `"` + res.ETag + `"`
	resp := jsonx.NewObject()
	resp.Set("_txc.halt", true)
	resp.Set("_txc.web.res.headers.etag.0", etag)
	resp.Set("_txc.web.res.headers.cache-control.0", cc)
	method := gjson.GetBytes(in, "_txc.web.req.method").String()
	if (method == http.MethodGet || method == http.MethodHead) && ifNoneMatches(in, etag) {
		resp.Set("_txc.web.res.status", http.StatusNotModified)
		resp.Set("_txc.web.res.body", "")
		return event.Payload{Raw: resp.String(), Type: event.JSON}, nil
	}
	sent := chdrive.Whole(tenant, coll.ID, res.ResourceID, res.ETag, res.Size)
	status := http.StatusOK
	switch off, n, part := driveSendRange(in, etag, res.Size); part {
	case rangeUnsatisfiable:
		resp.Set("_txc.web.res.status", http.StatusRequestedRangeNotSatisfiable)
		resp.Set("_txc.web.res.headers.cache-control.0", "no-store")
		resp.Set("_txc.web.res.headers.content-range.0", "bytes */"+strconv.FormatInt(res.Size, 10))
		resp.Set("_txc.web.res.headers.content-type.0", "text/plain; charset=utf-8")
		resp.Set("_txc.web.res.body", base64.StdEncoding.EncodeToString([]byte("416 that range is outside the file\n")))
		return event.Payload{Raw: resp.String(), Type: event.JSON}, nil
	case rangePart:
		sent.Offset, sent.Length, status = off, n, http.StatusPartialContent
		resp.Set("_txc.web.res.headers.content-range.0",
			"bytes "+strconv.FormatInt(off, 10)+"-"+strconv.FormatInt(off+n-1, 10)+"/"+strconv.FormatInt(res.Size, 10))
	}
	ct := res.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	if method != http.MethodHead {
		driveChargeBytes(ctx, sent.Length, in)
	}
	resp.Set("_txc.web.res.status", status)
	resp.Set("_txc.web.res.headers.accept-ranges.0", "bytes")
	resp.Set("_txc.web.res.headers.content-type.0", ct)
	resp.Set("_txc.web.res.headers.content-disposition.0", attachmentDisposition(downloadName(filename, res.Path)))
	resp.Set("_txc.web.res.headers.x-content-type-options.0", "nosniff")
	resp.Set("_txc.web.res.headers.content-security-policy.0", web.SentFileCSP)
	resp.Set(chdrive.SentPath, sent.String())
	return event.Payload{Raw: resp.String(), Type: event.JSON}, nil
}

// What a request's Range header asks of a file.
const (
	rangeWhole         = iota // no usable Range: the whole file, 200
	rangePart                 // one range inside the file: 206
	rangeUnsatisfiable        // one well-formed range outside the file: 416
)

// driveSendRange decides which bytes of a size-byte file the request is
// sent. A part is given only to a GET with exactly one Range header naming
// exactly one well-formed byte range, and either no If-Range or one that is
// this file's ETag. Everything else gets the whole file, which is always a
// correct answer to a range request: several ranges at once (a multipart
// answer is not worth its machinery here), a malformed header, an If-Range
// that names another version or a date, an empty file.
//
// It reads a range as net/http does (a start past the end is unsatisfiable, an
// end past it is clamped, `-n` is the last n bytes), but takes digits only.
func driveSendRange(in []byte, etag string, size int64) (off, n int64, part int) {
	if size == 0 || gjson.GetBytes(in, "_txc.web.req.method").String() != http.MethodGet {
		return 0, size, rangeWhole
	}
	headers := gjson.GetBytes(in, "_txc.web.req.headers")
	rng := headers.Get("Range").Array()
	if len(rng) != 1 {
		return 0, size, rangeWhole
	}
	if ir := headers.Get("If-Range"); ir.Exists() {
		if v := ir.Array(); len(v) != 1 || strings.TrimSpace(v[0].String()) != etag {
			return 0, size, rangeWhole
		}
	}
	spec, ok := strings.CutPrefix(strings.TrimSpace(rng[0].String()), "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return 0, size, rangeWhole
	}
	first, last, ok := strings.Cut(spec, "-")
	first, last = strings.TrimSpace(first), strings.TrimSpace(last)
	if !ok {
		return 0, size, rangeWhole
	}
	if first == "" { // the last n bytes
		tail, ok := rangeNumber(last)
		switch {
		case !ok:
			return 0, size, rangeWhole
		case tail == 0:
			return 0, 0, rangeUnsatisfiable
		}
		tail = min(tail, size)
		return size - tail, tail, rangePart
	}
	start, ok := rangeNumber(first)
	if !ok {
		return 0, size, rangeWhole
	}
	end := size - 1
	if last != "" {
		e, ok := rangeNumber(last)
		if !ok || e < start {
			return 0, size, rangeWhole
		}
		end = min(e, size-1)
	}
	if start >= size {
		return 0, 0, rangeUnsatisfiable
	}
	return start, end - start + 1, rangePart
}

// rangeNumber reads a byte position: decimal digits and nothing else. One too
// large to hold is past the end of any file.
func rangeNumber(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return math.MaxInt64, true
	}
	return v, true
}

// driveSentOpener opens a sent drive file for the web head, straight from the
// drive's store: nothing of it goes through the node's caches. The reference
// is the chassis's own (an author can't write it), but the world moves
// between the op and the write, so it is checked as a signed URL's claims
// are: the collection is still this tenant's, and the file opened is the
// version the answer's ETag names. The row OpenByID opened is the one
// compared, so there is no window between the check and the read.
//
// It returns exactly the bytes the reference names, and not a seeker: the op
// decided the range and was charged for it, so the web head must not serve
// another part of the file on the request's say.
func driveSentOpener(store *chdrive.Store) web.DriveOpener {
	return func(ctx context.Context, s chdrive.Sent) (io.ReadCloser, int64, error) {
		coll, found, err := store.GetCollectionByID(ctx, s.Collection)
		if err != nil {
			return nil, 0, fmt.Errorf("open drive file: %w", err)
		}
		if !found || coll.Tenant != s.Tenant {
			return nil, 0, fmt.Errorf("open drive file: %w", chdrive.ErrNotFound)
		}
		rc, res, err := store.OpenByID(ctx, s.Collection, s.Resource)
		if err != nil {
			return nil, 0, fmt.Errorf("open drive file: %w", err)
		}
		if res.ETag != s.ETag {
			_ = rc.Close()
			return nil, 0, errSentFileChanged
		}
		if s.Offset > 0 {
			if _, err := rc.Seek(s.Offset, io.SeekStart); err != nil {
				_ = rc.Close()
				return nil, 0, fmt.Errorf("open drive file: %w", err)
			}
		}
		return sentPart{Reader: io.LimitReader(rc, s.Length), Closer: rc}, s.Length, nil
	}
}

// sentPart is the bytes a reference names, and no way to reach the rest.
type sentPart struct {
	io.Reader
	io.Closer
}

// sentBytes is how much a run's answer sends beyond its envelope, for its
// usage record: the bytes of the blob or drive file sent by reference (for
// a drive file's range, the range), 0 without one. A HEAD keeps its reference (the web head reads the size off
// it for Content-Length) but sends no body, so it counts nothing.
func sentBytes(envelope string) int {
	if gjson.Get(envelope, "_txc.web.req.method").String() == http.MethodHead {
		return 0
	}
	if n := blob.SentBytes(envelope); n > 0 {
		return n
	}
	return chdrive.SentBytes(envelope)
}
