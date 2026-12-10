package jsonx

import (
	"sort"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// PathVal is one Set for SetMany.
type PathVal struct {
	Path string
	Val  any
}

// RawJSON is a value SetMany writes as it is, the way sjson.SetRaw writes
// one: it must be valid JSON. A value sjson.Set would encode with
// encoding/json (a list, a map, a struct) can be handed over already
// encoded this way (json.Marshal's output, unchanged), and the result is
// the same bytes without encoding it again on every set.
type RawJSON string

// SetMany applies the sets to doc with the exact semantics of the
// sequential `doc, _ = sjson.Set(doc, path, v)` chain (sjson.SetRaw for a
// RawJSON value). When every target path already exists (the steady-state
// for periodic re-stamps like budget sync), it resolves all spans in one
// pass and splices one output buffer instead of copying the whole doc per
// set; otherwise it falls back to the sequential chain, so byte-identity
// holds by construction.
//
// When every path starts with the same key (the `_txc.*` re-stamps), the
// sets are resolved inside that key's value alone (see setManyUnder), so a
// large envelope is scanned once to the key and copied once, instead of
// validated whole and searched from the top for every path.
func SetMany(doc string, sets []PathVal) string {
	if len(doc) > 0 && doc[0] == '{' {
		if out, ok := setManyUnder(doc, sets, false); ok {
			return out
		}
	}
	if out, ok := setManyFast(doc, sets, false); ok {
		return out
	}
	for _, s := range sets {
		doc, _ = setOne(doc, s)
	}
	return doc
}

// setOne is one link of the chain SetMany stands for.
func setOne(doc string, s PathVal) (string, error) {
	if raw, ok := s.Val.(RawJSON); ok {
		return sjson.SetRaw(doc, s.Path, string(raw))
	}
	return sjson.Set(doc, s.Path, s.Val)
}

// setManyValue encodes a value as its link of the chain would.
func setManyValue(v any) (string, bool) {
	if raw, ok := v.(RawJSON); ok {
		return string(raw), true
	}
	return encodeValue(v)
}

// setManyUnder applies sets that all start with one key inside that key's
// value, and writes the bytes before it, the edited value and the bytes
// after it.
//
// It is the chain's own arithmetic: sjson (v1.0.4, no Options) walks a dotted
// path one segment at a time — gjson.Get the segment, recurse into its raw
// value, then write the bytes before it, the recursion's result and the bytes
// after it. So each set of the chain changes only that value, and the next set
// finds the key at the same offset (the bytes before it are unchanged) with the
// edited value after it. Gates, so that holds: the value is an object that
// gjson's span covers exactly and that is valid JSON (so its edits stay
// valid and the next lookup spans them exactly); every path is plain (the
// first segment is then sjson's own first part, and the rest is the path it
// recurses with); and no set fails (a failed set empties the whole document in
// the chain, which a splice cannot reproduce). Anything else returns ok=false.
// valid says the caller already knows doc is valid JSON.
func setManyUnder(doc string, sets []PathVal, valid bool) (string, bool) {
	if len(sets) == 0 || !plainSetManyPath(sets[0].Path) {
		return "", false
	}
	key, _, found := strings.Cut(sets[0].Path, ".")
	if !found {
		return "", false
	}
	skip := len(key) + 1
	for _, s := range sets[1:] {
		if len(s.Path) <= skip || s.Path[:skip-1] != key || s.Path[skip-1] != '.' ||
			!plainSetManyPath(s.Path) {
			return "", false
		}
	}
	r := gjson.Get(doc, key)
	if r.Index <= 0 || !r.IsObject() || r.Index+len(r.Raw) > len(doc) ||
		doc[r.Index:r.Index+len(r.Raw)] != r.Raw {
		return "", false
	}
	if !valid && !gjson.Valid(r.Raw) {
		return "", false
	}
	// Every target exists (a re-stamp after the first): the value's spans,
	// moved to doc's offsets, are doc's splices — one copy of doc in all.
	if splices, ok := setManySplices(r.Raw, sets, skip); ok {
		for i := range splices {
			splices[i].start += r.Index
			splices[i].end += r.Index
		}
		return applySplices(doc, splices), true
	}
	inner := make([]PathVal, len(sets))
	for i, s := range sets {
		inner[i] = PathVal{Path: s.Path[skip:], Val: s.Val}
	}
	sub, ok := setManyValid(r.Raw, inner)
	if !ok {
		return "", false
	}
	return applySplices(doc, []manySplice{{r.Index, r.Index + len(r.Raw), sub}}), true
}

// setManyValid is SetMany on a document known to be a valid JSON object,
// reporting ok=false if any set of the chain fails (see setManyUnder).
func setManyValid(doc string, sets []PathVal) (string, bool) {
	if out, ok := setManyUnder(doc, sets, true); ok {
		return out, true
	}
	if out, ok := setManyFast(doc, sets, true); ok {
		return out, true
	}
	for _, s := range sets {
		var err error
		if doc, err = setOne(doc, s); err != nil {
			return "", false
		}
	}
	return doc, true
}

type manySplice struct {
	start, end int
	raw        string
}

// plainSetManyPath: dotted literal segments only — no escapes, force
// prefixes, wildcards, or empty segments. Numeric segments are fine
// (they resolve as object keys or in-range array indexes; out-of-range
// would fail the Exists gate below anyway).
func plainSetManyPath(p string) bool {
	if p == "" {
		return false
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9':
		case c == '_' || c == '-' || c == '/' || c == '$' || c == ' ' || c == '.':
		default:
			return false
		}
	}
	return p[0] != '.' && p[len(p)-1] != '.' && !strings.Contains(p, "..")
}

