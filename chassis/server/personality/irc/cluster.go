package irc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	kvstore "github.com/loremlabs/thanks-computer/chassis/kv"
	"github.com/loremlabs/thanks-computer/chassis/notebook"
	"github.com/loremlabs/thanks-computer/chassis/oidc"
)

// Several nodes serving one network (design decision 3, M1).
//
// Each process is an instance, with a random id: a restarted node is a new
// instance. An instance is the authority for the connections attached to
// it, and for nothing else:
//
//   - its lease (KV, tenant _sys, `_txc.irc` lease.<inst>, a short TTL it
//     keeps renewing) says it is alive;
//   - its snapshot, one per tenant it serves (`_txc.irc` snap.<inst>),
//     lists its connections and their channels, at a presence version;
//   - each change to them is also a frame on the relay, at the next
//     version.
//
// Everything else is derived. A node's view of an instance is that
// instance's snapshot plus the frames after it, applied in version order;
// a gap is closed by reading the snapshot again; and a view counts only
// while the instance's lease is live. A dead instance is reaped by being
// ignored: there are no per-connection docs to clean up. A tenant's node
// list (`_txc.irc` nodes) names the instances with snapshots, so nobody
// lists KV.
//
// KV is written on presence changes and leases, never per message.
// Messages need no presence: they are ordered by the channel's log, and
// a frame the relay loses is read back from it.

const (
	clusterNS = "_txc.irc" // chassis-reserved: no rule can write it
	sysTenant = "_sys"
)

type cluster struct {
	srv   *server
	relay Relay
	kv    *kvstore.KV
	inst  string // this process
	node  string // this node's name, for people reading KV

	// draining: the node is stopping. Its connections are being closed so
	// their clients reconnect elsewhere; it says nothing more about them,
	// and its snapshot stands until its lease runs out, so others see no
	// QUIT and JOIN for a client that comes straight back.
	draining atomic.Bool
	quit     chan struct{}
	stopOnce sync.Once
	missedAt atomic.Int64 // unix nanos of the last resync for Missed

	// renewed is when the lease was last renewed: the loop's own. A
	// renewal a lease's length after the last one means the lease ran out
	// in between, and the others may have counted this node dead.
	renewed time.Time

	// evened is when the loop last looked at whether this node holds more
	// than its share (rebalance.go): the loop's own.
	evened time.Time
}

type leaseDoc struct {
	Node string    `json:"node"`
	At   time.Time `json:"at"`
}

type snapDoc struct {
	Inst  string    `json:"inst"`
	Node  string    `json:"node"`
	Ver   int64     `json:"ver"`
	At    time.Time `json:"at"`
	Conns []connDoc `json:"conns"`
}

type nodesDoc struct {
	Insts []string `json:"insts"`
}

// peer is this node's view of another instance's connections.
type peer struct {
	inst    string
	ver     int64
	conns   map[string]*connDoc
	pending map[int64]frame // frames past a gap
	sync    *time.Timer     // reads the snapshot if the gap stays
}

// snapWriter is the state of a network's snapshot writes.
type snapWriter struct {
	dirty, writing bool
	wrote          time.Time
	// announce: once the next write lands, ask the other nodes to read it.
	announce bool
}

// show is a change to an account's presence elsewhere, for the members
// here to hear about.
type show struct {
	account string
	chans   []string // the folded channels it changed in
	why     string
	gone    bool // a connection ended (a QUIT, if it was the account's last)
	kick    bool // taken out of a room: its log says so, not a PART
}

