package surface

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Store is the shared key-value store the directory of shares lives in:
// *kv.KV.
type Store interface {
	Get(ctx context.Context, tenant, ns, key string) (json.RawMessage, bool, error)
	Set(ctx context.Context, tenant, ns, key string, value json.RawMessage, ttl time.Duration) error
	CAS(ctx context.Context, tenant, ns, key string, expectAbsent bool, expected, newVal json.RawMessage, ttl time.Duration) (bool, json.RawMessage, error)
}

// Namespace is the reserved KV namespace of the directory. No rule can
// read or write it.
const Namespace = "_txc.surface"

// Limits bound what a share may cost. The zero value of a field means its
// default.
type Limits struct {
	MaxFrame    int           // bytes in one frame
	Rate        int           // bytes a second a publisher may send, on average
	Burst       int           // bytes it may send at once
	Watchers    int           // watchers of one share
	Shares      int           // shares of one account, on this node
	QueueFrames int           // frames waiting for one watcher
	QueueBytes  int           // bytes waiting for one watcher
	KeyEvery    time.Duration // the least time between keyframes asked of a publisher
	Lease       time.Duration // how long a share's directory entry lives unrefreshed
	Refresh     time.Duration // how often it is refreshed
	Pending     int           // grants waiting for their session's first message
	PendingFor  time.Duration // how long one waits
	HelloFor    time.Duration // how long a watcher of a sealed share may go without a hello
	WaitMax     time.Duration // the longest a watcher that keeps falling behind waits for a full screen
	WaitForget  time.Duration // how long its waits are remembered once it has gone
	LiveFor     time.Duration // how long it must keep up for them to start over
	AskAgain    time.Duration // how long a request for a full screen goes unanswered before it is made again

	// What one account may do. The counts are this node's, kept in
	// memory: a restart forgets them, and a fleet of n nodes allows n
	// times as much. They are there to stop one account taking what is
	// everyone's, which that does.
	Asks       int           // tickets an account may ask for in AsksEvery; -1: any number
	AsksEvery  time.Duration // the time Asks is counted over
	PerAccount int           // connections one account may watch one share from; the oldest gives way
	DayBytes   int64         // bytes an account may publish in a day (UTC), over all its shares; -1: any number
	MaxAge     time.Duration // how long a grant lasts before it must be asked for again; negative: for ever

	// Typing (hand.go): a publisher handing its keyboard to a watcher.
	Input      bool // whether it may; off, nothing a watcher types is carried
	InputRate  int  // characters of input one watcher's connection may send a second, on average
	InputBurst int  // and at once
	InputQueue int  // inputs that may wait for the publisher

	// Drops (drop.go): files the watcher typing gives the publisher's
	// program, kept beside the share. Off unless the hub has somewhere
	// to keep them (SetDrops) and Input is on.
	DropMax      int64         // bytes in one drop
	DropsOpen    int           // drops one share may have that it hasn't said are done
	DropsDay     int           // drops an account may ask for in a day (UTC), over all its shares; -1: any number
	DropDayBytes int64         // and bytes of them; -1: any number
	DropFor      time.Duration // how long a drop's URLs last; one not said to be done is deleted then

	// Self says an account may share a screen with itself: with its own
	// other connections and nobody else. It is whoever grants shares that
	// acts on it (the IRC personality); the hub carries such a share as it
	// does any other.
	Self bool
}