// setManyFast splices sets whose targets all exist; valid says the caller
// already knows doc is valid JSON.
func setManyFast(doc string, sets []PathVal, valid bool) (string, bool) {
	if len(sets) == 0 {
		return doc, true
	}
	if len(doc) == 0 || doc[0] != '{' || (!valid && !gjson.Valid(doc)) {
		return "", false
	}
	splices, ok := setManySplices(doc, sets, 0)
	if !ok {
		return "", false
	}
	return applySplices(doc, splices), true
}

// setManySplices resolves every set's target in doc, a valid JSON object,
// ignoring the first skip bytes of each path, and returns the splices in
// order; ok=false when a target is missing, a path is not plain, a value
// does not encode, or two targets overlap.
func setManySplices(doc string, sets []PathVal, skip int) ([]manySplice, bool) {
	if len(doc) == 0 || doc[0] != '{' {
		return nil, false
	}
	splices := make([]manySplice, 0, len(sets))
	for _, s := range sets {
		path := s.Path[skip:]
		if !plainSetManyPath(path) {
			return nil, false
		}
		// Resolve the replace target the way sjson does: segment by
		// segment, tracking the absolute span.
		cur := doc
		base := 0
		for rest, more := path, true; more; {
			var seg string
			seg, rest, more = strings.Cut(rest, ".")
			r := gjson.Get(cur, seg)
			if !r.Exists() || r.Index <= 0 || r.Index+len(r.Raw) > len(cur) ||
				cur[r.Index:r.Index+len(r.Raw)] != r.Raw {
				return nil, false // missing → sjson would insert; not a splice
			}
			base += r.Index
			cur = r.Raw
		}
		raw, ok := setManyValue(s.Val)
		if !ok {
			return nil, false
		}
		splices = append(splices, manySplice{base, base + len(cur), raw})
	}
	sort.Slice(splices, func(i, j int) bool { return splices[i].start < splices[j].start })
	for i := 1; i < len(splices); i++ {
		if splices[i].start < splices[i-1].end {
			// overlapping targets (nested or duplicate paths) are
			// order-dependent — the chain gets those right
			return nil, false
		}
	}
	return splices, true
}

// applySplices writes doc with each splice's span replaced; splices are in
// order and do not overlap.
func applySplices(doc string, splices []manySplice) string {
	grow := len(doc)
	for _, sp := range splices {
		grow += len(sp.raw) - (sp.end - sp.start)
	}
	if grow < len(doc) {
		grow = len(doc)
	}
	var b strings.Builder
	b.Grow(grow)
	pos := 0
	for _, sp := range splices {
		b.WriteString(doc[pos:sp.start])
		b.WriteString(sp.raw)
		pos = sp.end
	}
	b.WriteString(doc[pos:])
	return b.String()
}
