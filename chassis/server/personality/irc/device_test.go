package irc

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/loremlabs/thanks-computer/chassis/oidc"
)

const (
	laptopID = "1aaaaaaaaaaaaaaa"
	phoneID  = "2bbbbbbbbbbbbbbb"
	deskID   = "3ccccccccccccccc"
	devKey   = "AAAAC3NzaC1lZDI1NTE5AAAAIG"
)

// deviceToken is token, for one of sub's devices.
func (h *harness) deviceToken(sub, aud, device string) string {
	tok := "eyJ." + base64.RawURLEncoding.EncodeToString([]byte(sub+"/"+aud+"/"+device)) + ".sig-" + sub
	h.verify.mu.Lock()
	h.verify.tokens[tok] = oidc.Claims{Issuer: testIssuer, Subject: sub, Audience: aud, Expiry: time.Now().Add(time.Hour), Device: device}
	h.verify.mu.Unlock()
	return tok
}

// deviceRules lets anyone talk, and remove a device while removing is.
func deviceRules(removing *atomic.Bool) rules {
	return func(facts map[string]any) (map[string]any, error) {
		if facts["cmd"] == "DEVICE" && facts["verb"] == "REMOVE" && removing.Load() {
			return map[string]any{"action": "allow"}, nil
		}
		return allowLogins(facts)
	}
}

type revoked struct{ issuer, audience, subject, device string }

// fakeRevoker keeps what it was asked to revoke.
type fakeRevoker struct {
	mu    sync.Mutex
	asked []revoked
	got   chan struct{}
}

func newFakeRevoker() *fakeRevoker { return &fakeRevoker{got: make(chan struct{}, 8)} }

func (f *fakeRevoker) revoke(issuer, audience, subject, device string) {
	f.mu.Lock()
	f.asked = append(f.asked, revoked{issuer, audience, subject, device})
	f.mu.Unlock()
	f.got <- struct{}{}
}

func (f *fakeRevoker) wait(t *testing.T) []revoked {
	t.Helper()
	select {
	case <-f.got:
	case <-time.After(3 * time.Second):
		t.Fatal("the issuer was never asked to revoke")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]revoked(nil), f.asked...)
}

// refused checks a sign-in is refused, as a removed device's: told why
// (FAIL AUTHENTICATE DEVICE_REMOVED), then 904.
func (c *testClient) refusedAsRemoved(nick, token string) {
	c.t.Helper()
	c.send("CAP LS 302", "CAP REQ sasl", "NICK "+nick, "USER "+nick+" s e :chat")
	c.expect("CAP * LS")
	c.expect("CAP ")
	c.send("AUTHENTICATE PLAIN")
	c.expect("AUTHENTICATE +")
	c.send(plain(nick, token)...)
	c.expect("FAIL AUTHENTICATE DEVICE_REMOVED :This device was removed from your account", " 900 ", " 903 ")
	c.expect(" 904 ", " 900 ", " 903 ")
}

