package trace

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"sync"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Hints are the redact/omit path lists for one (tenant, stack) slot.
// Redact replaces matched path values with the sentinel
// "[REDACTED]"; Omit deletes the path entirely. Both lists are
// gjson dot-paths (exact match only; no wildcards in v1).
//
// Same path appearing in both lists is resolved at build time: Omit
// wins, the path is dropped from Redact. See chassis/server/redact.go
// for the build-side dedupe.
type Hints struct {
	Redact []string
	Omit   []string
}

// Empty reports whether either list has work to do.
func (h Hints) Empty() bool { return len(h.Redact) == 0 && len(h.Omit) == 0 }

// A hint starts when a request reaches the stack that declares it, and every
// request starts in `_sys`, so the inbound record and the boot steps are
// written before any hint of a tenant's applies. What must never reach a trace
// is therefore scrubbed here, from the first record, whatever the stacks say.
var (
	// sensitiveHeaders are matched in any case: a header's spelling depends on
	// who wrote it (the web head canonicalizes, a rule's response writes lower
	// case).
	sensitiveHeaders = map[string]bool{
		"authorization":       true,
		"proxy-authorization": true,
		"cookie":              true,
		"set-cookie":          true,
		"x-api-key":           true,
		"x-auth-token":        true,
	}
	headerRoots = []string{"_txc.web.req.headers", "_txc.web.res.headers", "_txc.llm.headers"}
	// builtinHints are the same rule for what sits at a fixed path: what
	// people write to each other (mail; and on IRC what is said, which may be
	// a direct message, and a topic and a reason for removing someone, which
	// may be a private room's) as well as credentials.
	builtinHints = Hints{
		Redact: []string{"_txc.web.req.cookies"},
		Omit: []string{"_txc.lmtp.msg.raw", "_txc.lmtp.msg.attachments", "_txc.lmtp.msg.html",
			"_txc.irc.text", "_txc.irc.topic", "_txc.irc.reason"},
	}
	// urlPaths are where a request's URL is kept: a path that ends in what
	// is shaped as a link's token has that token masked (MaskToken).
	urlPaths = []string{"_txc.web.req.url.path", "_txc.web.req.url.full"}
	// tokenSegment is a URL path's last segment shaped as the token an
	// upload's link ends in (chassis/uploads): 26 of [a-z2-7], 128 bits.
	tokenSegment = regexp.MustCompile(`/[a-z2-7]{26}([?#]|$)`)
)

// MaskToken is s, a URL path or what holds one at its end, with its last
// segment masked if it is shaped as the token an upload's link ends in
// (chassis/uploads): the link opens what it names for anyone who has it,
// so it is a credential, and no log or trace keeps it. Whatever follows a
// ? or # is kept as it was.
func MaskToken(s string) string {
	if len(s) < 27 {
		return s
	}
	return tokenSegment.ReplaceAllString(s, "/<token>${1}")
}

// Scrub removes what never reaches a trace. b must be whole JSON: a value cut
// short cannot be found (AsyncSink scrubs before it caps). It never mutates b.
//
// It runs on every step's input and output, and an envelope can be hundreds
// of KB, so it works inside `_txc`, where everything it looks for lives
// (scrubTxc); scrubWhole is the same work on the whole record, for a record
// without a `_txc` object it can trust.
func Scrub(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	if out, ok := scrubTxc(b); ok {
		return out
	}
	return scrubWhole(b)
}

// scrubWhole looks up every path from the top of b, and each edit copies b.
func scrubWhole(b []byte) []byte {
	return scrubPaths(b, headerRoots, builtinHints, urlPaths)
}

