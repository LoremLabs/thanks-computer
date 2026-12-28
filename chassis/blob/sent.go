package blob

import (
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

// SentPath is where txco://blob/send leaves its reference for the web head.
// It is outside `_txc.web.res` on purpose: everything there is the author's to
// write, and the content store is shared by every tenant, so an author who
// could write a hash here could read another tenant's bytes.
const SentPath = "_txc.web.send"

// Sent names the blob an HTTP answer's body is, in place of the body.
type Sent struct {
	SHA256 string
	Size   int64
	// Public: the answer's Cache-Control lets anyone keep it, so this node
	// may keep the bytes too (filecas.WithDiskCache).
	Public bool
}

// String is the reference as the envelope holds it. One string, not an
// object: the outputs of a scope's ops deep-merge, and two sends must never
// leave one blob's hash beside the other's `public`.
func (s Sent) String() string {
	who := "private"
	if s.Public {
		who = "public"
	}
	return "sha256:" + s.SHA256 + ";" + strconv.FormatInt(s.Size, 10) + ";" + who
}

// SentFrom reads the reference out of a run's final envelope.
func SentFrom(envelope string) (Sent, bool) {
	v := gjson.Get(envelope, SentPath)
	if v.Type != gjson.String {
		return Sent{}, false
	}
	parts := strings.Split(v.String(), ";")
	if len(parts) != 3 {
		return Sent{}, false
	}
	sha, ok := strings.CutPrefix(parts[0], "sha256:")
	size, err := strconv.ParseInt(parts[1], 10, 64)
	if !ok || !ValidSha256(sha) || err != nil || size < 0 {
		return Sent{}, false
	}
	return Sent{SHA256: sha, Size: size, Public: parts[2] == "public"}, true
}

// SentBytes is how much a run's answer sends beyond its envelope, for its
// usage record: the size of the blob, 0 without one.
func SentBytes(envelope string) int {
	s, _ := SentFrom(envelope)
	return int(s.Size)
}
