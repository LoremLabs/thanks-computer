package trace

import (
	"context"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/mr-tron/base58"
	"github.com/oklog/ulid/v2"
)

// ridAt is a chassis rid (hxid) made at t.
func ridAt(t time.Time) string {
	u := ulid.MustNew(ulid.Timestamp(t), rand.Reader)
	return base58.Encode(u[:])
}

func TestRIDTime(t *testing.T) {
	at := time.Date(2026, 12, 7, 16, 0, 40, 751e6, time.UTC)
	if got, ok := RIDTime(ridAt(at)); !ok || !got.Equal(at) {
		t.Errorf("RIDTime = %v, %v", got, ok)
	}
	for _, rid := range []string{"r-a", "resume-abc", ridAt(time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)), ridAt(time.Now().Add(48 * time.Hour))} {
		if _, ok := RIDTime(rid); ok {
			t.Errorf("RIDTime(%q) ok", rid)
		}
	}
}

// The file backend lists the traces that started inside the window, by
// their rids' time, and a window changes the ETag.
func TestListWindow(t *testing.T) {
	s, dir := newSink(t, ModeSummary)
	base := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	var rids []string
	for i := range 6 { // one a minute, oldest first
		rid := ridAt(base.Add(time.Duration(i) * time.Minute))
		rids = append(rids, rid)
		tr := s.Begin(RequestInfo{RID: rid, Src: "http", Tenant: "t", Stack: "s/0", StartedAt: time.Now(), Payload: []byte(`{}`)})
		tr.End("ok", "", []byte(`{}`))
	}
	rdr := &fileReader{dir: dir}
	ctx := context.Background()
	list := func(q ListQuery) (ListResult, string) {
		t.Helper()
		res, err := rdr.List(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, su := range res.Traces {
			got = append(got, su.RID)
		}
		return res, strings.Join(got, ",")
	}
	all, _ := list(ListQuery{Limit: 50})
	win, got := list(ListQuery{Limit: 50, Since: base.Add(2 * time.Minute), Until: base.Add(4 * time.Minute)})
	if got != rids[3]+","+rids[2] {
		t.Errorf("window [2m, 4m): got %s, want minutes 3 and 2", got)
	}
	if win.ETag == all.ETag {
		t.Error("a window shares the whole list's ETag")
	}
	if _, got := list(ListQuery{Limit: 50, Since: base.Add(5 * time.Minute)}); got != rids[5] {
		t.Errorf("since 5m: got %s", got)
	}
	if _, got := list(ListQuery{Limit: 50, Until: base.Add(time.Minute)}); got != rids[0] {
		t.Errorf("until 1m: got %s", got)
	}
}
