package apns

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/egress"
)

const (
	// TokenTTL is how long a pool keeps its token before making another.
	// Apple wants a new one no more than once every 20 minutes on a
	// connection and no less than once every 60.
	TokenTTL = 40 * time.Minute
	// IdleTimeout closes a connection, and drops a pool, that has sent
	// nothing for this long. Apple asks for connections kept for hours.
	IdleTimeout = time.Hour
	// pingAfter is how long a quiet connection waits before an HTTP/2
	// PING checks it is still there; pingTimeout how long the answer may
	// take before the connection is closed.
	pingAfter   = 5 * time.Minute
	pingTimeout = 15 * time.Second
	// maxAnswerBytes bounds Apple's answer: an error is a small JSON
	// object.
	maxAnswerBytes = 4 << 10
	// sweepEvery is how often a send also closes idle pools.
	sweepEvery = time.Minute
)

// Config builds a Sender. Guard is the egress policy every dial passes;
// nil allows all. TLSConfig is a seam for tests (a stand-in's CA).
type Config struct {
	ProductionURL  string
	DevelopmentURL string
	Guard          egress.Guard
	Timeout        time.Duration
	UserAgent      string
	TLSConfig      *tls.Config
	Now            func() time.Time
}

// Result is Apple's answer. Status 200 is a push accepted; anything else
// carries Apple's reason. GoneAtMs is a 410's timestamp: when Apple
// learned the device token was no longer valid for the topic.
type Result struct {
	Status   int
	Reason   string
	APNsID   string
	GoneAtMs int64
}

// Sender sends pushes. It is safe for concurrent use.
type Sender struct {
	cfg  Config
	base map[string]string // environment → API root

	mu        sync.Mutex
	pools     map[poolKey]*pool
	retired   []*http.Transport // dropped pools, closed at the next sweep
	lastSweep time.Time
}

// poolKey is what a connection may serve: one tenant, one of Apple's
// environments, one team, one key (by ID and by its bytes).
type poolKey struct{ tenant, env, team, kid, fp string }

type pool struct {
	key       *ecdsa.PrivateKey
	kid, team string
	client    *http.Client
	tr        *http.Transport
	lastUsed  time.Time // under Sender.mu

	mu     sync.Mutex
	token  string
	issued time.Time
}

// New builds a Sender.
func New(cfg Config) (*Sender, error) {
	if cfg.Timeout <= 0 {
		return nil, errors.New("apns: a positive timeout is required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	base := map[string]string{}
	for env, raw := range map[string]string{EnvProduction: cfg.ProductionURL, EnvDevelopment: cfg.DevelopmentURL} {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" {
			return nil, errors.New("apns: the " + env + " URL must be https://host[:port]")
		}
		base[env] = "https://" + u.Host + strings.TrimRight(u.Path, "/")
	}
	return &Sender{cfg: cfg, base: base, pools: map[poolKey]*pool{}}, nil
}

// Send sends one push for tenant with key, the key's bytes as stored.
// One call is at most one request; nothing is retried.
func (s *Sender) Send(ctx context.Context, tenant string, key []byte, req Request) (*Result, *Error) {
	p, k, err := s.pool(tenant, key, req)
	if err != nil {
		return nil, Errorf(CodeBadKey, "the key is not an Apple push key: %s", err.Error())
	}
	now := s.cfg.Now()
	token, err := p.bearer(now)
	if err != nil {
		return nil, Errorf(CodeInternal, "the provider token could not be signed")
	}

	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base[req.Environment]+"/3/device/"+req.Device, bytes.NewReader(req.Payload))
	if err != nil {
		return nil, Errorf(CodeInternal, "the request could not be built")
	}
	h := hreq.Header
	h.Set("authorization", "bearer "+token)
	h.Set("apns-topic", req.Topic)
	h.Set("apns-push-type", req.PushType)
	h.Set("content-type", "application/json")
	if s.cfg.UserAgent != "" {
		h.Set("user-agent", s.cfg.UserAgent)
	}
	if req.Priority != 0 {
		h.Set("apns-priority", strconv.Itoa(req.Priority))
	}
	if req.HasExpiry {
		exp := int64(0)
		if req.ExpiresIn > 0 {
			exp = now.Unix() + int64(req.ExpiresIn)
		}
		h.Set("apns-expiration", strconv.FormatInt(exp, 10))
	}
	if req.CollapseID != "" {
		h.Set("apns-collapse-id", req.CollapseID)
	}
	if req.ID != "" {
		h.Set("apns-id", req.ID)
	}

	resp, err := p.client.Do(hreq)
	if err != nil {
		return nil, classify(ctx, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	res := &Result{Status: resp.StatusCode, APNsID: resp.Header.Get("apns-id")}
	if resp.StatusCode == http.StatusOK {
		return res, nil
	}
	var answer struct {
		Reason    string `json:"reason"`
		Timestamp int64  `json:"timestamp"`
	}
	_ = json.Unmarshal(body, &answer)
	res.Reason = answer.Reason
	if resp.StatusCode == http.StatusGone {
		res.GoneAtMs = answer.Timestamp
	}
	if resp.StatusCode == http.StatusForbidden && (answer.Reason == "ExpiredProviderToken" || answer.Reason == "InvalidProviderToken") {
		// A token Apple refuses goes, and its connections with it: a new
		// connection may take a new token at once; this one may not for
		// 20 minutes.
		s.drop(k, p)
	}
	return res, nil
}

// pool finds or makes the pool for this push, and sweeps idle pools now
// and then.
func (s *Sender) pool(tenant string, key []byte, req Request) (*pool, poolKey, error) {
	k := poolKey{tenant: tenant, env: req.Environment, team: req.TeamID, kid: req.KeyID, fp: fingerprint(key)}
	now := s.cfg.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(s.lastSweep) >= sweepEvery {
		s.sweep(now)
	}
	if p, ok := s.pools[k]; ok {
		p.lastUsed = now
		return p, k, nil
	}
	ec, err := ParseKey(key)
	if err != nil {
		return nil, k, err
	}
	tr := s.transport()
	p := &pool{key: ec, kid: req.KeyID, team: req.TeamID, tr: tr, client: &http.Client{Transport: tr}, lastUsed: now}
	s.pools[k] = p
	return p, k, nil
}

// drop retires p, if it is still the pool for k.
func (s *Sender) drop(k poolKey, p *pool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pools[k] == p {
		delete(s.pools, k)
		p.tr.CloseIdleConnections()
		s.retired = append(s.retired, p.tr)
	}
}

// sweep closes pools idle for IdleTimeout, and what is left of retired
// ones. Called under s.mu.
func (s *Sender) sweep(now time.Time) {
	s.lastSweep = now
	for k, p := range s.pools {
		if now.Sub(p.lastUsed) >= IdleTimeout {
			p.tr.CloseIdleConnections()
			delete(s.pools, k)
		}
	}
	for _, tr := range s.retired {
		tr.CloseIdleConnections()
	}
	s.retired = nil
}

// Pools is how many pools are open, for metrics and tests.
func (s *Sender) Pools() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pools)
}

