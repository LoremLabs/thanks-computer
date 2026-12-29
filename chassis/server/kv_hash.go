package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/jsonx"
	kvstore "github.com/loremlabs/thanks-computer/chassis/kv"
	"github.com/loremlabs/thanks-computer/chassis/operation"
	"github.com/loremlabs/thanks-computer/chassis/processor"
)

// kv_hash.go holds the handler bodies for the hash ops (txco://kv/hset, hadd,
// hget, hgetall, hscan, hincr, hlen, hdel, hdrop): one key that holds many
// fields, each a JSON value read and written on its own. Scope, `into`,
// `value`/`from` and errors are kv.go's. Hashes are stored apart from values
// (kvstore.HashNamespace), so kv/set and kv/hset of one name never meet.

// kvHashCall is what every hash op resolves first.
type kvHashCall struct {
	tenant, ns, key string
	meta            []byte
	into            string
}

func kvHash(ctx context.Context, op string, in []byte) (c kvHashCall, err error) {
	if c.key, err = kvKey(ctx, op); err != nil {
		return c, err
	}
	tenant, ns, err := kvScope(ctx, in)
	if err != nil {
		return c, err
	}
	if c.ns, err = kvstore.HashNamespace(ns); err != nil {
		return c, err
	}
	c.tenant = tenant
	c.meta = []byte(operation.MetaFromContext(ctx))
	c.into = intoPath(c.meta, "_kv")
	return c, nil
}

func (c kvHashCall) field(op string) (string, error) {
	f := gjson.GetBytes(c.meta, "field").String()
	if f == "" {
		return "", fmt.Errorf("%s: missing `field`", op)
	}
	return f, nil
}

// fieldNames reads `fields`, an array of names, or the one `field`. Too many
// are refused, not clamped: a dropped one would read as absent.
func (c kvHashCall) fieldNames(op string) ([]string, error) {
	fs := gjson.GetBytes(c.meta, "fields")
	one := gjson.GetBytes(c.meta, "field").Exists()
	switch {
	case fs.Exists() && one:
		return nil, fmt.Errorf("%s: give `field` or `fields`, not both", op)
	case one:
		f, err := c.field(op)
		return []string{f}, err
	case !fs.IsArray():
		return nil, fmt.Errorf("%s: need `field`, or `fields`, an array of names", op)
	}
	arr := fs.Array()
	if len(arr) > kvstore.MaxBatchItems {
		return nil, fmt.Errorf("%s: %d fields exceeds the %d-field cap; split the batch", op, len(arr), kvstore.MaxBatchItems)
	}
	names := make([]string, len(arr))
	for i, f := range arr {
		if f.Type != gjson.String || f.String() == "" {
			return nil, fmt.Errorf("%s: field %d: want a name", op, i)
		}
		names[i] = f.String()
	}
	return names, nil
}

func kvFail(err error) (event.Payload, error) { return kvErr(err.Error()), err }

func kvEmpty() (event.Payload, error) { return event.Payload{Raw: `{}`, Type: event.JSON}, nil }

func kvJSON(b *jsonx.Builder) (event.Payload, error) {
	return event.Payload{Raw: b.String(), Type: event.JSON}, nil
}

// kvHSet sets fields of a hash as one step: `fields`, an object of names to
// values, or one `field` with `value` or `from`. A `ttl` sets the whole hash
// to expire that many seconds from now; without one its expiry is left alone.
func kvHSet(ctx context.Context, k *kvstore.KV, in []byte) (event.Payload, error) {
	const op = "kv/hset"
	c, err := kvHash(ctx, op, in)
	if err != nil {
		return kvFail(err)
	}
	set := map[string]json.RawMessage{}
	fs := gjson.GetBytes(c.meta, "fields")
	switch {
	case fs.Exists() && gjson.GetBytes(c.meta, "field").Exists():
		return kvFail(fmt.Errorf("%s: give `field` or `fields`, not both", op))
	case fs.IsObject():
		fs.ForEach(func(name, v gjson.Result) bool {
			set[name.String()] = json.RawMessage(v.Raw)
			return true
		})
	case fs.Exists():
		return kvFail(fmt.Errorf("%s: `fields` must be an object of names to values", op))
	default:
		f, err := c.field(op)
		if err != nil {
			return kvFail(err)
		}
		raw, err := kvNewValue(c.meta, in)
		if err != nil {
			return kvFail(fmt.Errorf("%s: %w", op, err))
		}
		set[f] = json.RawMessage(raw)
	}
	ttl := kvstore.ParseTTLSeconds(gjson.GetBytes(c.meta, "ttl").Int())
	if err := k.HSetTTL(ctx, c.tenant, c.ns, c.key, set, ttl); err != nil {
		return kvFail(err)
	}
	var n int64
	for _, v := range set {
		n += int64(len(v))
	}
	chargePerMiB(ctx, n, processor.FuelCostKVPerMiB, in)
	return kvEmpty()
}