func newInstanceID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// newCluster joins the server to the relay and starts its lease.
func newCluster(s *server, open RelayConstructor, node string, kv *kvstore.KV) (*cluster, error) {
	cl := &cluster{srv: s, kv: kv, inst: newInstanceID(), node: node, quit: make(chan struct{})}
	s.cl = cl
	missed := func() {
		s.met.missed.Add(context.Background(), 1)
		cl.missed()
	}
	r, err := open(RelayConfig{Origin: cl.inst, Logger: s.log, Deliver: cl.deliver, Missed: missed})
	if err != nil {
		s.cl = nil
		return nil, err
	}
	cl.relay = countedRelay{Relay: r, m: s.met}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := cl.renewLease(ctx); err != nil {
		s.log.Warn("irc: writing this node's lease", zap.String("err", err.Error()))
	} else {
		cl.renewed = s.now()
	}
	go cl.loop()
	return cl, nil
}

func (cl *cluster) stop() {
	cl.stopOnce.Do(func() { close(cl.quit) })
}

func (cl *cluster) cfg() settings { return cl.srv.cfg }

func (cl *cluster) loop() {
	t := time.NewTicker(cl.cfg().leaseEvery)
	defer t.Stop()
	for {
		select {
		case <-cl.quit:
			return
		case <-t.C:
			cl.tick()
		}
	}
}

// tick renews the lease, drops views of instances whose lease is gone,
// and keeps the snapshots fresh.
func (cl *cluster) tick() {
	ctx, cancel := context.WithTimeout(context.Background(), cl.cfg().leaseEvery)
	defer cancel()
	if cl.draining.Load() {
		return
	}
	if err := cl.renewLease(ctx); err != nil {
		cl.srv.log.Warn("irc: renewing this node's lease", zap.String("err", err.Error()))
	} else {
		now := cl.srv.now()
		// Expiry is kept to the whole second, so allow one.
		lapsed := cl.renewed.IsZero() || now.Sub(cl.renewed) >= cl.cfg().leaseTTL-time.Second
		cl.renewed = now
		if lapsed {
			cl.rejoin()
		}
	}
	nets := cl.srv.activeNetworks()
	seen := map[string]bool{}
	var insts []string
	for _, n := range nets {
		n.mu.Lock()
		for inst := range n.peers {
			if !seen[inst] {
				seen[inst] = true
				insts = append(insts, inst)
			}
		}
		n.mu.Unlock()
	}
	if len(insts) > 0 {
		alive, err := cl.leases(ctx, insts)
		if err != nil {
			cl.srv.log.Warn("irc: reading leases", zap.String("err", err.Error()))
		} else {
			for _, n := range nets {
				n.dropDead(alive)
			}
		}
	}
	cl.evenOut(ctx, nets)
	now := cl.srv.now()
	for _, n := range nets {
		n.mu.Lock()
		resync := now.Sub(n.synced) >= cl.cfg().resyncEvery
		if now.Sub(n.snap.wrote) >= cl.cfg().snapEvery {
			n.dirtyLocked()
		}
		n.mu.Unlock()
		if resync {
			go n.resync(context.Background())
		}
	}
}

func (cl *cluster) renewLease(ctx context.Context) error {
	b, _ := json.Marshal(leaseDoc{Node: cl.node, At: cl.srv.now().UTC()})
	return cl.kv.Set(ctx, sysTenant, clusterNS, "lease."+cl.inst, b, cl.cfg().leaseTTL)
}

// leases reports which instances' leases are live.
func (cl *cluster) leases(ctx context.Context, insts []string) (map[string]bool, error) {
	refs := make([]kvstore.Ref, len(insts))
	for i, inst := range insts {
		refs[i] = kvstore.Ref{Namespace: clusterNS, Key: "lease." + inst}
	}
	hits, err := cl.getMany(ctx, sysTenant, refs)
	if err != nil {
		return nil, err
	}
	alive := map[string]bool{}
	for i, h := range hits {
		alive[insts[i]] = h.Found
	}
	return alive, nil
}

func (cl *cluster) snapshots(ctx context.Context, tenant string, insts []string) (map[string]snapDoc, error) {
	refs := make([]kvstore.Ref, len(insts))
	for i, inst := range insts {
		refs[i] = kvstore.Ref{Namespace: clusterNS, Key: "snap." + inst}
	}
	hits, err := cl.getMany(ctx, tenant, refs)
	if err != nil {
		return nil, err
	}
	out := map[string]snapDoc{}
	for i, h := range hits {
		var d snapDoc
		if h.Found && json.Unmarshal(h.Value, &d) == nil && d.Inst == insts[i] {
			out[insts[i]] = d
		}
	}
	return out, nil
}

