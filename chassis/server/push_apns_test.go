package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/apns"
	"github.com/loremlabs/thanks-computer/chassis/auth/throttle"
	"github.com/loremlabs/thanks-computer/chassis/operation"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/secrets"
	"github.com/loremlabs/thanks-computer/chassis/trace"
)

const (
	apnsTestDevice = "00fc13adff785122b4ad28809a3420982341241421348097878e577c991de8f0"
	apnsTestMeta   = `{"secrets": {"key": {"secret": "APNS_KEY"}}, "key_id": "ABC123DEFG", "team_id": "DEF123GHIJ",
		"environment": "production", "device": "` + apnsTestDevice + `", "topic": "com.example.app",
		"payload": {"aps": {"alert": {"title": "bob", "body": "s3cret words"}}}, "into": "_push"}`
)

// apnsFake answers every send with res or err, records the requests and
// keys it saw, and can hold a send until released.
type apnsFake struct {
	mu   sync.Mutex
	res  *apns.Result
	err  *apns.Error
	reqs []apns.Request
	keys []string
	hold chan struct{}
}

func (f *apnsFake) Send(ctx context.Context, tenant string, key []byte, req apns.Request) (*apns.Result, *apns.Error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.keys = append(f.keys, tenant+":"+string(key))
	hold := f.hold
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, apns.Errorf(apns.CodeTimeout, "held")
		}
	}
	return f.res, f.err
}

func (f *apnsFake) sent() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func newAPNsTestDeps(f *apnsFake, mod func(*apnsDeps)) *apnsDeps {
	d := &apnsDeps{
		enabled:   true,
		sender:    f,
		slots:     make(chan struct{}, 4),
		tenantMax: 4,
		rate:      throttle.New(0, time.Minute),
		inflight:  map[string]int{},
	}
	if mod != nil {
		mod(d)
	}
	return d
}

// callAPNs runs the handler as dispatch would: the tenant in scope, the
// WITH as the op's meta, the bag the secret splice fills.
func callAPNs(t *testing.T, ctx context.Context, d *apnsDeps, name, tenant, meta string, bag *secrets.SecretBag) (string, *captureTracer) {
	t.Helper()
	if tenant != "" {
		ctx = processor.WithTenant(ctx, tenant)
	}
	if bag != nil {
		ctx = secrets.WithBag(ctx, bag)
	}
	tr := &captureTracer{}
	ctx = trace.WithContext(ctx, tr)
	ctx = operation.WithMeta(ctx, meta)
	pl, err := pushAPNs(ctx, d, name, []byte(`{"_txc":{"op":"chat/300/push"}}`))
	if err != nil {
		t.Fatalf("handler returned a Go error: %v", err)
	}
	return pl.Raw, tr
}

func keyBag(v string) *secrets.SecretBag {
	var b secrets.SecretBag
	b.Set("APNS_KEY", []byte(v))
	return &b
}

func TestPushAPNsAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		res  *apns.Result
		err  *apns.Error
		want map[string]any
	}{
		"accepted": {res: &apns.Result{Status: 200, APNsID: "id-1"},
			want: map[string]any{"ok": true, "status": 200, "apns_id": "id-1", "environment": "production", "gone": false, "reason": ""}},
		"gone": {res: &apns.Result{Status: 410, Reason: "Unregistered", APNsID: "id-2", GoneAtMs: 1765800000123},
			want: map[string]any{"ok": false, "status": 410, "reason": "Unregistered", "gone": true, "gone_at_ms": 1765800000123}},
		"refused": {res: &apns.Result{Status: 400, Reason: "BadDeviceToken", APNsID: "id-3"},
			want: map[string]any{"ok": false, "status": 400, "reason": "BadDeviceToken", "gone": false}},
		"no answer": {err: apns.Errorf(apns.CodeTimeout, "Apple did not answer in time"),
			want: map[string]any{"ok": false, "error.code": "txco_apns_timeout", "status": 0}},
	} {
		f := &apnsFake{res: tc.res, err: tc.err}
		out, _ := callAPNs(t, context.Background(), newAPNsTestDeps(f, nil), apnsName, "acme", apnsTestMeta, keyBag("the-key"))
		for k, v := range tc.want {
			// A zero value is a field left out; `ok` is always there.
			got, want := gjson.Get(out, "_push."+k).String(), fmt.Sprint(v)
			if k != "ok" && (v == 0 || v == false || v == "") {
				want = ""
			}
			if got != want {
				t.Errorf("%s: %s = %q, want %q (%s)", name, k, got, want, out)
			}
		}
		if f.sent() != 1 || f.keys[0] != "acme:the-key" || f.reqs[0].Device != apnsTestDevice {
			t.Errorf("%s: sent %d, keys %v", name, f.sent(), f.keys)
		}
	}
}

