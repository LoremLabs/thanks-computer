// Package edgecache is a Caddy HTTP handler, `edge_cache`: a cache on local
// disk for answers that say they are public.
//
// It keeps an answer only on the author's explicit word. Cache-Control must
// say `public` or `immutable`, take neither back (`private`, `no-store`,
// `no-cache`) and state a lifetime (`s-maxage`, else `max-age`). An answer
// with no Cache-Control is never kept: there is no default lifetime.
//
// An entry is keyed by the scheme, the hostname, the request target as the
// client sent it (path and query), and the values of the request headers
// the answer's Vary names.
//
// Nothing is held in memory: an answer streams to the client as it always
// did, with a copy going to a file, and a hit is served from that file.
package edgecache

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/dustin/go-humanize"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
)

func init() {
	caddy.RegisterModule(&Handler{})
	httpcaddyfile.RegisterHandlerDirective("edge_cache", parseCaddyfile)
	// Inside `encode`: what is kept is the upstream's own answer, one copy,
	// and `encode` compresses a hit for each client as it does a miss.
	// Outside it would be one copy per Accept-Encoding with no compression
	// on a hit, but `encode` leaves `Vary: Accept-Encoding` off an answer
	// to a client that accepts no encoding, so that client's plain copy
	// would then be served to every client after it.
	//
	// That is also after `header`, so a header a site adds is added to a
	// hit as well, and after the auth directives.
	httpcaddyfile.RegisterDirectiveOrder("edge_cache", httpcaddyfile.After, "encode")
}

// Defaults for what a config leaves out.
const (
	defaultMaxSize    = 1 << 30
	defaultMaxObject  = 32 << 20
	defaultMaxTTL     = time.Hour
	defaultMaxEntries = 20000
	defaultName       = "txco-edge"
)

// Handler is the `edge_cache` HTTP handler.
//
//	edge_cache {
//		dir         /var/cache/txco-edge
//		max_size    1GiB
//		max_object  32MiB
//		max_ttl     1h
//		max_entries 20000
//	}
type Handler struct {
	// Dir is the cache's directory, an absolute path. The handler empties
	// it when it starts, and refuses one that holds anything but a cache.
	// Handlers that name the same directory share one cache.
	Dir string `json:"dir,omitempty"`
	// MaxSize is the most bytes kept on disk; past it the least recently
	// used answers go. Default 1 GiB.
	MaxSize int64 `json:"max_size,omitempty"`
	// MaxObject is the largest answer kept. A larger one passes through.
	// Default 32 MiB.
	MaxObject int64 `json:"max_object,omitempty"`
	// MaxTTL is the longest an answer is served for, whatever its max-age
	// says. Default 1h.
	MaxTTL caddy.Duration `json:"max_ttl,omitempty"`
	// MaxEntries is the most answers kept, which bounds the index in
	// memory. Default 20000.
	MaxEntries int `json:"max_entries,omitempty"`
	// Name is the cache's name in the Cache-Status header. Default
	// "txco-edge".
	Name string `json:"name,omitempty"`

	logger   *zap.Logger
	metrics  *metrics
	store    *store
	released bool
	now      func() time.Time
}

// stores holds one store per directory, so handlers that share a directory
// share a cache, and a config reload keeps it.
var stores = caddy.NewUsagePool()

// CaddyModule returns the Caddy module information.
func (*Handler) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers.edge_cache",
		New: func() caddy.Module { return new(Handler) },
	}
}

// Provision sets up the module.
func (h *Handler) Provision(ctx caddy.Context) error {
	h.logger = ctx.Logger(h)
	h.metrics = newMetrics(ctx.GetMetricsRegistry())
	if h.now == nil {
		h.now = time.Now
	}
	if h.MaxSize == 0 {
		h.MaxSize = defaultMaxSize
	}
	if h.MaxObject == 0 {
		h.MaxObject = defaultMaxObject
	}
	if h.MaxTTL == 0 {
		h.MaxTTL = caddy.Duration(defaultMaxTTL)
	}
	if h.MaxEntries == 0 {
		h.MaxEntries = defaultMaxEntries
	}
	if h.Name == "" {
		h.Name = defaultName
	}
	switch {
	case h.Dir == "":
		return errors.New("edge_cache: no dir")
	case !filepath.IsAbs(h.Dir):
		return fmt.Errorf("edge_cache: dir %q is not an absolute path", h.Dir)
	case h.MaxSize < 0 || h.MaxObject < 0 || h.MaxTTL < 0 || h.MaxEntries < 0:
		return errors.New("edge_cache: a limit is negative")
	case h.MaxObject > h.MaxSize:
		return errors.New("edge_cache: max_object is larger than max_size")
	}
	h.Dir = filepath.Clean(h.Dir)
	v, _, err := stores.LoadOrNew(h.Dir, func() (caddy.Destructor, error) { return openStore(h.Dir) })
	if err != nil {
		return fmt.Errorf("edge_cache: %w", err)
	}
	h.store = v.(*store)
	h.store.limits(h.MaxSize, h.MaxEntries)
	h.gauge()
	return nil
}

