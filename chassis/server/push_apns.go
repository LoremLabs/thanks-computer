package server

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/loremlabs/thanks-computer/chassis/apns"
	"github.com/loremlabs/thanks-computer/chassis/auth/throttle"
	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/egress"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/metrics"
	"github.com/loremlabs/thanks-computer/chassis/operation"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/secrets"
	"github.com/loremlabs/thanks-computer/chassis/trace"
)

// txco://push/apns sends one Apple push notification to one device
// (docs/advanced/push-apns.md).
//
//	WITH secrets.key.secret = "APNS_KEY", key_id, team_id,
//	     environment (production | development), device, topic,
//	     push_type?, payload, priority?, expires_in?, collapse_id?, id?,
//	     into? (default _apns)
//
// THE KEY is the tenant's .p8 key, named by `secrets.key.secret` and
// handed to the op by the processor's secret splice (as txco://jwt/sign's
// is), so it never enters the envelope or a trace. The op signs Apple's
// provider token with it and keeps the token, and a connection pool, per
// tenant, environment, team and key, on this node (chassis/apns): Apple
// ties a connection to one team, and wants a token reused for 20 to 60
// minutes. Every dial goes through the egress policy. Per-node slots, a
// per-tenant in-flight cap and a per-tenant rate bound it (the --apns-*
// flags). Like EXEC "https://…", any op may call it.
//
// The answer is in-band at `into`, with a nil Go error either way:
//
//	{ok: true, status: 200, apns_id, environment}
//	{ok: false, status, reason, apns_id?, environment, gone?, gone_at_ms?}   Apple's refusal
//	{ok: false, error: {code: "txco_apns_<code>", message}}                  nothing sent, or no answer
type apnsDeps struct {
	enabled bool
	sender  interface {
		Send(context.Context, string, []byte, apns.Request) (*apns.Result, *apns.Error)
	}
	mc *metrics.Metrics

	slots     chan struct{} // pushes in flight on this node
	tenantMax int
	rate      *throttle.Throttle

	mu       sync.Mutex
	inflight map[string]int
}

func newAPNsDeps(conf config.Config, guard egress.Guard, mc *metrics.Metrics) (*apnsDeps, error) {
	timeout, err := time.ParseDuration(conf.APNsTimeout)
	if err != nil {
		return nil, fmt.Errorf("apns-timeout: %w", err)
	}
	ua := "txco-push/dev"
	if v := conf.Build.Version; v != "" {
		ua = "txco-push/" + v
	}
	s, err := apns.New(apns.Config{
		ProductionURL:  conf.APNsProductionURL,
		DevelopmentURL: conf.APNsDevelopmentURL,
		Guard:          guard,
		Timeout:        timeout,
		UserAgent:      ua,
	})
	if err != nil {
		return nil, err
	}
	return &apnsDeps{
		enabled:   conf.APNs,
		sender:    s,
		mc:        mc,
		slots:     make(chan struct{}, conf.APNsConcurrency),
		tenantMax: conf.APNsTenantConcurrency,
		rate:      throttle.New(conf.APNsRatePerMin, time.Minute),
		inflight:  map[string]int{},
	}, nil
}

// apnsName is the one name the handler answers to. Builtins resolve by
// longest prefix, so without this check txco://push/apnsx would reach it.
const apnsName = "txco://push/apns"

// apnsAnswer is what lands at `into`.
type apnsAnswer struct {
	OK          bool        `json:"ok"`
	Status      int         `json:"status,omitempty"`
	Reason      string      `json:"reason,omitempty"`
	APNsID      string      `json:"apns_id,omitempty"`
	Environment string      `json:"environment,omitempty"`
	Gone        bool        `json:"gone,omitempty"`
	GoneAtMs    int64       `json:"gone_at_ms,omitempty"`
	Error       *apns.Error `json:"error,omitempty"`
}

