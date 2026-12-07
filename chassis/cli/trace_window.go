package cli

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/trace"
)

// parseTraceTime reads a --since or --before value as a moment:
//
//   - a duration back from now: 90s, 15m, 2h, 3d;
//   - an RFC 3339 time: 2026-12-07T16:00:00Z;
//   - a local date, date and time, or time today: 2026-12-07,
//     2026-12-07 16:00, 2026-12-07T16:00:05, 16:00;
//   - a request id: the moment that request started.
func parseTraceTime(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if d, err := time.ParseDuration(s); err == nil && d >= 0 {
		return now.Add(-d), nil
	}
	if days, ok := strings.CutSuffix(s, "d"); ok {
		if n, err := strconv.Atoi(days); err == nil && n >= 0 {
			return now.AddDate(0, 0, -n), nil
		}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	loc := now.Location()
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}
	for _, layout := range []string{"15:04:05", "15:04"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			y, m, d := now.Date()
			return time.Date(y, m, d, t.Hour(), t.Minute(), t.Second(), 0, loc), nil
		}
	}
	if t, ok := trace.RIDTime(s); ok {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("%q is not a duration (15m, 3d), a time (2026-12-07 16:00, RFC 3339) or a request id", s)
}

// describeWindow says which part of time a list covers, or "" for all of
// it, in UTC as the list's start times are.
func describeWindow(since, until time.Time) string {
	f := func(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
	switch {
	case !since.IsZero() && !until.IsZero():
		return fmt.Sprintf("started %s – %s", f(since), f(until))
	case !since.IsZero():
		return "started since " + f(since)
	case !until.IsZero():
		return "started before " + f(until)
	}
	return ""
}
