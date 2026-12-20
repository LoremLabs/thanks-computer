package surface

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Between nodes. A share is published on one node, the one holding the
// publisher's session, and a watcher's session may be on another. The
// watcher's node then keeps a mirror of the share: it tells the
// publisher's node which of its accounts are watching, and the
// publisher's node sends it each frame, addressed to it alone.
//
// A node is sent frames only while the publisher's node has it listed,
// and the publisher is told of every account so listed: nobody receives a
// share without the one sharing being told. The relay may lose a message;
// frames are numbered per node, so a watcher's node knows when one is
// missing and starts its watchers again from a keyframe, and the list of
// watchers is sent again every Refresh.

// The kinds of message hubs send each other.
const (
	MsgFrame    = 'f' // publisher's node → watcher's: one frame, numbered
	MsgEnd      = 'e' // publisher's node → watcher's: the share ended; Data is why
	MsgInterest = 'i' // watcher's node → publisher's: Data is {"nicks":[…]}, its watchers
	MsgKey      = 'k' // watcher's node → publisher's: a watcher needs a keyframe
	MsgBox      = 'b' // publisher's node → watcher's: Data is {"to":id,"box":…}, a watcher's box; numbered with the frames
	MsgInput    = 'u' // watcher's node → publisher's: Data is {"from":id,"data":…}, what a watcher typed (hand.go)
	MsgHand     = 'h' // watcher's node → publisher's: the same, of its word about the handover
	MsgNote     = 'n' // publisher's node → watcher's: Data is {"to":id,"data":…}, a note for one watcher
)

// Message is what one hub sends another about a share.
type Message struct {
	Kind   byte
	Tenant string
	Share  string // the share's id
	From   string // the sending node
	Seq    uint64 // MsgFrame: its number among those sent to this node, from 1
	Data   []byte
}

// Relay carries messages between the hubs of a fleet's nodes. Send is
// addressed to one node, must not block, and may lose the message: to a
// node that has gone, or when more is waiting to be sent than the relay
// will hold.
type Relay interface {
	Send(node string, m Message)
	Close() error
}

// RelayConfig is what a relay is opened with.
type RelayConfig struct {
	NodeID  string
	Logger  *zap.Logger
	Deliver func(m Message) // a message addressed to this node; must not block
	Missed  func()          // messages to this node may have been lost
}

// RelayConstructor opens a relay backend.
type RelayConstructor func(cfg RelayConfig) (Relay, error)

var (
	relayMu sync.RWMutex
	relays  = map[string]RelayConstructor{}
)

// RegisterRelay names a relay backend, for --surface-relay. The hosted
// build registers "nats".
func RegisterRelay(name string, c RelayConstructor) {
	relayMu.Lock()
	relays[name] = c
	relayMu.Unlock()
}

// OpenRelay connects the hub to the other nodes' through the backend
// registered as name.
func (h *Hub) OpenRelay(name string) error {
	relayMu.RLock()
	c, ok := relays[name]
	relayMu.RUnlock()
	if !ok {
		return fmt.Errorf("surface: no relay backend %q is registered in this build", name)
	}
	return h.UseRelay(c)
}

// UseRelay connects the hub through a relay that open makes.
func (h *Hub) UseRelay(open RelayConstructor) error {
	r, err := open(RelayConfig{NodeID: h.node, Logger: h.log, Deliver: h.deliver, Missed: h.missed})
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.relay = r
	h.mu.Unlock()
	return nil
}

// send gives m to node's hub, if this hub is connected to others.
func (h *Hub) send(node string, m Message) {
	h.mu.Lock()
	r := h.relay
	h.mu.Unlock()
	if r == nil {
		return
	}
	m.From = h.node
	h.met.relayOut.Add(1)
	h.met.relayOutB.Add(int64(len(m.Data)))
	r.Send(node, m)
}

// peer is another node with watchers of a share published here.
type peer struct {
	nicks []string
	until time.Time // when its word lapses, unless it says so again
	seq   uint64    // the last frame's number sent to it

	// Of a sealed share (sealed.go).
	who     []Who             // its watchers that said hello
	boxes   map[string]string // the boxes sent to it, by watcher: to send again if one is lost
	wantKey bool              // a watcher there is waiting for a full screen
	filling bool              // it is being sent one's parts
}

type interestDoc struct {
	Nicks []string `json:"nicks"`
	Who   []Who    `json:"who,omitempty"`
}

type boxDoc struct {
	To  string `json:"to"`
	Box string `json:"box"`
}

