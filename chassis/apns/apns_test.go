package apns

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/egress"
	_ "github.com/loremlabs/thanks-computer/chassis/egress/private"
)

const (
	testKID    = "ABC123DEFG"
	testTeam   = "DEF123GHIJ"
	testDevice = "00fc13adff785122b4ad28809a3420982341241421348097878e577c991de8f0"
)

func newKey(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return k, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func meta(t *testing.T, over map[string]any) []byte {
	t.Helper()
	m := map[string]any{
		"key_id": testKID, "team_id": testTeam, "environment": "development",
		"device": testDevice, "topic": "com.example.app",
		"payload": map[string]any{"aps": map[string]any{"alert": "hi"}},
		"secrets": map[string]any{"key": map[string]any{"secret": "APNS_KEY"}},
		"into":    "_apns",
	}
	for k, v := range over {
		if v == nil {
			delete(m, k)
			continue
		}
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

func TestParse(t *testing.T) {
	req, err := Parse(meta(t, map[string]any{
		"device": strings.ToUpper(testDevice), "priority": 5, "expires_in": "900",
		"collapse_id": "conv-1", "id": "123E4567-E89B-12D3-A456-4266554400A0", "push_type": "Background",
		"payload": map[string]any{"aps": map[string]any{"content-available": 1}, "route": "x"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if req.Device != testDevice || req.Priority != 5 || !req.HasExpiry || req.ExpiresIn != 900 ||
		req.CollapseID != "conv-1" || req.ID != "123e4567-e89b-12d3-a456-4266554400a0" || req.PushType != "background" {
		t.Fatalf("parsed %+v", req)
	}
	if string(req.Payload) != `{"aps":{"content-available":1},"route":"x"}` {
		t.Fatalf("payload %s", req.Payload)
	}
	if d, _ := Parse(meta(t, nil)); d.PushType != "alert" || d.HasExpiry || d.Priority != 0 {
		t.Fatalf("defaults %+v", d)
	}
	if d, err := Parse(meta(t, map[string]any{"expires_in": 0})); err != nil || !d.HasExpiry || d.ExpiresIn != 0 {
		t.Fatalf("expires_in 0: %+v %v", d, err)
	}

	big := map[string]any{"aps": map[string]any{"alert": strings.Repeat("x", 4100)}}
	for name, tc := range map[string]struct {
		over map[string]any
		want string
	}{
		"an unknown key":          {map[string]any{"devise": "ab"}, "`devise` is not a field"},
		"no key_id":               {map[string]any{"key_id": nil}, "`key_id` is required"},
		"a short key_id":          {map[string]any{"key_id": "ABC"}, "`key_id` must be"},
		"a lowercase team_id":     {map[string]any{"team_id": "def123ghij"}, "`team_id` must be"},
		"no environment":          {map[string]any{"environment": nil}, "`environment` is required"},
		"a made-up environment":   {map[string]any{"environment": "sandbox"}, "`environment` must be"},
		"a device that isn't hex": {map[string]any{"device": "zz"}, "`device` must be"},
		"an odd-length device":    {map[string]any{"device": "abc"}, "`device` must be"},
		"a very long device":      {map[string]any{"device": strings.Repeat("ab", 201)}, "`device` must be"},
		"a device as a number":    {map[string]any{"device": 12}, "`device` must be a string"},
		"a topic with a slash":    {map[string]any{"topic": "com/example"}, "`topic` must be"},
		"a made-up push type":     {map[string]any{"push_type": "loud"}, "`push_type` must be"},
		"no payload":              {map[string]any{"payload": nil}, "`payload` is required"},
		"a payload string":        {map[string]any{"payload": `{"aps":{}}`}, "`payload` must be a JSON object"},
		"a payload too large":     {map[string]any{"payload": big}, "Apple takes at most 4096"},
		"priority 7":              {map[string]any{"priority": 7}, "`priority` must be"},
		"a negative expiry":       {map[string]any{"expires_in": -1}, "`expires_in` must be"},
		"an expiry past 30 days":  {map[string]any{"expires_in": MaxExpiresIn + 1}, "`expires_in` must be"},
		"a long collapse_id":      {map[string]any{"collapse_id": strings.Repeat("c", 65)}, "`collapse_id` must be"},
		"an id that isn't a UUID": {map[string]any{"id": "not-a-uuid"}, "`id` must be"},
	} {
		_, err := Parse(meta(t, tc.over))
		if err == nil || err.Code != CodeInvalidRequest || !strings.Contains(err.Message, tc.want) {
			t.Errorf("%s: %v, want invalid_request saying %q", name, err, tc.want)
		}
	}
	// voip may be larger.
	voip := map[string]any{"aps": map[string]any{}, "x": strings.Repeat("v", 4500)}
	if _, err := Parse(meta(t, map[string]any{"push_type": "voip", "topic": "com.example.app.voip", "payload": voip})); err != nil {
		t.Errorf("a 4.5 KB voip payload: %v", err)
	}
}

func TestParseKey(t *testing.T) {
	k, pemBytes := newKey(t)
	got, err := ParseKey(pemBytes)
	if err != nil || !got.Equal(k) {
		t.Fatalf("PEM: %v", err)
	}
	body := strings.Join(strings.Split(strings.TrimSpace(string(pemBytes)), "\n")[1:], "")
	body = strings.TrimSuffix(body, "-----END PRIVATE KEY-----")
	if got, err := ParseKey([]byte(body)); err != nil || !got.Equal(k) {
		t.Fatalf("the one-line body: %v", err)
	}

	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	der384, _ := x509.MarshalPKCS8PrivateKey(p384)
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 1024)
	derRSA, _ := x509.MarshalPKCS8PrivateKey(rsaKey)
	der256, _ := x509.MarshalPKCS8PrivateKey(k)
	for name, b := range map[string][]byte{
		"the wrong curve":    pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der384}),
		"an RSA key":         pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: derRSA}),
		"a certificate type": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der256}),
		"a broken PEM":       []byte("-----BEGIN PRIVATE KEY-----\nnot base64\n"),
		"junk":               []byte("hunter2 is not a key"),
		"base64 junk":        []byte(base64.StdEncoding.EncodeToString([]byte("hunter2 is not a key"))),
	} {
		_, err := ParseKey(b)
		if err == nil {
			t.Errorf("%s: parsed", name)
			continue
		}
		if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "MIG") {
			t.Errorf("%s: the error quotes the value: %v", name, err)
		}
	}
}

