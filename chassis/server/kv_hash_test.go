package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	kvstore "github.com/loremlabs/thanks-computer/chassis/kv"
	"github.com/loremlabs/thanks-computer/chassis/kv/redisstore"
)

// eachKV runs fn on boltdb and, when TXCO_TEST_REDIS_ADDR (host:port) is set,
// on redis: the ops must answer alike on both.
func eachKV(t *testing.T, fn func(t *testing.T, k *kvstore.KV, tenant string)) {
	t.Run("bolt", func(t *testing.T) { fn(t, newKVHandle(t), "t1") })
	addr := os.Getenv("TXCO_TEST_REDIS_ADDR")
	if addr == "" || strings.Contains(addr, "://") {
		return
	}
	t.Run("redis", func(t *testing.T) {
		s, err := redisstore.New(context.Background(), []string{addr}, nil)
		if err != nil {
			t.Fatal(err)
		}
		tenant := fmt.Sprintf("kvhashop-%d-%d", os.Getpid(), time.Now().UnixNano())
		t.Cleanup(func() {
			for _, tn := range []string{tenant, tenant + "-b"} {
				_ = s.DeleteTree(context.Background(), tn+"/")
			}
			_ = s.Close()
		})
		fn(t, kvstore.New(s, 65536, 0), tenant)
	})
}

func sameJSON(a, b string) bool {
	var av, bv any
	return json.Unmarshal([]byte(a), &av) == nil && json.Unmarshal([]byte(b), &bv) == nil && reflect.DeepEqual(av, bv)
}

func TestKVHashOps(t *testing.T) {
	eachKV(t, func(t *testing.T, k *kvstore.KV, tn string) {
		for i, s := range []struct {
			name string
			fn   kvHandler
			meta string
			want string // the whole answer
		}{
			{"read nothing", kvHGetAll, `{"key":"h"}`, `{"_kv":{"fields":{},"count":0}}`},
			{"length of nothing", kvHLen, `{"key":"h"}`, `{"_kv":0}`},
			{"scan nothing", kvHScan, `{"key":"h"}`, `{"_kv":{"rows":[],"next":"","count":0}}`},
			{"miss", kvHGet, `{"key":"h","field":"a"}`, `{}`},
			{"miss with a fallback", kvHGet, `{"key":"h","field":"a","fallback":0,"into":"n"}`, `{"n":0}`},
			{"set many", kvHSet, `{"key":"h","fields":{"a@x.com":{"n":1},"b":null}}`, `{}`},
			{"set one", kvHSet, `{"key":"h","field":"c","value":"C"}`, `{}`},
			{"set from the envelope", kvHSet, `{"key":"h","field":"d","from":".src.v"}`, `{}`},
			{"set none", kvHSet, `{"key":"h","fields":{}}`, `{}`},
			{"get one", kvHGet, `{"key":"h","field":"a@x.com","into":".got"}`, `{"got":{"n":1}}`},
			{"a stored null is found", kvHGet, `{"key":"h","field":"b","fallback":7}`, `{"_kv":null}`},
			{"get many", kvHGet, `{"key":"h","fields":["a@x.com","zz","d","d"]}`, `{"_kv":{"fields":{"a@x.com":{"n":1},"d":[1,2]},"count":2}}`},
			{"add again", kvHAdd, `{"key":"h","field":"c","value":1}`, `{"_kv":{"added":false,"full":false}}`},
			{"add to a full one", kvHAdd, `{"key":"h","field":"e","value":1,"max":4}`, `{"_kv":{"added":false,"full":true}}`},
			{"add", kvHAdd, `{"key":"h","field":"e","value":1,"max":5}`, `{"_kv":{"added":true,"full":false}}`},
			{"incr", kvHIncr, `{"key":"h","field":"e","by":4}`, `{"_kv":5}`},
			{"incr a new one", kvHIncr, `{"key":"h","field":"f","into":"n"}`, `{"n":1}`},
			{"length", kvHLen, `{"key":"h"}`, `{"_kv":6}`},
			{"delete", kvHDel, `{"key":"h","fields":["b","c","f","zz"]}`, `{"_kv":{"removed":3}}`},
			{"delete one again", kvHDel, `{"key":"h","field":"b"}`, `{"_kv":{"removed":0}}`},
			{"read all", kvHGetAll, `{"key":"h","into":"all"}`, `{"all":{"fields":{"a@x.com":{"n":1},"d":[1,2],"e":5},"count":3}}`},
			{"drop", kvHDrop, `{"key":"h"}`, `{}`},
			{"drop again", kvHDrop, `{"key":"h"}`, `{}`},
			{"gone", kvHLen, `{"key":"h"}`, `{"_kv":0}`},
		} {
			pay, err := callKV(t, s.fn, k, tn, "app", s.meta, `{"src":{"v":[1,2]}}`)
			if err != nil || !sameJSON(pay.Raw, s.want) {
				t.Fatalf("step %d, %s: %s %v\nwant %s", i, s.name, pay.Raw, err, s.want)
			}
		}
	})
}

