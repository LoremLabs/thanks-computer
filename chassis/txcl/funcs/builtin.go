package funcs

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/txcguard"

	"github.com/loremlabs/thanks-computer/chassis/hxid"
)

// PR 3 shipped the pilots (&uuid, &now) end-to-end so the parser →
// runtime → registry pipeline could be validated with the smallest
// possible registry surface. PR 4 fills out the rest — 16 strict
// functions + 5 try_ safe variants. All registrations live in this
// init() so a reader can find every public function from one block.
//
// Discipline (see internal docs/todo-txcl-expressions.md §4):
//   - side-effect-free: no Unit access, no I/O, no bus dispatch
//   - synchronous: no goroutines, no sleeps
//   - safe for concurrent invocation
//   - well-defined error shape for the strict forms; the try_
//     wrappers (try.go) swallow errors → nil.

func init() {
	// pilots (shipped in PR 3, kept here for the full registry view)
	register("uuid", uuidFn)
	register("hxid", hxidFn)
	register("now", nowFn)
	register("tz", tzFn)
	register("tz_offsets", tzOffsetsFn)

	// codecs
	register("b64encode", b64encodeFn)
	register("b64decode", b64decodeFn)
	register("urlencode", urlencodeFn)
	register("urldecode", urldecodeFn)
	register("json", jsonFn)
	register("to_json", toJSONFn)

	// JSON path access (runtime-computed paths)
	register("get", getFn)
	register("set", setFn)
	register("has", hasFn)

	// constructors
	register("object", objectFn)
	register("array", arrayFn)

	// string / hash utilities
	register("concat", concatFn)
	register("len", lenFn)
	register("split", splitFn)
	register("join", joinFn)
	register("substr", substrFn)
	register("repeat", repeatFn)
	register("pad", padFn)
	register("sha256", sha256Fn)

	// arithmetic
	register("add", addFn)
	register("sub", subFn)
	register("mul", mulFn)
	register("div", divFn)
	register("mod", modFn)
}

// --- generators / time -----------------------------------------

// uuidFn returns a UUID v7 — time-ordered (sortable by creation
// time), 128 bits, formatted as the standard 8-4-4-4-12 hex string.
// v7 is preferred over v4 for IDs that benefit from chronological
// ordering (database keys, correlation IDs, log lookups).
func uuidFn(args []any) (any, error) {
	if len(args) != 0 {
		return nil, fmt.Errorf("&uuid: expected 0 arguments, got %d", len(args))
	}
	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("&uuid: %w", err)
	}
	return id.String(), nil
}

// hxidFn returns an id in the chassis's own format (chassis/hxid): the one
// run grants, tenants and request ids use — 16 bytes, time-ordered,
// base58, so about 22 characters where a UUID is 36, and it sorts by
// creation time as text. With one argument, a short lowercase prefix,
// the id is `<prefix>_<id>` (the `rgr_…`, `tnt_…` convention), so an id
// says what it names.
func hxidFn(args []any) (any, error) {
	switch len(args) {
	case 0:
		return hxid.New().String(), nil
	case 1:
		prefix, ok := args[0].(string)
		if !ok || !hxidPrefix.MatchString(prefix) {
			return nil, fmt.Errorf("&hxid: the prefix must be 1-16 characters, a lowercase letter then lowercase letters or digits")
		}
		return prefix + "_" + hxid.New().String(), nil
	default:
		return nil, fmt.Errorf("&hxid: expected 0 or 1 arguments, got %d", len(args))
	}
}

var hxidPrefix = regexp.MustCompile(`^[a-z][a-z0-9]{0,15}$`)

// nowFn returns the current wall-clock time. See the format selector
// switch for the supported representations.
func nowFn(args []any) (any, error) {
	now := time.Now()
	if len(args) == 0 {
		return now.Unix(), nil
	}
	if len(args) > 1 {
		return nil, fmt.Errorf("&now: expected 0 or 1 argument, got %d", len(args))
	}
	fmtSel, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("&now: format argument must be a string, got %T", args[0])
	}
	switch fmtSel {
	case "", "unix":
		return now.Unix(), nil
	case "millis":
		return now.UnixMilli(), nil
	case "nanos":
		return now.UnixNano(), nil
	case "rfc3339", "iso8601":
		return now.UTC().Format(time.RFC3339), nil
	default:
		return nil, fmt.Errorf("&now: unknown format %q (want unix|millis|nanos|rfc3339)", fmtSel)
	}
}

