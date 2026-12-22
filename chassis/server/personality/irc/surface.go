package irc

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ergochat/irc-go/ircmsg"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/surface"
)

// Sharing a screen with a room (chassis/surface). The frames never touch
// IRC: they move over a WebSocket, with no run and nothing stored. What
// IRC does is say who may. A connection here is already signed in, its
// account's rooms are known, and only it can ask the tenant's rules, so
// this is where permission is asked for:
//
//	SURFACE SHARE #room          publish your screen to the room
//	SURFACE WATCH #room nick     watch the one nick publishes there
//	SURFACE LIST #room           who is publishing there now
//
// and, when the room's record and the rules both allow it, answered with
// a ticket, good once and for a minute, that the client presents when it
// opens the WebSocket:
//
//	SURFACE TICKET #room share|watch nick token seconds
//
// A room's members are told as a share begins and ends, and LIST says who
// is sharing now, for someone who has just joined or come back:
//
//	SURFACE SHARING #room nick
//	SURFACE STOPPED #room nick
//	SURFACE END #room            LIST's last line
//
// The ticket is kept only as its hash, and names the room's generation,
// so one for a room that was deleted is no good for a room made again
// under its name. Membership is checked again when the ticket is spent,
// and watched from then on: someone removed from the room, or whose room
// is deleted, stops publishing or watching.

const (
	surfaceTicketTTL = time.Minute
	surfaceRecheck   = 15 * time.Second // the backstop for a removal the relay lost
)

// surfaceTicket is a ticket as kept, under its token's hash. A spent one
// stays until it would have expired, so that it can't be spent twice.
type surfaceTicket struct {
	Room    string `json:"room,omitempty"` // folded
	Gen     int64  `json:"gen,omitempty"`
	Account string `json:"account,omitempty"`
	Verb    string `json:"verb,omitempty"`
	Of      string `json:"of,omitempty"`
	Exp     int64  `json:"exp,omitempty"` // Unix seconds
	Spent   bool   `json:"spent,omitempty"`
}

func surfaceTicketKey(hash string) string { return "surface." + hash }

