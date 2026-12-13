// Package surface relays a shared screen: one WebSocket session publishes
// frames, and others, who were each granted it, receive them.
//
// It is the chassis's "attached transport" model (see
// docs/advanced/protocols/websocket.md) with many receivers instead of one
// resource: a session is granted its end of a share once, in a run of the
// stack, and from then on its frames move with no run, nothing stored and
// nothing traced. The hub never looks inside a frame. What it knows is
// who is sending, who is receiving, and how much.
//
// Who may publish or watch is not decided here. A Grants (the IRC
// personality's: a member of a room, allowed by the tenant's rules) says
// so, once, by redeeming a ticket, and says when that stops being true.
package surface

import (
	"context"
	"errors"
)

// The two ends of a share.
const (
	VerbShare = "share"
	VerbWatch = "watch"
)

// Grant is permission for one account to publish a share to a room, or to
// watch the one that Of publishes there. Gen pins it to the room as it
// was: a room deleted and made again under the same name is another room.
type Grant struct {
	Tenant  string
	Room    string // the room's name, folded
	Gen     int64
	Account string // who was granted
	Verb    string // VerbShare or VerbWatch
	Of      string // VerbWatch: whose share
}

// Grants decides who may publish and watch. The IRC personality provides
// it; without one, nothing is granted.
type Grants interface {
	// Redeem spends a ticket and returns what it granted. A ticket is
	// good once, for a short time, and only while its account is still a
	// member of its room.
	Redeem(ctx context.Context, tenant, token string) (Grant, error)
	// Watch calls gone, once, from a goroutine of its own, when g's
	// account stops being a member of g's room: at once if it already
	// has. stop ends the watch; gone is not called after it returns.
	Watch(ctx context.Context, g Grant, gone func(reason string)) (stop func(), err error)
	// Shared is told that g's account began publishing to g's room on
	// this node (on), or stopped, however that came about: so that the
	// room can be told. A share replaced by another of the same account
	// has not stopped. It must not block.
	Shared(g Grant, on bool)
}

// Why a share or a watcher's part in one ended, as the client is told in
// its exit frame.
const (
	ReasonEnded     = "ended"    // the publisher stopped
	ReasonKicked    = "kicked"   // no longer a member of the room
	ReasonReplaced  = "replaced" // the account started another share to the room
	ReasonLost      = "lost"     // the publisher's node went away
	ReasonTooFast   = "too fast" // the publisher sent more than it may
	ReasonTooLarge  = "frame too large"
	ReasonFull      = "full"      // the share has all the watchers it may
	ReasonAllowance = "allowance" // the account has published as much as it may today
	// ReasonRenew is what a Grants gives when a grant should be asked for
	// again and not just ended: the room changed in a way that may change
	// the answer. It is the hub's too, for a grant that has run its time.
	// No client is told it: a publisher's share ends as ReasonEnded and a
	// watcher's part as ReasonLost, which are the two a client answers by
	// asking for a ticket again. Whoever gives tickets then decides.
	ReasonRenew    = "renew"
	ReasonUpgrade  = "upgrade"   // a sealed share, and a watcher too old to be given its key
	ReasonBadFrame = "bad frame" // the publisher sent what isn't a frame of its share
)

// Errors a hub returns to the op that asked.
var (
	ErrNoGrants   = errors.New("surface: nothing here grants shares")
	ErrNotSharing = errors.New("surface: that account is not sharing to that room")
	ErrFull       = errors.New("surface: that share has all the watchers it may")
	ErrTooMany    = errors.New("surface: that account is sharing as much as it may")
	ErrNoGrant    = errors.New("surface: this session was granted nothing")
	ErrAllowance  = errors.New("surface: that account has published as much as it may today")
	ErrBusy       = errors.New("surface: too many sessions are waiting to attach")
	ErrClosed     = errors.New("surface: closed")
)
