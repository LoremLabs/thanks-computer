package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeCloud is a cloud front door that answers the device flow: one device
// authorization, then the scripted token answers in order (the last repeats).
type fakeCloud struct {
	srv    *httptest.Server
	polls  atomic.Int32
	tokens []fakeAnswer
	device fakeAnswer
	// lastForm is the most recent token request's form.
	lastForm atomic.Value
}

type fakeAnswer struct {
	status int
	body   string
}

func newFakeCloud(t *testing.T, device fakeAnswer, tokens ...fakeAnswer) (*fakeCloud, *oidcConfig) {
	t.Helper()
	fc := &fakeCloud{device: device, tokens: tokens}
	mux := http.NewServeMux()
	mux.HandleFunc("/device_authorization", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("device authorization: method %s, want POST", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fc.device.status)
		_, _ = w.Write([]byte(fc.device.body))
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		fc.lastForm.Store(r.PostForm)
		n := int(fc.polls.Add(1)) - 1
		if n >= len(fc.tokens) {
			n = len(fc.tokens) - 1
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fc.tokens[n].status)
		_, _ = w.Write([]byte(fc.tokens[n].body))
	})
	fc.srv = httptest.NewServer(mux)
	t.Cleanup(fc.srv.Close)
	return fc, &oidcConfig{
		TokenEndpoint:               fc.srv.URL + "/token",
		DeviceAuthorizationEndpoint: fc.srv.URL + "/device_authorization",
	}
}

const (
	goodDevice = `{"device_code":"dc","user_code":"BCDF-GHJK","verification_uri":"https://cloud.example/device","verification_uri_complete":"https://cloud.example/device?user_code=BCDF-GHJK","expires_in":600,"interval":5}`
	goodTokens = `{"access_token":"at","id_token":"idt","refresh_token":"rt","token_type":"Bearer","expires_in":3600}`
)

func oauthErr(code string) fakeAnswer {
	return fakeAnswer{http.StatusBadRequest, `{"error":"` + code + `"}`}
}

// noSleep records the waits a poll asked for without taking them.
func noSleep(waits *[]time.Duration) sleepFunc {
	return func(ctx context.Context, d time.Duration) error {
		*waits = append(*waits, d)
		return ctx.Err()
	}
}

func TestStartDeviceAuth(t *testing.T) {
	_, cfg := newFakeCloud(t, fakeAnswer{http.StatusOK, goodDevice})
	da, err := startDeviceAuth(context.Background(), newHTTPClient(false), cfg)
	if err != nil {
		t.Fatalf("startDeviceAuth: %v", err)
	}
	if da.DeviceCode != "dc" || da.UserCode != "BCDF-GHJK" || da.Interval != 5 || da.ExpiresIn != 600 ||
		da.VerificationURI != "https://cloud.example/device" {
		t.Errorf("unexpected device authorization: %+v", da)
	}

	// No endpoint advertised: the device flow is off, not guessed at.
	if _, err := startDeviceAuth(context.Background(), newHTTPClient(false), &oidcConfig{}); !errors.Is(err, errNoDeviceFlow) {
		t.Errorf("no endpoint: err = %v, want errNoDeviceFlow", err)
	}

	// An OAuth error, and an answer with no code in it, are both failures.
	for _, bad := range []fakeAnswer{oauthErr("invalid_client"), {http.StatusOK, `{"verification_uri":"https://cloud.example/device"}`}} {
		_, cfg := newFakeCloud(t, bad)
		if _, err := startDeviceAuth(context.Background(), newHTTPClient(false), cfg); err == nil {
			t.Errorf("device answer %q: want an error", bad.body)
		}
	}
}

func TestPollDeviceToken(t *testing.T) {
	fc, cfg := newFakeCloud(t, fakeAnswer{},
		oauthErr("authorization_pending"),
		oauthErr("slow_down"),
		fakeAnswer{http.StatusBadGateway, `{"error":"server_error"}`}, // a hiccup mid-wait is not a verdict
		oauthErr("authorization_pending"),
		fakeAnswer{http.StatusOK, goodTokens},
	)
	var waits []time.Duration
	tr, err := pollDeviceToken(context.Background(), newHTTPClient(false), cfg,
		&deviceAuth{DeviceCode: "dc", Interval: 2}, noSleep(&waits))
	if err != nil {
		t.Fatalf("pollDeviceToken: %v", err)
	}
	if tr.AccessToken != "at" || tr.IDToken != "idt" || tr.RefreshToken != "rt" {
		t.Errorf("unexpected tokens: %+v", tr)
	}
	if got := fc.polls.Load(); got != 5 {
		t.Errorf("polls = %d, want 5", got)
	}
	// It waits before every poll, and 5s longer once told to slow down.
	want := []time.Duration{2 * time.Second, 2 * time.Second, 7 * time.Second, 7 * time.Second, 7 * time.Second}
	if len(waits) != len(want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}
	for i := range want {
		if waits[i] != want[i] {
			t.Errorf("wait %d = %v, want %v", i, waits[i], want[i])
		}
	}
	form, _ := fc.lastForm.Load().(interface{ Get(string) string })
	if form.Get("grant_type") != deviceGrantType || form.Get("device_code") != "dc" {
		t.Errorf("token request form = %v", fc.lastForm.Load())
	}
	// The CLI carries no identity-provider specifics; the cloud adds them.
	if form.Get("client_id") != "" {
		t.Errorf("token request should not carry client_id, got %q", form.Get("client_id"))
	}
}

