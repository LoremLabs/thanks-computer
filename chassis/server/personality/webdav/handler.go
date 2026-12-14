package webdav

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-webdav"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/authn"
	chdrive "github.com/loremlabs/thanks-computer/chassis/drive"
	"github.com/loremlabs/thanks-computer/chassis/server/ingress"
)

// principal is the authenticated account on a request's context, with the
// one collection it sees.
type principal struct {
	tenant   string
	username string
	acct     chdrive.Account
	coll     chdrive.Collection
	clientIP string
	// who is the principal the credential signed in as.
	who authn.Authenticated
	// readOnly: the credential holds drive:<collection>:read and not
	// drive:<collection>:login, so it may list and fetch and nothing else
	// (ServeHTTP refuses every other method with 403).
	readOnly bool
	// prefix is the mount prefix this REQUEST used — the bare one, or the
	// one that names the collection (mountPrefix). Every rel/href on the
	// request reads it, so a session's URLs stay in the form the client
	// mounted with. A request for the drive as it was at a time
	// (snapshot.go) has that time's folder at its end.
	prefix string
	// at is the time a request reads the drive as of: zero for the drive
	// as it is. Set for a read below `.snapshot/<time>`, and for nothing
	// else: every read of the store then goes through its as-of form.
	at time.Time
}

type ctxKeyPrincipal struct{}

func principalFrom(ctx context.Context) (principal, bool) {
	p, ok := ctx.Value(ctxKeyPrincipal{}).(principal)
	return p, ok
}

// ServeHTTP is the whole request flow. Every branch is answered from the
// store, here or by the WebDAV library over fs.go; none touches the bus.
func (c *Controller) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !c.Enabled() {
		http.NotFound(w, r)
		return
	}
	// 1. Hostname → tenant: the routing every web request uses. A
	// transient resolver failure is an honest 503, never a 404.
	tenant, ok, err := c.resolveHost(r.Host)
	if err != nil {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "routing temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	// 2. OPTIONS is answered before authentication: it names no resource
	// and carries no credential, and macOS Finder / Windows send it first
	// to learn the DAV class. The library would advertise class 1 and 3
	// only; Finder mounts a class-1 server read-only, so this head says
	// 1, 2, 3 and lists LOCK/UNLOCK, which lock.go answers.
	if r.Method == http.MethodOptions {
		w.Header().Set("DAV", "1, 2, 3")
		w.Header().Set("Allow", "OPTIONS, GET, HEAD, PUT, DELETE, PROPFIND, PROPPATCH, MKCOL, COPY, MOVE, LOCK, UNLOCK")
		w.Header().Set("MS-Author-Via", "DAV")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		return
	}
	// 3. Everything else is Basic-authenticated over TLS.
	pr, ok := c.authenticate(w, r, tenant)
	if !ok {
		return
	}
	// The drive as it was (snapshot.go). Judged here, before the method
	// switch, because PUT and LOCK never reach the fs: nothing under
	// `.snapshot` is changed by anyone, and a read below `.snapshot/<time>`
	// becomes a read of the drive at that time.
	if sr := c.snapshotOf(pr, r.URL.Path); sr.under {
		// Asking for a time: `mkdir .snapshot/<time>`. It makes nothing,
		// so a credential that only reads may ask too, and it is answered
		// here, before that credential's other methods are refused.
		if r.Method == "MKCOL" && sr.exact {
			c.servePin(w, r, pr, sr)
			return
		}
		if !readMethod(r.Method) {
			http.Error(w, errSnapshotReadOnly.Error(), http.StatusForbidden)
			return
		}
		if sr.name != "" {
			if !sr.ok || sr.prefix == "" {
				http.Error(w, errSnapshotName.Error(), http.StatusNotFound)
				return
			}
			pr.at, pr.prefix = sr.at, sr.prefix
			c.touchPin(r.Context(), pr.coll.ID, sr.name)
		}
	}
	// A read-only credential lists and fetches. Everything else is refused
	// here, before any handler: 403 and not 401, because the password is
	// right and asking for it again would only make a client prompt.
	if pr.readOnly && !readMethod(r.Method) {
		http.Error(w, "this password can only read", http.StatusForbidden)
		return
	}
	ctx := context.WithValue(r.Context(), ctxKeyPrincipal{}, pr)
	r = r.WithContext(ctx)
	// 4. What the library cannot do at v0.7.0, answered here.
	switch r.Method {
	case "LOCK":
		c.serveLock(w, r, pr)
		return
	case "UNLOCK":
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPut:
		c.servePut(w, r, pr)
		return
	case http.MethodGet, http.MethodHead:
		// Escape the web listener's global write timeout for a large body:
		// budget the deadline from the file's size before the library
		// streams it.
		if t, err := c.resolve(ctx, pr, r.URL.Path); err == nil {
			if res, found, err := c.statFor(ctx, pr, t); err == nil && found && !res.IsDir() {
				_ = http.NewResponseController(w).SetWriteDeadline(c.now().Add(bodyBudget(res.Size)))
			}
		}
	case "PROPFIND":
		// RFC 4918 lets a server refuse Depth: infinity (it is the whole
		// tree in one response); an absent Depth means infinity, which a
		// bounded server treats as 1.
		switch strings.ToLower(strings.TrimSpace(r.Header.Get("Depth"))) {
		case "":
			r.Header.Set("Depth", "1")
		case "infinity":
			http.Error(w, "propfind-finite-depth", http.StatusForbidden)
			return
		}
		// A PROPFIND body is XML by definition (RFC 4918 §9.1), and the
		// library refuses one that is not labelled so ("unsupported request
		// body"). Some clients label nothing: rclone sends its propfind
		// with no Content-Type at all, and every listing was a 400 (found
		// 2026-12-12, mounting a drive with `rclone mount`). A body with no
		// label is taken for what it must be; one labelled as something
		// else is still the client's mistake and still refused.
		if r.Header.Get("Content-Type") == "" && r.ContentLength != 0 {
			r.Header.Set("Content-Type", "application/xml")
		}
	}
	h := webdav.Handler{FileSystem: &fs{c: c, pr: pr}}
	h.ServeHTTP(w, r)
}

