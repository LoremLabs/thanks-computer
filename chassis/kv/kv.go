// Package kv is a thin, tenant-scoped wrapper over the configured key-value
// store backend that backs the op-writable key-value ops (txco://kv/*). It is the only
// general, mutable, op-writable persistence in the chassis — distinct from
// the immutable filecas/continuation/artifact stores and the secret store.
//
// The same store.Store interface is satisfied by boltdb (embedded, on-disk)
// and redis (shared, networked — native TTL + atomic ops), selected by
// --kvstore. This wrapper adds the three things the raw store doesn't give us:
//
//   - Tenant + namespace scoping: every key is composed as
//     <tenant>/<namespace>/<userkey>. The tenant comes from the trusted
//     request scope (never the mutable _txc.tenant); the namespace is an
//     organizational prefix (default = the routed stack), not a security
//     boundary.
//   - JSON values: callers store/retrieve arbitrary JSON, not opaque bytes.
//   - Uniform TTL: values are wrapped with an optional expiry and
//     lazy-expired on read, AND WriteOptions.TTL is passed so native
//     backends (redis) also GC. Persistent keys (the default) carry no
//     expiry. A configurable max-TTL clamps requested TTLs downward.
package kv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kvtools/valkeyrie/store"
)

// segMax bounds each key segment (tenant / namespace / userkey).
const segMax = 256

// ReservedNamespacePrefix marks KV namespaces the chassis owns for its own
// indexes (e.g. the txco://blob name index lives in "_txc.blob"). Author-
// facing writers — the txco://kv/* ops, KV/ seed packs — refuse them so a
// stack can neither read a chassis index as plain KV nor have a pack's
// delete-missing pass wipe it. Same reservation idiom as the `_txc.*`
// envelope namespace and the `_sys` tenant slug.
const ReservedNamespacePrefix = "_txc"

// IsReservedNamespace reports whether ns is chassis-reserved: exactly the
// prefix, or the prefix followed by "." (so "_txc", "_txc.blob" are reserved
// while an author's "_txcfoo" is not).
func IsReservedNamespace(ns string) bool {
	return ns == ReservedNamespacePrefix || strings.HasPrefix(ns, ReservedNamespacePrefix+".")
}

// Pair is one live (non-expired) entry of a namespace listing: the bare user
// key and its JSON value.
type Pair struct {
	Key   string
	Value json.RawMessage
}

// casAttempts bounds the compare-and-swap retry loop (Incr, CAS) under contention.
const casAttempts = 5

// ErrContention is what Incr and CAS return (wrapped) when every attempt of
// that loop lost its race to another writer. Nothing was written; the caller
// may simply try again.
var ErrContention = errors.New("kv: contention")

// DefaultListLimit / MaxListLimit bound a single ListKeysPage response. The
// underlying store.List has no native cursor (it returns the whole namespace),
// so the window caps the RESPONSE size, not the read. Requests above the max are
// clamped down; a non-positive request uses the default.
const (
	DefaultListLimit = 200
	MaxListLimit     = 200
)

// KV is a tenant-scoped view over the underlying key-value store.
type KV struct {
	s        store.Store
	maxValue int           // value-size cap in bytes; 0 = unlimited
	maxTTL   time.Duration // ttl ceiling; 0 = unlimited
	now      func() time.Time
}

// wrapper is the stored envelope: the caller's JSON value plus an optional
// absolute expiry (unix seconds; 0/absent = persistent).
type wrapper struct {
	V   json.RawMessage `json:"v"`
	Exp int64           `json:"exp,omitempty"`
}

// New returns a KV over s. maxValueBytes/maxTTL of 0 mean unlimited.
func New(s store.Store, maxValueBytes int, maxTTL time.Duration) *KV {
	return &KV{s: s, maxValue: maxValueBytes, maxTTL: maxTTL, now: time.Now}
}

