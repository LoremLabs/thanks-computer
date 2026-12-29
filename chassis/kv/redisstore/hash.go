package redisstore

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	redis "github.com/redis/go-redis/v9"
)

// Hashes (chassis/kv's hasher), as native redis hashes under the same
// composed keys as values. Each method is one round trip: HashRead a
// pipeline, HashAdd, HashMove, HashIncr and HashAll a script each (lua.go).
// A hash's expiry is redis's own, on its key.

// HashRead reads fields of hashes, one HMGET per hash, and lengths of
// hashes, one HLEN each, in one pipeline.
func (r *Store) HashRead(ctx context.Context, keys, fields, lens []string) ([][]byte, []int, error) {
	type want struct {
		fields []string
		at     []int // positions in keys
	}
	var order []string
	byKey := map[string]*want{}
	for i, k := range keys {
		nk := normalize(k)
		w := byKey[nk]
		if w == nil {
			w = &want{}
			byKey[nk] = w
			order = append(order, nk)
		}
		w.fields = append(w.fields, fields[i])
		w.at = append(w.at, i)
	}
	pipe := r.client.Pipeline()
	gets := make([]*redis.SliceCmd, len(order))
	for i, nk := range order {
		gets[i] = pipe.HMGet(ctx, nk, byKey[nk].fields...)
	}
	lcmds := make([]*redis.IntCmd, len(lens))
	for i, k := range lens {
		lcmds[i] = pipe.HLen(ctx, normalize(k))
	}
	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		return nil, nil, err
	}
	vals := make([][]byte, len(keys))
	for i, nk := range order {
		replies, err := gets[i].Result()
		if err != nil {
			return nil, nil, err
		}
		w := byKey[nk]
		if len(replies) != len(w.at) {
			return nil, nil, fmt.Errorf("redis: HMGET returned %d values for %d fields", len(replies), len(w.at))
		}
		for j, reply := range replies {
			if s, ok := reply.(string); ok {
				vals[w.at[j]] = []byte(s)
			}
		}
	}
	ns := make([]int, len(lens))
	for i, c := range lcmds {
		n, err := c.Result()
		if err != nil {
			return nil, nil, err
		}
		ns[i] = int(n)
	}
	return vals, ns, nil
}

// HashAdd runs hashAddScript.
func (r *Store) HashAdd(ctx context.Context, key, field string, value []byte, max int, counted []string) (int, error) {
	return r.HashAddTTL(ctx, key, field, value, max, counted, 0)
}

// HashAddTTL is HashAdd that, when it sets the field, also sets the hash to
// expire ttl from now (<= 0: leaves its expiry alone).
func (r *Store) HashAddTTL(ctx context.Context, key, field string, value []byte, max int, counted []string, ttl time.Duration) (int, error) {
	keys := make([]string, 0, 1+len(counted))
	keys = append(keys, normalize(key))
	for _, c := range counted {
		keys = append(keys, normalize(c))
	}
	n, err := r.hadd.Run(ctx, r.client, keys, field, value, strconv.Itoa(max), formatMilli(ttl)).Int()
	if err != nil {
		return 0, err
	}
	return n, nil
}