// scrubPaths finds the sensitive headers under roots, then applies builtin
// and redacts those headers, in Scrub's order; and masks a token at the end
// of the URLs at urls.
func scrubPaths(b []byte, roots []string, builtin Hints, urls []string) []byte {
	var paths []string
	for _, root := range roots {
		gjson.GetBytes(b, root).ForEach(func(k, _ gjson.Result) bool {
			if sensitiveHeaders[strings.ToLower(k.String())] {
				paths = append(paths, root+"."+gjson.Escape(k.String()))
			}
			return true
		})
	}
	out := ApplyHints(ApplyHints(b, builtin), Hints{Redact: paths})
	for _, u := range urls {
		r := gjson.GetBytes(out, u)
		if r.Type != gjson.String {
			continue
		}
		if m := MaskToken(r.Str); m != r.Str {
			// A copy: out may still be b, which is never mutated.
			if e, err := sjson.SetBytes(append([]byte(nil), out...), u, m); err == nil {
				out = e
			}
		}
	}
	return out
}

// Scrub's paths with their `_txc.` taken off, for scrubTxc.
var (
	txcURLPaths     = underTxc(urlPaths)
	txcHeaderRoots  = underTxc(headerRoots)
	txcBuiltinHints = Hints{Redact: underTxc(builtinHints.Redact), Omit: underTxc(builtinHints.Omit)}
)

func underTxc(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		rest, ok := strings.CutPrefix(p, "_txc.")
		if !ok {
			panic("trace: Scrub path outside _txc: " + p) // scrubTxc would miss it
		}
		out[i] = rest
	}
	return out
}

// scrubTxc is scrubWhole done inside `_txc`: the same lookups and edits made
// on `_txc`'s value alone, which is then spliced back into a copy of b once.
// It gives the same bytes because sjson (v1.0.4, no Options) edits a nested
// path by finding its first segment with gjson.Get, editing that value alone
// and writing the bytes before it, the edited value and the bytes after it.
// Every edit here is under `_txc`, so each one changes only that value, and
// the next finds `_txc` at the same offset with the edited value after it.
// That holds when `_txc` is an object whose span gjson reports exactly and
// that is valid JSON (the gates below); ok=false sends any other record to
// scrubWhole. A failed edit leaves the value as it was, as it leaves the
// whole record in scrubWhole (ApplyHints skips an edit that errs).
func scrubTxc(b []byte) ([]byte, bool) {
	if b[0] != '{' {
		return nil, false
	}
	r := gjson.GetBytes(b, "_txc")
	if r.Index <= 0 || !r.IsObject() || r.Index+len(r.Raw) > len(b) ||
		string(b[r.Index:r.Index+len(r.Raw)]) != r.Raw {
		return nil, false
	}
	sub := b[r.Index : r.Index+len(r.Raw) : r.Index+len(r.Raw)]
	if !gjson.ValidBytes(sub) {
		return nil, false
	}
	// gjson tries a dotted path in every key that matches its first segment,
	// sjson edits the first: in a record with a second `_txc` (not one the
	// chassis writes), scrubWhole finds a path in the second and edits the
	// first, which no edit inside the first alone reproduces.
	if laterTxcKey(b[r.Index+len(r.Raw):]) {
		return nil, false
	}
	edited := scrubPaths(sub, txcHeaderRoots, txcBuiltinHints, txcURLPaths)
	if len(edited) == 0 {
		return nil, false // not an edit sjson makes to a valid object
	}
	if len(edited) == len(sub) && &edited[0] == &sub[0] {
		return b, true // nothing to scrub: ApplyHints handed sub back untouched
	}
	out := make([]byte, 0, len(b)-len(sub)+len(edited))
	out = append(out, b[:r.Index]...)
	out = append(out, edited...)
	out = append(out, b[r.Index+len(sub):]...)
	return out, true
}

// laterTxcKey reports whether gjson, having looked inside the first `_txc` of
// a record, would go on to another `_txc` key in rest (the bytes after that
// first value). gjson's object loop carries on from there exactly as it starts
// an object, so rest behind a '{' is scanned the same way, keys unescaped as
// gjson does. A key spelled "_txc" contains those bytes, an escaped one a
// backslash: rest with neither (as a chassis envelope's short tail) is done
// without the copy.
func laterTxcKey(rest []byte) bool {
	if !bytes.Contains(rest, []byte("_txc")) && bytes.IndexByte(rest, '\\') < 0 {
		return false
	}
	probe := make([]byte, 0, len(rest)+1)
	probe = append(probe, '{')
	probe = append(probe, rest...)
	return gjson.GetBytes(probe, "_txc").Exists()
}