// tzFn converts a local wall-clock time in an IANA zone to a UTC cron field
// for today's date — the bridge to UTC-based cron fields. Cron stamps
// @cron.hour/@cron.minute in UTC, so this lets a rule target a local time:
//
//	WHEN @cron.hour   == &tz("Asia/Tokyo", "hour", 9)
//	  && @cron.minute == &tz("Asia/Tokyo", "minute", 9)   # 09:00 Tokyo
//
// args: (zone, "hour"|"minute", hour [, minute]). The component arg selects
// which UTC field to return; hour (0-23) and the optional minute (0-59,
// default 0) are the LOCAL wall-clock. Taking the whole local time keeps
// fractional-offset zones exact — &tz("Asia/Kolkata","minute",9) is 30
// (09:00 IST = 03:30 UTC), and the UTC hour can't be computed without the
// minute (the half-hour borrow). "Today" comes from time.Now() (the cron
// tick is ~now), which also resolves DST. Returns the UTC component as an int.
func tzFn(args []any) (any, error) {
	if len(args) < 3 || len(args) > 4 {
		return nil, fmt.Errorf(`&tz: expected 3 or 4 arguments (zone, "hour"|"minute", hour[, minute]), got %d`, len(args))
	}
	zone, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("&tz: zone argument must be a string, got %T", args[0])
	}
	component, ok := args[1].(string)
	if !ok {
		return nil, fmt.Errorf(`&tz: component argument must be "hour" or "minute", got %T`, args[1])
	}
	if component != "hour" && component != "minute" {
		return nil, fmt.Errorf(`&tz: component must be "hour" or "minute", got %q`, component)
	}
	hour, err := toInt("&tz hour", args[2])
	if err != nil {
		return nil, err
	}
	minute := 0
	if len(args) == 4 {
		if minute, err = toInt("&tz minute", args[3]); err != nil {
			return nil, err
		}
	}
	if hour < 0 || hour > 23 {
		return nil, fmt.Errorf("&tz: hour must be 0-23, got %d", hour)
	}
	if minute < 0 || minute > 59 {
		return nil, fmt.Errorf("&tz: minute must be 0-59, got %d", minute)
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return nil, fmt.Errorf("&tz: unknown time zone %q: %w", zone, err)
	}
	now := time.Now().In(loc)
	target := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, loc).UTC()
	if component == "minute" {
		return int64(target.Minute()), nil
	}
	return int64(target.Hour()), nil
}

// tzOffsetsFn returns an IANA zone's UTC offset at an instant and every
// change to it over the following days — enough for a sandboxed compute
// (which has no tz database and no Intl) to convert local wall-clock times
// to UTC and back by plain arithmetic:
//
//	EMIT ._tzh = &tz_offsets("America/New_York", ._now, 92)
//	→ {zone, offset: -240, changes: [{at: "2026-11-01T06:00:00Z", offset: -300}]}
//
// args: (zone, from RFC3339, days 1-400). `offset` and every `changes[].offset`
// are minutes EAST of UTC (Go's convention, so the Americas are negative);
// `changes[].at` is the first minute the new offset is in force, found by a
// 30-minute walk and a bisection, so a transition is exact to the minute.
// `zone` is echoed so a rule can gate on its presence (`._tzh.zone =~ /./`)
// after the try_ form swallowed an unknown zone.
func tzOffsetsFn(args []any) (any, error) {
	if len(args) != 3 {
		return nil, fmt.Errorf("&tz_offsets: expected 3 arguments (zone, from, days), got %d", len(args))
	}
	zone, ok := args[0].(string)
	if !ok || strings.TrimSpace(zone) == "" {
		return nil, fmt.Errorf("&tz_offsets: zone argument must be a non-empty string, got %T", args[0])
	}
	fromS, ok := args[1].(string)
	if !ok {
		return nil, fmt.Errorf("&tz_offsets: from argument must be an RFC3339 string, got %T", args[1])
	}
	days, err := toInt("&tz_offsets days", args[2])
	if err != nil {
		return nil, err
	}
	if days < 1 || days > 400 {
		return nil, fmt.Errorf("&tz_offsets: days must be 1-400, got %d", days)
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return nil, fmt.Errorf("&tz_offsets: unknown time zone %q: %w", zone, err)
	}
	from, err := time.Parse(time.RFC3339, fromS)
	if err != nil {
		return nil, fmt.Errorf("&tz_offsets: from %q is not RFC3339: %w", fromS, err)
	}
	from = from.UTC().Truncate(time.Minute)
	end := from.Add(time.Duration(days) * 24 * time.Hour)
	offAt := func(t time.Time) int {
		_, off := t.In(loc).Zone()
		return off / 60
	}
	const step = 30 * time.Minute
	base := offAt(from)
	prev := base
	changes := make([]any, 0, 2)
	for t := from.Add(step); !t.After(end); t = t.Add(step) {
		cur := offAt(t)
		if cur == prev {
			continue
		}
		// The offset moved somewhere in (t-step, t]: bisect to the minute.
		lo, hi := t.Add(-step), t
		for hi.Sub(lo) > time.Minute {
			mid := lo.Add(hi.Sub(lo) / 2).Truncate(time.Minute)
			if offAt(mid) == prev {
				lo = mid
			} else {
				hi = mid
			}
		}
		changes = append(changes, map[string]any{
			"at":     hi.UTC().Format(time.RFC3339),
			"offset": int64(cur),
		})
		prev = cur
	}
	return map[string]any{
		"zone":    zone,
		"offset":  int64(base),
		"changes": changes,
	}, nil
}

