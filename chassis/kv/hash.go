package kv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// Hashes: a key that holds fields, each a JSON value, read and written one
// field at a time, so a set of thousands costs a reader or a writer only the
// fields it names. They are for the chassis's own records (the members of an
// IRC room), not for ops: there is no txco://kv op over them.
//
// A hash is (tenant, namespace, key), as a value is, but give hashes a
// namespace of their own: a namespace listing reads values, and would not
// see a hash in it. Fields are what a key may be (segOK). Values are raw
// JSON, with no expiry; a hash has none either, and lasts until HDrop.
//
// Redis keeps each as a native hash; boltdb as a bucket of its own.

// ErrHashFull is HAdd finding the hashes it counts already at their max.
var ErrHashFull = errors.New("kv: the hash is full")

// HField names a field of a hash: the hash's key, under the call's tenant
// and namespace, and the field.
type HField struct {
	Key   string
	Field string
}

// hasher is the hash a backend offers beyond store.Store, on composed keys
// (redisstore and boltstore). Every method is one round trip, or one
// transaction.
type hasher interface {
	// HashRead returns the value of each (keys[i], fields[i]), positionally,
	// nil where absent, and the number of fields of each of lens.
	HashRead(ctx context.Context, keys, fields, lens []string) ([][]byte, []int, error)
	// HashAdd sets field in key if it is absent, while key and counted
	// together hold fewer than max fields (max <= 0: no limit). It returns
	// 1 when it set it, 0 when the field was there, -1 when full.
	HashAdd(ctx context.Context, key, field string, value []byte, max int, counted []string) (int, error)
	// HashMove removes fromField from from and sets toField in to, both or
	// neither; neither when fromField is absent.
	HashMove(ctx context.Context, from, fromField, to, toField string, value []byte) (bool, error)
	// HashSet sets fields[i] to values[i] in key, there or not.
	HashSet(ctx context.Context, key string, fields []string, values [][]byte) error
	// HashDel removes fields from key and returns how many there were.
	HashDel(ctx context.Context, key string, fields []string) (int, error)
	// HashScan returns a page of key's fields and values from cursor ("" to
	// start), and the cursor for the next page ("" at the end). A field
	// may come twice across pages, never not at all.
	HashScan(ctx context.Context, key, cursor string, limit int) ([]string, [][]byte, string, error)
	// HashDrop removes the hashes whole.
	HashDrop(ctx context.Context, keys []string) error
}

// DefaultScanLimit is HScan's page when asked for none.
const DefaultScanLimit = 500

func (k *KV) hashes() (hasher, error) {
	if k == nil || k.s == nil {
		return nil, errors.New("kv: store not configured")
	}
	h, ok := k.s.(hasher)
	if !ok {
		return nil, errors.New("kv: the configured store has no hashes")
	}
	return h, nil
}

func (k *KV) hashValue(field string, value json.RawMessage) error {
	if !segOK(field) {
		return fmt.Errorf("kv: invalid field %q", field)
	}
	if !json.Valid(value) {
		return fmt.Errorf("kv: value for field %q is not valid JSON", field)
	}
	if k.maxValue > 0 && len(value) > k.maxValue {
		return fmt.Errorf("kv: value for field %q is %d bytes, over the cap %d", field, len(value), k.maxValue)
	}
	return nil
}

// HRead reads fields of hashes in ns, and the lengths of the hashes named
// in lens, in one round trip: a value per field, positionally, nil where
// absent, and a length per hash, 0 for one that doesn't exist. Together
// they may name at most MaxBatchItems.
func (k *KV) HRead(ctx context.Context, tenant, ns string, fields []HField, lens []string) ([]json.RawMessage, []int, error) {
	h, err := k.hashes()
	if err != nil {
		return nil, nil, err
	}
	if len(fields)+len(lens) > MaxBatchItems {
		return nil, nil, fmt.Errorf("kv: %d reads exceeds the %d cap", len(fields)+len(lens), MaxBatchItems)
	}
	keys := make([]string, len(fields))
	names := make([]string, len(fields))
	for i, f := range fields {
		fk, err := k.fullKey(tenant, ns, f.Key)
		if err != nil {
			return nil, nil, err
		}
		if !segOK(f.Field) {
			return nil, nil, fmt.Errorf("kv: invalid field %q", f.Field)
		}
		keys[i], names[i] = fk, f.Field
	}
	lks := make([]string, len(lens))
	for i, l := range lens {
		fk, err := k.fullKey(tenant, ns, l)
		if err != nil {
			return nil, nil, err
		}
		lks[i] = fk
	}
	if len(keys) == 0 && len(lks) == 0 {
		return []json.RawMessage{}, []int{}, nil
	}
	raw, n, err := h.HashRead(ctx, keys, names, lks)
	if err != nil {
		return nil, nil, err
	}
	if len(raw) != len(keys) || len(n) != len(lks) {
		return nil, nil, fmt.Errorf("kv: hash read returned %d values and %d lengths for %d and %d", len(raw), len(n), len(keys), len(lks))
	}
	out := make([]json.RawMessage, len(raw))
	for i, b := range raw {
		if b != nil {
			out[i] = json.RawMessage(b)
		}
	}
	return out, n, nil
}

