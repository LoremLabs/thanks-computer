package surface

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"sync"
	"time"

	"go.uber.org/zap"
)

// share is one account's screen, published to one room: from this node,
// or, a mirror, from another node and watched from this one (remote.go).
type share struct {
	hub     *Hub
	tenant  string
	room    string
	account string
	gen     int64
	id      string
	key     string          // its directory key
	doc     json.RawMessage // its directory entry as last written; renew's guard

	mirror bool // published on the node from, not here
	from   string
	began  time.Time // when its grant was made: it lasts Limits.MaxAge

	mu        sync.Mutex
	subs      map[*Sub]struct{}
	ended     bool
	reason    string
	announced bool      // the room was told it began (announce)
	told      bool      // the publisher has been sent a list of watchers
	watchers  bool      // the list changed since
	wantKey   bool      // a watcher needs a keyframe
	keyAt     time.Time // when a keyframe was last asked for
	keyLater  bool      // one is due when KeyEvery has passed
	tokens    float64   // bytes the publisher may send now
	tokensAt  time.Time
	peers     map[string]*peer // the other nodes with watchers of their own
	inSeq     uint64           // a mirror: the number of the last frame it was sent
	v2        bool             // a sealed share (sealed.go): the publisher said hello
	plain     bool             // an unsealed one: it has sent a frame that says so
	waits     map[string]*wait // sealed: how long each account that fell behind waits
	retry     bool             // sealed: the timer that looks again is set
	asked     bool             // sealed: a full screen was asked for, and none has started since
	askedAt   time.Time

	// Typing (hand.go).
	inputFrom string    // the watcher whose input the publisher will hear
	handsAll  bool      // and every watcher's hands, not only that one's
	inq       [][]byte  // what it typed, waiting for the publisher
	handq     [][]byte  // its words about the handover, which go first
	notes     allowance // the notes the publisher may send

	// Drops (drop.go).
	drops   map[string]openDrop // not yet said to be done: by id
	answers [][]byte            // answers to the publisher's slots, waiting for it

	notify chan struct{} // something for the publisher to read
	done   chan struct{} // closed when the share ends
}

// frame is one message for a session: a publisher's frame, as it came, or
// a status from the hub, as text.
type frame struct {
	text bool
	data []byte
}

func (s *share) signal() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// join adds a watcher.
func (s *share) join(account string) (*Sub, error) {
	sub := &Sub{s: s, account: account, id: newID(), joined: s.hub.now(), notify: make(chan struct{}, 1), done: make(chan struct{})}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return nil, ErrNotSharing
	}
	if len(s.subs) >= s.hub.lim.Watchers {
		s.mu.Unlock()
		return nil, ErrFull
	}
	// An account watches from only so many connections: one more, and
	// the oldest gives way. So one account can't take every place a share
	// has, and a connection it has lost and not noticed doesn't count
	// against it.
	var same []*Sub
	for o := range s.subs {
		if o.account == account {
			same = append(same, o)
		}
	}
	sort.Slice(same, func(i, j int) bool { return same[i].joined.Before(same[j].joined) })
	if over := len(same) + 1 - s.hub.lim.PerAccount; over > 0 {
		same = same[:over]
	} else {
		same = nil
	}
	defer func() {
		for _, o := range same {
			o.finish(ReasonReplaced)
		}
	}()
	s.subs[sub] = struct{}{}
	s.watchersChangedLocked()
	if !s.v2 {
		// An unsealed share's watcher can use a keyframe at once. A sealed
		// one's can't open it until it has its key, and is asked for then.
		s.askKeyLocked()
	}
	s.mu.Unlock()
	s.signal()
	// A watcher of a sealed share that never says hello is an older
	// client, which would otherwise wait for a screen it is never sent.
	time.AfterFunc(s.hub.lim.HelloFor, func() {
		s.mu.Lock()
		if _, here := s.subs[sub]; here && s.v2 && !sub.hello {
			s.tooOldLocked(sub)
		}
		s.mu.Unlock()
	})
	return sub, nil
}

