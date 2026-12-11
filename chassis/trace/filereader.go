package trace

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// fileReader is the filesystem-backed Reader. It is a verbatim move of
// the legacy admin trace read path (newest-first by dir mtime, full
// file-walk grep, fs-stat ETag, per-rid aggregation from
// in.json/timeline.jsonl/steps/*/meta.json), so single-box/colocated
// deploys behave byte-for-byte as before.
type fileReader struct {
	dir string
}

func init() {
	RegisterReader("file", func(cfg StoreConfig) (Reader, error) {
		return &fileReader{dir: cfg.Dir}, nil
	})
}

const (
	fileListDefaultLimit = 50
	fileListMaxLimit     = 500
	fileListGrepScanMax  = 5000
	fileListGrepFileCap  = 1 << 20
)

// validRID matches the character class hxid emits (alphanumerics) plus
// the legacy `_-`. Anything else is rejected before it touches a path.
var validRID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func (fr *fileReader) RawFS() (http.FileSystem, bool) {
	return http.Dir(fr.dir), true
}

// IndexNames: newest-first by dir name (legacy behavior of the HTML
// index — hxid is time-sortable; reverse-name-sort = newest-first
// without per-entry Stat).
func (fr *fileReader) IndexNames(_ context.Context, max int) ([]string, int, error) {
	dir := filepath.Join(fr.dir, "requests")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Slice(names, func(i, j int) bool { return names[i] > names[j] })
	total := len(names)
	if max > 0 && len(names) > max {
		names = names[:max]
	}
	return names, total, nil
}

func (fr *fileReader) Get(_ context.Context, rid string, full bool) (RequestDetail, error) {
	if !validRID.MatchString(rid) {
		return RequestDetail{}, ErrNotFound
	}
	reqDir := filepath.Join(fr.dir, "requests", rid)
	if _, err := os.Stat(reqDir); err != nil {
		if os.IsNotExist(err) {
			return RequestDetail{}, ErrNotFound
		}
		return RequestDetail{}, err
	}
	d := RequestDetail{RID: rid, Status: "in-flight", Steps: []Step{}}
	readHeader(reqDir, &d, full)
	readTimeline(reqDir, &d)
	readSteps(reqDir, &d, full)
	if full {
		readOut(reqDir, &d)
	}
	return d, nil
}

func readHeader(reqDir string, d *RequestDetail, full bool) {
	data, err := os.ReadFile(filepath.Join(reqDir, "in.json"))
	if err != nil {
		return
	}
	var in map[string]any
	if err := json.Unmarshal(data, &in); err != nil {
		return
	}
	if v, ok := in["src"].(string); ok {
		d.Src = v
	}
	if v, ok := in["tenant"].(string); ok {
		d.Tenant = v
	}
	if v, ok := in["principal"].(string); ok {
		d.Principal = v
	}
	if v, ok := in["stack"].(string); ok {
		d.Stack = v
	}
	if v, ok := in["started_at"].(string); ok {
		d.StartedAt = v
	}
	switch v := in["payload_bytes"].(type) {
	case float64:
		d.PayloadBytes = int64(v)
	case int64:
		d.PayloadBytes = v
	}
	if v, ok := in["payload_truncated"].(bool); ok {
		d.PayloadTruncated = v
	}
	if full {
		d.In = in
	}
}

