package web

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/tidwall/gjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/hxid"
	"github.com/loremlabs/thanks-computer/chassis/processor"
)

// The run's rid is always the chassis's own, whatever X-Request-ID the client
// sent: a client can send any id (a crawler's UUID, another run's rid,
// "../../x"), and the rid names the run's trace and registry entry. The
// client's id rides on the run as a label when it has a rid's shape, so an
// abort by it still reaches the run, and stays in the request's headers.
func TestRidIsMintedNotTakenFromTheClient(t *testing.T) {
	bus := make(chan *event.Envelope, 1)
	pu := &processor.Unit{
		Conf: config.Config{
			Personalities: "web", WebAddr: "127.0.0.1:0", OpTimeoutMax: "5s",
			WebWriteTimeout: 15, WebReadTimeout: 15, WebIdleTimeout: 60, WebMaxBodyBytes: 1 << 20,
		},
		Logger: zap.NewNop(),
		Bus:    bus,
	}
	ctx, cancel := context.WithCancel(context.Background())
	web := NewController(ctx, pu, nil)
	type seenRun struct {
		raw, ctxRid, client string
	}
	seen := make(chan seenRun, 1)
	go func() {
		for env := range bus {
			rid, _ := env.Ctx.Value(config.CtxKeyRid).(string)
			seen <- seenRun{env.Payload.Raw, rid, processor.ClientRequestID(env.Ctx)}
			env.ResCh <- event.Payload{Raw: `{}`, Type: event.JSON}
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

	for sent, wantClient := range map[string]string{
		"23724486-93ad-490b-80b7-9d689c337006": "23724486-93ad-490b-80b7-9d689c337006",
		"../../escaped":                        "",
		"":                                     "",
	} {
		req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/", nil)
		if sent != "" {
			req.Header.Set("X-Request-ID", sent)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		var run seenRun
		select {
		case run = <-seen:
		case <-time.After(5 * time.Second):
			t.Fatal("the request never reached the bus")
		}
		rid := resp.Header.Get("X-Request-ID")
		if _, ok := hxid.Time(rid); !ok || rid == sent {
			t.Errorf("sent %q: X-Request-ID = %q, want a rid the chassis made", sent, rid)
		}
		if got := gjson.Get(run.raw, "_txc.rid").String(); got != rid || run.ctxRid != rid {
			t.Errorf("sent %q: _txc.rid = %q, context rid = %q, want the answer's %q", sent, got, run.ctxRid, rid)
		}
		if run.client != wantClient {
			t.Errorf("sent %q: client request id = %q, want %q", sent, run.client, wantClient)
		}
		if sent != "" {
			if got := gjson.Get(run.raw, "_txc.web.req.headers.X-Request-Id.0").String(); got != sent {
				t.Errorf("sent %q: the header is no longer on the request: %q", sent, got)
			}
		}
	}
}
