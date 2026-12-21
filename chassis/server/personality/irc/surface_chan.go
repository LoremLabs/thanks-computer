package irc

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/surface"
)

// Sharing a screen in one of the network's own channels: one that is no
// room, which anyone the tenant's rules let in may join (#lobby). It is
// asked for and told as a room's is (surface.go), by the channel's name:
//
//	SURFACE SHARE #lobby
//	SURFACE WATCH #lobby nick
//	SURFACE LIST #lobby
//
// by a connection that has joined the channel, and with the rules' allow,
// which are asked with room false and how many are sharing there now
// (sharers), so that they can say which channels, and how many at once.
//
// A channel has no record of who is in it, which is what a room's share
// rests on. So nothing here is a matter of membership. Whoever may join
// the channel may share and watch there, for as long as a grant lasts
// (Limits.MaxAge) and no longer without asking again; nobody is removed
// from it, so there is nothing to watch for; and who is sharing there is
// kept in a record of its own, since there is no list of members to ask
// the hub about one by one.
//
// The ticket names the room "+" and the channel's folded name, which no
// room can be called and no account's own share is ("@"), so the hub,
// which never reads a room's name, carries the share as it does any
// other, and everything that is told a grant's room knows which kind it
// is.

// chanMark begins the room of a share in one of the network's channels.
const chanMark = "+"

func chanRoom(folded string) string { return chanMark + folded }

// isChanRoom reports whether a grant's room is one of the network's
// channels, and not a room: no room's name starts so.
func isChanRoom(room string) bool { return strings.HasPrefix(room, chanMark) }

// openChannel is the channel named, if the connection is in it and it is
// one of the network's own: not a room.
func (c *client) openChannel(name string) *channel {
	if !validChannel(name) {
		return nil
	}
	ch, _ := c.joined(name)
	if ch == nil || ch.room {
		return nil
	}
	return ch
}

