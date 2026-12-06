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
// may hold several connections; it is present in a channel while any of
// them has joined it, and on the network while any is connected. What
// other people see — JOIN, PART, QUIT — follows the account, so a second
// connection, or one dropping while another stays, shows them nothing.
// On one node (M0) the derived view is just this node's connections.

// network is one tenant's IRC network on this node.
type network struct {
	srv    *server
	tenant string

	mu       sync.Mutex
	channels map[string]*channel // by folded name
	conns    map[string]int      // account → its registered connections here
}

func (s *server) network(tenant string) *network {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.nets[tenant]
	if n == nil {
		n = &network{srv: s, tenant: tenant, channels: map[string]*channel{}, conns: map[string]int{}}
		s.nets[tenant] = n
	}
	return n
}

func (n *network) connect(c *client) {
	n.mu.Lock()
	n.conns[c.account]++
	n.mu.Unlock()
}

// disconnect reports whether the account is still connected here.
func (n *network) disconnect(c *client) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.conns[c.account]--
	if n.conns[c.account] > 0 {
		return true
	}
	delete(n.conns, c.account)
	return false
}

// channel is one channel's state on this node: its local members, and
// the sequencer that delivers what is said in it in seq order.
//
// Lock order: a channel's mu may be held while taking its network's mu
// (release), never the other way round.
type channel struct {
	net                  *network
	name, folded, chanID string
	ref                  notebook.Ref
	refs                 int // under net.mu: members plus joins in flight

	mu       sync.Mutex
	members  map[*client]struct{}
	accounts map[string]int // account → its connections in the channel, here

	// The sequencer. next is the seq to deliver next, 0 while the channel
	// has no local member (nothing to deliver to, and the head to start
	// from is read again on the next join).
	gen, retired int64
	next         int64
	pending      map[int64]notebook.Entry
	fill         *time.Timer
}

// join adds c to the channel name, creating it here if need be. The
// joiner hears its own JOIN and the names before anything said in the
// channel; the others hear the JOIN only if c's account wasn't already
// there.
func (n *network) join(ctx context.Context, c *client, name string) (*channel, error) {
	f := fold(name)
	n.mu.Lock()
	ch := n.channels[f]
	if ch == nil {
		id := chanID(f)
		ch = &channel{
			net: n, name: name, folded: f, chanID: id, ref: chanRef(n.tenant, id),
			members: map[*client]struct{}{}, accounts: map[string]int{}, pending: map[int64]notebook.Entry{},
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
	}
	first := ch.accounts[c.account] == 0
	ch.members[c] = struct{}{}
	ch.accounts[c.account]++
	c.sendFrom(c, "JOIN", ch.name)
	c.names(ch.name, ch.nicksLocked())
	if first {
		for m := range ch.members {
			if m != c {
				m.sendFrom(c, "JOIN", ch.name)
			}
		}
	}
	return ch, nil
}

// part takes c out of the channel at its own request: it hears its PART,
// and the others do if that was its account's last connection there.
func (n *network) part(c *client, ch *channel, reason string) {
	ch.mu.Lock()
	c.sendFrom(c, "PART", ch.name, reason)
	gone, others := ch.removeLocked(c)
	if gone {
		for _, m := range others {
			m.sendFrom(c, "PART", ch.name, reason)
		}
	}
	ch.mu.Unlock()
	n.release(ch)
}

// leave takes c out as it disconnects, and returns who should hear that
// its account left: everyone still in the channel, if it was the
// account's last connection there; nobody otherwise.
func (n *network) leave(c *client, ch *channel) []*client {
	ch.mu.Lock()
	gone, others := ch.removeLocked(c)
	ch.mu.Unlock()
	n.release(ch)
	if !gone {
		return nil
	}
	return others
}

func (ch *channel) removeLocked(c *client) (gone bool, others []*client) {
	if _, ok := ch.members[c]; !ok {
		return false, nil
	}
	delete(ch.members, c)
	if ch.accounts[c.account]--; ch.accounts[c.account] <= 0 {
		delete(ch.accounts, c.account)
		gone = true
		for m := range ch.members {
			others = append(others, m)
		}
	}
	if len(ch.members) == 0 {
		ch.next, ch.pending = 0, map[int64]notebook.Entry{}
		if ch.fill != nil {
			ch.fill.Stop()
			ch.fill = nil
		}
	}
	return gone, others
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
	out := make([]string, 0, len(ch.accounts))
	for a := range ch.accounts {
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
// node just appended, or (with several nodes) one relayed. Entries are
// delivered in seq order, each once; an early one waits for the gap
// before it to arrive, or to be read from the log (gapFill).
func (ch *channel) offer(gen int64, e notebook.Entry) {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.next == 0 || gen == ch.retired {
		return
	}
	if gen != ch.gen {
		if ch.gen != 0 {
			// The log was recreated (only an operator can delete it): its
			// seqs start again at 1, and the old generation's are stale.
			ch.retired = ch.gen
			ch.pending = map[int64]notebook.Entry{}
		}
		ch.gen, ch.next = gen, 1
	}
	ch.acceptLocked(e)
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
	if len(ch.pending) == 0 && ch.fill != nil {
		ch.fill.Stop()
		ch.fill = nil
	}
}

func (ch *channel) armFillLocked() {
	if ch.fill == nil {
		ch.fill = time.AfterFunc(ch.net.srv.cfg.fillWait, ch.gapFill)
	}
}

// gapFill reads what the sequencer is still waiting for from the log, and
// skips past what the log no longer has (an expired entry).
func (ch *channel) gapFill() {
	ch.mu.Lock()
	ch.fill = nil
	if ch.next == 0 || len(ch.pending) == 0 {
		ch.mu.Unlock()
		return
	}
	from, gen := ch.next, ch.gen
	lowest := int64(-1)
	for seq := range ch.pending {
		if lowest < 0 || seq < lowest {
			lowest = seq
		}
	}
	ch.mu.Unlock()

	// Exactly the gap: from up to the lowest entry held.
	req := notebook.ReadReq{Ref: ch.ref, UpTo: lowest - 1, Limit: 500}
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
		if e.Seq >= ch.next && e.Seq < lowest {
			ch.next = e.Seq // a seq the log no longer has is skipped
			ch.deliverLocked(e)
			ch.next++
		}
	}
	if res.Next.IsZero() && ch.next < lowest {
		ch.next = lowest // the whole gap was read: the rest is gone from the log
	}
	ch.flushLocked()
	if len(ch.pending) > 0 {
		ch.armFillLocked()
	}
}

// deliverLocked sends one logged message to every member here. The
// connection that sent it hears it only with echo-message.
func (ch *channel) deliverLocked(e notebook.Entry) {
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
