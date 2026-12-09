package notebook

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/loremlabs/thanks-computer/chassis/auth/registry"
)

// checkGenerations is the generation contract on any engine: every
// append, a retried one too, reports the head's generation, and a delete
// and recreate reports a new one.
func checkGenerations(t *testing.T, s *Store, ref Ref) {
	t.Helper()
	ctx := context.Background()
	appendT := func(key string, ttl time.Duration) AppendResult {
		t.Helper()
		r, err := s.Append(ctx, AppendReq{Ref: ref, Type: "irc.msg", ObjectKey: key, TTL: ttl})
		if err != nil {
			t.Fatalf("append %q: %v", key, err)
		}
		return r
	}
	first := appendT("a", 0) // creates the head
	h, ok, err := s.Stat(ctx, ref)
	if err != nil || !ok {
		t.Fatalf("stat: ok=%v err=%v", ok, err)
	}
	if first.Generation == 0 || first.Generation != h.Generation {
		t.Fatalf("first append generation %d, head %d", first.Generation, h.Generation)
	}
	// On Postgres these take the one-statement path: no head TTL, a key
	// not yet used, with and without a per-append TTL.
	for i, r := range []AppendResult{appendT("b", 0), appendT("c", time.Hour), appendT("", time.Hour)} {
		if r.Generation != h.Generation || r.Seq != int64(i+2) || r.Existed {
			t.Errorf("append %d = %+v, want seq %d in generation %d", i+2, r, i+2, h.Generation)
		}
	}
	if again := appendT("b", 0); !again.Existed || again.Seq != 2 || again.Generation != h.Generation {
		t.Errorf("retried append = %+v, want the original seq 2 in generation %d", again, h.Generation)
	}

	// An append that names the generation: only into that one.
	if r, err := s.Append(ctx, AppendReq{Ref: ref, Type: "irc.msg", ObjectKey: "d", IfGeneration: h.Generation}); err != nil || r.Seq != 5 {
		t.Errorf("append at the generation = %+v, %v; want seq 5", r, err)
	}
	var gerr *GenerationError
	if _, err := s.Append(ctx, AppendReq{Ref: ref, Type: "irc.msg", TTL: time.Hour, IfGeneration: h.Generation + 1}); !errors.As(err, &gerr) {
		t.Errorf("append at another generation: err = %v, want a GenerationError", err)
	}
	if now, _, _ := s.Stat(ctx, ref); now.HighSeq != 5 {
		t.Errorf("after a refused append the head is at %d, want 5", now.HighSeq)
	}

	if _, err := s.Delete(ctx, ref.Tenant, ref.Namespace, ref.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, AppendReq{Ref: ref, Type: "irc.msg", IfGeneration: h.Generation}); !errors.As(err, &gerr) {
		t.Errorf("append to a deleted notebook's generation: err = %v, want a GenerationError", err)
	}
	if _, ok, _ := s.Stat(ctx, ref); ok {
		t.Error("an append at a deleted generation made the notebook again")
	}
	reborn := appendT("a", 0)
	if reborn.Seq != 1 || reborn.Generation == h.Generation || reborn.Generation == 0 {
		t.Errorf("after delete: %+v, want seq 1 in a new generation (old %d)", reborn, h.Generation)
	}
}

func TestAppendReportsGeneration(t *testing.T) {
	s, _ := newTestStore(t)
	checkGenerations(t, s, testRef)
}

// TestAppendReportsGenerationPostgres runs the same contract against a
// real Postgres, where appends take the one-statement path (appendFast),
// which nothing else exercises. TXCO_TEST_PG_DSN names a scratch
// database; the test writes only its own uniquely named notebook and
// deletes it.
func TestAppendReportsGenerationPostgres(t *testing.T) {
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
	ref := Ref{Tenant: "test-" + hex.EncodeToString(b), Namespace: "core", Name: "gen"}
	t.Cleanup(func() { _, _ = s.Delete(context.Background(), ref.Tenant, ref.Namespace, ref.Name) })
	checkGenerations(t, s, ref)

	// And the fast path by name, so a fallback to the transaction can't
	// pass for it.
	h, _, err := s.Stat(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	r, ok, err := s.appendFast(context.Background(), ref, "irc.msg", []byte(`{}`), "fast", time.Hour, h.Generation)
	if err != nil || !ok {
		t.Fatalf("appendFast: ok=%v err=%v", ok, err)
	}
	if r.Seq != h.HighSeq+1 || r.Generation != h.Generation {
		t.Errorf("appendFast = %+v, want seq %d in generation %d", r, h.HighSeq+1, h.Generation)
	}
}
