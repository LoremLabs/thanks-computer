package irc

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/notebook"
)

// Presence (design decision 3): a node is authoritative only for the
// connections attached to it, and everything else is derived. An account
// may hold several connections, on several nodes; it is present in a
// channel while any of them has joined it, and on the network while any is
// connected. What people see — JOIN, PART, QUIT — follows the account, so a
// second connection, or one dropping while another stays, shows them
// nothing.
//
// Each channel keeps what its members here have been told (shown), and
// every change, local or from another node, reconciles that with the
// account's presence: local connections, plus the other nodes' connections
// as this node has derived them (cluster.go).

// network is one tenant's IRC network on this node.
type network struct {
	srv    *server
	tenant string

	mu       sync.Mutex
	channels map[string]*channel // by folded name
	conns    map[string]int      // account → its registered connections here

	// With a relay (cluster.go). local is this node's registered
	// connections, as the other nodes see them; ver counts changes to it.
	// peers are the other instances' connections, derived from their
	// snapshots and frames; inChan and onNet are what they add up to.
	local  map[string]*connDoc       // by connection id
	ver    int64                     // never reset while the process lives
	active bool                      // has local connections, so holds peers
	peers  map[string]*peer          // by instance
	inChan map[string]map[string]int // folded channel → account → connections elsewhere
	onNet  map[string]int            // account → connections elsewhere
	snap   snapWriter                // this node's snapshot for the tenant
	synced time.Time                 // the last full resync
}

func (s *server) network(tenant string) *network {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.nets[tenant]
	if n == nil {
		n = &network{
			srv: s, tenant: tenant, channels: map[string]*channel{}, conns: map[string]int{},
			local: map[string]*connDoc{}, peers: map[string]*peer{},
			inChan: map[string]map[string]int{}, onNet: map[string]int{},
		}
		s.nets[tenant] = n
	}
	return n
}

// existing is the tenant's network if this node has one.
func (s *server) existing(tenant string) *network {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nets[tenant]
}

// connect counts a newly registered connection. The first one here makes
// the network active: with a relay, it reads the other nodes' state.
func (n *network) connect(ctx context.Context, c *client) {
	n.mu.Lock()
	n.conns[c.account]++
	d := &connDoc{ID: c.rc.RID, Account: c.account}
	n.local[d.ID] = d
	activating := !n.active
	n.active = true
	n.changedLocked(d, false, "")
	n.mu.Unlock()
	if activating && n.srv.cl != nil {
		n.activate(ctx)
	}
}

// disconnect uncounts a connection that is ending, and reports whether
// its account is still on the network, here or on another node.
func (n *network) disconnect(c *client, why string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if d := n.local[c.rc.RID]; d != nil {
		delete(n.local, d.ID)
		n.changedLocked(d, true, why)
	}
	if n.conns[c.account]--; n.conns[c.account] <= 0 {
		delete(n.conns, c.account)
	}
	if len(n.local) == 0 {
		n.deactivateLocked()
	}
	return n.conns[c.account]+n.onNet[c.account] > 0
}

// joined and parted record a local connection's channels.
func (n *network) joined(c *client, folded string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if d := n.local[c.rc.RID]; d != nil {
		d.Channels = append(d.Channels, folded)
		n.changedLocked(d, false, "")
	}
}

func (n *network) parted(c *client, folded, why string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	d := n.local[c.rc.RID]
	if d == nil {
		return
	}
	for i, f := range d.Channels {
		if f == folded {
			d.Channels = append(d.Channels[:i:i], d.Channels[i+1:]...)
			n.changedLocked(d, false, why)
			return
		}
	}
}

// elsewhereIn reports whether account has a connection in the channel on
// another node.
func (n *network) elsewhereIn(folded, account string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.inChan[folded][account] > 0
}

// stillOn reports whether account has a connection anywhere.
func (n *network) stillOn(account string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.conns[account]+n.onNet[account] > 0
}

// channel is one channel's state on this node: its local members, what
// they have been told, and the sequencer that delivers what is said in it
// in seq order.
//
// Lock order: a channel's mu may be held while taking its network's mu,
// never the other way round.
type channel struct {
	net                  *network
	name, folded, chanID string
	ref                  notebook.Ref
	refs                 int // under net.mu: members plus joins in flight

	mu       sync.Mutex
	members  map[*client]struct{}
	accounts map[string]int  // account → its connections in the channel, here
	shown    map[string]bool // the accounts the members here know are present
	topic    topicDoc        // read when the channel is set up here, then kept by its log

	// The sequencer. next is the seq to deliver next, 0 while the channel
	// has no local member (nothing to deliver to, and the head to start
	// from is read again on the next join). fillTo asks for a catch-up read
	// up to that seq even with nothing pending.
	gen, retired int64
	next, fillTo int64
	pending      map[int64]notebook.Entry
	fill         *time.Timer
}