// HAdd sets field in the hash key if it is absent, while key and the
// hashes counted with it hold fewer than max fields in all (max <= 0: no
// limit), as one step. added is false when the field was there already,
// which it leaves as it is; a full hash is ErrHashFull.
func (k *KV) HAdd(ctx context.Context, tenant, ns, key, field string, value json.RawMessage, max int, counted ...string) (added bool, err error) {
	h, err := k.hashes()
	if err != nil {
		return false, err
	}
	fk, err := k.fullKey(tenant, ns, key)
	if err != nil {
		return false, err
	}
	if err := k.hashValue(field, value); err != nil {
		return false, err
	}
	cks := make([]string, len(counted))
	for i, c := range counted {
		if cks[i], err = k.fullKey(tenant, ns, c); err != nil {
			return false, err
		}
	}
	r, err := h.HashAdd(ctx, fk, field, value, max, cks)
	switch {
	case err != nil:
		return false, err
	case r < 0:
		return false, ErrHashFull
	}
	return r > 0, nil
}

// HMove removes fromField from the hash from and sets toField to value in
// the hash to, as one step: both, or, when fromField is absent, neither
// (moved is false).
func (k *KV) HMove(ctx context.Context, tenant, ns, from, fromField, to, toField string, value json.RawMessage) (moved bool, err error) {
	h, err := k.hashes()
	if err != nil {
		return false, err
	}
	ff, err := k.fullKey(tenant, ns, from)
	if err != nil {
		return false, err
	}
	tf, err := k.fullKey(tenant, ns, to)
	if err != nil {
		return false, err
	}
	if !segOK(fromField) {
		return false, fmt.Errorf("kv: invalid field %q", fromField)
	}
	if err := k.hashValue(toField, value); err != nil {
		return false, err
	}
	return h.HashMove(ctx, ff, fromField, tf, toField, value)
}

// HSet sets fields in the hash key, there or not, as one step.
func (k *KV) HSet(ctx context.Context, tenant, ns, key string, fields map[string]json.RawMessage) error {
	h, err := k.hashes()
	if err != nil {
		return err
	}
	fk, err := k.fullKey(tenant, ns, key)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(fields))
	vals := make([][]byte, 0, len(fields))
	for f, v := range fields {
		if err := k.hashValue(f, v); err != nil {
			return err
		}
		names = append(names, f)
		vals = append(vals, v)
	}
	if len(names) == 0 {
		return nil
	}
	return h.HashSet(ctx, fk, names, vals)
}

// HDel removes fields from the hash key, and returns how many of them it
// had.
func (k *KV) HDel(ctx context.Context, tenant, ns, key string, fields ...string) (int, error) {
	h, err := k.hashes()
	if err != nil {
		return 0, err
	}
	fk, err := k.fullKey(tenant, ns, key)
	if err != nil {
		return 0, err
	}
	if len(fields) > MaxBatchItems {
		return 0, fmt.Errorf("kv: %d fields exceeds the %d cap", len(fields), MaxBatchItems)
	}
	for _, f := range fields {
		if !segOK(f) {
			return 0, fmt.Errorf("kv: invalid field %q", f)
		}
	}
	if len(fields) == 0 {
		return 0, nil
	}
	return h.HashDel(ctx, fk, fields)
}

// HScan returns a page of the hash key's fields, each as a Pair (its Key
// the field), in no order, from cursor ("" to start), and the cursor for
// the next page, "" after the last. A field may come twice across pages,
// as fields change while it reads; one that is there throughout comes at
// least once. limit is a hint (<= 0: DefaultScanLimit).
func (k *KV) HScan(ctx context.Context, tenant, ns, key, cursor string, limit int) (page []Pair, next string, err error) {
	h, err := k.hashes()
	if err != nil {
		return nil, "", err
	}
	fk, err := k.fullKey(tenant, ns, key)
	if err != nil {
		return nil, "", err
	}
	if limit <= 0 {
		limit = DefaultScanLimit
	}
	fields, values, next, err := h.HashScan(ctx, fk, cursor, limit)
	if err != nil {
		return nil, "", err
	}
	if len(fields) != len(values) {
		return nil, "", fmt.Errorf("kv: hash scan returned %d values for %d fields", len(values), len(fields))
	}
	page = make([]Pair, len(fields))
	for i := range fields {
		page[i] = Pair{Key: fields[i], Value: json.RawMessage(values[i])}
	}
	return page, next, nil
}

// HDrop removes the hashes keys whole. A hash that doesn't exist is not an
// error.
func (k *KV) HDrop(ctx context.Context, tenant, ns string, keys ...string) error {
	h, err := k.hashes()
	if err != nil {
		return err
	}
	if len(keys) > MaxBatchItems {
		return fmt.Errorf("kv: %d keys exceeds the %d-key cap", len(keys), MaxBatchItems)
	}
	fks := make([]string, len(keys))
	for i, key := range keys {
		if fks[i], err = k.fullKey(tenant, ns, key); err != nil {
			return err
		}
	}
	if len(fks) == 0 {
		return nil
	}
	return h.HashDrop(ctx, fks)
}
