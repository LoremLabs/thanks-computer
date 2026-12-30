package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/operation"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/webbody"
)

// refEnvelope is an op's input for a request whose body was spooled.
func refEnvelope(size int64, sha string) string {
	return fmt.Sprintf(`{"_txc":{"op":"demo/100/put","web":{"req":{"body_ref":{"size":%d,"sha256":"%s"},"body_size":%d}}}}`, size, sha, size)
}

func inlineEnvelope(body []byte) string {
	return `{"_txc":{"op":"demo/100/put","web":{"req":{"body":"` + b64(body) + `"}}}}`
}

func spoolBody(t *testing.T, body []byte) *webbody.Body {
	t.Helper()
	b, err := webbody.Spool(context.Background(), bytes.NewReader(body), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Release)
	return b
}

func TestDrivePutFromBody(t *testing.T) {
	d := newDriveDeps(t, nil)
	callDrive(t, driveCollection, d, "acme", `{"name":"docs"}`)
	file := bytes.Repeat([]byte("a file that never rode the envelope\n"), 4000) // 144 kB
	held := spoolBody(t, file)
	ref := held.Ref()

	put := func(ctx context.Context, meta, in string) string {
		t.Helper()
		ctx = operation.WithMeta(processor.WithStack(processor.WithTenant(ctx, "acme"), "web"), meta)
		pl, err := drivePut(ctx, d, []byte(in))
		if err != nil {
			t.Fatalf("Go error (must be envelope-surfaced): %v", err)
		}
		return pl.Raw
	}
	read := func(path string) []byte {
		t.Helper()
		out := callDrive(t, driveGet, d, "acme", `{"collection":"docs","path":"`+path+`","into":"_g"}`)
		data, err := base64.StdEncoding.DecodeString(gjson.Get(out, "_g.content").String())
		if err != nil || gjson.Get(out, "_g.error").Exists() {
			t.Fatalf("get %s = %s", path, out)
		}
		return data
	}
	with := webbody.With(context.Background(), held)

	// Spooled: streamed from the context's handle. The envelope's cap is
	// about bytes in the envelope, and none are.
	d.maxBytes = 16
	out := put(with, `{"collection":"docs","path":"in/a.txt","parents":true,"from_body":true,"into":"_p"}`, refEnvelope(ref.Size, ref.SHA256))
	if gjson.Get(out, "_p.error").Exists() || gjson.Get(out, "_p.size").Int() != ref.Size || gjson.Get(out, "_p.etag").String() != ref.SHA256 {
		t.Fatalf("spooled put = %s", out)
	}
	d.maxBytes = 0
	if !bytes.Equal(read("in/a.txt"), file) {
		t.Fatal("the stored file is not the body")
	}
	// The same body twice: a second op of the run reads it from the start.
	out = put(with, `{"collection":"docs","path":"in/b.txt","from_body":true,"into":"_p"}`, refEnvelope(ref.Size, ref.SHA256))
	if gjson.Get(out, "_p.error").Exists() || !bytes.Equal(read("in/b.txt"), file) {
		t.Fatalf("second put = %s", out)
	}

	// Inline: the same rule, a body that rode the envelope.
	small := []byte("small enough to ride")
	out = put(context.Background(), `{"collection":"docs","path":"in/small.txt","from_body":true,"into":"_p"}`, inlineEnvelope(small))
	if gjson.Get(out, "_p.error").Exists() || !bytes.Equal(read("in/small.txt"), small) {
		t.Fatalf("inline put = %s", out)
	}
	d.maxBytes = 4
	out = put(context.Background(), `{"collection":"docs","path":"in/capped.txt","from_body":true,"into":"_p"}`, inlineEnvelope(small))
	if gjson.Get(out, "_p.error.code").String() != "txco_drive_too_large" {
		t.Fatalf("inline over the cap = %s", out)
	}
	d.maxBytes = 0

	other := spoolBody(t, []byte("another request's body"))
	for name, c := range map[string]struct {
		ctx      context.Context
		meta, in string
		code     string
	}{
		"no body at all":            {with, `{"from_body":true}`, `{"_txc":{"op":"x"}}`, "txco_drive_invalid_arg"},
		"the rule deleted the ref":  {with, `{"from_body":true}`, `{"_txc":{"op":"x","web":{"req":{"body_size":5}}}}`, "txco_drive_invalid_arg"},
		"a callee: no handle":       {context.Background(), `{"from_body":true}`, refEnvelope(ref.Size, ref.SHA256), "txco_drive_not_found"},
		"a callee: cleared":         {webbody.With(with, nil), `{"from_body":true}`, refEnvelope(ref.Size, ref.SHA256), "txco_drive_not_found"},
		"another body's reference":  {webbody.With(context.Background(), other), `{"from_body":true}`, refEnvelope(ref.Size, ref.SHA256), "txco_drive_not_found"},
		"beside value":              {with, `{"from_body":true,"value":"aGk="}`, refEnvelope(ref.Size, ref.SHA256), "txco_drive_invalid_arg"},
		"beside from":               {with, `{"from_body":true,"from":"body.content_b64"}`, refEnvelope(ref.Size, ref.SHA256), "txco_drive_invalid_arg"},
		"beside from_sha":           {with, `{"from_body":true,"from_sha":"` + ref.SHA256 + `"}`, refEnvelope(ref.Size, ref.SHA256), "txco_drive_invalid_arg"},
		"from_body false is absent": {with, `{"from_body":false}`, refEnvelope(ref.Size, ref.SHA256), "txco_drive_invalid_arg"},
	} {
		meta := strings.Replace(c.meta, `{`, `{"collection":"docs","path":"in/no.txt","into":"_p",`, 1)
		if got := gjson.Get(put(c.ctx, meta, c.in), "_p.error.code").String(); got != c.code {
			t.Errorf("%s: code %q, want %q", name, got, c.code)
		}
	}

	// Every holder gone and nothing stored: the reference names nothing.
	gone, err := webbody.Spool(context.Background(), strings.NewReader("released"), 0)
	if err != nil {
		t.Fatal(err)
	}
	gref := gone.Ref()
	gone.Release()
	out = put(webbody.With(context.Background(), gone), `{"collection":"docs","path":"in/gone.txt","from_body":true,"into":"_p"}`, refEnvelope(gref.Size, gref.SHA256))
	if gjson.Get(out, "_p.error.code").String() != "txco_drive_not_found" {
		t.Fatalf("released body = %s", out)
	}
}