func readTimeline(reqDir string, d *RequestDetail) {
	f, err := os.Open(filepath.Join(reqDir, "timeline.jsonl"))
	if err != nil {
		return
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for s.Scan() {
		var ev map[string]any
		if err := json.Unmarshal(s.Bytes(), &ev); err != nil {
			continue
		}
		switch ev["event"] {
		case "stage.jump":
			if d.Route == "" {
				if v, ok := ev["to"].(string); ok {
					d.Route = v
				}
			}
		case EventTags:
			d.Tags = mergeTags(d.Tags, TagsFrom(ev))
		case "request.end":
			if v, ok := ev["ts"].(string); ok {
				d.FinishedAt = v
			}
			if v, ok := ev["status"].(string); ok && v != "" {
				d.Status = v
			}
			// The request-level reason a non-ok status occurred. Written
			// only when non-empty (file.go End), so absent on ok requests.
			if v, ok := ev["reason"].(string); ok && v != "" {
				d.Error = v
			}
			if v, ok := ev["duration_ms"].(float64); ok {
				n := int64(v)
				d.DurationMs = &n
			}
		case "request.usage":
			if v, ok := ev["fuel"].(float64); ok {
				d.Fuel = int64(v)
			}
			if v, ok := ev["bytes_out"].(float64); ok {
				d.BytesOut = int64(v)
			}
			// Resolved tenant (the one the pipeline routed to), which
			// overrides the `_sys` entry tenant in in.json — every request
			// enters pinned to _sys, so in.json is always _sys. This is the
			// value admin tenant-scoping filters on.
			if v, ok := ev["tenant"].(string); ok && v != "" {
				d.Tenant = v
			}
		}
	}
}

func mergeTags(into, tags map[string]string) map[string]string {
	if len(tags) == 0 {
		return into
	}
	if into == nil {
		into = make(map[string]string, len(tags))
	}
	for k, v := range tags {
		into[k] = v
	}
	return into
}

func readSteps(reqDir string, d *RequestDetail, full bool) {
	entries, err := os.ReadDir(filepath.Join(reqDir, "steps"))
	if err != nil {
		return
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		stepDir := filepath.Join(reqDir, "steps", e.Name())
		data, err := os.ReadFile(filepath.Join(stepDir, "meta.json"))
		if err != nil {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		st := Step{}
		if v, ok := m["name"].(string); ok {
			st.Name = v
		}
		if v, ok := m["operation"].(string); ok {
			st.Operation = v
		}
		if v, ok := m["transport"].(string); ok {
			st.Transport = v
		}
		if v, ok := m["stack"].(string); ok {
			st.Stack = v
		}
		if v, ok := m["scope"].(float64); ok {
			st.Scope = int(v)
		}
		if v, ok := m["started_at"].(string); ok {
			st.StartedAt = v
		}
		if v, ok := m["finished_at"].(string); ok {
			st.FinishedAt = v
		}
		if v, ok := m["duration_ms"].(float64); ok {
			st.DurationMs = int64(v)
		}
		if v, ok := m["status"].(string); ok {
			st.Status = v
		}
		if v, ok := m["input_bytes"].(float64); ok {
			st.InputBytes = int64(v)
		}
		if v, ok := m["output_bytes"].(float64); ok {
			st.OutputBytes = int64(v)
		}
		if v, ok := m["input_truncated"].(bool); ok {
			st.InputTruncated = v
		}
		if v, ok := m["output_truncated"].(bool); ok {
			st.OutputTruncated = v
		}
		if v, ok := m["error"].(string); ok {
			st.Error = v
		}
		if v, ok := m["passes"].(float64); ok {
			st.Passes = int(v)
		}
		if v, ok := m["stop_reason"].(string); ok {
			st.StopReason = v
		}
		if v, ok := m["stack_version"].(float64); ok {
			st.StackVersion = int64(v)
		}
		if v, ok := m["model"]; ok {
			if b, err := json.Marshal(v); err == nil {
				var f ModelFacts
				if json.Unmarshal(b, &f) == nil {
					st.Model = &f
				}
			}
		}
		if full {
			if fileBodiesLarge(stepDir) {
				st.BodyRef = e.Name() // fetched alone, by StepBody
			} else {
				if b, err := os.ReadFile(filepath.Join(stepDir, "in.json")); err == nil {
					var v any
					if json.Unmarshal(b, &v) == nil {
						st.In = v
					}
				}
				if b, err := os.ReadFile(filepath.Join(stepDir, "out.json")); err == nil {
					var v any
					if json.Unmarshal(b, &v) == nil {
						st.Out = v
					}
				}
			}
		}
		d.Steps = append(d.Steps, st)
	}
}

// fileInlineMax is the largest pair of bodies a document carries. Above it a
// page loads the step alone when someone opens it. A trace of a long run would
// otherwise send every envelope it saw to show a list of steps.
const fileInlineMax = 256 << 10

func fileBodiesLarge(stepDir string) bool {
	var n int64
	for _, name := range []string{"in.json", "out.json"} {
		if fi, err := os.Stat(filepath.Join(stepDir, name)); err == nil {
			n += fi.Size()
		}
	}
	return n > fileInlineMax
}

// StepBody reads one step's bodies. ref is the step's folder, and it is a
// value that came through a browser: it must name one folder of this trace
// and nothing else. The read goes through an os.Root on the trace's steps
// folder, so a link that leads out of it is refused too. A body that is not
// JSON reads as absent, as it does in a document.
func (fr *fileReader) StepBody(_ context.Context, rid, ref, tenant string) (StepBody, error) {
	if !validRID.MatchString(rid) || !filepath.IsLocal(ref) || ref == "." || ref != filepath.Base(ref) {
		return StepBody{}, ErrNotFound
	}
	reqDir := filepath.Join(fr.dir, "requests", rid)
	if tenant != "" {
		d := RequestDetail{}
		readHeader(reqDir, &d, false)
		readTimeline(reqDir, &d)
		if d.Tenant != tenant {
			return StepBody{}, ErrNotFound
		}
	}
	steps, err := os.OpenRoot(filepath.Join(reqDir, "steps"))
	if err != nil {
		return StepBody{}, ErrNotFound
	}
	defer steps.Close()
	if fi, err := steps.Stat(ref); err != nil || !fi.IsDir() {
		return StepBody{}, ErrNotFound
	}
	read := func(name string) json.RawMessage {
		b, err := steps.ReadFile(filepath.Join(ref, name))
		if err != nil || !json.Valid(b) {
			return nil
		}
		return b
	}
	return StepBody{In: read("in.json"), Out: read("out.json")}, nil
}

func readOut(reqDir string, d *RequestDetail) {
	b, err := os.ReadFile(filepath.Join(reqDir, "out.json"))
	if err != nil {
		return
	}
	var v any
	if json.Unmarshal(b, &v) == nil {
		d.Out = v
	}
}

func (fr *fileReader) List(_ context.Context, q ListQuery) (ListResult, error) {
	dir := filepath.Join(fr.dir, "requests")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return ListResult{Traces: []Summary{}}, nil
		}
		return ListResult{}, err
	}

	// Trace dirs, newest-first by mtime (scheme-agnostic; resume-<...>
	// RIDs aren't name-time-sortable).
	dirs := entries[:0]
	mtime := make(map[string]int64)
	for _, e := range entries {
		if e.IsDir() && validRID.MatchString(e.Name()) {
			dirs = append(dirs, e)
			if fi, ierr := e.Info(); ierr == nil {
				mtime[e.Name()] = fi.ModTime().UnixNano()
			}
		}
	}
	sort.Slice(dirs, func(i, j int) bool {
		mi, mj := mtime[dirs[i].Name()], mtime[dirs[j].Name()]
		if mi != mj {
			return mi > mj
		}
		return dirs[i].Name() > dirs[j].Name()
	})
	if q.Windowed() {
		// A trace's start is its rid's time; one whose rid has none (a
		// resume-<...>) goes by when it was last written.
		in := dirs[:0]
		for _, e := range dirs {
			t, ok := RIDTime(e.Name())
			if !ok {
				t = time.Unix(0, mtime[e.Name()])
			}
			if q.InWindow(t) {
				in = append(in, e)
			}
		}
		dirs = in
	}

	limit := fileListDefaultLimit
	if q.Limit > 0 {
		limit = q.Limit
		if limit > fileListMaxLimit {
			limit = fileListMaxLimit
		}
	}
	grep := strings.ToLower(q.Grep)

	etag := computeListETag(dir, dirs, limit, grep, q.Tenant, windowKey(q))
	res := ListResult{ETag: etag}
	if etag != "" && q.IfNoneMatch != "" && q.IfNoneMatch == etag {
		res.NotModified = true
		return res, nil
	}

	res.Traces = make([]Summary, 0, limit)
	if grep == "" && q.Tenant == "" {
		res.Total = len(dirs)
		if len(dirs) > limit {
			dirs = dirs[:limit]
		}
		for _, e := range dirs {
			res.Traces = append(res.Traces, readListEntry(filepath.Join(dir, e.Name()), e.Name()))
		}
	} else {
		// Scan path: grep and/or tenant filtering. Tenant scoping needs the
		// entry's RESOLVED tenant (from its request.usage event), so read the
		// entry before the count/limit decision when filtering by tenant.
		scanCap := fileListGrepScanMax
		if scanCap > len(dirs) {
			scanCap = len(dirs)
		}
		for _, e := range dirs[:scanCap] {
			reqDir := filepath.Join(dir, e.Name())
			if grep != "" && !matchesGrep(reqDir, grep) {
				continue
			}
			var entry Summary
			read := false
			if q.Tenant != "" {
				entry = readListEntry(reqDir, e.Name())
				read = true
				if entry.Tenant != q.Tenant {
					continue
				}
			}
			res.Total++
			if len(res.Traces) < limit {
				if !read {
					entry = readListEntry(reqDir, e.Name())
				}
				res.Traces = append(res.Traces, entry)
			}
		}
	}
	return res, nil
}