// --- codecs ----------------------------------------------------

func b64encodeFn(args []any) (any, error) {
	s, err := arg1String("&b64encode", args)
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.EncodeToString([]byte(s)), nil
}

func b64decodeFn(args []any) (any, error) {
	s, err := arg1String("&b64decode", args)
	if err != nil {
		return nil, err
	}
	b, derr := base64.StdEncoding.DecodeString(s)
	if derr != nil {
		return nil, fmt.Errorf("&b64decode: %w", derr)
	}
	return string(b), nil
}

func urlencodeFn(args []any) (any, error) {
	s, err := arg1String("&urlencode", args)
	if err != nil {
		return nil, err
	}
	// QueryEscape is the right behavior for query strings and form
	// values. PathEscape leaves more characters alone (`/`) and isn't
	// what most callers want when they reach for `urlencode`; we can
	// add &pathencode later if the case shows up.
	return url.QueryEscape(s), nil
}

func urldecodeFn(args []any) (any, error) {
	s, err := arg1String("&urldecode", args)
	if err != nil {
		return nil, err
	}
	out, derr := url.QueryUnescape(s)
	if derr != nil {
		return nil, fmt.Errorf("&urldecode: %w", derr)
	}
	return out, nil
}

// jsonFn parses a JSON string into a Go value (map / array / scalar
// / nil). Returns the unmarshaled value so downstream addressing
// via @-paths or &get works naturally — sjson serializes the
// returned structure when the value lands in the envelope.
func jsonFn(args []any) (any, error) {
	s, err := arg1String("&json", args)
	if err != nil {
		return nil, err
	}
	if s == "" {
		// json.Unmarshal of "" errors with "unexpected end of JSON
		// input"; surface a clearer message for the common case.
		return nil, fmt.Errorf("&json: empty input")
	}
	var v any
	if jerr := json.Unmarshal([]byte(s), &v); jerr != nil {
		return nil, fmt.Errorf("&json: %w", jerr)
	}
	return v, nil
}

// toJSONFn serializes any value to a compact JSON string.
// json.Marshal handles all the shapes the runtime can produce
// (strings, numbers, bools, nil, slices, maps); anything that
// fails marshaling is a programming error and gets surfaced.
func toJSONFn(args []any) (any, error) {
	if len(args) != 1 {
		return nil, fmt.Errorf("&to_json: expected 1 argument, got %d", len(args))
	}
	b, err := json.Marshal(args[0])
	if err != nil {
		return nil, fmt.Errorf("&to_json: %w", err)
	}
	return string(b), nil
}

// --- JSON path access ------------------------------------------