// kvHAdd sets `field` only if the hash hasn't it, and, given `max`, only
// while the hash holds fewer fields than that. It writes {added, full} at
// `into`: a full hash is an answer, not an error. `ttl` counts only when it
// adds.
func kvHAdd(ctx context.Context, k *kvstore.KV, in []byte) (event.Payload, error) {
	const op = "kv/hadd"
	c, err := kvHash(ctx, op, in)
	if err != nil {
		return kvFail(err)
	}
	f, err := c.field(op)
	if err != nil {
		return kvFail(err)
	}
	raw, err := kvNewValue(c.meta, in)
	if err != nil {
		return kvFail(fmt.Errorf("%s: %w", op, err))
	}
	limit := 0
	if m := gjson.GetBytes(c.meta, "max"); m.Exists() {
		// A bad max must not read as "no limit".
		if limit, err = strconv.Atoi(m.String()); err != nil || limit < 1 {
			return kvFail(fmt.Errorf("%s: `max` must be a whole number, 1 or more", op))
		}
	}
	ttl := kvstore.ParseTTLSeconds(gjson.GetBytes(c.meta, "ttl").Int())
	added, err := k.HAddTTL(ctx, c.tenant, c.ns, c.key, f, json.RawMessage(raw), limit, ttl)
	full := errors.Is(err, kvstore.ErrHashFull)
	if err != nil && !full {
		return kvFail(err)
	}
	resp := jsonx.NewObject()
	resp.Set(c.into+".added", added)
	resp.Set(c.into+".full", full)
	return kvJSON(resp)
}

// kvHGet reads fields. One `field` lands at `into` as kv/get's value does,
// with the same optional `fallback`. `fields`, an array of names, writes
// {fields: {name: value}, count}: a field the hash hasn't is not there.
func kvHGet(ctx context.Context, k *kvstore.KV, in []byte) (event.Payload, error) {
	const op = "kv/hget"
	c, err := kvHash(ctx, op, in)
	if err != nil {
		return kvFail(err)
	}
	names, err := c.fieldNames(op)
	if err != nil {
		return kvFail(err)
	}
	refs := make([]kvstore.HField, len(names))
	for i, f := range names {
		refs[i] = kvstore.HField{Key: c.key, Field: f}
	}
	vals, _, err := k.HRead(ctx, c.tenant, c.ns, refs, nil)
	if err != nil {
		return kvFail(err)
	}
	if !gjson.GetBytes(c.meta, "fields").Exists() {
		resp := jsonx.NewObject()
		if vals[0] != nil {
			resp.SetRaw(c.into, string(vals[0]))
		} else if fb := gjson.GetBytes(c.meta, "fallback"); fb.Exists() {
			resp.SetRaw(c.into, fb.Raw)
		}
		return kvJSON(resp)
	}
	found := make([]kvstore.Pair, 0, len(names))
	seen := make(map[string]bool, len(names))
	for i, v := range vals {
		if v != nil && !seen[names[i]] {
			seen[names[i]] = true
			found = append(found, kvstore.Pair{Key: names[i], Value: v})
		}
	}
	return kvFields(ctx, c, found, in)
}

// kvHGetAll reads a whole hash, as it was at one moment, into {fields, count}.
// One of more than kvstore.MaxBatchItems fields is refused; kv/hscan pages it.
func kvHGetAll(ctx context.Context, k *kvstore.KV, in []byte) (event.Payload, error) {
	const op = "kv/hgetall"
	c, err := kvHash(ctx, op, in)
	if err != nil {
		return kvFail(err)
	}
	all, err := k.HAll(ctx, c.tenant, c.ns, c.key)
	if err != nil {
		var big *kvstore.HashTooLargeError
		if errors.As(err, &big) {
			err = fmt.Errorf("%s: %w; read it with kv/hscan", op, err)
		}
		return kvFail(err)
	}
	return kvFields(ctx, c, all, in)
}

// kvFields writes {fields: {name: value}, count} at the call's `into`. The
// object is built whole, not by path: a name may hold a dot.
func kvFields(ctx context.Context, c kvHashCall, pairs []kvstore.Pair, in []byte) (event.Payload, error) {
	obj := make(map[string]json.RawMessage, len(pairs))
	var n int64
	for _, p := range pairs {
		obj[p.Key] = p.Value
		n += int64(len(p.Value))
	}
	blob, err := json.Marshal(obj)
	if err != nil {
		return kvFail(fmt.Errorf("kv: encoding fields: %w", err))
	}
	resp := jsonx.NewObject()
	resp.SetRaw(c.into+".fields", string(blob))
	resp.Set(c.into+".count", len(pairs))
	chargePerMiB(ctx, n, processor.FuelCostKVPerMiB, in)
	return kvJSON(resp)
}