func (l Limits) withDefaults() Limits {
	def := func(v *int, d int) {
		if *v == 0 {
			*v = d
		}
	}
	def(&l.MaxFrame, 256<<10)
	def(&l.Rate, 256<<10)
	def(&l.Burst, 1<<20)
	def(&l.Watchers, 128) // as many as pause's key table has lines for
	def(&l.Shares, 64)
	def(&l.QueueFrames, 20) // two seconds of a screen changing as fast as one is looked at
	def(&l.QueueBytes, 1<<20)
	def(&l.Pending, 4096)
	if l.KeyEvery == 0 {
		l.KeyEvery = time.Second
	}
	if l.Lease == 0 {
		l.Lease = 45 * time.Second
	}
	if l.Refresh == 0 {
		l.Refresh = 15 * time.Second
	}
	if l.PendingFor == 0 {
		l.PendingFor = 30 * time.Second
	}
	if l.HelloFor == 0 {
		l.HelloFor = 10 * time.Second
	}
	if l.WaitMax == 0 {
		l.WaitMax = 16 * time.Second
	}
	if l.WaitForget == 0 {
		l.WaitForget = time.Minute
	}
	if l.LiveFor == 0 {
		l.LiveFor = 30 * time.Second
	}
	if l.AskAgain == 0 {
		l.AskAgain = 3 * time.Second
	}
	def(&l.Asks, 60)
	if l.AsksEvery == 0 {
		l.AsksEvery = 5 * time.Minute
	}
	def(&l.PerAccount, 2)
	if l.DayBytes == 0 {
		l.DayBytes = 1 << 30
	}
	if l.MaxAge == 0 {
		l.MaxAge = 8 * time.Hour
	}
	def(&l.InputRate, 4096)
	def(&l.InputBurst, 16384)
	def(&l.InputQueue, 32)
	if l.DropMax == 0 {
		l.DropMax = 20 << 20
	}
	def(&l.DropsOpen, 4)
	def(&l.DropsDay, 100)
	if l.DropDayBytes == 0 {
		l.DropDayBytes = 500 << 20
	}
	if l.DropFor == 0 {
		l.DropFor = 10 * time.Minute
	}
	return l
}

// Hub holds the shares published on this node and their watchers.
type Hub struct {
	store Store
	node  string
	lim   Limits
	log   *zap.Logger
	now   func() time.Time

	mu      sync.Mutex
	grants  Grants
	shares  map[string]*share // published here: by tenant and directory key
	byID    map[string]*share // the same shares, by tenant and id
	mirrors map[string]*share // published on another node and watched here: by tenant and id
	relay   Relay             // nil: this node's hub is on its own
	pending map[string]held   // by tenant and session id
	drops   DropStore         // nil: drops are off (drop.go)
	closed  bool

	useMu    sync.Mutex
	asks     map[string]*asked   // by tenant and account: tickets asked for
	spent    map[string]*spent   // by tenant and account: bytes published today
	dropDays map[string]*dropDay // by tenant and account: drops asked for today

	met meters // what it moves (metrics.go)

	stop chan struct{}
	wg   sync.WaitGroup
}

type held struct {
	g     Grant
	until time.Time
}

// asked is how many tickets an account has asked for since from.
type asked struct {
	from time.Time
	n    int
}

// spent is how many bytes an account has published on a day.
type spent struct {
	day int64 // days since 1970, UTC
	n   int64
}

// Ask counts one request for a ticket by account, and reports whether it
// may have one: an account asks only so often (Limits.Asks). Whoever
// gives tickets calls it first.
func (h *Hub) Ask(tenant, account string) bool {
	if h.lim.Asks < 0 {
		return true
	}
	now := h.now()
	k := tenant + "\x00" + account
	h.useMu.Lock()
	defer h.useMu.Unlock()
	if h.asks == nil {
		h.asks = map[string]*asked{}
	}
	a := h.asks[k]
	if a == nil || now.Sub(a.from) >= h.lim.AsksEvery {
		if len(h.asks) > 4096 { // those whose time has run out are forgotten
			for k, a := range h.asks {
				if now.Sub(a.from) >= h.lim.AsksEvery {
					delete(h.asks, k)
				}
			}
		}
		a = &asked{from: now}
		h.asks[k] = a
	}
	a.n++
	return a.n <= h.lim.Asks
}

// Spent reports whether account has published as much as it may today,
// by this node's count: for whoever gives tickets to say so at the ask,
// before a connection is made that would only be refused.
func (h *Hub) Spent(tenant, account string) bool { return !h.spend(tenant, account, 0) }

