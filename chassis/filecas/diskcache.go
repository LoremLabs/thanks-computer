package filecas

import (
	"cmp"
	"container/list"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"
)

// diskCache keeps deployed files on local disk between the memory LRU and a
// remote backend (S3/R2), so a page the memory has let go costs a file read
// and not a network fetch. Entries are content-addressed, so nothing is ever
// invalidated; the least recently used go when the byte budget is reached.
//
// Only a read marked with WithDiskCache, and Warm, use it. The same store
// also holds mail, git objects and printed documents, and a private message
// must not land on a web node's disk because somebody opened it.
//
// The cache is an optimisation and never a reason to fail: a disk that is
// full, read-only or damaged turns a read into the backend read it would have
// been, and every file is checked against its hash on the way out.
type diskCache struct {
	backend  Store
	dir      string
	maxBytes int64
	log      *zap.Logger

	flight singleflight.Group // hash → one backend fetch at a time

	mu       sync.Mutex
	ll       *list.List               // front = most-recently-used
	items    map[string]*list.Element // hash → element holding *diskItem
	curBytes int64
	failing  bool // the last write failed; logged once per run of failures
}

type diskItem struct {
	hash string
	size int64
}

const (
	// diskEntryShare: a file over 1/diskEntryShare of the budget is served
	// from the backend and not kept, so a few cannot evict everything else.
	diskEntryShare = 10
	// diskFetchTimeout bounds a backend fetch that no longer has a caller.
	diskFetchTimeout = 30 * time.Second
	diskTmpPattern   = ".tmp-*"
)

var errNotKept = errors.New("filecas: not kept on disk")

type diskCacheKey struct{}

// WithDiskCache marks ctx's reads as reads of deployed files, which the disk
// cache may keep. Without a disk cache it changes nothing.
func WithDiskCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, diskCacheKey{}, true)
}