// getFn walks `obj` by gjson path. Returns nil on missing path
// (not an error — absence is semantically "not present"); errors
// only when `obj` itself isn't walkable (e.g. a number, where any
// path is nonsensical).
func getFn(args []any) (any, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("&get: expected 2 arguments (obj, path), got %d", len(args))
	}
	path, ok := args[1].(string)
	if !ok {
		return nil, fmt.Errorf("&get: path argument must be a string, got %T", args[1])
	}
	js, err := objAsJSON(args[0])
	if err != nil {
		return nil, fmt.Errorf("&get: %w", err)
	}
	r := gjson.Get(js, path)
	if !r.Exists() {
		return nil, nil
	}
	return r.Value(), nil
}

// setFn writes `value` at `path` inside `obj` and returns the
// modified structure as an unmarshaled Go value. Like getFn it
// goes through a JSON round-trip; this is the simplest correct
// implementation and matches PR 4's "correct, not optimized"
// posture.
func setFn(args []any) (any, error) {
	if len(args) != 3 {
		return nil, fmt.Errorf("&set: expected 3 arguments (obj, path, value), got %d", len(args))
	}
	path, ok := args[1].(string)
	if !ok {
		return nil, fmt.Errorf("&set: path argument must be a string, got %T", args[1])
	}
	js, err := objAsJSON(args[0])
	if err != nil {
		return nil, fmt.Errorf("&set: %w", err)
	}
	// BoundedSet: the path is a runtime value, and a numeric key in it is an
	// array index sjson pads out to — `&set(o, "a.2000000", 1)` is a 10 MB value.
	out, serr := txcguard.BoundedSet(js, path, args[2])
	if serr != nil {
		return nil, fmt.Errorf("&set: %w", serr)
	}
	var v any
	if uerr := json.Unmarshal([]byte(out), &v); uerr != nil {
		return nil, fmt.Errorf("&set: %w", uerr)
	}
	return v, nil
}

// hasFn returns whether `path` exists inside `obj`. The companion
// to &get for the case where you want to distinguish "absent" from
// "present but null." Type errors on the obj argument fail loud —
// same posture as &get.
func hasFn(args []any) (any, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("&has: expected 2 arguments (obj, path), got %d", len(args))
	}
	path, ok := args[1].(string)
	if !ok {
		return nil, fmt.Errorf("&has: path argument must be a string, got %T", args[1])
	}
	js, err := objAsJSON(args[0])
	if err != nil {
		return nil, fmt.Errorf("&has: %w", err)
	}
	return gjson.Get(js, path).Exists(), nil
}

// --- constructors ----------------------------------------------

// objectFn assembles a map from interleaved key-value args.
// Semantics (per design doc §4):
//   - odd arg count → halt (key without value is a rule bug)
//   - non-string key → halt (object keys must be strings)
//   - duplicate key → last-wins (right-most pair)
func objectFn(args []any) (any, error) {
	if len(args)%2 != 0 {
		return nil, fmt.Errorf("&object: expected an even number of arguments (key, value, ...), got %d", len(args))
	}
	out := make(map[string]any, len(args)/2)
	for i := 0; i < len(args); i += 2 {
		key, ok := args[i].(string)
		if !ok {
			return nil, fmt.Errorf("&object: key at position %d must be a string, got %T", i, args[i])
		}
		out[key] = args[i+1] // last-wins on duplicate
	}
	return out, nil
}

// arrayFn assembles a slice from its args. Variadic; zero args
// returns an empty []any.
func arrayFn(args []any) (any, error) {
	// Copy to a new slice so callers can't mutate the funcs internal
	// state via the returned value (paranoid; args is itself a
	// fresh slice from runtime.Resolve, but the copy makes the
	// ownership obvious).
	out := make([]any, len(args))
	copy(out, args)
	return out, nil
}

// --- string / hash utilities -----------------------------------

// textOf is how &concat and &join write a value that is not a string. A
// number is written as JSON writes it, so it reads back as the number it
// was: 1158519, never 1.158519e+06. Envelope numbers are float64, and Go's
// %v switches a float64 to scientific notation at 1,000,000, which made
// `&concat("", size)` a text no database would take as an integer and
// `&concat("id-", n)` an id nobody wrote. Everything else is %v, as before.
func textOf(v any) string {
	switch n := v.(type) {
	case float64:
		return floatText(n, 64)
	case float32:
		return floatText(float64(n), 32)
	}
	return fmt.Sprintf("%v", v)
}

