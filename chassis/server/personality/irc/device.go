package irc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ergochat/irc-go/ircmsg"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/oidc"
)

// Devices. An issuer may name the device it gave a token to (the token's
// device_id, oidc.Claims.Device). Then each of an account's connections
// is one of its devices, and the account can see its devices and remove
// one it has lost: that device's connections end, on every node, and it
// can't sign in here again. With --irc-oidc-device-revoke-url, its sign-in
// at the issuer is ended too, so it gets no new tokens.
//
//	DEVICE HELLO <key> <platform>  what a device says of itself: its public
//	                               key, as its client writes one, and what
//	                               it runs on. Once a connection.
//	DEVICE LIST                    DEVICE ITEM <id> <platform> <key> <first>
//	                               <last> [<removed> <by>], one a device, the
//	                               first seen first; then DEVICE END. * is
//	                               a platform or key not said; times are
//	                               Unix seconds; by is the device that
//	                               removed it, * none named.
//	DEVICE REMOVE <id>             a run with @irc.cmd = "DEVICE", @irc.verb
//	                               = "REMOVE", @irc.target (the id) and
//	                               @irc.device (the asker's own, if it has
//	                               one); only "allow" removes. Answered
//	                               DEVICE REMOVED.
//	DEVICE REMOVED <id> <by> <at>  told to the account's connections that
//	                               have said HELLO or LIST, here and on
//	                               every node; the removed device's own are
//	                               told, then ended.
//
// A connection's own device can't be removed by it: signing out is the
// client's. A token with no device_id signs in as before, and is no
// device: nothing can remove it, so an issuer that names devices should
// name them on every token, refreshes included.
//
// Kept, in KV, devices.<account> (accountDevices): for each device, its
// key and platform, whom it signed in with (for revoking), when it was
// first and last seen, and when it was removed and by which device. A
// removal outlives everything else in it.

const (
	devicesTTL = 400 * 24 * time.Hour // past any sign-in's lifetime
	maxDevices = 100                  // a failsafe: the least recently seen device goes
	devicesWhy = "This device was removed from your account"
)

var (
	devicePlatform = regexp.MustCompile(`^[a-z0-9-]{1,16}$`)
	deviceKey      = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
)

type deviceRec struct {
	Key      string `json:"k,omitempty"`
	Platform string `json:"p,omitempty"`
	Issuer   string `json:"iss,omitempty"`
	Audience string `json:"aud,omitempty"`
	Subject  string `json:"sub,omitempty"`
	First    int64  `json:"f,omitempty"`
	Last     int64  `json:"l,omitempty"`
	Removed  int64  `json:"r,omitempty"`
	By       string `json:"by,omitempty"`
}

type accountDevices struct {
	D map[string]*deviceRec `json:"d"`
}

func (d accountDevices) removed(id string) bool {
	r := d.D[id]
	return r != nil && r.Removed != 0
}

func devicesKey(account string) string { return "devices." + account }

func (s *server) readDevices(ctx context.Context, tenant, account string) (accountDevices, error) {
	raw, found, err := s.kv.Get(ctx, tenant, clusterNS, devicesKey(account))
	var d accountDevices
	if err == nil && found {
		_ = json.Unmarshal(raw, &d)
	}
	if d.D == nil {
		d.D = map[string]*deviceRec{}
	}
	return d, err
}

// errDevicesBusy: the record changed under every try.
var errDevicesBusy = errors.New("irc: an account's devices kept changing")

