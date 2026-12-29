package auth

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Flags count wherever they are put: before the namespace, after it (as the
// usage text shows), or after a positional target.
func TestKVListFlagOrder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TXCO_PROFILE", "")
	t.Setenv("TXCO_TENANT", "")

	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.Path+"?"+r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("after") == "" {
			fmt.Fprint(w, `{"keys":["a"],"next":"a"}`)
			return
		}
		fmt.Fprint(w, `{"keys":["b"],"next":""}`)
	}))
	defer srv.Close()

	for name, args := range map[string][]string{
		"flags first":           {"list", "--url", srv.URL, "--tenant", "acme", "--limit", "1", "--all", "subs"},
		"flags last":            {"list", "subs", "--url", srv.URL, "--tenant", "acme", "--limit", "1", "--all"},
		"flags on both sides":   {"list", "--tenant", "acme", "subs", "--all", "--url", srv.URL, "--limit=1"},
		"after a target":        {"list", "subs", srv.URL, "--tenant", "acme", "--limit", "1", "--all"},
		"between it and target": {"list", "subs", "--all", srv.URL, "--limit", "1", "--tenant", "acme"},
	} {
		t.Run(name, func(t *testing.T) {
			got = nil
			var out, errOut bytes.Buffer
			if code := RunKV(args, &out, &errOut); code != 0 {
				t.Fatalf("exit %d: %s", code, errOut.String())
			}
			if out.String() != "a\nb\n" {
				t.Errorf("printed %q, want both pages", out.String())
			}
			want := []string{"/v1/tenants/acme/kv/subs?limit=1", "/v1/tenants/acme/kv/subs?after=a&limit=1"}
			if strings.Join(got, " ") != strings.Join(want, " ") {
				t.Errorf("requested %v, want %v", got, want)
			}
		})
	}

	var out, errOut bytes.Buffer
	if code := RunKV([]string{"list", "--all"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "NAMESPACE is required") {
		t.Errorf("no namespace: exit %d, %q", code, errOut.String())
	}
	if code := RunKV([]string{"list", "subs", "--nope"}, &out, &errOut); code != 2 {
		t.Errorf("unknown flag after the namespace: exit %d, want 2", code)
	}
}