// floatText writes f as encoding/json does: plain decimal, and an exponent
// only below 1e-6 or from 1e21 up.
func floatText(f float64, bits int) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return fmt.Sprintf("%v", f)
	}
	format := byte('f')
	if abs := math.Abs(f); abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		format = 'e'
	}
	s := strconv.FormatFloat(f, format, -1, bits)
	if format == 'e' {
		// e-07 is written e-7, as encoding/json writes it.
		if n := len(s); n >= 4 && s[n-4] == 'e' && s[n-3] == '-' && s[n-2] == '0' {
			s = s[:n-2] + s[n-1:]
		}
	}
	return s
}

// concatFn joins its args into a single string. Strings pass
// through; other scalar values are coerced (textOf: a number as JSON
// writes it, anything else via fmt.Sprintf("%v")).
// The coerce vs strict tradeoff: strict is more honest but forces
// authors to write `&concat(@a, "-", &to_json(@n))` when they just
// want "@a-3"; coercion is the ergonomic default.
func concatFn(args []any) (any, error) {
	var b strings.Builder
	for _, a := range args {
		switch v := a.(type) {
		case string:
			b.WriteString(v)
		case nil:
			// Treat nil as empty — natural for "concat these fields
			// even if some are missing" idioms.
		default:
			b.WriteString(textOf(v))
		}
	}
	return b.String(), nil
}

// lenFn returns the length of a string, array, or map. Other types
// halt — len of a number or bool is undefined.
func lenFn(args []any) (any, error) {
	if len(args) != 1 {
		return nil, fmt.Errorf("&len: expected 1 argument, got %d", len(args))
	}
	switch v := args[0].(type) {
	case string:
		return int64(len(v)), nil
	case []any:
		return int64(len(v)), nil
	case map[string]any:
		return int64(len(v)), nil
	case nil:
		return int64(0), nil
	default:
		return nil, fmt.Errorf("&len: unsupported type %T (want string, array, object, or null)", v)
	}
}

// splitFn splits `s` on `sep` and returns the resulting parts as
// a []any (so the result mixes cleanly with other constructors
// like &array). Mirrors strings.Split semantics: empty `sep`
// splits into individual bytes.
func splitFn(args []any) (any, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("&split: expected 2 arguments (s, sep), got %d", len(args))
	}
	s, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("&split: first argument must be a string, got %T", args[0])
	}
	sep, ok := args[1].(string)
	if !ok {
		return nil, fmt.Errorf("&split: separator must be a string, got %T", args[1])
	}
	parts := strings.Split(s, sep)
	out := make([]any, len(parts))
	for i, p := range parts {
		out[i] = p
	}
	return out, nil
}

// joinFn joins an array's elements into a single string with `sep`
// between them — the inverse of &split. Elements are coerced to
// strings the way &concat coerces (strings pass through, nil → empty,
// other scalars via fmt.Sprintf). Halts if the first arg isn't an
// array (joining a non-array is a rule bug, not a recoverable input).
func joinFn(args []any) (any, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("&join: expected 2 arguments (array, sep), got %d", len(args))
	}
	arr, ok := args[0].([]any)
	if !ok {
		return nil, fmt.Errorf("&join: first argument must be an array, got %T", args[0])
	}
	sep, ok := args[1].(string)
	if !ok {
		return nil, fmt.Errorf("&join: separator must be a string, got %T", args[1])
	}
	parts := make([]string, len(arr))
	for i, a := range arr {
		switch v := a.(type) {
		case string:
			parts[i] = v
		case nil:
			parts[i] = ""
		default:
			parts[i] = textOf(v)
		}
	}
	return strings.Join(parts, sep), nil
}

