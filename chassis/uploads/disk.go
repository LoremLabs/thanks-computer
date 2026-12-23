package uploads

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Path is where the web head takes and serves the uploads a Disk keeps:
// Path + a token.
const Path = "/_txc/upload/"

// ErrNotPut is Get's answer for an upload whose bytes haven't come.
var ErrNotPut = errors.New("uploads: nothing has been put there")

// Disk keeps uploads in a directory on this node's disk, and takes and
// serves them at Path on its web head: for a server on its own (a
// development one). An upload is on the node that made its place, and its
// URLs reach only that node, so a fleet behind one address registers a
// store of its own (Register).
//
// What it holds is kept in memory, and each URL it gives has a token of
// its own, random and unguessable, which is the right to that one use
// until its time runs out. A restart forgets them, and deletes the files.
// Files are deleted after keep, whatever their records say.
type Disk struct {
	dir  string
	base string
	keep time.Duration
	log  *zap.Logger
	now  func() time.Time

	mu     sync.Mutex
	files  map[string]*diskFile // by key
	tokens map[string]diskUse   // by token
}

type diskFile struct {
	name string // in dir
	typ  string
	size int64
	made time.Time
	done bool // its bytes have come
}

type diskUse struct {
	key   string
	put   bool
	until time.Time
}

// NewDisk keeps uploads in dir for keep, with URLs on base
// (scheme://host[:port]), and deletes anything one kept there before.
func NewDisk(dir, base string, keep time.Duration, log *zap.Logger) (*Disk, error) {
	if log == nil {
		log = zap.NewNop()
	}
	if dir == "" {
		return nil, errors.New("uploads: a disk store needs a directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "upload-") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	return &Disk{
		dir: dir, base: strings.TrimRight(base, "/"), keep: keep, log: log, now: time.Now,
		files: map[string]*diskFile{}, tokens: map[string]diskUse{},
	}, nil
}

func randHex() (string, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// Put makes a place for size bytes of typ under key.
func (d *Disk) Put(_ context.Context, key string, size int64, typ string, ttl time.Duration) (string, error) {
	name, err := randHex()
	if err != nil {
		return "", err
	}
	tok, err := randHex()
	if err != nil {
		return "", err
	}
	now := d.now()
	d.mu.Lock()
	gone := d.sweepLocked(now)
	if d.files[key] != nil {
		gone = append(gone, d.forgetLocked(key))
	}
	d.files[key] = &diskFile{name: "upload-" + name, typ: typ, size: size, made: now}
	d.tokens[tok] = diskUse{key: key, put: true, until: now.Add(ttl)}
	d.mu.Unlock()
	d.remove(gone)
	return d.base + Path + tok, nil
}

// Get gives a URL that serves key's bytes, once they have come.
func (d *Disk) Get(_ context.Context, key, _ string, ttl time.Duration) (string, error) {
	tok, err := randHex()
	if err != nil {
		return "", err
	}
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	f := d.files[key]
	if f == nil || !f.done {
		return "", ErrNotPut
	}
	d.tokens[tok] = diskUse{key: key, until: now.Add(ttl)}
	return d.base + Path + tok, nil
}

// Delete deletes key's place, its URLs, and what it holds.
func (d *Disk) Delete(_ context.Context, key string) error {
	d.mu.Lock()
	var gone []string
	if d.files[key] != nil {
		gone = append(gone, d.forgetLocked(key))
	}
	d.mu.Unlock()
	d.remove(gone)
	return nil
}

// sweepLocked forgets the tokens whose time has run out and the files
// kept for keep, and returns the files' names.
func (d *Disk) sweepLocked(now time.Time) []string {
	for t, u := range d.tokens {
		if !now.Before(u.until) {
			delete(d.tokens, t)
		}
	}
	var gone []string
	for k, f := range d.files {
		if !now.Before(f.made.Add(d.keep)) {
			gone = append(gone, d.forgetLocked(k))
		}
	}
	return gone
}

// forgetLocked takes key's place out, with its tokens, and returns its
// file's name.
func (d *Disk) forgetLocked(key string) string {
	f := d.files[key]
	delete(d.files, key)
	for t, u := range d.tokens {
		if u.key == key {
			delete(d.tokens, t)
		}
	}
	return f.name
}

func (d *Disk) remove(names []string) {
	for _, n := range names {
		if err := os.Remove(filepath.Join(d.dir, n)); err != nil && !errors.Is(err, os.ErrNotExist) {
			d.log.Warn("uploads: a file not deleted", zap.Error(err))
		}
	}
}

// use is the place a token is for, if it is a token for that use and
// its time hasn't run out.
func (d *Disk) use(tok string, put bool) (string, diskFile, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	u, ok := d.tokens[tok]
	if !ok || u.put != put || !d.now().Before(u.until) {
		return "", diskFile{}, false
	}
	f := d.files[u.key]
	if f == nil {
		return "", diskFile{}, false
	}
	return u.key, *f, true
}

// ServeHTTP takes a PUT of an upload's bytes, of exactly the size and
// type its place was made for, as a store's signed URL would; and serves
// them to a GET as that type, never as a page: a token's URL answers on
// whatever host the request came to.
func (d *Disk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	tok := strings.TrimPrefix(r.URL.Path, Path)
	switch r.Method {
	case http.MethodPut:
		key, f, ok := d.use(tok, true)
		mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		switch {
		case !ok:
			http.Error(w, "no such place, or its time has run out", http.StatusForbidden)
		case r.ContentLength < 0:
			http.Error(w, "the length is needed", http.StatusLengthRequired)
		case r.ContentLength != f.size:
			http.Error(w, "not the size asked for: "+strconv.FormatInt(f.size, 10), http.StatusForbidden)
		case mt != f.typ:
			http.Error(w, "not the type asked for: "+f.typ, http.StatusForbidden)
		default:
			d.put(w, r, key, f)
		}
	case http.MethodGet, http.MethodHead:
		_, f, ok := d.use(tok, false)
		if !ok || !f.done {
			http.Error(w, "no such upload, or its time has run out", http.StatusForbidden)
			return
		}
		file, err := os.Open(filepath.Join(d.dir, f.name))
		if err != nil {
			http.Error(w, "gone", http.StatusNotFound)
			return
		}
		defer file.Close()
		h := w.Header()
		h.Set("Content-Type", f.typ)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
		h.Set("Content-Disposition", "inline")
		h.Set("Referrer-Policy", "no-referrer")
		http.ServeContent(w, r, "", time.Time{}, file)
	default:
		w.Header().Set("Allow", "GET, HEAD, PUT")
		http.Error(w, "", http.StatusMethodNotAllowed)
	}
}

// put writes the body to a file of its own, and moves it into place once
// it is whole, if its place is still there.
func (d *Disk) put(w http.ResponseWriter, r *http.Request, key string, f diskFile) {
	tmp, err := os.CreateTemp(d.dir, "upload-*.part")
	if err != nil {
		d.log.Warn("uploads: a file not written", zap.Error(err))
		http.Error(w, "not written", http.StatusInternalServerError)
		return
	}
	n, err := io.Copy(tmp, io.LimitReader(r.Body, f.size+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != f.size {
		err = errors.New("not the size asked for")
	}
	if err == nil {
		d.mu.Lock()
		if cur := d.files[key]; cur == nil || cur.name != f.name {
			err = errors.New("deleted")
		} else if err = os.Rename(tmp.Name(), filepath.Join(d.dir, f.name)); err == nil {
			cur.done = true
		}
		d.mu.Unlock()
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		http.Error(w, "not written", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
}