// Cleanup lets go of the store. The last handler to do so stops it.
func (h *Handler) Cleanup() error {
	if h.store == nil || h.released {
		return nil
	}
	// The store itself is left in place: a request still in flight may be
	// using it.
	h.released = true
	_, err := stores.Delete(h.Dir)
	return err
}

// diskTrouble logs that the disk refused an answer, once a minute at most:
// a full disk refuses every one.
func (h *Handler) diskTrouble(msg string, err error) {
	now := time.Now().Unix()
	if last := lastDiskTrouble.Load(); now-last < 60 || !lastDiskTrouble.CompareAndSwap(last, now) {
		return
	}
	h.logger.Warn(msg, zap.Error(err))
}

var lastDiskTrouble atomic.Int64

func (h *Handler) gauge() {
	entries, bytes := h.store.stats()
	h.metrics.entries.Set(float64(entries))
	h.metrics.bytes.Set(float64(bytes))
}

// ServeHTTP answers from the cache when it holds the answer, and otherwise
// passes the request on, keeping what comes back if that may be kept.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	if !lookupable(r) {
		return next.ServeHTTP(w, r)
	}
	wish := requestWish(r)
	if wish == reqBypass {
		return next.ServeHTTP(w, r)
	}
	scheme, host, target := schemeOf(r), hostOf(r), targetOf(r)
	now := h.now()

	why := "request" // the client asked for the upstream's own answer
	if wish == reqUse {
		var found *hit
		if found, why = h.store.open(scheme, host, target, r, now); found != nil {
			defer found.Close()
			h.metrics.lookups.WithLabelValues("hit").Inc()
			h.serve(w, r, found, now)
			return nil
		}
	}
	h.metrics.lookups.WithLabelValues(why).Inc()
	status := h.Name + "; fwd=" + why

	f := &fill{
		ResponseWriterWrapper: &caddyhttp.ResponseWriterWrapper{ResponseWriter: w},
		h:                     h,
		status:                status,
		meta:                  meta{Scheme: scheme, Host: host, Target: target, Stored: now},
		req:                   r,
		// Only a whole answer to a GET fills the cache. A HEAD or a range
		// is the upstream's to answer, and what it answers is not kept.
		passing: r.Method != http.MethodGet || r.Header.Get("Range") != "",
	}
	// A panic (reverse_proxy aborts a cut-off answer with one) or an error
	// leaves the entry unwritten: only a return without either keeps it.
	defer f.discard()
	if err := next.ServeHTTP(f, r); err != nil {
		return err
	}
	f.keep()
	return nil
}

// serve answers a request from a stored answer. The standard library does
// ranges, conditional requests and HEAD.
func (h *Handler) serve(w http.ResponseWriter, r *http.Request, found *hit, now time.Time) {
	hdr := w.Header()
	for name, vals := range found.meta.Header {
		hdr[name] = slices.Clone(vals)
	}
	if _, ok := hdr["Content-Type"]; !ok {
		hdr["Content-Type"] = nil // the upstream sent none: do not guess one
	}
	age := found.meta.Age + int64(now.Sub(found.meta.Stored)/time.Second)
	hdr.Set("Age", strconv.FormatInt(max(age, 0), 10))
	left := int64(found.meta.Expires.Sub(now) / time.Second)
	hdr.Set("Cache-Status", h.Name+"; hit; ttl="+strconv.FormatInt(left, 10))
	hdr.Set(xCache, "HIT")
	var modified time.Time
	if lm := hdr.Get("Last-Modified"); lm != "" {
		modified, _ = http.ParseTime(lm)
	}
	http.ServeContent(w, r, "", modified, found.body)
}

// xCache is the short form of Cache-Status that CDNs made the habit: HIT
// when the answer came from the cache, MISS when the request was looked up
// and went to the upstream. Cache-Status says why.
const xCache = "X-Cache"