func TestPushAPNsRefusesBeforeSending(t *testing.T) {
	ok := &apns.Result{Status: 200}
	for name, tc := range map[string]struct {
		opName, tenant, meta string
		bag                  *secrets.SecretBag
		mod                  func(*apnsDeps)
		code, says           string
	}{
		"a longer name":       {opName: apnsName + "x", code: "txco_apns_invalid_request", says: "did you mean txco://push/apns"},
		"no tenant":           {tenant: "-", code: "txco_apns_no_tenant"},
		"turned off":          {mod: func(d *apnsDeps) { d.enabled = false }, code: "txco_apns_disabled"},
		"a bad request":       {meta: `{"secrets": {"key": {"secret": "APNS_KEY"}}, "key_id": "ABC123DEFG", "into": "_push"}`, code: "txco_apns_invalid_request", says: "`team_id` is required"},
		"no secret named":     {meta: strings.Replace(apnsTestMeta, `"secrets": {"key": {"secret": "APNS_KEY"}}, `, "", 1), code: "txco_apns_invalid_request", says: "secrets.key.secret"},
		"no bag at all":       {bag: nil, code: "txco_apns_missing_secret", says: "no secret was handed"},
		"a secret not set":    {bag: &secrets.SecretBag{}, code: "txco_apns_missing_secret", says: "txco auth tenant secrets set APNS_KEY < AuthKey_ABC123DEFG.p8"},
		"an unknown with key": {meta: strings.Replace(apnsTestMeta, `"into"`, `"url": "https://evil.example", "into"`, 1), code: "txco_apns_invalid_request", says: "`url` is not a field"},
	} {
		f := &apnsFake{res: ok}
		if tc.opName == "" {
			tc.opName = apnsName
		}
		switch tc.tenant {
		case "":
			tc.tenant = "acme"
		case "-":
			tc.tenant = ""
		}
		if tc.meta == "" {
			tc.meta = apnsTestMeta
		}
		bag := tc.bag
		if bag == nil && name != "no bag at all" {
			bag = keyBag("the-key")
		}
		out, _ := callAPNs(t, context.Background(), newAPNsTestDeps(f, tc.mod), tc.opName, tc.tenant, tc.meta, bag)
		if got := gjson.Get(out, "_push.error.code").String(); got != tc.code {
			t.Errorf("%s: code %q, want %q (%s)", name, got, tc.code, out)
		}
		if !strings.Contains(gjson.Get(out, "_push.error.message").String(), tc.says) {
			t.Errorf("%s: message %q does not say %q", name, gjson.Get(out, "_push.error.message").String(), tc.says)
		}
		if gjson.Get(out, "_push.ok").Bool() || f.sent() != 0 {
			t.Errorf("%s: sent %d pushes", name, f.sent())
		}
	}
}

func TestPushAPNsLimits(t *testing.T) {
	// The per-tenant rate.
	f := &apnsFake{res: &apns.Result{Status: 200}}
	d := newAPNsTestDeps(f, func(d *apnsDeps) { d.rate = throttle.New(2, time.Minute) })
	for i := 0; i < 2; i++ {
		if out, _ := callAPNs(t, context.Background(), d, apnsName, "acme", apnsTestMeta, keyBag("k")); !gjson.Get(out, "_push.ok").Bool() {
			t.Fatalf("push %d: %s", i, out)
		}
	}
	out, _ := callAPNs(t, context.Background(), d, apnsName, "acme", apnsTestMeta, keyBag("k"))
	if gjson.Get(out, "_push.error.code").String() != "txco_apns_rate_limited" {
		t.Fatalf("third push: %s", out)
	}
	if out, _ := callAPNs(t, context.Background(), d, apnsName, "other", apnsTestMeta, keyBag("k")); !gjson.Get(out, "_push.ok").Bool() {
		t.Fatalf("another tenant was limited too: %s", out)
	}

	// The per-tenant in-flight cap: one held push fills a cap of one.
	f = &apnsFake{res: &apns.Result{Status: 200}, hold: make(chan struct{})}
	d = newAPNsTestDeps(f, func(d *apnsDeps) { d.tenantMax = 1 })
	done := make(chan string)
	go func() {
		out, _ := callAPNs(t, context.Background(), d, apnsName, "acme", apnsTestMeta, keyBag("k"))
		done <- out
	}()
	for f.sent() == 0 {
		time.Sleep(time.Millisecond)
	}
	out, _ = callAPNs(t, context.Background(), d, apnsName, "acme", apnsTestMeta, keyBag("k"))
	if gjson.Get(out, "_push.error.code").String() != "txco_apns_busy" {
		t.Fatalf("a second push in flight: %s", out)
	}
	close(f.hold)
	if out := <-done; !gjson.Get(out, "_push.ok").Bool() {
		t.Fatalf("the held push: %s", out)
	}

	// Node slots: a push waits for one until its deadline.
	f = &apnsFake{res: &apns.Result{Status: 200}}
	d = newAPNsTestDeps(f, func(d *apnsDeps) { d.slots = make(chan struct{}, 1); d.slots <- struct{}{} })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if out, _ := callAPNs(t, ctx, d, apnsName, "acme", apnsTestMeta, keyBag("k")); gjson.Get(out, "_push.error.code").String() != "txco_apns_busy" || f.sent() != 0 {
		t.Fatalf("no free slot: %s", out)
	}
}