// verify checks a token against pub and returns its header and claims.
func verify(t *testing.T, token string, pub *ecdsa.PublicKey) (map[string]any, map[string]any) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts", len(parts))
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		t.Fatalf("signature is %d bytes (%v); ES256 is 64, R‖S", len(sig), err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(pub, digest[:], r, s) {
		t.Fatal("the signature does not verify")
	}
	var hdr, claims map[string]any
	h, _ := base64.RawURLEncoding.DecodeString(parts[0])
	c, _ := base64.RawURLEncoding.DecodeString(parts[1])
	_ = json.Unmarshal(h, &hdr)
	_ = json.Unmarshal(c, &claims)
	return hdr, claims
}

// stand is a stand-in APNs: HTTP/2 over TLS, answering what reply says,
// recording what it saw.
type stand struct {
	srv   *httptest.Server
	conns atomic.Int32

	mu    sync.Mutex
	seen  []*http.Request
	auths []string
	body  []string
	reply func(r *http.Request) (int, string)
}

func newStand(t *testing.T) *stand {
	t.Helper()
	st := &stand{reply: func(*http.Request) (int, string) { return 200, "" }}
	st.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		st.mu.Lock()
		st.seen = append(st.seen, r)
		st.auths = append(st.auths, r.Header.Get("authorization"))
		st.body = append(st.body, string(b))
		reply := st.reply
		st.mu.Unlock()
		code, answer := reply(r)
		id := r.Header.Get("apns-id")
		if id == "" {
			id = "eabeae54-14a8-11e5-b60b-1697f925ec7b"
		}
		w.Header().Set("apns-id", id)
		w.WriteHeader(code)
		_, _ = io.WriteString(w, answer)
	}))
	st.srv.EnableHTTP2 = true
	st.srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			st.conns.Add(1)
		}
	}
	st.srv.StartTLS()
	t.Cleanup(st.srv.Close)
	return st
}

func (st *stand) last() (*http.Request, string, string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	n := len(st.seen) - 1
	return st.seen[n], st.auths[n], st.body[n]
}

