// Package ready is what a node knows about whether all of it is running.
//
// A chassis starts with whatever it can. A store that fails to open, or a
// head that cannot serve without one, is logged and left off until the
// node restarts, and everything else goes on: one unreachable database is
// no reason to refuse the whole node's traffic. But then nothing says the
// node is less than it should be. Its health endpoint answers ok, a deploy
// moves on to the next node, and a load balancer sends it work it will
// refuse.
//
// So each such part says here that it is down, and why. A node is ready
// when nothing has. What to do about a node that isn't is not decided
// here: the health endpoint is an op of the `_sys` boot stack, which asks
// (`txco://node/ready`) and answers as its operator wrote it to.
//
// Only what was meant to run counts. A head that is switched off, or a
// store nothing is configured to use, never says it is down.
//
// What is down stays down: a store is opened once, at start, and handed to
// everything that uses it. A part that may come back, a database that was
// unreachable for a moment, says how to tell (a Probe), and Watch, where
// the operator has asked for it, restarts the node once one would succeed
// (recover.go).
//
// Leaf package: no chassis imports, so anything that starts can report.
package ready

import (
	"context"
	"sort"
	"sync"
	"sync/atomic"
)

// Probe tells whether a part that is down would come up now: nil if it
// would. It does what starting the part did and undoes it, leaving nothing
// open behind it.
type Probe func(ctx context.Context) error

// Item is one part of the node that is not running.
type Item struct {
	Name string `json:"name"`          // what: "notebook store", "irc"
	Why  string `json:"why,omitempty"` // as it was logged when it failed
}

var (
	mu     sync.Mutex
	down   = map[string]string{}
	probes = map[string]Probe{}
	count  atomic.Int32
)

// Down says a part of the node that was meant to run is not running. It
// stays down until Up, which for most is the node's next start. probe, if
// not nil, tells whether it would come up now; nil for a part a restart
// would not bring back (a bad configuration, a local disk).
func Down(name, why string, probe Probe) {
	mu.Lock()
	defer mu.Unlock()
	down[name] = why
	if probe != nil {
		probes[name] = probe
	} else {
		delete(probes, name)
	}
	count.Store(int32(len(down)))
}

// Up says a part that was down is running again.
func Up(name string) {
	mu.Lock()
	defer mu.Unlock()
	delete(down, name)
	delete(probes, name)
	count.Store(int32(len(down)))
}

// OK reports whether everything meant to run is running. It is one atomic
// read: a health check asks every few seconds, on every node.
func OK() bool { return count.Load() == 0 }

// State lists what is down, by name.
func State() []Item {
	mu.Lock()
	defer mu.Unlock()
	out := make([]Item, 0, len(down))
	for name, why := range down {
		out = append(out, Item{Name: name, Why: why})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// probing lists the parts that are down and have a probe.
func probing() map[string]Probe {
	mu.Lock()
	defer mu.Unlock()
	out := make(map[string]Probe, len(probes))
	for name, p := range probes {
		out[name] = p
	}
	return out
}

// Reset forgets everything: for tests.
func Reset() {
	mu.Lock()
	defer mu.Unlock()
	down, probes = map[string]string{}, map[string]Probe{}
	count.Store(0)
}