// HashMove runs hashMoveScript.
func (r *Store) HashMove(ctx context.Context, from, fromField, to, toField string, value []byte) (bool, error) {
	n, err := r.hmove.Run(ctx, r.client, []string{normalize(from), normalize(to)}, fromField, toField, value).Int()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// HashSet is one HSET of every field, or, past hsetChunk fields, a
// MULTI/EXEC of several, so a reader sees all of them or none.
func (r *Store) HashSet(ctx context.Context, key string, fields []string, values [][]byte) error {
	return r.HashSetTTL(ctx, key, fields, values, 0)
}

// HashSetTTL is HashSet that, in the same MULTI/EXEC, also sets the hash to
// expire ttl from now (<= 0: leaves its expiry alone).
func (r *Store) HashSetTTL(ctx context.Context, key string, fields []string, values [][]byte, ttl time.Duration) error {
	nk := normalize(key)
	args := func(from, to int) []any {
		a := make([]any, 0, 2*(to-from))
		for i := from; i < to; i++ {
			a = append(a, fields[i], values[i])
		}
		return a
	}
	if len(fields) <= hsetChunk && ttl <= 0 {
		return r.client.HSet(ctx, nk, args(0, len(fields))...).Err()
	}
	_, err := r.client.TxPipelined(ctx, func(p redis.Pipeliner) error {
		for from := 0; from < len(fields); from += hsetChunk {
			p.HSet(ctx, nk, args(from, min(from+hsetChunk, len(fields)))...)
		}
		if ttl > 0 {
			p.PExpire(ctx, nk, max(ttl, time.Millisecond))
		}
		return nil
	})
	return err
}

// hsetChunk caps the fields of one HSET, as mgetChunk does an MGET's keys.
const hsetChunk = 500

// formatMilli is ttl for a script's PEXPIRE: "0" for none, else at least "1".
func formatMilli(ttl time.Duration) string {
	if ttl <= 0 {
		return "0"
	}
	return strconv.FormatInt(max(ttl.Milliseconds(), 1), 10)
}

// formatFlag is b for a script: "1" or "0".
func formatFlag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// HashIncr runs hashIncrScript. ok is false, and nothing is written, when the
// value is not an integer or the sum would overflow.
func (r *Store) HashIncr(ctx context.Context, key, field string, by int64, ttl time.Duration, window bool) (n int64, ok bool, err error) {
	n, err = r.hincr.Run(ctx, r.client, []string{normalize(key)}, field, by, formatMilli(ttl), formatFlag(window)).Int64()
	if err != nil {
		if m := err.Error(); strings.Contains(m, "not an integer") || strings.Contains(m, "overflow") {
			return 0, false, nil
		}
		return 0, false, err
	}
	return n, true, nil
}

// HashAll runs hashAllScript: every field and value of key, and how many
// there are; past max fields, only the number.
func (r *Store) HashAll(ctx context.Context, key string, max int) ([]string, [][]byte, int, error) {
	reply, err := r.hall.Run(ctx, r.client, []string{normalize(key)}, max).Slice()
	if err != nil {
		return nil, nil, 0, err
	}
	if len(reply) != 2 {
		return nil, nil, 0, fmt.Errorf("redis: a hash read returned %d parts, not 2", len(reply))
	}
	n, nok := reply[0].(int64)
	flat, fok := reply[1].([]any)
	if !nok || !fok || len(flat)%2 != 0 {
		return nil, nil, 0, fmt.Errorf("redis: a hash read returned %T and %T", reply[0], reply[1])
	}
	fields := make([]string, 0, len(flat)/2)
	vals := make([][]byte, 0, len(flat)/2)
	for i := 0; i < len(flat); i += 2 {
		f, fok := flat[i].(string)
		v, vok := flat[i+1].(string)
		if !fok || !vok {
			return nil, nil, 0, fmt.Errorf("redis: a hash read returned a %T for a field and a %T for its value", flat[i], flat[i+1])
		}
		fields = append(fields, f)
		vals = append(vals, []byte(v))
	}
	return fields, vals, int(n), nil
}

// HashDel is HDEL.
func (r *Store) HashDel(ctx context.Context, key string, fields []string) (int, error) {
	n, err := r.client.HDel(ctx, normalize(key), fields...).Result()
	return int(n), err
}

// HashScan is HSCAN, its cursor redis's own ("" for "0", and "" again at
// the end).
func (r *Store) HashScan(ctx context.Context, key, cursor string, limit int) ([]string, [][]byte, string, error) {
	var cur uint64
	if cursor != "" {
		c, err := strconv.ParseUint(cursor, 10, 64)
		if err != nil {
			return nil, nil, "", fmt.Errorf("redis: a hash cursor is not one: %q", cursor)
		}
		cur = c
	}
	flat, next, err := r.client.HScan(ctx, normalize(key), cur, "", int64(limit)).Result()
	if err != nil {
		return nil, nil, "", err
	}
	if len(flat)%2 != 0 {
		return nil, nil, "", fmt.Errorf("redis: HSCAN returned %d items, not pairs", len(flat))
	}
	fields := make([]string, 0, len(flat)/2)
	vals := make([][]byte, 0, len(flat)/2)
	for i := 0; i < len(flat); i += 2 {
		fields = append(fields, flat[i])
		vals = append(vals, []byte(flat[i+1]))
	}
	out := ""
	if next != 0 {
		out = strconv.FormatUint(next, 10)
	}
	return fields, vals, out, nil
}

// HashDrop is one multi-key DEL.
func (r *Store) HashDrop(ctx context.Context, keys []string) error {
	nk := make([]string, len(keys))
	for i, k := range keys {
		nk[i] = normalize(k)
	}
	return r.client.Del(ctx, nk...).Err()
}
