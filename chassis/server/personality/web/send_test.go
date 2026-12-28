package web

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/blob"
	"github.com/loremlabs/thanks-computer/chassis/config"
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
