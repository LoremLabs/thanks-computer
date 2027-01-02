package edgecache

import (
	"container/list"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// marker is the file that says a directory is an edge cache's. The store
// empties its directory when it starts, so it refuses one that holds
// anything else.
const marker = ".txco-edge-cache"

// sweepEvery is how often expired entries are looked for.
const sweepEvery = time.Minute

// meta is what is kept beside a stored body. It names the request in full,
// so a hit can check that the entry is the one asked for and not another
// whose key happens to match.
type meta struct {
	Scheme string            `json:"scheme"`
	Host   string            `json:"host"`
	Target string            `json:"target"`
	Vary   map[string]string `json:"vary,omitempty"`
	Header http.Header       `json:"header"`
	// Stored is when the answer arrived, Expires when it stops being
	// served, Age how many seconds old it already was on arrival.
	Stored  time.Time `json:"stored"`
	Expires time.Time `json:"expires"`
	Age     int64     `json:"age,omitempty"`
	Size    int64     `json:"size"`
}

// entry is one stored answer in the index. The index is all the memory the
// cache costs, so an entry is kept small: keys as bytes, times as numbers.
type entry struct {
	id      ekey
	host    hkey
	size    int64 // of the file: body, meta and trailer
	expires int64 // unix nanoseconds
	elem    *list.Element
}

// ekey names an answer: its URL and which of the URL's answers it is.
type ekey struct {
	primary pkey
	variant vkey
}

// varied is what the index knows of one URL: the headers its stored answers
// vary on, and which variants are held.
type varied struct {
	names    []string
	variants []vkey
}

// store is the cache on disk and its index in memory. Bodies are only ever
// on disk. One file holds one answer:
//
//	body | meta as JSON | the meta's length, 8 bytes big-endian
//
// at <dir>/<host>/<url>/<variant>, so one rename puts an answer in place
// whole, and a hostname's answers are one directory.
type store struct {
	dir string

	mu         sync.Mutex
	maxSize    int64
	maxEntries int
	entries    map[ekey]*entry
	urls       map[pkey]varied
	vary       map[string][]string // one slice for each list of Vary names seen
	lru        *list.List          // front: most recently used
	bytes      int64

	seq  atomic.Uint64
	stop chan struct{}
	once sync.Once
}

// openStore takes dir for a cache: it creates it, or empties one a cache
// made before. The index is only in memory, so what an earlier process left
// cannot be trusted and is not worth reading back.
func openStore(dir string) (*store, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("dir %q is not an absolute path", dir)
	}
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	found, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	if len(found) > 0 {
		if _, err := os.Stat(filepath.Join(dir, marker)); err != nil {
			return nil, fmt.Errorf("dir %q holds files and is not an edge cache's (no %s): not emptying it", dir, marker)
		}
		for _, f := range found {
			if f.Name() == marker {
				continue
			}
			if err := os.RemoveAll(filepath.Join(dir, f.Name())); err != nil {
				return nil, err
			}
		}
	}
	if err := os.WriteFile(filepath.Join(dir, marker), nil, 0o640); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "tmp"), 0o750); err != nil {
		return nil, err
	}
	s := &store{
		dir:     dir,
		entries: map[ekey]*entry{},
		urls:    map[pkey]varied{},
		vary:    map[string][]string{},
		lru:     list.New(),
		stop:    make(chan struct{}),
	}
	go s.sweepLoop()
	return s, nil
}

// Destruct stops the store's sweeper. Caddy calls it when the last handler
// using the store is gone.
func (s *store) Destruct() error {
	s.once.Do(func() { close(s.stop) })
	return nil
}

func (s *store) limits(maxSize int64, maxEntries int) {
	s.mu.Lock()
	s.maxSize, s.maxEntries = maxSize, maxEntries
	s.evict()
	s.mu.Unlock()
}

func (s *store) stats() (entries int, bytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries), s.bytes
}

