package surface

import (
	"encoding/json"
	"errors"
	"time"
)

// Typing. The publisher of a sealed share may hand its keyboard to one
// watcher. What that watcher types then goes to the publisher, and what
// the publisher has to say about it goes back, both sealed between the two
// of them: the hub carries them as it carries frames, unread, and decides
// nothing about them but how much there may be.
//
// It is all off unless Limits.Input is set. Off, the messages here are as
// unknown to a session as they were before there were any.
//
// From a watcher, to the publisher and nobody else:
//
//	{"type":"input","data":…}   what it typed
//	{"type":"hand","data":…}    a word about the handover: taking it, giving it back
//
// The two have an allowance each, so that typing, however much of it,
// never holds back the word that ends it. The publisher is given them as
// {"type":"input","from":id,"data":…} and {"type":"hand",…}, each kind in
// the order it was sent, a hand before any input that is waiting.
//
// From the publisher:
//
//	{"type":"open","to":id}             whose input it will hear: one watcher's, or (no id) nobody's
//	{"type":"open","to":id,"hands":true}  and the hands of every watcher, not only that one's
//	{"type":"note","to":id,"data":…}    for that watcher alone, which gets {"type":"note","data":…}
//
// What a watcher sends while it isn't the one named is dropped on the
// publisher's node; unless the publisher asked for every watcher's hands,
// when a hand from any of them is passed on, and still no input but the
// named one's. That is for a share whose watchers may each ask for the
// keyboard unprompted (a screen shared with one's own account), where
// the publisher can't name who will ask before they have. Nothing here is kept or sent twice: a message over an
// allowance, or for a queue that is full, is gone, and it is for the two
// ends to notice (they number what they send).
const (
	maxInputText = 2048 // characters of data in an input, or in a note
	maxHandText  = 256  // in a hand
	handRate     = 4    // hands one watcher's connection may send a second, and at once
	handRoom     = 4    // hands that may wait for the publisher
	noteRate     = 64   // notes a publisher may send a second, to all its watchers
	noteBurst    = 128  // and at once
)

// allowance is so much a second, and so much at once: full to begin with.
type allowance struct {
	have float64
	at   time.Time
	used bool
}

// take spends n of it, or reports that there isn't n to spend.
func (a *allowance) take(n, rate, burst float64, now time.Time) bool {
	if !a.used {
		a.have, a.used = burst, true
	} else {
		a.have = min(burst, a.have+now.Sub(a.at).Seconds()*rate)
	}
	a.at = now
	if n > a.have {
		return false
	}
	a.have -= n
	return true
}

// upDoc is what a watcher sent, between hubs: which watcher, and its data.
type upDoc struct {
	From string `json:"from"`
	Data string `json:"data"`
}

// noteDoc is a note, between hubs.
type noteDoc struct {
	To    string `json:"to"`
	Data  string `json:"data"`
	Hands bool   `json:"hands"` // an open's: hear every watcher's hands
}