// editDevices changes the account's devices with edit, which says whether
// it changed anything. Unlike a card's, a removal must not be lost: a
// record that won't take one is an error.
func (s *server) editDevices(ctx context.Context, tenant, account string, edit func(*accountDevices) bool) error {
	key := devicesKey(account)
	for range 5 {
		raw, found, err := s.kv.Get(ctx, tenant, clusterNS, key)
		if err != nil {
			return err
		}
		var d accountDevices
		if found {
			_ = json.Unmarshal(raw, &d)
		}
		if d.D == nil {
			d.D = map[string]*deviceRec{}
		}
		if !edit(&d) {
			return nil
		}
		b, _ := json.Marshal(d)
		var old []byte
		if found {
			old = raw
		}
		swapped, _, err := s.kv.CAS(ctx, tenant, clusterNS, key, !found, old, b, devicesTTL)
		if err != nil {
			return err
		}
		if swapped {
			return nil
		}
	}
	return errDevicesBusy
}

// make room for one more device: the least recently seen goes, one not
// removed if there is one.
func (d *accountDevices) makeRoom() {
	for len(d.D) >= maxDevices {
		oldest, removed := "", true
		for id, r := range d.D {
			gone := r.Removed != 0
			switch {
			case oldest == "",
				removed && !gone,
				removed == gone && r.Last < d.D[oldest].Last:
				oldest, removed = id, gone
			}
		}
		delete(d.D, oldest)
	}
}

// deviceArrived keeps that the connection's device was here now, once the
// connection is on the network, where a removal's word reaches it: a
// removal kept before this reads it here, and one after tells it. A
// removed device's connection ends. Its own goroutine.
func (c *client) deviceArrived() {
	now := c.srv.now().Unix()
	removed := false
	err := c.srv.editDevices(c.ctx, c.net.tenant, c.account, func(d *accountDevices) bool {
		r := d.D[c.device]
		if r == nil {
			d.makeRoom()
			r = &deviceRec{First: now}
			d.D[c.device] = r
		}
		if removed = r.Removed != 0; removed {
			return false
		}
		r.Last = now
		if c.signin.Issuer != "" {
			r.Issuer, r.Audience, r.Subject = c.signin.Issuer, c.signin.Audience, c.signin.Subject
		}
		return true
	})
	if err != nil {
		c.log.Warn("irc: keeping a device's arrival", zap.String("err", err.Error()))
	}
	if removed {
		c.removedNow()
	}
}

// removedNow ends the connection of a device removed from its account.
func (c *client) removedNow() {
	c.devRemoved.Store(true)
	c.kick(devicesWhy)
}

func (c *client) deviceCmd(m ircmsg.Message) error {
	verb := strings.ToUpper(param(m, 0))
	switch verb {
	case "HELLO", "LIST", "REMOVE":
		// KV work outside any run, as PEOPLE's is.
		c.rc.AddFuel(1)
	}
	switch verb {
	case "HELLO":
		return c.deviceHello(param(m, 1), param(m, 2))
	case "LIST":
		return c.deviceList()
	case "REMOVE":
		return c.deviceRemove(param(m, 1))
	}
	c.fail("DEVICE", "INVALID_PARAMS", verb, "Which?")
	return nil
}

func (c *client) deviceHello(key, platform string) error {
	if c.device == "" {
		c.fail("DEVICE", "NO_DEVICE", "HELLO", "This sign-in names no device")
		return nil
	}
	if !deviceKey.MatchString(key) || !devicePlatform.MatchString(platform) {
		c.fail("DEVICE", "INVALID_PARAMS", "HELLO", "A key and a platform")
		return nil
	}
	if c.helloed {
		c.fail("DEVICE", "INVALID_PARAMS", "HELLO", "Said already")
		return nil
	}
	c.helloed = true
	c.devicesOn.Store(true)
	now := c.srv.now().Unix()
	err := c.srv.editDevices(c.ctx, c.net.tenant, c.account, func(d *accountDevices) bool {
		r := d.D[c.device]
		if r == nil {
			// Before deviceArrived has kept it: kept here.
			d.makeRoom()
			r = &deviceRec{First: now, Last: now}
			r.Issuer, r.Audience, r.Subject = c.signin.Issuer, c.signin.Audience, c.signin.Subject
			d.D[c.device] = r
		}
		if r.Removed != 0 || (r.Key == key && r.Platform == platform) {
			return false // removed (deviceArrived ends it), or the same
		}
		r.Key, r.Platform = key, platform
		return true
	})
	if err != nil {
		c.log.Warn("irc: keeping a device's hello", zap.String("err", err.Error()))
		c.fail("DEVICE", "TEMPORARILY_UNAVAILABLE", "HELLO", "Try again")
	}
	return nil
}