// TestDevices — an account's devices are listed once they've signed in;
// one removes another, which is told, ended and refused from then on,
// and the issuer is asked once to end its sign-in. Its own device isn't
// for it to remove, and a sign-in that names no device is one as before.
func TestDevices(t *testing.T) {
	h := newHarness(t, nil)
	var removing atomic.Bool
	h.setRules(deviceRules(&removing))
	rev := newFakeRevoker()
	h.srv.revoke = rev

	laptop, phone, old := h.dialTo(h.srv, "laptop"), h.dialTo(h.srv, "phone"), h.dialTo(h.srv, "old")
	laptop.signIn("alice", h.deviceToken("a", "chat-app", laptopID))
	phone.signIn("alice", h.deviceToken("a", "chat-app", phoneID))
	old.signIn("alice", h.token("a", "chat-app"))
	if got := h.eventsWith("LOGIN"); got[0]["device"] != laptopID || got[2]["device"] != nil {
		t.Errorf("LOGIN facts' device: %v, %v", got[0]["device"], got[2]["device"])
	}
	laptop.send("DEVICE HELLO "+devKey+"1 mac", "PING :said")
	laptop.expect("PONG")
	phone.send("DEVICE HELLO " + devKey + "2 ios")
	old.send("DEVICE HELLO " + devKey + "3 mac")
	old.expect("FAIL DEVICE NO_DEVICE HELLO")
	phone.send("DEVICE HELLO " + devKey + "2 ios")
	phone.expect("FAIL DEVICE INVALID_PARAMS HELLO :Said already")

	phone.send("DEVICE LIST")
	first := phone.expect("DEVICE ITEM ")
	second := phone.expect("DEVICE ITEM ")
	phone.expect("DEVICE END", "DEVICE ITEM")
	if !strings.Contains(first+second, "ITEM "+laptopID+" mac "+devKey+"1 ") || !strings.Contains(first+second, "ITEM "+phoneID+" ios "+devKey+"2 ") {
		t.Errorf("DEVICE LIST:\n%s\n%s", first, second)
	}

	for ask, want := range map[string]string{
		"DEVICE REMOVE " + phoneID:        "FAIL DEVICE OWN REMOVE " + phoneID,
		"DEVICE REMOVE nope":              "FAIL DEVICE INVALID_PARAMS REMOVE",
		"DEVICE REMOVE " + deskID:         "FAIL DEVICE UNKNOWN REMOVE " + deskID,
		"DEVICE REMOVE " + laptopID:       "FAIL DEVICE NOT_ALLOWED REMOVE " + laptopID,
		"DEVICE FORGET " + laptopID:       "FAIL DEVICE INVALID_PARAMS FORGET",
		"DEVICE HELLO " + devKey + " MAC": "FAIL DEVICE INVALID_PARAMS HELLO",
	} {
		phone.send(ask)
		phone.expect(want)
	}

	removing.Store(true)
	phone.send("DEVICE REMOVE " + laptopID)
	phone.expect("DEVICE REMOVED " + laptopID + " " + phoneID + " ")
	laptop.expect("DEVICE REMOVED " + laptopID + " " + phoneID + " ")
	laptop.expect("ERROR :Closing link: This device was removed from your account")
	laptop.closed()
	// The old sign-in said no HELLO or LIST: it hears nothing of it.
	old.quiet()
	if got := rev.wait(t); len(got) != 1 || got[0] != (revoked{testIssuer, "chat-app", "a", laptopID}) {
		t.Errorf("revoked %+v", got)
	}

	// Removed again: said as it was, and nothing more done.
	phone.send("DEVICE REMOVE " + laptopID)
	phone.expect("DEVICE REMOVED " + laptopID + " " + phoneID + " ")
	phone.send("DEVICE LIST")
	phone.expect("DEVICE ITEM " + laptopID + " mac " + devKey + "1 ")
	phone.expect(" " + phoneID)
	phone.expect("DEVICE END")

	// It can't sign in again; another device can, and so can a sign-in
	// that names none.
	h.dialTo(h.srv, "laptop again").refusedAsRemoved("alice", h.deviceToken("a", "chat-app", laptopID))
	h.dialTo(h.srv, "desk").signIn("alice", h.deviceToken("a", "chat-app", deskID))
	h.dialTo(h.srv, "old again").signIn("alice", h.token("a", "chat-app"))
	rev.mu.Lock()
	if len(rev.asked) != 1 {
		t.Errorf("revoked %d times", len(rev.asked))
	}
	rev.mu.Unlock()
}

// TestDeviceRemovedAcrossNodes — removed from a device on one node, a
// device on another is ended there, and the account's other devices there
// are told.
func TestDeviceRemovedAcrossNodes(t *testing.T) {
	h, a, b := newClusterHarness(t)
	var removing atomic.Bool
	removing.Store(true)
	h.setRules(deviceRules(&removing))

	laptop := h.dialTo(a, "laptop")
	laptop.signIn("alice", h.deviceToken("a", "chat-app", laptopID))
	desk := h.dialTo(a, "desk")
	desk.signIn("alice", h.deviceToken("a", "chat-app", deskID))
	desk.send("DEVICE LIST")
	desk.expect("DEVICE END")
	phone := h.dialTo(b, "phone")
	phone.signIn("alice", h.deviceToken("a", "chat-app", phoneID))
	h.waitDevice(laptopID)

	phone.send("DEVICE REMOVE " + laptopID)
	phone.expect("DEVICE REMOVED " + laptopID + " " + phoneID + " ")
	desk.expect("DEVICE REMOVED " + laptopID + " " + phoneID + " ")
	laptop.expect("ERROR :Closing link: This device was removed from your account")
	laptop.closed()
}

