package filecas

import (
	"fmt"

	"go.uber.org/zap"
)

// StoreConfig carries backend-selecting options resolved from chassis
// config. The file backend uses FileDir; the S3 fields are the fleet
// overlay seam (unused in open core). CacheBytes/MaxEntryBytes configure
// the LRU that Open wraps around any backend.
type StoreConfig struct {
	FileDir string

	// Reserved for the out-of-tree S3-compatible backend (fleet overlay).
	S3Bucket string
	S3Prefix string

	// CacheBytes is the in-memory LRU budget (bytes) fronting Get. 0
	// disables the cache (pure pass-through to the backend).
	CacheBytes int64
	// MaxEntryBytes is the per-entry cache guard: a blob larger than this
	// is served straight from the backend and never cached, so one large
	// file can't evict the whole cache. 0 means no per-entry guard.
	MaxEntryBytes int64

	// DiskCacheDir / DiskCacheBytes configure the disk cache between the
	// memory LRU and a remote backend (diskcache.go). 0 bytes disables it. A
	// backend whose blobs are local files never gets one.
	DiskCacheDir   string
	DiskCacheBytes int64
	Logger         *zap.Logger // optional
}

// Constructor builds a backend Store from resolved config.
type Constructor func(StoreConfig) (Store, error)

// registry maps backend name → constructor. Backends self-register via
// init() (see filestore). The "file" backend is built in; an additional
// backend in a separate package registers itself the same way.
var registry = map[string]Constructor{}

// Register adds a backend constructor. Called from a backend package's
// init(); the chassis activates a backend with a blank import.
func Register(name string, c Constructor) {
	registry[name] = c
}

// Open constructs the named backend and, when CacheBytes > 0, wraps it in
// the byte-bounded LRU. Unknown name is a startup error listing what is
// available.
func Open(name string, cfg StoreConfig) (Store, error) {
	c, ok := registry[name]
	if !ok {
		avail := make([]string, 0, len(registry))
		for k := range registry {
			avail = append(avail, k)
		}
		return nil, fmt.Errorf("filecas: unknown store %q (available: %v)", name, avail)
	}
	s, err := c(cfg)
	if err != nil {
		return nil, err
	}
	if _, local := capability[PathProvider](s); cfg.DiskCacheBytes > 0 && !local {
		d, derr := newDiskCache(s, cfg.DiskCacheDir, cfg.DiskCacheBytes, cfg.Logger)
		switch {
		case derr == nil:
			s = d
		case cfg.Logger != nil:
			// A cache is no reason not to start.
			cfg.Logger.Error("filecas disk cache off", zap.String("dir", cfg.DiskCacheDir), zap.Error(derr))
		}
	}
	if cfg.CacheBytes > 0 {
		s = newCachedStore(s, cfg.CacheBytes, cfg.MaxEntryBytes)
	}
	return s, nil
}
