package server

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/auth/registry"
	"github.com/loremlabs/thanks-computer/chassis/operation"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/scheduled"
)

// An event put with `promptly` and already due wakes the scheduler; one put
// without it, or not yet due, does not. A full wake channel never blocks.
func TestScheduleOpPromptlyWakesWhenDue(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "scheduled.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := scheduled.NewStore(db, registry.SQLite)
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	later := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	cases := []struct {
		name, meta string
		woke       bool
	}{
		{"due and promptly", `{"idempotency_key":"a","schedule_at":"` + now + `","promptly":true}`, true},
		{"due, not promptly", `{"idempotency_key":"b","schedule_at":"` + now + `"}`, false},
		{"promptly, not due", `{"idempotency_key":"c","schedule_at":"` + later + `","promptly":true}`, false},
	}
	for _, c := range cases {
		wake := make(chan struct{}, 1)
		ctx := operation.WithMeta(processor.WithTenant(context.Background(), "acme"), c.meta)
		out, err := scheduleOp(ctx, store, wake, nil)
		if err != nil || gjson.Get(out.Raw, "_schedule.id").String() == "" {
			t.Fatalf("%s: not enqueued: %v %s", c.name, err, out.Raw)
		}
		if woke := len(wake) == 1; woke != c.woke {
			t.Errorf("%s: woke = %v, want %v", c.name, woke, c.woke)
		}
	}
	full := make(chan struct{}, 1)
	full <- struct{}{}
	ctx := operation.WithMeta(processor.WithTenant(context.Background(), "acme"),
		`{"idempotency_key":"d","schedule_at":"`+now+`","promptly":true}`)
	if _, err := scheduleOp(ctx, store, full, nil); err != nil {
		t.Fatalf("a full wake channel: %v", err)
	}
}

// A node with no scheduled store answers an error the rule can read; it
// does not panic and it does not pretend to have armed anything.
func TestScheduleOpWithoutStoreIsDisabled(t *testing.T) {
	out, err := scheduleOp(context.Background(), nil, nil, nil)
	if err == nil {
		t.Fatal("want an error from txco://schedule with no store")
	}
	got := gjson.Get(out.Raw, "_schedule.error").String()
	if !strings.HasPrefix(got, "txco_schedule_disabled") {
		t.Fatalf("_schedule.error = %q, want it to start with txco_schedule_disabled", got)
	}
}
