package blob

import (
	"strings"
	"testing"
)

func TestSentRoundTrip(t *testing.T) {
	sha := strings.Repeat("0a", 32)
	env := func(v string) string { return `{"_txc":{"web":{"send":` + v + `}}}` }
	for _, s := range []Sent{{sha, 0, false}, {sha, 76698, true}} {
		if got, ok := SentFrom(env(`"` + s.String() + `"`)); !ok || got != s {
			t.Errorf("%+v came back %+v %v", s, got, ok)
		}
	}
	for _, bad := range []string{`""`, `null`, `{"sha256":"` + sha + `"}`, `"sha256:zz;1;public"`,
		`"sha256:` + sha + `;-1;public"`, `"sha256:` + sha + `;1"`, `"` + sha + `;1;public"`} {
		if s, ok := SentFrom(env(bad)); ok {
			t.Errorf("%s read as %+v", bad, s)
		}
	}
	if SentBytes(`{}`) != 0 || SentBytes(env(`"`+Sent{sha, 7, false}.String()+`"`)) != 7 {
		t.Error("SentBytes")
	}
}