func TestBlobPutFromBody(t *testing.T) {
	d := newBlobDeps(t, 16) // the envelope's cap; a spooled body is not in it
	file := bytes.Repeat([]byte("blob bytes off the envelope\n"), 3000)
	held := spoolBody(t, file)
	ref := held.Ref()

	put := func(ctx context.Context, meta, in string) string {
		t.Helper()
		ctx = operation.WithMeta(processor.WithTenant(ctx, "acme"), meta)
		pl, err := blobPut(ctx, d, []byte(in))
		if err != nil {
			t.Fatalf("Go error (must be envelope-surfaced): %v", err)
		}
		return pl.Raw
	}
	with := webbody.With(context.Background(), held)

	out := put(with, `{"name":"uploads/a.bin","from_body":true}`, refEnvelope(ref.Size, ref.SHA256))
	wantOK(t, out)
	if gjson.Get(out, "_blob.sha256").String() != ref.SHA256 || gjson.Get(out, "_blob.size").Int() != ref.Size || gjson.Get(out, "_blob.existed").Bool() {
		t.Fatalf("spooled put = %s", out)
	}
	got, err := d.fcas.Get(context.Background(), ref.SHA256)
	if err != nil || !bytes.Equal(got, file) {
		t.Fatalf("the CAS holds %d bytes, err %v", len(got), err)
	}
	if _, owned, _ := d.ix.GetSha(context.Background(), "acme", ref.SHA256); !owned {
		t.Fatal("the tenant does not own what it put")
	}
	// Again under another name: the bytes are there already.
	out = put(with, `{"name":"uploads/b.bin","from_body":true}`, refEnvelope(ref.Size, ref.SHA256))
	wantOK(t, out)
	if !gjson.Get(out, "_blob.existed").Bool() {
		t.Fatalf("second put = %s", out)
	}

	// Inline, under the cap and over it.
	out = put(context.Background(), `{"name":"uploads/small","from_body":true}`, inlineEnvelope([]byte("tiny")))
	wantOK(t, out)
	if gjson.Get(out, "_blob.sha256").String() != shaOf([]byte("tiny")) {
		t.Fatalf("inline put = %s", out)
	}
	wantCode(t, put(context.Background(), `{"name":"uploads/big","from_body":true}`, inlineEnvelope(bytes.Repeat([]byte("x"), 17))), "txco_blob_too_large")

	wantCode(t, put(with, `{"name":"n","from_body":true}`, `{"_txc":{"op":"x"}}`), "txco_blob_invalid_arg")
	wantCode(t, put(context.Background(), `{"name":"n","from_body":true}`, refEnvelope(ref.Size, ref.SHA256)), "txco_blob_not_found")
	wantCode(t, put(with, `{"name":"n","from_body":true,"value":"aGk="}`, refEnvelope(ref.Size, ref.SHA256)), "txco_blob_invalid_arg")
	wantCode(t, put(with, `{"name":"n","from_body":true,"from_sha":"`+ref.SHA256+`"}`, refEnvelope(ref.Size, ref.SHA256)), "txco_blob_invalid_arg")
}