// substrFn returns s[start:end] (half-open, byte-indexed). Out-of-
// range indices halt; negative indices halt. Byte indexing is fine
// for ASCII; multi-byte UTF-8 may slice inside a rune — rune-aware
// indexing is a future call when a use case appears.
func substrFn(args []any) (any, error) {
	if len(args) != 3 {
		return nil, fmt.Errorf("&substr: expected 3 arguments (s, start, end), got %d", len(args))
	}
	s, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("&substr: first argument must be a string, got %T", args[0])
	}
	start, err := toInt("&substr start", args[1])
	if err != nil {
		return nil, err
	}
	end, err := toInt("&substr end", args[2])
	if err != nil {
		return nil, err
	}
	if start < 0 || end < 0 {
		return nil, fmt.Errorf("&substr: negative indices not supported (start=%d, end=%d)", start, end)
	}
	if start > end {
		return nil, fmt.Errorf("&substr: start (%d) > end (%d)", start, end)
	}
	if end > len(s) {
		return nil, fmt.Errorf("&substr: end (%d) exceeds string length (%d)", end, len(s))
	}
	return s[start:end], nil
}

// maxRepeatBytes caps &repeat's output so a data-driven count can't
// OOM the chassis (or panic strings.Repeat on integer overflow).
const maxRepeatBytes = 1 << 20 // 1 MiB

// repeatFn returns s concatenated n times — Perl's `x`. n == 0 yields
// "", negative n halts. The result is capped at maxRepeatBytes so a
// count sourced from the envelope can't blow up memory; over the cap
// halts rather than truncating (silent truncation is a footgun).
func repeatFn(args []any) (any, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("&repeat: expected 2 arguments (s, n), got %d", len(args))
	}
	s, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("&repeat: first argument must be a string, got %T", args[0])
	}
	n, err := toInt("&repeat count", args[1])
	if err != nil {
		return nil, err
	}
	if n < 0 {
		return nil, fmt.Errorf("&repeat: negative count not supported (n=%d)", n)
	}
	// Guard without computing len(s)*n (which could overflow) — compare
	// against the cap divided by n instead.
	if n > 0 && len(s) > maxRepeatBytes/n {
		return nil, fmt.Errorf("&repeat: result would exceed the %d-byte cap (len=%d, n=%d)", maxRepeatBytes, len(s), n)
	}
	return strings.Repeat(s, n), nil
}

// padFn pads s to a fixed byte width with fill. The SIGN of width picks
// the side (like C printf's negative-width left-justify): width > 0 pads
// on the LEFT (the zero-pad-a-number case, "42" → "00042"), width < 0
// pads on the RIGHT. width == 0 halts — there's no target. If s is
// already at least abs(width) bytes it's returned unchanged: padding only
// ever grows, never truncates. fill is repeated then sliced to exactly the
// bytes needed (multi-char fill: 5 bytes of "ab" → "ababa"). Byte-measured
// like &substr/&len, so a multi-byte fill can be sliced mid-rune.
func padFn(args []any) (any, error) {
	if len(args) != 3 {
		return nil, fmt.Errorf("&pad: expected 3 arguments (s, width, fill), got %d", len(args))
	}
	s, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("&pad: first argument must be a string, got %T", args[0])
	}
	width, err := toInt("&pad width", args[1])
	if err != nil {
		return nil, err
	}
	fill, ok := args[2].(string)
	if !ok {
		return nil, fmt.Errorf("&pad: fill must be a string, got %T", args[2])
	}
	if width == 0 {
		return nil, fmt.Errorf("&pad: width must be non-zero (positive = left-pad, negative = right-pad)")
	}
	left := width > 0
	target := width
	if !left {
		target = -width
	}
	if len(s) >= target {
		return s, nil // already wide enough — never truncate
	}
	if fill == "" {
		return nil, fmt.Errorf("&pad: fill must be non-empty to pad %q to width %d", s, target)
	}
	need := target - len(s)
	var b strings.Builder
	b.Grow(need)
	for b.Len() < need {
		b.WriteString(fill)
	}
	pad := b.String()[:need]
	if left {
		return pad + s, nil
	}
	return s + pad, nil
}

// sha256Fn returns the lowercase hex digest of the SHA-256 hash of
// the input string. For binary input, base64-encode first or hash
// the b64 representation directly — the function is string-only by
// design (the chassis envelope holds JSON values, which are
// strings on the way in).
func sha256Fn(args []any) (any, error) {
	s, err := arg1String("&sha256", args)
	if err != nil {
		return nil, err
	}
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:]), nil
}

// --- arithmetic ------------------------------------------------