// spend counts n bytes account has published, and reports whether it is
// still within what an account may publish in a day.
func (h *Hub) spend(tenant, account string, n int) bool {
	if h.lim.DayBytes < 0 {
		return true
	}
	day := h.now().Unix() / 86400
	k := tenant + "\x00" + account
	h.useMu.Lock()
	defer h.useMu.Unlock()
	if h.spent == nil {
		h.spent = map[string]*spent{}
	}
	s := h.spent[k]
	if s == nil || s.day != day {
		if len(h.spent) > 4096 {
			for k, s := range h.spent {
				if s.day != day {
					delete(h.spent, k)
				}
			}
		}
		s = &spent{day: day}
		h.spent[k] = s
	}
	s.n += int64(n)
	return s.n <= h.lim.DayBytes
}

// New builds a hub for the node named node, with its directory in store.
// Close it when the node stops.
func New(store Store, node string, lim Limits, log *zap.Logger) *Hub {
	if log == nil {
		log = zap.NewNop()
	}
	h := &Hub{
		store: store, node: node, lim: lim.withDefaults(), log: log, now: time.Now,
		shares: map[string]*share{}, byID: map[string]*share{}, mirrors: map[string]*share{},
		pending: map[string]held{}, stop: make(chan struct{}),
	}
	h.wg.Add(1)
	go h.refresh()
	return h
}

// Close ends every share and stops the hub.
func (h *Hub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	shares := make([]*share, 0, len(h.shares)+len(h.mirrors))
	for _, s := range h.shares {
		shares = append(shares, s)
	}
	for _, s := range h.mirrors {
		shares = append(shares, s)
	}
	relay := h.relay
	h.mu.Unlock()
	close(h.stop)
	for _, s := range shares {
		s.end(ReasonEnded)
	}
	h.wg.Wait()
	if relay != nil {
		_ = relay.Close()
	}
}

// SetGrants installs what decides who may publish and watch.
func (h *Hub) SetGrants(g Grants) {
	h.mu.Lock()
	h.grants = g
	h.mu.Unlock()
}

// Self reports whether an account may share a screen with itself here
// (Limits.Self).
func (h *Hub) Self() bool { return h.lim.Self }

// Grants is what SetGrants installed, or nil.
func (h *Hub) Grants() Grants {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.grants
}

// Hold keeps g for the session sid until its first message, or for a short
// time. A session holds one grant; a second replaces the first.
func (h *Hub) Hold(tenant, sid string, g Grant) error {
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrClosed
	}
	if len(h.pending) >= h.lim.Pending {
		for k, p := range h.pending {
			if !now.Before(p.until) {
				delete(h.pending, k)
			}
		}
		if len(h.pending) >= h.lim.Pending {
			return ErrBusy
		}
	}
	h.pending[tenant+"\x00"+sid] = held{g: g, until: now.Add(h.lim.PendingFor)}
	return nil
}

// Take returns the grant held for the session sid, once.
func (h *Hub) Take(tenant, sid string) (Grant, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	k := tenant + "\x00" + sid
	p, ok := h.pending[k]
	delete(h.pending, k)
	if !ok || !h.now().Before(p.until) {
		return Grant{}, false
	}
	return p.g, true
}

// dirKey is the directory key of account's share to room.
func dirKey(room, account string) string {
	sum := sha256.Sum256([]byte(room + "\x00" + account))
	return "share." + hex.EncodeToString(sum[:16])
}

// dirDoc is a directory entry: which node publishes the share, and of
// which generation of the room. One with no ID is a share that ended.
type dirDoc struct {
	ID   string `json:"id,omitempty"`
	Node string `json:"node,omitempty"`
	Gen  int64  `json:"gen,omitempty"`
	At   int64  `json:"at,omitempty"`
}

// Sharing reports whether account is publishing a share to that generation
// of room, on any node.
func (h *Hub) Sharing(ctx context.Context, tenant, room string, gen int64, account string) (bool, error) {
	key := dirKey(room, account)
	h.mu.Lock()
	s := h.shares[tenant+"\x00"+key]
	h.mu.Unlock()
	if s != nil {
		return s.gen == gen, nil
	}
	raw, found, err := h.store.Get(ctx, tenant, Namespace, key)
	if err != nil || !found {
		return false, err
	}
	var d dirDoc
	if json.Unmarshal(raw, &d) != nil {
		return false, nil
	}
	return d.ID != "" && d.Gen == gen, nil
}

