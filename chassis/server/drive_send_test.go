package server

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/loremlabs/thanks-computer/chassis/blob"
	chdrive "github.com/loremlabs/thanks-computer/chassis/drive"
	"github.com/loremlabs/thanks-computer/chassis/operation"
	"github.com/loremlabs/thanks-computer/chassis/processor"
)

// sendFile runs drive/send with the given WITH meta and request JSON, from
// the source src.
func sendFile(t *testing.T, d driveDeps, tenant, src, meta, in string) string {
	t.Helper()
	ctx := operation.WithMeta(processor.WithSource(processor.WithTenant(context.Background(), tenant), src), meta)
	pl, err := driveSend(ctx, d, []byte(in))
	if err != nil {
		t.Fatalf("Go error (must be envelope-surfaced): %v", err)
	}
	return pl.Raw
}

func sendHas(method, etag string) string {
	return `{"_txc":{"web":{"req":{"method":"` + method + `","headers":{"If-None-Match":["\"` + etag + `\""]}}}}}`
}

func TestDriveSend(t *testing.T) {
	// The reference's place is the one the processor keeps authors out of.
	if chdrive.SentPath != blob.SentPath {
		t.Fatalf("drive/send leaves its reference at %q, blob/send at %q", chdrive.SentPath, blob.SentPath)
	}
	d := newDriveDeps(t, nil)
	d.maxBytes = 4 // the envelope's cap: nothing goes in it, so it does not apply
	page := []byte("<script>alert(document.domain)</script>")
	d.maxBytes = 0
	callDrive(t, driveCollection, d, "acme", `{"name":"docs"}`)
	out := callDrive(t, drivePut, d, "acme",
		`{"collection":"docs","path":"Pins/a/page.html","parents":true,"value":"`+b64(page)+`","content_type":"text/html"}`)
	if gjson.Get(out, "_drive.error").Exists() {
		t.Fatalf("put = %s", out)
	}
	d.maxBytes = 4
	id, sha := gjson.Get(out, "_drive.resource_id").String(), shaOf(page)
	coll, _, err := d.store.GetCollection(context.Background(), "acme", "docs")
	if err != nil {
		t.Fatal(err)
	}
	want := chdrive.Whole("acme", coll.ID, id, sha, int64(len(page)))

	for name, meta := range map[string]string{
		"by path": `{"collection":"docs","path":"Pins/a/page.html","into":"_f"}`,
		"by id":   `{"collection":"docs","resource_id":"` + id + `","into":"_f"}`,
	} {
		out := sendFile(t, d, "acme", "http", meta, sendGET)
		h := gjson.Get(out, "_txc.web.res.headers")
		if gjson.Get(out, "_f").Exists() || gjson.Get(out, "_txc.web.res.status").Int() != 200 || !gjson.Get(out, "_txc.halt").Bool() {
			t.Fatalf("%s: send = %s", name, out)
		}
		// Inert, as the signed door is: this file is a page that would run.
		for k, v := range map[string]string{
			"content-type":            "text/html",
			"accept-ranges":           "bytes",
			"etag":                    `"` + sha + `"`,
			"cache-control":           "private, max-age=0, must-revalidate",
			"content-disposition":     `attachment; filename="page.html"; filename*=UTF-8''page.html`,
			"x-content-type-options":  "nosniff",
			"content-security-policy": "sandbox; default-src 'none'",
		} {
			if got := h.Get(k + ".0").String(); got != v {
				t.Errorf("%s: %s = %q, want %q", name, k, got, v)
			}
		}
		if s, ok := chdrive.SentFrom(out); !ok || s != want {
			t.Errorf("%s: reference = %+v %v, want %+v", name, s, ok, want)
		}
		if _, ok := blob.SentFrom(out); ok {
			t.Errorf("%s: read as a blob's reference: %s", name, out)
		}
		if strings.Contains(out, b64(page)) || gjson.Get(out, "_txc.web.res.body").Exists() {
			t.Errorf("%s: the bytes are in the envelope: %s", name, out)
		}
	}

	// Its own name and its own policy.
	out = sendFile(t, d, "acme", "http",
		`{"collection":"docs","resource_id":"`+id+`","filename":"Q3 “final”.html","cache_control":"private, max-age=300"}`, sendGET)
	h := gjson.Get(out, "_txc.web.res.headers")
	if h.Get("cache-control.0").String() != "private, max-age=300" ||
		!strings.HasPrefix(h.Get("content-disposition.0").String(), `attachment; filename="Q3 _final_.html"; filename*=UTF-8''Q3%20`) {
		t.Errorf("named = %s", out)
	}

	// The client has it: 304, no reference, for GET and HEAD.
	for _, method := range []string{"GET", "HEAD"} {
		out = sendFile(t, d, "acme", "http", `{"collection":"docs","resource_id":"`+id+`"}`, sendHas(method, sha))
		if _, ok := chdrive.SentFrom(out); ok || gjson.Get(out, "_txc.web.res.status").Int() != 304 || !gjson.Get(out, "_txc.halt").Bool() ||
			gjson.Get(out, "_txc.web.res.headers.etag.0").String() != `"`+sha+`"` {
			t.Errorf("conditional %s = %s", method, out)
		}
	}
	// It has another version: the whole file.
	out = sendFile(t, d, "acme", "http", `{"collection":"docs","resource_id":"`+id+`"}`, sendHas("GET", strings.Repeat("0", 64)))
	if s, ok := chdrive.SentFrom(out); !ok || s != want || gjson.Get(out, "_txc.web.res.status").Int() != 200 {
		t.Errorf("stale conditional = %s", out)
	}
	// A HEAD is answered as the GET would be; the web head writes no body.
	out = sendFile(t, d, "acme", "http", `{"collection":"docs","resource_id":"`+id+`"}`, `{"_txc":{"web":{"req":{"method":"HEAD"}}}}`)
	if s, ok := chdrive.SentFrom(out); !ok || s != want {
		t.Errorf("HEAD = %s", out)
	}

	// Refusals leave the run going, with nothing of a response in it.
	file := `{"collection":"docs","resource_id":"` + id + `"}`
	for name, c := range map[string]struct{ tenant, src, meta, in, code string }{
		"missing":             {"acme", "http", `{"collection":"docs","path":"Pins/a/no.html"}`, sendGET, "txco_drive_not_found"},
		"missing id":          {"acme", "http", `{"collection":"docs","resource_id":"dr_nope"}`, sendGET, "txco_drive_not_found"},
		"a directory":         {"acme", "http", `{"collection":"docs","path":"Pins/a"}`, sendGET, "txco_drive_is_directory"},
		"no such collection":  {"acme", "http", `{"collection":"nope","path":"x"}`, sendGET, "txco_drive_not_found"},
		"another tenant":      {"other", "http", file, sendGET, "txco_drive_not_found"},
		"both addresses":      {"acme", "http", `{"collection":"docs","path":"Pins/a/page.html","resource_id":"` + id + `"}`, sendGET, "txco_drive_invalid_arg"},
		"no address":          {"acme", "http", `{"collection":"docs"}`, sendGET, "txco_drive_invalid_arg"},
		"a path for a name":   {"acme", "http", `{"collection":"docs","resource_id":"` + id + `","filename":"a/b.html"}`, sendGET, "txco_drive_invalid_arg"},
		"a number for a name": {"acme", "http", `{"collection":"docs","resource_id":"` + id + `","filename":7}`, sendGET, "txco_drive_invalid_arg"},
		"not web":             {"acme", "cron", file, sendGET, "txco_drive_unsupported"},
		"streaming":           {"acme", "http", file, `{"_txc":{"runtime":{"http_stream_open":true}}}`, "txco_drive_unsupported"},
	} {
		out := sendFile(t, d, c.tenant, c.src, c.meta, c.in)
		if got := gjson.Get(out, "_drive.error.code").String(); got != c.code {
			t.Errorf("%s: code = %q, want %q: %s", name, got, c.code, out)
		}
		if gjson.Get(out, "_txc").Exists() {
			t.Errorf("%s: shaped a response: %s", name, out)
		}
	}
	d.store = nil
	if got := gjson.Get(sendFile(t, d, "acme", "http", file, sendGET), "_drive.error.code").String(); got != "txco_drive_disabled" {
		t.Errorf("no store: code = %q", got)
	}
}

