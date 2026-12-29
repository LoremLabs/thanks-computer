package boltstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"strconv"
	"time"

	"go.etcd.io/bbolt"
)

// Hashes (chassis/kv's hasher). Each is a bucket of its own, named by its
// key, inside a top-level bucket beside the values' (hashBucket), so a
// listing of values never meets one. A hash's bucket keeps its fields, and
// its length under lenKey and any expiry under expKey, which no field can
// be: chassis/kv refuses control characters in a field.

var (
	lenKey = []byte{0}
	expKey = []byte{0, 1} // absolute, unix milliseconds; absent = none
)

// hashNow is the clock expiries are read against; a var for tests.
var hashNow = time.Now

// hashBucket is the name of the top-level bucket that holds the hashes.
func (b *Store) hashBucket() []byte {
	return append(append([]byte{}, b.boltBucket...), "\x00hashes"...)
}

func hashLen(h *bbolt.Bucket) int {
	if h == nil {
		return 0
	}
	v := h.Get(lenKey)
	if len(v) != 8 {
		return 0
	}
	return int(binary.BigEndian.Uint64(v))
}

func setHashLen(h *bbolt.Bucket, n int) error {
	var v [8]byte
	binary.BigEndian.PutUint64(v[:], uint64(n))
	return h.Put(lenKey, v[:])
}

// hashExpired reports whether h has an expiry that has passed.
func hashExpired(h *bbolt.Bucket) bool {
	v := h.Get(expKey)
	return len(v) == 8 && hashNow().UnixMilli() >= int64(binary.BigEndian.Uint64(v))
}

// expireHash sets h to expire ttl from now. A ttl <= 0 leaves the expiry it
// has, or has not.
func expireHash(h *bbolt.Bucket, ttl time.Duration) error {
	if ttl <= 0 {
		return nil
	}
	var v [8]byte
	binary.BigEndian.PutUint64(v[:], uint64(hashNow().Add(ttl).UnixMilli()))
	return h.Put(expKey, v[:])
}

// hashOf is the hash key's bucket in tx, or nil: there is none, or it has
// expired.
func (b *Store) hashOf(tx *bbolt.Tx, key string) *bbolt.Bucket {
	top := tx.Bucket(b.hashBucket())
	if top == nil {
		return nil
	}
	h := top.Bucket([]byte(key))
	if h == nil || hashExpired(h) {
		return nil
	}
	return h
}

// hashFor is the hash key's bucket in tx, made if need be. An expired one is
// replaced by an empty one.
func (b *Store) hashFor(tx *bbolt.Tx, key string) (*bbolt.Bucket, error) {
	top, err := tx.CreateBucketIfNotExists(b.hashBucket())
	if err != nil {
		return nil, err
	}
	if h := top.Bucket([]byte(key)); h != nil && hashExpired(h) {
		if err := top.DeleteBucket([]byte(key)); err != nil {
			return nil, err
		}
	}
	return top.CreateBucketIfNotExists([]byte(key))
}

// putField sets field in h, counting it if it is new.
func putField(h *bbolt.Bucket, field string, value []byte) error {
	isNew := h.Get([]byte(field)) == nil
	if err := h.Put([]byte(field), append([]byte{}, value...)); err != nil {
		return err
	}
	if isNew {
		return setHashLen(h, hashLen(h)+1)
	}
	return nil
}

// delField removes field from h, and reports whether it was there.
func delField(h *bbolt.Bucket, field string) (bool, error) {
	if h == nil || h.Get([]byte(field)) == nil {
		return false, nil
	}
	if err := h.Delete([]byte(field)); err != nil {
		return false, err
	}
	return true, setHashLen(h, hashLen(h)-1)
}

// dropIfEmpty removes the hash key once it has no fields, as Redis does.
func (b *Store) dropIfEmpty(tx *bbolt.Tx, key string) error {
	if h := b.hashOf(tx, key); h != nil && hashLen(h) == 0 {
		return tx.Bucket(b.hashBucket()).DeleteBucket([]byte(key))
	}
	return nil
}