// askKeyLocked asks the publisher for a keyframe: now, or once KeyEvery
// has passed since the last one, so that watchers can't make a publisher
// send full screens as fast as they ask.
func (s *share) askKeyLocked() {
	if s.ended || s.wantKey || s.keyLater {
		return
	}
	now := s.hub.now()
	wait := s.hub.lim.KeyEvery - now.Sub(s.keyAt)
	if wait <= 0 {
		s.keyDueLocked(now)
		return
	}
	s.keyLater = true
	time.AfterFunc(wait, func() {
		s.mu.Lock()
		s.keyLater = false
		if !s.ended {
			s.keyDueLocked(s.hub.now())
		}
		s.mu.Unlock()
		s.signal()
	})
}

// keyDueLocked asks for the keyframe: of the publisher here, or, for a
// mirror, of the publisher's node, which keeps its own count of how often.
func (s *share) keyDueLocked(now time.Time) {
	s.keyAt = now
	s.asked, s.askedAt = true, now
	if s.mirror {
		s.hub.send(s.from, Message{Kind: MsgKey, Tenant: s.tenant, Share: s.id})
		return
	}
	s.wantKey = true
}

// watchersChangedLocked passes on that the watchers here changed: to the
// publisher, or, for a mirror, to the publisher's node.
func (s *share) watchersChangedLocked() {
	if s.mirror {
		s.hub.sendInterest(s.from, s.tenant, s.id, s.nicksLocked(), s.whoLocked())
		return
	}
	s.watchers = true
}

// fanoutLocked queues a frame for every watcher on this node, and, for a
// share published here, sends it to each other node with watchers. It
// reports whether a watcher here was behind and lost what was queued.
func (s *share) fanoutLocked(p []byte) (behind bool) {
	lim := s.hub.lim
	for sub := range s.subs {
		if !sub.q.push(frame{data: p}, lim.QueueFrames, lim.QueueBytes) {
			sub.q.reset(frame{text: true, data: []byte(`{"type":"resync"}`)})
			behind = true
		}
		sub.signal()
	}
	for node, peer := range s.peers {
		peer.seq++
		s.hub.send(node, Message{Kind: MsgFrame, Tenant: s.tenant, Share: s.id, Seq: peer.seq, Data: p})
	}
	return behind
}

// publish gives a publisher's frame to every watcher. It never waits for
// one: a watcher that is behind loses what was queued for it and is told
// to start again from a keyframe.
func (s *share) publish(p []byte) error {
	lim := s.hub.lim
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return io.ErrClosedPipe
	}
	why := ""
	now := s.hub.now()
	s.tokens = min(float64(lim.Burst), s.tokens+now.Sub(s.tokensAt).Seconds()*float64(lim.Rate))
	s.tokensAt = now
	sealed, ok := sealedFrame(p)
	switch {
	case len(p) > lim.MaxFrame:
		why = ReasonTooLarge
	case float64(len(p)) > s.tokens:
		why = ReasonTooFast
	case sealed && (!ok || s.plain), !sealed && s.v2:
		why = ReasonBadFrame // a share is sealed or it isn't, from its first frame to its last
	case !s.hub.spend(s.tenant, s.account, len(p)):
		why = ReasonAllowance
	}
	if why != "" {
		s.mu.Unlock()
		s.end(why)
		return fmt.Errorf("surface: %s", why)
	}
	s.tokens -= float64(len(p))
	s.hub.met.bytesIn.Add(int64(len(p)))
	if sealed {
		s.v2 = true
		s.fanoutSealedLocked(p)
		s.mu.Unlock()
		s.signal()
		return nil
	}
	s.plain = true
	behind := s.fanoutLocked(p)
	if behind {
		s.askKeyLocked()
	}
	s.mu.Unlock()
	if behind {
		s.signal()
	}
	return nil
}

