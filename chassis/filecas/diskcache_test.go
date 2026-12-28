package filecas

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// remote is a backend with no local files. gate, when set, holds every Get
// until it closes or the caller's context ends.
type remote struct {
	mu   sync.Mutex
	m    map[string][]byte
	gets atomic.Int64
	gate chan struct{}
	boom bool
}

func newRemote(blobs ...[]byte) *remote {
	r := &remote{m: map[string][]byte{}}
	for _, b := range blobs {
		r.m[hashOf(b)] = b
	}
	return r
}

func (r *remote) Name() string { return "remote" }
func (r *remote) Put(_ context.Context, hash string, data []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.m[hash] = bytes.Clone(data)
	return nil
}
func (r *remote) Exists(_ context.Context, hash string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.m[hash]
	return ok, nil
}
func (r *remote) Get(ctx context.Context, hash string) ([]byte, error) {
	r.gets.Add(1)
	if r.boom {
		panic("backend fault")
	}
	r.mu.Lock()
	gate := r.gate
	r.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	r.mu.Lock()
	b := r.m[hash]
	r.mu.Unlock()
	if b == nil {
		return nil, ErrNotFound
	}
	return bytes.Clone(b), nil
}

func newDisk(t *testing.T, r *remote, dir string, budget int64) *diskCache {
	t.Helper()
	d, err := newDiskCache(r, dir, budget, nil)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func mustGet(t *testing.T, s Store, want []byte) {
	t.Helper()
	got, err := s.Get(WithDiskCache(context.Background()), hashOf(want))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("Get = %q, %v; want %q", got, err, want)
	}
}

// diskTotals is what is really in dir, to hold the accounting against.
func diskTotals(t *testing.T, dir string) (files int, size int64) {
	t.Helper()
	_ = filepath.Walk(dir, func(_ string, i os.FileInfo, err error) error {
		if err == nil && !i.IsDir() {
			files++
			size += i.Size()
		}
		return nil
	})
	return
}

func TestDiskCacheServesFromDiskAndSurvivesRestart(t *testing.T) {
	page, empty := []byte("a page"), []byte{}
	r, dir := newRemote(page, empty), t.TempDir()
	d := newDisk(t, r, dir, 1000)
	for range 3 {
		mustGet(t, d, page)
		mustGet(t, d, empty)
	}
	d = newDisk(t, r, dir, 1000)
	mustGet(t, d, page)
	if n := r.gets.Load(); n != 2 {
		t.Fatalf("backend read %d times, want 2 (once per file)", n)
	}
}

// Mail, git objects and printed documents share the store.
func TestDiskCacheKeepsOnlyMarkedReads(t *testing.T) {
	mail := []byte("Dear Ada")
	r, dir := newRemote(mail), t.TempDir()
	d := newDisk(t, r, dir, 1000)
	for range 2 {
		if _, err := d.Get(context.Background(), hashOf(mail)); err != nil {
			t.Fatal(err)
		}
	}
	if files, _ := diskTotals(t, dir); files != 0 || r.gets.Load() != 2 {
		t.Fatalf("unmarked read: %d files on disk, %d backend reads; want 0 and 2", files, r.gets.Load())
	}
}

func TestDiskCacheEvictsLeastRecentlyUsed(t *testing.T) {
	blob := func(i int) []byte { return fmt.Appendf(nil, "%010d", i) } // 10 bytes
	var all [][]byte
	for i := range 11 {
		all = append(all, blob(i))
	}
	r, dir := newRemote(all...), t.TempDir()
	d := newDisk(t, r, dir, 100) // holds 10
	for _, b := range all[:10] {
		mustGet(t, d, b)
	}
	mustGet(t, d, all[0]) // now the most recent
	mustGet(t, d, all[10])
	if files, size := diskTotals(t, dir); files != 10 || size != 100 {
		t.Fatalf("on disk: %d files, %d bytes; want 10 and 100", files, size)
	}
	before := r.gets.Load()
	mustGet(t, d, all[0])
	if r.gets.Load() != before {
		t.Fatal("the file read last was evicted")
	}
	mustGet(t, d, all[1])
	if r.gets.Load() != before+1 {
		t.Fatal("the least recently used file was kept")
	}
}

