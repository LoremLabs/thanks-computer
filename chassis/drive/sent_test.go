package drive

import (
	"strings"
	"testing"
)

func TestSentRoundTrip(t *testing.T) {
	sha := strings.Repeat("0a", 32)
	env := func(v string) string { return `{"_txc":{"web":{"send":` + v + `}}}` }
	for _, s := range []Sent{
		Whole("acme", "dc_1", "dr_1", sha, 0),
		Whole("pony.example-1", "dc_Ci1b3GUF", "dr_Ci1b3GUFBjgEVpPo25AJp", sha, 26214400),
		{"acme", "dc_1", "dr_1", sha, 1000, 0, 1},
		{"acme", "dc_1", "dr_1", sha, 1000, 999, 1},
		{"acme", "dc_1", "dr_1", sha, 1000, 1000, 0},
		{"acme", "dc_1", "dr_1", sha, 1 << 62, 1 << 61, 1 << 61},
	} {
		if got, ok := SentFrom(env(`"` + s.String() + `"`)); !ok || got != s {
			t.Errorf("%+v came back %+v %v", s, got, ok)
		}
	}
	if w := Whole("acme", "dc_1", "dr_1", sha, 7); w.Offset != 0 || w.Length != 7 || w.Size != 7 {
		t.Errorf("Whole = %+v", w)
	}
	head := "drive:acme;dc_1;dr_1;" + sha
	ok := head + ";10;2;3"
	for _, bad := range []string{
		`""`, `null`, `{"tenant":"acme"}`,
		// a blob's reference is not a file's
		`"sha256:` + sha + `;1;private"`,
		`"` + strings.TrimPrefix(ok, "drive:") + `"`,
		`"` + ok + `;x"`,
		`"` + head + `;10"`,
		`"` + head + `;10;2"`,
		`"drive:acme;dc_1;dr_1;zz;10;0;10"`,
		`"` + head + `;-1;0;0"`,
		`"` + head + `;many;0;0"`,
		`"` + head + `;10;-1;3"`,
		`"` + head + `;10;2;-3"`,
		// bytes outside the file
		`"` + head + `;10;11;0"`,
		`"` + head + `;10;0;11"`,
		`"` + head + `;10;8;3"`,
		`"` + head + `;10;9223372036854775807;9223372036854775807"`,
		`"drive:;dc_1;dr_1;` + sha + `;1;0;1"`,
		`"drive:acme;../dc_1;dr_1;` + sha + `;1;0;1"`,
		`"drive:acme;dc_1;..;` + sha + `;1;0;1"`,
		`"drive:ac/me;dc_1;dr_1;` + sha + `;1;0;1"`,
	} {
		if s, read := SentFrom(env(bad)); read {
			t.Errorf("%s read as %+v", bad, s)
		}
	}
	// What is counted is what is sent, not the file's size.
	if SentBytes(`{}`) != 0 || SentBytes(env(`"`+ok+`"`)) != 3 {
		t.Error("SentBytes")
	}
}
