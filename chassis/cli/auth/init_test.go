package auth

import (
	"bytes"
	"crypto/ed25519"
	"strings"
	"testing"

	"github.com/loremlabs/thanks-computer/chassis/oidc"
)

// TestInitPrintsTheThumbprint — the thumbprint `init` prints is the one of
// the key it wrote, the plain form still refuses to overwrite, and
// --thumbprint names an existing key without touching it.
func TestInitPrintsTheThumbprint(t *testing.T) {
	t.Setenv("TXCO_HOME", t.TempDir())

	var out, errb bytes.Buffer
	if code := runInit([]string{"--name", "m1"}, &out, &errb); code != 0 {
		t.Fatalf("init: exit %d: %s", code, errb.String())
	}
	fields := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if k, v, ok := strings.Cut(line, ": "); ok {
			fields[k] = v
		}
	}
	keyPath, _ := KeyPath("m1")
	if fields["key"] != keyPath || fields["public_key_b64"] == "" || fields["thumbprint"] == "" {
		t.Fatalf("output = %q", out.String())
	}
	priv, err := LoadPrivateKey(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := oidc.KeyThumbprint(priv.Public().(ed25519.PublicKey))
	if fields["thumbprint"] != want {
		t.Errorf("thumbprint = %s, want the written key's %s", fields["thumbprint"], want)
	}

	// The plain form does not overwrite.
	out.Reset()
	if code := runInit([]string{"--name", "m1"}, &out, &errb); code == 0 {
		t.Fatal("a second plain init overwrote the key")
	}
	// --thumbprint prints the existing key's, alone, and keeps the key.
	out.Reset()
	if code := runInit([]string{"--name", "m1", "--thumbprint"}, &out, &errb); code != 0 || strings.TrimSpace(out.String()) != want {
		t.Fatalf("--thumbprint on an existing key: exit %d out=%q", code, out.String())
	}
	again, err := LoadPrivateKey(keyPath)
	if err != nil || !again.Equal(priv) {
		t.Fatalf("the key changed: err=%v", err)
	}
	// And makes one when there is none.
	out.Reset()
	if code := runInit([]string{"--name", "m2", "--thumbprint"}, &out, &errb); code != 0 || len(strings.TrimSpace(out.String())) != 43 {
		t.Fatalf("--thumbprint on a new name: exit %d out=%q", code, out.String())
	}
	if p, _ := KeyPath("m2"); !fileExists(t, p) {
		t.Fatal("--thumbprint made no key for a new name")
	}
}

func fileExists(t *testing.T, p string) bool {
	t.Helper()
	_, err := LoadPrivateKey(p)
	return err == nil
}