// The completion event says what Apple said, never what was sent or to
// whom.
func TestPushAPNsEventCarriesNoDeviceOrPayload(t *testing.T) {
	f := &apnsFake{res: &apns.Result{Status: 410, Reason: "Unregistered", APNsID: "id-9", GoneAtMs: 1}}
	_, tr := callAPNs(t, context.Background(), newAPNsTestDeps(f, nil), apnsName, "acme", apnsTestMeta, keyBag("k3y-bytes"))
	ev := tr.last()
	if ev.Event != "push.apns.completion" || ev.Fields["status"] != 410 || ev.Fields["reason"] != "Unregistered" ||
		ev.Fields["environment"] != "production" || ev.Fields["push_type"] != "alert" || ev.Fields["apns_id"] != "id-9" {
		t.Fatalf("event %s %v", ev.Event, ev.Fields)
	}
	for k, v := range ev.Fields {
		s := fmt.Sprint(v)
		for _, leak := range []string{apnsTestDevice[:16], "s3cret", "k3y", "bob"} {
			if strings.Contains(s, leak) {
				t.Fatalf("field %s = %q leaks %q", k, s, leak)
			}
		}
	}
	f.res, f.err = nil, apns.Errorf(apns.CodeUnreachable, "the connection to Apple failed")
	_, tr = callAPNs(t, context.Background(), newAPNsTestDeps(f, nil), apnsName, "acme", apnsTestMeta, keyBag("k"))
	if ev := tr.last(); ev.Fields["error_code"] != "txco_apns_unreachable" {
		t.Fatalf("error event %v", ev.Fields)
	}
}

// The op and the real sender together: the key from the bag signs a token
// a stand-in APNs receives over HTTP/2.
func TestPushAPNsWithTheSender(t *testing.T) {
	var mu sync.Mutex
	var proto, path, auth, body string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		proto, path, auth, body = r.Proto, r.URL.Path, r.Header.Get("authorization"), string(b)
		mu.Unlock()
		w.Header().Set("apns-id", "eabeae54-14a8-11e5-b60b-1697f925ec7b")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	s, err := apns.New(apns.Config{ProductionURL: srv.URL, DevelopmentURL: srv.URL, Timeout: 2 * time.Second, TLSConfig: &tls.Config{RootCAs: roots}})
	if err != nil {
		t.Fatal(err)
	}
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	p8 := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))

	d := &apnsDeps{enabled: true, sender: s, slots: make(chan struct{}, 1), tenantMax: 1, rate: throttle.New(0, time.Minute), inflight: map[string]int{}}
	out, _ := callAPNs(t, context.Background(), d, apnsName, "acme", apnsTestMeta, keyBag(p8))
	if !gjson.Get(out, "_push.ok").Bool() || gjson.Get(out, "_push.apns_id").String() != "eabeae54-14a8-11e5-b60b-1697f925ec7b" {
		t.Fatalf("answer %s", out)
	}
	mu.Lock()
	defer mu.Unlock()
	if proto != "HTTP/2.0" || path != "/3/device/"+apnsTestDevice || !strings.HasPrefix(auth, "bearer ey") || !strings.Contains(body, "s3cret words") {
		t.Fatalf("Apple saw %s %s %q %s", proto, path, auth, body)
	}
	if strings.Contains(out, "bearer") || strings.Contains(out, "PRIVATE KEY") {
		t.Fatalf("the token or key is in the answer: %s", out)
	}
}