// bearer is the pool's token, made again once it is TokenTTL old.
func (p *pool) bearer(now time.Time) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.token != "" && !now.Before(p.issued) && now.Sub(p.issued) < TokenTTL {
		return p.token, nil
	}
	t, err := signToken(p.key, p.kid, p.team, now)
	if err != nil {
		return "", err
	}
	p.token, p.issued = t, now
	return t, nil
}

// transport is one pool's: the egress policy on every dial (as
// egress.Transport, the HTTPS op's, has it), HTTP/2 only, a PING when a
// connection is quiet, and connections kept for IdleTimeout. No otelhttp:
// the URL's path is a device token.
func (s *Sender) transport() *http.Transport {
	tr := egress.Transport(deniedGuard{s.cfg.Guard})
	tr.Proxy = nil
	tr.DisableCompression = true
	tr.IdleConnTimeout = IdleTimeout
	tr.TLSHandshakeTimeout = s.cfg.Timeout
	tr.ResponseHeaderTimeout = s.cfg.Timeout
	tr.MaxResponseHeaderBytes = 64 << 10
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if s.cfg.TLSConfig != nil {
		tc = s.cfg.TLSConfig.Clone()
		if tc.MinVersion < tls.VersionTLS12 {
			tc.MinVersion = tls.VersionTLS12
		}
	}
	tr.TLSClientConfig = tc
	var protos http.Protocols
	protos.SetHTTP2(true)
	tr.Protocols = &protos
	tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: pingAfter, PingTimeout: pingTimeout}
	return tr
}

// errDenied is a dial the egress policy refused. The policy's own error
// names the address, which an op's answer never does.
var errDenied = errors.New("apns: the egress policy refused the address")

type deniedGuard struct{ g egress.Guard }

func (d deniedGuard) CheckAddr(network, address string) error {
	if d.g == nil {
		return nil
	}
	if d.g.CheckAddr(network, address) != nil {
		return errDenied
	}
	return nil
}

func (d deniedGuard) Name() string {
	if d.g == nil {
		return "open"
	}
	return d.g.Name()
}

// classify turns a failed request into the op's error, never naming an
// address.
func classify(ctx context.Context, err error) *Error {
	var ne net.Error
	switch {
	case errors.Is(err, errDenied):
		return Errorf(CodeUnreachable, "the egress policy refused Apple's address")
	case errors.Is(err, context.DeadlineExceeded), ctx.Err() != nil, errors.As(err, &ne) && ne.Timeout():
		return Errorf(CodeTimeout, "Apple did not answer in time")
	}
	return Errorf(CodeUnreachable, "the connection to Apple failed")
}