// segOK validates a single key segment: non-empty, bounded, and free of
// the '/' separator and control characters so the composed key is
// unambiguous and a caller cannot escape its namespace.
func segOK(s string) bool {
	if s == "" || len(s) > segMax {
		return false
	}
	for _, r := range s {
		if r == '/' || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func (k *KV) fullKey(tenant, ns, key string) (string, error) {
	if !segOK(tenant) {
		return "", fmt.Errorf("kv: invalid tenant scope")
	}
	if !segOK(ns) {
		return "", fmt.Errorf("kv: invalid namespace %q", ns)
	}
	if !segOK(key) {
		return "", fmt.Errorf("kv: invalid key %q", key)
	}
	return tenant + "/" + ns + "/" + key, nil
}

func (k *KV) clampTTL(ttl time.Duration) time.Duration {
	if ttl < 0 {
		return 0
	}
	if k.maxTTL > 0 && ttl > k.maxTTL {
		return k.maxTTL
	}
	return ttl
}

// expired reports whether w has a set expiry that has passed.
func (k *KV) expired(w wrapper) bool {
	return w.Exp != 0 && k.now().Unix() >= w.Exp
}

// Get returns the JSON value for (tenant, ns, key). found is false for a
// missing or lazily-expired key (no error in either case).
func (k *KV) Get(ctx context.Context, tenant, ns, key string) (value json.RawMessage, found bool, err error) {
	if k == nil || k.s == nil {
		return nil, false, errors.New("kv: store not configured")
	}
	fk, err := k.fullKey(tenant, ns, key)
	if err != nil {
		return nil, false, err
	}
	pair, gerr := k.s.Get(ctx, fk, nil)
	if gerr != nil {
		if errors.Is(gerr, store.ErrKeyNotFound) {
			return nil, false, nil
		}
		return nil, false, gerr
	}
	var w wrapper
	if uerr := json.Unmarshal(pair.Value, &w); uerr != nil {
		return nil, false, fmt.Errorf("kv: decode %q: %w", key, uerr)
	}
	if k.expired(w) {
		_ = k.s.Delete(ctx, fk) // best-effort lazy GC; ignore races
		return nil, false, nil
	}
	return w.V, true, nil
}

// MaxBatchItems bounds one GetMany, SetMany or DeleteMany. Unlike a list
// window it is a refusal, not a clamp: a dropped read would look exactly like
// a missing key, and a dropped write or delete would be lost silently.
const MaxBatchItems = 200

// Ref names one key for GetMany: a namespace and a user key under the call's
// tenant.
type Ref struct {
	Namespace string
	Key       string
}

// Hit is one GetMany result: the JSON value, and whether the key was live.
type Hit struct {
	Value json.RawMessage
	Found bool
}

// multiGetter is the batch read a backend may offer beyond store.Store
// (redisstore and boltstore GetMulti): one pair per key, positionally, nil for
// a miss.
type multiGetter interface {
	GetMulti(ctx context.Context, keys []string) ([]*store.KVPair, error)
}

// batchWriter is the atomic batch write a backend may offer beyond
// store.Store: redisstore runs PutMulti as one Lua script and DeleteMulti as
// one multi-key DEL; boltstore runs each in one bbolt transaction. SetMany and
// DeleteMany require it — they refuse rather than fall back to separate
// writes, which could leave a batch half-applied.
type batchWriter interface {
	PutMulti(ctx context.Context, pairs []*store.KVPair, opts []*store.WriteOptions) error
	DeleteMulti(ctx context.Context, keys []string) error
}

// GetMany reads refs under one tenant and returns one Hit per ref, in order;
// a repeated ref is read and reported twice. Every ref is validated before
// anything is read, so an invalid one fails the whole call instead of
// yielding a partial answer, and more than MaxBatchItems refs is refused for
// the same reason. Missing and lazily-expired keys are Found=false, as with
// Get. A backend with a batch read serves the call in one round trip per
// chunk (redis MGET) or one transaction (boltdb); any other reads key by key.
func (k *KV) GetMany(ctx context.Context, tenant string, refs []Ref) ([]Hit, error) {
	if k == nil || k.s == nil {
		return nil, errors.New("kv: store not configured")
	}
	if len(refs) > MaxBatchItems {
		return nil, fmt.Errorf("kv: %d keys exceeds the %d-key cap", len(refs), MaxBatchItems)
	}
	fks := make([]string, len(refs))
	for i, r := range refs {
		fk, err := k.fullKey(tenant, r.Namespace, r.Key)
		if err != nil {
			return nil, err
		}
		fks[i] = fk
	}
	hits := make([]Hit, len(refs))
	if len(refs) == 0 {
		return hits, nil
	}
	pairs, err := k.readMany(ctx, fks)
	if err != nil {
		return nil, err
	}
	for i, p := range pairs {
		if p == nil {
			continue
		}
		var w wrapper
		if uerr := json.Unmarshal(p.Value, &w); uerr != nil {
			return nil, fmt.Errorf("kv: decode %q: %w", refs[i].Key, uerr)
		}
		if k.expired(w) {
			_ = k.s.Delete(ctx, fks[i]) // best-effort lazy GC, as in Get
			continue
		}
		hits[i] = Hit{Value: w.V, Found: true}
	}
	return hits, nil
}

// readMany fetches the stored pairs for composed keys, positionally (nil for a
// miss) — through the backend's batch read when it has one.
func (k *KV) readMany(ctx context.Context, fks []string) ([]*store.KVPair, error) {
	if mg, ok := k.s.(multiGetter); ok {
		pairs, err := mg.GetMulti(ctx, fks)
		if err != nil {
			return nil, err
		}
		if len(pairs) != len(fks) {
			return nil, fmt.Errorf("kv: batch read returned %d values for %d keys", len(pairs), len(fks))
		}
		return pairs, nil
	}
	pairs := make([]*store.KVPair, len(fks))
	for i, fk := range fks {
		p, err := k.s.Get(ctx, fk, nil)
		if err != nil {
			if errors.Is(err, store.ErrKeyNotFound) {
				continue
			}
			return nil, err
		}
		pairs[i] = p
	}
	return pairs, nil
}

// Write is one SetMany entry: a JSON value for a key, with an optional TTL
// (<= 0 is persistent; a positive TTL is clamped as in Set).
type Write struct {
	Namespace string
	Key       string
	Value     json.RawMessage
	TTL       time.Duration
}

// SetMany writes every entry under one tenant atomically: all land or none
// does, and no reader sees part of the batch. Every entry is validated first —
// key and namespace segments, valid JSON, the value-size cap — and a key may
// appear only once, since a batch that writes one key twice has no single
// answer. More than MaxBatchItems entries, or a backend without an atomic
// batch write, is refused.
func (k *KV) SetMany(ctx context.Context, tenant string, writes []Write) error {
	bw, err := k.batchTarget(len(writes))
	if err != nil {
		return err
	}
	pairs := make([]*store.KVPair, len(writes))
	opts := make([]*store.WriteOptions, len(writes))
	seen := make(map[string]bool, len(writes))
	for i, w := range writes {
		fk, err := k.fullKey(tenant, w.Namespace, w.Key)
		if err != nil {
			return err
		}
		if seen[fk] {
			return fmt.Errorf("kv: key %q in namespace %q appears twice in one batch", w.Key, w.Namespace)
		}
		seen[fk] = true
		if !json.Valid(w.Value) {
			return fmt.Errorf("kv: value for %q is not valid JSON", w.Key)
		}
		if k.maxValue > 0 && len(w.Value) > k.maxValue {
			return fmt.Errorf("kv: value for %q is %d bytes, over the cap %d", w.Key, len(w.Value), k.maxValue)
		}
		blob, wo := k.encode(w.Value, w.TTL)
		pairs[i] = &store.KVPair{Key: fk, Value: blob}
		opts[i] = wo
	}
	if len(writes) == 0 {
		return nil
	}
	return bw.PutMulti(ctx, pairs, opts)
}

// DeleteMany removes every ref under one tenant atomically. Missing keys are
// not an error and a repeated ref is harmless. Refs are validated first; more
// than MaxBatchItems, or a backend without an atomic batch write, is refused.
func (k *KV) DeleteMany(ctx context.Context, tenant string, refs []Ref) error {
	bw, err := k.batchTarget(len(refs))
	if err != nil {
		return err
	}
	keys := make([]string, len(refs))
	for i, r := range refs {
		fk, err := k.fullKey(tenant, r.Namespace, r.Key)
		if err != nil {
			return err
		}
		keys[i] = fk
	}
	if len(refs) == 0 {
		return nil
	}
	return bw.DeleteMulti(ctx, keys)
}

// batchTarget is what SetMany and DeleteMany share: a configured store with an
// atomic batch write, and a batch within MaxBatchItems.
func (k *KV) batchTarget(n int) (batchWriter, error) {
	if k == nil || k.s == nil {
		return nil, errors.New("kv: store not configured")
	}
	if n > MaxBatchItems {
		return nil, fmt.Errorf("kv: %d keys exceeds the %d-key cap", n, MaxBatchItems)
	}
	bw, ok := k.s.(batchWriter)
	if !ok {
		return nil, errors.New("kv: the configured store has no atomic batch write")
	}
	return bw, nil
}

// Set writes value at (tenant, ns, key). A ttl <= 0 stores a persistent
// key (no expiry); a positive ttl is clamped to maxTTL.
func (k *KV) Set(ctx context.Context, tenant, ns, key string, value json.RawMessage, ttl time.Duration) error {
	if k == nil || k.s == nil {
		return errors.New("kv: store not configured")
	}
	fk, err := k.fullKey(tenant, ns, key)
	if err != nil {
		return err
	}
	if !json.Valid(value) {
		return errors.New("kv: value is not valid JSON")
	}
	if k.maxValue > 0 && len(value) > k.maxValue {
		return fmt.Errorf("kv: value %d bytes exceeds cap %d", len(value), k.maxValue)
	}
	blob, wo := k.encode(value, ttl)
	return k.s.Put(ctx, fk, blob, wo)
}

// Delete removes (tenant, ns, key). A missing key is not an error.
func (k *KV) Delete(ctx context.Context, tenant, ns, key string) error {
	if k == nil || k.s == nil {
		return errors.New("kv: store not configured")
	}
	fk, err := k.fullKey(tenant, ns, key)
	if err != nil {
		return err
	}
	if derr := k.s.Delete(ctx, fk); derr != nil && !errors.Is(derr, store.ErrKeyNotFound) {
		return derr
	}
	return nil
}

// listAll returns all live (non-expired) entries under (tenant, ns), order
// unspecified — the shared read behind ListKeys, ListKeysPage and ListPairs.
// The composed <tenant>/<ns>/ prefix is stripped so callers get bare user keys;
// values are unwrapped to the caller's JSON.
func (k *KV) listAll(ctx context.Context, tenant, ns string) ([]Pair, error) {
	if k == nil || k.s == nil {
		return nil, errors.New("kv: store not configured")
	}
	if !segOK(tenant) {
		return nil, fmt.Errorf("kv: invalid tenant scope")
	}
	if !segOK(ns) {
		return nil, fmt.Errorf("kv: invalid namespace %q", ns)
	}
	prefix := tenant + "/" + ns + "/"
	pairs, err := k.s.List(ctx, prefix, nil)
	if err != nil {
		if errors.Is(err, store.ErrKeyNotFound) {
			return nil, nil // namespace has no keys
		}
		return nil, err
	}
	var out []Pair
	for _, p := range pairs {
		// Backends differ on whether List returns full or directory-relative
		// keys; TrimPrefix yields the bare user key either way. A residual '/'
		// would mean a deeper path (segOK forbids '/' in user keys) — skip it.
		key := strings.TrimPrefix(p.Key, prefix)
		if key == "" || strings.ContainsRune(key, '/') {
			continue
		}
		var w wrapper
		if json.Unmarshal(p.Value, &w) != nil {
			continue // not ours / corrupt — invisible to listings, like Get
		}
		if k.expired(w) {
			continue
		}
		out = append(out, Pair{Key: key, Value: w.V})
	}
	return out, nil
}

// listKeysAll is listAll projected to bare keys.
func (k *KV) listKeysAll(ctx context.Context, tenant, ns string) ([]string, error) {
	pairs, err := k.listAll(ctx, tenant, ns)
	if err != nil || pairs == nil {
		return nil, err
	}
	keys := make([]string, 0, len(pairs))
	for _, p := range pairs {
		keys = append(keys, p.Key)
	}
	return keys, nil
}

// ListKeys returns the user keys currently stored under (tenant, ns) — the
// namespace view the declarative store-seed reconciler needs to find which
// managed keys a re-applied pack dropped. Lazily-expired keys are filtered
// (parity with Get); order is unspecified; an empty namespace yields nil.
func (k *KV) ListKeys(ctx context.Context, tenant, ns string) ([]string, error) {
	return k.listKeysAll(ctx, tenant, ns)
}

// ListPairs returns every live entry under (tenant, ns) with its value — the
// read behind a chassis-owned index (the blob name index) that needs the rows,
// not just the keys. Both backends already fetch values on List, so this costs
// no extra round trip over ListKeys. Order is unspecified; an empty namespace
// yields nil.
func (k *KV) ListPairs(ctx context.Context, tenant, ns string) ([]Pair, error) {
	return k.listAll(ctx, tenant, ns)
}

// ListKeysPage returns a stable, windowed page of the user keys under
// (tenant, ns), sorted ascending. It returns up to `limit` keys (clamped to
// MaxListLimit; a non-positive limit uses DefaultListLimit) that sort strictly
// AFTER the `after` cursor (empty = from the start), plus `next`: the cursor to
// pass on the following call, or "" when the namespace is exhausted.
//
// The backing store.List has no native cursor (redis SCANs to exhaustion,
// boltdb walks the bucket), so this fetches all keys then sorts + slices — the
// window bounds the RESPONSE, not the underlying read. Fine for the modest
// namespaces this serves; a truly large namespace pays a full in-memory sort per
// page. Deterministic order makes the `after` cursor a stable resume point even
// as keys are added/removed between pages.
func (k *KV) ListKeysPage(ctx context.Context, tenant, ns, after string, limit int) (keys []string, next string, err error) {
	pairs, next, err := k.ListPairsPage(ctx, tenant, ns, after, limit)
	if err != nil {
		return nil, "", err
	}
	for _, p := range pairs {
		keys = append(keys, p.Key)
	}
	return keys, next, nil
}

// ListPairsPage is ListKeysPage with the values: the same stable, windowed,
// key-sorted page and cursor, each key carrying its JSON value. The values
// cost nothing extra — listAll has already read them — so it pays exactly
// ListKeysPage's full-namespace read per page.
func (k *KV) ListPairsPage(ctx context.Context, tenant, ns, after string, limit int) (page []Pair, next string, err error) {
	all, err := k.listAll(ctx, tenant, ns)
	if err != nil {
		return nil, "", err
	}
	if limit <= 0 || limit > MaxListLimit {
		limit = DefaultListLimit
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Key < all[j].Key })
	// First index strictly greater than the cursor (0 when after == "", since
	// every non-empty key sorts after "").
	i := sort.Search(len(all), func(j int) bool { return all[j].Key > after })
	end := min(i+limit, len(all))
	page = append([]Pair(nil), all[i:end]...)
	if end < len(all) {
		next = all[end-1].Key // more remain; resume strictly after the last returned key
	}
	return page, next, nil
}

// mutator is the read-modify-write a backend may offer beyond store.Store, in
// one transaction (boltstore): fn is given the stored bytes, nil if there are
// none, and returns the bytes to store. An error from fn writes nothing.
type mutator interface {
	Mutate(ctx context.Context, key string, fn func(old []byte) ([]byte, error)) error
}

// counter is the integer add a backend may do itself (redisstore, one script),
// on a value in wrapper's format. now and exp are unix seconds: a value whose
// expiry is at or before now counts as 0, and the sum is stored with exp and
// the native ttl (0 = persistent); with window, a live value that has an expiry
// keeps that one instead. ok=false is a value it leaves alone, for Incr's own
// loop to judge: not a plain integer, or past what it can add exactly.
type counter interface {
	IncrValue(ctx context.Context, key string, delta, now, exp int64, ttl time.Duration, window bool) (n int64, ok bool, err error)
}

// incremented is the sum of delta and the integer stored as old (0 when there
// is none or it has expired), and the bytes and options to store it with. With
// window, a live value that has an expiry keeps it.
func (k *KV) incremented(key string, old []byte, delta int64, ttl time.Duration, window bool) (int64, []byte, *store.WriteOptions, error) {
	var cur, exp int64
	if old != nil {
		var w wrapper
		if json.Unmarshal(old, &w) != nil {
			return 0, nil, nil, fmt.Errorf("kv: incr on corrupt value at %q", key)
		}
		if !k.expired(w) { // expired → cur stays 0 (reset)
			if json.Unmarshal(w.V, &cur) != nil {
				return 0, nil, nil, fmt.Errorf("kv: incr on non-integer value at %q", key)
			}
			if window {
				exp = w.Exp
			}
		}
	}
	next := cur + delta
	if (delta > 0 && next < cur) || (delta < 0 && next > cur) {
		return 0, nil, nil, fmt.Errorf("kv: incr would overflow at %q", key)
	}
	sum := json.RawMessage(strconv.FormatInt(next, 10))
	if exp != 0 {
		blob, _ := json.Marshal(wrapper{V: sum, Exp: exp})
		return next, blob, &store.WriteOptions{TTL: time.Duration(exp-k.now().Unix()) * time.Second}, nil
	}
	blob, wo := k.encode(sum, ttl)
	return next, blob, wo, nil
}

// Incr atomically adds delta to an integer value (creating it at delta if
// absent or expired) and returns the new value. A positive ttl (clamped) is
// (re)applied on each increment; without one the value becomes persistent.
//
// Both shipped backends add in one step, so callers at once all count. Only a
// store that can't, or a value the backend left alone (see counter), goes
// through a compare-and-swap loop, which can end in ErrContention.
func (k *KV) Incr(ctx context.Context, tenant, ns, key string, delta int64, ttl time.Duration) (int64, error) {
	return k.incr(ctx, tenant, ns, key, delta, ttl, false)
}

// IncrWindow is Incr for a fixed window: ttl starts a clock only when the
// counter has none running, so the first increment sets when it expires and
// later ones leave that alone.
func (k *KV) IncrWindow(ctx context.Context, tenant, ns, key string, delta int64, ttl time.Duration) (int64, error) {
	return k.incr(ctx, tenant, ns, key, delta, ttl, true)
}

func (k *KV) incr(ctx context.Context, tenant, ns, key string, delta int64, ttl time.Duration, window bool) (int64, error) {
	if k == nil || k.s == nil {
		return 0, errors.New("kv: store not configured")
	}
	fk, err := k.fullKey(tenant, ns, key)
	if err != nil {
		return 0, err
	}
	switch s := k.s.(type) {
	case mutator:
		var next int64
		err := s.Mutate(ctx, fk, func(old []byte) (blob []byte, err error) {
			next, blob, _, err = k.incremented(key, old, delta, ttl, window)
			return blob, err
		})
		if err != nil {
			return 0, err
		}
		return next, nil
	case counter:
		ttl := k.clampTTL(ttl)
		now, exp := k.now(), int64(0)
		if ttl > 0 {
			exp = now.Add(ttl).Unix()
		}
		if n, ok, err := s.IncrValue(ctx, fk, delta, now.Unix(), exp, ttl, window); err != nil || ok {
			return n, err
		}
	}
	for attempt := 0; attempt < casAttempts; attempt++ {
		var old []byte
		pair, gerr := k.s.Get(ctx, fk, nil)
		switch {
		case gerr == nil:
			old = pair.Value // CAS against the existing pair (replaces expired too)
		case errors.Is(gerr, store.ErrKeyNotFound):
			pair = nil // create
		default:
			return 0, gerr
		}
		next, blob, wo, ierr := k.incremented(key, old, delta, ttl, window)
		if ierr != nil {
			return 0, ierr
		}
		ok, _, perr := k.s.AtomicPut(ctx, fk, blob, pair, wo)
		if perr != nil {
			if errors.Is(perr, store.ErrKeyExists) || errors.Is(perr, store.ErrKeyModified) {
				continue // lost the race; re-read and retry
			}
			return 0, perr
		}
		if ok {
			return next, nil
		}
	}
	return 0, fmt.Errorf("kv: incr contention on %q: %w", key, ErrContention)
}

// CAS is check-and-set: write newVal at (tenant, ns, key) only if the current
// value passes the check, using the store's atomic compare so it stays
// race-safe under concurrency. With expectAbsent=true it writes only if the
// key is absent (a create-if-missing / lock primitive); otherwise it writes
// only if the current value equals `expected`. Returns whether it swapped and
// the value now in the store (newVal if swapped, else the existing value —
// nil if the key was absent).
func (k *KV) CAS(ctx context.Context, tenant, ns, key string, expectAbsent bool, expected, newVal json.RawMessage, ttl time.Duration) (swapped bool, current json.RawMessage, err error) {
	if k == nil || k.s == nil {
		return false, nil, errors.New("kv: store not configured")
	}
	fk, ferr := k.fullKey(tenant, ns, key)
	if ferr != nil {
		return false, nil, ferr
	}
	if !json.Valid(newVal) {
		return false, nil, errors.New("kv: value is not valid JSON")
	}
	if k.maxValue > 0 && len(newVal) > k.maxValue {
		return false, nil, fmt.Errorf("kv: value %d bytes exceeds cap %d", len(newVal), k.maxValue)
	}
	if !expectAbsent && !json.Valid(expected) {
		return false, nil, errors.New("kv: expected is not valid JSON")
	}

	for attempt := 0; attempt < casAttempts; attempt++ {
		var curVal json.RawMessage
		var prev *store.KVPair
		live := false // key exists AND is not expired

		pair, gerr := k.s.Get(ctx, fk, nil)
		switch {
		case gerr == nil:
			prev = pair // CAS against the existing pair (replaces an expired one too)
			var w wrapper
			if json.Unmarshal(pair.Value, &w) == nil && !k.expired(w) {
				live, curVal = true, w.V
			}
		case errors.Is(gerr, store.ErrKeyNotFound):
			prev = nil
		default:
			return false, nil, gerr
		}

		pass := !live // expectAbsent: pass iff the key isn't live
		if !expectAbsent {
			pass = live && jsonEqual(curVal, expected)
		}
		if !pass {
			return false, curVal, nil // check failed — report the actual current
		}

		blob, wo := k.encode(newVal, ttl)
		ok, _, perr := k.s.AtomicPut(ctx, fk, blob, prev, wo)
		if perr != nil {
			if errors.Is(perr, store.ErrKeyExists) || errors.Is(perr, store.ErrKeyModified) {
				continue // raced between read and write; re-read and re-check
			}
			return false, nil, perr
		}
		if ok {
			return true, newVal, nil
		}
	}
	return false, nil, fmt.Errorf("kv: cas contention on %q: %w", key, ErrContention)
}

// jsonEqual reports whether two JSON values are semantically equal (ignoring
// whitespace and object key order). Falls back to a raw byte compare if either
// side doesn't parse.
func jsonEqual(a, b json.RawMessage) bool {
	var av, bv any
	if json.Unmarshal(a, &av) != nil || json.Unmarshal(b, &bv) != nil {
		return bytes.Equal(a, b)
	}
	return reflect.DeepEqual(av, bv)
}

// encode wraps value with an optional expiry and returns the stored bytes
// plus the WriteOptions (native TTL) — nil for a persistent key.
func (k *KV) encode(value json.RawMessage, ttl time.Duration) ([]byte, *store.WriteOptions) {
	ttl = k.clampTTL(ttl)
	w := wrapper{V: value}
	var wo *store.WriteOptions
	if ttl > 0 {
		w.Exp = k.now().Add(ttl).Unix()
		wo = &store.WriteOptions{TTL: ttl}
	}
	blob, _ := json.Marshal(w) // wrapper marshals cleanly (V is valid JSON)
	return blob, wo
}

// ParseTTLSeconds converts an integer-seconds WITH param to a Duration.
// Zero or negative → 0 (persistent).
func ParseTTLSeconds(secs int64) time.Duration {
	if secs <= 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}