// droppedRecord stands in for a record cut short that a stack's hints cover: a
// hint cannot be applied to JSON that has lost its end, and keeping it would
// keep what the stack asked to hide.
var droppedRecord = []byte(`{"_trace":"dropped: cut to the size cap, so this stack's redact and omit hints could not be applied"}`)

// scrubWith is Scrub, then a stack's hints. cut says the record was capped;
// noScrub skips Scrub and leaves the hints in force.
func scrubWith(b []byte, h Hints, cut, noScrub bool) []byte {
	if cut && !h.Empty() && len(b) > 0 && !gjson.ValidBytes(b) {
		return droppedRecord
	}
	// A capped record was scrubbed whole before the cap (AsyncSink).
	if !cut && !noScrub {
		b = Scrub(b)
	}
	return ApplyHints(b, h)
}

// HintLookup answers "what hints apply to this (tenant, stack) write?"
// AsyncSink calls it on the worker thread, off the request hot path.
// nil lookup ⇒ no redaction ever happens (the zero-cost default).
//
// Stack may be the empty string when an envelope hasn't been routed
// (boot/% fallback, system paths); callers should treat that as
// "lookup with stack=”" — the registry returns empty hints unless an
// untenanted/unstacked rule explicitly declared something.
type HintLookup func(tenant, stack string) Hints

// ApplyHints applies omits-then-redacts to b. Order matters at the
// margin: applying omits first lets `_txc.lmtp.msg` vanish without
// wasting a sentinel write on `_txc.lmtp.msg.headers.authorization`.
// It also makes behavior deterministic when an author lists the same
// path in both kinds. Returns the (possibly mutated) byte slice; the
// underlying array may or may not be reused by sjson.
func ApplyHints(b []byte, h Hints) []byte {
	if len(b) == 0 || h.Empty() {
		return b
	}
	for _, p := range h.Omit {
		if !gjson.GetBytes(b, p).Exists() {
			continue
		}
		if out, err := sjson.DeleteBytes(b, p); err == nil {
			b = out
		}
	}
	for _, p := range h.Redact {
		if !gjson.GetBytes(b, p).Exists() {
			continue
		}
		if out, err := sjson.SetBytes(b, p, "[REDACTED]"); err == nil {
			b = out
		}
	}
	return b
}

// RedactingSink wraps another Sink and applies a per-(tenant, stack)
// HintLookup to every envelope-bearing event before forwarding to the
// inner sink. Composable above or below an AsyncSink:
//
//	AsyncSink(RedactingSink(FileSink))   ← redaction runs on the
//	                                       async worker, off the
//	                                       request hot path
//	RedactingSink(FileSink)              ← sync mode; redaction runs
//	                                       on the request goroutine
//	                                       just before disk write
//
// A nil lookup means no stack hints: Scrub still runs on every record.
type RedactingSink struct {
	inner   Sink
	lookup  HintLookup
	noScrub bool
}

// NewRedactingSink wraps inner with redaction. Every sink is wrapped, also
// with a nil lookup (no rule declared any redact/omit). Scrub runs on every
// record unless the operator asked for NewHintOnlySink.
func NewRedactingSink(inner Sink, lookup HintLookup) Sink {
	return &RedactingSink{inner: inner, lookup: lookup}
}

// NewHintOnlySink applies stacks' hints but not Scrub, so credentials and raw
// mail reach the trace. It exists for debugging auth and mail on a chassis whose
// traces hold nothing worth protecting: --trace-no-scrub. Pair it with
// AsyncOpts.NoScrub, or capped records are still scrubbed.
func NewHintOnlySink(inner Sink, lookup HintLookup) Sink {
	return &RedactingSink{inner: inner, lookup: lookup, noScrub: true}
}

