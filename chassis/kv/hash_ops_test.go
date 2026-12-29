package kv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	boltdb "github.com/loremlabs/thanks-computer/chassis/kv/boltstore"
	"github.com/loremlabs/thanks-computer/chassis/kv/redisstore"
)

// Both shipped backends serve the txco://kv/h* ops.
var (
	_ opHasher = (*redisstore.Store)(nil)
	_ opHasher = (*boltdb.Store)(nil)
)

func raws(kv ...string) map[string]json.RawMessage {
	m := map[string]json.RawMessage{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = json.RawMessage(kv[i+1])
	}
	return m
}

func allOf(t *testing.T, k *KV, tn, ns, key string) string {
	t.Helper()
	ps, err := k.HAll(context.Background(), tn, ns, key)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]json.RawMessage{}
	for _, p := range ps {
		m[p.Key] = p.Value
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func TestHashIncr(t *testing.T) {
	for name, b := range hashKVs(t) {
		t.Run(name, func(t *testing.T) {
			ctx, k, tn := context.Background(), b.kv, b.tenant
			ns, err := HashNamespace("app")
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range []struct{ by, want int64 }{{5, 5}, {-7, -2}, {1 << 60, 1<<60 - 2}} {
				if n, err := k.HIncr(ctx, tn, ns, "h", "n", c.by, 0); err != nil || n != c.want {
					t.Fatalf("by %d: %d %v, want %d", c.by, n, err, c.want)
				}
			}
			// Past int64, and over anything but an integer: refused, unchanged.
			if err := k.HSet(ctx, tn, ns, "h", raws("max", fmt.Sprint(int64(math.MaxInt64)), "s", `"5"`, "f", `1.5`, "o", `{}`)); err != nil {
				t.Fatal(err)
			}
			for _, f := range []string{"max", "s", "f", "o"} {
				if _, err := k.HIncr(ctx, tn, ns, "h", f, 1, time.Hour); !errors.Is(err, ErrNotInteger) {
					t.Fatalf("%s: %v", f, err)
				}
			}
			if got := allOf(t, k, tn, ns, "h"); got != `{"f":1.5,"max":9223372036854775807,"n":1152921504606846974,"o":{},"s":"5"}` {
				t.Fatalf("after refusals: %s", got)
			}

			// Writers at once all count.
			var wg sync.WaitGroup
			for range 40 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for range 5 {
						if _, err := k.HIncr(ctx, tn, ns, "busy", "n", 1, time.Hour); err != nil {
							t.Error(err)
						}
					}
				}()
			}
			wg.Wait()
			if got := allOf(t, k, tn, ns, "busy"); got != `{"n":200}` {
				t.Fatalf("200 adds at once: %s", got)
			}
		})
	}
}