// windowKey is q's window for an ETag: the same list in another window is
// another answer.
func windowKey(q ListQuery) string {
	if !q.Windowed() {
		return ""
	}
	return fmt.Sprintf(" window=%d-%d", q.Since.UnixMilli(), q.Until.UnixMilli())
}

func computeListETag(reqRoot string, dirs []os.DirEntry, limit int, grep, tenant, window string) string {
	h := fnv.New64a()
	fmt.Fprintf(h, "v=1 limit=%d grep=%s tenant=%s%s total=%d\n", limit, grep, tenant, window, len(dirs))
	top := limit
	if grep != "" || tenant != "" {
		top = fileListGrepScanMax
	}
	if top > len(dirs) {
		top = len(dirs)
	}
	for _, e := range dirs[:top] {
		reqDir := filepath.Join(reqRoot, e.Name())
		fmt.Fprintf(h, "rid=%s\n", e.Name())
		if grep == "" {
			fingerprintFile(h, filepath.Join(reqDir, "in.json"))
			fingerprintFile(h, filepath.Join(reqDir, "timeline.jsonl"))
		} else {
			_ = filepath.WalkDir(reqDir, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return nil
				}
				info, err := d.Info()
				if err != nil {
					return nil
				}
				rel, _ := filepath.Rel(reqDir, path)
				fmt.Fprintf(h, "%s %d %d\n", rel, info.Size(), info.ModTime().UnixNano())
				return nil
			})
		}
	}
	return `"` + hex.EncodeToString(h.Sum(nil)) + `"`
}

