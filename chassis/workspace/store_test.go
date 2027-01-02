package workspace

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "rt.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := NewStore(db, nil)
	if err := s.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStoreRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return base }

	if r, err := s.Get(ctx, "acme", "agents", "tools"); err != nil || r != nil {
		t.Fatalf("Get on empty = %+v, %v", r, err)
	}
	if err := s.Upsert(ctx, Row{Tenant: "acme", Stack: "agents", Name: "tools", Provider: "local", ProviderRef: "/w/acme/agents/tools"}); err != nil {
		t.Fatal(err)
	}
	r, err := s.Get(ctx, "acme", "agents", "tools")
	if err != nil || r == nil {
		t.Fatalf("Get = %+v, %v", r, err)
	}
	if r.ID != ID("acme", "agents", "tools") || r.Status != StatusCreated || r.Network != "public" || !r.CreatedAt.Equal(base) || !r.LastUsedAt.Equal(base) || r.DestroyedAt != nil {
		t.Errorf("row = %+v", r)
	}

	later := base.Add(time.Hour)
	if err := s.Touch(ctx, r.ID, later, "run-1", ""); err != nil {
		t.Fatal(err)
	}
	r, _ = s.Get(ctx, "acme", "agents", "tools")
	if r.RunID != "run-1" || r.Status != StatusRunning || !r.LastUsedAt.Equal(later) {
		t.Errorf("after touch = %+v", r)
	}
	if err := s.SetCheckpoint(ctx, r.ID, "v2"); err != nil {
		t.Fatal(err)
	}
	r, _ = s.Get(ctx, "acme", "agents", "tools")
	if r.CheckpointRef != "v2" {
		t.Errorf("checkpoint_ref = %q", r.CheckpointRef)
	}

	// Destroy keeps the row, flips status, clears the run.
	if err := s.MarkDestroyed(ctx, r.ID, later.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	r, _ = s.Get(ctx, "acme", "agents", "tools")
	if r.Status != StatusDestroyed || r.DestroyedAt == nil || r.RunID != "" {
		t.Errorf("after destroy = %+v", r)
	}

	// Recreate in place: same row id, status reset, destroyed_at cleared,
	// the fresh environment's empty run/checkpoint written.
	if err := s.Upsert(ctx, Row{Tenant: "acme", Stack: "agents", Name: "tools", Provider: "sprites", ProviderRef: "acme-agents-tools-abcd1234"}); err != nil {
		t.Fatal(err)
	}
	r2, _ := s.Get(ctx, "acme", "agents", "tools")
	if r2.ID != r.ID || r2.Status != StatusCreated || r2.DestroyedAt != nil || r2.Provider != "sprites" || r2.CheckpointRef != "" || !r2.CreatedAt.Equal(base) {
		t.Errorf("after recreate = %+v", r2)
	}
}

