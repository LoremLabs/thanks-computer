package server

import (
	"testing"

	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/ready"
)

// TestNodeReadyBody — txco://node/ready tells a run pinned to _sys
// whether everything the node was meant to run is running, and names what
// isn't; it tells a tenant's run nothing, and never says why.
func TestNodeReadyBody(t *testing.T) {
	ready.Reset()
	t.Cleanup(ready.Reset)
	for _, pinned := range []string{"", "_sys"} {
		got := nodeReadyBody(pinned)
		if !gjson.Get(got, "_txc.node.ready").Bool() || len(gjson.Get(got, "_txc.node.down").Array()) != 0 {
			t.Errorf("pinned %q, nothing down: %s", pinned, got)
		}
	}
	ready.Down("notebook store", "dial tcp 10.0.0.7:5432: i/o timeout", nil)
	ready.Down("cron queue", "no such queue", nil)
	got := nodeReadyBody("_sys")
	if gjson.Get(got, "_txc.node.ready").Bool() || gjson.Get(got, "_txc.node.down").Raw != `["cron queue","notebook store"]` {
		t.Errorf("two down: %s", got)
	}
	if gjson.Get(got, "_txc.node.ready").Type != gjson.False {
		t.Errorf("ready is not a plain false, which the health op's WHEN reads: %s", got)
	}
	if got := nodeReadyBody("acme"); got != "{}" {
		t.Errorf("a tenant's run was told %s", got)
	}
}