func fingerprintFile(h io.Writer, path string) {
	info, err := os.Stat(path)
	if err != nil {
		fmt.Fprintf(h, "%s missing\n", filepath.Base(path))
		return
	}
	fmt.Fprintf(h, "%s %d %d\n", filepath.Base(path), info.Size(), info.ModTime().UnixNano())
}

func matchesGrep(reqDir, needle string) bool {
	if needle == "" {
		return true
	}
	needleBytes := []byte(needle)
	found := false
	_ = filepath.WalkDir(reqDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if found {
			return filepath.SkipAll
		}
		if fileContainsCI(path, needleBytes) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func fileContainsCI(path string, needle []byte) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf, err := io.ReadAll(io.LimitReader(f, fileListGrepFileCap))
	if err != nil || len(buf) == 0 {
		return false
	}
	return bytes.Contains(bytes.ToLower(buf), needle)
}

func readListEntry(reqDir, rid string) Summary {
	s := Summary{RID: rid, Status: "in-flight"}
	if data, err := os.ReadFile(filepath.Join(reqDir, "in.json")); err == nil {
		var in map[string]any
		if json.Unmarshal(data, &in) == nil {
			if v, ok := in["src"].(string); ok {
				s.Src = v
			}
			if v, ok := in["tenant"].(string); ok {
				s.Tenant = v
			}
			if v, ok := in["stack"].(string); ok {
				s.Stack = v
			}
			if v, ok := in["started_at"].(string); ok {
				s.StartedAt = v
			}
		}
	}
	if f, err := os.Open(filepath.Join(reqDir, "timeline.jsonl")); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			var ev map[string]any
			if json.Unmarshal(sc.Bytes(), &ev) != nil {
				continue
			}
			switch ev["event"] {
			case EventTags:
				s.Tags = mergeTags(s.Tags, TagsFrom(ev))
			case "stage.jump":
				if s.Route == "" {
					if v, ok := ev["to"].(string); ok {
						s.Route = v
					}
				}
			case "request.end":
				if v, ok := ev["ts"].(string); ok {
					s.FinishedAt = v
				}
				if v, ok := ev["status"].(string); ok && v != "" {
					s.Status = v
				}
				if v, ok := ev["reason"].(string); ok && v != "" {
					s.Error = v
				}
				if v, ok := ev["duration_ms"].(float64); ok {
					n := int64(v)
					s.DurationMs = &n
				}
			case "request.usage":
				// Resolved tenant overrides the `_sys` entry tenant in
				// in.json — what admin tenant-scoping filters on.
				if v, ok := ev["tenant"].(string); ok && v != "" {
					s.Tenant = v
				}
			}
		}
	}
	return s
}