// getMany is GetMany for any number of refs: a node list that has grown
// past one batch must still be readable, or it could never be pruned.
func (cl *cluster) getMany(ctx context.Context, tenant string, refs []kvstore.Ref) ([]kvstore.Hit, error) {
	hits := make([]kvstore.Hit, 0, len(refs))
	for chunk := range slices.Chunk(refs, kvstore.MaxBatchItems) {
		h, err := cl.kv.GetMany(ctx, tenant, chunk)
		if err != nil {
			return nil, err
		}
		hits = append(hits, h...)
	}
	return hits, nil
}

func (cl *cluster) nodes(ctx context.Context, tenant string) (nodesDoc, json.RawMessage, error) {
	raw, found, err := cl.kv.Get(ctx, tenant, clusterNS, "nodes")
	var d nodesDoc
	if err != nil || !found {
		return d, nil, err
	}
	_ = json.Unmarshal(raw, &d)
	return d, raw, nil
}

// editNodes changes a tenant's node list by compare-and-swap.
func (cl *cluster) editNodes(ctx context.Context, tenant string, edit func([]string) ([]string, bool)) error {
	for range 5 {
		d, raw, err := cl.nodes(ctx, tenant)
		if err != nil {
			return err
		}
		insts, changed := edit(d.Insts)
		if !changed {
			return nil
		}
		b, _ := json.Marshal(nodesDoc{Insts: insts})
		swapped, _, err := cl.kv.CAS(ctx, tenant, clusterNS, "nodes", raw == nil, raw, b, 0)
		if err != nil {
			return err
		}
		if swapped {
			return nil
		}
	}
	return nil // contended: the next resync tries again
}

func (cl *cluster) listSelf(ctx context.Context, tenant string) error {
	return cl.editNodes(ctx, tenant, func(insts []string) ([]string, bool) {
		if slices.Contains(insts, cl.inst) {
			return insts, false
		}
		return append(insts, cl.inst), true
	})
}

// prune takes dead instances off a tenant's node list. Their snapshots are
// left to expire (snapTTL): one counts for nothing without a live lease,
// and an instance that was only cut off, not dead, finds its snapshot
// still there when it comes back (see rejoin), however the prune and its
// return interleave.
func (cl *cluster) prune(ctx context.Context, tenant string, dead []string) {
	err := cl.editNodes(ctx, tenant, func(insts []string) ([]string, bool) {
		kept := slices.DeleteFunc(slices.Clone(insts), func(i string) bool { return slices.Contains(dead, i) })
		return kept, len(kept) != len(insts)
	})
	if err != nil {
		cl.srv.log.Debug("irc: pruning the node list", zap.String("err", err.Error()))
	}
}

// rejoin is for a node whose lease ran out while it went on serving:
// stalled, or cut off from KV, long enough for the others to count it dead,
// show its people leaving and take it off their node lists. It lists
// itself again and rewrites its snapshots, then asks the others to read
// them (frameSync); and it re-reads them, having perhaps missed frames too.
func (cl *cluster) rejoin() {
	nets := cl.srv.activeNetworks()
	if len(nets) == 0 {
		return
	}
	cl.srv.log.Warn("irc: this node's lease ran out while it was serving; rejoining", zap.Int("networks", len(nets)))
	for _, n := range nets {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := cl.listSelf(ctx, n.tenant); err != nil {
				n.srv.log.Warn("irc: listing this node for the tenant", zap.String("err", err.Error()))
			}
			n.mu.Lock()
			n.snap.announce = true
			n.dirtyLocked()
			n.mu.Unlock()
		}()
	}
	cl.missed()
}

