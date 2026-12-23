package surface

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"sort"
	"time"
)

// Sealed shares. A publisher that says hello sends frames only it and its
// watchers can open: each watcher's hello carries a public key, the
// publisher seals the screen's key to it (a "box"), and the hub passes
// the box on. The hub still never looks inside a frame, and now couldn't.
//
// What it reads is a sealed frame's first two bytes, which the publisher
// left unsealed for it: the version, and what kind of frame this is.
//
//	byte 0   2
//	byte 1   kind bits: full screen | first part | last part | for everyone
//
// A change (no bits) only makes sense to a watcher who has every frame
// since a full screen. A full screen makes sense to anyone, and is all a
// watcher who fell behind needs. So each watcher is live, and sent
// changes, or waiting, and sent nothing until the next full screen, which
// goes to those waiting and to nobody else. A full screen "for everyone"
// (the first, or a new size) goes to all.
//
// One watcher falling behind therefore costs the others nothing, and one
// that keeps falling behind is sent full screens less and less often:
// its own, lower, frame rate.
const (
	sealedVersion = 2
	sealedHeader  = 11 // version, kind, epoch, the frame's number
	sealedTag     = 16

	kindFull  = 0x01
	kindFirst = 0x02
	kindLast  = 0x04
	kindAll   = 0x08

	maxKeyText = 4096 // a box, as text

	// maxHelloKey is the most a hello's public key may take in what the
	// publisher is told: every watcher's key at once, in one message,
	// which pause reads up to 260 KiB of. A full share's keys fit.
	maxHelloKey = 1024
)

// sealedFrame reports whether p is a frame of a sealed share, and if so
// whether it is one a publisher may send.
func sealedFrame(p []byte) (sealed, ok bool) {
	if len(p) == 0 || p[0] != sealedVersion {
		return false, false
	}
	if len(p) < sealedHeader+sealedTag {
		return true, false
	}
	k := p[1]
	return true, k == 0 || (k&kindFull != 0 && k&^(kindFull|kindFirst|kindLast|kindAll) == 0)
}

// Who is one watcher that said hello, as the publisher is told of it:
// the hub's id for its connection, the account it was granted as, and
// the public key it gave, which the hub passes on unread.
type Who struct {
	ID    string `json:"id"`
	Nick  string `json:"nick"`
	Suite int    `json:"suite,omitempty"`
	Key   string `json:"key,omitempty"`
	// Have is for one hub to tell another: this watcher has its box.
	Have bool `json:"have,omitempty"`
}

// wait is how long an account that fell behind waits for its next full
// screen on a share: longer each time, until it has kept up for a while.
// It is the account's, not the connection's, so that connecting again
// doesn't start it over.
type wait struct {
	n      int
	until  time.Time // no full screen before this
	liveAt time.Time // when it last caught up
	seen   time.Time
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *share) waitOf(account string, now time.Time) *wait {
	w := s.waits[account]
	if w == nil {
		if s.waits == nil {
			s.waits = map[string]*wait{}
		}
		w = &wait{}
		s.waits[account] = w
	}
	w.seen = now
	return w
}

// pruneWaitsLocked forgets the waits of accounts gone a while.
func (s *share) pruneWaitsLocked(now time.Time) {
	here := map[string]bool{}
	for sub := range s.subs {
		here[sub.account] = true
	}
	for a, w := range s.waits {
		if !here[a] && now.Sub(w.seen) > s.hub.lim.WaitForget && now.After(w.until) {
			delete(s.waits, a)
		}
	}
}

