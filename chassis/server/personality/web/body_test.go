package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/connection"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/webbody"
)

// seenRequest is what a run would have been handed for one request.
type seenRequest struct {
	envelope string
	spooled  []byte // the body read through the context, when there is one
	held     *webbody.Body
}

// bodyHead starts a web head whose "run" records each request and answers 204.
func bodyHead(t *testing.T, inlineMax, maxBody int) (addr string, seen <-chan seenRequest) {
	t.Helper()
	bus := make(chan *event.Envelope, 1)
	pu := &processor.Unit{
		Conf: config.Config{Personalities: "web", WebAddr: "127.0.0.1:0", OpTimeoutMax: "5s",
			WebWriteTimeout: 15, WebReadTimeout: 15, WebIdleTimeout: 60,
			WebMaxBodyBytes: maxBody, WebBodyInlineMax: inlineMax},
		Logger: zap.NewNop(), Bus: bus,
	}
	ctx, cancel := context.WithCancel(context.Background())
	web := NewController(ctx, pu, nil)
	out := make(chan seenRequest, 1)
	go func() {
		for env := range bus {
			s := seenRequest{envelope: env.Payload.Raw, held: webbody.From(env.Ctx)}
			if s.held != nil {
				if rc, err := s.held.Open(env.Ctx); err == nil {
					s.spooled, _ = io.ReadAll(rc)
					rc.Close()
				}
			}
			out <- s
			env.ResCh <- event.Payload{Type: event.JSON, Raw: `{"_txc":{"web":{"res":{"status":204}}}}`}
		}
	}()
	web.Start()
	select {
	case addr = <-web.bound:
	case <-time.After(5 * time.Second):
		t.Fatal("web head did not bind")
	}
	t.Cleanup(func() { web.Stop(); cancel() })
	return addr, out
}

func spools(t *testing.T) int {
	t.Helper()
	es, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range es {
		if strings.HasPrefix(e.Name(), "txco-webbody-") {
			n++
		}
	}
	return n
}

func post(t *testing.T, addr string, body io.Reader, header ...string) int {
	t.Helper()
	req, _ := http.NewRequest("POST", "http://"+addr+"/upload", body)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// chunked hides the length, so the request goes out with no Content-Length.
type chunked struct{ io.Reader }

func TestRequestBodyInlineOrSpooled(t *testing.T) {
	const inlineMax = 64
	small := bytes.Repeat([]byte("s"), inlineMax)   // exactly the threshold
	large := bytes.Repeat([]byte("L"), inlineMax+1) // one byte over
	big := bytes.Repeat([]byte("upload "), 40000)   // 280 kB
	sha := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	before := spools(t)

	wantInline := func(name string, s seenRequest, body []byte) {
		t.Helper()
		e := gjson.Get(s.envelope, "_txc.web.req")
		if e.Get("body").String() != base64.StdEncoding.EncodeToString(body) || e.Get("body_ref").Exists() ||
			e.Get("body_size").Int() != int64(len(body)) || s.held != nil {
			t.Errorf("%s: not inline: %s", name, e.Raw)
		}
	}
	wantSpooled := func(name string, s seenRequest, body []byte) {
		t.Helper()
		e := gjson.Get(s.envelope, "_txc.web.req")
		if e.Get("body").Exists() || e.Get("body_ref.size").Int() != int64(len(body)) ||
			e.Get("body_ref.sha256").String() != sha(body) || e.Get("body_size").Int() != int64(len(body)) {
			t.Errorf("%s: envelope = %s", name, e.Raw)
		}
		if !bytes.Equal(s.spooled, body) {
			t.Errorf("%s: the run read %d bytes, sent %d", name, len(s.spooled), len(body))
		}
		if strings.Contains(s.envelope, base64.StdEncoding.EncodeToString(body[:48])) {
			t.Errorf("%s: the bytes are in the envelope", name)
		}
		// The handler has answered and nothing else held the file. (The
		// client can read the answer a moment before the handler returns.)
		var err error
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			var rc io.ReadCloser
			if rc, err = s.held.Open(context.Background()); err != nil {
				break
			}
			rc.Close()
		}
		if !errors.Is(err, webbody.ErrGone) {
			t.Errorf("%s: the spool outlived its request: %v", name, err)
		}
	}

	// Off: every body inline, as it always was, plus its size.
	addr, seen := bodyHead(t, 0, 1<<20)
	if st := post(t, addr, bytes.NewReader(big)); st != 204 {
		t.Fatalf("flag off: status %d", st)
	}
	wantInline("flag off", <-seen, big)
	if st := post(t, addr, nil); st != 204 {
		t.Fatalf("no body: status %d", st)
	}
	if e := gjson.Get((<-seen).envelope, "_txc.web.req"); e.Get("body").Exists() || e.Get("body_size").Exists() || e.Get("body_ref").Exists() {
		t.Errorf("no body: %s", e.Raw)
	}

	// On.
	addr, seen = bodyHead(t, inlineMax, 1<<20)
	post(t, addr, bytes.NewReader(small))
	wantInline("at the threshold", <-seen, small)
	post(t, addr, chunked{bytes.NewReader(small)})
	wantInline("at the threshold, no length", <-seen, small)
	post(t, addr, bytes.NewReader(large))
	wantSpooled("one byte over", <-seen, large)
	post(t, addr, chunked{bytes.NewReader(large)})
	wantSpooled("one byte over, no length", <-seen, large)
	post(t, addr, bytes.NewReader(big))
	wantSpooled("large", <-seen, big)
	post(t, addr, chunked{bytes.NewReader(big)})
	wantSpooled("large, no length", <-seen, big)

	// A pasted key keeps its own way in: the context, and nothing about it
	// in the envelope.
	post(t, addr, bytes.NewReader(large), connection.PastedKeyHeader, "1")
	if s := <-seen; s.held != nil || gjson.Get(s.envelope, "_txc.web.req.body").Exists() ||
		gjson.Get(s.envelope, "_txc.web.req.body_ref").Exists() || gjson.Get(s.envelope, "_txc.web.req.body_size").Exists() {
		t.Errorf("pasted key: %s", s.envelope)
	}

	// Over --web-max-body-bytes: 413 either way, no run, nothing kept.
	addr, seen = bodyHead(t, inlineMax, 1000)
	for name, body := range map[string]io.Reader{
		"declared": bytes.NewReader(big),
		"chunked":  chunked{bytes.NewReader(big)},
	} {
		if st := post(t, addr, body); st != http.StatusRequestEntityTooLarge {
			t.Errorf("over the cap, %s: status %d", name, st)
		}
		select {
		case s := <-seen:
			t.Errorf("over the cap, %s: a run started: %s", name, s.envelope)
		default:
		}
	}
	exact := bytes.Repeat([]byte("x"), 1000)
	post(t, addr, bytes.NewReader(exact))
	wantSpooled("exactly the cap", <-seen, exact)

	if after := spools(t); after != before {
		t.Errorf("%d spool files left behind", after-before)
	}
}