// leave removes a watcher.
func (s *share) leave(sub *Sub) {
	s.mu.Lock()
	if _, ok := s.subs[sub]; ok {
		delete(s.subs, sub)
		if !s.ended {
			s.watchersChangedLocked()
		}
	}
	empty := s.mirror && len(s.subs) == 0
	s.mu.Unlock()
	s.signal()
	if empty {
		s.end(ReasonEnded) // a mirror nobody here watches is not kept
	}
}

// end ends the share: its watchers' parts in it end, and its directory
// entry is marked ended unless another share has taken its place.
func (s *share) end(reason string) {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	// A share that is to be asked for again ends, to its publisher, as
	// one the server ended, and to its watchers as one that was lost:
	// each asks again for that.
	again := reason == ReasonRenew
	if again {
		reason = ReasonEnded
	}
	s.ended, s.reason = true, reason
	subs := make([]*Sub, 0, len(s.subs))
	for sub := range s.subs {
		subs = append(subs, sub)
	}
	s.subs = map[*Sub]struct{}{}
	peers := s.peers
	s.peers = nil
	doc := s.doc
	drops := s.takeDropsLocked(time.Time{})
	close(s.done)
	s.mu.Unlock()
	if len(drops) > 0 {
		go s.hub.deleteDrops(nil, drops)
	}

	told := ReasonEnded
	if s.mirror {
		told = reason // the mirror's own word: ended, or its node was lost
	}
	if again {
		told = ReasonLost // which a watcher answers by asking to watch again
	}
	for _, sub := range subs {
		sub.finish(told)
	}
	s.hub.forget(s)
	if s.mirror {
		return // nothing of its own in the directory
	}
	for node := range peers {
		m := Message{Kind: MsgEnd, Tenant: s.tenant, Share: s.id}
		if again {
			m.Data = []byte(ReasonLost)
		}
		s.hub.send(node, m)
	}
	if reason == ReasonReplaced {
		return // the entry is the new share's, and the room's news is that one
	}
	s.announce(false)
	// Off the caller's goroutine: this runs as a session closes, which must
	// not wait on the store.
	go s.clear(doc)
}

// announce tells whoever grants shares (the chat, which tells the room)
// that this one began, or that it stopped: only if it was said to have
// begun.
func (s *share) announce(on bool) {
	s.mu.Lock()
	was := s.announced
	s.announced = on
	s.mu.Unlock()
	if g := s.hub.Grants(); g != nil && was != on {
		g.Shared(Grant{Tenant: s.tenant, Room: s.room, Gen: s.gen, Account: s.account, Verb: VerbShare}, on)
	}
}

// clear marks the share's directory entry ended, if it is still doc, the
// entry this share wrote; it is gone a moment later.
func (s *share) clear(doc json.RawMessage) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	gone, _ := json.Marshal(dirDoc{})
	if _, _, err := s.hub.store.CAS(ctx, s.tenant, Namespace, s.key, false, doc, gone, time.Second); err != nil {
		s.hub.log.Debug("surface: directory entry not cleared", zap.String("tenant", s.tenant), zap.Error(err))
	}
}

// renew refreshes the share's directory entry. If the entry is no longer
// the one this share wrote, the account has started another share to the
// room, and this one ends.
func (s *share) renew() {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	// A node that has stopped saying who watches from it is sent no more.
	for node, p := range s.peers {
		if !s.hub.now().Before(p.until) {
			delete(s.peers, node)
			s.watchers = true
		}
	}
	s.pruneWaitsLocked(s.hub.now())
	old := s.doc
	s.mu.Unlock()
	s.signal()
	next, _ := json.Marshal(dirDoc{ID: s.id, Node: s.hub.node, Gen: s.gen, At: s.hub.now().Unix()})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	swapped, _, err := s.hub.store.CAS(ctx, s.tenant, Namespace, s.key, false, old, next, s.hub.lim.Lease)
	switch {
	case err != nil:
		s.hub.log.Warn("surface: directory entry not refreshed", zap.String("tenant", s.tenant), zap.Error(err))
	case !swapped:
		s.end(ReasonReplaced)
	default:
		s.mu.Lock()
		ended, replaced := s.ended, s.reason == ReasonReplaced
		s.doc = next
		s.mu.Unlock()
		if ended && !replaced {
			// It ended while this was being written, and cleared the entry
			// it knew of, which this has just replaced.
			s.clear(next)
		}
	}
}

