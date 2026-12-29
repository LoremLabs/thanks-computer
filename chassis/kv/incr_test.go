package kv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/kvtools/valkeyrie/store"

	boltdb "github.com/loremlabs/thanks-computer/chassis/kv/boltstore"
	"github.com/loremlabs/thanks-computer/chassis/kv/redisstore"
)

// Each shipped backend increments in one step of its own.
var (
	_ counter = (*redisstore.Store)(nil)
	_ mutator = (*boltdb.Store)(nil)
)

// slowStore hides everything a backend offers beyond store.Store, which leaves
// Incr its compare-and-swap loop.
type slowStore struct{ store.Store }

// TestIncrAllCount: increments of one key at once all succeed and all count.
func TestIncrAllCount(t *testing.T) {
	const workers, each = 40, 5
	for name, b := range hashKVs(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			var wg sync.WaitGroup
			var mu sync.Mutex
			seen := map[int64]bool{}
			for range workers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for range each {
						n, err := b.kv.Incr(ctx, b.tenant, "ns", "busy", 1, time.Hour)
						if err != nil {
							t.Error(err)
							continue
						}
						mu.Lock()
						if seen[n] {
							t.Errorf("%d was returned twice", n)
						}
						seen[n] = true
						mu.Unlock()
					}
				}()
			}
			wg.Wait()
			if v, _, err := b.kv.Get(ctx, b.tenant, "ns", "busy"); err != nil || string(v) != fmt.Sprint(workers*each) {
				t.Fatalf("counted %s of %d: %v", v, workers*each, err)
			}
		})
	}
}

// TestIncrSameAsLoop: the one-step add answers, and stores, byte for byte what
// the loop does, since chassis of both kinds share a store during a deploy.
func TestIncrSameAsLoop(t *testing.T) {
	const base = 2_000_000_000 // a fixed clock, after redis's own, so nothing expires natively
	for name, b := range hashKVs(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			for i, c := range []struct {
				before string // stored bytes, "" for none
				by     int64
				ttl    time.Duration
				want   string // stored after; "" = refused, before kept
			}{
				{"", 1, 0, `{"v":1}`},
				{"", -3, time.Minute, `{"v":-3,"exp":2000000060}`},
				{`{"v":41}`, 1, 0, `{"v":42}`},
				{`{"v":-1}`, 1, 0, `{"v":0}`},
				{`{"v":0}`, 0, 0, `{"v":0}`},
				{`{"v":5}`, 2, time.Minute, `{"v":7,"exp":2000000060}`},
				{`{"v":5,"exp":2000000001}`, 1, time.Minute, `{"v":6,"exp":2000000060}`},
				{`{"v":5,"exp":2000000001}`, 1, 0, `{"v":6}`},            // no ttl: persistent
				{`{"v":5,"exp":2000000000}`, 1, 0, `{"v":1}`},            // expired this second
				{`{"v":"x","exp":1999999999}`, 1, 0, `{"v":1}`},          // expired, whatever it was
				{`{"v":100000000000000}`, 1, 0, `{"v":100000000000001}`}, // no exponent
				{`{"v":9007199254740991}`, 1, 0, `{"v":9007199254740992}`},
				{`{"v":9007199254740993}`, 2, 0, `{"v":9007199254740995}`}, // past a double
				{`{"v":9007199254740993}`, -9007199254740992, 0, `{"v":1}`},
				{fmt.Sprintf(`{"v":%d}`, int64(math.MaxInt64)), 1, 0, ""},
				{fmt.Sprintf(`{"v":%d}`, int64(math.MinInt64)), -1, 0, ""},
				{`{"v":"7"}`, 1, 0, ""},
				{`{"v":1.5}`, 1, 0, ""},
				{`{"v":{"n":1}}`, 1, 0, ""},
				{`not ours`, 1, 0, ""},
			} {
				var got [2]string
				for j, s := range []store.Store{b.kv.s, slowStore{b.kv.s}} {
					k := New(s, 0, 0)
					k.now = func() time.Time { return time.Unix(base, 0) }
					key := fmt.Sprintf("c%d-%d", i, j)
					fk := b.tenant + "/ns/" + key
					if c.before != "" {
						if err := s.Put(ctx, fk, []byte(c.before), nil); err != nil {
							t.Fatal(err)
						}
					}
					n, err := k.Incr(ctx, b.tenant, "ns", key, c.by, c.ttl)
					if (err != nil) != (c.want == "") || errors.Is(err, ErrContention) {
						t.Fatalf("%s + %d (path %d): %v", c.before, c.by, j, err)
					}
					p, err := s.Get(ctx, fk, nil)
					if err != nil {
						t.Fatal(err)
					}
					got[j] = string(p.Value)
					if c.want == "" {
						if got[j] != c.before {
							t.Fatalf("refused, but %s became %s", c.before, got[j])
						}
						continue
					}
					var w wrapper
					if json.Unmarshal(p.Value, &w) != nil || string(w.V) != fmt.Sprint(n) || got[j] != c.want {
						t.Fatalf("%s + %d (path %d): returned %d, stored %s, want %s", c.before, c.by, j, n, got[j], c.want)
					}
				}
			}
		})
	}
}

