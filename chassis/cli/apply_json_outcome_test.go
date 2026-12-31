package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/loremlabs/thanks-computer/chassis/cli/state"
)

// A CI job reads --json and nothing else. These pin what it can learn there:
// the stack's address after a deploy, and a refusal told apart from a failure.

// outcomeJSON is the part of a deploy result a CI job branches on.
type outcomeJSON struct {
	Stack     string `json:"stack"`
	Version   int64  `json:"version"`
	Activated bool   `json:"activated"`
	URL       string `json:"url"`
	Refused   bool   `json:"refused"`
	Failed    bool   `json:"failed"`
	Reason    string `json:"reason"`
}

// outcomeChassis walks a deploy as deployChassis does, with the activate
// answer chosen by the test.
func outcomeChassis(t *testing.T, activateStatus int, activateBody string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/draft"):
			_, _ = w.Write([]byte(`{"version_number":3}`))
		case strings.HasSuffix(r.URL.Path, "/files"):
			_, _ = w.Write([]byte(`{"manifest_hash":"abc"}`))
		case strings.HasSuffix(r.URL.Path, "/validate"):
			_, _ = w.Write([]byte(`{"ok":true,"checked":1}`))
		case strings.HasSuffix(r.URL.Path, "/activate"):
			w.WriteHeader(activateStatus)
			_, _ = w.Write([]byte(activateBody))
		case strings.HasSuffix(r.URL.Path, "/stacks"):
			_, _ = w.Write([]byte(`{"stacks":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestPushJSONCarriesTheAddress(t *testing.T) {
	t.Setenv("TXCO_HOME", t.TempDir())
	root := t.TempDir()
	writeStackFixture(t, root, "api", "0", "root", `EMIT .ok = "yes"`)
	srv := outcomeChassis(t, http.StatusOK,
		`{"version_number":3,"prior_version_number":2,"structured_url":"https://api-abc123.stacks.example"}`)

	var out, errb bytes.Buffer
	if code := runPush([]string{"api", root, "--addr", srv.URL, "--json"}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d, want 0; stderr=%q", code, errb.String())
	}
	var got outcomeJSON
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("stdout is not a JSON object: %v\n%s", err, out.String())
	}
	if !got.Activated || got.URL != "https://api-abc123.stacks.example" {
		t.Errorf("got %+v, want activated with the address", got)
	}
	if got.Refused || got.Failed || got.Reason != "" {
		t.Errorf("a deploy that worked carries no refusal or failure: %+v", got)
	}
	// A chassis that mints no address leaves the key out, as before.
	if strings.Contains(out.String(), `"refused"`) || strings.Contains(out.String(), `"failed"`) {
		t.Errorf("unset outcome keys must be omitted: %s", out.String())
	}
}

func TestPushJSONTellsStackMovedFromAFailure(t *testing.T) {
	t.Setenv("TXCO_HOME", t.TempDir())
	root := t.TempDir()
	writeStackFixture(t, root, "api", "0", "root", `EMIT .ok = "yes"`)

	// The chassis's own check at activation: another deploy landed first.
	srv := outcomeChassis(t, http.StatusConflict, `{"error":"stack_moved"}`)
	var out, errb bytes.Buffer
	code := runPush([]string{"api", root, "--addr", srv.URL, "--json", "--retries", "0"}, &out, &errb)
	if code == 0 {
		t.Fatalf("a refused deploy must exit non-zero; stdout=%s", out.String())
	}
	var got outcomeJSON
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("stdout is not a JSON object: %v\n%s", err, out.String())
	}
	if got.Stack != "api" || !got.Refused || got.Reason != "stack_moved" || got.Activated || got.Failed {
		t.Errorf("got %+v, want refused with reason stack_moved", got)
	}
	if got.Version != 3 {
		t.Errorf("version = %d, want the draft left behind (3)", got.Version)
	}

	// Any other answer at activation is a failure, not a refusal.
	srv2 := outcomeChassis(t, http.StatusForbidden, `{"error":"capability_denied"}`)
	out.Reset()
	errb.Reset()
	if code := runPush([]string{"api", root, "--addr", srv2.URL, "--json", "--retries", "0"}, &out, &errb); code == 0 {
		t.Fatalf("a failed deploy must exit non-zero; stdout=%s", out.String())
	}
	got = outcomeJSON{}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("stdout is not a JSON object: %v\n%s", err, out.String())
	}
	if got.Stack != "api" || !got.Failed || got.Refused || got.Activated {
		t.Errorf("got %+v, want failed", got)
	}
}

func TestApplyJSONReportsTheGuardsRefusal(t *testing.T) {
	t.Setenv("TXCO_HOME", t.TempDir())
	root := t.TempDir()
	writeStackFixture(t, root, "demo", "100", "x", `EMIT .ok = "yes"`)
	srv, drafts := fakeMovedAdmin(t)
	if err := state.Save(root, "demo", state.Key(srv.URL, "default"), state.State{VersionNumber: 5, ParentVersionNumber: 5, ManifestHash: "old"}); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := runApply([]string{"--target", srv.URL, "--tenant", "default", "--yes", "--json", root}, &out, &errb); code == 0 {
		t.Fatalf("exit=0, want non-zero (refused); stdout=%s", out.String())
	}
	// apply emits an array, one entry for each stack it looked at.
	var got []outcomeJSON
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("stdout is not a JSON array: %v\n%s", err, out.String())
	}
	if len(got) != 1 || got[0].Stack != "demo" || !got[0].Refused || got[0].Reason != "not_fast_forward" {
		t.Fatalf("got %+v, want one refused entry with reason not_fast_forward", got)
	}
	if *drafts != 0 {
		t.Fatal("a refused apply created a draft")
	}
}