// mountPrefix is the prefix IN FORCE for one request. A drive answers at
// two URLs, and the difference is cosmetic but useful:
//
//	https://host/drive/            the bare mount
//	https://host/drive/paris/      the same collection, named
//
// A client takes the volume's name from the last path segment, so the bare
// form mounts as "drive" on every pony — mount two and you get "drive" and
// "drive 1". The named form mounts as "paris". Both address the same tree;
// which one a request used decides the hrefs it gets back, so a session
// stays self-consistent.
//
// The named form wins when it matches, which means a top-level directory
// with the SAME NAME as the collection is addressed one level down
// (`/drive/paris/paris`) rather than at `/drive/paris`. That is the whole
// cost of the alias, and it is why the segment must equal the collection's
// own name rather than being any leading segment.
func (c *Controller) mountPrefix(coll chdrive.Collection, urlPath string) string {
	named := c.prefix + "/" + coll.Name
	if urlPath == named || strings.HasPrefix(urlPath, named+"/") {
		return named
	}
	return c.prefix
}

// rel strips the mount prefix from a request path; the result is what the
// drive store normalizes ("" is the root).
func (c *Controller) rel(pr principal, p string) string {
	return strings.TrimPrefix(p, pr.prefix)
}

// href is the absolute path a resource is served at, in the same form the
// request used (collections carry a trailing slash, per RFC 4918).
func (c *Controller) href(pr principal, res chdrive.Resource) string {
	if res.Path == "" {
		return pr.prefix + "/"
	}
	if res.IsDir() {
		return pr.prefix + "/" + res.Path + "/"
	}
	return pr.prefix + "/" + res.Path
}

