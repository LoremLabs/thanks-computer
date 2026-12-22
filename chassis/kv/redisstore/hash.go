package redisstore

import (
	"context"
	"fmt"
	"strconv"

	redis "github.com/redis/go-redis/v9"
)

// Hashes (chassis/kv's hasher), as native redis hashes under the same
// composed keys as values. Each method is one round trip: HashRead a
// pipeline, HashAdd and HashMove a script each (hashAddScript,
// hashMoveScript).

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
	keys := make([]string, 0, 1+len(counted))
	keys = append(keys, normalize(key))
	for _, c := range counted {
		keys = append(keys, normalize(c))
	}
	n, err := r.hadd.Run(ctx, r.client, keys, field, value, strconv.Itoa(max)).Int()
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
	nk := normalize(key)
	args := func(from, to int) []any {
		a := make([]any, 0, 2*(to-from))
		for i := from; i < to; i++ {
			a = append(a, fields[i], values[i])
		}
		return a
	}
	if len(fields) <= hsetChunk {
		return r.client.HSet(ctx, nk, args(0, len(fields))...).Err()
	}
	_, err := r.client.TxPipelined(ctx, func(p redis.Pipeliner) error {
		for from := 0; from < len(fields); from += hsetChunk {
			p.HSet(ctx, nk, args(from, min(from+hsetChunk, len(fields)))...)
		}
		return nil
	})
	return err
}

// hsetChunk caps the fields of one HSET, as mgetChunk does an MGET's keys.
const hsetChunk = 500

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
