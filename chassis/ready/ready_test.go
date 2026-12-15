package ready

import (
	"fmt"
	"testing"
)

func TestReady(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	if !OK() || len(State()) != 0 {
		t.Fatalf("a node nothing has reported on: ok %v, %v", OK(), State())
	}
	Down("notebook store", "dial tcp: timeout", nil)
	Down("irc", "no notebook store", nil)
	Down("irc", "no notebook store on this node", nil) // said again: one entry, the latest reason
	if OK() {
		t.Error("ok with two parts down")
	}
	if got := fmt.Sprint(State()); got != "[{irc no notebook store on this node} {notebook store dial tcp: timeout}]" {
		t.Errorf("state: %s", got)
	}
	Up("irc")
	Up("never down")
	if OK() || len(State()) != 1 {
		t.Errorf("after one came back: ok %v, %v", OK(), State())
	}
	Up("notebook store")
	if !OK() {
		t.Error("not ok with everything back")
	}
}