func (c *Controller) resolveHost(host string) (string, bool, error) {
	if c.resolver == nil {
		return "", false, nil
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	t, ok, err := c.resolver.ResolveErr(ingress.RouteKey{Src: "http", Hostname: host})
	if err != nil || !ok {
		return "", ok, err
	}
	return t.Tenant, true, nil
}

// hostOnly strips a port from a Host header value.
func hostOnly(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

// clientIP is the address of the client that sent r: the socket peer, or —
// when that peer is one of --web-trusted-proxies — the client the proxies
// recorded in X-Forwarded-For (edgeproxy.Clients). It keys the per-IP login
// limit and is what the login line reports.
func (c *Controller) clientIP(r *http.Request) string { return c.clients.IP(r) }

func (c *Controller) secure(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// authenticate is Basic auth: TLS first (before a credential is read), the
// account the username names, then the password through the login resolver
// the heads share (chassis/authn — the calendar head's flow), whose scope
// check here is `drive:<collection-id>:login`: the account's collection is
// the principal's grant, and a credential's drive scope can only narrow it.
// Then the account's status, admission, the tenant match, and finally the
// collection itself.
func (c *Controller) authenticate(w http.ResponseWriter, r *http.Request, tenant string) (principal, bool) {
	ip := c.clientIP(r)
	if !c.secure(r) && !c.insecureAuth {
		http.Error(w, "TLS required", http.StatusForbidden)
		return principal{}, false
	}
	user, pass, ok := r.BasicAuth()
	if !ok || user == "" {
		w.Header().Set("WWW-Authenticate", `Basic realm="drive", charset="UTF-8"`)
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return principal{}, false
	}
	// A bare local part completes to the request's host: a mount dialog
	// shows the address's local part as the "user name" and a person types
	// just that, and the head serves the address's own domain. A completed
	// name that names no account fails exactly like any other.
	if !strings.Contains(user, "@") {
		user = user + "@" + hostOnly(r.Host)
	}
	username := chdrive.NormalizeUsername(user)
	deny := func(outcome string) (principal, bool) {
		c.noteLogin(outcome, username, ip)
		w.Header().Set("WWW-Authenticate", `Basic realm="drive", charset="UTF-8"`)
		http.Error(w, "authentication failed", http.StatusUnauthorized)
		return principal{}, false
	}
	tooMany := func() (principal, bool) {
		c.noteLogin("throttled", username, ip)
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many authentication attempts", http.StatusTooManyRequests)
		return principal{}, false
	}
	acct, found, err := c.store.GetAccount(r.Context(), username)
	if err != nil {
		c.pu.Logger.Warn("webdav login lookup failed", zap.String("user", username), zap.String("err", err.Error()))
		http.Error(w, "temporary failure", http.StatusServiceUnavailable)
		return principal{}, false
	}
	if !found {
		if c.auth.Miss(ip, username, pass) == authn.OutcomeThrottled {
			return tooMany()
		}
		return deny("failed")
	}
	// Two scopes open this door: `login`, which may do everything the
	// collection's policy allows, and `read`, which may only list and fetch
	// (a credential handed to a machine that should not be able to change or
	// delete anything: a mount on a worker's own computer). Which one let
	// this credential in is read from its scopes below.
	login := authn.Scope{Domain: "drive", Instance: acct.CollectionID, Action: "login"}
	res := c.auth.Login(r.Context(), authn.Attempt{
		Tenant: acct.Tenant, Username: acct.Username, Password: pass, IP: ip,
		Want: login,
		Or:   []authn.Scope{{Domain: "drive", Instance: acct.CollectionID, Action: "read"}},
	})
	switch res.Outcome {
	case authn.OutcomeOK:
	case authn.OutcomeThrottled:
		return tooMany()
	case authn.OutcomeError:
		c.pu.Logger.Warn("webdav login failed", zap.String("user", username), zap.Error(res.Err))
		http.Error(w, "temporary failure", http.StatusServiceUnavailable)
		return principal{}, false
	default:
		return deny(string(res.Outcome))
	}
	cached := res.Cached
	if acct.Status != chdrive.StatusActive {
		return deny("disabled")
	}
	if c.pu.Admission != nil {
		if d := c.pu.Admission.Decide(acct.Tenant); !d.Admit {
			c.noteLogin("denied", username, ip)
			status := d.Status
			if status == 0 {
				status = http.StatusForbidden
			}
			if d.Retry > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(int(d.Retry.Seconds())))
			}
			http.Error(w, "service unavailable for this account", status)
			return principal{}, false
		}
	}
	if acct.Tenant != tenant {
		// The account exists but not on this hostname's tenant: the same
		// answer as a wrong password, so nothing is learned.
		return deny("wrong_tenant")
	}
	coll, found, err := c.store.GetCollectionByID(r.Context(), acct.CollectionID)
	if err != nil {
		c.pu.Logger.Warn("webdav collection lookup failed", zap.String("user", username), zap.String("err", err.Error()))
		http.Error(w, "temporary failure", http.StatusServiceUnavailable)
		return principal{}, false
	}
	if !found || coll.Tenant != tenant {
		// Bound to a collection that no longer exists: nothing to serve.
		c.noteLogin("no_collection", username, ip)
		http.NotFound(w, r)
		return principal{}, false
	}
	if cached {
		// Every request carries Basic auth, and a mounted drive never stops
		// asking (a PROPFIND keepalive, an app's retried save), so a hit is
		// the same client's next request, not a new login. It is counted;
		// the line is logged once per password check, i.e. once per cache
		// TTL per node. Refusals above log every time.
		c.countLogin("ok")
	} else {
		c.noteLogin("ok", username, ip, res.Who)
	}
	return principal{
		tenant: tenant, username: acct.Username, acct: acct, coll: coll, clientIP: ip, who: res.Who,
		readOnly: !res.Scopes.Cover(login),
		prefix:   c.mountPrefix(coll, r.URL.Path),
	}, true
}

// readMethod reports whether a method only reads: what a credential scoped
// drive:<collection>:read may send. OPTIONS never gets here (it is answered
// before authentication).
func readMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == "PROPFIND"
}