// addFn returns a + b. All five arithmetic functions share one
// shape: exactly two operands (nest calls to fold more —
// &add(&add(a,b),c)), numeric-string coercion via toNum, and an
// int64 result when both operands and the result are integral,
// float64 otherwise (see numResult). The canonical use is
// EMIT-then-compare: EMIT a computed value in one scope (EMIT merges
// forward; SET only decorates its own op's input), gate on it with a
// literal WHEN in a later scope — predicates stay literal-only by
// design.
func addFn(args []any) (any, error) {
	a, b, integral, err := arith2("&add", args)
	if err != nil {
		return nil, err
	}
	return numResult("&add", a+b, integral)
}

// subFn returns a - b. The motivating case is age / window checks:
// EMIT ._age = &sub(&now("unix"), .t) in one scope, WHEN ._age < 300
// in a later one.
func subFn(args []any) (any, error) {
	a, b, integral, err := arith2("&sub", args)
	if err != nil {
		return nil, err
	}
	return numResult("&sub", a-b, integral)
}

// mulFn returns a * b.
func mulFn(args []any) (any, error) {
	a, b, integral, err := arith2("&mul", args)
	if err != nil {
		return nil, err
	}
	return numResult("&mul", a*b, integral)
}

// divFn returns a / b. Division by zero halts with its own message
// (clearer than the non-finite result guard it would otherwise trip).
// A division that comes out even on integral operands returns int64
// (&div(6,3) → 2); anything else is the exact float64 (&div(7,2) →
// 3.5). There is no truncating integer division — pair &div with
// &mod when you need quotient-and-remainder semantics.
func divFn(args []any) (any, error) {
	a, b, integral, err := arith2("&div", args)
	if err != nil {
		return nil, err
	}
	if b == 0 {
		return nil, fmt.Errorf("&div: division by zero")
	}
	return numResult("&div", a/b, integral)
}

// modFn returns a % b with Go semantics (the result takes the sign
// of the dividend). Operands must be integral — the use case is
// bucket math on counters and clock fields, and float math.Mod
// semantics are a surprise nobody asked for. Always returns int64.
func modFn(args []any) (any, error) {
	a, b, integral, err := arith2("&mod", args)
	if err != nil {
		return nil, err
	}
	if !integral {
		return nil, fmt.Errorf("&mod: operands must be integers (got %v and %v)", a, b)
	}
	if b == 0 {
		return nil, fmt.Errorf("&mod: modulo by zero")
	}
	if math.Abs(a) > maxExactInt || math.Abs(b) > maxExactInt {
		return nil, fmt.Errorf("&mod: operands exceed the exact-integer range (±2^53)")
	}
	return int64(a) % int64(b), nil
}

// arith2 validates the shared two-operand call shape and coerces
// both operands. integral is true only when BOTH operands were
// integral-valued — it feeds the int64-vs-float64 decision in
// numResult.
func arith2(name string, args []any) (a, b float64, integral bool, err error) {
	if len(args) != 2 {
		return 0, 0, false, fmt.Errorf("%s: expected 2 arguments, got %d", name, len(args))
	}
	a, aInt, err := toNum(name, args[0])
	if err != nil {
		return 0, 0, false, err
	}
	b, bInt, err := toNum(name, args[1])
	if err != nil {
		return 0, 0, false, err
	}
	return a, b, aInt && bInt, nil
}

// maxExactInt is 2^53 — the largest magnitude at which float64
// represents every integer exactly. Envelope numbers arrive as
// float64 (runtime/env.go returns gjson's Value()), so integers
// above this have already lost precision before any function sees
// them; results out there stay float64 rather than pretending to
// int64 exactness.
const maxExactInt = float64(1 << 53)

// numResult shapes an arithmetic result for the envelope. Non-finite
// halts: sjson serializes float64 via strconv.FormatFloat, which
// writes NaN/+Inf as bare tokens — invalid JSON that silently
// corrupts the envelope for every downstream read. Otherwise int64
// when the computation stayed integral (matching &len/&now/&tz),
// float64 when it didn't; both serialize as a bare JSON number.
func numResult(name string, f float64, integral bool) (any, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, fmt.Errorf("%s: result is not a finite number", name)
	}
	if integral && f == math.Trunc(f) && math.Abs(f) <= maxExactInt {
		return int64(f), nil
	}
	return f, nil
}

