package auth

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// A key as Apple issues one (.p8): a PEM block over several lines. The
// key itself is made up.
const testPEM = "-----BEGIN PRIVATE KEY-----\n" +
	"MIGTAgEAMBMGByqGSM49AgEGCCqGSM49AwEHBHkwdwIBAQQgAAAAAAAAAAAAAAAA\n" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n" +
	"AAAAAAAA\n" +
	"-----END PRIVATE KEY-----"

func TestReadSecretStream(t *testing.T) {
	for name, tc := range map[string]struct {
		in, want, err string
	}{
		"one line":                  {in: "sk_live_123\n", want: "sk_live_123"},
		"no newline at all":         {in: "sk_live_123", want: "sk_live_123"},
		"a PEM key, whole":          {in: testPEM + "\n", want: testPEM},
		"a JSON blob over lines":    {in: "{\n  \"a\": 1\n}\n", want: "{\n  \"a\": 1\n}"},
		"surrounding space":         {in: "\n  value \n\n", want: "value"},
		"nothing":                   {in: "", err: "empty value on stdin"},
		"only whitespace":           {in: " \n\t\n", err: "empty value on stdin"},
		"exactly the limit":         {in: strings.Repeat("a", maxSecretValueBytes), want: strings.Repeat("a", maxSecretValueBytes)},
		"one byte past the limit":   {in: strings.Repeat("a", maxSecretValueBytes+1), err: "over 64 KiB"},
		"far past the limit":        {in: strings.Repeat("a", 4*maxSecretValueBytes), err: "over 64 KiB"},
		"interior blank lines kept": {in: "a\n\nb", want: "a\n\nb"},
	} {
		got, err := readSecretStream(strings.NewReader(tc.in))
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: err %v, want one saying %q", name, err, tc.err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, tc.want)
		}
	}
}

// lineReader hands out lines the way term.ReadPassword does: one per
// call, without the newline, then an error once they run out.
func lineReader(lines ...string) (func() ([]byte, error), *int) {
	n := 0
	return func() ([]byte, error) {
		if n == len(lines) {
			return nil, io.EOF
		}
		n++
		return []byte(lines[n-1]), nil
	}, &n
}

func TestReadSecretLines(t *testing.T) {
	pemLines := strings.Split(testPEM, "\n")

	t.Run("one line", func(t *testing.T) {
		read, n := lineReader("  sk_live_123 ", "the next command")
		got, err := readSecretLines(read)
		if err != nil || got != "sk_live_123" {
			t.Fatalf("got %q, %v", got, err)
		}
		if *n != 1 {
			t.Errorf("read %d lines; a one-line value reads one", *n)
		}
	})

	t.Run("a pasted PEM key is read to its END line", func(t *testing.T) {
		read, n := lineReader(append(pemLines, "the next command")...)
		got, err := readSecretLines(read)
		if err != nil || got != testPEM {
			t.Fatalf("got %q, %v; want the whole key", got, err)
		}
		if *n != len(pemLines) {
			t.Errorf("read %d lines, want %d: nothing past END", *n, len(pemLines))
		}
	})

	t.Run("a PEM key without its END line", func(t *testing.T) {
		read, _ := lineReader(pemLines[:3]...)
		if _, err := readSecretLines(read); err == nil || !strings.Contains(err.Error(), "-----END") {
			t.Fatalf("err %v, want one about the missing END line", err)
		}
	})

	t.Run("a PEM block past the limit", func(t *testing.T) {
		lines := []string{"-----BEGIN PRIVATE KEY-----"}
		for i := 0; i <= maxSecretValueBytes/64; i++ {
			lines = append(lines, strings.Repeat("A", 64))
		}
		read, _ := lineReader(append(lines, "-----END PRIVATE KEY-----")...)
		if _, err := readSecretLines(read); err == nil || !strings.Contains(err.Error(), "over 64 KiB") {
			t.Fatalf("err %v, want one about the size", err)
		}
	})

	t.Run("dashes that open no block", func(t *testing.T) {
		read, n := lineReader("-----BEGIN but not a block", "more")
		got, err := readSecretLines(read)
		if err != nil || got != "-----BEGIN but not a block" || *n != 1 {
			t.Fatalf("got %q, %v after %d lines", got, err, *n)
		}
	})

	t.Run("empty", func(t *testing.T) {
		read, _ := lineReader("   ")
		if _, err := readSecretLines(read); err == nil || !strings.Contains(err.Error(), "empty value") {
			t.Fatalf("err %v", err)
		}
	})

	t.Run("the terminal fails", func(t *testing.T) {
		boom := errors.New("boom")
		if _, err := readSecretLines(func() ([]byte, error) { return nil, boom }); !errors.Is(err, boom) {
			t.Fatalf("err %v, want boom wrapped", err)
		}
	})
}

// `secrets set NAME < key.p8` stores the whole key, not its first line.
func TestSecretsSetStoresAPipedPEMWhole(t *testing.T) {
	t.Setenv("TXCO_HOME", t.TempDir())
	t.Setenv("TXCO_PROFILE", "")

	var got struct {
		Name, Value string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/tenants/default/secrets" {
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"secret":{"name":"APNS_KEY","version_no":1}}`))
	}))
	defer srv.Close()

	// stdin is a file holding the key, as `< AuthKey.p8` makes it.
	f, err := os.CreateTemp(t.TempDir(), "AuthKey_*.p8")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(testPEM + "\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = old }()

	var stdout, stderr bytes.Buffer
	if code := runTenantSecrets([]string{"set", "--url", srv.URL, "APNS_KEY"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if got.Name != "APNS_KEY" || got.Value != testPEM {
		t.Fatalf("the chassis was sent %q = %q, want the whole key", got.Name, got.Value)
	}
	if strings.Contains(stdout.String()+stderr.String(), "MIGTAgEA") {
		t.Errorf("the value was printed:\n%s%s", stdout.String(), stderr.String())
	}
}