// servePut streams a PUT body into the store. A Content-Length is used
// when the client sends one (a 413 before any byte moves, a deadline sized
// to it); a body without one — macOS Finder streams a dragged file with
// chunked encoding (prod, 2026-09-16: every such PUT was refused with 411
// and the file stayed the empty one the client had created first) — is
// streamed up to the per-file cap, with the cap's deadline. Either way the
// read deadline escapes the listener's global timeout while an abandoned
// stream is still reaped, and the body reader refuses to deliver more than
// allowed.
func (c *Controller) servePut(w http.ResponseWriter, r *http.Request, pr principal) {
	// The collection's policy decides BEFORE a byte is read: a refused write
	// must not spend the upload, and the client must not be left half-sent
	// wondering why.
	// Through a link, the write is the linked collection's: its policy, its
	// quota, its events (links.go). A link itself, or a folder shown on the
	// way to one, takes no bytes.
	t, err := c.resolve(r.Context(), pr, r.URL.Path)
	if err != nil {
		serveStoreError(w, err)
		return
	}
	if t.held(pr) || t.lead(pr) {
		http.Error(w, errLinkHeld.Error(), http.StatusMethodNotAllowed)
		return
	}
	if !c.allows(t, chdrive.VerbWrite) {
		http.Error(w, "forbidden by the collection's policy", http.StatusForbidden)
		return
	}
	size := r.ContentLength
	if size < 0 {
		size = -1
	}
	if size >= 0 && c.maxBytes > 0 && size > c.maxBytes {
		http.Error(w, fmt.Sprintf("file over %d bytes", c.maxBytes), http.StatusRequestEntityTooLarge)
		return
	}
	budget, limit := size, size
	if size < 0 {
		// One byte past the cap, so the store sees the overflow and answers
		// ErrTooLarge (413) itself; the reader is the belt, not the judge.
		budget, limit = c.maxBytes, c.maxBytes+1
	}
	_ = http.NewResponseController(w).SetReadDeadline(c.now().Add(bodyBudget(budget)))
	body := r.Body
	if limit > 0 {
		body = http.MaxBytesReader(w, r.Body, limit)
	}
	ct := r.Header.Get("Content-Type")
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	if ct == "application/octet-stream" {
		ct = "" // the generic default: let the extension decide
	}
	res, err := c.store.Put(r.Context(), t.coll.ID, t.rel, body, size, chdrive.PutOpts{
		IfMatch:     r.Header.Get("If-Match"),
		IfNoneMatch: r.Header.Get("If-None-Match"),
		ContentType: ct,
	})
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, fmt.Sprintf("file over %d bytes", c.maxBytes), http.StatusRequestEntityTooLarge)
			return
		}
		serveStoreError(w, err)
		return
	}
	w.Header().Set("ETag", `"`+res.ETag+`"`)
	if res.Created {
		w.WriteHeader(http.StatusCreated)
	} else {
		w.WriteHeader(http.StatusNoContent)
	}
}

