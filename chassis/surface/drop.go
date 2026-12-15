package surface

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Drops. The watcher typing on a share may give the publisher's program a
// file, as one drops a file on a terminal or pastes an image: pause's
// docs/0021. The file's bytes go beside the share, not through it, to a
// store that keeps them for minutes (a DropStore). The publisher asks for
// a place for them, for the watcher it has handed its keyboard to, and is
// given two URLs: one to put the bytes in, which it passes to that watcher
// in a note, and one to fetch them from, which it keeps. The bytes are
// sealed by the watcher's end, with a key that goes to the publisher's end
// alone; here, and in the store, they are only a size.
//
// It is off unless the hub has somewhere to keep drops (SetDrops) and
// typing is on (Limits.Input). Off, the messages here are unknown, as they
// were before there were any.
//
// From the publisher:
//
//	{"type":"slot","to":id,"size":n,"ref":r}  a place for n bytes from the watcher it named with open
//	{"type":"dropped","id":id}                it has the drop: it is deleted
//
// The answer to a slot comes on the publisher's own connection:
//
//	{"type":"slot","ref":r,"id":id,"put":url,"get":url,"for":seconds}
//	{"type":"slot","ref":r,"error":why}
//
// The URLs last "for" seconds. A drop not said to be done is deleted once
// they have run out, and when the share ends.
//
// Only the publisher asks, so the asking is checked on the node that holds
// it, where the watcher it named is known, and what is asked for counts
// against its account: nothing about drops passes between nodes. What
// the watcher sends about a drop is input, and what the publisher sends
// back is a note.
const (
	maxDropRef  = 64 // characters of a slot's ref
	dropAnswers = 16 // answers to slots that may wait for the publisher
)

// Why a slot is refused, as its answer says.
const (
	DropOff       = "off"        // the publisher has handed its keyboard to nobody, or its share isn't sealed
	DropNotTyping = "not typing" // the watcher named isn't the one whose input it hears
	DropTooLarge  = "too large"
	DropTooMany   = "too many"  // the share has as many drops open as it may
	DropAllowance = "allowance" // the account has had as many drops, or bytes of them, as it may today
	DropFailed    = "failed"    // the store didn't make a place
)

// DropStore keeps drops' bytes for a while, at URLs anyone holding them
// can use.
type DropStore interface {
	// Slot makes a place for size bytes under key, and returns a URL to
	// PUT them to and one to GET them from, each good for ttl. The PUT is
	// refused, where the store can, unless it is of size bytes.
	Slot(ctx context.Context, key string, size int64, ttl time.Duration) (put, get string, err error)
	// Delete removes what is under key, if anything is.
	Delete(ctx context.Context, key string) error
}

// DropStoreConfig is what a drop store backend is opened with. A backend
// reads its own settings (credentials, bucket) from the environment.
type DropStoreConfig struct {
	Logger *zap.Logger
}

// DropStoreConstructor opens a drop store backend.
type DropStoreConstructor func(cfg DropStoreConfig) (DropStore, error)

var (
	dropStoreMu sync.RWMutex
	dropStores  = map[string]DropStoreConstructor{}
)

// RegisterDropStore names a drop store backend, for --surface-drops. The
// hosted build registers one on its object store.
func RegisterDropStore(name string, c DropStoreConstructor) {
	dropStoreMu.Lock()
	dropStores[name] = c
	dropStoreMu.Unlock()
}

// OpenDropStore opens the drop store backend registered as name.
func OpenDropStore(name string, cfg DropStoreConfig) (DropStore, error) {
	dropStoreMu.RLock()
	c, ok := dropStores[name]
	dropStoreMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("surface: no drop store %q is registered in this build", name)
	}
	if cfg.Logger == nil {
		cfg.Logger = zap.NewNop()
	}
	return c(cfg)
}

// SetDrops gives the hub somewhere to keep drops; nil takes it away. Call
// it before any share begins.
func (h *Hub) SetDrops(d DropStore) {
	h.mu.Lock()
	h.drops = d
	h.mu.Unlock()
}