func (st *stand) sender(t *testing.T, now func() time.Time, guard egress.Guard) *Sender {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(st.srv.Certificate())
	s, err := New(Config{
		ProductionURL: st.srv.URL, DevelopmentURL: st.srv.URL + "/",
		Guard: guard, Timeout: 2 * time.Second, UserAgent: "txco-push/test",
		TLSConfig: &tls.Config{RootCAs: roots}, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSendOverHTTP2(t *testing.T) {
	st := newStand(t)
	key, keyPEM := newKey(t)
	now := time.Unix(1765800000, 0)
	s := st.sender(t, func() time.Time { return now }, nil)

	req, perr := Parse(meta(t, map[string]any{"priority": 10, "expires_in": 900, "collapse_id": "c1", "id": "123e4567-e89b-12d3-a456-4266554400a0"}))
	if perr != nil {
		t.Fatal(perr)
	}
	res, err := s.Send(context.Background(), "acme", keyPEM, req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != 200 || res.APNsID != "123e4567-e89b-12d3-a456-4266554400a0" || res.Reason != "" {
		t.Fatalf("result %+v", res)
	}
	r, auth, body := st.last()
	if r.ProtoMajor != 2 {
		t.Errorf("sent over %s; Apple takes only HTTP/2", r.Proto)
	}
	if r.Method != http.MethodPost || r.URL.Path != "/3/device/"+testDevice {
		t.Errorf("sent %s %s", r.Method, r.URL.Path)
	}
	want := map[string]string{
		"apns-topic": "com.example.app", "apns-push-type": "alert", "apns-priority": "10",
		"apns-expiration": "1765800900", "apns-collapse-id": "c1", "user-agent": "txco-push/test",
	}
	for k, v := range want {
		if got := r.Header.Get(k); got != v {
			t.Errorf("%s: %q, want %q", k, got, v)
		}
	}
	if body != `{"aps":{"alert":"hi"}}` {
		t.Errorf("body %s", body)
	}
	if !strings.HasPrefix(auth, "bearer ") {
		t.Fatalf("authorization %q", auth)
	}
	hdr, claims := verify(t, strings.TrimPrefix(auth, "bearer "), &key.PublicKey)
	if hdr["alg"] != "ES256" || hdr["kid"] != testKID || claims["iss"] != testTeam || claims["iat"] != float64(now.Unix()) {
		t.Errorf("token header %v, claims %v", hdr, claims)
	}
}

func TestTokenReuseAndRenewal(t *testing.T) {
	st := newStand(t)
	_, keyPEM := newKey(t)
	var mu sync.Mutex
	now := time.Unix(1765800000, 0)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	s := st.sender(t, clock, nil)
	req, _ := Parse(meta(t, nil))

	send := func() string {
		t.Helper()
		if _, err := s.Send(context.Background(), "acme", keyPEM, req); err != nil {
			t.Fatal(err)
		}
		_, auth, _ := st.last()
		return auth
	}
	first := send()
	advance(39 * time.Minute)
	if send() != first {
		t.Fatal("the token changed inside 40 minutes")
	}
	advance(time.Minute)
	if second := send(); second == first {
		t.Fatal("the token was not made again at 40 minutes")
	}
	if n := st.conns.Load(); n != 1 {
		t.Errorf("%d connections for one team's pushes; want 1, reused", n)
	}
}

func TestAppleAnswers(t *testing.T) {
	st := newStand(t)
	_, keyPEM := newKey(t)
	s := st.sender(t, nil, nil)
	req, _ := Parse(meta(t, nil))

	st.reply = func(*http.Request) (int, string) { return 410, `{"reason":"Unregistered","timestamp":1765800000123}` }
	res, err := s.Send(context.Background(), "acme", keyPEM, req)
	if err != nil || res.Status != 410 || res.Reason != "Unregistered" || res.GoneAtMs != 1765800000123 {
		t.Fatalf("410: %+v %v", res, err)
	}
	st.reply = func(*http.Request) (int, string) { return 400, `{"reason":"BadDeviceToken"}` }
	res, err = s.Send(context.Background(), "acme", keyPEM, req)
	if err != nil || res.Status != 400 || res.Reason != "BadDeviceToken" || res.GoneAtMs != 0 || res.APNsID == "" {
		t.Fatalf("400: %+v %v", res, err)
	}

	// A token Apple refuses goes with its pool; the next push makes a new
	// pool, a new connection and a new token.
	_, before, _ := st.last()
	st.reply = func(*http.Request) (int, string) { return 403, `{"reason":"ExpiredProviderToken"}` }
	if res, err = s.Send(context.Background(), "acme", keyPEM, req); err != nil || res.Status != 403 {
		t.Fatalf("403: %+v %v", res, err)
	}
	if s.Pools() != 0 {
		t.Fatalf("%d pools after Apple refused the token; want it dropped", s.Pools())
	}
	time.Sleep(10 * time.Millisecond) // a token's iat is in seconds; the signature differs anyway
	st.reply = func(*http.Request) (int, string) { return 200, "" }
	if _, err = s.Send(context.Background(), "acme", keyPEM, req); err != nil {
		t.Fatal(err)
	}
	if _, after, _ := st.last(); after == before {
		t.Error("the refused token was sent again")
	}
	if n := st.conns.Load(); n != 2 {
		t.Errorf("%d connections; want a new one after the refusal", n)
	}
}

func TestPoolsPerTeamAndTenant(t *testing.T) {
	st := newStand(t)
	_, keyA := newKey(t)
	_, keyB := newKey(t)
	s := st.sender(t, nil, nil)
	reqA, _ := Parse(meta(t, nil))
	reqB, _ := Parse(meta(t, map[string]any{"team_id": "ZZZ999ZZZZ", "key_id": "KEY999KEYS"}))
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := s.Send(ctx, "acme", keyA, reqA); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Send(ctx, "acme", keyB, reqB); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Send(ctx, "other", keyA, reqA); err != nil {
			t.Fatal(err)
		}
	}
	if s.Pools() != 3 {
		t.Fatalf("%d pools; want one per tenant and team", s.Pools())
	}
	if n := st.conns.Load(); n != 3 {
		t.Errorf("%d connections; want 3, never shared across teams or tenants", n)
	}
	// The same key under another environment is another pool.
	reqP, _ := Parse(meta(t, map[string]any{"environment": "production"}))
	if _, err := s.Send(ctx, "acme", keyA, reqP); err != nil {
		t.Fatal(err)
	}
	if s.Pools() != 4 {
		t.Errorf("%d pools; want production apart from development", s.Pools())
	}
}

func TestIdlePoolsAreSwept(t *testing.T) {
	st := newStand(t)
	_, keyPEM := newKey(t)
	var mu sync.Mutex
	now := time.Unix(1765800000, 0)
	s := st.sender(t, func() time.Time { mu.Lock(); defer mu.Unlock(); return now }, nil)
	req, _ := Parse(meta(t, nil))
	other, _ := Parse(meta(t, map[string]any{"environment": "production"}))
	if _, err := s.Send(context.Background(), "acme", keyPEM, req); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	now = now.Add(IdleTimeout)
	mu.Unlock()
	if _, err := s.Send(context.Background(), "acme", keyPEM, other); err != nil {
		t.Fatal(err)
	}
	if s.Pools() != 1 {
		t.Fatalf("%d pools; the one idle for an hour should be gone", s.Pools())
	}
}

func TestSendFailures(t *testing.T) {
	st := newStand(t)
	_, keyPEM := newKey(t)
	req, _ := Parse(meta(t, nil))

	// A key that isn't one: refused before anything is sent.
	s := st.sender(t, nil, nil)
	if _, err := s.Send(context.Background(), "acme", []byte("hunter2"), req); err == nil || err.Code != CodeBadKey || strings.Contains(err.Message, "hunter2") {
		t.Fatalf("a bad key: %v", err)
	}
	if st.conns.Load() != 0 {
		t.Fatal("a bad key still dialled Apple")
	}

	// The egress policy: the stand-in is on loopback, which "private" refuses.
	g, gerr := egress.Open("private", egress.Config{})
	if gerr != nil {
		t.Fatal(gerr)
	}
	s = st.sender(t, nil, g)
	_, err := s.Send(context.Background(), "acme", keyPEM, req)
	if err == nil || err.Code != CodeUnreachable || !strings.Contains(err.Message, "egress policy") || strings.Contains(err.Message, "127.0.0.1") {
		t.Fatalf("a refused address: %v", err)
	}

	// Apple too slow.
	slow := make(chan struct{})
	defer close(slow)
	st.reply = func(r *http.Request) (int, string) {
		select {
		case <-slow:
		case <-r.Context().Done():
		}
		return 200, ""
	}
	s = st.sender(t, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := s.Send(ctx, "acme", keyPEM, req); err == nil || err.Code != CodeTimeout {
		t.Fatalf("a slow answer: %v", err)
	}

	// Not HTTP/2: a server that speaks only HTTP/1.1 is refused.
	h1 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer h1.Close()
	roots := x509.NewCertPool()
	roots.AddCert(h1.Certificate())
	s1, _ := New(Config{ProductionURL: h1.URL, DevelopmentURL: h1.URL, Timeout: time.Second, TLSConfig: &tls.Config{RootCAs: roots}})
	if _, err := s1.Send(context.Background(), "acme", keyPEM, req); err == nil || err.Code != CodeUnreachable {
		t.Fatalf("an HTTP/1.1-only server: %v", err)
	}
}

func TestNewChecksURLs(t *testing.T) {
	for _, u := range []string{"http://api.push.apple.com", "https://", "https://user@api.push.apple.com", "https://api.push.apple.com?x=1", "::"} {
		if _, err := New(Config{ProductionURL: u, DevelopmentURL: "https://api.sandbox.push.apple.com", Timeout: time.Second}); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
	if _, err := New(Config{ProductionURL: "https://api.push.apple.com", DevelopmentURL: "https://api.sandbox.push.apple.com"}); err == nil {
		t.Error("no timeout accepted")
	}
}
