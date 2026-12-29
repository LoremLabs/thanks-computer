package web

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/blob"
	"github.com/loremlabs/thanks-computer/chassis/config"
	chdrive "github.com/loremlabs/thanks-computer/chassis/drive"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/processor"
)

type seekable struct{ *bytes.Reader }

func (seekable) Close() error { return nil }

func TestSentBlobIsTheBody(t *testing.T) {
	const content = "0123456789"
	ref := `"send":"` + blob.Sent{SHA256: strings.Repeat("ab", 32), Size: int64(len(content)), Public: true}.String() + `"`
	head := `"res":{"status":200,"headers":{"content-type":["image/jpeg"],"etag":["\"e\""],"cache-control":["public, max-age=60"]}}`
	ok := event.Payload{Type: event.JSON, Raw: `{"_txc":{"web":{` + head + `,` + ref + `}}}`}

	seek := func() io.ReadCloser { return seekable{bytes.NewReader([]byte(content))} }
	stream := func() io.ReadCloser { return io.NopCloser(io.MultiReader(strings.NewReader(content))) }

	bus := make(chan *event.Envelope, 1)
	pu := &processor.Unit{
		Conf: config.Config{Personalities: "web", WebAddr: "127.0.0.1:0", OpTimeoutMax: "5s",
			WebWriteTimeout: 15, WebReadTimeout: 15, WebIdleTimeout: 60, WebMaxBodyBytes: 1 << 20},
		Logger: zap.NewNop(), Bus: bus,
	}
	ctx, cancel := context.WithCancel(context.Background())
	web := NewController(ctx, pu, nil)
	var answer event.Payload
	var body func() io.ReadCloser
	opened := 0
	web.SetBlobOpener(func(context.Context, blob.Sent) (io.ReadCloser, int64, error) {
		opened++
		if body == nil {
			return nil, 0, errors.New("store down at 10.0.0.1")
		}
		return body(), int64(len(content)), nil
	})
	go func() {
		for env := range bus {
			env.ResCh <- answer
		}
	}()
	web.Start()
	var addr string
	select {
	case addr = <-web.bound:
	case <-time.After(5 * time.Second):
		t.Fatal("web head did not bind")
	}
	t.Cleanup(func() { web.Stop(); cancel() })

	for _, c := range []struct {
		name, method, rng string
		answer            event.Payload
		body              func() io.ReadCloser
		status            int
		want, length      string
		opens             int
	}{
		{"seekable", "GET", "", ok, seek, 200, content, "10", 1},
		{"streamed", "GET", "", ok, stream, 200, content, "10", 1},
		{"a range", "GET", "bytes=2-4", ok, seek, 206, "234", "3", 1},
		{"a range of a stream is all of it", "GET", "bytes=2-4", ok, stream, 200, content, "10", 1},
		{"HEAD", "HEAD", "", ok, seek, 200, "", "10", 0},
		{"the stack's own status", "GET", "", event.Payload{Type: event.JSON, Raw: strings.Replace(ok.Raw, ":200", ":404", 1)}, seek, 404, content, "10", 1},
		{"store down", "GET", "", ok, nil, 503, "503 the file could not be read in time; try again\n", "", 1},
		{"a failed run", "GET", "", event.Payload{Type: event.ErrorStr, Raw: `{"error":{"code":"x"},"_txc":{"web":{` + ref + `}}}`}, seek, 500, `{"error":{"code":"x"}}`, "", 0},
		{"a denied tenant", "GET", "", event.Payload{Type: event.JSON, Raw: `{"_txc":{"admission":{"denied":true,"status":402},"web":{` + ref + `}}}`}, seek, 402, "402 Payment Required\n", "", 0},
	} {
		answer, body, opened = c.answer, c.body, 0
		req, _ := http.NewRequest(c.method, "http://"+addr+"/pic.jpg", nil)
		if c.rng != "" {
			req.Header.Set("Range", c.rng)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != c.status || string(got) != c.want || opened != c.opens {
			t.Errorf("%s: %d %q, opened %d", c.name, resp.StatusCode, got, opened)
		}
		if c.length != "" && resp.Header.Get("Content-Length") != c.length {
			t.Errorf("%s: Content-Length %q", c.name, resp.Header.Get("Content-Length"))
		}
		switch cc := resp.Header.Get("Cache-Control"); {
		case c.status == 503 && (cc != "no-store" || resp.Header.Get("Etag") != "" || resp.Header.Get("Content-Type") == "image/jpeg"):
			t.Errorf("%s: headers %v", c.name, resp.Header)
		case c.status < 300 && (cc != "public, max-age=60" || resp.Header.Get("Content-Type") != "image/jpeg" || resp.Header.Get("Etag") != `"e"`):
			t.Errorf("%s: headers %v", c.name, resp.Header)
		}
	}
}

// A drive file sent as the answer (txco://drive/send) is the body, the bytes
// its reference names and no others, and inert whatever the run's headers say.
func TestSentFileIsInert(t *testing.T) {
	const content = "<script>alert(1)</script>"
	whole := chdrive.Whole("acme", "dc_1", "dr_1", strings.Repeat("ab", 32), int64(len(content)))
	part := whole
	part.Offset, part.Length = 1, 6
	answerWith := func(ref chdrive.Sent, status int, headers string) event.Payload {
		return event.Payload{Type: event.JSON, Raw: `{"_txc":{"web":{"res":{"status":` + strconv.Itoa(status) +
			`,"headers":{"content-type":["text/html"],"etag":["\"e\""]` + headers + `}},"send":"` + ref.String() + `"}}}`}
	}
	const inert = `,"content-disposition":["attachment; filename=\"page.html\""],"x-content-type-options":["nosniff"],"content-security-policy":["sandbox; default-src 'none'"]`
	asOp := answerWith(whole, 200, inert)

	bus := make(chan *event.Envelope, 1)
	pu := &processor.Unit{
		Conf: config.Config{Personalities: "web", WebAddr: "127.0.0.1:0", OpTimeoutMax: "5s",
			WebWriteTimeout: 15, WebReadTimeout: 15, WebIdleTimeout: 60, WebMaxBodyBytes: 1 << 20},
		Logger: zap.NewNop(), Bus: bus,
	}
	ctx, cancel := context.WithCancel(context.Background())
	web := NewController(ctx, pu, nil)
	var answer event.Payload
	var got chdrive.Sent
	down, opened := false, 0
	// As the real opener does: the bytes the reference names, and no seeker.
	opener := func(_ context.Context, s chdrive.Sent) (io.ReadCloser, int64, error) {
		opened++
		got = s
		if down {
			return nil, 0, errors.New("the file changed after the run answered")
		}
		return io.NopCloser(strings.NewReader(content[s.Offset : s.Offset+s.Length])), s.Length, nil
	}
	go func() {
		for env := range bus {
			env.ResCh <- answer
		}
	}()
	web.Start()
	var addr string
	select {
	case addr = <-web.bound:
	case <-time.After(5 * time.Second):
		t.Fatal("web head did not bind")
	}
	t.Cleanup(func() { web.Stop(); cancel() })

	const attachment = `attachment; filename="page.html"`
	for _, c := range []struct {
		name, method, rng string
		answer            event.Payload
		ref               chdrive.Sent
		wired, down       bool
		status            int
		want, length      string
		disposition       string
		opens             int
	}{
		{"the file", "GET", "", asOp, whole, true, false, 200, content, "25", attachment, 1},
		{"the part the op decided", "GET", "bytes=1-6", answerWith(part, 206, inert+`,"content-range":["bytes 1-6/25"]`), part, true, false, 206, "script", "6", attachment, 1},
		// The op prices the bytes; the head never serves a range on the request's say.
		{"a range the op did not grant", "GET", "bytes=1-6", asOp, whole, true, false, 200, content, "25", attachment, 1},
		{"a part without the request asking", "GET", "", answerWith(part, 206, inert), part, true, false, 206, "script", "6", attachment, 1},
		{"a part under the stack's own status", "GET", "bytes=0-", answerWith(part, 200, inert), part, true, false, 200, "script", "6", attachment, 1},
		{"HEAD", "HEAD", "", asOp, whole, true, false, 200, "", "25", attachment, 0},
		{"no headers of its own", "GET", "", answerWith(whole, 200, ``), whole, true, false, 200, content, "25", "attachment", 1},
		{"a rule beside the op says inline", "GET", "", answerWith(whole, 200, `,"content-disposition":["inline"],"x-content-type-options":["sniff"],"content-security-policy":["default-src *"]`),
			whole, true, false, 200, content, "25", "attachment", 1},
		{"…or adds a second value", "GET", "", answerWith(whole, 200, `,"content-disposition":["attachment; filename=\"page.html\"","inline"],"content-security-policy":["sandbox; default-src 'none'","script-src *"]`),
			whole, true, false, 200, content, "25", "attachment", 1},
		{"the file changed", "GET", "", asOp, whole, true, true, 503, "503 the file could not be read in time; try again\n", "", "", 1},
		{"no drive on this node", "GET", "", asOp, whole, false, false, 503, "503 the file could not be read in time; try again\n", "", "", 0},
		{"a failed run", "GET", "", event.Payload{Type: event.ErrorStr, Raw: `{"error":{"code":"x"},"_txc":{"web":{"send":"` + whole.String() + `"}}}`},
			whole, true, false, 500, `{"error":{"code":"x"}}`, "", "", 0},
	} {
		answer, down, opened, got = c.answer, c.down, 0, chdrive.Sent{}
		web.SetDriveOpener(nil)
		if c.wired {
			web.SetDriveOpener(opener)
		}
		req, _ := http.NewRequest(c.method, "http://"+addr+"/api/file", nil)
		if c.rng != "" {
			req.Header.Set("Range", c.rng)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != c.status || string(body) != c.want || opened != c.opens {
			t.Errorf("%s: %d %q, opened %d", c.name, resp.StatusCode, body, opened)
		}
		if c.length != "" && resp.Header.Get("Content-Length") != c.length {
			t.Errorf("%s: Content-Length %q, want %s", c.name, resp.Header.Get("Content-Length"), c.length)
		}
		if c.opens > 0 && got != c.ref {
			t.Errorf("%s: opened %+v", c.name, got)
		}
		if cd := resp.Header.Values("Content-Disposition"); strings.Join(cd, "|") != c.disposition {
			t.Errorf("%s: Content-Disposition %q", c.name, cd)
		}
		switch {
		case c.status < 300:
			if resp.Header.Get("X-Content-Type-Options") != "nosniff" || strings.Join(resp.Header.Values("Content-Security-Policy"), "|") != SentFileCSP ||
				resp.Header.Get("Content-Type") != "text/html" || resp.Header.Get("Etag") != `"e"` {
				t.Errorf("%s: headers %v", c.name, resp.Header)
			}
		case c.status == 503:
			if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Etag") != "" || resp.Header.Get("Content-Type") == "text/html" {
				t.Errorf("%s: headers %v", c.name, resp.Header)
			}
		}
	}
}

func TestBodyBudget(t *testing.T) {
	for size, want := range map[int64]time.Duration{
		-1: time.Minute - time.Second, 0: time.Minute, 25 << 20: time.Minute + 25*time.Second, 1 << 40: 2 * time.Hour,
	} {
		if got := BodyBudget(size); got != want {
			t.Errorf("BodyBudget(%d) = %v, want %v", size, got, want)
		}
	}
}