func TestStoreListIdleAndList(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	seed := func(tenant, name string, lastUsed time.Time, destroyed bool) {
		t.Helper()
		if err := s.Upsert(ctx, Row{Tenant: tenant, Stack: "s", Name: name, Provider: "local", ProviderRef: "/" + tenant + "/" + name, LastUsedAt: lastUsed, CreatedAt: lastUsed}); err != nil {
			t.Fatal(err)
		}
		if destroyed {
			if err := s.MarkDestroyed(ctx, ID(tenant, "s", name), lastUsed); err != nil {
				t.Fatal(err)
			}
		}
	}
	seed("acme", "old", base.Add(-40*24*time.Hour), false)
	seed("acme", "older", base.Add(-50*24*time.Hour), false)
	seed("acme", "fresh", base.Add(-time.Hour), false)
	seed("acme", "gone", base.Add(-90*24*time.Hour), true)
	seed("beta", "old", base.Add(-31*24*time.Hour), false)

	idle, err := s.ListIdle(ctx, base.Add(-30*24*time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range idle {
		got = append(got, r.Tenant+"/"+r.Name)
	}
	want := []string{"acme/older", "acme/old", "beta/old"} // oldest first; destroyed and fresh excluded
	if len(got) != len(want) {
		t.Fatalf("ListIdle = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ListIdle = %v, want %v", got, want)
		}
	}
	if idle2, _ := s.ListIdle(ctx, base.Add(-30*24*time.Hour), 1); len(idle2) != 1 || idle2[0].Name != "older" {
		t.Errorf("ListIdle limit: %+v", idle2)
	}

	all, err := s.List(ctx, "acme", false, 0)
	if err != nil || len(all) != 3 || all[0].Name != "fresh" {
		t.Errorf("List(acme) = %+v, %v", all, err)
	}
	withGone, _ := s.List(ctx, "acme", true, 0)
	if len(withGone) != 4 {
		t.Errorf("List(acme, destroyed) = %d rows", len(withGone))
	}
	every, _ := s.List(ctx, "", false, 0)
	if len(every) != 4 {
		t.Errorf("List(all) = %d rows", len(every))
	}
}

func TestStoreUpsertValidation(t *testing.T) {
	s := newTestStore(t)
	for _, r := range []Row{
		{Stack: "s", Name: "n", Provider: "p", ProviderRef: "r"},
		{Tenant: "t", Name: "n", Provider: "p", ProviderRef: "r"},
		{Tenant: "t", Stack: "s", Provider: "p", ProviderRef: "r"},
		{Tenant: "t", Stack: "s", Name: "n", ProviderRef: "r"},
		{Tenant: "t", Stack: "s", Name: "n", Provider: "p"},
	} {
		if err := s.Upsert(context.Background(), r); err == nil {
			t.Errorf("Upsert(%+v) accepted", r)
		}
	}
}

// A provider reference is held by one live row at a time. Claim is how an
// identity takes one before anything is made under it.
func TestStoreClaim(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	a := Row{Tenant: "acme", Stack: "agents", Name: "tools", Provider: "sprites", ProviderRef: "machine-1"}
	b := Row{Tenant: "acme-agents", Stack: "tools", Name: "build", Provider: "sprites", ProviderRef: "machine-1"}
	aID, bID := ID(a.Tenant, a.Stack, a.Name), ID(b.Tenant, b.Stack, b.Name)

	if got, err := s.Claim(ctx, a); err != nil || got != ClaimHeld {
		t.Fatalf("first claim = %v, %v, want held", got, err)
	}
	if r, _ := s.Get(ctx, a.Tenant, a.Stack, a.Name); r == nil || r.Status != StatusCreating {
		t.Fatalf("claimed row = %+v, want creating", r)
	}
	// The same identity claims again: its own row, rewritten.
	if got, err := s.Claim(ctx, a); err != nil || got != ClaimHeld {
		t.Fatalf("second claim by the holder = %v, %v, want held", got, err)
	}
	// Another identity is refused, and gets no row.
	if got, err := s.Claim(ctx, b); err != nil || got != ClaimTaken {
		t.Fatalf("claim of a held reference = %v, %v, want taken", got, err)
	}
	if r, _ := s.Get(ctx, b.Tenant, b.Stack, b.Name); r != nil {
		t.Fatalf("a refused claim left a row: %+v", r)
	}
	if taken, err := s.RefTaken(ctx, "sprites", "machine-1", bID); err != nil || !taken {
		t.Fatalf("RefTaken for the other identity = %v, %v, want true", taken, err)
	}
	if taken, err := s.RefTaken(ctx, "sprites", "machine-1", aID); err != nil || taken {
		t.Fatalf("RefTaken for the holder = %v, %v, want false", taken, err)
	}
	// The same reference at another provider is another thing.
	other := b
	other.Provider = "local"
	if got, err := s.Claim(ctx, other); err != nil || got != ClaimHeld {
		t.Fatalf("claim at another provider = %v, %v, want held", got, err)
	}
	if err := s.MarkDestroyed(ctx, bID, time.Time{}); err != nil {
		t.Fatal(err)
	}

	// Confirm makes the claim a workspace; a confirmed row is still the holder.
	if err := s.Confirm(ctx, aID, "sprites", "machine-1"); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Get(ctx, a.Tenant, a.Stack, a.Name); r == nil || r.Status != StatusCreated {
		t.Fatalf("confirmed row = %+v, want created", r)
	}
	if got, _ := s.Claim(ctx, b); got != ClaimTaken {
		t.Fatalf("claim of a confirmed reference = %v, want taken", got)
	}
	// Release touches a creating row only: a confirmed workspace stays.
	if err := s.Release(ctx, aID, "sprites", "machine-1", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Get(ctx, a.Tenant, a.Stack, a.Name); r == nil || r.Status != StatusCreated {
		t.Fatalf("Release changed a confirmed row: %+v", r)
	}

	// Once the holder is destroyed the reference is free, and the destroyed
	// row keeps it as history.
	if err := s.MarkDestroyed(ctx, aID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Claim(ctx, b); err != nil || got != ClaimHeld {
		t.Fatalf("claim after the holder was destroyed = %v, %v, want held", got, err)
	}
	if err := s.Release(ctx, bID, "sprites", "machine-1", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Get(ctx, b.Tenant, b.Stack, b.Name); r == nil || r.Status != StatusDestroyed {
		t.Fatalf("released claim = %+v, want destroyed", r)
	}
	// Confirm cannot revive a released claim.
	if err := s.Confirm(ctx, bID, "sprites", "machine-1"); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Get(ctx, b.Tenant, b.Stack, b.Name); r == nil || r.Status != StatusDestroyed {
		t.Fatalf("Confirm revived a released claim: %+v", r)
	}
}

// The index is the lock: a plain Upsert of a second live row with a held
// reference fails, whoever writes it.
func TestStoreLiveReferenceIsUnique(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.Upsert(ctx, Row{Tenant: "acme", Stack: "agents", Name: "tools", Provider: "sprites", ProviderRef: "machine-1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Upsert(ctx, Row{Tenant: "beta", Stack: "agents", Name: "tools", Provider: "sprites", ProviderRef: "machine-1"}); err == nil {
		t.Fatal("a second live row took a held reference")
	}
	if r, _ := s.Get(ctx, "beta", "agents", "tools"); r != nil {
		t.Fatalf("the refused row exists: %+v", r)
	}
	// A claim never takes an attached name, as UpsertUnlessAttached does not.
	if err := s.Upsert(ctx, Row{Tenant: "acme", Stack: "agents", Name: "mac", Provider: ProviderAttached, ProviderRef: "atc-1"}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Claim(ctx, Row{Tenant: "acme", Stack: "agents", Name: "mac", Provider: "sprites", ProviderRef: "machine-2"}); err != nil || got != ClaimAttached {
		t.Fatalf("claim of an attached name = %v, %v, want attached", got, err)
	}
	if r, _ := s.Get(ctx, "acme", "agents", "mac"); r == nil || r.Provider != ProviderAttached || r.ProviderRef != "atc-1" {
		t.Fatalf("an attached row was rewritten: %+v", r)
	}
}
