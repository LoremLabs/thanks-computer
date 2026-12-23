package irc

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"go.uber.org/zap"
)

// Relay carries one node's IRC events to the other nodes serving the same
// networks: what was said (so their members hear it at once) and changes
// to the connections attached here (so they can derive who is present).
// It is a best-effort live tail. A frame it loses or reorders costs
// latency, not correctness: messages are recovered from the channel's log
// and presence from the node snapshots in KV (cluster.go).
//
// Open core defines the seam and ships no backend; a build with a message
// bus registers one (thanks-computer-service's NATS relay) and the node
// picks it with --irc-relay. Without one, a node is its own network, as in
// M0. Deliberately small: generalize when a second protocol needs it.
type Relay interface {
	// Publish sends one frame for tenant to the other nodes. It must not
	// block: drop rather than stall the connection that caused it.
	Publish(tenant string, frame []byte)
	// Close releases the bus connection.
	Close() error
}

// RelayConfig is what a backend is built with. Connection details (URL,
// credentials, subject prefix) are the backend's own env.
type RelayConfig struct {
	// Origin names this process on the bus: the backend tags what it
	// publishes with it and never delivers its own frames back.
	Origin string
	Logger *zap.Logger
	// Deliver hands over a frame another node published.
	Deliver func(tenant string, frame []byte)
	// Missed says frames may have been lost: the bus reconnected, or
	// dropped frames for this subscriber (a slow consumer). The node
	// re-reads what it may have missed.
	Missed func()
}

// RelayConstructor builds a Relay: connects and subscribes.
type RelayConstructor func(cfg RelayConfig) (Relay, error)

var relayRegistry = map[string]RelayConstructor{}

// RegisterRelay adds a named relay backend; called from a backend's init.
func RegisterRelay(name string, c RelayConstructor) { relayRegistry[name] = c }

// lookupRelay finds the named relay backend.
func lookupRelay(name string) (RelayConstructor, error) {
	c, ok := relayRegistry[name]
	if !ok {
		avail := make([]string, 0, len(relayRegistry))
		for k := range relayRegistry {
			avail = append(avail, k)
		}
		sort.Strings(avail)
		return nil, fmt.Errorf("irc: unknown --irc-relay %q (available: %v)", name, avail)
	}
	return c, nil
}

// frame is what crosses the relay, as JSON. Kind "msg" is one entry of a
// channel's log, and "dm" one of a conversation's; kind "conn" is the new
// state of one connection attached to the origin instance; kind "mark"
// is an account's new read marker.
type frame struct {
	Kind string `json:"k"`
	Inst string `json:"i"` // the origin instance

	// msg and dm
	Chan string          `json:"c,omitempty"` // msg: folded channel name
	Gen  int64           `json:"g,omitempty"`
	Seq  int64           `json:"s,omitempty"`
	At   time.Time       `json:"at,omitzero"` // also mark's timestamp
	Type string          `json:"t,omitempty"`
	Data json.RawMessage `json:"d,omitempty"` // a said, as logged

	// dm
	Conv  string   `json:"cv,omitempty"` // the conversation's id
	Peers []string `json:"p,omitempty"`  // its two accounts

	// mark and invite
	Acct   string `json:"ac,omitempty"`
	Target string `json:"tg,omitempty"` // a channel's name, or the other account
	By     string `json:"by,omitempty"` // invite: who invited Acct to Target

	// conn
	Ver  int64    `json:"v,omitempty"` // the instance's presence version for this tenant
	Conn *connDoc `json:"cn,omitempty"`
	Gone bool     `json:"gone,omitempty"` // the connection ended
	Why  string   `json:"why,omitempty"`  // a PART or QUIT reason
	Kick bool     `json:"kk,omitempty"`   // taken out of a room, which its log says

	// card: a screen's card (surface_self.go), for the machine Target
	Card string `json:"cd,omitempty"`
}

const (
	frameMsg    = "msg"
	frameDM     = "dm"
	frameMark   = "mark"
	frameInvite = "invite" // an invitation to a private room, for the invitee's connections
	// framePeople says Acct made Target, a nick, Type: STAR, MUTE or CLEAR
	// (people.go).
	framePeople = "people"
	// frameSurface says Acct began sharing a screen with the room Chan,
	// generation Gen, or (Gone) stopped: for the room's members here.
	frameSurface = "surface"
	// frameCard is the card Card, for the machine Target, of the screen
	// Acct shares with itself as Chan ("@" and its id): for Acct's
	// connections here.
	frameCard = "card"
	// frameDevice is the device Target removed from the account Acct, by
	// its device By (none: ""), at At (device.go).
	frameDevice = "device"
	frameConn   = "conn"
	// frameSync asks the other nodes to read the sender's snapshot again:
	// it is back after its lease ran out, and they may have dropped it.
	frameSync = "sync"
)

// connDoc is one connection as other nodes see it: whose it is and which
// channels (folded names) it is in. It is all a node says about its
// connections, in a frame or a snapshot.
type connDoc struct {
	ID       string   `json:"id"`
	Account  string   `json:"a"`
	Channels []string `json:"ch,omitempty"`
}