func pushAPNs(ctx context.Context, d *apnsDeps, opName string, in []byte) (event.Payload, error) {
	meta := []byte(operation.MetaFromContext(ctx))
	into := intoPath(meta, apns.DefaultInto)
	start := time.Now()
	tenant := processor.TenantScope(ctx)
	var req apns.Request
	fail := func(e *apns.Error) (event.Payload, error) {
		e.Code = "txco_apns_" + e.Code
		emitAPNsEvent(ctx, d, tenant, req, start, nil, e.Code)
		return apnsPayload(into, apnsAnswer{Environment: req.Environment, Error: e})
	}
	failf := func(code, format string, args ...any) (event.Payload, error) {
		return fail(apns.Errorf(code, format, args...))
	}

	if opName != apnsName {
		return failf(apns.CodeInvalidRequest, "there is no operation %q; did you mean %s?", opName, apnsName)
	}
	if tenant == "" {
		return failf(apns.CodeNoTenant, "no tenant in request scope")
	}
	if !d.enabled {
		return failf(apns.CodeDisabled, "Apple push is turned off on this chassis")
	}
	var perr *apns.Error
	if req, perr = apns.Parse(meta); perr != nil {
		return fail(perr)
	}
	name := gjson.GetBytes(meta, "secrets.key.secret").String()
	if name == "" {
		return failf(apns.CodeInvalidRequest, "`secrets.key.secret` is required: the name of the tenant secret holding the .p8 key")
	}
	bag := secrets.BagFromContext(ctx)
	if bag == nil {
		return failf(apns.CodeMissingSecret, "no secret was handed to the op (is the secret store configured?)")
	}
	key, ok := bag.Get(name)
	if !ok || len(key) == 0 {
		return failf(apns.CodeMissingSecret, "the secret %s is not set for this tenant; `txco auth tenant secrets set %s < AuthKey_%s.p8`", name, name, req.KeyID)
	}

	if ok, _ := d.rate.Allow(tenant); !ok {
		return failf(apns.CodeRateLimited, "this tenant has sent too many pushes on this node in the last minute")
	}
	if !d.enter(tenant) {
		return failf(apns.CodeBusy, "this tenant already has %d pushes in flight on this node", d.tenantMax)
	}
	defer d.leave(tenant)
	select {
	case d.slots <- struct{}{}:
	case <-ctx.Done():
		return failf(apns.CodeBusy, "every push slot on this node stayed busy until the op's deadline")
	}
	_ = processor.AddFuel(ctx, processor.FuelCostAPNs, gjson.GetBytes(in, "_txc.op").String())
	res, serr := d.sender.Send(ctx, tenant, key, req)
	<-d.slots
	if serr != nil {
		return fail(serr)
	}
	emitAPNsEvent(ctx, d, tenant, req, start, res, "")
	return apnsPayload(into, apnsAnswer{
		OK:          res.Status == 200,
		Status:      res.Status,
		Reason:      res.Reason,
		APNsID:      res.APNsID,
		Environment: req.Environment,
		Gone:        res.Status == 410,
		GoneAtMs:    res.GoneAtMs,
	})
}

func (d *apnsDeps) enter(tenant string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inflight[tenant] >= d.tenantMax {
		return false
	}
	d.inflight[tenant]++
	return true
}

func (d *apnsDeps) leave(tenant string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inflight[tenant] <= 1 {
		delete(d.inflight, tenant)
		return
	}
	d.inflight[tenant]--
}

func apnsPayload(into string, a apnsAnswer) (event.Payload, error) {
	b, _ := json.Marshal(a)
	raw, _ := sjson.SetRaw(`{}`, into, string(b))
	return event.Payload{Raw: raw, Type: event.JSON}, nil
}

// emitAPNsEvent records one call on the trace timeline and the
// apns.requests counter. Timeline events are not redacted, so the event
// carries Apple's answer and sizes, never the device token, the payload,
// the token or the key.
func emitAPNsEvent(ctx context.Context, d *apnsDeps, tenant string, req apns.Request, start time.Time, res *apns.Result, errCode string) {
	outcome := "ok"
	switch {
	case errCode != "":
		outcome = errCode[len("txco_apns_"):]
	case res != nil && res.Status != 200:
		outcome = res.Reason
		if outcome == "" {
			outcome = fmt.Sprintf("status_%d", res.Status)
		}
	}
	d.mc.RecordAPNs(ctx, tenant, req.Environment, outcome)
	tr := trace.FromContext(ctx)
	if tr == nil {
		return
	}
	fields := map[string]any{"duration_ms": time.Since(start).Milliseconds()}
	if req.Environment != "" {
		fields["environment"] = req.Environment
		fields["push_type"] = req.PushType
		fields["payload_bytes"] = len(req.Payload)
	}
	if errCode != "" {
		fields["error_code"] = errCode
	}
	if res != nil {
		fields["status"] = res.Status
		if res.Reason != "" {
			fields["reason"] = res.Reason
		}
		if res.APNsID != "" {
			fields["apns_id"] = res.APNsID
		}
	}
	tr.Event(trace.TimelineEvent{Ts: time.Now(), Event: "push.apns.completion", Fields: fields})
}
