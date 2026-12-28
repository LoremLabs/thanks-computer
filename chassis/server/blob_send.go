package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/blob"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/filecas"
	"github.com/loremlabs/thanks-computer/chassis/jsonx"
	"github.com/loremlabs/thanks-computer/chassis/processor"
)

// blob_send.go is the by-reference answer: txco://blob/send makes a blob the
// body of the HTTP response without putting it in the envelope (nginx's
// X-Accel-Redirect, inside the chassis). The op decides — name, permissions,
// headers — and leaves a reference (blob.SentPath); the web head opens the
// bytes through sentOpener and writes them (personality/web/send.go).

// blobSendCacheControl is the policy of a send whose op gave none: the
// client's own to keep, checked by ETag each time.
const blobSendCacheControl = "private, max-age=0, must-revalidate"

// blobSend answers the request with a blob and halts. WITH `name` XOR
// `sha256`, `audience` / `grants` as blob/get, and `cache_control`. A blob
// that is missing or denied is `blob.error`, without a halt, so a later scope
// can answer instead.
func blobSend(ctx context.Context, d blobDeps, in []byte) (event.Payload, error) {
	tenant, meta, grants, ep, ok := blobPrelude(ctx, d)
	if !ok {
		return ep, nil
	}
	switch {
	case processor.SourceScope(ctx) != "http":
		return blobErr("txco_blob_unsupported", "blob/send answers a web request; use blob/get for the bytes"), nil
	case processor.InCall(ctx):
		return blobErr("txco_blob_unsupported", "blob/send can't answer from inside a call"), nil
	case processor.ResponseStreaming(ctx, in):
		return blobErr("txco_blob_unsupported", "the response has already started"), nil
	}
	name, sha, ep, ok := blobAddress(meta)
	if !ok {
		return ep, nil
	}
	cc := strings.TrimSpace(gjson.GetBytes(meta, "cache_control").String())
	if cc == "" {
		cc = blobSendCacheControl
	}
	row, found, ep, ok := blobResolve(ctx, d, tenant, grants, name, sha)
	if !ok {
		return ep, nil
	}
	if !found {
		return blobErr("txco_blob_not_found", "no such blob"), nil
	}

	etag := `"` + row.SHA256 + `"`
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
	ct := row.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	if method != http.MethodHead {
		blobChargeBytes(ctx, row.Size, in)
	}
	resp.Set("_txc.web.res.status", http.StatusOK)
	resp.Set("_txc.web.res.headers.content-type.0", ct)
	resp.Set("_txc.web.res.headers.x-content-type-options.0", "nosniff")
	resp.Set(blob.SentPath, blob.Sent{SHA256: row.SHA256, Size: row.Size, Public: cachesPublicly(cc)}.String())
	return event.Payload{Raw: resp.String(), Type: event.JSON}, nil
}

// cachesPublicly reports whether a Cache-Control value lets a shared cache
// keep the answer: it says `public`, and nothing that takes it back.
func cachesPublicly(cc string) bool {
	public := false
	for _, d := range strings.Split(cc, ",") {
		name, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(d)), "=")
		switch strings.TrimSpace(name) {
		case "public":
			public = true
		case "private", "no-store":
			return false
		}
	}
	return public
}

// sentOpener opens a sent blob for the web head. Only a public one goes
// through the node's caches (memory, then disk, then the store): the rest
// stay in the store, because the caches must not keep a private document just
// because somebody opened it. One over maxCached is streamed too, so a large
// file is never held in memory.
//
// cached is static's bounded store (a budget per attempt, one retry), whose
// reads the disk cache may keep.
func sentOpener(cached, store filecas.Store, maxCached int64) func(context.Context, blob.Sent) (io.ReadCloser, int64, error) {
	if maxCached <= 0 { // no per-file guard on the memory cache; memory still needs one here
		maxCached = 10 << 20
	}
	return func(ctx context.Context, s blob.Sent) (io.ReadCloser, int64, error) {
		if s.Public && s.Size <= maxCached {
			b, err := cached.Get(ctx, s.SHA256)
			if err != nil {
				return nil, 0, err
			}
			return memoryBlob{bytes.NewReader(b)}, int64(len(b)), nil
		}
		rc, n, err := filecas.GetReader(ctx, store, s.SHA256)
		if err != nil {
			return nil, 0, fmt.Errorf("open blob: %w", err)
		}
		return rc, n, nil
	}
}

// memoryBlob is bytes already in memory as a seekable ReadCloser.
type memoryBlob struct{ *bytes.Reader }

func (memoryBlob) Close() error { return nil }