// TestDeviceRemovedBetweenNodes — a session another node carries on is
// still its device, and a removal reaches it there; one removed while it
// was between nodes is ended on arriving.
func TestDeviceRemovedBetweenNodes(t *testing.T) {
	h, a, b := newClusterHarness(t)
	var removing atomic.Bool
	removing.Store(true)
	h.setRules(deviceRules(&removing))

	laptop := h.dialHeld(a, "laptop")
	laptop.signIn("alice", h.deviceToken("a", "chat-app", laptopID))
	laptop.send("DEVICE LIST")
	laptop.expect("DEVICE END")
	desk := h.dialHeld(a, "desk")
	desk.signIn("alice", h.deviceToken("a", "chat-app", deskID))
	h.waitDevice(laptopID)
	h.waitDevice(deskID)
	phone := h.dialTo(b, "phone")
	phone.signIn("alice", h.deviceToken("a", "chat-app", phoneID))

	// Moved on, and removed there.
	laptop.move(a, b)
	desk.wasReleased()
	phone.send("DEVICE REMOVE " + laptopID)
	phone.expect("DEVICE REMOVED " + laptopID)
	laptop.expect("DEVICE REMOVED "+laptopID, "ERROR")
	laptop.expect("ERROR :Closing link: This device was removed from your account")

	// Removed while released, before another node took it up.
	phone.send("DEVICE REMOVE " + deskID)
	phone.expect("DEVICE REMOVED " + deskID)
	desk.resumeOn(b)
	desk.expect("ERROR :Closing link: This device was removed from your account")
}

// waitDevice waits for alice's device to be kept (deviceArrived).
func (h *harness) waitDevice(id string) {
	h.t.Helper()
	for range 100 {
		d, err := h.srv.readDevices(h.ctx, "t1", "alice")
		if err == nil && d.D[id] != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("device %s was never kept", id)
}

// TestHTTPRevoker — the issuer is asked as it says it is, with the
// secret, which no log line carries; a 4xx isn't asked again, a 5xx is,
// and a device of another issuer isn't asked of this one at all.
func TestHTTPRevoker(t *testing.T) {
	const secret = "s3cret-for-the-issuer"
	var (
		mu     sync.Mutex
		bodies []map[string]string
		status = []int{503, 200}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodPost || r.URL.Path != "/api/devices/revoke" ||
			r.Header.Get("Authorization") != "Bearer "+secret || r.Header.Get("Content-Type") != "application/json" {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var b map[string]string
		_ = json.Unmarshal(raw, &b)
		bodies = append(bodies, b)
		code := 200
		if len(status) > 0 {
			code, status = status[0], status[1:]
		}
		w.WriteHeader(code)
	}))
	defer srv.Close()

	core, logs := observer.New(zap.DebugLevel)
	r, err := newHTTPRevoker(srv.URL+"/api/devices/revoke", secret, zap.New(core))
	if err != nil {
		t.Fatal(err)
	}
	r.waits = []time.Duration{time.Millisecond, time.Millisecond}

	r.revoke(srv.URL, "chat-app", "sub-1", laptopID)
	mu.Lock()
	if len(bodies) != 2 || bodies[1]["client_id"] != "chat-app" || bodies[1]["sub"] != "sub-1" || bodies[1]["device_id"] != laptopID {
		t.Errorf("asked %v", bodies)
	}
	status, bodies = []int{400}, nil
	mu.Unlock()

	r.revoke(srv.URL+"/", "chat-app", "sub-1", laptopID)
	mu.Lock()
	if len(bodies) != 1 {
		t.Errorf("a 4xx was asked %d times", len(bodies))
	}
	bodies = nil
	mu.Unlock()

	r.revoke("https://another.example", "chat-app", "sub-1", laptopID)
	mu.Lock()
	if len(bodies) != 0 {
		t.Errorf("another issuer's device was asked of this one")
	}
	mu.Unlock()

	for _, e := range logs.All() {
		b, _ := json.Marshal(e.ContextMap())
		if strings.Contains(e.Message+string(b), secret) {
			t.Errorf("a log line carries the secret: %s %s", e.Message, b)
		}
	}

	for raw, secret := range map[string]string{
		"http://issuer.example/revoke": "s",
		"https://issuer.example/r?x=1": "s",
		"https://issuer.example/r":     "",
		"not a url":                    "s",
	} {
		if _, err := newHTTPRevoker(raw, secret, zap.NewNop()); err == nil {
			t.Errorf("newHTTPRevoker(%q, %q) took it", raw, secret)
		}
	}
}

// TestDevicesMakeRoom — past maxDevices, the least recently seen device
// goes, one not removed first.
func TestDevicesMakeRoom(t *testing.T) {
	d := accountDevices{D: map[string]*deviceRec{}}
	for i := range maxDevices {
		d.D[string(rune('a'+i%26))+strings.Repeat("0", 15)+string(rune('a'+i/26))] = &deviceRec{Last: int64(100 + i)}
	}
	d.D["gone00000000000a"] = &deviceRec{Last: 1, Removed: 2}
	delete(d.D, "a000000000000000a")
	d.makeRoom()
	if len(d.D) != maxDevices-1 || d.D["gone00000000000a"] == nil {
		t.Fatalf("made room: %d left, removed one kept: %v", len(d.D), d.D["gone00000000000a"] != nil)
	}
	if d.D["b000000000000000a"] != nil {
		t.Errorf("the least recently seen device was kept")
	}
}