func (c *client) surfaceCmd(m ircmsg.Message) error {
	verb := strings.ToUpper(param(m, 0))
	self := param(m, 1) == selfMark // with your own account, not a room (surface_self.go)
	if verb == "LIST" && !self {
		return c.surfaceList(param(m, 1))
	}
	if verb == "CARD" && self {
		// Not a request for anything, so not counted with them (Ask):
		// it has an allowance of its own (surface_self.go).
		return c.surfaceSelfCard(param(m, 2), param(m, 3), param(m, 4))
	}
	if verb != "SHARE" && verb != "WATCH" && verb != "LIST" {
		if verb == "" {
			c.fail("SURFACE", "NEED_MORE_PARAMS", "Missing parameters")
			return nil
		}
		if !roomVerb.MatchString(verb) {
			verb = "*"
		}
		c.fail("SURFACE", "INVALID_PARAMS", verb, "Unknown SURFACE command")
		return nil
	}
	hub := c.srv.surf
	if hub == nil {
		c.fail("SURFACE", "UNAVAILABLE", verb, "Screens can't be shared on this server")
		return nil
	}
	// An account asks only so often: each ask is a run of the rules and a
	// write to the store, and nothing else stops a flood of them.
	if !hub.Ask(c.net.tenant, c.account) {
		c.fail("SURFACE", "TOO_MANY", verb, "Too many requests to share or watch; try again in a few minutes")
		return nil
	}
	if self {
		if verb == "LIST" {
			return c.surfaceSelfList()
		}
		return c.surfaceSelf(verb, param(m, 2))
	}
	if ch := c.openChannel(param(m, 1)); ch != nil {
		// One of the network's own channels, which the connection is in:
		// not a room, and asked of the rules as that (surface_chan.go).
		return c.surfaceChan(verb, ch, param(m, 2))
	}
	var whose []string // WATCH: whose screen, as far as the room's sets go
	if of := fold(strings.TrimPrefix(param(m, 2), "@")); verb == "WATCH" && validNick(of) {
		whose = []string{of}
	}
	doc, ok := c.roomFor("SURFACE", verb, param(m, 1), whose...)
	if !ok {
		return nil
	}
	if verb == "SHARE" && hub.Spent(c.net.tenant, c.account) {
		c.fail("SURFACE", "ALLOWANCE", verb, doc.Name, "You've shared as much as an account can in a day; try again tomorrow")
		return nil
	}
	busy := func() { c.fail("SURFACE", "TEMPORARILY_UNAVAILABLE", verb, doc.Name, "Nothing changed; try again") }
	f := fold(doc.Name)
	grant := surfaceTicket{Room: f, Gen: doc.Gen, Account: c.account, Verb: surface.VerbShare}
	of := c.account
	sharing := false // WATCH: of is sharing a screen here now
	if verb == "WATCH" {
		of = fold(strings.TrimPrefix(param(m, 2), "@"))
		if !validNick(of) || of == c.account {
			c.fail("SURFACE", "INVALID_PARAMS", verb, "Whose screen?")
			return nil
		}
		// Someone who isn't in the room and someone who isn't sharing get
		// the same answer: it doesn't say who is in a room.
		sharing = doc.member(of)
		if sharing {
			var err error
			if sharing, err = hub.Sharing(c.ctx, c.net.tenant, f, doc.Gen, of); err != nil {
				c.log.Warn("irc: reading a share", zap.String("err", err.Error()))
				busy()
				return nil
			}
		}
		grant.Verb, grant.Of = surface.VerbWatch, of
	}

	// The rules are asked before nobody sharing is an answer: someone
	// whose watching was cut off asks again and again while the one
	// sharing may be coming back, and should hear at once if the room no
	// longer allows it at all. "sharing" tells the rules which it is.
	facts := map[string]any{
		"cmd": "SURFACE", "verb": grant.Verb, "channel": doc.Name, "room": true, "private": doc.private(),
		"owner": doc.Owner == c.account, "target": of, "account": c.account, "nick": c.account,
	}
	if verb == "WATCH" {
		facts["sharing"] = sharing
	}
	v, err := c.ask(facts)
	if err != nil {
		if terminal(err) {
			return err
		}
		busy()
		return nil
	}
	if v.action != "allow" {
		c.fail("SURFACE", "NOT_ALLOWED", verb, doc.Name, "You can't do that in this room"+v.reasonSuffix())
		return nil
	}
	if verb == "WATCH" && !sharing {
		c.fail("SURFACE", "NOT_SHARING", verb, doc.Name, of, "They aren't sharing a screen here")
		return nil
	}

	token, hash, err := newLinkToken()
	if err == nil {
		grant.Exp = c.srv.now().Add(surfaceTicketTTL).Unix()
		raw, _ := json.Marshal(grant)
		err = c.srv.kv.Set(c.ctx, c.net.tenant, clusterNS, surfaceTicketKey(hash), raw, surfaceTicketTTL)
	}
	if err != nil {
		c.log.Warn("irc: making a surface ticket", zap.String("err", err.Error()))
		busy()
		return nil
	}
	c.send(nil, c.host, "SURFACE", "TICKET", doc.Name, grant.Verb, of, token,
		strconv.Itoa(int(surfaceTicketTTL/time.Second)))
	return nil
}

// surfaceList is SURFACE LIST <room>: to a member, who of the room's
// members is sharing a screen there now.
func (c *client) surfaceList(name string) error {
	hub := c.srv.surf
	if hub == nil {
		c.fail("SURFACE", "UNAVAILABLE", "LIST", "Screens can't be shared on this server")
		return nil
	}
	if !hub.Ask(c.net.tenant, c.account) { // it reads the store once for each member
		c.fail("SURFACE", "TOO_MANY", "LIST", "Too many requests; try again in a few minutes")
		return nil
	}
	if ch := c.openChannel(name); ch != nil {
		return c.surfaceChanList(ch)
	}
	doc, ok := c.roomFor("SURFACE", "LIST", name)
	if !ok {
		return nil
	}
	f := fold(doc.Name)
	accounts, err := c.net.memberList(c.ctx, doc)
	if err != nil {
		c.log.Warn("irc: reading a room's members", zap.String("err", err.Error()))
		c.fail("SURFACE", "TEMPORARILY_UNAVAILABLE", "LIST", doc.Name, "Try again")
		return nil
	}
	for _, a := range accounts {
		on, err := hub.Sharing(c.ctx, c.net.tenant, f, doc.Gen, a)
		if err != nil {
			c.log.Warn("irc: reading a share", zap.String("err", err.Error()))
			c.fail("SURFACE", "TEMPORARILY_UNAVAILABLE", "LIST", doc.Name, "Try again")
			return nil
		}
		if on {
			c.send(nil, c.host, "SURFACE", "SHARING", doc.Name, a)
		}
	}
	c.send(nil, c.host, "SURFACE", "END", doc.Name)
	return nil
}