// Begin captures the request's tenant and (initial) stack, applies hints to
// the inbound payload, then forwards to the inner sink.
func (s *RedactingSink) Begin(info RequestInfo) RequestTracer {
	rt := &redactingTracer{
		lookup:  s.lookup,
		noScrub: s.noScrub,
		tenant:  info.Tenant,
		slots:   map[slot]struct{}{},
	}
	if info.Stack != "" {
		rt.slots[slot{info.Tenant, info.Stack}] = struct{}{}
	}
	if info.RedactStack != "" {
		rt.slots[slot{info.Tenant, info.RedactStack}] = struct{}{}
	}
	info.Payload = scrubWith(info.Payload, rt.union(), info.PayloadBytes > len(info.Payload), s.noScrub)
	rt.inner = s.inner.Begin(info)
	return rt
}

// Close forwards to the inner sink.
func (s *RedactingSink) Close(ctx context.Context) error { return s.inner.Close(ctx) }

// redactingTracer wraps the inner RequestTracer and applies the running
// union of hints — every (tenant, stack) the request has visited — on every
// forwarded call.
//
// The tenant is the STEP's. Every request enters the boot pipeline pinned
// to `_sys` and is re-tenanted by routing, so the tenant Begin sees is
// `_sys` for nearly every request; keying a tenant stack's hints by it
// found nothing, and no tenant's `WITH redact` / `WITH omit` ever applied.
type redactingTracer struct {
	inner   RequestTracer
	lookup  HintLookup
	noScrub bool
	tenant  string // Begin's: the fallback for a step that carries none

	mu    sync.Mutex // guards slots (parallel ops at the same scope share one tracer)
	slots map[slot]struct{}
}

// slot is one (tenant, stack) a request has run in.
type slot struct{ tenant, stack string }

// union builds the deduplicated hint lists for every (tenant, stack) the
// request has visited so far. Omit wins on collision.
func (t *redactingTracer) union() Hints {
	if t.lookup == nil {
		return Hints{}
	}
	t.mu.Lock()
	snap := make([]slot, 0, len(t.slots))
	for sl := range t.slots {
		snap = append(snap, sl)
	}
	t.mu.Unlock()
	if len(snap) == 0 {
		return Hints{}
	}
	var out Hints
	seenR := map[string]struct{}{}
	seenO := map[string]struct{}{}
	for _, sl := range snap {
		h := t.lookup(sl.tenant, sl.stack)
		for _, p := range h.Redact {
			if _, dup := seenR[p]; dup {
				continue
			}
			seenR[p] = struct{}{}
			out.Redact = append(out.Redact, p)
		}
		for _, p := range h.Omit {
			if _, dup := seenO[p]; dup {
				continue
			}
			seenO[p] = struct{}{}
			out.Omit = append(out.Omit, p)
		}
	}
	if len(out.Omit) > 0 && len(out.Redact) > 0 {
		filtered := out.Redact[:0]
		for _, p := range out.Redact {
			if _, drop := seenO[p]; drop {
				continue
			}
			filtered = append(filtered, p)
		}
		out.Redact = filtered
	}
	return out
}

func (t *redactingTracer) Step(info StepInfo) {
	if info.Stack != "" {
		tenant := info.Tenant
		if tenant == "" {
			tenant = t.tenant
		}
		t.mu.Lock()
		t.slots[slot{tenant, info.Stack}] = struct{}{}
		t.mu.Unlock()
	}
	h := t.union()
	info.Input = scrubWith(info.Input, h, info.InputBytes > len(info.Input), t.noScrub)
	info.Output = scrubWith(info.Output, h, info.OutputBytes > len(info.Output), t.noScrub)
	t.inner.Step(info)
}

func (t *redactingTracer) Event(ev TimelineEvent) {
	t.inner.Event(ev)
}

func (t *redactingTracer) End(status, reason string, finalPayload []byte) {
	// End carries no original size: a capped final shows as invalid JSON.
	finalPayload = scrubWith(finalPayload, t.union(), len(finalPayload) > 0 && !gjson.ValidBytes(finalPayload), t.noScrub)
	t.inner.End(status, reason, finalPayload)
}
