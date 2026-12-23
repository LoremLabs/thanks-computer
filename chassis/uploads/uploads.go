// Package uploads keeps files a client puts for others to open by a link,
// for a while: an image shown in a chat, say (the irc personality's
// UPLOAD). The bytes never pass through the chassis. A Store signs a URL
// the client puts them to, and, each time the link is opened, another a
// browser gets them from. The chassis keeps a record of each upload, by a
// hash of the token its link ends in, for as long as the link lasts: when
// the record goes, by its time or by Delete, the link answers gone.
//
// The link itself is the stack's to make: a prefix it chooses, on a host
// whose web rules answer it with the txco://upload/open op, and the token.
package uploads

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/kv"
)

const (
	// PutFor is how long a client has to put an upload's bytes.
	PutFor = 10 * time.Minute
	// GetFor is how long the URL an opened link sends a browser to lasts.
	GetFor = 5 * time.Minute
)

// Types are the media types an upload may be: images a browser shows,
// and nothing that can carry script (no SVG).
var Types = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

var (
	ErrType     = errors.New("uploads: not a type that is taken")
	ErrTooLarge = errors.New("uploads: larger than an upload may be")
	ErrLimit    = errors.New("uploads: the account's uploads for the day are used up")
)

// Store keeps uploads' bytes, under keys the chassis chooses.
type Store interface {
	// Put makes a place for size bytes of type typ under key, and returns
	// the URL to PUT them to, for ttl. A PUT of another size or type
	// should fail.
	Put(ctx context.Context, key string, size int64, typ string, ttl time.Duration) (string, error)
	// Get returns a URL that serves the bytes under key, as typ, for ttl.
	Get(ctx context.Context, key, typ string, ttl time.Duration) (string, error)
	// Delete deletes what is under key. Nothing there is no error.
	Delete(ctx context.Context, key string) error
}

// StoreConfig is what a registered store is opened with.
type StoreConfig struct {
	Logger *zap.Logger
}

var (
	storesMu sync.Mutex
	stores   = map[string]func(StoreConfig) (Store, error){}
)

// Register makes a store backend available by name (--irc-uploads), as a
// build that has one does in an init.
func Register(name string, open func(StoreConfig) (Store, error)) {
	storesMu.Lock()
	defer storesMu.Unlock()
	stores[name] = open
}

// Open opens the store registered as name.
func Open(name string, cfg StoreConfig) (Store, error) {
	storesMu.Lock()
	open := stores[name]
	var known []string
	for n := range stores {
		known = append(known, n)
	}
	storesMu.Unlock()
	if open == nil {
		sort.Strings(known)
		return nil, fmt.Errorf("uploads: no store %q is registered (known: %s, and disk)", name, strings.Join(known, ", "))
	}
	if cfg.Logger == nil {
		cfg.Logger = zap.NewNop()
	}
	return open(cfg)
}

// Limits are what an account may upload. A day is a UTC day.
type Limits struct {
	Max         int64         // bytes in one upload
	PerDay      int64         // uploads a day; < 0 any number
	BytesPerDay int64         // bytes a day; < 0 any number
	TTL         time.Duration // how long a link lasts
}

// Record is what is kept of an upload, while its link lasts.
type Record struct {
	Account string `json:"account"`
	Target  string `json:"target,omitempty"` // where it was for, as the caller names it
	Type    string `json:"type"`
	Size    int64  `json:"size"`
	Key     string `json:"key"`  // the store's
	Link    string `json:"link"` // its link: the prefix it was made with, and its token
	Created int64  `json:"created"`
	Until   int64  `json:"until"` // Unix seconds, when the link stops
}

// Uploads is a node's uploads: the store, and the records in the
// chassis's own KV namespace ns, which no rule can read.
type Uploads struct {
	store Store
	kv    *kv.KV
	ns    string
	lim   Limits
	log   *zap.Logger
	now   func() time.Time
}

// New keeps uploads in store, with their records in kv under ns.
func New(store Store, kv *kv.KV, ns string, lim Limits, log *zap.Logger) *Uploads {
	if log == nil {
		log = zap.NewNop()
	}
	return &Uploads{store: store, kv: kv, ns: ns, lim: lim, log: log, now: time.Now}
}

// Limits are the limits it keeps to.
func (u *Uploads) Limits() Limits { return u.lim }

// token is what a link ends in: 128 bits in lowercase base32.
var token = regexp.MustCompile(`^[a-z2-7]{26}$`)

func newToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)), nil
}

func recordKey(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return "upload." + hex.EncodeToString(sum[:])
}

// TokenOf is the token a link ends in, if its last path segment is one.
func TokenOf(link string) (string, bool) {
	p, err := url.Parse(link)
	if err != nil {
		return "", false
	}
	path := strings.TrimRight(p.Path, "/")
	tok := path[strings.LastIndexByte(path, '/')+1:]
	return tok, token.MatchString(tok)
}

// LinkPrefix reports whether p may begin a link: https, or http to this
// machine, for a development server; ending in / or =, before the token.
func LinkPrefix(p string) bool {
	u, err := url.Parse(p)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || len(p) > 200 {
		return false
	}
	if !strings.HasSuffix(p, "/") && !strings.HasSuffix(p, "=") {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		h := u.Hostname()
		return h == "localhost" || strings.HasSuffix(h, ".localhost") || h == "127.0.0.1" || h == "::1"
	}
	return false
}

