package clicmd

import (
	"context"
	"testing"
)

func TestCursorRoundtrip(t *testing.T) {
	if got := Cursor(context.Background()); got != "" {
		t.Fatalf("cursor on a bare context = %q, want empty", got)
	}
	ctx := WithCursor(context.Background(), "c123")
	if got := Cursor(ctx); got != "c123" {
		t.Fatalf("cursor = %q, want c123", got)
	}
}

// A registration's summary is what a client's help menu prints; one without a
// summary still runs and is listed with none, for the client to leave out.
func TestListCarriesSummaries(t *testing.T) {
	h := func(context.Context, []string) (Result, error) { return Result{}, nil }
	Register("zz-op", h, Summary("  An operator's verb  "))
	Register("aa-op", h)
	RegisterTenant("zz-tenant", h, Summary("A tenant's verb"))

	find := func(list []Info, name string) (Info, int) {
		for i, in := range list {
			if in.Name == name {
				return in, i
			}
		}
		t.Fatalf("%q not listed in %+v", name, list)
		return Info{}, -1
	}
	zz, zi := find(List(), "zz-op")
	aa, ai := find(List(), "aa-op")
	if zz.Summary != "An operator's verb" {
		t.Errorf("summary = %q, want it trimmed", zz.Summary)
	}
	if aa.Summary != "" {
		t.Errorf("unsummarised command has summary %q", aa.Summary)
	}
	if ai > zi {
		t.Errorf("List is not sorted by name: aa-op at %d, zz-op at %d", ai, zi)
	}
	if in, _ := find(ListTenant(), "zz-tenant"); in.Summary != "A tenant's verb" {
		t.Errorf("tenant summary = %q", in.Summary)
	}
	for _, in := range ListTenant() {
		if in.Name == "zz-op" {
			t.Errorf("a super-admin command is in the tenant list")
		}
	}
	if _, ok := Lookup("aa-op"); !ok {
		t.Errorf("a command without a summary must still be registered")
	}
}