// mirrorOf finds or starts this node's mirror of the share g names, which
// is published on another node.
func (h *Hub) mirrorOf(ctx context.Context, g Grant) (*share, error) {
	key := dirKey(g.Room, g.Of)
	raw, found, err := h.store.Get(ctx, g.Tenant, Namespace, key)
	if err != nil {
		return nil, err
	}
	var d dirDoc
	if !found || json.Unmarshal(raw, &d) != nil || d.ID == "" || d.Gen != g.Gen || d.Node == h.node {
		// Not shared, or by this node's word shared here, where it isn't.
		return nil, ErrNotSharing
	}
	k := g.Tenant + "\x00" + d.ID
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.relay == nil || h.closed {
		return nil, ErrNotSharing
	}
	m := h.mirrors[k]
	if m == nil {
		m = &share{
			hub: h, tenant: g.Tenant, room: g.Room, account: g.Of, gen: g.Gen, id: d.ID, key: key,
			mirror: true, from: d.Node,
			subs: map[*Sub]struct{}{}, notify: make(chan struct{}, 1), done: make(chan struct{}),
		}
		h.mirrors[k] = m
	}
	return m, nil
}

// deliver takes a message from another node's hub.
func (h *Hub) deliver(m Message) {
	h.met.relayIn.Add(1)
	h.met.relayInB.Add(int64(len(m.Data)))
	k := m.Tenant + "\x00" + m.Share
	h.mu.Lock()
	local, mirror := h.byID[k], h.mirrors[k]
	h.mu.Unlock()
	switch m.Kind {
	case MsgFrame, MsgBox:
		if mirror == nil || mirror.from != m.From {
			// Nobody here is watching that: say so, and the frames stop.
			h.sendInterest(m.From, m.Tenant, m.Share, nil, nil)
			return
		}
		mirror.relayed(m)
	case MsgEnd:
		if mirror != nil && mirror.from == m.From {
			reason := ReasonEnded
			switch string(m.Data) {
			case ReasonFull:
				reason = ReasonFull
			case ReasonLost: // to be asked for again
				reason = ReasonLost
			}
			mirror.end(reason)
		}
	case MsgInterest:
		if local == nil {
			if len(m.Data) > 0 {
				h.send(m.From, Message{Kind: MsgEnd, Tenant: m.Tenant, Share: m.Share})
			}
			return
		}
		var d interestDoc // no data: nobody watches from there now
		if len(m.Data) > 0 && json.Unmarshal(m.Data, &d) != nil {
			return
		}
		local.interest(m.From, d.Nicks, d.Who)
	case MsgKey:
		if local != nil {
			local.mu.Lock()
			p, listed := local.peers[m.From]
			switch {
			case !listed:
			case !local.v2:
				local.askKeyLocked()
			case len(p.boxes) > 0:
				// A sealed share's full screen goes to the nodes that ask,
				// and only once someone there could open it.
				p.wantKey = true
				local.askKeyLocked()
			}
			local.mu.Unlock()
			local.signal()
		}
	case MsgInput, MsgHand:
		if local != nil {
			local.relayedInput(m)
		}
	case MsgNote:
		if mirror != nil && mirror.from == m.From {
			mirror.relayedNote(m)
		}
	}
}

func (h *Hub) sendInterest(node, tenant, id string, nicks []string, who []Who) {
	var data []byte
	if len(nicks) > 0 {
		data, _ = json.Marshal(interestDoc{Nicks: nicks, Who: who})
	}
	h.send(node, Message{Kind: MsgInterest, Tenant: tenant, Share: id, Data: data})
}

// missed is the relay saying messages to this node may have been lost:
// every mirror starts its watchers again from a keyframe.
func (h *Hub) missed() {
	h.mu.Lock()
	mirrors := make([]*share, 0, len(h.mirrors))
	for _, m := range h.mirrors {
		mirrors = append(mirrors, m)
	}
	h.mu.Unlock()
	for _, m := range mirrors {
		m.mu.Lock()
		m.resyncLocked()
		m.mu.Unlock()
	}
}

// nicksLocked is the accounts watching s from this node, sorted, each
// once.
func (s *share) nicksLocked() []string {
	seen := map[string]bool{}
	nicks := make([]string, 0, len(s.subs))
	for sub := range s.subs {
		if !seen[sub.account] {
			seen[sub.account] = true
			nicks = append(nicks, sub.account)
		}
	}
	sort.Strings(nicks)
	return nicks
}

// boxToPeerLocked sends the box for the watcher called id to the node it
// watches from, and keeps it, to send again if that node says it is
// still without.
func (s *share) boxToPeerLocked(id, box string) {
	for node, p := range s.peers {
		for _, w := range p.who {
			if w.ID != id {
				continue
			}
			if _, sent := p.boxes[id]; sent {
				return // a watcher has one box
			}
			if p.boxes == nil {
				p.boxes = map[string]string{}
			}
			p.boxes[id] = box
			s.sendBoxLocked(node, p, id)
			return
		}
	}
}

func (s *share) sendBoxLocked(node string, p *peer, id string) {
	data, _ := json.Marshal(boxDoc{To: id, Box: p.boxes[id]})
	p.seq++
	s.hub.send(node, Message{Kind: MsgBox, Tenant: s.tenant, Share: s.id, Seq: p.seq, Data: data})
}