// join adds c to the channel name, creating it here if need be. The
// others hear the JOIN if c's account wasn't already present; the joiner
// hears its own JOIN and the names before anything said in the channel.
func (n *network) join(ctx context.Context, c *client, name string) (*channel, error) {
	f := fold(name)
	n.mu.Lock()
	ch := n.channels[f]
	if ch == nil {
		id := chanID(f)
		ch = &channel{
			net: n, name: name, folded: f, chanID: id, ref: chanRef(n.tenant, id),
			members: map[*client]struct{}{}, accounts: map[string]int{}, shown: map[string]bool{},
			pending: map[int64]notebook.Entry{},
		}
		n.channels[f] = ch
	}
	ch.refs++
	n.mu.Unlock()

	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.next == 0 {
		head, ok, err := n.srv.logs.Stat(ctx, ch.ref)
		if err != nil {
			n.release(ch)
			return nil, err
		}
		ch.gen, ch.next = 0, 1
		if ok {
			ch.gen, ch.next = head.Generation, head.HighSeq+1
		}
		// The topic after the head (see topic.go): a change since is
		// either in KV already or delivered from the log.
		t, err := n.srv.topics.get(ctx, n.tenant, ch.chanID)
		if err != nil {
			n.srv.log.Warn("irc: reading a channel's topic", zap.String("err", err.Error()))
		}
		ch.topic = t
		// Whoever is here through other nodes: the joiner's NAMES says so.
		ch.shown = n.elsewhere(f)
	}
	ch.members[c] = struct{}{}
	ch.accounts[c.account]++
	n.joined(c, f)
	ch.reconcileLocked(c.account)
	c.sendFrom(c.account, "JOIN", ch.name)
	if ch.topic.Text != "" {
		c.sendTopic(ch.name, ch.topic)
	}
	c.names(ch.name, ch.nicksLocked())
	return ch, nil
}

// elsewhere lists the accounts in a channel through other nodes.
func (n *network) elsewhere(folded string) map[string]bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := map[string]bool{}
	for a, k := range n.inChan[folded] {
		if k > 0 {
			out[a] = true
		}
	}
	return out
}

// part takes c out of the channel at its own request: it hears its PART,
// and the others do if its account is no longer present.
func (n *network) part(c *client, ch *channel, reason string) {
	ch.mu.Lock()
	c.sendFrom(c.account, "PART", ch.name, reason)
	ch.removeLocked(c)
	n.parted(c, ch.folded, reason)
	for _, m := range ch.reconcileLocked(c.account) {
		m.sendFrom(c.account, "PART", ch.name, reason)
	}
	ch.mu.Unlock()
	n.release(ch)
}

// leave takes c out as it disconnects, and returns who should hear that
// its account left: everyone still here, if it is no longer present.
func (n *network) leave(c *client, ch *channel) []*client {
	ch.mu.Lock()
	ch.removeLocked(c)
	left := ch.reconcileLocked(c.account)
	ch.mu.Unlock()
	n.release(ch)
	return left
}

func (ch *channel) removeLocked(c *client) {
	if _, ok := ch.members[c]; !ok {
		return
	}
	delete(ch.members, c)
	if ch.accounts[c.account]--; ch.accounts[c.account] <= 0 {
		delete(ch.accounts, c.account)
	}
	if len(ch.members) == 0 {
		ch.next, ch.fillTo, ch.pending, ch.shown = 0, 0, map[int64]notebook.Entry{}, map[string]bool{}
		ch.topic = topicDoc{}
		if ch.fill != nil {
			ch.fill.Stop()
			ch.fill = nil
		}
	}
}

// reconcileLocked brings what the members here know of account into line
// with its presence. If it has arrived, they hear a JOIN. If it has left,
// reconcile returns who should hear that, for the caller to send a PART or
// a QUIT.
func (ch *channel) reconcileLocked(account string) (left []*client) {
	if len(ch.members) == 0 {
		return nil // nobody to tell; shown is read again on the next join
	}
	present := ch.accounts[account] > 0 || ch.net.elsewhereIn(ch.folded, account)
	switch {
	case present && !ch.shown[account]:
		ch.shown[account] = true
		for m := range ch.members {
			if m.account != account {
				m.sendFrom(account, "JOIN", ch.name)
			}
		}
	case !present && ch.shown[account]:
		delete(ch.shown, account)
		for m := range ch.members {
			left = append(left, m)
		}
	}
	return left
}

// release drops a reference, and the channel with the last one.
func (n *network) release(ch *channel) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if ch.refs--; ch.refs <= 0 && n.channels[ch.folded] == ch {
		delete(n.channels, ch.folded)
	}
}

// nicks lists the accounts present, one nick each.
func (ch *channel) nicks() []string {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.nicksLocked()
}

