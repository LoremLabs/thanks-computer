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

// schedule_in is seconds from now, instead of schedule_at; not both, and
// a number, 0 or more.
func TestScheduleTime(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		meta string
		want time.Time
		bad  string
	}{
		{`{"schedule_in":300}`, now.Add(5 * time.Minute), ""},
		{`{"schedule_in":0}`, now, ""},
		{`{"schedule_in":1.5}`, now.Add(1500 * time.Millisecond), ""},
		{`{"schedule_at":"2026-12-11T08:00:00Z"}`, time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC), ""},
		{`{"schedule_in":-1}`, time.Time{}, "must be seconds"},
		{`{"schedule_in":"300"}`, time.Time{}, "must be seconds"},
		{`{"schedule_in":1e12}`, time.Time{}, "must be seconds"},
		{`{"schedule_in":5,"schedule_at":"2026-12-11T08:00:00Z"}`, time.Time{}, "not both"},
		{`{}`, time.Time{}, "missing"},
		{`{"schedule_at":"tomorrow"}`, time.Time{}, "RFC3339"},
	}
	for _, c := range cases {
		got, bad := scheduleTime([]byte(c.meta), now)
		if c.bad != "" {
			if !strings.Contains(bad, c.bad) {
				t.Errorf("%s: %q, want %q", c.meta, bad, c.bad)
			}
			continue
		}
		if bad != "" || !got.Equal(c.want) {
			t.Errorf("%s: %v %q, want %v", c.meta, got, bad, c.want)
		}
	}
}

// An event put with schedule_in is stored for that many seconds from now.
func TestScheduleOpIn(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "scheduled.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := scheduled.NewStore(db, registry.SQLite)
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	ctx := operation.WithMeta(processor.WithTenant(context.Background(), "acme"), `{"idempotency_key":"in","schedule_in":300}`)
	out, err := scheduleOp(ctx, store, nil, nil)
	if err != nil {
		t.Fatalf("%v %s", err, out.Raw)
	}
	at, err := time.Parse(time.RFC3339, gjson.Get(out.Raw, "_schedule.scheduled_at").String())
	if err != nil {
		t.Fatal(err)
	}
	if lo, hi := before.Add(299*time.Second), time.Now().Add(301*time.Second); at.Before(lo) || at.After(hi) {
		t.Fatalf("scheduled at %v, want about 5 minutes from %v", at, before)
	}
}