func TestDriveSentOpener(t *testing.T) {
	ctx := context.Background()
	d := newDriveDeps(t, nil)
	callDrive(t, driveCollection, d, "acme", `{"name":"docs"}`)
	callDrive(t, driveCollection, d, "other", `{"name":"docs"}`)
	out := callDrive(t, drivePut, d, "acme", `{"collection":"docs","path":"a.txt","value":"first version","encoding":"utf8"}`)
	if gjson.Get(out, "_drive.error").Exists() {
		t.Fatalf("put = %s", out)
	}
	coll, _, _ := d.store.GetCollection(ctx, "acme", "docs")
	theirs, _, _ := d.store.GetCollection(ctx, "other", "docs")
	ref := chdrive.Whole("acme", coll.ID, gjson.Get(out, "_drive.resource_id").String(), shaOf([]byte("first version")), 13)
	open := driveSentOpener(d.store)

	rc, n, err := open(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	// The op decided which bytes; the web head gets no way to choose others.
	if _, ok := rc.(io.Seeker); ok {
		t.Error("the opened file can seek, so the web head could serve a range the op did not price")
	}
	if b, _ := io.ReadAll(rc); string(b) != "first version" || n != 13 {
		t.Errorf("read %q (%d)", b, n)
	}
	_ = rc.Close()
	// The bytes the reference names, and no others.
	for name, c := range map[string]struct {
		off, n int64
		want   string
	}{"the tail": {6, 7, "version"}, "the head": {0, 5, "first"}, "the middle": {2, 3, "rst"}, "one byte": {12, 1, "n"}, "none": {13, 0, ""}} {
		part := ref
		part.Offset, part.Length = c.off, c.n
		rc, n, err := open(ctx, part)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if b, _ := io.ReadAll(rc); string(b) != c.want || n != c.n {
			t.Errorf("%s: read %q (%d), want %q", name, b, n, c.want)
		}
		_ = rc.Close()
	}

	// Every way the reference can be wrong is a refusal, never other bytes.
	with := func(f func(*chdrive.Sent)) chdrive.Sent { s := ref; f(&s); return s }
	for name, s := range map[string]chdrive.Sent{
		"another tenant's claim":      with(func(s *chdrive.Sent) { s.Tenant = "other" }),
		"another tenant's collection": with(func(s *chdrive.Sent) { s.Collection = theirs.ID }),
		"no such collection":          with(func(s *chdrive.Sent) { s.Collection = "dc_nope" }),
		"no such file":                with(func(s *chdrive.Sent) { s.Resource = "dr_nope" }),
		"other bytes":                 with(func(s *chdrive.Sent) { s.ETag = strings.Repeat("0", 64) }),
	} {
		if rc, _, err := open(ctx, s); err == nil {
			_ = rc.Close()
			t.Errorf("%s: opened", name)
		}
	}

	// Rewritten between the op and the write: the old ETag gets no bytes.
	out = callDrive(t, drivePut, d, "acme", `{"collection":"docs","path":"a.txt","value":"second","encoding":"utf8"}`)
	if gjson.Get(out, "_drive.error").Exists() {
		t.Fatalf("rewrite = %s", out)
	}
	if rc, _, err := open(ctx, ref); !errors.Is(err, errSentFileChanged) {
		if rc != nil {
			_ = rc.Close()
		}
		t.Errorf("a rewritten file: err = %v", err)
	}
	// Deleted: gone.
	callDrive(t, driveDelete, d, "acme", `{"collection":"docs","path":"a.txt"}`)
	if _, _, err := open(ctx, with(func(s *chdrive.Sent) { s.ETag = shaOf([]byte("second")); s.Size, s.Length = 6, 6 })); !errors.Is(err, chdrive.ErrNotFound) {
		t.Errorf("a deleted file: err = %v", err)
	}
}

// A deferred page whose run ended in a drive send still has its body, and its
// usage counts the file.
func TestContinuationPageCarriesSentFile(t *testing.T) {
	ctx, runs := context.Background(), newRuns(t)
	ref := chdrive.Whole("acme", "dc_1", "dr_1", strings.Repeat("ab", 32), 3)
	result := `{"_txc":{"tenant":"acme","web":{"res":{"status":200},"send":"` + ref.String() + `"}}}`
	runID, rcid, err := runs.CreateRun(ctx, "tnt", "site", "", "site/100", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runs.WriteResult(ctx, runID, []byte(result)); err != nil {
		t.Fatal(err)
	}
	env := continuationResultBody(ctx, runs, 0, envIn(t, rcid, ""))
	if s, ok := chdrive.SentFrom(env); !ok || s != ref || gjson.Get(env, "_txc.tenant").Exists() {
		t.Fatalf("page = %s", env)
	}
	blobRef := `{"_txc":{"web":{"send":"` + blob.Sent{SHA256: strings.Repeat("ab", 32), Size: 5}.String() + `"}}}`
	if sentBytes(result) != 3 || sentBytes(blobRef) != 5 || sentBytes(`{}`) != 0 {
		t.Errorf("sentBytes = %d, %d, %d", sentBytes(result), sentBytes(blobRef), sentBytes(`{}`))
	}
	// A HEAD sends no body, whichever kind the reference is.
	for _, env := range []string{result, blobRef} {
		head, _ := sjson.Set(env, "_txc.web.req.method", "HEAD")
		get, _ := sjson.Set(env, "_txc.web.req.method", "GET")
		if sentBytes(head) != 0 || sentBytes(get) == 0 {
			t.Errorf("sentBytes: HEAD %d, GET %d of %s", sentBytes(head), sentBytes(get), env)
		}
	}
}

// Which bytes a request is sent. The op decides, so what it is charged for,
// what the usage line counts and what the web head writes are one number.
func TestDriveSendRange(t *testing.T) {
	const etag = `"e"`
	req := func(method string, headers map[string][]string) []byte {
		in := `{"_txc":{"web":{"req":{"method":"` + method + `"}}}}`
		for k, v := range headers {
			in, _ = sjson.Set(in, "_txc.web.req.headers."+k, v)
		}
		return []byte(in)
	}
	rng := func(v ...string) map[string][]string { return map[string][]string{"Range": v} }
	for name, c := range map[string]struct {
		in           []byte
		size         int64
		off, n, part int64
	}{
		"no Range":                     {req("GET", nil), 100, 0, 100, rangeWhole},
		"first bytes":                  {req("GET", rng("bytes=0-9")), 100, 0, 10, rangePart},
		"one byte":                     {req("GET", rng("bytes=5-5")), 100, 5, 1, rangePart},
		"to the end":                   {req("GET", rng("bytes=90-")), 100, 90, 10, rangePart},
		"all of it, as a range":        {req("GET", rng("bytes=0-")), 100, 0, 100, rangePart},
		"an end past the file":         {req("GET", rng("bytes=90-5000")), 100, 90, 10, rangePart},
		"an end too large to hold":     {req("GET", rng("bytes=90-99999999999999999999999")), 100, 90, 10, rangePart},
		"the last ten":                 {req("GET", rng("bytes=-10")), 100, 90, 10, rangePart},
		"the last, more than there is": {req("GET", rng("bytes=-5000")), 100, 0, 100, rangePart},
		"with spaces":                  {req("GET", rng("  bytes= 2 - 4 ")), 100, 2, 3, rangePart},
		"a start past the end":         {req("GET", rng("bytes=100-")), 100, 0, 0, rangeUnsatisfiable},
		"…with an end":                 {req("GET", rng("bytes=500-600")), 100, 0, 0, rangeUnsatisfiable},
		"…too large to hold":           {req("GET", rng("bytes=99999999999999999999999-")), 100, 0, 0, rangeUnsatisfiable},
		"the last none":                {req("GET", rng("bytes=-0")), 100, 0, 0, rangeUnsatisfiable},
		// Everything else is the whole file: always a correct answer.
		"several ranges":             {req("GET", rng("bytes=0-1,5-6")), 100, 0, 100, rangeWhole},
		"a trailing comma":           {req("GET", rng("bytes=0-1,")), 100, 0, 100, rangeWhole},
		"two Range headers":          {req("GET", rng("bytes=0-1", "bytes=5-6")), 100, 0, 100, rangeWhole},
		"an end before the start":    {req("GET", rng("bytes=9-2")), 100, 0, 100, rangeWhole},
		"another unit":               {req("GET", rng("lines=0-9")), 100, 0, 100, rangeWhole},
		"no unit":                    {req("GET", rng("0-9")), 100, 0, 100, rangeWhole},
		"no dash":                    {req("GET", rng("bytes=5")), 100, 0, 100, rangeWhole},
		"nothing":                    {req("GET", rng("bytes=-")), 100, 0, 100, rangeWhole},
		"a sign":                     {req("GET", rng("bytes=+0-9")), 100, 0, 100, rangeWhole},
		"a negative":                 {req("GET", rng("bytes=--5")), 100, 0, 100, rangeWhole},
		"hex":                        {req("GET", rng("bytes=0x0-9")), 100, 0, 100, rangeWhole},
		"empty":                      {req("GET", rng("")), 100, 0, 100, rangeWhole},
		"an empty file":              {req("GET", rng("bytes=0-9")), 0, 0, 0, rangeWhole},
		"a HEAD":                     {req("HEAD", rng("bytes=0-9")), 100, 0, 100, rangeWhole},
		"a POST":                     {req("POST", rng("bytes=0-9")), 100, 0, 100, rangeWhole},
		"If-Range, this version":     {req("GET", map[string][]string{"Range": {"bytes=0-9"}, "If-Range": {etag}}), 100, 0, 10, rangePart},
		"If-Range, another version":  {req("GET", map[string][]string{"Range": {"bytes=0-9"}, "If-Range": {`"other"`}}), 100, 0, 100, rangeWhole},
		"If-Range, a weak tag":       {req("GET", map[string][]string{"Range": {"bytes=0-9"}, "If-Range": {"W/" + etag}}), 100, 0, 100, rangeWhole},
		"If-Range, a date":           {req("GET", map[string][]string{"Range": {"bytes=0-9"}, "If-Range": {"Tue, 29 Dec 2026 21:41:25 GMT"}}), 100, 0, 100, rangeWhole},
		"If-Range, twice":            {req("GET", map[string][]string{"Range": {"bytes=0-9"}, "If-Range": {etag, etag}}), 100, 0, 100, rangeWhole},
		"If-Range, empty":            {req("GET", map[string][]string{"Range": {"bytes=0-9"}, "If-Range": {""}}), 100, 0, 100, rangeWhole},
		"If-Range and no such bytes": {req("GET", map[string][]string{"Range": {"bytes=500-"}, "If-Range": {`"other"`}}), 100, 0, 100, rangeWhole},
	} {
		off, n, part := driveSendRange(c.in, etag, c.size)
		if off != c.off || n != c.n || int64(part) != c.part {
			t.Errorf("%s: off %d, n %d, part %d; want %d, %d, %d", name, off, n, part, c.off, c.n, c.part)
		}
		if off < 0 || n < 0 || off+n > c.size {
			t.Errorf("%s: bytes %d+%d are outside a file of %d", name, off, n, c.size)
		}
	}
}

// The op's own answer to a range request.
func TestDriveSendAnswersARange(t *testing.T) {
	d := newDriveDeps(t, nil)
	callDrive(t, driveCollection, d, "acme", `{"name":"docs"}`)
	out := callDrive(t, drivePut, d, "acme", `{"collection":"docs","path":"a.txt","value":"0123456789","encoding":"utf8","content_type":"text/plain"}`)
	if gjson.Get(out, "_drive.error").Exists() {
		t.Fatalf("put = %s", out)
	}
	id, sha := gjson.Get(out, "_drive.resource_id").String(), shaOf([]byte("0123456789"))
	coll, _, _ := d.store.GetCollection(context.Background(), "acme", "docs")
	meta := `{"collection":"docs","resource_id":"` + id + `"}`
	get := func(headers string) string {
		return sendFile(t, d, "acme", "http", meta, `{"_txc":{"web":{"req":{"method":"GET","headers":{`+headers+`}}}}}`)
	}
	whole := chdrive.Whole("acme", coll.ID, id, sha, 10)

	// A part: 206, where it is in the file, and the reference names only it.
	out = get(`"Range":["bytes=2-4"]`)
	part := whole
	part.Offset, part.Length = 2, 3
	h := gjson.Get(out, "_txc.web.res.headers")
	if s, ok := chdrive.SentFrom(out); !ok || s != part || gjson.Get(out, "_txc.web.res.status").Int() != 206 ||
		h.Get("content-range.0").String() != "bytes 2-4/10" || h.Get("accept-ranges.0").String() != "bytes" ||
		h.Get("etag.0").String() != `"`+sha+`"` || h.Get("content-disposition.0").String() == "" ||
		h.Get("content-security-policy.0").String() != "sandbox; default-src 'none'" || !gjson.Get(out, "_txc.halt").Bool() {
		t.Errorf("a part = %s", out)
	}
	if chdrive.SentBytes(out) != 3 {
		t.Errorf("a part of 3 bytes counts %d", chdrive.SentBytes(out))
	}
	// The same range of a version the client does not have: the whole file.
	out = get(`"Range":["bytes=2-4"],"If-Range":["\"` + strings.Repeat("0", 64) + `\""]`)
	if s, ok := chdrive.SentFrom(out); !ok || s != whole || gjson.Get(out, "_txc.web.res.status").Int() != 200 ||
		gjson.Get(out, "_txc.web.res.headers.content-range").Exists() {
		t.Errorf("If-Range, another version = %s", out)
	}
	// …and of the version it has: the part.
	out = get(`"Range":["bytes=2-4"],"If-Range":["\"` + sha + `\""]`)
	if s, ok := chdrive.SentFrom(out); !ok || s != part {
		t.Errorf("If-Range, this version = %s", out)
	}
	// A client that has the file is told so before any range is looked at.
	out = get(`"Range":["bytes=2-4"],"If-None-Match":["\"` + sha + `\""]`)
	if _, ok := chdrive.SentFrom(out); ok || gjson.Get(out, "_txc.web.res.status").Int() != 304 {
		t.Errorf("a range of a file it has = %s", out)
	}
	// Bytes the file has not: 416, the size it does have, nothing sent, nothing kept.
	out = get(`"Range":["bytes=10-"]`)
	h = gjson.Get(out, "_txc.web.res.headers")
	body, _ := base64.StdEncoding.DecodeString(gjson.Get(out, "_txc.web.res.body").String())
	if _, ok := chdrive.SentFrom(out); ok || gjson.Get(out, "_txc.web.res.status").Int() != 416 || !gjson.Get(out, "_txc.halt").Bool() ||
		h.Get("content-range.0").String() != "bytes */10" || h.Get("cache-control.0").String() != "no-store" ||
		h.Get("content-type.0").String() != "text/plain; charset=utf-8" || !strings.HasPrefix(string(body), "416 ") {
		t.Errorf("no such bytes = %s (%q)", out, body)
	}
	// A HEAD is not given a part: it sends no body to be part of.
	out = sendFile(t, d, "acme", "http", meta, `{"_txc":{"web":{"req":{"method":"HEAD","headers":{"Range":["bytes=2-4"]}}}}}`)
	if s, ok := chdrive.SentFrom(out); !ok || s != whole || gjson.Get(out, "_txc.web.res.status").Int() != 200 {
		t.Errorf("HEAD with a Range = %s", out)
	}
}