// notStored are the headers of an answer that are not kept with it: the
// connection's own, and the ones a hit sets for itself.
var notStored = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
	"Content-Length", "Age", "Cache-Status", xCache,
}

// fill is the writer an answer passes through on its way to the client. It
// changes nothing the client sees but the Cache-Status and X-Cache headers; when the
// answer may be kept, a copy of the body goes to a file as well.
type fill struct {
	*caddyhttp.ResponseWriterWrapper
	h      *Handler
	req    *http.Request
	status string // Cache-Status so far

	passing  bool // the answer is only marked, never kept
	decided  bool
	tmp      *os.File // nil: not keeping
	meta     meta
	vary     []string
	declared int64 // Content-Length, -1 when there is none
	n        int64
}

// WriteHeader decides, from the status and headers, whether to keep the
// answer.
func (f *fill) WriteHeader(code int) {
	if f.decided || (code >= 100 && code < 200 && code != http.StatusSwitchingProtocols) {
		f.ResponseWriterWrapper.WriteHeader(code)
		return
	}
	f.decided = true
	hdr := f.Header()
	if f.passing {
		hdr.Add("Cache-Status", f.status)
		hdr.Set(xCache, "MISS")
		f.ResponseWriterWrapper.WriteHeader(code)
		return
	}
	p, why := storable(code, hdr, f.h.MaxObject, time.Duration(f.h.MaxTTL))
	if why == "" {
		tmp, err := f.h.store.begin()
		if err != nil {
			why = "disk"
			f.h.diskTrouble("could not open a file for an answer; not keeping it", err)
		} else {
			f.tmp = tmp
		}
	}
	if why != "" {
		f.h.metrics.skipped.WithLabelValues(why).Inc()
		hdr.Add("Cache-Status", f.status+"; detail="+why)
		hdr.Set(xCache, "MISS")
		f.ResponseWriterWrapper.WriteHeader(code)
		return
	}
	f.vary = p.vary
	f.meta.Vary = varyValues(p.vary, f.req)
	f.meta.Expires = f.meta.Stored.Add(p.ttl)
	f.meta.Age = int64(p.age / time.Second)
	f.meta.Header = hdr.Clone()
	for _, line := range hdr.Values("Connection") {
		for _, name := range strings.Split(line, ",") {
			f.meta.Header.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range notStored {
		f.meta.Header.Del(name)
	}
	f.declared = -1
	if n, err := strconv.ParseInt(hdr.Get("Content-Length"), 10, 64); err == nil {
		f.declared = n
	}
	hdr.Add("Cache-Status", f.status+"; stored")
	hdr.Set(xCache, "MISS")
	f.ResponseWriterWrapper.WriteHeader(code)
}

// Write sends to the client first, and copies what the client was sent.
func (f *fill) Write(p []byte) (int, error) {
	if !f.decided {
		f.WriteHeader(http.StatusOK)
	}
	n, err := f.ResponseWriterWrapper.Write(p)
	if f.tmp != nil && n > 0 {
		f.n += int64(n)
		if f.n > f.h.MaxObject {
			f.drop("too-large")
		} else if _, werr := f.tmp.Write(p[:n]); werr != nil {
			f.h.diskTrouble("could not write an answer to disk; not keeping it", werr)
			f.drop("disk")
		}
	}
	return n, err
}

// ReadFrom keeps a copy (an upstream's body handed over with io.Copy) from
// going around Write.
func (f *fill) ReadFrom(r io.Reader) (int64, error) {
	if !f.decided {
		f.WriteHeader(http.StatusOK)
	}
	if f.tmp == nil {
		return f.ResponseWriterWrapper.ReadFrom(r)
	}
	return io.Copy(struct{ io.Writer }{f}, r)
}

// drop stops keeping the answer. The client's stream is not touched.
func (f *fill) drop(why string) {
	if f.tmp == nil {
		return
	}
	f.h.store.abandon(f.tmp)
	f.tmp = nil
	f.h.metrics.skipped.WithLabelValues(why).Inc()
}

// keep stores the answer, if its body arrived whole.
func (f *fill) keep() {
	if f.tmp == nil {
		return
	}
	if f.declared >= 0 && f.n != f.declared {
		f.drop("incomplete")
		return
	}
	tmp := f.tmp
	f.tmp = nil
	f.meta.Size = f.n
	if f.h.store.commit(tmp, &f.meta, f.vary) {
		f.h.metrics.stored.Inc()
	} else {
		f.h.metrics.skipped.WithLabelValues("disk").Inc()
	}
	f.h.gauge()
}

// discard runs when the handler chain is done, however it ended: a body
// still being kept then was cut off.
func (f *fill) discard() {
	f.drop("incomplete")
}

// metrics are the handler's counters.
type metrics struct {
	lookups *prometheus.CounterVec
	stored  prometheus.Counter
	skipped *prometheus.CounterVec
	entries prometheus.Gauge
	bytes   prometheus.Gauge
}

func newMetrics(reg *prometheus.Registry) *metrics {
	const ns, sub = "caddy", "http_edge_cache"
	m := &metrics{
		lookups: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Subsystem: sub,
			Name: "lookups_total", Help: "Requests looked up, by result: hit, uri-miss, vary-miss, stale, request."}, []string{"result"}),
		stored: prometheus.NewCounter(prometheus.CounterOpts{Namespace: ns, Subsystem: sub,
			Name: "stored_total", Help: "Answers kept."}),
		skipped: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Subsystem: sub,
			Name: "skipped_total", Help: "Answers to a looked-up request that were not kept, by why."}, []string{"why"}),
		entries: prometheus.NewGauge(prometheus.GaugeOpts{Namespace: ns, Subsystem: sub,
			Name: "entries", Help: "Answers held now."}),
		bytes: prometheus.NewGauge(prometheus.GaugeOpts{Namespace: ns, Subsystem: sub,
			Name: "bytes", Help: "Bytes on disk now."}),
	}
	if reg == nil {
		return m
	}
	m.lookups = registered(reg, m.lookups)
	m.stored = registered(reg, m.stored)
	m.skipped = registered(reg, m.skipped)
	m.entries = registered(reg, m.entries)
	m.bytes = registered(reg, m.bytes)
	return m
}