// storeStatus maps a drive error to the WebDAV status it answers with.
func storeStatus(err error) int {
	switch {
	case errors.Is(err, chdrive.ErrNotFound), errors.Is(err, chdrive.ErrNoPast):
		return http.StatusNotFound
	case errors.Is(err, chdrive.ErrNoParent), errors.Is(err, chdrive.ErrNotDirectory):
		return http.StatusConflict
	case errors.Is(err, chdrive.ErrPrecondition), errors.Is(err, chdrive.ErrExists):
		return http.StatusPreconditionFailed
	case errors.Is(err, chdrive.ErrQuota):
		return http.StatusInsufficientStorage
	case errors.Is(err, chdrive.ErrTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, chdrive.ErrIsDirectory), errors.Is(err, chdrive.ErrCycle):
		return http.StatusForbidden
	case errors.Is(err, chdrive.ErrBadPath), errors.Is(err, chdrive.ErrSizeMismatch):
		return http.StatusBadRequest
	}
	return http.StatusServiceUnavailable
}

func serveStoreError(w http.ResponseWriter, err error) {
	code := storeStatus(err)
	msg := err.Error()
	if code == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
		msg = "store temporarily unavailable"
	}
	http.Error(w, msg, code)
}

// statFor, listFor and openFor are the three reads of the store, as of the
// request's time when it has one (snapshot.go).
func (c *Controller) statFor(ctx context.Context, pr principal, t target) (chdrive.Resource, bool, error) {
	if pr.at.IsZero() {
		return c.store.Stat(ctx, t.coll.ID, t.rel)
	}
	return c.store.StatAt(ctx, t.coll.ID, t.rel, pr.at)
}

func (c *Controller) listFor(ctx context.Context, pr principal, t target, recursive bool) ([]chdrive.Resource, error) {
	if pr.at.IsZero() {
		return c.store.List(ctx, t.coll.ID, chdrive.ListOpts{Path: t.rel, Recursive: recursive})
	}
	// One level: the head refuses PROPFIND Depth infinity before this.
	return c.store.ListAt(ctx, t.coll.ID, t.rel, pr.at)
}

func (c *Controller) openFor(ctx context.Context, pr principal, t target) (io.ReadCloser, error) {
	if pr.at.IsZero() {
		rc, _, err := c.store.Open(ctx, t.coll.ID, t.rel)
		return rc, err
	}
	rc, _, err := c.store.OpenAt(ctx, t.coll.ID, t.rel, pr.at)
	return rc, err
}