// Shared tells the room that an account's screen is shared with it, or
// no longer: its members here, and through the relay those on the other
// nodes. A frame the relay loses is made up for by SURFACE LIST, which a
// client asks as it joins.
func (g surfaceGrants) Shared(grant surface.Grant, on bool) {
	if isSelfRoom(grant.Room) {
		g.selfShared(grant, on)
		return
	}
	if isChanRoom(grant.Room) {
		g.chanShared(grant, on)
		return
	}
	s := g.s
	if n := s.existing(grant.Tenant); n != nil {
		n.surfaceShared(grant.Room, grant.Gen, grant.Account, on)
	}
	if cl := s.cl; cl != nil {
		b, _ := json.Marshal(frame{Kind: frameSurface, Inst: cl.inst, Chan: grant.Room, Gen: grant.Gen, Acct: grant.Account, Gone: !on})
		cl.relay.Publish(grant.Tenant, b)
	}
}

// surfaceShared tells the members here of the room folded, if it is that
// generation of it, that account began sharing a screen there, or
// stopped.
func (n *network) surfaceShared(folded string, gen int64, account string, on bool) {
	if isSelfRoom(folded) {
		// Not a room: the account's own (surface_self.go), told by a node
		// the share isn't on.
		n.surfaceSelfShared(account, strings.TrimPrefix(folded, selfMark), on)
		return
	}
	if isChanRoom(folded) {
		// Nor this: one of the network's channels (surface_chan.go).
		n.surfaceChanShared(strings.TrimPrefix(folded, chanMark), gen, account, on)
		return
	}
	n.mu.Lock()
	ch := n.channels[folded]
	n.mu.Unlock()
	if ch == nil || !ch.room {
		return
	}
	ch.mu.Lock()
	if ch.gen != gen {
		ch.mu.Unlock()
		return
	}
	members := make([]*client, 0, len(ch.members))
	for c := range ch.members {
		members = append(members, c)
	}
	name := ch.name
	ch.mu.Unlock()
	what := "STOPPED"
	if on {
		what = "SHARING"
	}
	for _, c := range members {
		c.send(nil, c.host, "SURFACE", what, name, account)
	}
}

// errTicket is a ticket that grants nothing: unknown, spent, expired, or
// for a room its account is no longer in. One answer for all of them.
var errTicket = errors.New("irc: that ticket grants nothing")

// surfaceGrants is the surface.Grants the hub asks: tickets made here,
// and membership of a room as its record has it.
type surfaceGrants struct {
	s *server
}

func (g surfaceGrants) Redeem(ctx context.Context, tenant, token string) (surface.Grant, error) {
	if !linkToken.MatchString(token) {
		return surface.Grant{}, errTicket
	}
	s := g.s
	key := surfaceTicketKey(linkHash(token))
	raw, found, err := s.kv.Get(ctx, tenant, clusterNS, key)
	if err != nil {
		return surface.Grant{}, err
	}
	var t surfaceTicket
	if !found || json.Unmarshal(raw, &t) != nil || t.Spent {
		return surface.Grant{}, errTicket
	}
	left := time.Unix(t.Exp, 0).Sub(s.now())
	if left <= 0 {
		return surface.Grant{}, errTicket
	}
	// Spent by swapping what was read for a spent mark: of two redeeming
	// at once, one swaps and the other finds it changed.
	spent, _ := json.Marshal(surfaceTicket{Spent: true})
	swapped, _, err := s.kv.CAS(ctx, tenant, clusterNS, key, false, raw, spent, left)
	if err != nil {
		return surface.Grant{}, err
	}
	if !swapped {
		return surface.Grant{}, errTicket
	}
	grant := surface.Grant{Tenant: tenant, Room: t.Room, Gen: t.Gen, Account: t.Account, Verb: t.Verb, Of: t.Of}
	if ok, err := g.member(ctx, grant); err != nil || !ok {
		if err == nil {
			err = errTicket
		}
		return surface.Grant{}, err
	}
	return grant, nil
}

// member reports whether g's account is still a member of g's room as it
// was, and, for watching, whether the account it watches is too.
func (g surfaceGrants) member(ctx context.Context, grant surface.Grant) (bool, error) {
	ok, _, err := g.memberIn(ctx, grant)
	return ok, err
}

