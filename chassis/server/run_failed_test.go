package server

import (
	"context"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/processor"
)

// A run that fails without answering (here: its rules cannot be read at
// all) still answers its inlet: an error with a code, a 500 for a response
// writer, the request's id, and the tenant it was pinned to, so its trace is
// filed where its owner looks. Until 2026-12-13 nothing was sent: the client
// waited out its own timeout and the trace went under no tenant.
func TestRunThatFailsWithoutAnsweringStillAnswers(t *testing.T) {
	pu := newHXUnit(t, &stubFetcher{})
	if _, err := pu.Dbc.Db.Exec(`INSERT INTO tenants (tenant_id, slug, name, created_at) VALUES ('tnt_acme', 'acme', 'acme', '')`); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	// The rules database goes away under the run: every lookup fails.
	pu.Dbc.Db.Close()

	obs := processor.NewTenantObserver()
	ctx := processor.WithTenantObserver(context.Background(), obs)
	env := &event.Envelope{ResCh: make(chan event.Payload, 1), Rid: "rid-failed-1", Src: "http"}

	final, _, err := runPipeline(ctx, pu, env, `{"_txc":{"tenant":"acme"}}`, "site/0", true)
	if err == nil {
		t.Fatal("the run did not fail: this test needs a run that returns an error without answering")
	}
	select {
	case p := <-env.ResCh:
		if p.Type != event.ErrorStr {
			t.Errorf("answer type = %v, want ErrorStr", p.Type)
		}
		if got := gjson.Get(p.Raw, "error.code").String(); got != "txco_run_failed" {
			t.Errorf("error.code = %q; answer = %s", got, p.Raw)
		}
		if got := gjson.Get(p.Raw, "_txc.web.res.status").Int(); got != 500 {
			t.Errorf("web status = %d, want 500", got)
		}
		if got := gjson.Get(p.Raw, "error.rid").String(); got != "rid-failed-1" {
			t.Errorf("error.rid = %q", got)
		}
		if got := gjson.Get(p.Raw, "_txc.tenant").String(); got != "acme" {
			t.Errorf("the answer names tenant %q, want the run's own: its trace is filed by it", got)
		}
		if gjson.Get(p.Raw, "error.message").String() == err.Error() {
			t.Error("the answer carries the chassis's own error words to the client")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the inlet was sent nothing: a client would wait out its own timeout")
	}
	if processor.TenantFromEnvelope(string(final)) != "acme" {
		t.Errorf("the final payload the trace is filed by names %q, want acme", processor.TenantFromEnvelope(string(final)))
	}
}

// A run that answered and then failed is not answered twice.
func TestRunThatAnsweredIsNotAnsweredAgain(t *testing.T) {
	pu := newHXUnit(t, &stubFetcher{})
	if _, err := pu.Dbc.Db.Exec(`INSERT INTO tenants (tenant_id, slug, name, created_at) VALUES ('tnt_acme', 'acme', 'acme', '');
		INSERT INTO ops (tenant_id, stack, scope, name, txcl, mock_req, mock_res) VALUES ('tnt_acme', 'site', 0, 'a', 'EMIT .ok = true', '', '')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	env := &event.Envelope{ResCh: make(chan event.Payload, 4), Rid: "rid-ok-1", Src: "http"}
	if _, _, err := runPipeline(context.Background(), pu, env, `{"_txc":{"tenant":"acme"}}`, "site/0", true); err != nil {
		t.Fatalf("run: %v", err)
	}
	if n := len(env.ResCh); n != 1 {
		t.Fatalf("answers sent = %d, want 1", n)
	}
	if p := <-env.ResCh; gjson.Get(p.Raw, "error.code").Exists() {
		t.Fatalf("a run that succeeded was answered with an error: %s", p.Raw)
	}
}