func TestHashExpiry(t *testing.T) {
	const short, wait = 400 * time.Millisecond, 700 * time.Millisecond
	for name, b := range hashKVs(t) {
		t.Run(name, func(t *testing.T) {
			ctx, k, tn := context.Background(), b.kv, b.tenant
			const ns = "_txc.hash.app"
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			one := raws("a", "1")
			// gone: each kind of write starts a clock.
			must(k.HSetTTL(ctx, tn, ns, "set", one, short))
			_, err := k.HAddTTL(ctx, tn, ns, "add", "a", one["a"], 0, short)
			must(err)
			_, err = k.HIncr(ctx, tn, ns, "incr", "a", 1, short)
			must(err)
			// A write without a ttl leaves the clock running.
			must(k.HSetTTL(ctx, tn, ns, "left", one, short))
			must(k.HSetTTL(ctx, tn, ns, "left", raws("b", "2"), 0))
			_, err = k.HIncr(ctx, tn, ns, "left", "a", 1, 0)
			must(err)
			// An add that finds the field writes nothing, so moves no clock.
			must(k.HSetTTL(ctx, tn, ns, "noadd", one, short))
			_, err = k.HAddTTL(ctx, tn, ns, "noadd", "a", one["a"], 0, time.Hour)
			must(err)
			// Nor does an increment that is refused.
			must(k.HSetTTL(ctx, tn, ns, "noincr", raws("a", `"x"`), short))
			if _, err := k.HIncr(ctx, tn, ns, "noincr", "a", 1, time.Hour); !errors.Is(err, ErrNotInteger) {
				t.Fatal(err)
			}
			// kept: a longer ttl replaces a shorter; none at all is for good.
			must(k.HSetTTL(ctx, tn, ns, "longer", one, short))
			must(k.HSetTTL(ctx, tn, ns, "longer", one, time.Hour))
			must(k.HSetTTL(ctx, tn, ns, "plain", one, 0))

			time.Sleep(wait)
			gone := []string{"set", "add", "incr", "left", "noadd", "noincr"}
			for _, h := range gone {
				if got := allOf(t, k, tn, ns, h); got != `{}` {
					t.Errorf("%s should have expired: %s", h, got)
				}
				vals, lens, err := k.HRead(ctx, tn, ns, []HField{{h, "a"}}, []string{h})
				if err != nil || vals[0] != nil || lens[0] != 0 {
					t.Errorf("%s read after expiry: %q %v %v", h, vals, lens, err)
				}
				if page, next, err := k.HScan(ctx, tn, ns, h, "", 0); err != nil || len(page) != 0 || next != "" {
					t.Errorf("%s scanned after expiry: %v %q %v", h, page, next, err)
				}
				if n, err := k.HDel(ctx, tn, ns, h, "a"); err != nil || n != 0 {
					t.Errorf("%s deleted from after expiry: %d %v", h, n, err)
				}
			}
			for _, h := range []string{"longer", "plain"} {
				if got := allOf(t, k, tn, ns, h); got != `{"a":1}` {
					t.Errorf("%s should be there: %s", h, got)
				}
			}
			// An expired hash starts again: empty, and with no expiry.
			n, err := k.HIncr(ctx, tn, ns, "left", "a", 1, 0)
			if err != nil || n != 1 {
				t.Fatalf("restarted at %d %v", n, err)
			}
			time.Sleep(wait)
			if got := allOf(t, k, tn, ns, "left"); got != `{"a":1}` {
				t.Fatalf("a restarted hash: %s", got)
			}
		})
	}
}

// TestHashTTLIsClamped: --kv-max-ttl holds for a hash as for a value.
func TestHashTTLIsClamped(t *testing.T) {
	for name, b := range hashKVs(t) {
		t.Run(name, func(t *testing.T) {
			k := *b.kv
			k.maxTTL = 300 * time.Millisecond
			if err := k.HSetTTL(context.Background(), b.tenant, "_txc.hash.app", "clamp", raws("a", "1"), time.Hour); err != nil {
				t.Fatal(err)
			}
			time.Sleep(600 * time.Millisecond)
			if got := allOf(t, &k, b.tenant, "_txc.hash.app", "clamp"); got != `{}` {
				t.Fatalf("outlived the ceiling: %s", got)
			}
		})
	}
}

func TestHashAllCap(t *testing.T) {
	for name, b := range hashKVs(t) {
		t.Run(name, func(t *testing.T) {
			ctx, k, tn := context.Background(), b.kv, b.tenant
			const ns = "_txc.hash.app"
			full := map[string]json.RawMessage{}
			for i := range MaxBatchItems {
				full[fmt.Sprintf("f%d", i)] = json.RawMessage(fmt.Sprint(i))
			}
			// With an expiry, which must not count or show as a field.
			if err := k.HSetTTL(ctx, tn, ns, "h", full, time.Hour); err != nil {
				t.Fatal(err)
			}
			if ps, err := k.HAll(ctx, tn, ns, "h"); err != nil || len(ps) != MaxBatchItems {
				t.Fatalf("at the cap: %d %v", len(ps), err)
			}
			if err := k.HSetTTL(ctx, tn, ns, "h", raws("more", "1"), 0); err != nil {
				t.Fatal(err)
			}
			var big *HashTooLargeError
			if _, err := k.HAll(ctx, tn, ns, "h"); !errors.As(err, &big) || big.Len != MaxBatchItems+1 {
				t.Fatalf("over the cap: %v", err)
			}
			full["more"] = json.RawMessage(`1`)
			if err := k.HSetTTL(ctx, tn, ns, "h2", full, 0); err == nil {
				t.Fatal("an oversized write was taken")
			}
		})
	}
}

func TestHashNamespace(t *testing.T) {
	ns, err := HashNamespace("app")
	if err != nil || !IsReservedNamespace(ns) {
		t.Fatalf("%q %v: must be out of the value ops' reach", ns, err)
	}
	for _, bad := range []string{"", "a/b", strings.Repeat("x", 256)} {
		if _, err := HashNamespace(bad); err == nil || strings.Contains(err.Error(), "_txc") {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}
