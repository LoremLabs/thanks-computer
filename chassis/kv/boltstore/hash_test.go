package boltstore

import (
	"context"
	"testing"

	"go.etcd.io/bbolt"
)

// TestHashEmptiedIsGone — a hash whose last field goes is removed, as Redis
// removes it, by a delete or by a move out of it.
func TestHashEmptiedIsGone(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, true)
	gone := func(key string) bool {
		var none bool
		if err := s.view(func(tx *bbolt.Tx) error { none = s.hashOf(tx, key) == nil; return nil }); err != nil {
			t.Fatal(err)
		}
		return none
	}
	if err := s.HashSet(ctx, "h", []string{"a", "b"}, [][]byte{[]byte("1"), []byte("2")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HashDel(ctx, "h", []string{"a"}); err != nil || gone("h") {
		t.Fatalf("one field left: gone %v, %v", gone("h"), err)
	}
	if _, err := s.HashMove(ctx, "h", "b", "g", "b", []byte("2")); err != nil || !gone("h") || gone("g") {
		t.Fatalf("moved out: h gone %v, g gone %v, %v", gone("h"), gone("g"), err)
	}
	if _, err := s.HashDel(ctx, "g", []string{"b"}); err != nil || !gone("g") {
		t.Fatalf("deleted: g gone %v, %v", gone("g"), err)
	}
}