// dropStore is where drops are kept, or nil where they are off.
func (h *Hub) dropStore() DropStore {
	if !h.lim.Input {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.drops
}

// dropDay is how many drops an account has asked for on a day, and how
// many bytes of them.
type dropDay struct {
	day   int64 // days since 1970, UTC
	n     int
	bytes int64
}

// dropSpend counts a drop of size bytes asked for by account, if that is
// within what it may ask for today, and reports whether it was.
func (h *Hub) dropSpend(tenant, account string, size int64) bool {
	day := h.now().Unix() / 86400
	k := tenant + "\x00" + account
	h.useMu.Lock()
	defer h.useMu.Unlock()
	if h.dropDays == nil {
		h.dropDays = map[string]*dropDay{}
	}
	d := h.dropDays[k]
	if d == nil || d.day != day {
		if len(h.dropDays) > 4096 {
			for k, d := range h.dropDays {
				if d.day != day {
					delete(h.dropDays, k)
				}
			}
		}
		d = &dropDay{day: day}
		h.dropDays[k] = d
	}
	if (h.lim.DropsDay >= 0 && d.n+1 > h.lim.DropsDay) || (h.lim.DropDayBytes >= 0 && d.bytes+size > h.lim.DropDayBytes) {
		return false
	}
	d.n++
	d.bytes += size
	return true
}

// openDrop is a drop the publisher hasn't said is done.
type openDrop struct {
	key   string
	until time.Time // its URLs run out
}

// dropControl is the publisher's slot or dropped.
func (s *share) dropControl(ctx context.Context, store DropStore, typ string, data []byte) error {
	if typ == "dropped" {
		var m struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(data, &m) != nil || m.ID == "" {
			return errors.New("dropped needs the drop's id")
		}
		s.mu.Lock()
		d, ok := s.drops[m.ID]
		delete(s.drops, m.ID)
		s.mu.Unlock()
		if ok {
			go s.hub.deleteDrops(store, []string{d.key})
		}
		return nil
	}

	var m struct {
		To   string `json:"to"`
		Size int64  `json:"size"`
		Ref  string `json:"ref"`
	}
	if json.Unmarshal(data, &m) != nil || m.Ref == "" || len(m.Ref) > maxDropRef || m.Size <= 0 {
		return errors.New("a slot needs who it is for, its size and a ref")
	}
	lim := s.hub.lim
	why := ""
	s.mu.Lock()
	switch {
	case s.ended:
		s.mu.Unlock()
		return nil
	case !s.v2 || s.inputFrom == "":
		why = DropOff
	case m.To != s.inputFrom:
		why = DropNotTyping
	case m.Size > lim.DropMax:
		why = DropTooLarge
	case len(s.drops) >= lim.DropsOpen:
		why = DropTooMany
	case !s.hub.dropSpend(s.tenant, s.account, m.Size):
		why = DropAllowance
	}
	if why != "" {
		s.answerLocked(dropAnswer{Ref: m.Ref, Error: why})
		s.mu.Unlock()
		s.signal()
		return nil
	}
	var idb [16]byte
	if _, err := rand.Read(idb[:]); err != nil {
		s.mu.Unlock()
		return err
	}
	id := hex.EncodeToString(idb[:])
	d := openDrop{key: s.id + "/" + id, until: s.hub.now().Add(lim.DropFor)}
	if s.drops == nil {
		s.drops = map[string]openDrop{}
	}
	s.drops[id] = d // held while the store makes it, so that the share's end deletes it
	s.mu.Unlock()

	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	put, get, err := store.Slot(sctx, d.key, m.Size, lim.DropFor)
	cancel()
	a := dropAnswer{Ref: m.Ref, ID: id, Put: put, Get: get, For: int(lim.DropFor / time.Second)}
	if err != nil {
		s.hub.log.Warn("surface: no place for a drop", zap.String("tenant", s.tenant), zap.Error(err))
		a = dropAnswer{Ref: m.Ref, Error: DropFailed}
	}
	s.mu.Lock()
	if err != nil {
		delete(s.drops, id)
	}
	if !s.ended {
		s.answerLocked(a)
	}
	s.mu.Unlock()
	s.signal()
	return nil
}

// dropAnswer is the answer to a slot.
type dropAnswer struct {
	Type  string `json:"type"`
	Ref   string `json:"ref"`
	ID    string `json:"id,omitempty"`
	Put   string `json:"put,omitempty"`
	Get   string `json:"get,omitempty"`
	For   int    `json:"for,omitempty"`
	Error string `json:"error,omitempty"`
}

// answerLocked queues a for the publisher, if there is room.
func (s *share) answerLocked(a dropAnswer) {
	if len(s.answers) >= dropAnswers {
		return
	}
	a.Type = "slot"
	b, _ := json.Marshal(a)
	s.answers = append(s.answers, b)
}

// nextAnswerLocked is the next answer for the publisher to read.
func (s *share) nextAnswerLocked() []byte {
	b := s.answers[0]
	if s.answers = s.answers[1:]; len(s.answers) == 0 {
		s.answers = nil
	}
	return b
}

// takeDropsLocked takes the share's open drops whose URLs have run out by
// now, or, with no time, all of them, and returns their keys.
func (s *share) takeDropsLocked(now time.Time) []string {
	var keys []string
	for id, d := range s.drops {
		if now.IsZero() || !now.Before(d.until) {
			keys = append(keys, d.key)
			delete(s.drops, id)
		}
	}
	return keys
}

// expireDrops deletes the share's drops whose URLs have run out.
func (s *share) expireDrops() {
	s.mu.Lock()
	keys := s.takeDropsLocked(s.hub.now())
	s.mu.Unlock()
	if len(keys) > 0 {
		go s.hub.deleteDrops(nil, keys)
	}
}

// deleteDrops deletes keys from store, or from the hub's store if that is
// nil. Off the caller's goroutine: a store may be far away.
func (h *Hub) deleteDrops(store DropStore, keys []string) {
	if store == nil {
		h.mu.Lock()
		store = h.drops
		h.mu.Unlock()
	}
	if store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, k := range keys {
		if err := store.Delete(ctx, k); err != nil {
			h.log.Warn("surface: a drop not deleted", zap.Error(err))
		}
	}
}