// Begin makes an upload of r.Type and r.Size for r.Account, whose link
// is prefix and a new token: it counts it against the account's day,
// makes its place in the store, and keeps its record. It returns the
// record, filled in, and the URL to put the bytes to.
func (u *Uploads) Begin(ctx context.Context, tenant, prefix string, r Record) (Record, string, error) {
	switch {
	case !Types[r.Type]:
		return Record{}, "", ErrType
	case r.Size <= 0 || r.Size > u.lim.Max:
		return Record{}, "", ErrTooLarge
	case !LinkPrefix(prefix):
		return Record{}, "", errors.New("uploads: the link's prefix must be https://…/, or http:// to this machine")
	}
	refund, err := u.spend(ctx, tenant, r.Account, r.Size)
	if err != nil {
		return Record{}, "", err
	}
	fail := func(err error) (Record, string, error) {
		refund()
		return Record{}, "", err
	}
	tok, err := newToken()
	if err != nil {
		return fail(err)
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fail(err)
	}
	// Its own key, not the token: what the store holds names no link.
	r.Key = tenant + "/" + hex.EncodeToString(b[:])
	now := u.now()
	r.Link = prefix + tok
	r.Created, r.Until = now.Unix(), now.Add(u.lim.TTL).Unix()
	put, err := u.store.Put(ctx, r.Key, r.Size, r.Type, PutFor)
	if err != nil {
		return fail(err)
	}
	raw, _ := json.Marshal(r)
	if err := u.kv.Set(ctx, tenant, u.ns, recordKey(tok), raw, u.lim.TTL); err != nil {
		u.drop(r.Key)
		return fail(err)
	}
	return r, put, nil
}

// spend counts an upload of size bytes against account's day, and
// returns what takes it back. ErrLimit: there was no room for it.
func (u *Uploads) spend(ctx context.Context, tenant, account string, size int64) (func(), error) {
	day := fmt.Sprintf("%d", u.now().UTC().Unix()/86400)
	nKey, bKey := "upload-day."+account+"."+day, "upload-bytes."+account+"."+day
	const keep = 25 * time.Hour
	back := context.WithoutCancel(ctx)
	n, err := u.kv.Incr(ctx, tenant, u.ns, nKey, 1, keep)
	if err != nil {
		return nil, err
	}
	if u.lim.PerDay >= 0 && n > u.lim.PerDay {
		_, _ = u.kv.Incr(back, tenant, u.ns, nKey, -1, keep)
		return nil, ErrLimit
	}
	bytes, err := u.kv.Incr(ctx, tenant, u.ns, bKey, size, keep)
	if err != nil {
		_, _ = u.kv.Incr(back, tenant, u.ns, nKey, -1, keep)
		return nil, err
	}
	refund := func() {
		_, _ = u.kv.Incr(back, tenant, u.ns, nKey, -1, keep)
		_, _ = u.kv.Incr(back, tenant, u.ns, bKey, -size, keep)
	}
	if u.lim.BytesPerDay >= 0 && bytes > u.lim.BytesPerDay {
		refund()
		return nil, ErrLimit
	}
	return refund, nil
}

// lookup is the record of the upload tok is the token of, while its link
// lasts.
func (u *Uploads) lookup(ctx context.Context, tenant, tok string) (Record, bool, error) {
	if !token.MatchString(tok) {
		return Record{}, false, nil
	}
	raw, found, err := u.kv.Get(ctx, tenant, u.ns, recordKey(tok))
	if err != nil || !found {
		return Record{}, false, err
	}
	var r Record
	if json.Unmarshal(raw, &r) != nil || r.Key == "" || u.now().Unix() >= r.Until {
		return Record{}, false, nil
	}
	return r, true, nil
}

// ForLink is the record of the upload link is the link of: exactly, so
// that the same token after another host or path is no upload's.
func (u *Uploads) ForLink(ctx context.Context, tenant, link string) (Record, bool, error) {
	tok, ok := TokenOf(link)
	if !ok {
		return Record{}, false, nil
	}
	r, found, err := u.lookup(ctx, tenant, tok)
	if err != nil || !found || r.Link != link {
		return Record{}, false, err
	}
	return r, true, nil
}

// Open is where the upload tok is the token of may be fetched from, for
// GetFor; ok is false when there is no such upload, or it has gone.
func (u *Uploads) Open(ctx context.Context, tenant, tok string) (string, bool, error) {
	r, found, err := u.lookup(ctx, tenant, tok)
	if err != nil || !found {
		return "", false, err
	}
	get, err := u.store.Get(ctx, r.Key, r.Type, GetFor)
	if errors.Is(err, ErrNotPut) {
		return "", false, nil // its bytes never came: as good as gone
	}
	if err != nil {
		return "", false, err
	}
	return get, true, nil
}

// Delete deletes the upload link is the link of, if account made it: its
// record first, which ends the link, then its bytes. It reports whether
// there was one to delete.
func (u *Uploads) Delete(ctx context.Context, tenant, link, account string) (bool, error) {
	r, found, err := u.ForLink(ctx, tenant, link)
	if err != nil || !found || r.Account != account {
		return false, err
	}
	tok, _ := TokenOf(link)
	if err := u.kv.Delete(ctx, tenant, u.ns, recordKey(tok)); err != nil {
		return false, err
	}
	u.drop(r.Key)
	return true, nil
}

// drop deletes key's bytes. A store that fails leaves them to its own
// expiry; the link is already gone.
func (u *Uploads) drop(key string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := u.store.Delete(ctx, key); err != nil {
		u.log.Warn("uploads: an upload's bytes not deleted", zap.Error(err))
	}
}
