package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDeactivateNotesLiveHostname: after a deactivate, the reminder shows
// only when the stack's web address is still on, and never in --json output.
func TestDeactivateNotesLiveHostname(t *testing.T) {
	cases := []struct {
		name, stack, record string
		status              int
		args                []string
		want                bool
	}{
		{"address on", "hello", `{"name":"hello","mint_hostname":true}`, 200, nil, true},
		{"address off", "hello", `{"name":"hello","mint_hostname":false}`, 200, nil, false},
		{"older server", "hello", `{"name":"hello"}`, 200, nil, false},
		{"lookup fails", "hello", `{"error":"x"}`, 500, nil, false},
		{"nested inlet has no address", "hello/_mail", `{"name":"hello/_mail","mint_hostname":true}`, 200, nil, false},
		{"json", "hello", `{"name":"hello","mint_hostname":true}`, 200, []string{"--json"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			activated := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/activate"):
					activated = true
					_, _ = io.WriteString(w, `{"version_number":2,"prior_version_number":1}`)
				case r.Method == http.MethodGet:
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.record)
				default:
					_, _ = io.WriteString(w, `{"version_number":2}`)
				}
			}))
			defer srv.Close()
			t.Setenv("TXCO_PROFILE", "")
			var out, errb bytes.Buffer
			args := append([]string{"--addr", srv.URL, "--user", "u", "--pass", "p", "--yes", tc.stack}, tc.args...)
			if got := runDeactivate(args, &out, &errb); got != 0 || !activated {
				t.Fatalf("exit %d, activated=%v, stderr=%s", got, activated, errb.String())
			}
			if got := strings.Contains(out.String(), "web=false --force"); got != tc.want {
				t.Fatalf("reminder shown=%v, want %v:\n%s", got, tc.want, out.String())
			}
		})
	}
}