// memberIn is member, and the room's mode as it is now.
func (g surfaceGrants) memberIn(ctx context.Context, grant surface.Grant) (ok bool, mode string, err error) {
	if isSelfRoom(grant.Room) {
		// An account's own: it is the only member, and what it watches
		// is its own. While the node allows it at all.
		hub := g.s.surf
		return hub != nil && hub.Self() && (grant.Verb != surface.VerbWatch || grant.Of == grant.Account), "", nil
	}
	if isChanRoom(grant.Room) {
		// One of the network's channels: there is no record of who is in
		// it to read. The rules said this account might, when the ticket
		// was asked for by a connection in the channel; the grant lasts
		// its time (Limits.MaxAge) and is asked for again then.
		return true, "", nil
	}
	doc, found, err := g.s.network(grant.Tenant).room(ctx, grant.Room, grant.Account, grant.Of)
	if err != nil {
		return false, "", err
	}
	if !found || doc.Gen != grant.Gen || !doc.member(grant.Account) {
		return false, "", nil
	}
	return grant.Verb != surface.VerbWatch || doc.member(grant.Of), doc.mode(), nil
}

func (g surfaceGrants) Watch(ctx context.Context, grant surface.Grant, gone func(reason string)) (func(), error) {
	if isSelfRoom(grant.Room) {
		// Nobody can be removed from their own account: there is nothing
		// to watch for. The grant still runs its time (Limits.MaxAge), and
		// is asked for again then.
		return func() {}, nil
	}
	if isChanRoom(grant.Room) {
		// Nor from one of the network's channels (surface_chan.go).
		return func() {}, nil
	}
	w := &surfaceWatch{g: grant, gone: gone}
	ws := &g.s.watches
	ws.add(g.s, w)
	stop := func() { ws.remove(w) }
	// Registered first, then checked: a removal between the ticket being
	// spent and here is either seen by this read or told to the watch.
	ok, mode, err := g.memberIn(ctx, grant)
	if err != nil {
		stop()
		return nil, err
	}
	ws.mu.Lock()
	w.mode = mode
	ws.mu.Unlock()
	if !ok {
		w.fire(surface.ReasonKicked)
	}
	return stop, nil
}

// surfaceWatch is one grant being watched: gone is called once, off the
// caller's goroutine, when its account is no longer in its room.
type surfaceWatch struct {
	g    surface.Grant
	gone func(reason string)
	once sync.Once
	off  bool   // under surfaceWatches.mu: stopped, so gone is not called
	mode string // under surfaceWatches.mu: the room's mode when the grant was first watched; "" until read
}

func (w *surfaceWatch) fire(reason string) {
	w.once.Do(func() { go w.gone(reason) })
}

// surfaceWatches is the node's watched grants, by tenant and room. It is
// the server's, not a network's or a channel's: a node may hold a
// WebSocket for someone whose IRC connection is on another node, with no
// channel here to hear the room's log.
type surfaceWatches struct {
	mu      sync.Mutex
	rooms   map[string]map[*surfaceWatch]struct{} // by tenant \x00 folded room
	running bool                                  // the recheck loop
}

func surfaceRoomKey(tenant, folded string) string { return tenant + "\x00" + folded }

func (ws *surfaceWatches) add(s *server, w *surfaceWatch) {
	k := surfaceRoomKey(w.g.Tenant, w.g.Room)
	ws.mu.Lock()
	if ws.rooms == nil {
		ws.rooms = map[string]map[*surfaceWatch]struct{}{}
	}
	if ws.rooms[k] == nil {
		ws.rooms[k] = map[*surfaceWatch]struct{}{}
	}
	ws.rooms[k][w] = struct{}{}
	start := !ws.running
	ws.running = true
	ws.mu.Unlock()
	if start {
		go ws.recheckLoop(s)
	}
}

func (ws *surfaceWatches) remove(w *surfaceWatch) {
	k := surfaceRoomKey(w.g.Tenant, w.g.Room)
	ws.mu.Lock()
	w.off = true
	delete(ws.rooms[k], w)
	if len(ws.rooms[k]) == 0 {
		delete(ws.rooms, k)
	}
	ws.mu.Unlock()
}

// take returns the watches of a room that pick chooses, and stops watching
// them: each is told once.
func (ws *surfaceWatches) take(tenant, folded string, pick func(surface.Grant) bool) []*surfaceWatch {
	return ws.takeIf(tenant, folded, func(w *surfaceWatch) bool { return pick(w.g) })
}

// takeIf is take, by the watch and not only its grant.
func (ws *surfaceWatches) takeIf(tenant, folded string, pick func(*surfaceWatch) bool) []*surfaceWatch {
	k := surfaceRoomKey(tenant, folded)
	ws.mu.Lock()
	defer ws.mu.Unlock()
	var out []*surfaceWatch
	for w := range ws.rooms[k] {
		if !w.off && pick(w) {
			out = append(out, w)
			delete(ws.rooms[k], w)
		}
	}
	if len(ws.rooms[k]) == 0 {
		delete(ws.rooms, k)
	}
	return out
}