func (c *client) deviceList() error {
	c.devicesOn.Store(true)
	d, err := c.srv.readDevices(c.ctx, c.net.tenant, c.account)
	if err != nil {
		c.log.Warn("irc: reading an account's devices", zap.String("err", err.Error()))
		c.fail("DEVICE", "TEMPORARILY_UNAVAILABLE", "LIST", "Try again")
		return nil
	}
	ids := make([]string, 0, len(d.D))
	for id := range d.D {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := d.D[ids[i]], d.D[ids[j]]
		if a.First != b.First {
			return a.First < b.First
		}
		return ids[i] < ids[j]
	})
	or := func(s string) string {
		if s == "" {
			return "*"
		}
		return s
	}
	for _, id := range ids {
		r := d.D[id]
		line := []string{"ITEM", id, or(r.Platform), or(r.Key), unix(r.First), unix(r.Last)}
		if r.Removed != 0 {
			line = append(line, unix(r.Removed), or(r.By))
		}
		c.send(nil, c.host, "DEVICE", line...)
	}
	c.send(nil, c.host, "DEVICE", "END")
	return nil
}

func unix(t int64) string { return strconv.FormatInt(t, 10) }

func (c *client) deviceRemove(id string) error {
	if !oidc.ValidDevice(id) {
		c.fail("DEVICE", "INVALID_PARAMS", "REMOVE", "Which device?")
		return nil
	}
	if id == c.device {
		c.fail("DEVICE", "OWN", "REMOVE", id, "That's this device: sign out instead")
		return nil
	}
	c.devicesOn.Store(true) // it is answered DEVICE REMOVED, as the others are
	busy := func() { c.fail("DEVICE", "TEMPORARILY_UNAVAILABLE", "REMOVE", id, "Nothing changed; try again") }
	d, err := c.srv.readDevices(c.ctx, c.net.tenant, c.account)
	if err != nil {
		c.log.Warn("irc: reading an account's devices", zap.String("err", err.Error()))
		busy()
		return nil
	}
	r := d.D[id]
	if r == nil {
		c.fail("DEVICE", "UNKNOWN", "REMOVE", id, "No such device")
		return nil
	}
	if r.Removed != 0 {
		c.send(nil, c.host, "DEVICE", "REMOVED", id, deviceBy(r.By), unix(r.Removed))
		return nil
	}
	facts := map[string]any{
		"cmd": "DEVICE", "verb": "REMOVE", "target": id, "account": c.account, "nick": c.account,
	}
	if c.device != "" {
		facts["device"] = c.device
	}
	v, err := c.ask(facts)
	if err != nil {
		if terminal(err) {
			return err
		}
		busy()
		return nil
	}
	if v.action != "allow" {
		c.fail("DEVICE", "NOT_ALLOWED", "REMOVE", id, "You can't remove a device here"+v.reasonSuffix())
		return nil
	}
	now := c.srv.now()
	var was deviceRec
	err = c.srv.editDevices(c.ctx, c.net.tenant, c.account, func(d *accountDevices) bool {
		r := d.D[id]
		if r == nil {
			r = &deviceRec{First: now.Unix(), Last: now.Unix()}
			d.D[id] = r
		}
		was = *r
		if r.Removed != 0 {
			return false
		}
		r.Removed, r.By = now.Unix(), c.device
		return true
	})
	if err != nil {
		c.log.Warn("irc: removing a device", zap.String("err", err.Error()))
		busy()
		return nil
	}
	if was.Removed != 0 {
		// Removed by another, between the read and now: told already.
		c.send(nil, c.host, "DEVICE", "REMOVED", id, deviceBy(was.By), unix(was.Removed))
		return nil
	}
	c.log.Info("irc: a device was removed", zap.String("account", c.account))
	c.net.deviceRemoved(c.account, id, c.device, now)
	if cl := c.srv.cl; cl != nil {
		b, _ := json.Marshal(frame{Kind: frameDevice, Inst: cl.inst, Acct: c.account, Target: id, By: c.device, At: now})
		cl.relay.Publish(c.net.tenant, b)
	}
	if c.srv.revoke != nil && was.Issuer != "" {
		go c.srv.revoke.revoke(was.Issuer, was.Audience, was.Subject, id)
	}
	return nil
}