// age ends what has lasted as long as a grant may: the share, or a
// watcher's part in it. Each is ended as something to ask for again, so
// a client that still may goes on with hardly a pause, and one whose
// account can no longer get a ticket (it was signed out, or the rules
// changed) stops. It is what bounds how long a grant outlives the reason
// it was given.
func (s *share) age() {
	max := s.hub.lim.MaxAge
	if max < 0 {
		return
	}
	now := s.hub.now()
	s.mu.Lock()
	old := !s.mirror && !s.ended && now.Sub(s.began) >= max
	var subs []*Sub
	for sub := range s.subs {
		if now.Sub(sub.joined) >= max {
			subs = append(subs, sub)
		}
	}
	s.mu.Unlock()
	if old {
		s.end(ReasonRenew)
		return
	}
	for _, sub := range subs {
		sub.finish(ReasonRenew)
	}
}

// Pub is the publisher's end of a share, as the session that holds it sees
// it (an attach.FrameConn): what the session writes is a frame for the
// watchers, and what it reads is the hub's word on who is watching and
// when a keyframe is wanted.
type Pub struct {
	s *share
}

// Write publishes one frame. The share ends if the frame is larger than a
// frame may be or the publisher has sent more than it may.
func (p *Pub) Write(b []byte) (int, error) {
	if err := p.s.publish(b); err != nil {
		return 0, err
	}
	return len(b), nil
}

// Read is not how a publisher is read: see ReadFrame.
func (p *Pub) Read([]byte) (int, error) { return 0, errors.New("surface: read frames, not bytes") }

// ReadFrame waits for the next thing the hub has to tell the publisher, as
// a text frame: {"type":"watchers","nicks":[…]} first and whenever the
// watchers change, and {"type":"keyframe"} when one of them needs the
// whole screen. io.EOF once the share has ended. And, of a share whose
// keyboard is handed to a watcher, what that watcher sent (hand.go).
//
// The watchers that said hello are also listed one by one, as "who":
// each with the id to address its box to, its account and its public
// key. A sealed share's publisher is told, too, the bytes a second and
// at once it may send, so that it can keep inside them.
func (p *Pub) ReadFrame() (bool, []byte, error) {
	s := p.s
	for {
		s.mu.Lock()
		switch {
		case s.ended:
			s.mu.Unlock()
			return false, nil, io.EOF
		case s.watchers || !s.told:
			s.watchers, s.told = false, true
			nicks := s.nicksLocked()
			who := s.whoLocked()
			for _, p := range s.peers {
				nicks = append(nicks, p.nicks...)
				who = append(who, p.who...)
			}
			msg := struct {
				Type  string   `json:"type"`
				Nicks []string `json:"nicks"`
				Who   []Who    `json:"who,omitempty"`
				Rate  int      `json:"rate,omitempty"`
				Burst int      `json:"burst,omitempty"`
				Input bool     `json:"input,omitempty"`
				Drops int64    `json:"drops,omitempty"`
			}{Type: "watchers"}
			v2 := s.v2
			s.mu.Unlock()
			if v2 {
				msg.Rate, msg.Burst = s.hub.lim.Rate, s.hub.lim.Burst
				msg.Input = s.hub.lim.Input // it may hand its keyboard to a watcher (hand.go)
				if s.hub.dropStore() != nil {
					msg.Drops = s.hub.lim.DropMax // and its typist may drop files this large (drop.go)
				}
			}
			sort.Strings(nicks)
			sortWho(who)
			for i := range who {
				who[i].Have = false // between hubs only
			}
			msg.Nicks, msg.Who = slices.Compact(nicks), who
			b, _ := json.Marshal(msg)
			return true, b, nil
		case len(s.answers) > 0:
			b := s.nextAnswerLocked()
			s.mu.Unlock()
			return true, b, nil
		case len(s.handq)+len(s.inq) > 0:
			b := s.nextInputLocked()
			s.mu.Unlock()
			return true, b, nil
		case s.wantKey:
			s.wantKey = false
			s.mu.Unlock()
			return true, []byte(`{"type":"keyframe"}`), nil
		}
		s.mu.Unlock()
		select {
		case <-s.notify:
		case <-s.done:
		}
	}
}

