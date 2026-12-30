// Package webbody keeps a large request body out of the envelope.
//
// The web head base64s a request's body into `_txc.web.req.body`, and every
// scope then carries it: about 8 ms per MiB per scope, measured, because any
// lookup of a key that sits after the body walks the whole string. A body
// over --web-body-inline-max is spooled to a local file instead. The envelope
// carries what a rule may want to know, `_txc.web.req.body_ref = {size,
// sha256}`, and the bytes are reached through the request's context, where
// txco://drive/put and txco://blob/put take them with `from_body = true`.
//
// Nothing in the envelope names the file, so there is nothing for an author
// to forge. The reference is chassis-stamped and an author may only delete it
// (txcguard).
//
// The file is on the node that took the request. A run that suspends may
// resume on another, so before a stage is suspended its body is copied into
// the continuation store beside the run (processor/body.go), and a resumed
// run's handle reads it from there. The rule: no run is suspended while its
// envelope names a body that is not in shared storage.
package webbody

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"

	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/filecas"
)

// Envelope paths. InlinePath is the body as the web head has always kept it
// (base64); RefPath is the reference that replaces it for a spooled body;
// SizePath is the body's real byte count, stamped either way, so a stack reads
// one size however the body arrived.
const (
	InlinePath = "_txc.web.req.body"
	RefPath    = "_txc.web.req.body_ref"
	SizePath   = "_txc.web.req.body_size"
)

// ErrGone is returned by Open when the bytes are no longer held: every
// holder released the local file and nothing stored a copy.
var ErrGone = errors.New("webbody: the request's body is no longer held")

// ErrTooLarge is returned by Spool when the body runs past its limit.
var ErrTooLarge = filecas.ErrTooLarge

// Ref is what the envelope says about a spooled body.
type Ref struct {
	Size   int64
	SHA256 string
}

// RefFrom reads the reference from an envelope. ok is false when there is
// none or it is not one the chassis could have written.
func RefFrom(envelope string) (Ref, bool) {
	r := gjson.Get(envelope, RefPath)
	if !r.IsObject() {
		return Ref{}, false
	}
	ref := Ref{Size: r.Get("size").Int(), SHA256: r.Get("sha256").String()}
	if ref.Size < 0 || !validSHA256(ref.SHA256) {
		return Ref{}, false
	}
	return ref, true
}

func validSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Opener reads a body from shared storage.
type Opener func(ctx context.Context) (io.ReadCloser, error)

// Body is one request's spooled body. It is shared by everything that may
// still read it — the request's handler, its run, any op that outlives the
// request — and each holds a reference; the local file goes when the last
// one lets go.
type Body struct {
	ref Ref

	mu     sync.Mutex
	path   string // the local spool; "" once released, or for a stored body
	refs   int
	stored Opener // set once the bytes are in shared storage
}

// Spool copies r to a temp file while hashing it, and returns its handle
// holding one reference. limit is the largest body accepted (<= 0: any); one
// byte more is ErrTooLarge and nothing is kept.
func Spool(ctx context.Context, r io.Reader, limit int64) (*Body, error) {
	tmp, err := os.CreateTemp("", "txco-webbody-*")
	if err != nil {
		return nil, err
	}
	hash, n, err := filecas.SpoolAndHash(ctx, tmp, r, limit)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return nil, err
	}
	return &Body{ref: Ref{Size: n, SHA256: hash}, path: tmp.Name(), refs: 1}, nil
}

// Stored is the handle of a body that is only in shared storage: a resumed
// run's. It holds no local file, so Retain and Release do nothing to it.
func Stored(ref Ref, open Opener) *Body {
	return &Body{ref: ref, stored: open}
}

// Ref is the body's size and hash.
func (b *Body) Ref() Ref { return b.ref }

// Retain takes a reference for a holder that may outlive the others.
func (b *Body) Retain() {
	b.mu.Lock()
	b.refs++
	b.mu.Unlock()
}

// Release gives a reference back. The local file is removed with the last.
func (b *Body) Release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.refs == 0 {
		return
	}
	b.refs--
	if b.refs == 0 && b.path != "" {
		_ = os.Remove(b.path)
		b.path = ""
	}
}

// Open returns the body's bytes from the start: the local file while it is
// held, else the stored copy. Each call is its own reader, so several may
// read at once. A local file comes back as an *os.File, which a store that
// can stream from a seekable reader will use.
func (b *Body) Open(ctx context.Context) (io.ReadCloser, error) {
	b.mu.Lock()
	path, stored := b.path, b.stored
	b.mu.Unlock()
	if path != "" {
		f, err := os.Open(path)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, os.ErrNotExist) || stored == nil {
			return nil, err
		}
	}
	if stored == nil {
		return nil, ErrGone
	}
	return stored(ctx)
}

// IsStored reports whether the bytes are in shared storage.
func (b *Body) IsStored() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stored != nil
}

// MarkStored records that the bytes are in shared storage, readable by open.
func (b *Body) MarkStored(open Opener) {
	b.mu.Lock()
	b.stored = open
	b.mu.Unlock()
}

type ctxKey struct{}

// With puts a request's body on its context. A nil body takes one away: a
// frame that must not read its caller's.
func With(ctx context.Context, b *Body) context.Context {
	return context.WithValue(ctx, ctxKey{}, b)
}

// From returns the request's body, or nil when it has none here.
func From(ctx context.Context) *Body {
	b, _ := ctx.Value(ctxKey{}).(*Body)
	return b
}

// For returns the body the envelope's reference names: the context's, when
// its hash and size are the reference's. nil when the envelope has no
// reference (never spooled, or a rule deleted it) or the context holds a
// different body.
func For(ctx context.Context, envelope string) *Body {
	ref, ok := RefFrom(envelope)
	if !ok {
		return nil
	}
	b := From(ctx)
	if b == nil || b.ref != ref {
		return nil
	}
	return b
}
