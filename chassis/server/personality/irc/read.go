package irc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/ergochat/irc-go/ircmsg"
	"go.uber.org/zap"
)

// Read markers (IRCv3 draft/read-marker): MARKREAD.
//
// An account's marker for a target is the time of the last message it
// has read there. A target is a channel, or another account (their
// conversation). Markers are kept in the tenant's KV (irc.read
// <account>.<id>, where id is the channel's or the conversation's), so
// every connection of the account shares them, on any node and from any
// client. A marker only moves forward. When it moves, the account's
// connections here hear about it, and so do the other nodes'.
const nsRead = "irc.read"

type readDoc struct {
	At time.Time `json:"at"`
	Ms int64     `json:"ms"` // At in Unix milliseconds, for rules to compare (NOTIFY's at_ms)
}

func readKey(account, id string) string { return account + "." + id }

// markParam is a marker as MARKREAD carries it: "*" when there is none.
func markParam(at time.Time) string {
	if at.IsZero() {
		return "*"
	}
	return "timestamp=" + at.UTC().Format("2006-01-02T15:04:05.000Z")
}

// readMark is an account's marker for id: the zero time when it has none.
func (s *server) readMark(ctx context.Context, tenant, account, id string) (time.Time, error) {
	raw, found, err := s.kv.Get(ctx, tenant, nsRead, readKey(account, id))
	if err != nil || !found {
		return time.Time{}, err
	}
	var d readDoc
	if err := json.Unmarshal(raw, &d); err != nil {
		return time.Time{}, errors.New("irc: a read marker is unreadable")
	}
	return d.At, nil
}

// advanceMark moves a marker to at, if that is later. It returns the
// marker as it now stands, and whether it moved.
func (s *server) advanceMark(ctx context.Context, tenant, account, id string, at time.Time) (time.Time, bool, error) {
	key := readKey(account, id)
	at = at.UTC().Truncate(time.Millisecond)
	for range 5 {
		raw, found, err := s.kv.Get(ctx, tenant, nsRead, key)
		if err != nil {
			return time.Time{}, false, err
		}
		var cur readDoc
		readable := found && json.Unmarshal(raw, &cur) == nil // an unreadable one is replaced
		if readable && !at.After(cur.At) {
			return cur.At, false, nil
		}
		next, _ := json.Marshal(readDoc{At: at, Ms: at.UnixMilli()})
		swapped, _, err := s.kv.CAS(ctx, tenant, nsRead, key, !found, raw, next, 0)
		if err != nil {
			return time.Time{}, false, err
		}
		if swapped {
			return at, true, nil
		}
	}
	return time.Time{}, false, errors.New("irc: a read marker kept changing")
}

// markTarget resolves a MARKREAD target: a channel this connection is
// in, or another account. For a set (set), the account must be one the
// connection's account has a conversation with, so that markers can't be
// written for anything else.
func (c *client) markTarget(target string, set bool) (id, name string, ok bool, err error) {
	if strings.HasPrefix(target, "#") {
		ch, _ := c.joined(target)
		if ch == nil {
			return "", "", false, nil
		}
		return ch.chanID, ch.name, true, nil
	}
	if !validNick(target) {
		return "", "", false, nil
	}
	peer := fold(target)
	if peer == c.account {
		return "", "", false, nil
	}
	if set {
		exists, first, err := c.net.knows(c.ctx, c.account, peer)
		if err != nil || !exists || first {
			return "", "", false, err
		}
	}
	return convoID(c.account, peer), peer, true, nil
}

// markreadCmd is MARKREAD <target> [timestamp=…]: with a timestamp, a
// set (the marker moves only forward, and the reply is where it stands);
// without one, a read.
func (c *client) markreadCmd(m ircmsg.Message) {
	if len(m.Params) < 1 || m.Params[0] == "" {
		c.fail("MARKREAD", "NEED_MORE_PARAMS", "Missing parameters")
		return
	}
	target := m.Params[0]
	set := len(m.Params) > 1
	var at time.Time
	if set {
		ts, ok := strings.CutPrefix(m.Params[1], "timestamp=")
		t, err := time.Parse(time.RFC3339Nano, ts)
		if !ok || err != nil {
			c.fail("MARKREAD", "INVALID_PARAMS", m.Params[1], "Invalid parameters")
			return
		}
		at = t
	}
	id, name, ok, err := c.markTarget(target, set)
	if err != nil {
		c.log.Warn("irc: checking a read marker's target", zap.String("err", err.Error()))
		c.fail("MARKREAD", "INTERNAL_ERROR", target, "The read timestamp could not be set")
		return
	}
	if !ok {
		c.fail("MARKREAD", "INVALID_PARAMS", target, "Invalid parameters")
		return
	}
	if !set {
		cur, err := c.srv.readMark(c.ctx, c.rc.Tenant, c.account, id)
		if err != nil {
			c.log.Warn("irc: reading a read marker", zap.String("err", err.Error()))
			c.fail("MARKREAD", "INTERNAL_ERROR", target, "The read timestamp could not be read")
			return
		}
		c.send(nil, c.host, "MARKREAD", name, markParam(cur))
		return
	}
	cur, moved, err := c.srv.advanceMark(c.ctx, c.rc.Tenant, c.account, id, at)
	if err != nil {
		c.log.Warn("irc: writing a read marker", zap.String("err", err.Error()))
		c.fail("MARKREAD", "INTERNAL_ERROR", target, "The read timestamp could not be set")
		return
	}
	c.rc.AddFuel(1)
	if !moved {
		c.send(nil, c.host, "MARKREAD", name, markParam(cur))
		return
	}
	c.net.marked(c.account, name, cur)
	c.net.publishMark(c.account, name, cur)
}

// marked tells an account's connections here that one of its markers
// moved: those that asked for read markers.
func (n *network) marked(account, target string, at time.Time) {
	for _, m := range n.clientsOf(account) {
		if m.has(capReadMarker) {
			m.send(nil, m.host, "MARKREAD", target, markParam(at))
		}
	}
}

// publishMark tells the other nodes an account's marker moved.
func (n *network) publishMark(account, target string, at time.Time) {
	cl := n.srv.cl
	if cl == nil {
		return
	}
	b, _ := json.Marshal(frame{Kind: frameMark, Inst: cl.inst, Acct: account, Target: target, At: at})
	cl.relay.Publish(n.tenant, b)
}

// invited tells an account's connections here that by invited it to a
// room: those that haven't muted by (people.go).
func (n *network) invited(by, account, room string) {
	for _, m := range n.clientsOf(account) {
		if m.mutes(by) {
			continue
		}
		m.sendFrom(by, "INVITE", account, room)
	}
}

// publishInvite tells the other nodes of an invitation, for the
// invitee's connections there. If the frame is lost, the invitation is
// still in ROOM LIST.
func (n *network) publishInvite(by, account, room string) {
	cl := n.srv.cl
	if cl == nil {
		return
	}
	b, _ := json.Marshal(frame{Kind: frameInvite, Inst: cl.inst, Acct: account, Target: room, By: by})
	cl.relay.Publish(n.tenant, b)
}
