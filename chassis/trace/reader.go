package trace

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/hxid"
)

// ErrNotFound is returned by Reader.Get when the rid is absent.
var ErrNotFound = errors.New("trace: request not found")

// ListQuery is the read-side query for the trace list. IfNoneMatch is
// the client's cached ETag; backends that can cheaply detect "unchanged"
// set ListResult.NotModified so the handler can return 304 without a
// body. Limit/Grep mirror the ?limit=/?grep= params.
type ListQuery struct {
	Limit       int
	Grep        string
	IfNoneMatch string
	// Tenant, when non-empty, restricts the list to traces resolved to
	// that tenant slug (admin tenant-scoping). Empty = no filter (the
	// super-admin/operator chassis-wide view).
	Tenant string
	// Since and Until bound when the listed traces started: [Since,
	// Until). A zero one leaves that end open. A trace's start is its
	// rid's time (RIDTime), so a backend can skip what is outside the
	// window without reading it.
	Since, Until time.Time
}

// InWindow reports whether a trace that started at t is inside q's window.
func (q ListQuery) InWindow(t time.Time) bool {
	return (q.Since.IsZero() || !t.Before(q.Since)) && (q.Until.IsZero() || t.Before(q.Until))
}

// Windowed reports whether q bounds the traces' start at either end.
func (q ListQuery) Windowed() bool { return !q.Since.IsZero() || !q.Until.IsZero() }

// RIDTime is when the request with this rid started, read from the rid: a
// chassis rid is an hxid, made as its run began. ok is false for a rid
// that is not one, or whose time is implausible (before 2020, or more
// than a day ahead of this clock).
func RIDTime(rid string) (time.Time, bool) {
	t, ok := hxid.Time(rid)
	if !ok || t.Before(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)) || t.After(time.Now().Add(24*time.Hour)) {
		return time.Time{}, false
	}
	return t, true
}

// Summary is one row in the trace list (the wire shape the admin list
// endpoint emits; the admin handler copies these fields verbatim into
// its JSON struct).
type Summary struct {
	RID        string
	Src        string
	Tenant     string
	Stack      string
	Route      string
	StartedAt  string
	FinishedAt string
	DurationMs *int64
	Status     string
	// Error is the request-level reason a non-ok status occurred (the
	// pipeline error, e.g. "canceled while running test-stack/50 …").
	// Empty on success. Companion to Status; lifted from the request.end
	// timeline event (file backend) / set by the sink (NATS backend).
	Error string
	// Tags name what the trace is about, in the stack's words (EmitTags).
	Tags map[string]string
}

// Step is one op execution in the aggregated detail.
type Step struct {
	Name            string
	Operation       string
	Transport       string
	Stack           string
	Scope           int
	StartedAt       string
	FinishedAt      string
	DurationMs      int64
	Status          string
	InputBytes      int64
	OutputBytes     int64
	InputTruncated  bool
	OutputTruncated bool
	Error           string
	In              any
	Out             any

	// BodyRef, when set, says this step's bodies are not in the document and
	// are fetched one step at a time (StepBodyReader). It is opaque to all
	// but the reader that made it.
	BodyRef string

	// StackVersion is the version of Stack this step's rule came from. 0 when
	// it is not known: a trace from before it was recorded, a worker's callback.
	StackVersion int64

	// Model: set on a step that called a model.
	Model *ModelFacts

	// Passes / StopReason: set only for a step that repeated inside its
	// dispatch (a LOOP clause); see StepInfo.
	Passes     int
	StopReason string
}

// RequestDetail is the aggregated per-request document (everything the
// admin detail endpoint returns except the continuation cross-links,
// which the admin layer composes from the run store — kept out of here
// so the trace package doesn't depend on chassis/continuation).
type RequestDetail struct {
	RID        string
	Src        string
	Tenant     string
	Principal  string // who the request acted as; "" when no one signed in
	Stack      string
	Route      string
	StartedAt  string
	FinishedAt string
	DurationMs *int64
	Status     string
	// Error is the request-level reason for a non-ok Status (the pipeline
	// error). Empty on success. See Summary.Error.
	Error            string
	PayloadBytes     int64
	PayloadTruncated bool
	// Fuel is the total per-request fuel consumed (the metering primitive);
	// BytesOut is the final response size. Both come from the request.usage
	// timeline event the chassis emits at convergence. BytesIn is the
	// existing PayloadBytes. Zero when the event is absent (older traces,
	// resume traces).
	Fuel     int64
	BytesOut int64
	// Tags name what the trace is about, in the stack's words (EmitTags).
	Tags  map[string]string
	Steps []Step
	In    map[string]any
	Out   any
}

