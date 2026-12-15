package irc

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/server/personality/tcp"
)

// Evening out: a node that holds more than its share hands connections on.
//
// Connections land on a node and stay. After every node has restarted in
// turn they are all on the one that restarted first, and a node that
// joins takes none until people come and go. So a node that has held
// more than its share for a while hands the excess on, as a node that is
// stopping hands on everything (resume.go), and goes on serving: the edge
// that keeps each client's connection takes it to another node, which
// carries the session on. Only a connection such an edge keeps can move.
//
// What a node counts:
//
//   - who is serving: the roster, in KV beside the leases (tenant _sys,
//     `_txc.irc` roster), of every instance with a live lease. A node
//     lists itself whether or not anyone is connected to it, which is the
//     point: the node lists the networks keep (cluster.go) name only the
//     instances somebody is already on;
//   - how many connections each has, for one network: its own, and the
//     others' as it has derived them.
//
// Its share is the total over the nodes serving. Over that by more than
// the slack, for rebalanceAfter without a break, it hands on the excess,
// a few a second, and looks again next time. The wait is longer than the
// pause between nodes in a rolling restart, so a restart half done is not
// evened out.
//
// Where a connection lands is the edge's upstream's choice, not this
// node's, and a load balancer that doesn't count connections sends as
// many back as it sends on. So for a few seconds (moveRefuse) the node
// turns away a connection it has just handed on (Admit), before the head
// has said it reached a handler: the edge dials again, and it lands on
// another node. Only for those few seconds, and only its own: if there
// is nowhere else, the connection comes home and is carried on here
// (takeBack), and a connection another node hands on, stopping or not,
// is never turned away.
//
// A node that goes on serving can't hand a connection on the way one
// that is stopping does, by saying nothing: it would go on writing
// snapshots, without the connection, and the others would see a QUIT. So
// it goes on listing the connection as its own for a hold time (held),
// and counts it here as present elsewhere (away). By the end of the hold
// the node that took it has said so, under the same connection id, and
// dropping the entry then changes nobody's view of who is present. If no
// node took it, the entry ending is the connection ending, and is said.

const (
	// evenSlackPct and evenSlackMin are how far over its share a node may
	// be and leave things alone: a tenth, and never fewer than this many.
	evenSlackPct = 10
	evenSlackMin = 5
)

// heldEntry is a connection this node handed on while it went on serving:
// its entry as the other nodes know it, until the hold ends.
type heldEntry struct {
	doc   connDoc
	timer *time.Timer
}

// hold takes c's entry out of the connections that are this node's to
// change, and keeps it listed as it stands. From here c counts as present
// elsewhere, in the channels it was in. Nothing is said to anyone.
func (n *network) hold(c *client) {
	n.mu.Lock()
	d := n.local[c.id]
	if d == nil {
		n.mu.Unlock()
		return
	}
	delete(n.local, c.id)
	h := &heldEntry{doc: connDoc{ID: d.ID, Account: d.Account, Channels: slices.Clone(d.Channels)}}
	n.held[c.id] = h
	s := n.setConnLocked(n.away, c.id, &connDoc{ID: d.ID, Account: d.Account, Channels: slices.Clone(d.Channels)})
	id := c.id
	h.timer = time.AfterFunc(n.srv.cfg.moveHold, func() { n.unhold(id, h) })
	n.mu.Unlock()
	n.show([]show{s})
}

// unhold ends a held entry: the connection is no longer this node's to
// list. The other nodes are told it is gone from here, which changes
// nothing they show if one of them has it; and the members here hear it
// leave only if nobody does.
func (n *network) unhold(id string, h *heldEntry) {
	n.mu.Lock()
	if n.held[id] != h {
		n.mu.Unlock()
		return
	}
	delete(n.held, id)
	s := n.setConnLocked(n.away, id, nil)
	s.gone = true
	n.changedLocked(&h.doc, true, "", false)
	if len(n.local) == 0 && len(n.held) == 0 {
		n.deactivateLocked()
	}
	n.mu.Unlock()
	n.show([]show{s})
}

// takeBack is for a connection this node handed on that the edge brought
// straight back: its held entry becomes its own again, channels and all,
// so the other nodes see nothing change. It stays counted as present
// elsewhere until its channels have been put back (settled). false: c is
// not one of this node's held.
func (n *network) takeBack(ctx context.Context, c *client) bool {
	n.mu.Lock()
	h := n.held[c.id]
	if h == nil || h.doc.Account != c.account {
		n.mu.Unlock()
		return false
	}
	h.timer.Stop()
	delete(n.held, c.id)
	n.local[c.id] = &h.doc
	n.conns[c.account]++
	p := n.people[c.account]
	arriving := p == nil
	if arriving {
		p = &person{clients: map[*client]struct{}{}, peers: map[string]bool{}}
		n.people[c.account] = p
	}
	p.clients[c] = struct{}{}
	n.mu.Unlock()
	if arriving {
		n.loadPeers(ctx, c.account)
	}
	return true
}

// settled ends the counting of a connection as present elsewhere, once it
// is back in its channels here.
func (n *network) settled(id string) {
	n.mu.Lock()
	if n.away.conns[id] == nil {
		n.mu.Unlock()
		return
	}
	s := n.setConnLocked(n.away, id, nil)
	n.mu.Unlock()
	n.show([]show{s})
}