// kvHScan reads a page of a hash of any size into {rows: [{field, value}],
// next, count}. `after` is the cursor the last page's `next` gave, "" at the
// end. `limit` (default and maximum kvstore.MaxListLimit) is a hint: redis
// may return more, or fewer, or none with pages still to come.
func kvHScan(ctx context.Context, k *kvstore.KV, in []byte) (event.Payload, error) {
	c, err := kvHash(ctx, "kv/hscan", in)
	if err != nil {
		return kvFail(err)
	}
	limit := int(gjson.GetBytes(c.meta, "limit").Int())
	if limit <= 0 || limit > kvstore.MaxListLimit {
		limit = kvstore.MaxListLimit
	}
	page, next, err := k.HScan(ctx, c.tenant, c.ns, c.key, gjson.GetBytes(c.meta, "after").String(), limit)
	if err != nil {
		return kvFail(err)
	}
	var rows strings.Builder
	var n int64
	rows.WriteByte('[')
	for i, p := range page {
		if i > 0 {
			rows.WriteByte(',')
		}
		row := jsonx.NewObject()
		row.Set("field", p.Key)
		row.SetRaw("value", string(p.Value))
		rows.WriteString(row.String())
		n += int64(len(p.Value))
	}
	rows.WriteByte(']')
	resp := jsonx.NewObject()
	resp.SetRaw(c.into+".rows", rows.String())
	resp.Set(c.into+".next", next)
	resp.Set(c.into+".count", len(page))
	chargePerMiB(ctx, n, processor.FuelCostKVPerMiB, in)
	return kvJSON(resp)
}

// kvHIncr adds `by` (default 1) to the integer in `field`, 0 if absent, and
// writes the sum at `into`. The store adds it, so calls at once all count.
// `ttl` and `ttl_from` are kv/incr's, for the whole hash.
func kvHIncr(ctx context.Context, k *kvstore.KV, in []byte) (event.Payload, error) {
	const op = "kv/hincr"
	c, err := kvHash(ctx, op, in)
	if err != nil {
		return kvFail(err)
	}
	f, err := c.field(op)
	if err != nil {
		return kvFail(err)
	}
	by := int64(1)
	if b := gjson.GetBytes(c.meta, "by"); b.Exists() {
		if by, err = strconv.ParseInt(b.String(), 10, 64); err != nil {
			return kvFail(fmt.Errorf("%s: `by` must be a whole number", op))
		}
	}
	ttl, window, err := kvWindow(op, c.meta)
	if err != nil {
		return kvFail(err)
	}
	add := k.HIncr
	if window {
		add = k.HIncrWindow
	}
	n, err := add(ctx, c.tenant, c.ns, c.key, f, by, ttl)
	if err != nil {
		return kvFail(err)
	}
	resp := jsonx.NewObject()
	resp.SetRaw(c.into, strconv.FormatInt(n, 10))
	return kvJSON(resp)
}

// kvHLen writes the number of fields at `into`, 0 for no hash.
func kvHLen(ctx context.Context, k *kvstore.KV, in []byte) (event.Payload, error) {
	c, err := kvHash(ctx, "kv/hlen", in)
	if err != nil {
		return kvFail(err)
	}
	_, lens, err := k.HRead(ctx, c.tenant, c.ns, nil, []string{c.key})
	if err != nil {
		return kvFail(err)
	}
	resp := jsonx.NewObject()
	resp.Set(c.into, lens[0])
	return kvJSON(resp)
}

// kvHDel removes `field` or `fields` as one step, and writes {removed}, how
// many were there: of two calls to remove one field, one gets 1.
func kvHDel(ctx context.Context, k *kvstore.KV, in []byte) (event.Payload, error) {
	const op = "kv/hdel"
	c, err := kvHash(ctx, op, in)
	if err != nil {
		return kvFail(err)
	}
	names, err := c.fieldNames(op)
	if err != nil {
		return kvFail(err)
	}
	n, err := k.HDel(ctx, c.tenant, c.ns, c.key, names...)
	if err != nil {
		return kvFail(err)
	}
	resp := jsonx.NewObject()
	resp.Set(c.into+".removed", n)
	return kvJSON(resp)
}

// kvHDrop removes the hash whole (a missing one is a success).
func kvHDrop(ctx context.Context, k *kvstore.KV, in []byte) (event.Payload, error) {
	c, err := kvHash(ctx, "kv/hdrop", in)
	if err != nil {
		return kvFail(err)
	}
	if err := k.HDrop(ctx, c.tenant, c.ns, c.key); err != nil {
		return kvFail(err)
	}
	return kvEmpty()
}
