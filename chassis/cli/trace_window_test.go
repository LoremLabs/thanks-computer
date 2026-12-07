package cli

import (
	"crypto/rand"
	"testing"
	"time"

	"github.com/mr-tron/base58"
	"github.com/oklog/ulid/v2"
)

func TestParseTraceTime(t *testing.T) {
	loc := time.FixedZone("here", -5*3600)
	now := time.Date(2026, 12, 7, 11, 30, 0, 0, loc)
	started := time.Date(2026, 12, 7, 16, 0, 40, 751e6, time.UTC)
	u := ulid.MustNew(ulid.Timestamp(started), rand.Reader)
	rid := base58.Encode(u[:])
	for in, want := range map[string]time.Time{
		"15m":                    now.Add(-15 * time.Minute),
		"90s":                    now.Add(-90 * time.Second),
		"3d":                     now.AddDate(0, 0, -3),
		"0d":                     now,
		"2026-12-07T16:00:00Z":   time.Date(2026, 12, 7, 16, 0, 0, 0, time.UTC),
		"2026-12-07T16:00:00.5Z": time.Date(2026, 12, 7, 16, 0, 0, 5e8, time.UTC),
		"2026-12-06":             time.Date(2026, 12, 6, 0, 0, 0, 0, loc),
		"2026-12-06 09:15":       time.Date(2026, 12, 6, 9, 15, 0, 0, loc),
		"2026-12-06T09:15:30":    time.Date(2026, 12, 6, 9, 15, 30, 0, loc),
		"09:15":                  time.Date(2026, 12, 7, 9, 15, 0, 0, loc),
		rid:                      started,
		"":                       {},
	} {
		got, err := parseTraceTime(in, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("parseTraceTime(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"-5m", "soon", "yesterday", "2026-13-01", "r-a"} {
		if _, err := parseTraceTime(bad, now); err == nil {
			t.Errorf("parseTraceTime(%q) took it", bad)
		}
	}
}

func TestDescribeWindow(t *testing.T) {
	since := time.Date(2026, 12, 7, 20, 9, 46, 0, time.FixedZone("here", 3600))
	until := since.Add(90 * time.Second)
	for _, c := range []struct {
		since, until time.Time
		want         string
	}{
		{since, until, "started 2026-12-07T19:09:46Z – 2026-12-07T19:11:16Z"},
		{since, time.Time{}, "started since 2026-12-07T19:09:46Z"},
		{time.Time{}, until, "started before 2026-12-07T19:11:16Z"},
		{time.Time{}, time.Time{}, ""},
	} {
		if got := describeWindow(c.since, c.until); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
}