// deliver takes a frame another node published.
func (cl *cluster) deliver(tenant string, b []byte) {
	var fr frame
	if json.Unmarshal(b, &fr) != nil || fr.Inst == cl.inst || fr.Inst == "" {
		return
	}
	cl.srv.met.delivered(fr.Kind, len(b))
	// Before asking whether anyone here is on the network or in the
	// channel: a share of a screen may be held here for someone whose IRC
	// connection is on another node.
	cl.srv.surfaceFrame(tenant, &fr)
	n := cl.srv.existing(tenant)
	if n == nil {
		return // nobody here to tell
	}
	switch fr.Kind {
	case frameMsg:
		n.mu.Lock()
		ch := n.channels[fr.Chan]
		n.mu.Unlock()
		if ch != nil {
			ch.offer(fr.Gen, notebook.Entry{Seq: fr.Seq, At: fr.At, Type: fr.Type, Data: fr.Data})
		}
	case frameDM:
		n.receiveDM(fr)
	case frameMark:
		if fr.Acct != "" && fr.Target != "" {
			n.marked(fr.Acct, fr.Target, fr.At)
		}
	case frameInvite:
		if fr.Acct != "" && fr.Target != "" && fr.By != "" {
			n.invited(fr.By, fr.Acct, fr.Target)
		}
	case framePeople:
		if fr.Acct != "" && validNick(fr.Target) && (fr.Type == personStar || fr.Type == personMute || fr.Type == personClear) {
			n.peopleChanged(fr.Acct, fold(fr.Target), fr.Type)
		}
	case frameSurface:
		if fr.Acct != "" && fr.Chan != "" {
			n.surfaceShared(fr.Chan, fr.Gen, fr.Acct, !fr.Gone)
		}
	case frameCard:
		id := strings.TrimPrefix(fr.Chan, selfMark)
		if fr.Acct != "" && isSelfRoom(fr.Chan) && surfaceSelfID.MatchString(id) && cardMachine.MatchString(fr.Target) && cardText.MatchString(fr.Card) {
			n.surfaceSelfCard(fr.Acct, id, fr.Target, fr.Card)
		}
	case frameDevice:
		if validNick(fr.Acct) && oidc.ValidDevice(fr.Target) && (fr.By == "" || oidc.ValidDevice(fr.By)) {
			n.deviceRemoved(fr.Acct, fr.Target, fr.By, fr.At)
		}
	case frameConn:
		if fr.Conn != nil {
			n.relayedConn(fr)
		}
	case frameSync:
		n.relayedSync(fr)
	}
}

// missed re-reads what the relay may have lost: every active network's
// presence, and every channel's and conversation's log beyond what was
// delivered.
func (cl *cluster) missed() {
	now := time.Now().UnixNano()
	if last := cl.missedAt.Load(); now-last < int64(time.Second) || !cl.missedAt.CompareAndSwap(last, now) {
		return
	}
	go cl.srv.watches.recheck(cl.srv) // a lost kick or end, for a share held here
	for _, n := range cl.srv.activeNetworks() {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			n.resync(ctx)
			n.mu.Lock()
			chans := make([]*channel, 0, len(n.channels))
			for _, ch := range n.channels {
				chans = append(chans, ch)
			}
			n.mu.Unlock()
			for _, ch := range chans {
				ch.catchUp(ctx)
			}
			n.resyncDMs(ctx)
		}()
	}
}

func (s *server) activeNetworks() []*network {
	s.mu.Lock()
	nets := make([]*network, 0, len(s.nets))
	for _, n := range s.nets {
		nets = append(nets, n)
	}
	s.mu.Unlock()
	out := nets[:0]
	for _, n := range nets {
		n.mu.Lock()
		if n.active {
			out = append(out, n)
		}
		n.mu.Unlock()
	}
	return out
}

// ---- this node's side