// behindLocked is a watcher of a sealed share that can't be sent a frame
// meant for it: what was queued is dropped, it is told, and it waits for
// a full screen, longer than the last time unless it had kept up since.
func (s *share) behindLocked(sub *Sub, now time.Time) {
	lim := s.hub.lim
	sub.q.reset(frame{text: true, data: []byte(`{"type":"resync"}`)})
	if sub.box != nil {
		// Its box may have been among what was dropped, and nothing can
		// be opened without it: it goes again. A watcher takes the same
		// box twice as once.
		sub.q.push(frame{text: true, data: sub.box}, lim.QueueFrames, lim.QueueBytes)
	}
	sub.live, sub.filling = false, false
	w := s.waitOf(sub.account, now)
	if !w.liveAt.IsZero() && now.Sub(w.liveAt) >= lim.LiveFor {
		w.n = 0
	}
	if w.n < 30 {
		w.n++
	}
	d := lim.KeyEvery << (w.n - 1)
	if d > lim.WaitMax || d <= 0 {
		d = lim.WaitMax
	}
	w.until, w.liveAt = now.Add(d), time.Time{}
	sub.signal()
}

// fanoutSealedLocked gives a sealed frame to the watchers here it is for,
// and to the other nodes whose watchers it is for. A watcher who has
// been here a while without a hello is an older client, which can't be
// sent this share and is told so (tooOldLocked).
func (s *share) fanoutSealedLocked(p []byte) {
	lim := s.hub.lim
	now := s.hub.now()
	kind := p[1]
	full, first, last, all := kind&kindFull != 0, kind&kindFirst != 0, kind&kindLast != 0, kind&kindAll != 0
	if first {
		s.asked = false // what was asked for has come
	}
	for sub := range s.subs {
		if sub.box == nil {
			if !sub.hello && now.Sub(sub.joined) >= lim.HelloFor {
				s.tooOldLocked(sub)
			}
			continue // it has no key to open this with
		}
		switch {
		case !full:
			if !sub.live {
				continue
			}
		case first:
			if !all && (sub.live || now.Before(s.waitOf(sub.account, now).until)) {
				continue // it is following, or it has not waited its time
			}
			sub.live, sub.filling = false, true
		default:
			if !sub.filling {
				continue // this full screen's start wasn't sent to it
			}
		}
		if !sub.q.push(frame{data: p}, lim.QueueFrames, lim.QueueBytes) {
			s.behindLocked(sub, now)
			continue
		}
		if full && last {
			sub.live, sub.filling = true, false
			s.waitOf(sub.account, now).liveAt = now
		}
		sub.signal()
	}
	for node, peer := range s.peers {
		if len(peer.boxes) == 0 {
			continue // nobody there can open it
		}
		switch {
		case !full:
		case first:
			if !all && !peer.wantKey {
				continue
			}
			peer.filling = true
		default:
			if !peer.filling {
				continue
			}
		}
		if full && last {
			peer.filling, peer.wantKey = false, false
		}
		peer.seq++
		s.hub.send(node, Message{Kind: MsgFrame, Tenant: s.tenant, Share: s.id, Seq: peer.seq, Data: p})
	}
	s.wantLocked(now)
}

// tooOldLocked tells a watcher that never said hello that it can't be
// sent this share, in the one way an older client understands: a frame
// of a version it doesn't know, which it answers by saying it needs
// upgrading. Its part in the share is ended a while after, if it is
// still there.
func (s *share) tooOldLocked(sub *Sub) {
	if sub.old {
		return
	}
	sub.old = true
	sub.q.reset(frame{data: []byte{sealedVersion}})
	sub.signal()
	time.AfterFunc(s.hub.lim.HelloFor, func() { sub.finish(ReasonUpgrade) })
}

// waitingLocked reports whether a watcher here with its key is waiting
// for a full screen, and whether one of them has waited its time.
func (s *share) waitingLocked(now time.Time) (any, due bool) {
	for sub := range s.subs {
		if sub.box == nil || sub.live || sub.filling {
			continue
		}
		any = true
		if w := s.waits[sub.account]; w == nil || !now.Before(w.until) {
			due = true
		}
	}
	return any, due
}

