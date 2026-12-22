package kv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	boltdb "github.com/loremlabs/thanks-computer/chassis/kv/boltstore"
	"github.com/loremlabs/thanks-computer/chassis/kv/redisstore"
)

// Both shipped backends have hashes.
var (
	_ hasher = (*redisstore.Store)(nil)
	_ hasher = (*boltdb.Store)(nil)
)

// hashKVs is a KV over each backend with hashes: boltdb always, redis when
// TXCO_TEST_REDIS_ADDR is set. Each redis run has a tenant of its own.
func hashKVs(t *testing.T) map[string]struct {
	kv     *KV
	tenant string
} {
	t.Helper()
	out := map[string]struct {
		kv     *KV
		tenant string
	}{"bolt": {newKV(t, 0, 0), "t1"}}
	addr := os.Getenv("TXCO_TEST_REDIS_ADDR")
	if addr == "" {
		return out
	}
	cfg := &redisstore.Config{}
	if strings.HasPrefix(addr, "redis://") || strings.HasPrefix(addr, "rediss://") {
		opt, err := goredis.ParseURL(addr)
		if err != nil {
			t.Fatalf("parse TXCO_TEST_REDIS_ADDR: %v", err)
		}
		cfg.TLS, cfg.Username, cfg.Password, cfg.DB, addr = opt.TLSConfig, opt.Username, opt.Password, opt.DB, opt.Addr
	}
	s, err := redisstore.New(context.Background(), []string{addr}, cfg)
	if err != nil {
		t.Fatalf("redis: %v", err)
	}
	tenant := fmt.Sprintf("kvhash-%d-%d", os.Getpid(), time.Now().UnixNano())
	t.Cleanup(func() {
		_ = s.DeleteTree(context.Background(), tenant)
		_ = s.Close()
	})
	out["redis"] = struct {
		kv     *KV
		tenant string
	}{New(s, 0, 0), tenant}
	return out
}

func TestHashes(t *testing.T) {
	for name, b := range hashKVs(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			k, tn := b.kv, b.tenant
			const ns = "_txc.hashes"

			// Nothing yet: absent fields, length 0.
			vals, lens, err := k.HRead(ctx, tn, ns, []HField{{"h", "a"}}, []string{"h"})
			if err != nil || vals[0] != nil || lens[0] != 0 {
				t.Fatalf("empty: %v %v %v", vals, lens, err)
			}

			// HAdd: once, then not again, and the value stays the first.
			for i, want := range []bool{true, false} {
				added, err := k.HAdd(ctx, tn, ns, "h", "a", json.RawMessage(fmt.Sprintf(`{"n":%d}`, i)), 0)
				if err != nil || added != want {
					t.Fatalf("HAdd #%d: added=%v err=%v", i, added, err)
				}
			}
			if err := k.HSet(ctx, tn, ns, "h", map[string]json.RawMessage{"b": json.RawMessage(`"b"`)}); err != nil {
				t.Fatal(err)
			}
			if err := k.HSet(ctx, tn, ns, "h", map[string]json.RawMessage{"b": json.RawMessage(`"b2"`)}); err != nil {
				t.Fatal(err)
			}
			vals, lens, err = k.HRead(ctx, tn, ns,
				[]HField{{"h", "a"}, {"h", "b"}, {"h", "zz"}, {"other", "a"}, {"h", "a"}}, []string{"h", "other"})
			if err != nil {
				t.Fatal(err)
			}
			if string(vals[0]) != `{"n":0}` || string(vals[1]) != `"b2"` || vals[2] != nil || vals[3] != nil || string(vals[4]) != `{"n":0}` {
				t.Fatalf("values: %q", vals)
			}
			if lens[0] != 2 || lens[1] != 0 {
				t.Fatalf("lengths: %v (an overwrite must not count twice)", lens)
			}

			// The cap counts the hash and the ones named with it.
			if _, err := k.HAdd(ctx, tn, ns, "g", "x", json.RawMessage(`1`), 0); err != nil {
				t.Fatal(err)
			}
			if _, err := k.HAdd(ctx, tn, ns, "h", "c", json.RawMessage(`1`), 3, "g"); !errors.Is(err, ErrHashFull) {
				t.Fatalf("over the cap: %v", err)
			}
			if added, err := k.HAdd(ctx, tn, ns, "h", "a", json.RawMessage(`9`), 3, "g"); err != nil || added {
				t.Fatalf("a field already there is no add, full or not: %v %v", added, err)
			}
			if added, err := k.HAdd(ctx, tn, ns, "h", "c", json.RawMessage(`1`), 4, "g"); err != nil || !added {
				t.Fatalf("under the cap: %v %v", added, err)
			}

			// HMove: both or neither.
			moved, err := k.HMove(ctx, tn, ns, "g", "x", "h", "x2", json.RawMessage(`"m"`))
			if err != nil || !moved {
				t.Fatalf("move: %v %v", moved, err)
			}
			moved, err = k.HMove(ctx, tn, ns, "g", "x", "h", "x3", json.RawMessage(`"m"`))
			if err != nil || moved {
				t.Fatalf("a second move: %v %v", moved, err)
			}
			vals, lens, _ = k.HRead(ctx, tn, ns, []HField{{"g", "x"}, {"h", "x2"}, {"h", "x3"}}, []string{"g", "h"})
			if vals[0] != nil || string(vals[1]) != `"m"` || vals[2] != nil || lens[0] != 0 || lens[1] != 4 {
				t.Fatalf("after moving: %q %v", vals, lens)
			}

			// HDel counts what was there.
			if n, err := k.HDel(ctx, tn, ns, "h", "a", "nope"); err != nil || n != 1 {
				t.Fatalf("HDel: %d %v", n, err)
			}

			// HScan pages through everything.
			big := map[string]json.RawMessage{}
			for i := range 1200 { // past one HSET's chunk
				big[fmt.Sprintf("f%04d", i)] = json.RawMessage(fmt.Sprint(i))
			}
			if err := k.HSet(ctx, tn, ns, "big", big); err != nil {
				t.Fatal(err)
			}
			seen := map[string]string{}
			cursor, pages := "", 0
			for {
				page, next, err := k.HScan(ctx, tn, ns, "big", cursor, 250)
				if err != nil {
					t.Fatal(err)
				}
				for _, p := range page {
					seen[p.Key] = string(p.Value)
				}
				pages++
				if cursor = next; cursor == "" || pages > 200 {
					break
				}
			}
			if len(seen) != 1200 || seen["f0007"] != "7" || seen["f1199"] != "1199" {
				t.Fatalf("scan saw %d fields (f0007=%q)", len(seen), seen["f0007"])
			}
			if page, next, err := k.HScan(ctx, tn, ns, "none", "", 0); err != nil || len(page) != 0 || next != "" {
				t.Fatalf("scan of nothing: %v %q %v", page, next, err)
			}

			// HDrop removes hashes whole.
			if err := k.HDrop(ctx, tn, ns, "big", "h", "never"); err != nil {
				t.Fatal(err)
			}
			_, lens, _ = k.HRead(ctx, tn, ns, nil, []string{"big", "h"})
			if lens[0] != 0 || lens[1] != 0 {
				t.Fatalf("after dropping: %v", lens)
			}
			if added, err := k.HAdd(ctx, tn, ns, "h", "a", json.RawMessage(`1`), 1); err != nil || !added {
				t.Fatalf("a dropped hash starts again empty: %v %v", added, err)
			}

			// A namespace listing of values never meets a hash.
			if err := k.Set(ctx, tn, ns, "plain", json.RawMessage(`1`), 0); err != nil {
				t.Fatal(err)
			}
			keys, err := k.ListKeys(ctx, tn, ns)
			if err != nil || len(keys) != 1 || keys[0] != "plain" {
				t.Fatalf("listing: %v %v", keys, err)
			}

			// Fields are what a key may be.
			if _, err := k.HAdd(ctx, tn, ns, "h", "a/b", json.RawMessage(`1`), 0); err == nil {
				t.Fatal("a field with a slash was taken")
			}
			if _, err := k.HAdd(ctx, tn, ns, "h", "\x00", json.RawMessage(`1`), 0); err == nil {
				t.Fatal("a field with a control character was taken")
			}
		})
	}
}