// changedLocked records a change to one of this node's connections: the
// next presence version, a frame for the other nodes, and the snapshot to
// rewrite. Under n.mu.
func (n *network) changedLocked(d *connDoc, gone bool, why string, kick bool) {
	cl := n.srv.cl
	if cl == nil || cl.draining.Load() {
		return
	}
	n.ver++
	cp := connDoc{ID: d.ID, Account: d.Account, Channels: slices.Clone(d.Channels)}
	if gone {
		cp.Channels = nil
	}
	b, _ := json.Marshal(frame{Kind: frameConn, Inst: cl.inst, Ver: n.ver, Conn: &cp, Gone: gone, Why: why, Kick: kick})
	cl.relay.Publish(n.tenant, b)
	n.dirtyLocked()
}

// publishSaid tells the other nodes what was just appended to a channel.
func (n *network) publishSaid(folded string, res notebook.AppendResult, typ string, data []byte) {
	cl := n.srv.cl
	if cl == nil {
		return
	}
	b, _ := json.Marshal(frame{Kind: frameMsg, Inst: cl.inst, Chan: folded, Gen: res.Generation,
		Seq: res.Seq, At: res.At, Type: typ, Data: data})
	cl.relay.Publish(n.tenant, b)
}

func (n *network) dirtyLocked() {
	n.snap.dirty = true
	if !n.snap.writing {
		n.snap.writing = true
		go n.writeSnapshot()
	}
}

// writeSnapshot writes this node's snapshot for the tenant until it is
// current: one write at a time, so a burst of changes costs a few.
func (n *network) writeSnapshot() {
	cl := n.srv.cl
	for {
		n.mu.Lock()
		if !n.snap.dirty || cl.draining.Load() {
			n.snap.writing = false
			n.mu.Unlock()
			return
		}
		doc := snapDoc{Inst: cl.inst, Node: cl.node, Ver: n.ver, At: n.srv.now().UTC(), Conns: make([]connDoc, 0, len(n.local)+len(n.held))}
		for _, d := range n.local {
			doc.Conns = append(doc.Conns, connDoc{ID: d.ID, Account: d.Account, Channels: slices.Clone(d.Channels)})
		}
		// Those handed on while this node serves are still listed as its
		// own, until whoever took each has been heard from (rebalance.go).
		for _, h := range n.held {
			doc.Conns = append(doc.Conns, connDoc{ID: h.doc.ID, Account: h.doc.Account, Channels: slices.Clone(h.doc.Channels)})
		}
		n.snap.dirty = false
		announce := n.snap.announce
		n.snap.announce = false
		n.mu.Unlock()

		sort.Slice(doc.Conns, func(i, j int) bool { return doc.Conns[i].ID < doc.Conns[j].ID })
		b, _ := json.Marshal(doc)
		n.srv.met.snapBytes.Record(context.Background(), int64(len(b)))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := cl.kv.Set(ctx, n.tenant, clusterNS, "snap."+cl.inst, b, cl.cfg().snapTTL)
		cancel()
		n.mu.Lock()
		if err != nil {
			n.snap.dirty = true
			n.snap.announce = n.snap.announce || announce
		} else {
			n.snap.wrote = n.srv.now()
		}
		n.mu.Unlock()
		if err == nil && announce {
			b, _ := json.Marshal(frame{Kind: frameSync, Inst: cl.inst, Ver: doc.Ver})
			cl.relay.Publish(n.tenant, b)
		}
		if err != nil {
			n.srv.log.Warn("irc: writing this node's snapshot", zap.String("err", err.Error()))
			select {
			case <-time.After(cl.cfg().syncRetry):
			case <-cl.quit:
			}
		}
	}
}

// activate reads the other nodes' state when the network gets its first
// connection here, and once more a moment later, in case a snapshot was
// still being written.
func (n *network) activate(ctx context.Context) {
	cl := n.srv.cl
	if err := cl.listSelf(ctx, n.tenant); err != nil {
		n.srv.log.Warn("irc: listing this node for the tenant", zap.String("err", err.Error()))
	}
	n.resync(ctx)
	time.AfterFunc(cl.cfg().settle, func() { n.resync(context.Background()) })
}

