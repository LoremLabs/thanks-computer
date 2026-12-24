package irc

import (
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/loremlabs/thanks-computer/chassis/notebook"
)

// Each channel's log is a notebook: its order (an append's seq is the
// channel's next number, gapless, the same on every node) and its history
// (CHATHISTORY reads it back). The namespace is the chassis's own, which
// the author ops refuse, so no rule can append to a channel's log or
// delete it — a delete starts a new generation, and every msgid would go
// stale.
const historyNS = "_txc.irc"

// Entry types, and what they become on the wire.
const (
	typePrivmsg = "privmsg"
	typeNotice  = "notice"
	typeTopic   = "topic" // a topicDoc; not played back as history (yet)
	typeKick    = "kick"  // a room's kickDoc: someone removed, or leaving
	typeEnd     = "end"   // a room's endDoc: it was deleted
	typeMode    = "mode"  // a room's modeDoc: made public or private, or a ban
	typeAdd     = "add"   // a group's addDoc: someone added
	// A deleted message (redact.go): what is left of it, where it stood,
	// and the entry that says so to those who were sent it.
	typeRedacted = "redacted" // a tombDoc
	typeRedact   = "redact"   // a redactDoc
	// A link's preview (unfurl.go): an unfurlDoc, naming its message.
	typeUnfurl = "unfurl"
	// What a deleted message's preview is rewritten as: a goneDoc, its
	// link and page gone with the message's text.
	typeUnfurlGone = "unfurl-gone"
	// A reaction to a message, or one taken back (react.go): a reactDoc.
	typeReact = "react"
)

// chanRef is the notebook of channel id in tenant.
func chanRef(tenant, id string) notebook.Ref {
	return notebook.Ref{Tenant: tenant, Namespace: historyNS, Name: "chan/" + id}
}

// dmRef is the notebook of conversation id (dm.go) in tenant.
func dmRef(tenant, id string) notebook.Ref {
	return notebook.Ref{Tenant: tenant, Namespace: historyNS, Name: "dm/" + id}
}

// said is one message as the log keeps it.
type said struct {
	Nick    string `json:"nick"`
	Account string `json:"account"`
	Text    string `json:"text"`
	// Conn is the sending connection, so that it hears its own message
	// only when it asked to (echo-message), wherever it is delivered from.
	Conn string `json:"conn,omitempty"`
	// To is a direct message's recipient: the PRIVMSG's target, for
	// both of the conversation's accounts. Empty in a channel's log.
	To string `json:"to,omitempty"`
}

// msgid names an entry for good: the channel, the notebook's generation
// and the seq. The store can't look an entry up by object_key, so the id
// carries what a read needs.
func msgid(id string, gen, seq int64) string {
	return id + "-" + strconv.FormatInt(gen, 36) + "-" + strconv.FormatInt(seq, 36)
}

// parseMsgid is msgid's inverse; ok is false for anything else.
func parseMsgid(s string) (id string, gen, seq int64, ok bool) {
	parts := strings.Split(s, "-")
	if len(parts) != 3 {
		return "", 0, 0, false
	}
	gen, err1 := strconv.ParseInt(parts[1], 36, 64)
	seq, err2 := strconv.ParseInt(parts[2], 36, 64)
	if err1 != nil || err2 != nil || gen <= 0 || seq <= 0 {
		return "", 0, 0, false
	}
	return parts[0], gen, seq, true
}

// objectKey makes a retried append idempotent: one per message.
func objectKey() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
