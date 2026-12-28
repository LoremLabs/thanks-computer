package client

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The file set goes up gzipped only to a chassis that says it reads that, and
// plain again when the one that answers the PUT turns out not to.
func TestPutDraftFilesGzip(t *testing.T) {
	big := []StackFile{{Path: "FILES/index.html", Content: strings.Repeat("<p>hello</p>\n", 4000)}}
	small := []StackFile{{Path: "FILES/index.html", Content: "<p>hello</p>"}}
	for _, tc := range []struct {
		name      string
		advertise string
		readsGzip bool
		files     []StackFile
		want      string // Content-Encoding of each PUT, in order
	}{
		{"new chassis", "gzip", true, big, "gzip"},
		{"older chassis", "", false, big, "plain"},
		{"small body", "gzip", true, small, "plain"},
		{"fleet mid-upgrade", "gzip", false, big, "gzip plain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var puts []string
			var got putFilesReq
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					if tc.advertise != "" {
						w.Header().Set("Accept-Encoding", tc.advertise)
					}
					_, _ = w.Write([]byte(`{"version_number":1}`))
					return
				}
				var body io.Reader = r.Body
				enc := "plain"
				if e := r.Header.Get("Content-Encoding"); e != "" {
					enc = e
					if tc.readsGzip {
						body, _ = gzip.NewReader(r.Body)
					}
				}
				puts = append(puts, enc)
				if err := json.NewDecoder(body).Decode(&got); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid_json"}`))
					return
				}
				_, _ = w.Write([]byte(`{"manifest_hash":"h"}`))
			}))
			defer srv.Close()
			c := New(Target{Addr: srv.URL, Tenant: "default"})
			n, err := c.CreateDraft(context.Background(), "web", "active")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.PutDraftFiles(context.Background(), "web", n, tc.files); err != nil {
				t.Fatal(err)
			}
			if s := strings.Join(puts, " "); s != tc.want {
				t.Errorf("PUTs sent as %q, want %q", s, tc.want)
			}
			if len(got.Files) != 1 || got.Files[0].Content != tc.files[0].Content {
				t.Errorf("the chassis read different files")
			}
		})
	}
}