// deactivateLocked forgets the other nodes when the last connection here
// ends: there is nobody to tell about them. Under n.mu.
func (n *network) deactivateLocked() {
	n.active = false
	for _, p := range n.peers {
		if p.sync != nil {
			p.sync.Stop()
		}
	}
	n.peers, n.inChan, n.onNet = map[string]*peer{}, map[string]map[string]int{}, map[string]int{}
	n.overSince = time.Time{}
}

// ---- the other nodes, derived

// relayedSync is another instance asking to be read again: it has its
// lease back, and this node may have dropped it meanwhile.
func (n *network) relayedSync(fr frame) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.active {
		return
	}
	p := n.peers[fr.Inst]
	if p == nil {
		p = &peer{inst: fr.Inst, conns: map[string]*connDoc{}, pending: map[int64]frame{}}
		n.peers[fr.Inst] = p
	}
	if fr.Ver > p.ver {
		n.armPeerSyncLocked(p, 0)
	}
}

// relayedConn applies a change to another instance's connection, in
// version order.
func (n *network) relayedConn(fr frame) {
	n.mu.Lock()
	if !n.active {
		n.mu.Unlock()
		return
	}
	p := n.peers[fr.Inst]
	if p == nil {
		p = &peer{inst: fr.Inst, conns: map[string]*connDoc{}, pending: map[int64]frame{}}
		n.peers[fr.Inst] = p
	}
	var shows []show
	switch {
	case fr.Ver <= p.ver:
		// had it, or a snapshot already covers it
	case fr.Ver == p.ver+1:
		shows = append(shows, n.applyLocked(p, fr)...)
		p.ver = fr.Ver
		shows = append(shows, n.flushPeerLocked(p)...)
	default:
		if len(p.pending) >= maxPending {
			// Far behind: the snapshot read the sync does replaces it all.
			p.pending = map[int64]frame{}
		}
		p.pending[fr.Ver] = fr
		n.armPeerSyncLocked(p, n.srv.cfg.fillWait)
	}
	n.mu.Unlock()
	n.show(shows)
}

func (n *network) flushPeerLocked(p *peer) []show {
	var shows []show
	for v := range p.pending {
		if v <= p.ver {
			delete(p.pending, v)
		}
	}
	for {
		fr, ok := p.pending[p.ver+1]
		if !ok {
			break
		}
		delete(p.pending, fr.Ver)
		shows = append(shows, n.applyLocked(p, fr)...)
		p.ver = fr.Ver
	}
	if len(p.pending) == 0 && p.sync != nil {
		p.sync.Stop()
		p.sync = nil
	}
	return shows
}

func (n *network) armPeerSyncLocked(p *peer, after time.Duration) {
	if p.sync == nil {
		inst := p.inst
		p.sync = time.AfterFunc(after, func() { n.resyncPeer(inst) })
	}
}

// applyLocked applies one connection's new state from a frame.
func (n *network) applyLocked(p *peer, fr frame) []show {
	id := fr.Conn.ID
	var shows []show
	if old := p.conns[id]; old != nil && old.Account != fr.Conn.Account {
		// Not something an instance does; treat it as one connection
		// ending and another starting.
		s := n.setConnLocked(p, id, nil)
		s.gone = true
		shows = append(shows, s)
	}
	if fr.Gone {
		if p.conns[id] == nil {
			return shows
		}
		s := n.setConnLocked(p, id, nil)
		s.why, s.gone = fr.Why, true
		return append(shows, s)
	}
	s := n.setConnLocked(p, id, &connDoc{ID: id, Account: fr.Conn.Account, Channels: slices.Clone(fr.Conn.Channels)})
	s.why, s.kick = fr.Why, fr.Kick
	return append(shows, s)
}

