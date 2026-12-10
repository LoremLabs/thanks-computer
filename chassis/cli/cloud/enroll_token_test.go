package cloud

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loremlabs/thanks-computer/chassis/cli/auth"
)

// enrollServer is a chassis enroll endpoint that records what it was sent.
// refuse, when set, is the answer in place of success.
type enrollServer struct {
	*httptest.Server
	got    []map[string]any
	refuse func(body map[string]any) (int, map[string]any)
}

func newEnrollServer(t *testing.T) *enrollServer {
	t.Helper()
	s := &enrollServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/oauth/enroll" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.got = append(s.got, body)
		w.Header().Set("Content-Type", "application/json")
		if s.refuse != nil {
			if code, resp := s.refuse(body); code != 0 {
				w.WriteHeader(code)
				_ = json.NewEncoder(w).Encode(resp)
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"chassis_url": s.URL, "tenant_slug": body["tenant_slug"],
			"actor_id": "actor_test", "key_id": "key_test",
			"capabilities": []string{"opstack:*:*"},
		})
	}))
	t.Cleanup(s.Close)
	return s
}

// initKey makes the profile's key as a machine does, and returns its
// thumbprint.
func initKey(t *testing.T, name string) string {
	t.Helper()
	var out, errb bytes.Buffer
	if code := auth.Dispatch([]string{"init", "--name", name, "--thumbprint"}, &out, &errb); code != 0 {
		t.Fatalf("auth init: exit %d: %s", code, errb.String())
	}
	return strings.TrimSpace(out.String())
}

func TestResolveEnrollEndpointOrder(t *testing.T) {
	advertised := &oidcConfig{EnrollEndpoint: "https://cloud.example/enroll"}
	for name, tc := range map[string]struct {
		cfg     *oidcConfig
		chassis string
		dev     bool
		want    string
	}{
		"--chassis beats discovery": {advertised, "https://mine.example/", false, "https://mine.example" + enrollPath},
		"discovery beats --dev":     {advertised, "", true, "https://cloud.example/enroll"},
		"discovery alone":           {advertised, "", false, "https://cloud.example/enroll"},
		"--dev with no discovery":   {nil, "", true, devEnrollEndpoint},
		"nothing given":             {nil, "", false, defaultEnrollEndpoint},
		"--chassis with no session": {nil, "http://localhost:8191", false, "http://localhost:8191" + enrollPath},
	} {
		if got := resolveEnrollEndpoint(tc.cfg, tc.chassis, tc.dev); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}

func TestReadIDToken(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Setenv(idTokenEnv, "")
	if _, given, err := readIDToken("", strings.NewReader("")); given || err != nil {
		t.Fatalf("nothing given: given=%v err=%v", given, err)
	}

	// A file, with the newline an editor or `echo` leaves.
	if tok, given, err := readIDToken(write("ok", "aaa.bbb.ccc\n"), nil); !given || err != nil || tok != "aaa.bbb.ccc" {
		t.Fatalf("file: %q given=%v err=%v", tok, given, err)
	}
	if tok, _, err := readIDToken("-", strings.NewReader("  ddd.eee.fff \n")); err != nil || tok != "ddd.eee.fff" {
		t.Fatalf("stdin: %q err=%v", tok, err)
	}
	t.Setenv(idTokenEnv, "ggg.hhh.iii")
	if tok, given, err := readIDToken("", nil); !given || err != nil || tok != "ggg.hhh.iii" {
		t.Fatalf("env: %q given=%v err=%v", tok, given, err)
	}
	// The flag wins over the environment.
	if tok, _, _ := readIDToken(write("flag", "from.the.file"), nil); tok != "from.the.file" {
		t.Fatalf("flag over env: %q", tok)
	}

	for name, path := range map[string]string{
		"empty":    write("empty", " \n"),
		"two":      write("two", "aaa.bbb.ccc\nddd.eee.fff\n"),
		"too long": write("long", strings.Repeat("a", maxIDTokenBytes+10)),
		"missing":  filepath.Join(dir, "nope"),
	} {
		if _, given, err := readIDToken(path, nil); !given || err == nil {
			t.Errorf("%s: given=%v err=%v, want an error", name, given, err)
		}
	}
}

// TestEnrollWithTokenFile is the machine's flow end to end: make the key,
// enroll with a token from a file, and find the profile written, with no
// cloud session read or stored.
func TestEnrollWithTokenFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TXCO_HOME", home)
	t.Setenv(idTokenEnv, "")
	srv := newEnrollServer(t)
	jkt := initKey(t, "bakery")
	if len(jkt) != 43 {
		t.Fatalf("thumbprint = %q, want 43 base64url characters", jkt)
	}
	// Running it again names the same key and makes no new one.
	if again := initKey(t, "bakery"); again != jkt {
		t.Fatalf("second --thumbprint = %q, want %q", again, jkt)
	}

	tokFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokFile, []byte("hdr.claims.sig\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := runEnroll([]string{"--id-token-file", tokFile, "--tenant", "op-bakery", "--profile", "bakery", "--chassis", srv.URL}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if len(srv.got) != 1 {
		t.Fatalf("%d requests, want 1", len(srv.got))
	}
	sent := srv.got[0]
	if sent["id_token"] != "hdr.claims.sig" || sent["tenant_slug"] != "op-bakery" {
		t.Errorf("sent %v", sent)
	}

	// The key sent is the profile's own, the one the thumbprint named.
	meta, err := auth.LoadMeta(filepath.Join(home, "keys", "bakery.ed25519.meta.json"))
	if err != nil {
		t.Fatalf("profile meta: %v", err)
	}
	if meta.PublicKeyB64 != sent["public_key"] || meta.DefaultTenant != "op-bakery" || meta.ActorID != "actor_test" {
		t.Errorf("meta = %+v, sent key %v", meta, sent["public_key"])
	}
	if want := filepath.Join(home, "keys", "bakery.ed25519"); meta.KeyPath != want {
		t.Errorf("key path = %s, want %s", meta.KeyPath, want)
	}
	if _, err := os.Stat(filepath.Join(home, "cloud")); !os.IsNotExist(err) {
		t.Errorf("a cloud session directory was made: %v", err)
	}
	if strings.Contains(out.String()+errb.String(), "hdr.claims.sig") {
		t.Error("the token was printed")
	}
}