// Control takes the publisher's heartbeat, which only keeps an otherwise
// quiet session from being closed as idle; its hello, which says its
// frames will be sealed; and a box: the screen's key sealed for one
// watcher, {"type":"key","to":id,"box":…}, which goes to that watcher
// and no other, unread. Where typing is on, also whose input it will hear
// and a note for one watcher (hand.go); and where drops are on, a place
// for one and that it is done with (drop.go).
func (p *Pub) Control(ctx context.Context, typ string, data []byte) error {
	s := p.s
	switch typ {
	case "hb":
		return nil
	case "hello":
		var h struct {
			V int `json:"v"`
		}
		if json.Unmarshal(data, &h) != nil || h.V != sealedVersion {
			return errors.New("a hello this server doesn't know")
		}
		s.mu.Lock()
		if !s.plain && !s.v2 {
			s.v2, s.watchers = true, true // it is told again, with what it may send
		}
		s.mu.Unlock()
		s.signal()
		return nil
	case "key":
		var k struct {
			To  string `json:"to"`
			Box string `json:"box"`
		}
		if json.Unmarshal(data, &k) != nil || k.To == "" || k.Box == "" || len(k.Box) > maxKeyText {
			return errors.New("a key needs who it is to and its box")
		}
		s.mu.Lock()
		if !s.ended && !s.boxLocked(k.To, k.Box) {
			s.boxToPeerLocked(k.To, k.Box)
		}
		s.mu.Unlock()
		s.signal()
		return nil
	case "open", "note":
		if s.hub.lim.Input {
			return s.handControl(typ, data)
		}
	case "slot", "dropped":
		if store := s.hub.dropStore(); store != nil {
			return s.dropControl(ctx, store, typ, data)
		}
	}
	return fmt.Errorf("unknown control type %q", typ)
}

// Wait returns when the share has ended.
func (p *Pub) Wait() (int, error) { <-p.s.done; return 0, nil }

// Close ends the share, as the publisher stopping does.
func (p *Pub) Close() error { p.s.end(ReasonEnded); return nil }

// End ends the share for the reason given.
func (p *Pub) End(reason string) { p.s.end(reason) }

// ExitReason is why the share ended, for the publisher's exit frame.
func (p *Pub) ExitReason() string {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	return p.s.reason
}

// Sub is a watcher's end of a share (an attach.FrameConn): what it reads
// is the publisher's frames, and {"type":"resync"} when it fell behind and
// what was queued for it was dropped.
type Sub struct {
	s       *share
	account string
	id      string // the hub's name for this connection, for the publisher to address a box to
	joined  time.Time
	q       queue

	// Of a sealed share (sealed.go), under the share's lock.
	hello   bool      // it said hello, with a public key
	suite   int       // what its hello offered
	key     string    // the public key, as it gave it
	box     []byte    // the message that gave it its box; nil until it has one
	boxAt   time.Time // when that was last sent
	live    bool      // it has every frame since a full screen, and is sent changes
	filling bool      // it is being sent a full screen's parts
	old     bool      // it never said hello, and has been told it is too old a client

	// What it may send the publisher (hand.go), under the share's lock.
	typing allowance
	hands  allowance

	notify chan struct{}
	done   chan struct{}

	mu     sync.Mutex
	gone   bool
	reason string
}