func TestDiskCacheSmallerBudgetOnRestart(t *testing.T) {
	r, dir := newRemote(), t.TempDir()
	d := newDisk(t, r, dir, 1000)
	for i := range 20 {
		b := fmt.Appendf(nil, "%010d", i)
		_ = r.Put(context.Background(), hashOf(b), b)
		mustGet(t, d, b)
	}
	stray := filepath.Join(dir, "sha256", ".tmp-123")
	notOurs := filepath.Join(dir, "sha256", "notes.txt")
	for _, p := range []string{stray, notOurs} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d = newDisk(t, r, dir, 100)
	if files, size := d.usage(); files != 10 || size != 100 {
		t.Fatalf("index: %d files, %d bytes; want 10 and 100", files, size)
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Fatal("an interrupted write was left behind")
	}
	if _, err := os.Stat(notOurs); err != nil {
		t.Fatal("removed a file that is not the cache's")
	}
}

func TestDiskCacheRefetchesDamagedOrMissingFile(t *testing.T) {
	page := []byte("the real page")
	r := newRemote(page)
	d := newDisk(t, r, t.TempDir(), 1000)
	mustGet(t, d, page)
	p := d.path(hashOf(page))
	for i, damage := range []func() error{
		func() error { return os.WriteFile(p, []byte("the fake page"), 0o600) },
		func() error { return os.Truncate(p, 3) },
		func() error { return os.Remove(p) },
	} {
		if err := damage(); err != nil {
			t.Fatal(err)
		}
		mustGet(t, d, page)
		mustGet(t, d, page) // healed
		if n := r.gets.Load(); n != int64(i+2) {
			t.Fatalf("damage %d: backend read %d times, want %d", i, n, i+2)
		}
	}
	if files, size := d.usage(); files != 1 || size != int64(len(page)) {
		t.Fatalf("accounting after damage: %d files, %d bytes", files, size)
	}
}

func TestDiskCacheSharesOneFetch(t *testing.T) {
	page := []byte("a popular page")
	r := newRemote(page)
	r.gate = make(chan struct{})
	d := newDisk(t, r, t.TempDir(), 1000)
	const callers = 50
	out := make([][]byte, callers)
	var started, wg sync.WaitGroup
	started.Add(callers)
	for i := range callers {
		wg.Go(func() {
			started.Done()
			out[i], _ = d.Get(WithDiskCache(context.Background()), hashOf(page))
		})
	}
	started.Wait()
	time.Sleep(50 * time.Millisecond) // let them all reach the fetch
	close(r.gate)
	wg.Wait()
	if n := r.gets.Load(); n != 1 {
		t.Fatalf("backend read %d times, want 1", n)
	}
	out[0][0] = 'X' // each caller owns its bytes
	for i := 1; i < callers; i++ {
		if !bytes.Equal(out[i], page) {
			t.Fatalf("caller %d got %q", i, out[i])
		}
	}
}

// A hung read must not hold the retry that is there to get past it.
func TestDiskCacheRetryDoesNotJoinAHungFetch(t *testing.T) {
	page := []byte("a page")
	r := newRemote(page)
	hung := make(chan struct{})
	defer func() { // the hung read ends with nothing to write
		r.mu.Lock()
		delete(r.m, hashOf(page))
		r.mu.Unlock()
		close(hung)
	}()
	r.gate = hung
	d := newDisk(t, r, t.TempDir(), 1000)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := d.Get(WithDiskCache(ctx), hashOf(page)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("hung read: %v, want deadline exceeded", err)
	}
	r.mu.Lock()
	r.gate = nil
	r.mu.Unlock()
	mustGet(t, d, page)
}

func TestDiskCacheFetchOutlivesTheFirstCaller(t *testing.T) {
	page := []byte("a page")
	r := newRemote(page)
	r.gate = make(chan struct{})
	d := newDisk(t, r, t.TempDir(), 1000)
	ctx, cancel := context.WithCancel(WithDiskCache(context.Background()))
	first := make(chan error, 1)
	go func() { _, err := d.Get(ctx, hashOf(page)); first <- err }()
	for r.gets.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	second := make(chan error, 1)
	go func() { _, err := d.Get(WithDiskCache(context.Background()), hashOf(page)); second <- err }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("first caller: %v", err)
	}
	close(r.gate)
	if err := <-second; err != nil {
		t.Fatalf("second caller failed with the first: %v", err)
	}
	if n := r.gets.Load(); n != 1 {
		t.Fatalf("backend read %d times, want 1", n)
	}
}

