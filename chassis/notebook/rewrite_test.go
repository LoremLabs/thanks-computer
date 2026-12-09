package notebook

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/auth/registry"
)

// checkRewrite is the Rewrite contract on any engine: it replaces the type
// and data of the one entry named, only while that entry is as its caller
// read it, and changes nothing else.
func checkRewrite(t *testing.T, s *Store, ref Ref) {
	t.Helper()
	ctx := context.Background()
	clk := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clk }
	put := func(typ, key, data string, ttl time.Duration) AppendResult {
		t.Helper()
		r, err := s.Append(ctx, AppendReq{Ref: ref, Type: typ, ObjectKey: key, Data: json.RawMessage(data), TTL: ttl})
		if err != nil {
			t.Fatalf("append %q: %v", key, err)
		}
		return r
	}
	entries := func() []Entry {
		t.Helper()
		r, err := s.Read(ctx, ReadReq{Ref: ref})
		if err != nil {
			t.Fatal(err)
		}
		return r.Entries
	}
	rewrite := func(seq, gen int64, ifType string) bool {
		t.Helper()
		ok, err := s.Rewrite(ctx, RewriteReq{Ref: ref, Seq: seq, IfGeneration: gen, IfType: ifType,
			Type: "redacted", Data: json.RawMessage(`{"by":"alice"}`)})
		if err != nil {
			t.Fatalf("rewrite seq %d: %v", seq, err)
		}
		return ok
	}

	put("privmsg", "a", `{"text":"one"}`, 0)
	two := put("privmsg", "b", `{"text":"a secret"}`, time.Hour)
	put("topic", "c", `{"text":"three"}`, 0)
	short := put("privmsg", "d", `{"text":"four"}`, time.Minute)
	gen := two.Generation
	was := entries()
	head, _, _ := s.Stat(ctx, ref)

	if !rewrite(two.Seq, gen, "privmsg") {
		t.Fatal("the entry as read was not rewritten")
	}
	now := entries()
	if len(now) != 4 {
		t.Fatalf("%d entries after a rewrite, want 4", len(now))
	}
	for i, e := range now {
		w := was[i]
		if i == 1 {
			w.Type, w.Data = "redacted", json.RawMessage(`{"by":"alice"}`)
		}
		if e.Seq != w.Seq || !e.At.Equal(w.At) || e.Type != w.Type || string(e.Data) != string(w.Data) ||
			e.ObjectKey != w.ObjectKey || !e.ExpiresAt.Equal(w.ExpiresAt) {
			t.Errorf("entry %d = %+v, want %+v", i+1, e, w)
		}
	}
	if h, _, _ := s.Stat(ctx, ref); h != head {
		t.Errorf("head after a rewrite = %+v, want it as it was, %+v", h, head)
	}
	// Its key still names it: a retried append writes nothing.
	if again := put("privmsg", "b", `{"text":"a secret"}`, time.Hour); !again.Existed || again.Seq != two.Seq {
		t.Errorf("append with the rewritten entry's key = %+v, want the original", again)
	}

	// Only the entry as its caller read it.
	for _, c := range []struct {
		why  string
		seq  int64
		gen  int64
		from string
	}{
		{"already rewritten", two.Seq, gen, "privmsg"},
		{"of another type", 3, gen, "privmsg"},
		{"no such entry", 99, gen, "privmsg"},
		{"another generation", 1, gen + 1, "privmsg"},
	} {
		if rewrite(c.seq, c.gen, c.from) {
			t.Errorf("%s: rewritten", c.why)
		}
	}
	clk = clk.Add(2 * time.Minute)
	if rewrite(short.Seq, gen, "privmsg") {
		t.Error("an expired entry: rewritten")
	}
	// It expires when it was going to, and is swept then.
	clk = clk.Add(time.Hour)
	if n, err := s.Sweep(ctx, clk, 10); err != nil || n != 2 {
		t.Errorf("sweep past the rewritten entry's expiry: %d, %v; want it and the short one gone", n, err)
	}

	// A notebook deleted and made again: its entry at the same seq stays.
	if _, err := s.Delete(ctx, ref.Tenant, ref.Namespace, ref.Name); err != nil {
		t.Fatal(err)
	}
	if rewrite(1, gen, "privmsg") {
		t.Error("a deleted notebook: rewritten")
	}
	reborn := put("privmsg", "a", `{"text":"new"}`, 0)
	if rewrite(reborn.Seq, gen, "privmsg") {
		t.Error("the notebook made again, by the old generation: rewritten")
	}
	if e := entries(); len(e) != 1 || string(e[0].Data) != `{"text":"new"}` {
		t.Errorf("the new notebook's entry = %+v, want it untouched", e)
	}
}

func TestRewrite(t *testing.T) {
	s, _ := newTestStore(t)
	checkRewrite(t, s, testRef)
}

// TestRewritePostgres runs the same contract against a real Postgres, as
// TestAppendReportsGenerationPostgres does.
func TestRewritePostgres(t *testing.T) {
	dsn := os.Getenv("TXCO_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("TXCO_TEST_PG_DSN not set; skipping the Postgres notebook test")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := NewStore(db, registry.Postgres)
	if err := s.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("ensure schema: %v", err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	ref := Ref{Tenant: "test-" + hex.EncodeToString(b), Namespace: "core", Name: "rewrite"}
	t.Cleanup(func() { _, _ = s.Delete(context.Background(), ref.Tenant, ref.Namespace, ref.Name) })
	checkRewrite(t, s, ref)
}

func TestRewriteInputGuards(t *testing.T) {
	s, _ := newTestStore(t)
	ok := RewriteReq{Ref: testRef, Seq: 1, IfGeneration: 1, IfType: "privmsg", Type: "redacted"}
	for why, change := range map[string]func(*RewriteReq){
		"no seq":        func(r *RewriteReq) { r.Seq = 0 },
		"no generation": func(r *RewriteReq) { r.IfGeneration = 0 },
		"no type":       func(r *RewriteReq) { r.Type = "" },
		"no type to be": func(r *RewriteReq) { r.IfType = "" },
		"data not JSON": func(r *RewriteReq) { r.Data = json.RawMessage(`{`) },
		"a bad name":    func(r *RewriteReq) { r.Ref.Name = "a/../b" },
	} {
		req := ok
		change(&req)
		if changed, err := s.Rewrite(context.Background(), req); err == nil || changed || ErrorCode(err) == "" {
			t.Errorf("%s: changed=%v err=%v, want a coded error", why, changed, err)
		}
	}
}
