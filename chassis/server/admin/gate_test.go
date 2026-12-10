package admin

import (
	"context"
	"errors"
	"testing"

	"github.com/loremlabs/thanks-computer/chassis/config"
)

// A single node, with no feed at all, gates and releases locally.
func TestSetGateOnASingleNode(t *testing.T) {
	c := newRuntimeStateTestController(t)
	ctx := context.Background()

	if err := c.SetGate(ctx, "default", true, 402, "credit_exhausted"); err != nil {
		t.Fatalf("SetGate(true): %v", err)
	}
	_, suspended, status, reason, ok := runtimeStateRow(t, c, "tnt_default")
	if !ok || suspended != 1 || status != 402 || reason != "credit_exhausted" {
		t.Fatalf("after gate: ok=%v suspended=%d status=%d reason=%q", ok, suspended, status, reason)
	}

	if err := c.SetGate(ctx, "default", false, 0, ""); err != nil {
		t.Fatalf("SetGate(false): %v", err)
	}
	if _, suspended, _, _, _ := runtimeStateRow(t, c, "tnt_default"); suspended != 0 {
		t.Fatalf("after release: suspended=%d, want 0", suspended)
	}
}

// A node that follows the feed and cannot publish must refuse, and write
// nothing: its write would reach no other node. The credit reconciler reads
// the error as "not done" and leaves the change to a node that can publish.
func TestSetGateRefusesOnAFollowerThatCannotPublish(t *testing.T) {
	c := newTestController(t, config.Config{Personalities: "admin", AuthMode: "open", FeedSource: "file", FeedSink: "nop"})
	if _, err := c.pu.RuntimeDB.Exec(tenantRuntimeStateDDL); err != nil {
		t.Fatalf("create tenant_runtime_state: %v", err)
	}

	err := c.SetGate(context.Background(), "default", true, 402, "credit_exhausted")
	if !errors.Is(err, ErrGateCannotPublish) {
		t.Fatalf("SetGate on a source-only node: err=%v, want ErrGateCannotPublish", err)
	}
	if _, _, _, _, ok := runtimeStateRow(t, c, "tnt_default"); ok {
		t.Fatal("a refused gate wrote a runtime row")
	}

	// Releasing is refused the same way: an unpublished release would leave
	// the web tier refusing a tenant that has credit again.
	if err := c.SetGate(context.Background(), "default", false, 0, ""); !errors.Is(err, ErrGateCannotPublish) {
		t.Fatalf("SetGate(false) on a source-only node: err=%v, want ErrGateCannotPublish", err)
	}
}

// A node with both halves of the feed is a full member of the fleet: allowed.
func TestSetGateFollowsFeedOnlyWhenASourceIsNamed(t *testing.T) {
	for _, tc := range []struct {
		source string
		want   bool
	}{{"", false}, {"nop", false}, {"file", true}, {"nats", true}} {
		c := &Controller{}
		c.pu = newRuntimeStateTestController(t).pu
		c.pu.Conf.FeedSource = tc.source
		if got := c.followsFeed(); got != tc.want {
			t.Errorf("followsFeed(%q) = %v, want %v", tc.source, got, tc.want)
		}
	}
}