// surfaceLeft tells the watches of account in a room that it is no longer
// a member: it left, or was removed or banned.
func (s *server) surfaceLeft(tenant, folded, account string) {
	for _, w := range s.watches.take(tenant, folded, func(g surface.Grant) bool { return g.Account == account }) {
		w.fire(surface.ReasonKicked)
	}
}

// surfaceRoomGone tells every watch of a room that it was deleted.
func (s *server) surfaceRoomGone(tenant, folded string) {
	for _, w := range s.watches.take(tenant, folded, func(surface.Grant) bool { return true }) {
		w.fire(surface.ReasonKicked)
	}
}

// surfaceRoomChanged tells every watch of a room that the room is no
// longer as it was when the tenant's rules allowed the grant: it was made
// public, or private. Whether screens may be shared in it now is the
// rules' to say, not this server's, so each grant is ended as one to ask
// for again: the client asks, the rules answer, and a share the room no
// longer allows is refused there.
func (s *server) surfaceRoomChanged(tenant, folded string) {
	for _, w := range s.watches.take(tenant, folded, func(surface.Grant) bool { return true }) {
		w.fire(surface.ReasonRenew)
	}
}

// surfaceFrame is deliver's look at a frame from another node, before it
// asks whether this node has the channel: a kick or an end in a room's log
// is news for a watch here even when no IRC connection here is in the room.
func (s *server) surfaceFrame(tenant string, fr *frame) {
	if fr.Kind != frameMsg {
		return
	}
	switch fr.Type {
	case typeKick:
		var k kickDoc
		if json.Unmarshal(fr.Data, &k) == nil && k.Account != "" {
			s.surfaceLeft(tenant, fr.Chan, k.Account)
		}
	case typeEnd:
		s.surfaceRoomGone(tenant, fr.Chan)
	case typeMode:
		var m modeDoc
		if json.Unmarshal(fr.Data, &m) == nil && (m.Mode == "+i" || m.Mode == "-i") {
			s.surfaceRoomChanged(tenant, fr.Chan)
		}
	}
}

// recheck reads each watched room's record and tells the watches whose
// account is no longer in it. It is the backstop: the relay between nodes
// may lose the frame that said so.
func (ws *surfaceWatches) recheck(s *server) {
	ws.mu.Lock()
	type room struct{ tenant, folded string }
	rooms := make([]room, 0, len(ws.rooms))
	whose := map[room][]string{} // the accounts its watches ask about
	for k, set := range ws.rooms {
		tenant, folded, _ := strings.Cut(k, "\x00")
		r := room{tenant, folded}
		rooms = append(rooms, r)
		for w := range set {
			whose[r] = append(whose[r], w.g.Account, w.g.Of)
		}
	}
	ws.mu.Unlock()
	for _, r := range rooms {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		doc, found, err := s.network(r.tenant).room(ctx, r.folded, whose[r]...)
		cancel()
		if err != nil {
			s.log.Warn("irc: rechecking a shared room", zap.String("err", err.Error()))
			continue
		}
		for _, w := range ws.take(r.tenant, r.folded, func(g surface.Grant) bool {
			if !found || doc.Gen != g.Gen || !doc.member(g.Account) {
				return true
			}
			return g.Verb == surface.VerbWatch && !doc.member(g.Of)
		}) {
			w.fire(surface.ReasonKicked)
		}
		// And a room that is no longer public or private as it was when a
		// grant was first watched: see surfaceRoomChanged.
		if found {
			for _, w := range ws.takeIf(r.tenant, r.folded, func(w *surfaceWatch) bool { return w.mode != "" && w.mode != doc.mode() }) {
				w.fire(surface.ReasonRenew)
			}
		}
	}
}

// recheckLoop rechecks while anything is watched, then stops.
func (ws *surfaceWatches) recheckLoop(s *server) {
	t := time.NewTicker(s.surfaceEvery())
	defer t.Stop()
	for range t.C {
		ws.mu.Lock()
		if len(ws.rooms) == 0 {
			ws.running = false
			ws.mu.Unlock()
			return
		}
		ws.mu.Unlock()
		ws.recheck(s)
	}
}

func (s *server) surfaceEvery() time.Duration {
	if s.cfg.surfaceRecheck > 0 {
		return s.cfg.surfaceRecheck
	}
	return surfaceRecheck
}