// interest is another node saying which accounts watch this share from
// it: none, and it is no longer sent frames. who is those of its watchers
// that said hello, each with whether it has its box.
func (s *share) interest(node string, nicks []string, who []Who) {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	if len(nicks) == 0 {
		if _, ok := s.peers[node]; ok {
			delete(s.peers, node)
			s.watchers = true
		}
		s.mu.Unlock()
		s.signal()
		return
	}
	total := len(s.subs) + len(nicks)
	for n, p := range s.peers {
		if n != node {
			total += len(p.nicks)
		}
	}
	if total > s.hub.lim.Watchers {
		delete(s.peers, node)
		s.watchers = true
		s.mu.Unlock()
		s.signal()
		s.hub.send(node, Message{Kind: MsgEnd, Tenant: s.tenant, Share: s.id, Data: []byte(ReasonFull)})
		return
	}
	p := s.peers[node]
	if p == nil {
		p = &peer{}
		if s.peers == nil {
			s.peers = map[string]*peer{}
		}
		s.peers[node] = p
		if !s.v2 {
			// Its watchers have seen nothing yet, and its own request for
			// a keyframe may have come before it was listed, and been
			// ignored. (A sealed share's asks again until it is sent one.)
			s.askKeyLocked()
		}
	}
	sort.Strings(nicks)
	if len(who) > s.hub.lim.Watchers {
		who = who[:s.hub.lim.Watchers]
	}
	sortWho(who)
	// What the publisher is told leaves out whether each has its box,
	// which is this hub's business.
	told := make([]Who, len(who))
	here := map[string]bool{}
	for i, w := range who {
		here[w.ID] = true
		if !w.Have {
			if _, sent := p.boxes[w.ID]; sent {
				s.sendBoxLocked(node, p, w.ID) // the one sent before never arrived
			}
		}
		w.Have = false
		told[i] = w
	}
	for id := range p.boxes {
		if !here[id] {
			delete(p.boxes, id)
		}
	}
	if fmt.Sprint(p.nicks) != fmt.Sprint(nicks) || !sameWho(p.who, told) {
		s.watchers = true
	}
	p.nicks, p.who, p.until = nicks, told, s.hub.now().Add(s.hub.lim.Lease)
	s.mu.Unlock()
	s.signal()
}

// relayed is a frame for a mirror from the publisher's node, or a
// watcher's box, which is numbered with the frames.
func (s *share) relayed(m Message) {
	if len(m.Data) > s.hub.lim.MaxFrame {
		return
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	if m.Seq != s.inSeq+1 {
		// One or more before it never came (or this is the first this
		// node has seen of a stream already going): what follows only
		// makes sense after a keyframe.
		s.resyncLocked()
	}
	s.inSeq = m.Seq
	sealed, ok := sealedFrame(m.Data)
	switch {
	case m.Kind == MsgBox:
		var d boxDoc
		if json.Unmarshal(m.Data, &d) == nil && d.To != "" && d.Box != "" && len(d.Box) <= maxKeyText {
			s.v2 = true
			s.boxLocked(d.To, d.Box)
		}
	case sealed && ok:
		s.v2 = true
		s.fanoutSealedLocked(m.Data)
	case !sealed:
		s.fanoutLocked(m.Data)
	}
	s.mu.Unlock()
}

// resyncLocked drops what is queued for every watcher here, tells each to
// start again, and asks for a keyframe. It is not the watchers' doing, so
// a sealed share's wait no longer for it.
func (s *share) resyncLocked() {
	old := false
	for sub := range s.subs {
		sub.q.reset(frame{text: true, data: []byte(`{"type":"resync"}`)})
		if sub.box != nil {
			// Its box is the one thing it keeps: it goes again, in case
			// it was among what was dropped.
			sub.q.push(frame{text: true, data: sub.box}, s.hub.lim.QueueFrames, s.hub.lim.QueueBytes)
		}
		sub.live, sub.filling = false, false
		old = old || !sub.hello
		sub.signal()
	}
	if len(s.subs) == 0 {
		return
	}
	if old && !s.v2 {
		s.askKeyLocked()
	}
	s.wantLocked(s.hub.now())
	if s.mirror {
		// The publisher's node hears again who is here, and which of
		// them are without a box that may have been what was lost.
		s.watchersChangedLocked()
	}
}

// renewMirror keeps a mirror's place on the publisher's node, and ends it
// if the directory no longer lists the share it mirrors: the publisher's
// node went away, or the account started another share.
func (s *share) renewMirror() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, found, err := s.hub.store.Get(ctx, s.tenant, Namespace, s.key)
	if err != nil {
		s.hub.log.Warn("surface: directory entry not read", zap.String("tenant", s.tenant), zap.Error(err))
		return
	}
	var d dirDoc
	if found {
		_ = json.Unmarshal(raw, &d)
	}
	switch {
	case d.ID == s.id:
		s.mu.Lock()
		s.pruneWaitsLocked(s.hub.now())
		nicks, who := s.nicksLocked(), s.whoLocked()
		s.mu.Unlock()
		s.hub.sendInterest(s.from, s.tenant, s.id, nicks, who)
	case d.ID == "":
		s.end(ReasonLost)
	default:
		s.end(ReasonEnded) // another share took its place
	}
}
