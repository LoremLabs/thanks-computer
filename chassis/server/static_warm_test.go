package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/filecas"
	"github.com/loremlabs/thanks-computer/chassis/server/static"
)

// farStore is a remote file store: no local paths, and it counts its reads.
type farStore struct {
	mu   sync.Mutex
	m    map[string]string
	gets int
	down bool
}

func (s *farStore) Name() string                              { return "far" }
func (s *farStore) Put(context.Context, string, []byte) error { return nil }
func (s *farStore) Exists(context.Context, string) (bool, error) {
	return true, nil
}
func (s *farStore) Get(_ context.Context, hash string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets++
	if s.down {
		return nil, errors.New("store down")
	}
	b, ok := s.m[hash]
	if !ok {
		return nil, filecas.ErrNotFound
	}
	return []byte(b), nil
}
func (s *farStore) add(body string) string {
	sum := sha256.Sum256([]byte(body))
	h := hex.EncodeToString(sum[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[h] = body
	return h
}
func (s *farStore) reads() int { s.mu.Lock(); defer s.mu.Unlock(); return s.gets }

type warmRig struct {
	far   *farStore
	store filecas.Store
	db    *sql.DB
	ix    *static.Index
	w     *staticWarmer
	dir   string
}

func newWarmRig(t *testing.T, diskBytes int64) *warmRig {
	t.Helper()
	far := &farStore{m: map[string]string{}}
	name := "far-" + t.Name()
	filecas.Register(name, func(filecas.StoreConfig) (filecas.Store, error) { return far, nil })
	dir := t.TempDir()
	// No memory cache, so a read that is not on disk reaches the far store.
	store, err := filecas.Open(name, filecas.StoreConfig{DiskCacheDir: dir, DiskCacheBytes: diskBytes})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`
		CREATE TABLE tenants (tenant_id TEXT, slug TEXT, revoked_at TEXT);
		CREATE TABLE stacks (tenant_id TEXT, name TEXT, active_version INTEGER);
		CREATE TABLE stack_files (version_id INTEGER, path TEXT, content TEXT, content_hash TEXT);
		INSERT INTO tenants VALUES ('t1','acme',NULL);
		INSERT INTO stacks VALUES ('t1','web',1);`); err != nil {
		t.Fatal(err)
	}
	ix := static.NewIndex("", zap.NewNop())
	return &warmRig{far: far, store: store, db: db, ix: ix, dir: dir,
		w: newStaticWarmer(ix, store, zap.NewNop())}
}

func (r *warmRig) file(t *testing.T, version int, path, body string) {
	t.Helper()
	if _, err := r.db.Exec(`INSERT INTO stack_files VALUES (?,?,'',?)`, version, "FILES/"+path, r.far.add(body)); err != nil {
		t.Fatal(err)
	}
}

func (r *warmRig) activate(t *testing.T, version int) {
	t.Helper()
	if _, err := r.db.Exec(`UPDATE stacks SET active_version = ?`, version); err != nil {
		t.Fatal(err)
	}
	if err := r.ix.RebuildTenant(r.db); err != nil {
		t.Fatal(err)
	}
}

func (r *warmRig) page(t *testing.T, path, want string) {
	t.Helper()
	s := boundedReads{Store: r.store, budget: time.Second}
	if got := body(t, staticResultBody(context.Background(), r.ix, s, nil, reqInTenant(t, path, "web", "acme", ""))); got != want {
		t.Fatalf("%s = %q, want %q", path, got, want)
	}
}

// Deploy, deploy again, roll back: no visitor waits for the far store.
func TestStaticWarmDeployAndRollback(t *testing.T) {
	r := newWarmRig(t, 1<<20)
	r.file(t, 1, "a.html", "a one")
	r.file(t, 1, "same.html", "same")
	r.file(t, 1, "_data/private.html", "private")
	r.file(t, 2, "a.html", "a two")
	r.file(t, 2, "same.html", "same")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.w.run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	waitReads := func(n int) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			if files, _ := filecas.DiskCacheUsage(r.store); files == n {
				break
			} else if time.Now().After(end) {
				t.Fatalf("%d files on disk, want %d", files, n)
			}
		}
		if got := r.far.reads(); got != n {
			t.Fatalf("far store read %d times, want %d", got, n)
		}
	}

	r.activate(t, 1)
	r.w.kick()
	waitReads(2) // not the private file
	r.page(t, "/a.html", "a one")

	r.activate(t, 2)
	r.w.kick()
	waitReads(3) // only what changed
	r.page(t, "/a.html", "a two")

	r.activate(t, 1)
	r.page(t, "/a.html", "a one")
	r.page(t, "/same.html", "same")
	if got := r.far.reads(); got != 3 {
		t.Fatalf("far store read %d times after the rollback, want 3", got)
	}
}

func TestStaticWarmStopsWhenStoreIsDown(t *testing.T) {
	r := newWarmRig(t, 1<<20)
	for i := range 500 {
		r.file(t, 1, fmt.Sprintf("p%d.html", i), fmt.Sprint(i))
	}
	r.activate(t, 1)
	r.far.down = true
	r.w.pass(context.Background())
	if got := r.far.reads(); got < staticWarmFailures || got > staticWarmFailures+2*staticWarmConcurrency {
		t.Fatalf("%d reads of a store that is down, want about %d", got, staticWarmFailures)
	}
}

func TestStaticWarmKeepsToItsBudgetAndSkipsHugeFiles(t *testing.T) {
	r := newWarmRig(t, 10_000) // a pass covers 5,000; one file at most 1,000
	r.file(t, 1, "aaa-huge.html", strings.Repeat("h", 1001))
	for i := range 40 {
		r.file(t, 1, fmt.Sprintf("p%02d.html", i), strings.Repeat("x", 498)+fmt.Sprintf("%02d", i))
	}
	r.activate(t, 1)
	r.w.pass(context.Background())
	_, size := filecas.DiskCacheUsage(r.store)
	if limit := int64(5000 + 500*staticWarmConcurrency); size < 4500 || size > limit {
		t.Fatalf("warmed %d bytes, want 5000 to %d", size, limit)
	}
	before := r.far.reads()
	r.w.pass(context.Background())
	if extra := r.far.reads() - before; extra != 0 {
		t.Fatalf("a second pass over the same version read the far store %d times", extra)
	}
}

func TestStaticWarmOffWithoutDiskCache(t *testing.T) {
	r := newWarmRig(t, 0)
	if r.w != nil {
		t.Fatal("a warmer without a disk cache")
	}
	r.w.kick() // nil-safe: the reload hook calls it either way
	if newStaticWarmer(r.ix, nil, zap.NewNop()) != nil {
		t.Fatal("a warmer without a store")
	}
}

// A reader that does not mark its context (mail, git, print) leaves no file.
func TestUnmarkedReadLeavesNothingOnDisk(t *testing.T) {
	r := newWarmRig(t, 1<<20)
	h := r.far.add("Dear Ada")
	if _, err := r.store.Get(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	_ = filepath.Walk(r.dir, func(p string, i os.FileInfo, _ error) error {
		if i != nil && !i.IsDir() {
			t.Errorf("left %s", p)
		}
		return nil
	})
}