func (w *Sub) signal() {
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

// finish ends the watcher's part in the share, once.
func (w *Sub) finish(reason string) {
	if reason == ReasonRenew {
		reason = ReasonLost // which a watcher answers by asking again
	}
	w.mu.Lock()
	if w.gone {
		w.mu.Unlock()
		return
	}
	w.gone, w.reason = true, reason
	close(w.done)
	w.mu.Unlock()
	w.s.leave(w)
}

// ReadFrame waits for the next frame. io.EOF once the watcher's part in
// the share has ended; what was still queued then is not delivered.
func (w *Sub) ReadFrame() (bool, []byte, error) {
	for {
		select {
		case <-w.done:
			return false, nil, io.EOF
		default:
		}
		if f, ok := w.q.pop(); ok {
			w.s.hub.met.bytesOut.Add(int64(len(f.data)))
			return f.text, f.data, nil
		}
		select {
		case <-w.notify:
		case <-w.done:
		}
	}
}

// Read is not how a watcher is read: see ReadFrame.
func (w *Sub) Read([]byte) (int, error) { return 0, errors.New("surface: read frames, not bytes") }

// Write refuses: a watcher sends nothing to a share.
func (w *Sub) Write([]byte) (int, error) { return 0, errors.New("surface: a watcher sends no frames") }

// Control takes a watcher's request for a keyframe, which it makes when a
// frame it got doesn't follow the last; its heartbeat; and its hello,
// which gives the public key the publisher seals the screen's key to.
// Where typing is on, also what it types and its words about the handover
// (hand.go).
func (w *Sub) Control(_ context.Context, typ string, data []byte) error {
	s := w.s
	switch typ {
	case "keyframe":
		s.mu.Lock()
		if w.hello {
			s.sealedKeyLocked(w)
		} else {
			s.askKeyLocked()
		}
		s.mu.Unlock()
		s.signal()
		return nil
	case "hello":
		s.mu.Lock()
		if !s.ended {
			s.helloLocked(w, data)
		}
		s.mu.Unlock()
		s.signal()
		return nil
	case "hb":
		return nil
	case "input", "hand":
		if s.hub.lim.Input {
			return w.typed(typ == "hand", data)
		}
	}
	return fmt.Errorf("unknown control type %q", typ)
}

// Wait returns when the watcher's part in the share has ended.
func (w *Sub) Wait() (int, error) { <-w.done; return 0, nil }

// Close ends the watcher's part in the share, as the watcher leaving does.
func (w *Sub) Close() error { w.finish(ReasonEnded); return nil }

// End ends the watcher's part in the share for the reason given.
func (w *Sub) End(reason string) { w.finish(reason) }

// ExitReason is why the watcher's part ended, for its exit frame.
func (w *Sub) ExitReason() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reason
}

// queue is the frames waiting for one watcher, bounded in count and bytes.
type queue struct {
	mu    sync.Mutex
	items []frame
	bytes int
}

// push adds f, or reports false if the queue is full.
func (q *queue) push(f frame, maxFrames, maxBytes int) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) >= maxFrames || q.bytes+len(f.data) > maxBytes {
		return false
	}
	q.items = append(q.items, f)
	q.bytes += len(f.data)
	return true
}

// reset drops what is queued and leaves only f.
func (q *queue) reset(f frame) {
	q.mu.Lock()
	q.items = append(q.items[:0:0], f)
	q.bytes = len(f.data)
	q.mu.Unlock()
}

func (q *queue) pop() (frame, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return frame{}, false
	}
	f := q.items[0]
	q.items = q.items[1:]
	q.bytes -= len(f.data)
	if len(q.items) == 0 {
		q.items = nil
	}
	return f, true
}