// --- helpers ---------------------------------------------------

// arg1String validates the common 1-string-arg call shape used by
// &b64encode, &b64decode, &urlencode, &urldecode, &json, &sha256.
// Centralizes the error messages so they're consistent.
func arg1String(name string, args []any) (string, error) {
	if len(args) != 1 {
		return "", fmt.Errorf("%s: expected 1 argument, got %d", name, len(args))
	}
	s, ok := args[0].(string)
	if !ok {
		return "", fmt.Errorf("%s: argument must be a string, got %T", name, args[0])
	}
	return s, nil
}

// toInt coerces a numeric arg to int. JSON-marshaled numbers come
// back as float64 from json.Unmarshal; the parser produces int64
// for integer literals; both work as input. Anything else halts.
//
// Deliberately stricter than toNum: toInt's callers (&substr, &pad,
// &repeat, &tz) take STRUCTURAL arguments — an index, a width, a
// count — where a string is a rule bug worth halting on. Arithmetic
// operands come from payloads, where numbers routinely arrive as
// text; that's toNum's territory.
func toInt(name string, v any) (int, error) {
	switch n := v.(type) {
	case int:
		return n, nil
	case int64:
		return int(n), nil
	case float64:
		// Tolerate fractional zero (e.g. JSON 3 → float64(3)) but
		// halt if the caller passed a non-integer.
		if n != float64(int(n)) {
			return 0, fmt.Errorf("%s: expected integer, got fractional %v", name, n)
		}
		return int(n), nil
	default:
		return 0, fmt.Errorf("%s: must be a number, got %T", name, v)
	}
}

// toNum coerces an arithmetic operand to float64, reporting whether
// the value was integral. Unlike toInt it accepts numeric STRINGS —
// the line is "convert representations, don't invent semantics":
// WHEN already coerces numeric strings (gjson's Result.Int parses
// String operands), so `&sub(.t, 1)` must accept the same value
// `WHEN .t > 100` accepts, or the language disagrees with itself on
// one value. nil halts (computing on an implied zero invents a value
// out of absence), bool halts (a boolean is not a number, whatever
// gjson coerces it to), and non-numeric strings halt. Whitespace is
// not trimmed (" 5 " halts) — relaxable later if it bites.
func toNum(name string, v any) (float64, bool, error) {
	var f float64
	switch n := v.(type) {
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	case float64:
		f = n
	case string:
		parsed, err := strconv.ParseFloat(n, 64)
		if err != nil {
			return 0, false, fmt.Errorf("%s: string %q is not numeric", name, n)
		}
		// ParseFloat accepts "NaN" / "Inf" / "+Infinity" (any case).
		// Reject them at the operand so a payload carrying one fails
		// with a message naming the input, not the computed result.
		if math.IsNaN(parsed) || math.IsInf(parsed, 0) {
			return 0, false, fmt.Errorf("%s: string %q is not a finite number", name, n)
		}
		f = parsed
	case nil:
		return 0, false, fmt.Errorf("%s: operand is null (missing path?)", name)
	case bool:
		return 0, false, fmt.Errorf("%s: operand is a boolean, not a number", name)
	default:
		return 0, false, fmt.Errorf("%s: operand must be a number, got %T", name, v)
	}
	return f, f == math.Trunc(f), nil
}

// objAsJSON normalizes an obj argument (for &get / &set / &has) to
// a JSON string that gjson/sjson can walk. Accepts nil, strings,
// and any json.Marshal-able value (maps, arrays, scalars).
//
// Subtlety: if `obj` is already a string, we treat it as either a
// JSON literal OR as a string-valued envelope leaf — gjson.Valid is
// the heuristic. This means `&get("hello", "anything")` errors via
// the gjson.Valid("hello") = false branch, which is the right
// outcome ("hello" isn't walkable). A caller that legitimately
// wants to walk a JSON-encoded string field can pass it as-is;
// gjson.Valid catches the true JSON case.
func objAsJSON(obj any) (string, error) {
	if obj == nil {
		return "null", nil
	}
	if s, ok := obj.(string); ok {
		if gjson.Valid(s) {
			return s, nil
		}
		return "", fmt.Errorf("string value is not valid JSON; cannot walk it")
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