// newDiskCache opens dir, removes what an interrupted write left, and indexes
// the files an earlier run kept (oldest file first out).
func newDiskCache(backend Store, dir string, maxBytes int64, log *zap.Logger) (*diskCache, error) {
	if dir == "" {
		return nil, errors.New("no directory")
	}
	if log == nil {
		log = zap.NewNop()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	d := &diskCache{backend: backend, dir: dir, maxBytes: maxBytes, log: log,
		ll: list.New(), items: map[string]*list.Element{}}

	type found struct {
		diskItem
		mod time.Time
	}
	var kept []found
	err := filepath.WalkDir(filepath.Join(dir, "sha256"), func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if e.IsDir() {
			return nil
		}
		name := e.Name()
		if tmp, _ := filepath.Match(diskTmpPattern, name); tmp {
			_ = os.Remove(p)
			return nil
		}
		if d.path(name) != p {
			return nil // not a file this cache wrote: leave it alone
		}
		info, ierr := e.Info()
		if ierr != nil {
			return nil
		}
		kept = append(kept, found{diskItem{name, info.Size()}, info.ModTime()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(kept, func(a, b found) int { return cmp.Compare(a.mod.UnixNano(), b.mod.UnixNano()) })
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, f := range kept {
		d.addLocked(f.hash, f.size)
	}
	return d, nil
}

func (d *diskCache) Name() string  { return d.backend.Name() }
func (d *diskCache) unwrap() Store { return d.backend }

// Put and Exists are the backend's own. A copy on this node does not prove
// that the shared store has the bytes, which is what Exists is asked for.
func (d *diskCache) Put(ctx context.Context, hash string, data []byte) error {
	return d.backend.Put(ctx, hash, data)
}

func (d *diskCache) Exists(ctx context.Context, hash string) (bool, error) {
	return d.backend.Exists(ctx, hash)
}

func (d *diskCache) Get(ctx context.Context, hash string) ([]byte, error) {
	if on, _ := ctx.Value(diskCacheKey{}).(bool); !on {
		return d.backend.Get(ctx, hash)
	}
	if b, ok := d.read(hash); ok {
		return b, nil
	}
	return d.fetch(ctx, hash)
}

// warm makes hash resident on disk and reports its size, and whether that
// took a fetch. ErrTooLarge means it is over the per-file limit, any other
// error that it could not be fetched or written. It leaves recency alone, so warming a site does not make its
// unread pages outlive the ones people read.
func (d *diskCache) warm(ctx context.Context, hash string) (size int64, fetched bool, err error) {
	d.mu.Lock()
	el, ok := d.items[hash]
	if ok {
		size = el.Value.(*diskItem).size
	}
	d.mu.Unlock()
	if ok {
		return size, false, nil
	}
	b, err := d.fetch(ctx, hash)
	if err != nil {
		return 0, false, err
	}
	size = int64(len(b))
	if size > d.maxBytes/diskEntryShare {
		return size, true, ErrTooLarge
	}
	d.mu.Lock()
	_, ok = d.items[hash]
	d.mu.Unlock()
	if !ok {
		return size, true, errNotKept
	}
	return size, true, nil
}

// path is where hash lives, "" when it is not a content hash.
func (d *diskCache) path(hash string) string {
	key, ok := ShardKey(hash)
	if !ok {
		return ""
	}
	return filepath.Join(d.dir, filepath.FromSlash(key))
}

// read returns the kept copy of hash. One that is gone or no longer matches
// its hash is dropped, and the caller fetches it again.
func (d *diskCache) read(hash string) ([]byte, bool) {
	d.mu.Lock()
	el, ok := d.items[hash]
	if ok {
		d.ll.MoveToFront(el)
	}
	d.mu.Unlock()
	if !ok {
		return nil, false
	}
	b, err := os.ReadFile(d.path(hash))
	if err == nil {
		if err = Verify(hash, b); err == nil {
			return b, true
		}
	}
	d.mu.Lock()
	// An eviction may have removed the file since the look above: only a file
	// the index still names is a surprise.
	if cur, still := d.items[hash]; still && cur == el {
		d.removeLocked(el)
		d.log.Warn("filecas disk cache: dropped an unreadable file", zap.String("hash", hash), zap.Error(err))
	}
	d.mu.Unlock()
	return nil, false
}

// fetch reads hash from the backend and keeps it. Callers that want the same
// hash at the same time share one fetch, which does not end with whichever of
// them asked first. A caller whose own time runs out stops waiting and leaves
// the fetch to finish for the others, but the next caller starts a new one: a
// hung read must not hold up the retry meant to get past it (boundedReads).
func (d *diskCache) fetch(ctx context.Context, hash string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ch := d.flight.DoChan(hash, func() (_ any, err error) {
		defer func() {
			if r := recover(); r != nil { // singleflight would crash the process
				err = fmt.Errorf("filecas get %s: panic: %v", hash, r)
			}
		}()
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), diskFetchTimeout)
		defer cancel()
		b, err := d.backend.Get(fctx, hash)
		if err != nil {
			return nil, err
		}
		d.keep(hash, b)
		return b, nil
	})
	select {
	case <-ctx.Done():
		d.flight.Forget(hash)
		return nil, ctx.Err()
	case r := <-ch:
		if r.Err != nil {
			return nil, r.Err
		}
		b := r.Val.([]byte)
		if r.Shared {
			b = cloneBytes(b) // each caller owns what it gets
		}
		return b, nil
	}
}

// keep writes data to disk: a temporary file, then a rename, so a reader
// never sees part of one.
func (d *diskCache) keep(hash string, data []byte) {
	size := int64(len(data))
	dest := d.path(hash)
	if dest == "" || size > d.maxBytes/diskEntryShare || Verify(hash, data) != nil {
		return
	}
	err := func() error {
		dir := filepath.Dir(dest)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		tmp, err := os.CreateTemp(dir, diskTmpPattern) // mode 0600
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(tmp.Name()) }() // a no-op once renamed
		_, err = tmp.Write(data)
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		// Renamed and indexed together, so an eviction cannot come between.
		d.mu.Lock()
		defer d.mu.Unlock()
		if err := os.Rename(tmp.Name(), dest); err != nil {
			return err
		}
		d.addLocked(hash, size)
		return nil
	}()

	d.mu.Lock()
	first := err != nil && !d.failing
	d.failing = err != nil
	d.mu.Unlock()
	if first {
		d.log.Warn("filecas disk cache: cannot write; files are served from the store", zap.Error(err))
	}
}

// addLocked records a file as the most recently used, then evicts down to the
// budget.
func (d *diskCache) addLocked(hash string, size int64) {
	if el, ok := d.items[hash]; ok {
		it := el.Value.(*diskItem)
		d.curBytes += size - it.size
		it.size = size
		d.ll.MoveToFront(el)
	} else {
		d.items[hash] = d.ll.PushFront(&diskItem{hash, size})
		d.curBytes += size
	}
	for d.curBytes > d.maxBytes {
		d.removeLocked(d.ll.Back())
	}
}

func (d *diskCache) removeLocked(el *list.Element) {
	it := d.ll.Remove(el).(*diskItem)
	delete(d.items, it.hash)
	d.curBytes -= it.size
	_ = os.Remove(d.path(it.hash))
}

func (d *diskCache) usage() (files int, bytes int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.items), d.curBytes
}

// Warm makes hash resident in s's disk cache and reports its size, and
// whether that took a fetch from the backend. ErrTooLarge means it never will
// be: the file is over the cache's per-file limit.
func Warm(ctx context.Context, s Store, hash string) (size int64, fetched bool, err error) {
	d, ok := diskCacheOf(s)
	if !ok {
		return 0, false, nil
	}
	return d.warm(ctx, hash)
}

// DiskCacheBudget is the byte budget of s's disk cache, 0 without one.
func DiskCacheBudget(s Store) int64 {
	if d, ok := diskCacheOf(s); ok {
		return d.maxBytes
	}
	return 0
}

// DiskCacheUsage is what s's disk cache holds.
func DiskCacheUsage(s Store) (files int, bytes int64) {
	if d, ok := diskCacheOf(s); ok {
		return d.usage()
	}
	return 0, 0
}

func diskCacheOf(s Store) (*diskCache, bool) { return capability[*diskCache](s) }

var _ Store = (*diskCache)(nil)