func TestEnrollWithTokenFromStdinTakesTheSuggestion(t *testing.T) {
	t.Setenv("TXCO_HOME", t.TempDir())
	srv := newEnrollServer(t)
	srv.refuse = func(body map[string]any) (int, map[string]any) {
		if s, _ := body["tenant_slug"].(string); s == "" {
			return http.StatusConflict, map[string]any{
				"error": "tenant_slug_required", "detail": map[string]any{"suggested_tenant_slug": "op-shop"},
			}
		}
		return 0, nil
	}
	initKey(t, "shop")
	t.Setenv(idTokenEnv, "env.token.here")

	var out, errb bytes.Buffer
	if code := runEnroll([]string{"--profile", "shop", "--chassis", srv.URL}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if len(srv.got) != 2 || srv.got[1]["tenant_slug"] != "op-shop" || srv.got[1]["id_token"] != "env.token.here" {
		t.Fatalf("requests = %v", srv.got)
	}
}

func TestEnrollWithTokenRefusals(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TXCO_HOME", home)
	t.Setenv(idTokenEnv, "a.b.c")
	srv := newEnrollServer(t)

	run := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := runEnroll(append(args, "--chassis", srv.URL), &out, &errb)
		return code, errb.String()
	}

	if code, msg := run(); code == 0 || !strings.Contains(msg, "--profile is required") {
		t.Errorf("no profile: exit %d: %s", code, msg)
	}
	// No key yet: say how to make one, and send nothing.
	if code, msg := run("--profile", "nokey"); code == 0 || !strings.Contains(msg, "txco auth init --name nokey --thumbprint") {
		t.Errorf("no key: exit %d: %s", code, msg)
	}
	if len(srv.got) != 0 {
		t.Fatalf("%d requests before a key existed", len(srv.got))
	}

	initKey(t, "bakery")
	keyFile := filepath.Join(home, "keys", "bakery.ed25519")

	// The chassis's own reason reaches the person, not a status and a map.
	srv.refuse = func(map[string]any) (int, map[string]any) {
		return http.StatusUnauthorized, map[string]any{"error": "invalid_token", "detail": map[string]any{
			"reason": "key_claim_mismatch", "hint": "the token names another key",
		}}
	}
	if code, msg := run("--profile", "bakery", "--tenant", "op-bakery"); code == 0 ||
		!strings.Contains(msg, "key_claim_mismatch") || !strings.Contains(msg, "the token names another key") {
		t.Errorf("refused token: exit %d: %s", code, msg)
	}
	// A refused enroll leaves the machine's key where it was.
	if _, err := os.Stat(keyFile); err != nil {
		t.Fatalf("the key is gone after a refused enroll: %v", err)
	}

	srv.refuse = func(map[string]any) (int, map[string]any) {
		return http.StatusConflict, map[string]any{"error": "tenant_slug_invalid", "detail": map[string]any{
			"slug_prefix": "op-", "suggested_tenant_slug": "op-bakery",
		}}
	}
	if code, msg := run("--profile", "bakery", "--tenant", "bakery"); code == 0 ||
		!strings.Contains(msg, `must start with "op-"`) || !strings.Contains(msg, "--tenant op-bakery") {
		t.Errorf("unprefixed slug: exit %d: %s", code, msg)
	}
	if _, err := os.Stat(filepath.Join(home, "keys", "bakery.ed25519.meta.json")); !os.IsNotExist(err) {
		t.Errorf("a refused enroll wrote a profile: %v", err)
	}
}
