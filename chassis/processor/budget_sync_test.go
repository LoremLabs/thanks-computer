package processor

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// syncBudgetReference is the sync as it was before the seen list was kept
// pre-encoded: three sjson sets and the allowance after them. It took the
// seen keys in map order (any order); the reference takes them in the order
// they arrived, which is the order the live sync now writes.
func syncBudgetReference(raw string, fuel, ttl int64, seen []string, pin *allowancePin) string {
	if seen == nil {
		seen = []string{}
	}
	raw, _ = sjson.Set(raw, "_txc.fuel_used", fuel)
	raw, _ = sjson.Set(raw, "_txc.ttl", ttl)
	raw, _ = sjson.Set(raw, "_txc._seen", seen)
	if pin != nil {
		raw, _ = sjson.Set(raw, "_txc.allowance", pin.envelope())
	}
	return raw
}

func TestSyncBudgetMatchesReference(t *testing.T) {
	conf := config.Config{OpScopeTTLMax: 500, MaxFuelPerRequest: 1 << 40}
	big := strings.Repeat("lorem ipsum ", 2000)
	envs := []string{
		`{"path":"/miss"}`,
		`{}`,
		`{"_txc":{"src":"http"}}`,
		`{"_txc":{"_seen":["www/0->www/100","a<b&c"],"fuel_used":7,"ttl":12,"src":"http"}}`,
		`{"_packet":"` + big + `","_txc":{"_seen":["x->y","x->y"],"call":{"q":"` + big + `"},"fuel_used":1,"ttl":2}}`,
		`{"_txc":{"fuel_used":1,"ttl":2},"_ask":"` + big + `"}`,
		`{"_txc":"not an object"}`,
	}
	transitions := []string{"www/100", "www/200", "loop/7111", "www/100", "pony-agent/305", `q"uote/1`}
	for ei, env := range envs {
		for _, pinned := range []bool{false, true} {
			ctx, _, _ := loadBudget(context.Background(), env, conf)
			s := budgetFromCtx(ctx)
			var pin *allowancePin
			if pinned {
				pin = &allowancePin{name: "pony", limit: 1000, resetsAt: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), cap: 500}
				s.allowance.Store(pin)
			}
			// The keys in arrival order: the envelope's first (deduplicated),
			// then each new transition as a hop charges it.
			order := seenFromEnvelope(env)
			raw := env
			from := "www/0"
			for hop, to := range transitions {
				if _, err := chargeTransition(ctx, from, to); err != nil {
					t.Fatal(err)
				}
				key := from + "->" + to
				if !slices.Contains(order, key) {
					order = append(order, key)
				}
				_ = addFuel(ctx, 3, to)
				_ = decrementTTL(ctx, to)
				want := syncBudgetReference(raw, s.fuel.Load(), s.ttl.Load(), order, pin)
				got := syncBudgetToEnvelope(ctx, raw)
				if got != want {
					t.Fatalf("env %d pinned=%v hop %d:\nwant %.400q\ngot  %.400q", ei, pinned, hop, want, got)
				}
				raw = got
				from = to
			}
		}
	}
}

// seenFromEnvelope is the envelope's seen list in order, first occurrence
// winning, as loadBudget takes it in.
func seenFromEnvelope(env string) []string {
	var out []string
	if arr := gjson.Get(env, "_txc._seen"); arr.IsArray() {
		for _, e := range arr.Array() {
			if !slices.Contains(out, e.String()) {
				out = append(out, e.String())
			}
		}
	}
	return out
}

func BenchmarkSyncBudget(b *testing.B) {
	big := strings.Repeat(`{"role":"user","content":"lorem ipsum dolor sit amet"},`, 4500)
	conf := config.Config{OpScopeTTLMax: 500, MaxFuelPerRequest: 1 << 40}
	for _, n := range []int{10, 170, 400} {
		// The shape of a real pony envelope: ~250KB before `_txc`, a 57KB
		// call inside it, n seen transitions.
		env := `{"_packet":[` + big + `{}],"_txc":{"_seen":[],"call":{"q":"` + strings.Repeat("c", 57<<10) + `"},"fuel_used":1,"ttl":2,"rid":"r"}}`
		ctx, _, _ := loadBudget(context.Background(), env, conf)
		for i := 0; i < n; i++ {
			_, _ = chargeTransition(ctx, fmt.Sprintf("loop/%d", i), fmt.Sprintf("loop/%d", i+1))
		}
		env = syncBudgetToEnvelope(ctx, env)
		b.Run(fmt.Sprintf("seen%d", n), func(b *testing.B) {
			b.SetBytes(int64(len(env)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				env = syncBudgetToEnvelope(ctx, env)
			}
		})
	}
}