// ListResult is the aggregated list response. ETag is an OPAQUE cursor:
// the file backend uses an fs-stat fingerprint; a DB/index backend uses
// e.g. max ingest-id + count. The admin layer treats it as opaque and
// only echoes/compares it. NotModified ⇒ Traces is empty and the
// handler should emit 304.
type ListResult struct {
	Traces      []Summary
	Total       int
	ETag        string
	NotModified bool
}

// Reader is the read side of a trace backend. The admin endpoints go
// through this instead of the filesystem directly, so a separate-machine
// admin can read traces a chassis shipped to a central store. The
// built-in "file" reader preserves byte-for-byte the legacy fs behavior;
// "noop" returns empty/NotFound.
type Reader interface {
	// List returns newest-first summaries (≤ q.Limit), an opaque ETag,
	// and Total (full count, or match count when q.Grep != "").
	List(ctx context.Context, q ListQuery) (ListResult, error)

	// Get aggregates one request; full also embeds payloads. ErrNotFound
	// when rid is absent.
	Get(ctx context.Context, rid string, full bool) (RequestDetail, error)

	// IndexNames returns the newest ≤ max request ids plus the total
	// count, for the minimal HTML index page.
	IndexNames(ctx context.Context, max int) (names []string, total int, err error)

	// RawFS exposes the raw artifact tree for the browse-it file server,
	// when the backend is filesystem-shaped. (nil,false) ⇒ the admin
	// serves 404 for the raw path (non-fs backends).
	RawFS() (http.FileSystem, bool)
}

// TenantGetter is what a Reader offers when knowing the tenant narrows the
// search for a trace: an archive keyed by tenant reads that tenant's keys
// alone, not every tenant's. It is optional. tenant is never empty; the
// result is ErrNotFound for a trace of another tenant.
type TenantGetter interface {
	GetForTenant(ctx context.Context, rid, tenant string, full bool) (RequestDetail, error)
}

// ReaderConstructor builds a Reader from StoreConfig (same config the
// Sink side gets).
type ReaderConstructor func(StoreConfig) (Reader, error)

var readerRegistry = map[string]ReaderConstructor{}

// RegisterReader registers a named Reader backend (called from init();
// built-ins register from this package, so no blank import is needed).
func RegisterReader(name string, c ReaderConstructor) { readerRegistry[name] = c }

// OpenReader constructs the named Reader; unknown name is a hard error.
func OpenReader(name string, cfg StoreConfig) (Reader, error) {
	c, ok := readerRegistry[name]
	if !ok {
		avail := make([]string, 0, len(readerRegistry))
		for k := range readerRegistry {
			avail = append(avail, k)
		}
		sort.Strings(avail)
		return nil, &unknownReaderError{name: name, avail: avail}
	}
	return c(cfg)
}

type unknownReaderError struct {
	name  string
	avail []string
}

func (e *unknownReaderError) Error() string {
	return "trace: unknown reader " + e.name + " (available: " + joinStrings(e.avail) + ")"
}

func joinStrings(s []string) string {
	out := ""
	for i, v := range s {
		if i > 0 {
			out += " "
		}
		out += v
	}
	return out
}

func init() {
	RegisterReader("noop", func(StoreConfig) (Reader, error) { return noopReader{}, nil })
}

// noopReader is the reader for the noop backend / trace-off: nothing was
// written, so the list is empty and every rid is NotFound.
type noopReader struct{}

func (noopReader) List(context.Context, ListQuery) (ListResult, error) {
	return ListResult{Traces: []Summary{}}, nil
}
func (noopReader) Get(context.Context, string, bool) (RequestDetail, error) {
	return RequestDetail{}, ErrNotFound
}
func (noopReader) IndexNames(context.Context, int) ([]string, int, error) { return nil, 0, nil }
func (noopReader) RawFS() (http.FileSystem, bool)                         { return nil, false }
