package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// ErrTraceStreamUnavailable is TraceStream against a chassis whose trace
// store has no live feed (the file store): list its traces instead.
var ErrTraceStreamUnavailable = errors.New("this chassis's trace store has no live stream")

// TraceStreamEvent is one finished trace off the live stream. Raw is the
// whole event as the chassis sent it, steps and bodies included.
type TraceStreamEvent struct {
	TraceSummary
	Error string          `json:"error,omitempty"`
	Raw   json.RawMessage `json:"-"`
}

// TraceStreamBatch is one answer of the live stream. NextCursor can move on
// with no Events: the traces it passed were other tenants'.
type TraceStreamBatch struct {
	Events     []TraceStreamEvent
	NextCursor string
}

// TraceStream asks once for the traces that finished after cursor, waiting up
// to wait for the first. It returns nil when none came. An empty cursor
// answers first with what the chassis still holds of recent ones. Keep wait
// well under the client's 30s timeout, which also covers reading the answer.
func (c *Client) TraceStream(ctx context.Context, cursor string, wait time.Duration) (*TraceStreamBatch, error) {
	params := url.Values{"wait": {strconv.FormatInt(wait.Milliseconds(), 10)}}
	if cursor != "" {
		params.Set("cursor", cursor)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.tracesURL("/stream")+"?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if err := c.applyAuth(req, nil); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusAccepted:
		return nil, nil
	default:
		err := decodeError(resp)
		// A 404 that names no error is the endpoint's absence; one that
		// does (tenant_not_found) is an answer about the request.
		var he *HTTPError
		if errors.As(err, &he) && he.StatusCode == http.StatusNotFound && he.Code == "" {
			return nil, ErrTraceStreamUnavailable
		}
		return nil, err
	}
	var body struct {
		Events     []json.RawMessage `json:"events"`
		NextCursor string            `json:"next_cursor"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("decode trace stream response: %w", err)
	}
	out := &TraceStreamBatch{NextCursor: body.NextCursor, Events: make([]TraceStreamEvent, len(body.Events))}
	for i, raw := range body.Events {
		if err := json.Unmarshal(raw, &out.Events[i]); err != nil {
			return nil, fmt.Errorf("decode trace stream event: %w", err)
		}
		out.Events[i].Raw = raw
	}
	return out, nil
}
