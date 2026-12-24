package irc

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"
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
	people   map[string]*person  // account → its connections here, and its peers (dm.go)
	convos   map[string]*convo   // the conversations held here, by id (dm.go)

	// With a relay (cluster.go). local is this node's registered
	// connections, as the other nodes see them; ver counts changes to it.
	// peers are the other instances' connections, derived from their
	// snapshots and frames; inChan and onNet are what they add up to.
	local map[string]*connDoc // by connection id
	// held are connections this node handed on while it went on serving
	// (rebalance.go): listed to the other nodes as its own for a while
	// yet, and counted here as present elsewhere (away, a view like a
	// peer's, of them alone).
	held map[string]*heldEntry
	away *peer
	// evening: sessions are being handed on now; overSince, when this
	// node was first seen to hold more than its share.
	evening   bool
	overSince time.Time
	ver       int64                     // never reset while the process lives
	active    bool                      // has local connections, so holds peers
	peers     map[string]*peer          // by instance
	inChan    map[string]map[string]int // folded channel → account → connections elsewhere
	onNet     map[string]int            // account → connections elsewhere
	snap      snapWriter                // this node's snapshot for the tenant
	synced    time.Time                 // the last full resync
}

func (s *server) network(tenant string) *network {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.nets[tenant]
	if n == nil {
		n = &network{
			srv: s, tenant: tenant, channels: map[string]*channel{}, conns: map[string]int{},
			people: map[string]*person{}, convos: map[string]*convo{},
			local: map[string]*connDoc{}, peers: map[string]*peer{},
			held: map[string]*heldEntry{}, away: &peer{conns: map[string]*connDoc{}},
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
// the network active: with a relay, it reads the other nodes' state. The
// account's first one here reads its conversations (dm.go).
func (n *network) connect(ctx context.Context, c *client) {
	n.mu.Lock()
	n.conns[c.account]++
	d := &connDoc{ID: c.id, Account: c.account}
	n.local[d.ID] = d
	activating := !n.active
	n.active = true
	n.changedLocked(d, false, "", false)
	p := n.people[c.account]
	arriving := p == nil
	if arriving {
		p = &person{clients: map[*client]struct{}{}, peers: map[string]bool{}}
		n.people[c.account] = p
	}
	p.clients[c] = struct{}{}
	n.mu.Unlock()
	if activating && n.srv.cl != nil {
		n.activate(ctx)
	}
	if arriving {
		n.loadPeers(ctx, c.account)
	}
}

// disconnect uncounts a connection that is ending, and reports whether
// its account is still on the network, here or on another node. The
// account's last one here lets go of the conversations nobody else here
// is in.
func (n *network) disconnect(c *client, why string) bool {
	n.mu.Lock()
	if d := n.local[c.id]; d != nil {
		delete(n.local, d.ID)
		n.changedLocked(d, true, why, false)
	}
	if n.conns[c.account]--; n.conns[c.account] <= 0 {
		delete(n.conns, c.account)
	}
	if len(n.local) == 0 && len(n.held) == 0 {
		n.deactivateLocked()
	}
	stop := n.goneLocked(c)
	stillOn := n.conns[c.account]+n.onNet[c.account] > 0
	n.mu.Unlock()
	for _, cv := range stop {
		cv.mu.Lock()
		cv.stopLocked()
		cv.mu.Unlock()
	}
	return stillOn
}

// joined and parted record a local connection's channels.
func (n *network) joined(c *client, folded string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	// A connection taken back from this node's own held entries
	// (rebalance.go) is in its channels already, as the other nodes know.
	if d := n.local[c.id]; d != nil && !slices.Contains(d.Channels, folded) {
		d.Channels = append(d.Channels, folded)
		n.changedLocked(d, false, "", false)
	}
}

// A kick (or a leave, or a room's end) is said by the room's log, so the
// other nodes take the change without a PART of their own.
func (n *network) parted(c *client, folded, why string, kick bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	d := n.local[c.id]
	if d == nil {
		return
	}
	for i, f := range d.Channels {
		if f == folded {
			d.Channels = append(d.Channels[:i:i], d.Channels[i+1:]...)
			n.changedLocked(d, false, why, kick)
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
	refs                 int // under net.mu: members plus joins in flight

	// A room (rooms.go): fixed when the channel is set up here.
	room bool

	mu       sync.Mutex
	private  bool              // a room's mode: kept by its log once it starts here
	owner    string            // a room's owner
	group    bool              // a group's (rooms.go): its kind never changes
	members  map[*client]int64 // → the first seq the member may read (0: all)
	accounts map[string]int    // account → its connections in the channel, here
	shown    map[string]bool   // the accounts the members here know are present
	topic    topicDoc          // read when the channel is set up here, then kept by its log

	// The sequencer, over the channel's log (ref). It runs while the
	// channel has a local member.
	seqr
}

// join adds c to the channel name, creating it here if need be. The
// others hear the JOIN if c's account wasn't already present; the joiner
// hears its own JOIN and the names (with its read marker, mark, if it
// asked for them) before anything said in the channel.
//
// A room's (rj) record is read again once delivery here has a starting
// point: a kick recorded before that read means no JOIN (errRoomGone), and
// one recorded after it is in the log past that point, so it reaches c.
// Its mode, owner and topic are the record's when delivery starts here.
func (n *network) join(ctx context.Context, c *client, name, mark string, rj *roomJoin) (*channel, error) {
	return n.joinAt(ctx, c, name, mark, rj, nil)
}

// joinAt is join, or, with at, putting back a connection another node
// handed on (resume.go): it was in the channel all along, so nobody
// hears a JOIN, and it hears what the channel's log gained since at, then
// only what else changed.
func (n *network) joinAt(ctx context.Context, c *client, name, mark string, rj *roomJoin, at *resumeLog) (*channel, error) {
	f := fold(name)
	n.mu.Lock()
	ch := n.channels[f]
	if ch == nil {
		id := chanID(f)
		ch = &channel{
			net: n, name: name, folded: f, chanID: id,
			members: map[*client]int64{}, accounts: map[string]int{}, shown: map[string]bool{},
		}
		ch.seqr = newSeqr(n.srv, &ch.mu, chanRef(n.tenant, id), "a channel's", ch.deliverLocked)
		if rj != nil {
			ch.room = true
			ch.seqr.gone = ch.endLocked
		}
		n.channels[f] = ch
	}
	ch.refs++
	n.mu.Unlock()

	ch.mu.Lock()
	defer ch.mu.Unlock()
	fail := func(err error) (*channel, error) {
		if len(ch.members) == 0 {
			ch.stopLocked()
		}
		n.release(ch)
		return nil, err
	}
	if ch.room != (rj != nil) {
		return fail(errRoomGone) // not something a JOIN can ask
	}
	started := false
	start := func() error {
		if err := ch.startLocked(ctx); err != nil {
			return err
		}
		started = true
		// Whoever is here through other nodes: the joiner's NAMES says so.
		ch.shown = n.elsewhere(f)
		if ch.room {
			return nil // its topic is its record's, read below
		}
		// The topic after the head (see topic.go): a change since is
		// either in KV already or delivered from the log.
		t, err := n.srv.topics.get(ctx, n.tenant, ch.chanID)
		if err != nil {
			n.srv.log.Warn("irc: reading a channel's topic", zap.String("err", err.Error()))
		}
		ch.topic = t
		return nil
	}
	if ch.next == 0 {
		if err := start(); err != nil {
			n.release(ch)
			return nil, err
		}
	}
	var since int64
	var members []string // a group's, for ROOM MEMBERS
	if ch.room {
		doc, found, err := n.room(ctx, f, c.account)
		if err != nil {
			return fail(err)
		}
		if !found || !doc.live() || doc.Gen != rj.gen {
			return fail(errRoomGone)
		}
		if ch.gen != doc.Gen && !started {
			// What is here is an earlier room of this name's, deleted
			// while this node missed it: it ends, and this one starts.
			ch.endLocked()
			if err := start(); err != nil {
				return fail(err)
			}
		}
		if ch.gen != doc.Gen || !doc.member(c.account) {
			return fail(errRoomGone)
		}
		if started {
			ch.private, ch.owner, ch.topic, ch.group = doc.private(), doc.Owner, doc.topic(), doc.group()
		}
		since = doc.Members[c.account].Since
		if doc.group() {
			if members, err = n.memberList(ctx, doc); err != nil {
				return fail(err)
			}
		}
	}
	if at != nil {
		if err := ch.catchUpLocked(ctx, c, since, at); err != nil {
			return fail(err)
		}
	}
	ch.members[c] = since
	ch.accounts[c.account]++
	n.joined(c, f)
	ch.reconcileLocked(c.account)
	if at != nil {
		ch.sayChangedLocked(c, at)
		return ch, nil
	}
	c.sendFrom(c.account, "JOIN", ch.name)
	if ch.topic.Text != "" {
		c.sendTopic(ch.name, ch.topic)
	}
	c.names(ch.name, ch.nicksLocked(), mark)
	if members != nil {
		// Who is in a group, online or not, for a client to name it by.
		c.send(nil, c.host, "ROOM", "MEMBERS", ch.name, strings.Join(members, " "))
	}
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
// and the others do if its account is no longer present. A connection
// already taken out (a kick, delivered from another goroutine) has
// nothing left to do.
func (n *network) part(c *client, ch *channel, reason string) {
	ch.mu.Lock()
	if _, ok := ch.members[c]; !ok {
		ch.mu.Unlock()
		return
	}
	c.sendFrom(c.account, "PART", ch.name, reason)
	ch.removeLocked(c)
	n.parted(c, ch.folded, reason, false)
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
	if !ch.removeLocked(c) {
		ch.mu.Unlock()
		return nil // taken out already, and released then
	}
	left := ch.reconcileLocked(c.account)
	ch.mu.Unlock()
	n.release(ch)
	return left
}

// removeLocked takes c out of the members, reporting whether it was one.
// The caller then releases the reference c's join took.
func (ch *channel) removeLocked(c *client) bool {
	if _, ok := ch.members[c]; !ok {
		return false
	}
	delete(ch.members, c)
	if ch.accounts[c.account]--; ch.accounts[c.account] <= 0 {
		delete(ch.accounts, c.account)
	}
	if len(ch.members) == 0 {
		ch.stopLocked()
		ch.shown, ch.topic = map[string]bool{}, topicDoc{}
	}
	return true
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

// fanOutFuel is what a line said in the channel costs beyond its run:
// about a fuel per 20 people it reaches. Counted, not listed: a big
// channel's names aren't gathered and sorted for every line.
func (ch *channel) fanOutFuel() int64 {
	ch.mu.Lock()
	n := len(ch.shown)
	ch.mu.Unlock()
	return 1 + int64(n)/20
}

func (ch *channel) nicksLocked() []string {
	out := make([]string, 0, len(ch.shown))
	for a := range ch.shown {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// generation is the channel's log's generation, as delivery here follows
// it.
// roomFacts are a room's mode and owner, as delivery here has them; for
// any other channel, false and "".
func (ch *channel) roomFacts() (private bool, owner string) {
	if !ch.room {
		return false, ""
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.private, ch.owner
}

// isGroup reports whether the channel is a group's (rooms.go).
func (ch *channel) isGroup() bool {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.room && ch.group
}

func (ch *channel) generation() int64 {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.gen
}

// since reports whether c is a member here, and the first seq it may
// read.
func (ch *channel) since(c *client) (int64, bool) {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	s, ok := ch.members[c]
	return s, ok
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

// deliverLocked takes one entry from the log, in seq order: a message,
// sent to every member here who may read it (the connection that sent it
// hears it only with echo-message), or a topic change, or the like. Any
// other kind is for something this node doesn't know of, or nothing to
// deliver (what is left of a deleted message), and is passed over.
func (ch *channel) deliverLocked(e notebook.Entry) {
	switch e.Type {
	case typePrivmsg, typeNotice:
	case typeTopic:
		ch.topicLocked(e)
		return
	case typeKick:
		if ch.room {
			ch.kickLocked(e)
		}
		return
	case typeMode:
		if ch.room {
			ch.modeLocked(e)
		}
		return
	case typeAdd:
		if ch.room {
			ch.addLocked(e)
		}
		return
	case typeEnd:
		if ch.room {
			ch.endLocked()
		}
		return
	case typeRedact:
		ch.redactLocked(e)
		return
	case typeUnfurl:
		ch.unfurlLocked(e)
		return
	case typeReact:
		ch.reactLocked(e)
		return
	default:
		return
	}
	var s said
	if json.Unmarshal(e.Data, &s) != nil {
		return
	}
	id := msgid(ch.chanID, ch.gen, e.Seq)
	for m, since := range ch.members {
		if e.Seq < since || !m.hears(s) {
			continue
		}
		m.sendSaid(ch.name, e, s, id, "")
	}
}