func (s *store) path(e *entry) string {
	return filepath.Join(s.dir, e.host.String(), e.id.primary.String(), e.id.variant.String())
}

// hit is a stored answer, open for reading.
type hit struct {
	meta meta
	body *io.SectionReader
	file *os.File
}

func (h *hit) Close() error { return h.file.Close() }

// Why a lookup found nothing, in Cache-Status's words.
const (
	missURI   = "uri-miss"
	missVary  = "vary-miss"
	missStale = "stale"
)

// open finds the stored answer for a request. When there is none it says
// why.
func (s *store) open(scheme, host, target string, r *http.Request, now time.Time) (*hit, string) {
	primary := primaryKey(scheme, host, target)

	s.mu.Lock()
	u, held := s.urls[primary]
	if !held {
		s.mu.Unlock()
		return nil, missURI
	}
	vals := varyValues(u.names, r)
	e := s.entries[ekey{primary, variantKey(u.names, vals)}]
	if e == nil {
		s.mu.Unlock()
		return nil, missVary
	}
	if now.UnixNano() >= e.expires {
		s.remove(e)
		s.mu.Unlock()
		return nil, missStale
	}
	s.lru.MoveToFront(e.elem)
	path := s.path(e)
	s.mu.Unlock()

	h, err := readEntry(path)
	if err == nil && (h.meta.Scheme != scheme || h.meta.Host != host || h.meta.Target != target || !maps.Equal(h.meta.Vary, vals)) {
		_ = h.Close()
		err = errors.New("entry is another request's")
	}
	if err == nil && !now.Before(h.meta.Expires) {
		_ = h.Close()
		err = errors.New("entry has expired")
	}
	if err != nil {
		// The file is gone, cut short, or not this request's. Forget it.
		s.mu.Lock()
		if cur := s.entries[e.id]; cur == e {
			s.remove(e)
		}
		s.mu.Unlock()
		return nil, missURI
	}
	return h, ""
}

// readEntry opens an answer's file and reads the meta from its end.
func readEntry(path string) (*hit, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	h, err := func() (*hit, error) {
		st, err := f.Stat()
		if err != nil {
			return nil, err
		}
		var tail [8]byte
		if st.Size() < int64(len(tail)) {
			return nil, errors.New("entry is cut short")
		}
		if _, err := f.ReadAt(tail[:], st.Size()-8); err != nil {
			return nil, err
		}
		n := int64(binary.BigEndian.Uint64(tail[:]))
		if n <= 0 || n > st.Size()-8 {
			return nil, errors.New("entry is cut short")
		}
		raw := make([]byte, n)
		if _, err := f.ReadAt(raw, st.Size()-8-n); err != nil {
			return nil, err
		}
		h := &hit{file: f}
		if err := json.Unmarshal(raw, &h.meta); err != nil {
			return nil, err
		}
		if h.meta.Size != st.Size()-8-n {
			return nil, errors.New("entry is cut short")
		}
		h.body = io.NewSectionReader(f, 0, h.meta.Size)
		return h, nil
	}()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return h, nil
}