// registered registers a collector, or returns the one already registered
// under its name: several handlers in one config share their counters.
func registered[C prometheus.Collector](reg *prometheus.Registry, c C) C {
	if err := reg.Register(c); err != nil {
		var are prometheus.AlreadyRegisteredError
		if errors.As(err, &are) {
			if existing, ok := are.ExistingCollector.(C); ok {
				return existing
			}
		}
	}
	return c
}

// parseCaddyfile sets up the handler from Caddyfile tokens.
func parseCaddyfile(hc httpcaddyfile.Helper) (caddyhttp.MiddlewareHandler, error) {
	h := new(Handler)
	if err := h.UnmarshalCaddyfile(hc.Dispenser); err != nil {
		return nil, err
	}
	return h, nil
}

// UnmarshalCaddyfile reads the directive. Syntax:
//
//	edge_cache [<matcher>] {
//		dir         <absolute path>
//		max_size    <size>
//		max_object  <size>
//		max_ttl     <duration>
//		max_entries <count>
//		name        <name>
//	}
func (h *Handler) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	d.Next() // the directive's name
	if d.NextArg() {
		return d.ArgErr()
	}
	for nesting := d.Nesting(); d.NextBlock(nesting); {
		opt := d.Val()
		if !d.NextArg() {
			return d.ArgErr()
		}
		val := d.Val()
		if d.NextArg() {
			return d.ArgErr()
		}
		switch opt {
		case "dir":
			h.Dir = val
		case "name":
			h.Name = val
		case "max_size", "max_object":
			n, err := humanize.ParseBytes(val)
			if err != nil || n == 0 || n > 1<<62 {
				return d.Errf("edge_cache: %s %q is not a size", opt, val)
			}
			if opt == "max_size" {
				h.MaxSize = int64(n)
			} else {
				h.MaxObject = int64(n)
			}
		case "max_ttl":
			dur, err := caddy.ParseDuration(val)
			if err != nil || dur <= 0 {
				return d.Errf("edge_cache: max_ttl %q is not a positive duration", val)
			}
			h.MaxTTL = caddy.Duration(dur)
		case "max_entries":
			n, err := strconv.Atoi(val)
			if err != nil || n <= 0 {
				return d.Errf("edge_cache: max_entries %q is not a count", val)
			}
			h.MaxEntries = n
		default:
			return d.Errf("edge_cache: unknown option %q", opt)
		}
	}
	return nil
}

// Interface guards
var (
	_ caddy.Provisioner           = (*Handler)(nil)
	_ caddy.CleanerUpper          = (*Handler)(nil)
	_ caddyfile.Unmarshaler       = (*Handler)(nil)
	_ caddyhttp.MiddlewareHandler = (*Handler)(nil)
	_ io.ReaderFrom               = (*fill)(nil)
)
