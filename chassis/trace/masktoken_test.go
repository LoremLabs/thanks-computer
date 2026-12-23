package trace

import (
	"strings"
	"testing"
)

// A URL whose path ends in what is shaped as an upload link's token has it
// masked, in the request's first record and every step's, and in nothing
// else: a shorter or longer segment, one not at the end, or anything with
// a character outside [a-z2-7], is left as it was.
func TestMaskToken(t *testing.T) {
	tok := "abcdefghijklmnopqrst234567"
	for in, want := range map[string]string{
		"/i/" + tok:                  "/i/<token>",
		"/i/" + tok + "?x=1":         "/i/<token>?x=1",
		"GET chat.example/i/" + tok:  "GET chat.example/i/<token>",
		"/" + tok:                    "/<token>",
		"/i/" + tok + "/more":        "/i/" + tok + "/more",
		"/i/" + tok + "a":            "/i/" + tok + "a",
		"/i/" + tok[1:]:              "/i/" + tok[1:],
		"/i/" + strings.ToUpper(tok): "/i/" + strings.ToUpper(tok),
		"/i/" + tok[:25] + "1":       "/i/" + tok[:25] + "1",
		"/motd":                      "/motd",
		"":                           "",
	} {
		if got := MaskToken(in); got != want {
			t.Errorf("MaskToken(%q) = %q, want %q", in, got, want)
		}
	}

	rec := `{"payload":{"x":1},"_txc":{"src":"http","web":{"req":{"method":"GET","url":{"path":"/i/` + tok + `","full":"/i/` + tok + `?a=b"},"host":"chat.example"}}}}`
	orig := rec
	out := string(Scrub([]byte(rec)))
	if strings.Contains(out, tok) || !strings.Contains(out, `"path":"/i/<token>"`) || !strings.Contains(out, `"full":"/i/<token>?a=b"`) {
		t.Errorf("scrubbed: %s", out)
	}
	if rec != orig {
		t.Error("Scrub changed its input")
	}
	// The same without a _txc it can work inside: the whole record.
	whole := `{"_txc":{"web":{"req":{"url":{"path":"/i/` + tok + `"}}}},"_txc":{}}`
	if out := string(Scrub([]byte(whole))); strings.Count(out, tok) > 0 {
		t.Errorf("scrubbed whole: %s", out)
	}
	// A path that isn't one is left, byte for byte.
	plain := []byte(`{"_txc":{"web":{"req":{"url":{"path":"/motd","full":"/motd?room=lobby"}}}}}`)
	if out := Scrub(plain); string(out) != string(plain) {
		t.Errorf("an ordinary path: %s", out)
	}
}
