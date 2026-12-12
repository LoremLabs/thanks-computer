package openai

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/chat"
	"github.com/loremlabs/thanks-computer/chassis/chat/openairesp"
)

// runResponses executes one request against /v1/responses (WITH api =
// "responses"). Same key, same retry rule and same error mapping as the
// Chat Completions path; the body and the answer are chat/openairesp's.
//
// A tool turn of the transcript is sent as bare function_call items: no
// reasoning item, no item ids. The provider accepts that and reasons
// afresh (asked 2026-12-12, gpt-6-luna and gpt-6.2-sol).
func (b *backend) runResponses(ctx context.Context, req chat.Request, model string, apiKey []byte) (chat.Response, error) {
	bodyBytes, err := openairesp.BuildBody(req, model, nil)
	if err != nil {
		return chat.Response{}, fmt.Errorf("openai: marshal request: %w", err)
	}

	start := time.Now()
	resp, retries, runErr := b.doWithSimpleRetry(ctx, responsesEndpoint, apiKey, bodyBytes)
	latencyMS := time.Since(start).Milliseconds()
	partial := chat.Response{Retries: retries, LatencyMS: latencyMS, Provider: b.Name(), Model: model}
	if runErr != nil {
		return partial, runErr
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode == http.StatusUnauthorized {
		// Discard body — may quote a prefix of the submitted key.
		return partial, chat.ErrAuthFailed
	}
	if resp.StatusCode >= 400 {
		return partial, &chat.ProviderHTTPError{StatusCode: resp.StatusCode, Body: sanitizeBody(respBody)}
	}

	parsed, perr := openairesp.ParseResponse(respBody, b.Name(), model, latencyMS, retries)
	if perr != nil {
		return parsed.Response, perr
	}
	out := parsed.Response
	// Undo the nullable wrapping strict decoding needed, and say how the
	// schema went out.
	openairesp.ApplyStrict(req, &out)
	out.SchemaMode = openairesp.SchemaMode(req)
	return out, nil
}
