package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/webbody"
)

// `from_body = true` on txco://drive/put and txco://blob/put: the bytes are
// the web request's body, wherever the web head put it. A stack writes the
// one rule and it holds whether the body rode the envelope (a small one, or
// --web-body-inline-max off) or was spooled.

// errNoRequestBody: the request sent no body, or a rule deleted it.
var errNoRequestBody = errors.New("the request has no body (`from_body` reads a web request's)")

// errRequestBodyGone: the envelope names a body this run cannot reach — the
// frame is a callee (a body belongs to the request, not a call), or the
// bytes were dropped (the run ended, or outlived their keep).
var errRequestBodyGone = errors.New("the request's body is not held by this run")

// requestBody is what `from_body` found.
type requestBody struct {
	stream io.ReadCloser // a spooled body, read from the start; the caller closes it
	data   []byte        // an inline body, decoded
	size   int64
	sha256 string // a spooled body's hash; "" for an inline one
}

// fromBody reports whether the op asked for the request's body, and refuses
// it beside another source.
func fromBody(meta []byte) (asked bool, err error) {
	if !gjson.GetBytes(meta, "from_body").Bool() {
		return false, nil
	}
	for _, k := range []string{"from", "value", "from_sha"} {
		if gjson.GetBytes(meta, k).Exists() {
			return true, fmt.Errorf("give `from_body` or `%s`, not both", k)
		}
	}
	return true, nil
}

// openRequestBody resolves the request's body from the op's input and the
// run's context. The reference is read from the input, never taken on the
// context's word alone: a run that deleted `@web.req.body_ref` has said it
// does not want the body, and reads none on any node.
func openRequestBody(ctx context.Context, in []byte) (requestBody, error) {
	envelope := string(in)
	if ref, ok := webbody.RefFrom(envelope); ok {
		b := webbody.For(ctx, envelope)
		if b == nil {
			return requestBody{}, errRequestBodyGone
		}
		rc, err := b.Open(ctx)
		if errors.Is(err, webbody.ErrGone) {
			return requestBody{}, errRequestBodyGone
		}
		if err != nil {
			return requestBody{}, err
		}
		return requestBody{stream: rc, size: ref.Size, sha256: ref.SHA256}, nil
	}
	inline := gjson.GetBytes(in, webbody.InlinePath)
	if inline.Type != gjson.String || inline.String() == "" {
		return requestBody{}, errNoRequestBody
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(inline.String()))
	if err != nil {
		return requestBody{}, fmt.Errorf("the request's body: base64 decode: %w", err)
	}
	return requestBody{data: data, size: int64(len(data))}, nil
}

// requestBodyBytes is a spooled body's size for the usage record: bytes the
// request sent that its envelope does not hold.
func requestBodyBytes(b *webbody.Body) int64 {
	if b == nil {
		return 0
	}
	return b.Ref().Size
}