func TestPollDeviceTokenVerdicts(t *testing.T) {
	cases := []struct {
		answer fakeAnswer
		want   string
	}{
		{oauthErr("access_denied"), "cancelled"},
		{oauthErr("expired_token"), "expired"},
		{oauthErr("invalid_grant"), "invalid_grant"},
	}
	for _, c := range cases {
		fc, cfg := newFakeCloud(t, fakeAnswer{}, oauthErr("authorization_pending"), c.answer)
		var waits []time.Duration
		_, err := pollDeviceToken(context.Background(), newHTTPClient(false), cfg, &deviceAuth{DeviceCode: "dc"}, noSleep(&waits))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one mentioning %q", c.answer.body, err, c.want)
		}
		if got := fc.polls.Load(); got != 2 {
			t.Errorf("%s: polls = %d, want 2 (a verdict ends the wait)", c.answer.body, got)
		}
		if len(waits) > 0 && waits[0] != defaultPollInterval {
			t.Errorf("no interval given: first wait = %v, want %v", waits[0], defaultPollInterval)
		}
	}
}

func TestPollDeviceTokenGivesUp(t *testing.T) {
	// A cloud that never answers properly: give up after maxPollFailures.
	fc, cfg := newFakeCloud(t, fakeAnswer{}, fakeAnswer{http.StatusBadGateway, "<html>bad gateway</html>"})
	var waits []time.Duration
	_, err := pollDeviceToken(context.Background(), newHTTPClient(false), cfg, &deviceAuth{DeviceCode: "dc"}, noSleep(&waits))
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("err = %v, want the 502", err)
	}
	if got := fc.polls.Load(); got != maxPollFailures {
		t.Errorf("polls = %d, want %d", got, maxPollFailures)
	}

	// Out of time while waiting: the context's error, and no more polls.
	fc, cfg = newFakeCloud(t, fakeAnswer{}, oauthErr("authorization_pending"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := pollDeviceToken(ctx, newHTTPClient(false), cfg, &deviceAuth{DeviceCode: "dc"}, sleepCtx); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: err = %v, want context.Canceled", err)
	}
	if got := fc.polls.Load(); got != 0 {
		t.Errorf("cancelled: polls = %d, want 0", got)
	}
}

func TestPrintDevicePrompt(t *testing.T) {
	var da deviceAuth
	if err := json.Unmarshal([]byte(goodDevice), &da); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	printDevicePrompt(&out, &da)
	// What the prompt has to carry, whatever its wording: the link that
	// already holds the code, the code on a line of its own to compare, what
	// to do with it, and how long it lasts.
	for _, want := range []string{
		"https://cloud.example/device?user_code=BCDF-GHJK",
		"\n  BCDF-GHJK\n",
		"Sign in by opening:",
		"Check that it shows this code",
		"\n2) Complete the sign in there:", // the second step, flush with the first
		"good for 10 minutes",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("prompt is missing %q:\n%s", want, out.String())
		}
	}

	// A cloud that gives only the bare address: enter the code by hand.
	da.VerificationURIComplete = ""
	out.Reset()
	printDevicePrompt(&out, &da)
	for _, want := range []string{
		"https://cloud.example/device\n",
		"\n  BCDF-GHJK\n",
		"Enter this code",
		"\n2) Complete the sign in there:",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("bare-address prompt is missing %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "user_code=") {
		t.Errorf("bare-address prompt carries the code in a link:\n%s", out.String())
	}
}

func TestNoLocalBrowser(t *testing.T) {
	clear := func() {
		for _, k := range []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY", "WSL_DISTRO_NAME"} {
			t.Setenv(k, "")
		}
		// A display, so that Linux CI (which has none) reads as a desktop.
		t.Setenv("DISPLAY", ":0")
	}
	clear()
	if noLocalBrowser() {
		t.Error("a desktop session should have a local browser")
	}
	t.Setenv("SSH_CONNECTION", "10.0.0.1 50000 10.0.0.2 22")
	if !noLocalBrowser() {
		t.Error("an SSH session should not count on a local browser")
	}
}

func TestDiscoverDeviceEndpoint(t *testing.T) {
	doc := `{"issuer":"x","authorization_endpoint":"x/auth","token_endpoint":"x/token","device_authorization_endpoint":"x/device_authorization"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(doc))
	}))
	defer srv.Close()
	cfg, ok := discover(context.Background(), newHTTPClient(false), srv.URL)
	if !ok || cfg.DeviceAuthorizationEndpoint != "x/device_authorization" {
		t.Errorf("discover: ok=%v endpoint=%q", ok, cfg.DeviceAuthorizationEndpoint)
	}
	// With no discovery document the device flow stays off: only the cloud
	// saying so turns it on.
	if got := fallbackConfig("https://www.thanks.computer").DeviceAuthorizationEndpoint; got != "" {
		t.Errorf("fallbackConfig device endpoint = %q, want empty", got)
	}
}