// Share starts g's account publishing to g's room, and returns the
// publisher's end. A share the account already publishes there, on any
// node, ends as replaced.
func (h *Hub) Share(ctx context.Context, g Grant) (*Pub, error) {
	if g.Verb != VerbShare {
		return nil, ErrNoGrant
	}
	var idb [8]byte
	if _, err := rand.Read(idb[:]); err != nil {
		return nil, err
	}
	now := h.now()
	s := &share{
		hub: h, tenant: g.Tenant, room: g.Room, account: g.Account, gen: g.Gen, began: now,
		id: hex.EncodeToString(idb[:]), key: dirKey(g.Room, g.Account),
		subs: map[*Sub]struct{}{}, notify: make(chan struct{}, 1), done: make(chan struct{}),
		tokens: float64(h.lim.Burst), tokensAt: now,
	}
	s.doc, _ = json.Marshal(dirDoc{ID: s.id, Node: h.node, Gen: s.gen, At: now.Unix()})

	k := g.Tenant + "\x00" + s.key
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, ErrClosed
	}
	old := h.shares[k]
	n := 0
	for _, o := range h.shares {
		if o.tenant == g.Tenant && o.account == g.Account && o != old {
			n++
		}
	}
	if n >= h.lim.Shares {
		h.mu.Unlock()
		return nil, ErrTooMany
	}
	if !h.spend(g.Tenant, g.Account, 0) {
		h.mu.Unlock()
		return nil, ErrAllowance
	}
	h.shares[k] = s
	h.byID[g.Tenant+"\x00"+s.id] = s
	h.mu.Unlock()
	if old != nil {
		old.end(ReasonReplaced)
	}
	// The entry is what tells watchers' nodes, and a share of the same
	// account on another node, that this is now the share. Written
	// whatever is there: the newest share wins.
	if err := h.store.Set(ctx, g.Tenant, Namespace, s.key, s.doc, h.lim.Lease); err != nil {
		s.end(ReasonEnded)
		return nil, err
	}
	s.announce(true)
	return &Pub{s: s}, nil
}

// Watch adds g's account to the watchers of the share g names, and returns
// the watcher's end. The share may be published on another node.
func (h *Hub) Watch(ctx context.Context, g Grant) (*Sub, error) {
	if g.Verb != VerbWatch {
		return nil, ErrNoGrant
	}
	h.mu.Lock()
	s := h.shares[g.Tenant+"\x00"+dirKey(g.Room, g.Of)]
	h.mu.Unlock()
	if s == nil {
		var err error
		if s, err = h.mirrorOf(ctx, g); err != nil {
			return nil, err
		}
	}
	if s.gen != g.Gen {
		return nil, ErrNotSharing
	}
	return s.join(g.Account)
}

// refresh keeps the directory entries of this node's shares alive, and
// ends a share whose entry is no longer its own: the account started
// another, here or on another node.
func (h *Hub) refresh() {
	defer h.wg.Done()
	t := time.NewTicker(h.lim.Refresh)
	defer t.Stop()
	for {
		select {
		case <-h.stop:
			return
		case <-t.C:
		}
		h.mu.Lock()
		shares := make([]*share, 0, len(h.shares))
		for _, s := range h.shares {
			shares = append(shares, s)
		}
		mirrors := make([]*share, 0, len(h.mirrors))
		for _, s := range h.mirrors {
			mirrors = append(mirrors, s)
		}
		h.mu.Unlock()
		for _, s := range shares {
			s.renew()
			s.age()
			s.expireDrops()
		}
		for _, s := range mirrors {
			s.renewMirror()
			s.age()
		}
	}
}

// forget takes s out of the hub, if it is still the share at its key.
func (h *Hub) forget(s *share) {
	k, id := s.tenant+"\x00"+s.key, s.tenant+"\x00"+s.id
	h.mu.Lock()
	if h.shares[k] == s {
		delete(h.shares, k)
	}
	if h.byID[id] == s {
		delete(h.byID, id)
	}
	if h.mirrors[id] == s {
		delete(h.mirrors, id)
	}
	h.mu.Unlock()
}