// begin opens a file for an answer's body as it arrives.
func (s *store) begin() (*os.File, error) {
	name := strconv.FormatUint(s.seq.Add(1), 36)
	return os.OpenFile(filepath.Join(s.dir, "tmp", name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
}

// abandon drops a body that will not be kept.
func (s *store) abandon(tmp *os.File) {
	_ = tmp.Close()
	_ = os.Remove(tmp.Name())
}

// commit keeps an answer whose body arrived whole in tmp: it writes the
// meta after it, moves the file into place and indexes it. It reports
// whether the answer was kept.
func (s *store) commit(tmp *os.File, m *meta, names []string) bool {
	raw, err := json.Marshal(m)
	if err == nil {
		var tail [8]byte
		binary.BigEndian.PutUint64(tail[:], uint64(len(raw)))
		if _, err = tmp.Write(raw); err == nil {
			_, err = tmp.Write(tail[:])
		}
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return false
	}
	e := &entry{
		id:      ekey{primaryKey(m.Scheme, m.Host, m.Target), variantKey(names, m.Vary)},
		host:    hostKey(m.Host),
		size:    m.Size + int64(len(raw)) + 8,
		expires: m.Expires.UnixNano(),
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.maxSize > 0 && e.size > s.maxSize {
		_ = os.Remove(tmp.Name())
		return false
	}
	if u, held := s.urls[e.id.primary]; held && !slices.Equal(u.names, names) {
		// The URL now varies on other headers: what is held for it was
		// keyed by the old ones and can no longer be found.
		for _, v := range slices.Clone(u.variants) {
			if old := s.entries[ekey{e.id.primary, v}]; old != nil {
				s.remove(old)
			}
		}
	}
	if old := s.entries[e.id]; old != nil {
		s.forget(old) // the rename below takes its file's place
	}
	path := s.path(e)
	err = os.MkdirAll(filepath.Dir(path), 0o750)
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		_ = os.Remove(path) // the one just forgotten, if there was one
		return false
	}
	u, held := s.urls[e.id.primary]
	if !held {
		u.names = s.names(names)
	}
	u.variants = append(u.variants, e.id.variant)
	s.urls[e.id.primary] = u
	e.elem = s.lru.PushFront(e)
	s.entries[e.id] = e
	s.bytes += e.size
	s.evict()
	return s.entries[e.id] == e
}

// names gives the one slice the index keeps for a list of Vary names: most
// URLs vary on nothing, or on the same few headers. The caller holds the
// lock.
func (s *store) names(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	joined := strings.Join(names, ",")
	if kept, ok := s.vary[joined]; ok {
		return kept
	}
	s.vary[joined] = names
	return names
}

// evict drops the least recently used answers until the store is within
// its limits. The caller holds the lock.
func (s *store) evict() {
	for (s.maxSize > 0 && s.bytes > s.maxSize) || (s.maxEntries > 0 && len(s.entries) > s.maxEntries) {
		back := s.lru.Back()
		if back == nil {
			return
		}
		s.remove(back.Value.(*entry))
	}
}

// forget takes an answer out of the index and leaves its file. The caller
// holds the lock.
func (s *store) forget(e *entry) {
	delete(s.entries, e.id)
	s.lru.Remove(e.elem)
	s.bytes -= e.size
	if u, held := s.urls[e.id.primary]; held {
		if i := slices.Index(u.variants, e.id.variant); i >= 0 {
			u.variants = slices.Delete(u.variants, i, i+1)
		}
		if len(u.variants) == 0 {
			delete(s.urls, e.id.primary)
		} else {
			s.urls[e.id.primary] = u
		}
	}
}

// remove takes an answer out of the index and off the disk, with the
// directories it leaves empty. The caller holds the lock.
func (s *store) remove(e *entry) {
	s.forget(e)
	path := s.path(e)
	_ = os.Remove(path)
	if _, held := s.urls[e.id.primary]; !held {
		// Each fails, harmlessly, while the directory still holds something.
		if os.Remove(filepath.Dir(path)) == nil {
			_ = os.Remove(filepath.Dir(filepath.Dir(path)))
		}
	}
}

func (s *store) sweepLoop() {
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case now := <-t.C:
			s.sweep(now)
		}
	}
}

// sweepBatch is the most answers one hold of the lock removes: every lookup
// waits on that lock, and many answers kept together expire together.
const sweepBatch = 256

// sweep drops every answer that has expired, a batch at a time.
func (s *store) sweep(now time.Time) {
	for {
		s.mu.Lock()
		n := 0
		for _, e := range s.entries {
			if now.UnixNano() >= e.expires {
				s.remove(e)
				if n++; n == sweepBatch {
					break
				}
			}
		}
		s.mu.Unlock()
		if n < sweepBatch {
			return
		}
	}
}