// TestIncrWindow: a fixed window's clock starts once. The one-step add and the
// loop store the same, and a clock is started only where none runs.
func TestIncrWindow(t *testing.T) {
	const base = 2_000_000_000
	for name, b := range hashKVs(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			for i, c := range []struct{ before, want string }{
				{"", `{"v":1,"exp":2000000060}`},
				{`{"v":5,"exp":2000000007}`, `{"v":6,"exp":2000000007}`}, // running: kept
				{`{"v":5,"exp":2000009999}`, `{"v":6,"exp":2000009999}`}, // even a longer one
				{`{"v":5,"exp":2000000000}`, `{"v":1,"exp":2000000060}`}, // run out: starts again
				{`{"v":5}`, `{"v":6,"exp":2000000060}`},                  // none: started
				{`{"v":9007199254740993,"exp":2000000007}`, `{"v":9007199254740994,"exp":2000000007}`},
				{`{"v":"x","exp":2000000007}`, ""},
			} {
				for j, s := range []store.Store{b.kv.s, slowStore{b.kv.s}} {
					k := New(s, 0, 0)
					k.now = func() time.Time { return time.Unix(base, 0) }
					key := fmt.Sprintf("w%d-%d", i, j)
					fk := b.tenant + "/ns/" + key
					if c.before != "" {
						if err := s.Put(ctx, fk, []byte(c.before), nil); err != nil {
							t.Fatal(err)
						}
					}
					want := c.want
					if want == "" {
						want = c.before
					}
					if _, err := k.IncrWindow(ctx, b.tenant, "ns", key, 1, time.Minute); (err != nil) != (c.want == "") {
						t.Fatalf("%s (path %d): %v", c.before, j, err)
					}
					if p, err := s.Get(ctx, fk, nil); err != nil || string(p.Value) != want {
						t.Fatalf("%s (path %d) became %s, want %s: %v", c.before, j, p.Value, want, err)
					}
				}
			}
		})
	}
}

// TestIncrWindowRunsOut on the real clock: a counter kept busy clears anyway,
// natively on redis, where Incr's would not.
func TestIncrWindowRunsOut(t *testing.T) {
	for name, b := range hashKVs(t) {
		t.Run(name, func(t *testing.T) {
			ctx, k := context.Background(), b.kv
			const ttl = 2 * time.Second
			var fixed, sliding, field, slidingField []int64
			for range 8 { // over 2.8 s
				f, err1 := k.IncrWindow(ctx, b.tenant, "ns", "fixed", 1, ttl)
				s, err2 := k.Incr(ctx, b.tenant, "ns", "sliding", 1, ttl)
				h, err3 := k.HIncrWindow(ctx, b.tenant, "_txc.hash.ns", "fixed", "n", 1, ttl)
				g, err4 := k.HIncr(ctx, b.tenant, "_txc.hash.ns", "sliding", "n", 1, ttl)
				if err := errors.Join(err1, err2, err3, err4); err != nil {
					t.Fatal(err)
				}
				fixed, sliding = append(fixed, f), append(sliding, s)
				field, slidingField = append(field, h), append(slidingField, g)
				time.Sleep(400 * time.Millisecond)
			}
			if fixed[7] >= 8 || field[7] >= 8 {
				t.Errorf("never cleared: %v, field %v", fixed, field)
			}
			if fixed[2] != 3 || field[2] != 3 || sliding[7] != 8 || slidingField[7] != 8 {
				t.Errorf("fixed %v %v, sliding %v %v", fixed, field, sliding, slidingField)
			}
			// A hash with no clock gets one.
			if err := k.HSetTTL(ctx, b.tenant, "_txc.hash.ns", "late", raws("n", "4"), 0); err != nil {
				t.Fatal(err)
			}
			if _, err := k.HIncrWindow(ctx, b.tenant, "_txc.hash.ns", "late", "n", 1, 300*time.Millisecond); err != nil {
				t.Fatal(err)
			}
			time.Sleep(600 * time.Millisecond)
			if got := allOf(t, k, b.tenant, "_txc.hash.ns", "late"); got != `{}` {
				t.Errorf("a hash with no clock was not given one: %s", got)
			}
		})
	}
}

// TestIncrExpires on the real clock, natively on redis.
func TestIncrExpires(t *testing.T) {
	for name, b := range hashKVs(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if _, err := b.kv.Incr(ctx, b.tenant, "ns", "brief", 5, time.Second); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2100 * time.Millisecond)
			if name == "redis" {
				if _, err := b.kv.s.Get(ctx, b.tenant+"/ns/brief", nil); !errors.Is(err, store.ErrKeyNotFound) {
					t.Fatalf("redis still holds it: %v", err)
				}
			}
			if n, err := b.kv.Incr(ctx, b.tenant, "ns", "brief", 1, 0); err != nil || n != 1 {
				t.Fatalf("after expiry: %d %v", n, err)
			}
		})
	}
}