// handControl is the publisher's open or note.
func (s *share) handControl(typ string, data []byte) error {
	var m noteDoc
	if json.Unmarshal(data, &m) != nil {
		return errors.New("not JSON")
	}
	if typ == "note" && (m.To == "" || m.Data == "" || len(m.Data) > maxInputText) {
		return errors.New("a note needs who it is to and its data")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended || !s.v2 {
		return nil
	}
	if typ == "open" {
		if m.To != s.inputFrom {
			// What the one named before sent, and wasn't read, is nobody's:
			// but a hand from anyone, where every watcher's are heard, is
			// still the publisher's to read.
			s.inputFrom, s.inq = m.To, nil
			if !s.handsAll || !m.Hands {
				s.handq = nil
			}
		}
		s.handsAll = m.Hands
		return nil
	}
	if !s.notes.take(1, noteRate, noteBurst, s.hub.now()) {
		return nil
	}
	if !s.noteLocked(m.To, m.Data) {
		s.noteToPeerLocked(m.To, m.Data)
	}
	return nil
}

// noteLocked gives the watcher called id its note, if it has its box and
// room in its queue. It reports whether id is a watcher here.
func (s *share) noteLocked(id, data string) bool {
	for sub := range s.subs {
		if sub.id != id {
			continue
		}
		if sub.box != nil {
			b, _ := json.Marshal(struct {
				Type string `json:"type"`
				Data string `json:"data"`
			}{"note", data})
			lim := s.hub.lim
			if sub.q.push(frame{text: true, data: b}, lim.QueueFrames, lim.QueueBytes) {
				sub.signal()
			}
		}
		return true
	}
	return false
}

// noteToPeerLocked sends the note to the node the watcher called id
// watches from.
func (s *share) noteToPeerLocked(id, data string) {
	for node, p := range s.peers {
		for _, w := range p.who {
			if w.ID == id {
				d, _ := json.Marshal(noteDoc{To: id, Data: data})
				s.hub.send(node, Message{Kind: MsgNote, Tenant: s.tenant, Share: s.id, Data: d})
				return
			}
		}
	}
}

// relayedNote is a note from the publisher's node, for a watcher here.
func (s *share) relayedNote(m Message) {
	var d noteDoc
	if json.Unmarshal(m.Data, &d) != nil || d.To == "" || d.Data == "" || len(d.Data) > maxInputText {
		return
	}
	s.mu.Lock()
	if !s.ended {
		s.noteLocked(d.To, d.Data)
	}
	s.mu.Unlock()
}

// typed is a watcher's input, or its hand: on its way to the publisher if
// the watcher has its box and is inside its allowance.
func (w *Sub) typed(hand bool, data []byte) error {
	var m struct {
		Data string `json:"data"`
	}
	limit := maxInputText
	if hand {
		limit = maxHandText
	}
	if json.Unmarshal(data, &m) != nil || m.Data == "" || len(m.Data) > limit {
		return errors.New("it needs its data, and no more of it than there may be")
	}
	s := w.s
	s.mu.Lock()
	if s.ended || w.box == nil {
		s.mu.Unlock()
		return nil
	}
	now, lim := s.hub.now(), s.hub.lim
	ok := false
	if hand {
		ok = w.hands.take(1, handRate, handRate, now)
	} else {
		ok = w.typing.take(float64(len(m.Data)), float64(lim.InputRate), float64(lim.InputBurst), now)
	}
	switch {
	case !ok:
	case s.mirror:
		kind := byte(MsgInput)
		if hand {
			kind = MsgHand
		}
		d, _ := json.Marshal(upDoc{From: w.id, Data: m.Data})
		s.hub.send(s.from, Message{Kind: kind, Tenant: s.tenant, Share: s.id, Data: d})
	default:
		s.inputLocked(w.id, hand, m.Data)
	}
	s.mu.Unlock()
	s.signal()
	return nil
}

// inputLocked queues, for the publisher, what the watcher called id sent,
// if id is the one the publisher named (or it is a hand, and the
// publisher hears every watcher's) and there is room.
func (s *share) inputLocked(id string, hand bool, data string) {
	if id == "" || (id != s.inputFrom && !(hand && s.handsAll)) {
		return
	}
	typ, q, room := "input", &s.inq, s.hub.lim.InputQueue
	if hand {
		typ, q, room = "hand", &s.handq, handRoom
	}
	if len(*q) >= room {
		return
	}
	b, _ := json.Marshal(struct {
		Type string `json:"type"`
		From string `json:"from"`
		Data string `json:"data"`
	}{typ, id, data})
	*q = append(*q, b)
}

// relayedInput is what a watcher on another node sent, from that node: one
// this share has listed, of a watcher it listed.
func (s *share) relayedInput(m Message) {
	hand := m.Kind == MsgHand
	limit := maxInputText
	if hand {
		limit = maxHandText
	}
	var d upDoc
	if json.Unmarshal(m.Data, &d) != nil || d.Data == "" || len(d.Data) > limit {
		return
	}
	s.mu.Lock()
	if p := s.peers[m.From]; p != nil && !s.ended {
		for _, w := range p.who {
			if w.ID == d.From {
				s.inputLocked(d.From, hand, d.Data)
				break
			}
		}
	}
	s.mu.Unlock()
	s.signal()
}

// nextInputLocked is the next thing a watcher sent, for the publisher to
// read: a hand before any input.
func (s *share) nextInputLocked() []byte {
	for _, q := range []*[][]byte{&s.handq, &s.inq} {
		if len(*q) > 0 {
			b := (*q)[0]
			if *q = (*q)[1:]; len(*q) == 0 {
				*q = nil
			}
			return b
		}
	}
	return nil
}