// setConnLocked replaces (or, with d nil, removes) one of a peer's
// connections, keeping inChan and onNet in step, and says what changed.
func (n *network) setConnLocked(p *peer, id string, d *connDoc) show {
	old := p.conns[id]
	var account string
	var was, is []string
	if old != nil {
		account, was = old.Account, old.Channels
	}
	if d != nil {
		account, is = d.Account, d.Channels
		p.conns[id] = d
		if old == nil {
			n.onNet[account]++
		}
	} else if old != nil {
		delete(p.conns, id)
		if n.onNet[account]--; n.onNet[account] <= 0 {
			delete(n.onNet, account)
		}
	}
	var changed []string
	for _, f := range was {
		if !slices.Contains(is, f) {
			if n.inChan[f][account]--; n.inChan[f][account] <= 0 {
				delete(n.inChan[f], account)
				if len(n.inChan[f]) == 0 {
					delete(n.inChan, f)
				}
			}
			changed = append(changed, f)
		}
	}
	for _, f := range is {
		if !slices.Contains(was, f) {
			if n.inChan[f] == nil {
				n.inChan[f] = map[string]int{}
			}
			n.inChan[f][account]++
			changed = append(changed, f)
		}
	}
	return show{account: account, chans: changed}
}

// replaceLocked takes a snapshot newer than the view as the view.
func (n *network) replaceLocked(p *peer, snap snapDoc) []show {
	var shows []show
	keep := map[string]bool{}
	for i := range snap.Conns {
		d := snap.Conns[i]
		keep[d.ID] = true
		if old := p.conns[d.ID]; old != nil && old.Account != d.Account {
			s := n.setConnLocked(p, d.ID, nil)
			s.gone = true
			shows = append(shows, s)
		}
		shows = append(shows, n.setConnLocked(p, d.ID, &connDoc{ID: d.ID, Account: d.Account, Channels: slices.Clone(d.Channels)}))
	}
	for id := range p.conns {
		if !keep[id] {
			s := n.setConnLocked(p, id, nil)
			s.gone = true
			shows = append(shows, s)
		}
	}
	p.ver = snap.Ver
	return append(shows, n.flushPeerLocked(p)...)
}

// dropPeerLocked forgets an instance whose lease is gone: every
// connection it had ends.
func (n *network) dropPeerLocked(p *peer, why string) []show {
	var shows []show
	for id := range p.conns {
		s := n.setConnLocked(p, id, nil)
		s.why, s.gone = why, true
		shows = append(shows, s)
	}
	if p.sync != nil {
		p.sync.Stop()
	}
	delete(n.peers, p.inst)
	return shows
}

const lostWhy = "Connection lost"

// maxPending bounds the frames held past a gap in one instance's
// versions, should its snapshot stay unreadable.
const maxPending = 1024

// dropDead drops the views of instances whose lease is gone.
func (n *network) dropDead(alive map[string]bool) {
	n.mu.Lock()
	var shows []show
	var dead []string
	for inst, p := range n.peers {
		if live, checked := alive[inst]; checked && !live {
			shows = append(shows, n.dropPeerLocked(p, lostWhy)...)
			dead = append(dead, inst)
		}
	}
	n.mu.Unlock()
	n.show(shows)
	if len(dead) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		n.srv.cl.prune(ctx, n.tenant, dead)
	}
}

// resyncPeer reads one instance's snapshot to close a gap in its frames.
// A snapshot not yet past the gap is read again shortly.
func (n *network) resyncPeer(inst string) {
	cl := n.srv.cl
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	snaps, serr := cl.snapshots(ctx, n.tenant, []string{inst})
	alive, aerr := cl.leases(ctx, []string{inst})
	cancel()

	n.mu.Lock()
	p := n.peers[inst]
	if p == nil || !n.active {
		n.mu.Unlock()
		return
	}
	p.sync = nil
	var shows []show
	switch {
	case serr != nil || aerr != nil:
		// try again
	case !alive[inst]:
		shows = n.dropPeerLocked(p, lostWhy)
	default:
		if snap, ok := snaps[inst]; ok && snap.Ver > p.ver {
			shows = n.replaceLocked(p, snap)
		}
	}
	if n.peers[inst] == p && len(p.pending) > 0 {
		n.armPeerSyncLocked(p, cl.cfg().syncRetry)
	}
	n.mu.Unlock()
	n.show(shows)
}

