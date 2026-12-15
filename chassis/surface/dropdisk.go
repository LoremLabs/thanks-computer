package surface

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// DropPath is where the web head takes and serves the drops a DiskDrops
// keeps: DropPath + a token.
const DropPath = "/_txc/drop/"

// DiskDrops keeps drops in a directory on this node's disk, and takes and
// serves them at DropPath on its web head: for a server on its own (pause's
// make surface; anyone running core alone). A drop is on the node that made
// its place, and its URLs reach only that node, so a fleet behind one
// address registers a store of its own (RegisterDropStore).
//
// The places are kept in memory, each with a token to put to it and
// another to fetch from it, random and unguessable: the token is the
// right to use it, until the place is deleted or its time runs out. A
// restart forgets them, and deletes what they held.
type DiskDrops struct {
	dir  string
	base string
	log  *zap.Logger
	now  func() time.Time

	mu     sync.Mutex
	slots  map[string]*diskSlot // by key
	tokens map[string]diskUse   // by token
}

type diskSlot struct {
	file  string // its name in dir
	size  int64
	until time.Time
	put   string // its tokens
	get   string
}

type diskUse struct {
	key string
	put bool
}

// NewDiskDrops keeps drops in dir, with URLs on base (scheme://host[:port]),
// and deletes anything a store there kept before.
func NewDiskDrops(dir, base string, log *zap.Logger) (*DiskDrops, error) {
	if log == nil {
		log = zap.NewNop()
	}
	if dir == "" {
		return nil, errors.New("surface: drops need a directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "drop-") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	return &DiskDrops{
		dir: dir, base: strings.TrimRight(base, "/"), log: log, now: time.Now,
		slots: map[string]*diskSlot{}, tokens: map[string]diskUse{},
	}, nil
}

func token() (string, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// Slot makes a place for size bytes under key.
func (d *DiskDrops) Slot(_ context.Context, key string, size int64, ttl time.Duration) (string, string, error) {
	file, err := token()
	if err != nil {
		return "", "", err
	}
	put, err := token()
	if err != nil {
		return "", "", err
	}
	get, err := token()
	if err != nil {
		return "", "", err
	}
	now := d.now()
	d.mu.Lock()
	var gone []string
	for k, s := range d.slots { // those whose time has run out are deleted
		if !now.Before(s.until) {
			gone = append(gone, d.forgetLocked(k))
		}
	}
	if old := d.slots[key]; old != nil {
		gone = append(gone, d.forgetLocked(key))
	}
	d.slots[key] = &diskSlot{file: "drop-" + file, size: size, until: now.Add(ttl), put: put, get: get}
	d.tokens[put] = diskUse{key: key, put: true}
	d.tokens[get] = diskUse{key: key}
	d.mu.Unlock()
	d.remove(gone)
	return d.base + DropPath + put, d.base + DropPath + get, nil
}

// Delete deletes the place under key, and what it holds.
func (d *DiskDrops) Delete(_ context.Context, key string) error {
	d.mu.Lock()
	var gone []string
	if d.slots[key] != nil {
		gone = append(gone, d.forgetLocked(key))
	}
	d.mu.Unlock()
	d.remove(gone)
	return nil
}

// forgetLocked takes the place under key out, and returns its file's name.
func (d *DiskDrops) forgetLocked(key string) string {
	s := d.slots[key]
	delete(d.slots, key)
	delete(d.tokens, s.put)
	delete(d.tokens, s.get)
	return s.file
}

func (d *DiskDrops) remove(files []string) {
	for _, f := range files {
		if err := os.Remove(filepath.Join(d.dir, f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			d.log.Warn("surface: a drop not deleted", zap.Error(err))
		}
	}
}

// use is the place a token is for, if the token is one for that use and
// the place's time hasn't run out.
func (d *DiskDrops) use(tok string, put bool) (diskSlot, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	u, ok := d.tokens[tok]
	if !ok || u.put != put {
		return diskSlot{}, false
	}
	s := d.slots[u.key]
	if s == nil || !d.now().Before(s.until) {
		return diskSlot{}, false
	}
	return *s, true
}

// ServeHTTP takes a PUT of a drop's bytes, of exactly the size its place
// was made for, and serves them to a GET.
func (d *DiskDrops) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tok := strings.TrimPrefix(r.URL.Path, DropPath)
	switch r.Method {
	case http.MethodPut:
		s, ok := d.use(tok, true)
		switch {
		case !ok:
			http.Error(w, "no such place, or its time has run out", http.StatusForbidden)
		case r.ContentLength < 0:
			http.Error(w, "the length is needed", http.StatusLengthRequired)
		case r.ContentLength != s.size:
			http.Error(w, "not the size asked for: "+strconv.FormatInt(s.size, 10), http.StatusBadRequest)
		default:
			d.put(w, r, s)
		}
	case http.MethodGet, http.MethodHead:
		s, ok := d.use(tok, false)
		if !ok {
			http.Error(w, "no such drop, or its time has run out", http.StatusForbidden)
			return
		}
		f, err := os.Open(filepath.Join(d.dir, s.file))
		if err != nil {
			http.Error(w, "nothing has been put there", http.StatusNotFound)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "", time.Time{}, f)
	default:
		w.Header().Set("Allow", "GET, HEAD, PUT")
		http.Error(w, "", http.StatusMethodNotAllowed)
	}
}

// put writes the body to a file of its own, and moves it into place once
// it is whole.
func (d *DiskDrops) put(w http.ResponseWriter, r *http.Request, s diskSlot) {
	tmp, err := os.CreateTemp(d.dir, "drop-*.part")
	if err != nil {
		d.log.Warn("surface: a drop not written", zap.Error(err))
		http.Error(w, "not written", http.StatusInternalServerError)
		return
	}
	n, err := io.Copy(tmp, io.LimitReader(r.Body, s.size+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != s.size {
		err = errors.New("not the size asked for")
	}
	if err == nil {
		err = d.place(tmp.Name(), strings.TrimPrefix(r.URL.Path, DropPath), s.file)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		http.Error(w, "not written", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// place moves the file tmp into place, if the place the token is for is
// still there: not deleted, nor its time run out, while the bytes came.
func (d *DiskDrops) place(tmp, tok, file string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	u, ok := d.tokens[tok]
	if s := d.slots[u.key]; !ok || s == nil || s.file != file || !d.now().Before(s.until) {
		return errors.New("deleted")
	}
	return os.Rename(tmp, filepath.Join(d.dir, file))
}