// wantLocked asks for a full screen if a watcher here is due one, and
// looks again, each KeyEvery, for as long as one is waiting: a watcher
// becomes due when its wait has passed, and an ask, or the full screen
// that answers it, may be lost on the way, which a watcher that is sent
// nothing has no way to know. An ask that is still unanswered after
// AskAgain is made again; until then it is not repeated, so a publisher
// slow to answer isn't asked twice for one full screen.
func (s *share) wantLocked(now time.Time) {
	any, due := s.waitingLocked(now)
	if due && (!s.asked || now.Sub(s.askedAt) >= s.hub.lim.AskAgain) {
		s.askKeyLocked()
	}
	if !any || s.retry || s.ended {
		return
	}
	s.retry = true
	time.AfterFunc(s.hub.lim.KeyEvery, func() {
		s.mu.Lock()
		s.retry = false
		if !s.ended {
			s.wantLocked(s.hub.now())
		}
		s.mu.Unlock()
		s.signal()
	})
}

// helloLocked takes a watcher's hello: the first is kept, and a later one
// is answered with the box it was already sent, in case that was what it
// lacked.
func (s *share) helloLocked(sub *Sub, data []byte) {
	if sub.hello {
		if now := s.hub.now(); sub.box != nil && now.Sub(sub.boxAt) >= s.hub.lim.KeyEvery {
			sub.boxAt = now
			if !sub.q.push(frame{text: true, data: sub.box}, s.hub.lim.QueueFrames, s.hub.lim.QueueBytes) {
				s.behindLocked(sub, now) // which sends it
			}
			sub.signal()
		}
		return
	}
	var h struct {
		V     int    `json:"v"`
		Suite int    `json:"suite"`
		Key   string `json:"key"`
	}
	if json.Unmarshal(data, &h) != nil || h.V != sealedVersion || h.Key == "" {
		return
	}
	if told, _ := json.Marshal(h.Key); len(told) > maxHelloKey {
		return
	}
	sub.hello, sub.suite, sub.key = true, h.Suite, h.Key
	s.watchersChangedLocked()
}

// boxLocked gives the watcher called id the box the publisher sealed for
// it: once, and from then it can be sent frames. It reports whether id
// is a watcher here.
func (s *share) boxLocked(id, box string) bool {
	for sub := range s.subs {
		if sub.id != id {
			continue
		}
		if !sub.hello || sub.box != nil {
			return true // no key to seal to, or it has its box
		}
		now := s.hub.now()
		sub.box, _ = json.Marshal(struct {
			Type string `json:"type"`
			Box  string `json:"box"`
		}{"key", box})
		sub.boxAt = now
		lim := s.hub.lim
		if !sub.q.push(frame{text: true, data: sub.box}, lim.QueueFrames, lim.QueueBytes) {
			sub.q.reset(frame{text: true, data: sub.box})
		}
		sub.signal()
		if s.mirror {
			s.watchersChangedLocked() // the publisher's node hears it has it
		}
		// Whatever was asked for before, it wasn't for this watcher, who
		// couldn't have opened it.
		s.asked = false
		s.wantLocked(now)
		return true
	}
	return false
}

// whoLocked is the watchers here that said hello.
func (s *share) whoLocked() []Who {
	var who []Who
	for sub := range s.subs {
		if sub.hello {
			who = append(who, Who{ID: sub.id, Nick: sub.account, Suite: sub.suite, Key: sub.key, Have: sub.box != nil})
		}
	}
	sortWho(who)
	return who
}

func sortWho(who []Who) {
	sort.Slice(who, func(i, j int) bool {
		if who[i].Nick != who[j].Nick {
			return who[i].Nick < who[j].Nick
		}
		return who[i].ID < who[j].ID
	})
}

func sameWho(a, b []Who) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// sealedKeyLocked is a watcher of a sealed share asking for a full
// screen, as one does when a frame didn't follow the last: it waits, as
// if it had fallen behind. One already waiting has nothing to add.
func (s *share) sealedKeyLocked(sub *Sub) {
	if sub.box == nil || (!sub.live && !sub.filling) {
		return
	}
	now := s.hub.now()
	s.behindLocked(sub, now)
	s.wantLocked(now)
}