// resync reads every listed instance's lease and snapshot: when the
// network becomes active here, when the relay may have lost frames, and
// now and then in case it lost some without saying.
func (n *network) resync(ctx context.Context) {
	cl := n.srv.cl
	n.mu.Lock()
	if !n.active {
		n.mu.Unlock()
		return
	}
	n.synced = n.srv.now()
	known := make([]string, 0, len(n.peers))
	for inst := range n.peers {
		known = append(known, inst)
	}
	n.mu.Unlock()

	list, _, err := cl.nodes(ctx, n.tenant)
	if err != nil {
		n.srv.log.Warn("irc: reading the node list", zap.String("err", err.Error()))
		return
	}
	if !slices.Contains(list.Insts, cl.inst) {
		_ = cl.listSelf(ctx, n.tenant)
	}
	var cands []string
	for _, inst := range append(list.Insts, known...) {
		if inst != cl.inst && !slices.Contains(cands, inst) {
			cands = append(cands, inst)
		}
	}
	if len(cands) == 0 {
		return
	}
	alive, err := cl.leases(ctx, cands)
	if err != nil {
		n.srv.log.Warn("irc: reading leases", zap.String("err", err.Error()))
		return
	}
	var live, dead []string
	for _, inst := range cands {
		if alive[inst] {
			live = append(live, inst)
		} else if slices.Contains(list.Insts, inst) {
			dead = append(dead, inst)
		}
	}
	snaps, err := cl.snapshots(ctx, n.tenant, live)
	if err != nil {
		n.srv.log.Warn("irc: reading snapshots", zap.String("err", err.Error()))
		return
	}

	n.mu.Lock()
	if !n.active {
		n.mu.Unlock()
		return
	}
	var shows []show
	for inst, p := range n.peers {
		if live, checked := alive[inst]; checked && !live {
			shows = append(shows, n.dropPeerLocked(p, lostWhy)...)
		}
	}
	for _, inst := range live {
		snap, ok := snaps[inst]
		if !ok {
			continue // listed, not yet written: its frames or the next resync will do
		}
		p := n.peers[inst]
		if p == nil {
			p = &peer{inst: inst, conns: map[string]*connDoc{}, pending: map[int64]frame{}}
			n.peers[inst] = p
		}
		if snap.Ver > p.ver {
			shows = append(shows, n.replaceLocked(p, snap)...)
		}
	}
	n.mu.Unlock()
	n.show(shows)
	if len(dead) > 0 {
		cl.prune(ctx, n.tenant, dead)
	}
}

// show tells the members here about changes to accounts' presence
// elsewhere. An account that has left a channel is a PART, unless the
// connection that ended was its last anywhere: then those who shared a
// channel with it hear one QUIT.
func (n *network) show(shows []show) {
	for _, s := range shows {
		if len(s.chans) == 0 {
			continue
		}
		quit := s.gone && !n.stillOn(s.account)
		why := s.why
		if quit && why == "" {
			why = "Connection closed"
		}
		quitTo := map[*client]bool{}
		for _, f := range s.chans {
			n.mu.Lock()
			ch := n.channels[f]
			n.mu.Unlock()
			if ch == nil {
				continue
			}
			if s.kick {
				// The room's log tells them, in order (kickLocked); this
				// frame may come before it, and must not take the account
				// out of what the members here know first.
				continue
			}
			ch.mu.Lock()
			for _, m := range ch.reconcileLocked(s.account) {
				switch {
				case quit:
					quitTo[m] = true
				default:
					m.sendFrom(s.account, "PART", ch.name, why)
				}
			}
			ch.mu.Unlock()
		}
		for m := range quitTo {
			m.sendFrom(s.account, "QUIT", why)
		}
	}
}
