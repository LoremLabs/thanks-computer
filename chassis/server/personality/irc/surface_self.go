package irc

import (
	"context"
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/surface"
)

// Sharing a screen with yourself: with your account's other connections,
// and nobody else. It is asked for like a room's (surface.go), with "@"
// where the room would be, and an id the client made for that screen:
//
//	SURFACE SHARE @ id      publish this screen to your own account
//	SURFACE WATCH @ id      watch the one your account publishes as id
//	SURFACE LIST @          which your account is publishing now
//
// answered, and told, the same way, to this account's connections only:
//
//	SURFACE TICKET @ share|watch id token seconds
//	SURFACE SHARING @ id
//	SURFACE STOPPED @ id
//	SURFACE END @
//
// There is no room: the ticket names the room "@" + id, which no room
// can be called, so the hub (which never reads a room's name) carries
// the share as it does any other, and one account can have several. The
// only member is the account itself, so there is nobody to be removed
// and nothing to watch for, and a ticket to watch is given to that
// account and no other.
//
// What that proves is that a connection is signed in as the account. It
// doesn't prove which of the account's machines it is, and this server
// could be wrong, or lied to. Which connections are given the screen's
// key is decided at the other end, by the one sharing, from keys the
// server never holds; here the frames are carried sealed, as ever.
//
// It is off unless the node says so (--surface-self) and the tenant's
// rules allow a SURFACE asked with self set.

// selfMark is what stands where a room's name would: your own account.
const selfMark = "@"

// surfaceSelfID is an id a client gives one of its screens: two runs of
// 16 hex digits. The server gives it no meaning.
var surfaceSelfID = regexp.MustCompile(`^[0-9a-f]{16}-[0-9a-f]{16}$`)

func selfRoom(id string) string { return selfMark + id }

// isSelfRoom reports whether a grant's room is an account's own, and not
// a room: no room's name starts so.
func isSelfRoom(room string) bool { return strings.HasPrefix(room, selfMark) }