func deviceBy(by string) string {
	if by == "" {
		return "*"
	}
	return by
}

// deviceRemoved tells the account's connections here that id was removed,
// by the device by, at at, and ends the removed device's.
func (n *network) deviceRemoved(account, id, by string, at time.Time) {
	for _, c := range n.clientsOf(account) {
		if c.devicesOn.Load() {
			c.send(nil, c.host, "DEVICE", "REMOVED", id, deviceBy(by), unix(at.Unix()))
		}
		if c.device == id {
			c.removedNow()
		}
	}
}

// A revoker asks an issuer to end a device's sign-in.
type revoker interface {
	revoke(issuer, audience, subject, device string)
}

// httpRevoker is --irc-oidc-device-revoke-url's: for a device that signed
// in with an issuer at the URL's scheme and host, POST
//
//	Authorization: Bearer <--irc-oidc-device-revoke-secret>
//	{"client_id": <the token's audience>, "sub": ..., "device_id": ...}
//
// answered 2xx. It tries a few times; past them the device stays refused
// here, and only its sign-in at the issuer outlives the removal.
type httpRevoker struct {
	url, origin, secret string
	hc                  *http.Client
	log                 *zap.Logger
	waits               []time.Duration
}

func newHTTPRevoker(raw, secret string, log *zap.Logger) (*httpRevoker, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("irc: --irc-oidc-device-revoke-url is not a URL")
	}
	u.Path = ""
	if _, err := oidc.NormalizeIssuer(u.String()); err != nil || secret == "" {
		return nil, errors.New("irc: --irc-oidc-device-revoke-url must be https (http only on a loopback address), with --irc-oidc-device-revoke-secret")
	}
	return &httpRevoker{
		url: raw, origin: u.Scheme + "://" + u.Host, secret: secret,
		hc: &http.Client{Timeout: 10 * time.Second}, log: log,
		waits: []time.Duration{time.Second, 5 * time.Second, 30 * time.Second},
	}, nil
}

func (r *httpRevoker) revoke(issuer, audience, subject, device string) {
	u, err := url.Parse(issuer)
	if err != nil || u.Scheme+"://"+u.Host != r.origin {
		r.log.Warn("irc: a removed device's issuer isn't --irc-oidc-device-revoke-url's; its sign-in there goes on", zap.String("issuer", issuer))
		return
	}
	body, _ := json.Marshal(map[string]string{"client_id": audience, "sub": subject, "device_id": device})
	for i := 0; ; i++ {
		status, err := r.once(body)
		if err == nil && status/100 == 2 {
			return
		}
		why := "status " + strconv.Itoa(status)
		if err != nil {
			why = err.Error()
		}
		if i == len(r.waits) || (err == nil && status/100 == 4) {
			// A 4xx won't change by asking again.
			r.log.Warn("irc: the issuer didn't end a removed device's sign-in", zap.String("why", why))
			return
		}
		time.Sleep(r.waits[i])
	}
}

func (r *httpRevoker) once(body []byte) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.secret)
	res, err := r.hc.Do(req)
	if err != nil {
		// A url.Error names the URL, never the header.
		return 0, err
	}
	_ = res.Body.Close()
	return res.StatusCode, nil
}
