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
	sub := &Sub{s: s, account: account, notify: make(chan struct{}, 1), done: make(chan struct{})}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return nil, ErrNotSharing
	}
	if len(s.subs) >= s.hub.lim.Watchers {
		s.mu.Unlock()
		return nil, ErrFull
	}
	s.subs[sub] = struct{}{}
	s.watchersChangedLocked()
	s.askKeyLocked()
	s.mu.Unlock()
	s.signal()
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
		s.hub.sendInterest(s.from, s.tenant, s.id, s.nicksLocked())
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
	switch {
	case len(p) > lim.MaxFrame:
		why = ReasonTooLarge
	case float64(len(p)) > s.tokens:
		why = ReasonTooFast
	}
	if why != "" {
		s.mu.Unlock()
		s.end(why)
		return fmt.Errorf("surface: %s", why)
	}
	s.tokens -= float64(len(p))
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
	s.ended, s.reason = true, reason
	subs := make([]*Sub, 0, len(s.subs))
	for sub := range s.subs {
		subs = append(subs, sub)
	}
	s.subs = map[*Sub]struct{}{}
	peers := s.peers
	s.peers = nil
	doc := s.doc
	close(s.done)
	s.mu.Unlock()

	told := ReasonEnded
	if s.mirror {
		told = reason // the mirror's own word: ended, or its node was lost
	}
	for _, sub := range subs {
		sub.finish(told)
	}
	s.hub.forget(s)
	if s.mirror {
		return // nothing of its own in the directory
	}
	for node := range peers {
		s.hub.send(node, Message{Kind: MsgEnd, Tenant: s.tenant, Share: s.id})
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
// whole screen. io.EOF once the share has ended.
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
			for _, p := range s.peers {
				nicks = append(nicks, p.nicks...)
			}
			s.mu.Unlock()
			sort.Strings(nicks)
			nicks = slices.Compact(nicks)
			b, _ := json.Marshal(struct {
				Type  string   `json:"type"`
				Nicks []string `json:"nicks"`
			}{"watchers", nicks})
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
// quiet session from being closed as idle.
func (p *Pub) Control(_ context.Context, typ string, _ []byte) error {
	if typ == "hb" {
		return nil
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
	q       queue
	notify  chan struct{}
	done    chan struct{}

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
// frame it got doesn't follow the last, and its heartbeat.
func (w *Sub) Control(_ context.Context, typ string, _ []byte) error {
	switch typ {
	case "keyframe":
		w.s.mu.Lock()
		w.s.askKeyLocked()
		w.s.mu.Unlock()
		w.s.signal()
		return nil
	case "hb":
		return nil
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