func (b *Store) view(fn func(tx *bbolt.Tx) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	db, err := b.getDBHandle()
	if err != nil {
		return err
	}
	defer b.releaseDBHandle()
	return db.View(fn)
}

func (b *Store) update(fn func(tx *bbolt.Tx) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	db, err := b.getDBHandle()
	if err != nil {
		return err
	}
	defer b.releaseDBHandle()
	return db.Update(fn)
}

// HashRead reads fields of hashes and lengths of hashes in one transaction.
func (b *Store) HashRead(_ context.Context, keys, fields, lens []string) ([][]byte, []int, error) {
	vals := make([][]byte, len(keys))
	ns := make([]int, len(lens))
	err := b.view(func(tx *bbolt.Tx) error {
		for i, key := range keys {
			h := b.hashOf(tx, key)
			if h == nil {
				continue
			}
			if v := h.Get([]byte(fields[i])); v != nil {
				vals[i] = append([]byte{}, v...)
			}
		}
		for i, key := range lens {
			ns[i] = hashLen(b.hashOf(tx, key))
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return vals, ns, nil
}

// HashAdd sets field in key if absent, while key and counted hold fewer
// than max fields, in one transaction.
func (b *Store) HashAdd(ctx context.Context, key, field string, value []byte, max int, counted []string) (int, error) {
	return b.HashAddTTL(ctx, key, field, value, max, counted, 0)
}

// HashAddTTL is HashAdd that, when it sets the field, also sets the hash to
// expire ttl from now (<= 0: leaves its expiry alone).
func (b *Store) HashAddTTL(_ context.Context, key, field string, value []byte, max int, counted []string, ttl time.Duration) (int, error) {
	r := 0
	err := b.update(func(tx *bbolt.Tx) error {
		if h := b.hashOf(tx, key); h != nil && h.Get([]byte(field)) != nil {
			return nil
		}
		if max > 0 {
			n := hashLen(b.hashOf(tx, key))
			for _, c := range counted {
				n += hashLen(b.hashOf(tx, c))
			}
			if n >= max {
				r = -1
				return nil
			}
		}
		h, err := b.hashFor(tx, key)
		if err != nil {
			return err
		}
		r = 1
		if err := putField(h, field, value); err != nil {
			return err
		}
		return expireHash(h, ttl)
	})
	return r, err
}

// HashMove moves fromField of from to toField of to, in one transaction.
func (b *Store) HashMove(_ context.Context, from, fromField, to, toField string, value []byte) (bool, error) {
	moved := false
	err := b.update(func(tx *bbolt.Tx) error {
		ok, err := delField(b.hashOf(tx, from), fromField)
		if err != nil || !ok {
			return err
		}
		if err := b.dropIfEmpty(tx, from); err != nil {
			return err
		}
		h, err := b.hashFor(tx, to)
		if err != nil {
			return err
		}
		moved = true
		return putField(h, toField, value)
	})
	return moved, err
}

// HashSet sets fields in key, in one transaction.
func (b *Store) HashSet(ctx context.Context, key string, fields []string, values [][]byte) error {
	return b.HashSetTTL(ctx, key, fields, values, 0)
}

// HashSetTTL is HashSet that also sets the hash to expire ttl from now (<= 0:
// leaves its expiry alone).
func (b *Store) HashSetTTL(_ context.Context, key string, fields []string, values [][]byte, ttl time.Duration) error {
	return b.update(func(tx *bbolt.Tx) error {
		h, err := b.hashFor(tx, key)
		if err != nil {
			return err
		}
		for i, f := range fields {
			if err := putField(h, f, values[i]); err != nil {
				return err
			}
		}
		return expireHash(h, ttl)
	})
}

// HashIncr adds by to the integer at field of key (0 if absent), in one
// transaction, and sets the hash to expire ttl from now (<= 0: leaves its
// expiry alone); with window, only a hash that has no expiry. ok is false, and
// nothing is written, when the value is not an integer or the sum would overflow.
func (b *Store) HashIncr(_ context.Context, key, field string, by int64, ttl time.Duration, window bool) (n int64, ok bool, err error) {
	err = b.update(func(tx *bbolt.Tx) error {
		var cur int64
		if h := b.hashOf(tx, key); h != nil {
			if v := h.Get([]byte(field)); v != nil {
				c, perr := strconv.ParseInt(string(v), 10, 64)
				if perr != nil || strconv.FormatInt(c, 10) != string(v) {
					return nil
				}
				cur = c
			}
		}
		if (by > 0 && cur > math.MaxInt64-by) || (by < 0 && cur < math.MinInt64-by) {
			return nil
		}
		h, err := b.hashFor(tx, key)
		if err != nil {
			return err
		}
		n, ok = cur+by, true
		if err := putField(h, field, strconv.AppendInt(nil, n, 10)); err != nil {
			return err
		}
		if window && h.Get(expKey) != nil {
			return nil
		}
		return expireHash(h, ttl)
	})
	if err != nil {
		return 0, false, err
	}
	return n, ok, nil
}

// HashAll returns every field and value of key, and how many there are, in
// one transaction; past max fields it returns only the number.
func (b *Store) HashAll(_ context.Context, key string, max int) (fields []string, vals [][]byte, n int, err error) {
	err = b.view(func(tx *bbolt.Tx) error {
		h := b.hashOf(tx, key)
		if n = hashLen(h); n == 0 || n > max {
			return nil
		}
		return h.ForEach(func(k, v []byte) error {
			if k[0] != 0 { // lenKey, expKey
				fields = append(fields, string(k))
				vals = append(vals, append([]byte{}, v...))
			}
			return nil
		})
	})
	return fields, vals, n, err
}

// HashDel removes fields from key.
func (b *Store) HashDel(_ context.Context, key string, fields []string) (int, error) {
	n := 0
	err := b.update(func(tx *bbolt.Tx) error {
		h := b.hashOf(tx, key)
		for _, f := range fields {
			ok, err := delField(h, f)
			if err != nil {
				return err
			}
			if ok {
				n++
			}
		}
		return b.dropIfEmpty(tx, key)
	})
	return n, err
}

// HashScan returns up to limit fields of key, in order, after cursor (the
// last field of the page before).
func (b *Store) HashScan(_ context.Context, key, cursor string, limit int) ([]string, [][]byte, string, error) {
	var (
		fields []string
		vals   [][]byte
		next   string
	)
	err := b.view(func(tx *bbolt.Tx) error {
		h := b.hashOf(tx, key)
		if h == nil {
			return nil
		}
		c := h.Cursor()
		k, v := c.First()
		if cursor != "" {
			k, v = c.Seek([]byte(cursor))
			if k != nil && bytes.Equal(k, []byte(cursor)) {
				k, v = c.Next()
			}
		}
		for ; k != nil; k, v = c.Next() {
			if k[0] == 0 { // lenKey, expKey
				continue
			}
			if len(fields) == limit {
				next = fields[len(fields)-1]
				return nil
			}
			fields = append(fields, string(k))
			vals = append(vals, append([]byte{}, v...))
		}
		return nil
	})
	return fields, vals, next, err
}

// HashDrop removes the hashes whole.
func (b *Store) HashDrop(_ context.Context, keys []string) error {
	return b.update(func(tx *bbolt.Tx) error {
		top := tx.Bucket(b.hashBucket())
		if top == nil {
			return nil
		}
		for _, key := range keys {
			if top.Bucket([]byte(key)) == nil {
				continue
			}
			if err := top.DeleteBucket([]byte(key)); err != nil {
				return err
			}
		}
		return nil
	})
}
