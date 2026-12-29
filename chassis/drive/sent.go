package drive

import (
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

// SentPath is where txco://drive/send leaves its reference for the web head:
// the same reserved place txco://blob/send uses (blob.SentPath), outside the
// author-writable `_txc.web.res`. An author who could write it could name
// another tenant's file.
const SentPath = "_txc.web.send"

const sentPrefix = "drive:"

// Sent names the drive file an HTTP answer's body is, in place of the body.
// It names the file's content (ETag, its sha256) as well as its address, so
// the web head never writes bytes other than the ones the op answered for.
//
// It also names WHICH bytes: Length of them from Offset. The op decides a
// range request (it has the size and the ETag) and is charged for exactly
// these bytes, so the web head writes these and no others. The whole file is
// Offset 0, Length Size.
type Sent struct {
	Tenant     string
	Collection string // collection id
	Resource   string // resource id
	ETag       string
	Size       int64 // the whole file's
	Offset     int64
	Length     int64
}

// Whole is the reference to all size bytes of a file.
func Whole(tenant, collection, resource, etag string, size int64) Sent {
	return Sent{Tenant: tenant, Collection: collection, Resource: resource, ETag: etag, Size: size, Length: size}
}

// String is the reference as the envelope holds it. One string, not an
// object: the outputs of a scope's ops deep-merge, and two sends must never
// leave one file's id beside the other's tenant or etag.
func (s Sent) String() string {
	return sentPrefix + s.Tenant + ";" + s.Collection + ";" + s.Resource + ";" + s.ETag + ";" +
		strconv.FormatInt(s.Size, 10) + ";" + strconv.FormatInt(s.Offset, 10) + ";" + strconv.FormatInt(s.Length, 10)
}

// SentFrom reads the reference out of a run's final envelope.
func SentFrom(envelope string) (Sent, bool) {
	v := gjson.Get(envelope, SentPath)
	if v.Type != gjson.String {
		return Sent{}, false
	}
	rest, ok := strings.CutPrefix(v.String(), sentPrefix)
	if !ok {
		return Sent{}, false
	}
	parts := strings.Split(rest, ";")
	if len(parts) != 7 {
		return Sent{}, false
	}
	var n [3]int64 // size, offset, length
	for i := range n {
		v, err := strconv.ParseInt(parts[4+i], 10, 64)
		if err != nil || v < 0 {
			return Sent{}, false
		}
		n[i] = v
	}
	// The bytes named are inside the file (written so it cannot overflow).
	if !sha256Hex(parts[3]) || n[1] > n[0] || n[2] > n[0]-n[1] {
		return Sent{}, false
	}
	for _, seg := range parts[:3] {
		if !ValidKeySegment(seg) {
			return Sent{}, false
		}
	}
	return Sent{Tenant: parts[0], Collection: parts[1], Resource: parts[2], ETag: parts[3], Size: n[0], Offset: n[1], Length: n[2]}, true
}

// SentBytes is how much a run's answer sends beyond its envelope, for its
// usage record: the bytes of the file it names, 0 without one.
func SentBytes(envelope string) int {
	s, _ := SentFrom(envelope)
	return int(s.Length)
}

func sha256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