// sentOn notes a ticket this node made for a connection it handed on to
// even things out.
func (s *server) sentOn(hash string) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for h, until := range s.sent {
		if !now.Before(until) {
			delete(s.sent, h)
		}
	}
	s.sent[hash] = now.Add(s.cfg.moveRefuse)
}

var errOwnTicket = errors.New("irc: this node has just handed that connection on")

var _ tcp.Admitter = (*server)(nil)

// Admit turns away a connection this node handed on moments ago to even
// things out (tcp.Admitter): the point was for another node to have it.
// The ticket is not read, and stays good.
func (s *server) Admit(rc tcp.RoutedConn) error {
	if rc.Resumed == nil || s.draining.Load() {
		return nil
	}
	hash := linkHash(string(rc.Resumed))
	s.mu.Lock()
	until, ok := s.sent[hash]
	s.mu.Unlock()
	if ok && s.now().Before(until) {
		s.met.turnedAway.Add(context.Background(), 1)
		return errOwnTicket
	}
	return nil
}

// ---- who is serving

const rosterKey = "roster"

// serving lists the instances serving irc with a live lease, this one
// among them, and keeps the roster: it adds this instance, and takes off
// those whose lease is gone.
func (cl *cluster) serving(ctx context.Context) (map[string]bool, error) {
	raw, found, err := cl.kv.Get(ctx, sysTenant, clusterNS, rosterKey)
	if err != nil {
		return nil, err
	}
	var d nodesDoc
	if found {
		_ = json.Unmarshal(raw, &d)
	}
	others := slices.DeleteFunc(slices.Clone(d.Insts), func(i string) bool { return i == cl.inst })
	alive := map[string]bool{}
	if len(others) > 0 {
		if alive, err = cl.leases(ctx, others); err != nil {
			return nil, err
		}
	}
	live := map[string]bool{cl.inst: true}
	kept := []string{cl.inst}
	for _, inst := range others {
		if alive[inst] {
			live[inst] = true
			kept = append(kept, inst)
		}
	}
	slices.Sort(kept)
	if !slices.Equal(kept, d.Insts) {
		// By compare-and-swap, and not retried: whoever lost writes what
		// they see next time, and a roster a moment stale costs one look.
		b, _ := json.Marshal(nodesDoc{Insts: kept})
		if !found {
			raw = nil
		}
		_, _, _ = cl.kv.CAS(ctx, sysTenant, clusterNS, rosterKey, !found, raw, b, 0)
	}
	return live, nil
}

// ---- evening out

// evenOut is the loop's look at whether this node holds more than its
// share of each network, every rebalanceEvery. It keeps the roster even
// when nobody is connected here.
func (cl *cluster) evenOut(ctx context.Context, nets []*network) {
	cfg := cl.cfg()
	now := cl.srv.now()
	if cfg.rebalanceAfter <= 0 || cfg.rebalanceEvery <= 0 || now.Sub(cl.evened) < cfg.rebalanceEvery {
		return
	}
	cl.evened = now
	live, err := cl.serving(ctx)
	if err != nil {
		cl.srv.log.Warn("irc: reading who is serving", zap.String("err", err.Error()))
		return
	}
	for _, n := range nets {
		n.evenOut(live)
	}
}

// evenOut hands on what this node holds of the network beyond its share,
// once it has been over it for rebalanceAfter.
func (n *network) evenOut(live map[string]bool) {
	cfg := n.srv.cfg
	now := n.srv.now()
	n.mu.Lock()
	mine, total := len(n.local), len(n.local)
	for inst, p := range n.peers {
		if live[inst] {
			total += len(p.conns)
		}
	}
	nodes := len(live)
	share := (total + nodes - 1) / nodes
	over := mine - share
	if over <= max(share*evenSlackPct/100, evenSlackMin) {
		n.overSince = time.Time{}
		n.mu.Unlock()
		return
	}
	if n.overSince.IsZero() {
		n.overSince = now
	}
	if now.Sub(n.overSince) < cfg.rebalanceAfter || n.evening {
		n.mu.Unlock()
		return
	}
	// Only a connection an edge keeps can be handed on.
	var move []*client
	for _, p := range n.people {
		for c := range p.clients {
			if len(move) < over && c.rc.Park != nil && c.rc.Release != nil {
				move = append(move, c)
			}
		}
	}
	if len(move) == 0 {
		n.mu.Unlock()
		return
	}
	n.evening = true
	n.mu.Unlock()

	n.srv.log.Info("irc: evening out: handing connections on to the other nodes",
		zap.String("tenant", n.tenant), zap.Int("handing_on", len(move)), zap.Int("here", mine),
		zap.Int("share", share), zap.Int("network", total), zap.Int("nodes", nodes))
	go func() {
		defer func() {
			n.mu.Lock()
			n.evening = false
			n.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(len(move)+1)*(cfg.rebalancePace+resumeWait))
		defer cancel()
		for _, c := range move {
			if n.srv.draining.Load() {
				return // the node is stopping: Drain hands everything on
			}
			c.evening.Store(true)
			c.park(ctx)
			select {
			case <-time.After(cfg.rebalancePace):
			case <-ctx.Done():
				return
			}
		}
	}()
}
