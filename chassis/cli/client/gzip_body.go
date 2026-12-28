package client

import (
	"bytes"
	"compress/gzip"
	"errors"
	"net/http"
	"strings"
)

// minGzipBody is the smallest draft body worth compressing.
const minGzipBody = 8 << 10

// noteGzipDrafts remembers that the chassis reads a gzipped file set: its
// draft response says so with `Accept-Encoding: gzip` (RFC 7694). Every
// deploy opens a draft before it sends files, so there is nothing to probe.
func (c *Client) noteGzipDrafts(h http.Header) {
	for _, v := range strings.Split(h.Get("Accept-Encoding"), ",") {
		if strings.EqualFold(strings.TrimSpace(v), "gzip") {
			c.gzipDrafts.Store(true)
		}
	}
}

// encodeDraftBody returns body ready to send and its Content-Encoding ("" for
// as is). It runs before signing: the signature covers the bytes sent.
func (c *Client) encodeDraftBody(body []byte) ([]byte, string, error) {
	if len(body) < minGzipBody || !c.gzipDrafts.Load() {
		return body, "", nil
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(body); err != nil {
		return nil, "", err
	}
	if err := zw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), "gzip", nil
}

// refusedEncoding reports a chassis that couldn't read the gzipped body. In a
// fleet halfway through an upgrade, the draft and its files may be answered by
// different releases; the older one sees bytes that aren't JSON.
func refusedEncoding(err error) bool {
	var he *HTTPError
	if !errors.As(err, &he) {
		return false
	}
	return he.StatusCode == http.StatusUnsupportedMediaType ||
		(he.StatusCode == http.StatusBadRequest && he.Code == "invalid_json")
}
