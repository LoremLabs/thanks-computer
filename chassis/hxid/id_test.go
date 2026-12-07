package hxid

import (
	"sync"
	"testing"
	"time"

	"github.com/mr-tron/base58"
)

func TestNewUnique(t *testing.T) {
	const n = 10000
	const workers = 16

	seen := sync.Map{}
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := 0; i < n/workers; i++ {
				s := New().String()
				if _, dup := seen.LoadOrStore(s, struct{}{}); dup {
					t.Errorf("duplicate id: %s", s)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestStringSortable(t *testing.T) {
	a := New().String()
	b := New().String()
	if !(a < b) {
		t.Fatalf("expected a < b lexicographically, got a=%q b=%q", a, b)
	}
}

func TestStringDecodes(t *testing.T) {
	s := New().String()
	decoded, err := base58.Decode(s)
	if err != nil {
		t.Fatalf("base58.Decode failed: %v", err)
	}
	if len(decoded) != 16 {
		t.Fatalf("expected 16 bytes, got %d", len(decoded))
	}
}

func TestNewTimeSortAlias(t *testing.T) {
	// Both should produce well-formed, decodable IDs of the same shape.
	a := New().String()
	b := NewTimeSort().String()
	for _, s := range []string{a, b} {
		decoded, err := base58.Decode(s)
		if err != nil || len(decoded) != 16 {
			t.Fatalf("invalid id %q: err=%v len=%d", s, err, len(decoded))
		}
	}
}

// TestTime — an ID tells when it was made, to the millisecond; what isn't
// one says so.
func TestTime(t *testing.T) {
	before := time.Now().Truncate(time.Millisecond)
	id := New().String()
	after := time.Now()
	got, ok := Time(id)
	if !ok || got.Before(before) || got.After(after) {
		t.Fatalf("Time(%s) = %v, %v; made between %v and %v", id, got, ok, before, after)
	}
	// A request id from the fleet: started 2026-12-07T16:00:40.751Z.
	if got, ok := Time("ChneLRTDnanXqJ3qhMW2r"); !ok || !got.Equal(time.Date(2026, 12, 7, 16, 0, 40, 751e6, time.UTC)) {
		t.Errorf("fleet rid: %v %v", got, ok)
	}
	for _, s := range []string{"", "0OIl", "abc", id + id} {
		if _, ok := Time(s); ok {
			t.Errorf("Time(%q) ok", s)
		}
	}
}