// TestKVHashApartFromValues: a hash and a value of one name are two things,
// in every op of either.
func TestKVHashApartFromValues(t *testing.T) {
	eachKV(t, func(t *testing.T, k *kvstore.KV, tn string) {
		do := func(fn kvHandler, tenant, stack, meta string) string {
			t.Helper()
			pay, err := callKV(t, fn, k, tenant, stack, meta, "")
			if err != nil {
				t.Fatal(err)
			}
			return pay.Raw
		}
		do(kvHSet, tn, "app", `{"key":"x","field":"a","value":1}`)
		do(kvSet, tn, "app", `{"key":"x","value":"plain"}`)
		if got := do(kvList, tn, "app", `{}`); gjson.Get(got, "_kv.keys").Raw != `["x"]` {
			t.Fatalf("listing: %s", got)
		}
		do(kvDelete, tn, "app", `{"key":"x"}`)
		if got := do(kvHGet, tn, "app", `{"key":"x","field":"a"}`); got != `{"_kv":1}` {
			t.Fatalf("kv/delete of a value reached the hash: %s", got)
		}
		do(kvSet, tn, "app", `{"key":"x","value":"plain"}`)
		do(kvHDrop, tn, "app", `{"key":"x"}`)
		if got := do(kvGet, tn, "app", `{"key":"x"}`); got != `{"_kv":"plain"}` {
			t.Fatalf("kv/hdrop reached the value: %s", got)
		}

		// Scope: the tenant, the stack's namespace, shared across its inlets.
		do(kvHSet, tn, "app", `{"key":"y","field":"a","value":1}`)
		for _, c := range []struct{ tenant, stack, meta, want string }{
			{tn + "-b", "app", `{"key":"y"}`, `{"_kv":0}`},
			{tn, "other", `{"key":"y"}`, `{"_kv":0}`},
			{tn, "other", `{"key":"y","namespace":"app"}`, `{"_kv":1}`},
			{tn, "app/_mail", `{"key":"y"}`, `{"_kv":1}`},
		} {
			if got := do(kvHLen, c.tenant, c.stack, c.meta); got != c.want {
				t.Fatalf("%+v: %s", c, got)
			}
		}
	})
}

func TestKVHashScanPages(t *testing.T) {
	eachKV(t, func(t *testing.T, k *kvstore.KV, tn string) {
		const n = 1000 // past redis's small-hash encoding, which scans in one page
		for from := 0; from < n; from += 200 {
			var b strings.Builder
			for i := from; i < from+200; i++ {
				fmt.Fprintf(&b, `,"f%d":%d`, i, i)
			}
			if _, err := callKV(t, kvHSet, k, tn, "app", `{"key":"big","fields":{`+b.String()[1:]+`}}`, ""); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := callKV(t, kvHGetAll, k, tn, "app", `{"key":"big"}`, ""); err == nil || !strings.Contains(err.Error(), "kv/hscan") {
			t.Fatalf("an oversized hgetall: %v", err)
		}
		seen, after, pages := map[string]bool{}, "", 0
		for {
			pay, err := callKV(t, kvHScan, k, tn, "app", fmt.Sprintf(`{"key":"big","after":%q}`, after), "")
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range gjson.Get(pay.Raw, "_kv.rows").Array() {
				if r.Get("field").String() != "f"+r.Get("value").Raw {
					t.Fatalf("row %s", r.Raw)
				}
				seen[r.Get("field").String()] = true
			}
			pages++
			if after = gjson.Get(pay.Raw, "_kv.next").String(); after == "" || pages > 100 {
				break
			}
		}
		if len(seen) != n || pages < 2 {
			t.Fatalf("saw %d fields in %d pages", len(seen), pages)
		}
	})
}

func TestKVHashRefusals(t *testing.T) {
	eachKV(t, func(t *testing.T, k *kvstore.KV, tn string) {
		many := make([]string, kvstore.MaxBatchItems+1)
		for i := range many {
			many[i] = fmt.Sprintf(`"f%d"`, i)
		}
		big := strings.Repeat("x", 65536)
		for _, c := range []struct {
			name string
			fn   kvHandler
			meta string
		}{
			{"no key", kvHGetAll, `{}`},
			{"reserved namespace", kvHGetAll, `{"key":"h","namespace":"_txc.irc.room"}`},
			{"the hashes' own namespace", kvHGetAll, `{"key":"h","namespace":"_txc.hash.app"}`},
			{"slash in key", kvHGetAll, `{"key":"a/b"}`},
			{"slash in field", kvHSet, `{"key":"h","fields":{"ok":1,"a/b":1}}`},
			{"fields not an object", kvHSet, `{"key":"h","fields":["a"]}`},
			{"field and fields", kvHSet, `{"key":"h","field":"a","value":1,"fields":{"b":1}}`},
			{"no value", kvHSet, `{"key":"h","field":"a"}`},
			{"value too big", kvHSet, `{"key":"h","fields":{"ok":1,"a":"` + big + `"}}`},
			{"add without a field", kvHAdd, `{"key":"h","value":1}`},
			{"add with a bad max", kvHAdd, `{"key":"h","field":"a","value":1,"max":"lots"}`},
			{"add with max 0", kvHAdd, `{"key":"h","field":"a","value":1,"max":0}`},
			{"get without fields", kvHGet, `{"key":"h"}`},
			{"get too many", kvHGet, `{"key":"h","fields":[` + strings.Join(many, ",") + `]}`},
			{"get a field that is no name", kvHGet, `{"key":"h","fields":[1]}`},
			{"incr by a fraction", kvHIncr, `{"key":"h","field":"a","by":1.5}`},
			{"delete without fields", kvHDel, `{"key":"h"}`},
		} {
			if _, err := callKV(t, c.fn, k, tn, "app", c.meta, ""); err == nil {
				t.Errorf("%s: was not refused", c.name)
			}
		}
		// Nothing of a refused write landed.
		if pay, err := callKV(t, kvHLen, k, tn, "app", `{"key":"h"}`, ""); err != nil || pay.Raw != `{"_kv":0}` {
			t.Fatalf("after refusals: %s %v", pay.Raw, err)
		}
	})
}