func TestDiskCacheUnwritableDirStillServes(t *testing.T) {
	page := []byte("a page")
	r, dir := newRemote(page), t.TempDir()
	d := newDisk(t, r, dir, 1000)
	// A file where the shard directory goes: writes fail whoever runs this.
	if err := os.WriteFile(filepath.Join(dir, "sha256"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	mustGet(t, d, page)
	mustGet(t, d, page)
	if _, _, err := d.warm(context.Background(), hashOf(page)); err == nil {
		t.Fatal("warm reported success for a file it could not keep")
	}
}

func TestDiskCacheErrors(t *testing.T) {
	r := newRemote()
	d := newDisk(t, r, t.TempDir(), 1000)
	ctx := WithDiskCache(context.Background())
	for _, h := range []string{hashOf([]byte("absent")), "../../etc/passwd", ""} {
		if _, err := d.Get(ctx, h); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get(%q) = %v, want ErrNotFound", h, err)
		}
	}
	r.boom = true
	if _, err := d.Get(ctx, hashOf([]byte("x"))); err == nil {
		t.Fatal("a backend panic was not an error")
	}
}

func TestDiskCacheLargeFileIsServedNotKept(t *testing.T) {
	big := bytes.Repeat([]byte("x"), 101)
	r, dir := newRemote(big), t.TempDir()
	d := newDisk(t, r, dir, 1000) // per-file limit 100
	mustGet(t, d, big)
	if files, _ := diskTotals(t, dir); files != 0 {
		t.Fatal("kept a file over the per-file limit")
	}
	if _, _, err := d.warm(context.Background(), hashOf(big)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("warm = %v, want ErrTooLarge", err)
	}
}

func TestDiskCacheConcurrentUse(t *testing.T) {
	var blobs [][]byte
	for i := range 200 {
		blobs = append(blobs, bytes.Repeat(fmt.Appendf(nil, "%03d", i), 1+i%30))
	}
	r, dir := newRemote(blobs...), t.TempDir()
	d := newDisk(t, r, dir, 2000) // far less than the set: constant eviction
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Go(func() {
			for i := range 200 {
				b := blobs[(i*7+w*13)%len(blobs)]
				got, err := d.Get(WithDiskCache(context.Background()), hashOf(b))
				if err != nil || !bytes.Equal(got, b) {
					t.Errorf("Get: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
	files, size := diskTotals(t, dir)
	if n, b := d.usage(); n != files || b != size || b > 2000 {
		t.Fatalf("index says %d files, %d bytes; disk has %d, %d (budget 2000)", n, b, files, size)
	}
}

func TestOpenWiresDiskCache(t *testing.T) {
	page := []byte("a page")
	r := newRemote(page)
	Register("test-remote", func(StoreConfig) (Store, error) { return r, nil })
	defer delete(registry, "test-remote")
	open := func(bytes int64, dir string) Store {
		s, err := Open("test-remote", StoreConfig{CacheBytes: 1000, DiskCacheDir: dir, DiskCacheBytes: bytes})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if b := DiskCacheBudget(open(0, t.TempDir())); b != 0 {
		t.Fatal("disk cache on by default")
	}
	blocked := filepath.Join(t.TempDir(), "file")
	_ = os.WriteFile(blocked, nil, 0o600)
	if s := open(1000, blocked); DiskCacheBudget(s) != 0 {
		t.Fatal("an unusable directory gave a disk cache")
	}
	s := open(1000, t.TempDir())
	if _, fetched, err := Warm(context.Background(), s, hashOf(page)); err != nil || !fetched {
		t.Fatalf("Warm = %v, %v", fetched, err)
	}
	mustGet(t, s, page)
	if n := r.gets.Load(); n != 1 {
		t.Fatalf("backend read %d times, want 1", n)
	}
}