// TestHashAddCapUnderRace: many adds at once never pass the cap.
func TestHashAddCapUnderRace(t *testing.T) {
	for name, b := range hashKVs(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			const max = 20
			var wg sync.WaitGroup
			var mu sync.Mutex
			added, full := 0, 0
			for i := range 60 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					ok, err := b.kv.HAdd(ctx, b.tenant, "_txc.hashes", "race", fmt.Sprintf("a%d", i), json.RawMessage(`1`), max)
					mu.Lock()
					defer mu.Unlock()
					switch {
					case errors.Is(err, ErrHashFull):
						full++
					case err != nil:
						t.Error(err)
					case ok:
						added++
					}
				}()
			}
			wg.Wait()
			_, lens, err := b.kv.HRead(ctx, b.tenant, "_txc.hashes", nil, []string{"race"})
			if err != nil {
				t.Fatal(err)
			}
			if added != max || full != 60-max || lens[0] != max {
				t.Fatalf("added %d, full %d, length %d; want %d, %d, %d", added, full, lens[0], max, 60-max, max)
			}
		})
	}
}

// TestHashBoltLengthIsKept: bolt keeps a hash's length, through adds,
// overwrites, moves and deletes, equal to its fields.
func TestHashBoltLengthIsKept(t *testing.T) {
	ctx := context.Background()
	k := newKV(t, 0, 0)
	ns := "_txc.hashes"
	ops := []func() error{
		func() error { return k.HSet(ctx, "t", ns, "h", map[string]json.RawMessage{"a": json.RawMessage(`1`)}) },
		func() error {
			return k.HSet(ctx, "t", ns, "h", map[string]json.RawMessage{"a": json.RawMessage(`2`), "z": json.RawMessage(`2`)})
		},
		func() error { _, err := k.HAdd(ctx, "t", ns, "h", "b", json.RawMessage(`1`), 0); return err },
		func() error { _, err := k.HMove(ctx, "t", ns, "h", "b", "h", "c", json.RawMessage(`1`)); return err },
		func() error { _, err := k.HDel(ctx, "t", ns, "h", "a", "a"); return err },
		func() error { _, err := k.HMove(ctx, "t", ns, "h", "c", "g", "c", json.RawMessage(`1`)); return err },
	}
	for i, op := range ops {
		if err := op(); err != nil {
			t.Fatalf("op %d: %v", i, err)
		}
		var fields []string
		for _, h := range []string{"h", "g"} {
			page, _, err := k.HScan(ctx, "t", ns, h, "", 1000)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range page {
				fields = append(fields, h+"."+p.Key)
			}
		}
		sort.Strings(fields)
		_, lens, _ := k.HRead(ctx, "t", ns, nil, []string{"h", "g"})
		if lens[0]+lens[1] != len(fields) {
			t.Fatalf("after op %d: lengths %v, fields %v", i, lens, fields)
		}
	}
}
