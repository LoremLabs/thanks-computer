package feed

import (
	"strings"
	"testing"
)

func TestClean(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"  says:\tI'll look\nat it  ", "says: I'll look at it"},
		{"\x1b]0;owned\x07title\x1b[2Jgone", "]0;ownedtitle[2Jgone"},
		{"a‮b⁦c", "abc"},
		{strings.Repeat("x", 20), strings.Repeat("x", 9) + "…"},
	} {
		max := 100
		if len(c.in) == 20 {
			max = 10
		}
		if got := Clean(c.in, max); got != c.want {
			t.Errorf("Clean(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestPaint(t *testing.T) {
	if got := Paint("$ npm test · exit 0 · 2.1s"); !strings.Contains(got, cyan+"$ npm test"+reset) || !strings.Contains(got, green+"exit 0 · 2.1s"+reset) {
		t.Errorf("a command that passed: %q", got)
	}
	if got := Paint("$ npm test · exit 1 · 0.4s"); !strings.Contains(got, red+"exit 1 · 0.4s") {
		t.Errorf("a command that failed: %q", got)
	}
	if got := Paint("$ ls · not_allowed"); !strings.Contains(got, red+"not_allowed") {
		t.Errorf("a command that did not run: %q", got)
	}
	if got := Paint("  runs: Bash npm test"); !strings.HasPrefix(got, "  "+yellow+"runs:") {
		t.Errorf("an agent's command: %q", got)
	}
	if got := Paint("something else"); got != "something else" {
		t.Errorf("a line it does not know: %q", got)
	}
}