func (ch *channel) nicksLocked() []string {
	out := make([]string, 0, len(ch.shown))
	for a := range ch.shown {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

func (ch *channel) isMember(c *client) bool {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	_, ok := ch.members[c]
	return ok
}

// offer hands the sequencer an entry from the channel's log: one this
// node just appended, or one relayed from another node. Entries are
// delivered in seq order, each once; an early one waits for the gap before
// it to arrive, or to be read from the log (gapFill).
func (ch *channel) offer(gen int64, e notebook.Entry) {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.next == 0 || gen == ch.retired {
		return
	}
	if gen != ch.gen {
		ch.newGenerationLocked(gen)
	}
	ch.acceptLocked(e)
}

// newGenerationLocked follows the log to a new generation: it was
// recreated (only an operator can delete it), its seqs start again at 1,
// and the old generation's are stale.
func (ch *channel) newGenerationLocked(gen int64) {
	if ch.gen != 0 {
		ch.retired = ch.gen
		ch.pending = map[int64]notebook.Entry{}
	}
	ch.gen, ch.next, ch.fillTo = gen, 1, 0
}

func (ch *channel) acceptLocked(e notebook.Entry) {
	switch {
	case e.Seq < ch.next:
		return // delivered already
	case e.Seq > ch.next:
		ch.pending[e.Seq] = e
		ch.armFillLocked()
		return
	}
	ch.deliverLocked(e)
	ch.next++
	ch.flushLocked()
}

func (ch *channel) flushLocked() {
	for {
		p, ok := ch.pending[ch.next]
		if !ok {
			break
		}
		delete(ch.pending, ch.next)
		ch.deliverLocked(p)
		ch.next++
	}
	if len(ch.pending) == 0 && ch.fillTo < ch.next && ch.fill != nil {
		ch.fill.Stop()
		ch.fill = nil
	}
}

func (ch *channel) armFillLocked() {
	if ch.fill == nil {
		ch.fill = time.AfterFunc(ch.net.srv.cfg.fillWait, ch.gapFill)
	}
}

// catchUp reads what the log has beyond what was delivered: after the
// relay may have lost frames, with nothing yet pending to show it.
func (ch *channel) catchUp(ctx context.Context) {
	ch.mu.Lock()
	active := ch.next != 0
	ch.mu.Unlock()
	if !active {
		return
	}
	head, ok, err := ch.net.srv.logs.Stat(ctx, ch.ref)
	if err != nil || !ok {
		return
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.next == 0 || head.Generation == ch.retired {
		return
	}
	if head.Generation != ch.gen {
		ch.newGenerationLocked(head.Generation)
	}
	if head.HighSeq >= ch.next && head.HighSeq > ch.fillTo {
		ch.fillTo = head.HighSeq
		ch.armFillLocked()
	}
}

// gapFill reads what the sequencer is still waiting for from the log, and
// skips past what the log no longer has (an expired entry).
func (ch *channel) gapFill() {
	ch.mu.Lock()
	ch.fill = nil
	if ch.next == 0 {
		ch.mu.Unlock()
		return
	}
	// The gap before the lowest entry held comes first; a catch-up target
	// beyond it is the next round's.
	from, gen := ch.next, ch.gen
	upTo := ch.fillTo
	if len(ch.pending) > 0 {
		lowest := int64(-1)
		for seq := range ch.pending {
			if lowest < 0 || seq < lowest {
				lowest = seq
			}
		}
		upTo = lowest - 1
	}
	ch.mu.Unlock()
	if upTo < from {
		return
	}

	// Exactly the gap: from up to the lowest entry held, or the head.
	req := notebook.ReadReq{Ref: ch.ref, UpTo: upTo, Limit: 500}
	if from > 1 {
		req.After = notebook.Cursor{Generation: gen, Seq: from - 1}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	res, err := ch.net.srv.logs.Read(ctx, req)
	cancel()

	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.next == 0 || ch.gen != gen {
		return
	}
	if err != nil {
		ch.net.srv.log.Warn("irc: reading a channel's log to fill a gap", zap.String("err", err.Error()))
		ch.armFillLocked()
		return
	}
	for _, e := range res.Entries {
		if e.Seq >= ch.next && e.Seq <= upTo {
			ch.next = e.Seq // a seq the log no longer has is skipped
			ch.deliverLocked(e)
			ch.next++
		}
	}
	if res.Next.IsZero() && ch.next <= upTo {
		ch.next = upTo + 1 // the whole gap was read: the rest is gone from the log
	}
	ch.flushLocked()
	if len(ch.pending) > 0 || ch.fillTo >= ch.next {
		ch.armFillLocked()
	}
}

// topicLocked takes a topic change from the log: everyone here hears it,
// unless a newer one has been seen already (two set at once).
func (ch *channel) topicLocked(e notebook.Entry) {
	var t topicDoc
	if json.Unmarshal(e.Data, &t) != nil || !t.newer(ch.topic) {
		return
	}
	ch.topic = t
	for m := range ch.members {
		m.sendFrom(t.Setter, "TOPIC", ch.name, t.Text)
	}
}

// deliverLocked sends one logged message to every member here. The
// connection that sent it hears it only with echo-message.
func (ch *channel) deliverLocked(e notebook.Entry) {
	if e.Type == typeTopic {
		ch.topicLocked(e)
		return
	}
	var s said
	if json.Unmarshal(e.Data, &s) != nil {
		return
	}
	id := msgid(ch.chanID, ch.gen, e.Seq)
	for m := range ch.members {
		if s.Conn == m.rc.RID && !m.has(capEchoMessage) {
			continue
		}
		m.sendSaid(ch.name, e, s, id, "")
	}
}