// surfaceSelf is SURFACE SHARE @ id and SURFACE WATCH @ id.
func (c *client) surfaceSelf(verb, id string) error {
	hub := c.srv.surf
	if !hub.Self() {
		c.fail("SURFACE", "UNAVAILABLE", verb, "Screens can't be shared with your own account on this server")
		return nil
	}
	if !surfaceSelfID.MatchString(id) {
		c.fail("SURFACE", "INVALID_PARAMS", verb, "Which screen?")
		return nil
	}
	if verb == "SHARE" && hub.Spent(c.net.tenant, c.account) {
		c.fail("SURFACE", "ALLOWANCE", verb, selfMark, "You've shared as much as an account can in a day; try again tomorrow")
		return nil
	}
	busy := func() { c.fail("SURFACE", "TEMPORARILY_UNAVAILABLE", verb, selfMark, "Nothing changed; try again") }
	grant := surfaceTicket{Room: selfRoom(id), Account: c.account, Verb: surface.VerbShare}
	sharing := false
	if verb == "WATCH" {
		var err error
		if sharing, err = hub.Sharing(c.ctx, c.net.tenant, grant.Room, 0, c.account); err != nil {
			c.log.Warn("irc: reading a share", zap.String("err", err.Error()))
			busy()
			return nil
		}
		grant.Verb, grant.Of = surface.VerbWatch, c.account
	}
	// No "private": a set of rules written before this, which allows
	// screens in private rooms and refuses the rest, refuses this.
	facts := map[string]any{
		"cmd": "SURFACE", "verb": grant.Verb, "self": true, "room": false, "channel": selfMark,
		"target": c.account, "account": c.account, "nick": c.account,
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
		c.fail("SURFACE", "NOT_ALLOWED", verb, selfMark, "You can't share a screen with your own account here"+v.reasonSuffix())
		return nil
	}
	if verb == "WATCH" && !sharing {
		c.fail("SURFACE", "NOT_SHARING", verb, selfMark, id, "That screen isn't shared")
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
	c.send(nil, c.host, "SURFACE", "TICKET", selfMark, grant.Verb, id, token,
		strconv.Itoa(int(surfaceTicketTTL/time.Second)))
	return nil
}

// selfShares is the record of the screens an account shares with itself,
// by id, with when each began (Unix seconds). It is what LIST @ reads:
// the hub's directory says whether one share is up, and can't be asked
// which there are. An entry is only a hint. The directory is asked about
// each before it is told of, and one that is gone is dropped.
type selfShares struct {
	IDs map[string]int64 `json:"ids,omitempty"`
}

// selfSharesTTL is how long the record outlives its last change. Longer
// than any share can last unrenewed, so it is there while one is.
const selfSharesTTL = 7 * 24 * time.Hour

func selfSharesKey(account string) string { return "surface-self." + account }

// editSelfShares changes an account's record by compare-and-swap.
func (s *server) editSelfShares(ctx context.Context, tenant, account string, edit func(map[string]int64) bool) error {
	key := selfSharesKey(account)
	for range 5 {
		raw, found, err := s.kv.Get(ctx, tenant, clusterNS, key)
		if err != nil {
			return err
		}
		var d selfShares
		if found {
			_ = json.Unmarshal(raw, &d)
		}
		if d.IDs == nil {
			d.IDs = map[string]int64{}
		}
		if !edit(d.IDs) {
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

// selfShared is Shared, of a share with one's own account: the account's
// connections are told, here and on the other nodes, and the record LIST
// reads is kept. It must not block, so the record is written on a
// goroutine of its own.
func (g surfaceGrants) selfShared(grant surface.Grant, on bool) {
	s := g.s
	id := strings.TrimPrefix(grant.Room, selfMark)
	if n := s.existing(grant.Tenant); n != nil {
		n.surfaceSelfShared(grant.Account, id, on)
	}
	if cl := s.cl; cl != nil {
		b, _ := json.Marshal(frame{Kind: frameSurface, Inst: cl.inst, Chan: grant.Room, Acct: grant.Account, Gone: !on})
		cl.relay.Publish(grant.Tenant, b)
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		at := s.now().Unix()
		err := s.editSelfShares(ctx, grant.Tenant, grant.Account, func(ids map[string]int64) bool {
			_, had := ids[id]
			switch {
			case on && !had:
				ids[id] = at
			case !on && had:
				delete(ids, id)
			default:
				return false
			}
			return true
		})
		if err != nil {
			s.log.Warn("irc: keeping an account's own shares", zap.String("err", err.Error()))
		}
	}()
}

// surfaceSelfShared tells account's connections here that it began
// sharing the screen id with itself, or stopped.
func (n *network) surfaceSelfShared(account, id string, on bool) {
	what := "STOPPED"
	if on {
		what = "SHARING"
	}
	for _, c := range n.clientsOf(account) {
		c.send(nil, c.host, "SURFACE", what, selfMark, id)
	}
}

// surfaceSelfList is SURFACE LIST @: the screens this account is sharing
// with itself now, oldest first.
func (c *client) surfaceSelfList() error {
	hub := c.srv.surf
	if !hub.Self() {
		c.fail("SURFACE", "UNAVAILABLE", "LIST", "Screens can't be shared with your own account on this server")
		return nil
	}
	raw, found, err := c.srv.kv.Get(c.ctx, c.net.tenant, clusterNS, selfSharesKey(c.account))
	if err != nil {
		c.log.Warn("irc: reading an account's own shares", zap.String("err", err.Error()))
		c.fail("SURFACE", "TEMPORARILY_UNAVAILABLE", "LIST", selfMark, "Try again")
		return nil
	}
	var d selfShares
	if found {
		_ = json.Unmarshal(raw, &d)
	}
	ids := make([]string, 0, len(d.IDs))
	for id := range d.IDs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if d.IDs[ids[i]] != d.IDs[ids[j]] {
			return d.IDs[ids[i]] < d.IDs[ids[j]]
		}
		return ids[i] < ids[j]
	})
	var gone []string
	for _, id := range ids {
		on, err := hub.Sharing(c.ctx, c.net.tenant, selfRoom(id), 0, c.account)
		if err != nil {
			c.log.Warn("irc: reading a share", zap.String("err", err.Error()))
			c.fail("SURFACE", "TEMPORARILY_UNAVAILABLE", "LIST", selfMark, "Try again")
			return nil
		}
		if on {
			c.send(nil, c.host, "SURFACE", "SHARING", selfMark, id)
		} else {
			gone = append(gone, id)
		}
	}
	c.send(nil, c.host, "SURFACE", "END", selfMark)
	if len(gone) > 0 {
		// Ended with nobody to say so: their node went. Dropped, unless
		// one has begun again since it was read.
		began := d.IDs
		_ = c.srv.editSelfShares(c.ctx, c.net.tenant, c.account, func(ids map[string]int64) bool {
			changed := false
			for _, id := range gone {
				if at, had := ids[id]; had && at == began[id] {
					delete(ids, id)
					changed = true
				}
			}
			return changed
		})
	}
	return nil
}