// surfaceChan is SURFACE SHARE and SURFACE WATCH in one of the network's
// channels, ch, which the connection is in.
func (c *client) surfaceChan(verb string, ch *channel, nick string) error {
	hub := c.srv.surf
	ch.mu.Lock()
	name, gen := ch.name, ch.gen
	ch.mu.Unlock()
	room := chanRoom(ch.folded)
	if verb == "SHARE" && hub.Spent(c.net.tenant, c.account) {
		c.fail("SURFACE", "ALLOWANCE", verb, name, "You've shared as much as an account can in a day; try again tomorrow")
		return nil
	}
	busy := func() { c.fail("SURFACE", "TEMPORARILY_UNAVAILABLE", verb, name, "Nothing changed; try again") }
	grant := surfaceTicket{Room: room, Gen: gen, Account: c.account, Verb: surface.VerbShare}
	of := c.account
	sharing := false
	if verb == "WATCH" {
		of = fold(strings.TrimPrefix(nick, "@"))
		if !validNick(of) || of == c.account {
			c.fail("SURFACE", "INVALID_PARAMS", verb, "Whose screen?")
			return nil
		}
		var err error
		if sharing, err = hub.Sharing(c.ctx, c.net.tenant, room, gen, of); err != nil {
			c.log.Warn("irc: reading a share", zap.String("err", err.Error()))
			busy()
			return nil
		}
		grant.Verb, grant.Of = surface.VerbWatch, of
	}
	// How many others are sharing there now, for the rules to say how
	// many may at once: sharing again takes the place of one's own.
	on, err := c.chanSharing(ch.folded, gen)
	if err != nil {
		c.log.Warn("irc: reading a channel's shares", zap.String("err", err.Error()))
		busy()
		return nil
	}
	sharers := 0
	for _, a := range on {
		if a != c.account {
			sharers++
		}
	}
	facts := map[string]any{
		"cmd": "SURFACE", "verb": grant.Verb, "channel": name, "room": false, "private": false,
		"owner": false, "target": of, "account": c.account, "nick": c.account, "sharers": sharers,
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
		c.fail("SURFACE", "NOT_ALLOWED", verb, name, "You can't do that here"+v.reasonSuffix())
		return nil
	}
	if verb == "WATCH" && !sharing {
		c.fail("SURFACE", "NOT_SHARING", verb, name, of, "They aren't sharing a screen here")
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
	c.send(nil, c.host, "SURFACE", "TICKET", name, grant.Verb, of, token,
		strconv.Itoa(int(surfaceTicketTTL/time.Second)))
	return nil
}

// chanSharesDoc is the record of who is sharing a screen in one of the
// network's channels, with when each began (Unix seconds). It is what LIST
// reads, and what the rules are told how many of are sharing. An entry is
// only a hint: the hub's directory is asked about each before it is told
// of or counted, and one that is gone is dropped (chanSharing).
type chanSharesDoc struct {
	Accounts map[string]int64 `json:"accounts,omitempty"`
}

func chanSharesKey(folded string) string { return "surface-chan." + folded }

// chanShares reads a channel's record.
func (s *server) chanShares(ctx context.Context, tenant, folded string) (chanSharesDoc, error) {
	var d chanSharesDoc
	raw, found, err := s.kv.Get(ctx, tenant, clusterNS, chanSharesKey(folded))
	if err != nil {
		return d, err
	}
	if found {
		_ = json.Unmarshal(raw, &d)
	}
	return d, nil
}

// editChanShares changes a channel's record by compare-and-swap: edit
// reports whether it changed anything.
func (s *server) editChanShares(ctx context.Context, tenant, folded string, edit func(*chanSharesDoc) bool) error {
	key := chanSharesKey(folded)
	for range 5 {
		raw, found, err := s.kv.Get(ctx, tenant, clusterNS, key)
		if err != nil {
			return err
		}
		var d chanSharesDoc
		if found {
			_ = json.Unmarshal(raw, &d)
		}
		if d.Accounts == nil {
			d.Accounts = map[string]int64{}
		}
		if !edit(&d) {
			return nil
		}
		b, _ := json.Marshal(d)
		var old []byte
		if found {
			old = raw
		}
		swapped, _, err := s.kv.CAS(ctx, tenant, clusterNS, key, !found, old, b, selfSharesTTL)
		if err != nil {
			return err
		}
		if swapped {
			return nil
		}
	}
	return nil // someone else keeps changing it: LIST makes up for a miss
}

// chanShared is Shared, of a share in one of the network's channels: the
// connections in the channel are told, here and on the other nodes, and
// the record LIST reads is kept. It must not block, so the record is
// written on a goroutine of its own.
func (g surfaceGrants) chanShared(grant surface.Grant, on bool) {
	s := g.s
	folded := strings.TrimPrefix(grant.Room, chanMark)
	if n := s.existing(grant.Tenant); n != nil {
		n.surfaceChanShared(folded, grant.Gen, grant.Account, on)
	}
	if cl := s.cl; cl != nil {
		b, _ := json.Marshal(frame{Kind: frameSurface, Inst: cl.inst, Chan: grant.Room, Gen: grant.Gen, Acct: grant.Account, Gone: !on})
		cl.relay.Publish(grant.Tenant, b)
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		at := s.now().Unix()
		// Begun again by the time this ending is written (a share that was
		// replaced, or whose connection was made again): these two writes
		// may be made in either order, so the entry stays for the share
		// that is up.
		again := false
		if !on && s.surf != nil {
			again, _ = s.surf.Sharing(ctx, grant.Tenant, grant.Room, grant.Gen, grant.Account)
		}
		err := s.editChanShares(ctx, grant.Tenant, folded, func(d *chanSharesDoc) bool {
			_, had := d.Accounts[grant.Account]
			switch {
			case on && !had:
				d.Accounts[grant.Account] = at
			case !on && !again && had:
				delete(d.Accounts, grant.Account)
			default:
				return false
			}
			return true
		})
		if err != nil {
			s.log.Warn("irc: keeping a channel's shares", zap.String("err", err.Error()))
		}
	}()
}

// surfaceChanShared tells the connections here that are in the channel
// folded, one of the network's own and that generation of it, that
// account began sharing a screen there, or stopped.
func (n *network) surfaceChanShared(folded string, gen int64, account string, on bool) {
	n.mu.Lock()
	ch := n.channels[folded]
	n.mu.Unlock()
	if ch == nil || ch.room {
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

// chanSharing is who is sharing a screen in the channel folded now, in
// order: those its record names that the hub says are. Those it names
// that aren't any more (a share whose end was written before its
// beginning, or whose node went away) are dropped from it, a moment
// later, unless one has begun again since it was asked about.
func (c *client) chanSharing(folded string, gen int64) ([]string, error) {
	hub, s, tenant := c.srv.surf, c.srv, c.net.tenant
	d, err := s.chanShares(c.ctx, tenant, folded)
	if err != nil {
		return nil, err
	}
	accounts := make([]string, 0, len(d.Accounts))
	for a := range d.Accounts {
		accounts = append(accounts, a)
	}
	sort.Strings(accounts)
	var on, gone []string
	for _, a := range accounts {
		is, err := hub.Sharing(c.ctx, tenant, chanRoom(folded), gen, a)
		if err != nil {
			return nil, err
		}
		if is {
			on = append(on, a)
		} else {
			gone = append(gone, a)
		}
	}
	if len(gone) > 0 {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var still []string
			for _, a := range gone {
				if is, err := hub.Sharing(ctx, tenant, chanRoom(folded), gen, a); err == nil && !is {
					still = append(still, a)
				}
			}
			_ = s.editChanShares(ctx, tenant, folded, func(d *chanSharesDoc) bool {
				changed := false
				for _, a := range still {
					if _, had := d.Accounts[a]; had {
						delete(d.Accounts, a)
						changed = true
					}
				}
				return changed
			})
		}()
	}
	return on, nil
}

// surfaceChanList is SURFACE LIST for one of the network's channels, ch,
// which the connection is in: who is sharing a screen there now.
func (c *client) surfaceChanList(ch *channel) error {
	ch.mu.Lock()
	name, gen := ch.name, ch.gen
	ch.mu.Unlock()
	on, err := c.chanSharing(ch.folded, gen)
	if err != nil {
		c.log.Warn("irc: reading a channel's shares", zap.String("err", err.Error()))
		c.fail("SURFACE", "TEMPORARILY_UNAVAILABLE", "LIST", name, "Try again")
		return nil
	}
	for _, a := range on {
		c.send(nil, c.host, "SURFACE", "SHARING", name, a)
	}
	c.send(nil, c.host, "SURFACE", "END", name)
	return nil
}
