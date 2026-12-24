package irc

import (
	"encoding/json"
	"errors"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ergochat/irc-go/ircmsg"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/notebook"
)

// Reacting to a message (IRCv3's client tags): TAGMSG <target>, tagged
// +draft/reply with the message's msgid and +draft/react with the
// reaction, or +draft/unreact to take one back; with the stack's allow.
//
// A reaction is one entry appended to the message's log, typeReact,
// naming the message's seq. It is delivered in log order like anything
// else, on every node, and a node that lost its frame reads it back; and
// history plays it back after its message. Taking one back is another
// entry, Off: the log keeps both, and a client keeps each account's
// latest for each reaction. No object key: given, taken back and given
// again is three entries, each told.
//
// The entry has no "to" (redact.go): a node from before this passes it
// over.
//
// No other client tag is passed on (CLIENTTAGDENY), and a TAGMSG with
// none of these is let go without an answer.

const (
	tagReply   = "+draft/reply"
	tagReact   = "+draft/react"
	tagUnreact = "+draft/unreact"
)

// clientTagDeny says, in 005, which client tags are passed on: a
// reaction's, and nothing else.
const clientTagDeny = "CLIENTTAGDENY=*,-draft/react,-draft/unreact,-draft/reply"

// reactLen is the most bytes a reaction is: an emoji, with its joiners
// and modifiers, or a short word.
const reactLen = 32

// reactDoc is a typeReact entry: Account reacted to the message at Seq
// with React, or took that back (Off).
type reactDoc struct {
	Seq     int64  `json:"seq"`
	Account string `json:"account"`
	React   string `json:"react"`
	Off     bool   `json:"off,omitempty"`
	// Conn is the reacting connection, which hears its own reaction only
	// with echo-message, as said.Conn.
	Conn string `json:"conn,omitempty"`
}

// validReact reports whether r can be a reaction: short, UTF-8, and no
// space or control character in it. What it means is the clients'.
func validReact(r string) bool {
	if r == "" || len(r) > reactLen || !utf8.ValidString(r) {
		return false
	}
	for _, c := range r {
		if unicode.IsSpace(c) || unicode.IsControl(c) {
			return false
		}
	}
	return true
}

// tagmsgCmd is TAGMSG <target>: a reaction to a message in a channel the
// connection is in, or in its conversation with a nick.
func (c *client) tagmsgCmd(m ircmsg.Message) error {
	if !c.has(capMessageTags) {
		c.numeric("421", m.Command, "Unknown command")
		return nil
	}
	if len(m.Params) < 1 {
		c.numeric("461", "TAGMSG", "Not enough parameters")
		return nil
	}
	hasReply, mid := m.GetTag(tagReply)
	hasReact, react := m.GetTag(tagReact)
	hasUnreact, unreact := m.GetTag(tagUnreact)
	if !hasReply || hasReact == hasUnreact {
		return nil // nothing passed on here: a typing notice, or a muddle
	}
	off := hasUnreact
	if off {
		react = unreact
	}
	target := m.Params[0]
	if !validReact(react) {
		c.fail("TAGMSG", "INVALID_REACTION", target, mid, "That can't be a reaction")
		return nil
	}
	unknown := func() error {
		c.fail("TAGMSG", "UNKNOWN_MSGID", target, mid, "No such message")
		return nil
	}
	unavailable := func() error {
		c.fail("TAGMSG", "TEMPORARILY_UNAVAILABLE", target, mid, "Not sent; try again")
		return nil
	}

	var ch *channel
	var log notebook.Ref
	facts := map[string]any{"cmd": "REACT", "account": c.account, "nick": c.account, "off": off}
	id, gen, seq, ok := parseMsgid(mid)
	if len(target) > 0 && target[0] == '#' {
		var since int64
		if ch, since = c.joined(target); ch == nil {
			c.fail("TAGMSG", "INVALID_TARGET", target, "You're not in that channel")
			return nil
		}
		if !ok || id != ch.chanID || seq < since {
			return unknown()
		}
		target, log = ch.name, ch.ref
		private, owner := ch.roomFacts()
		facts["channel"], facts["room"], facts["private"] = ch.name, ch.room, private
		facts["owner"] = ch.room && owner == c.account
	} else {
		peer := fold(target)
		if !validNick(target) || peer == c.account {
			c.fail("TAGMSG", "INVALID_TARGET", target, "No such conversation")
			return nil
		}
		logID := convoID(c.account, peer)
		if !ok || id != logID {
			return unknown()
		}
		log = dmRef(c.rc.Tenant, logID)
		facts["target"], facts["direct"] = peer, true
	}

	// Only a message: not what is left of a deleted one, nor a reaction.
	e, found, err := c.entryAt(log, gen, seq)
	if err != nil {
		c.log.Warn("irc: reading a message to react to", zap.String("err", err.Error()))
		return unavailable()
	}
	if !found || (e.Type != typePrivmsg && e.Type != typeNotice) {
		return unknown()
	}
	var wrote struct {
		Account string `json:"account"`
	}
	if jsonUnmarshal(e.Data, &wrote) != nil || wrote.Account == "" {
		return unknown()
	}
	facts["author"], facts["own"] = wrote.Account, wrote.Account == c.account
	facts["age"] = max(0, int64(c.srv.now().Sub(e.At).Seconds()))

	v, err := c.ask(facts)
	if err != nil {
		if terminal(err) {
			return err
		}
		return unavailable()
	}
	if v.action != "allow" {
		c.fail("TAGMSG", "REACT_FORBIDDEN", target, mid, "You can't react to that message"+v.reasonSuffix())
		return nil
	}
	if ch != nil {
		if _, ok := ch.since(c); !ok { // removed while the run ran
			c.fail("TAGMSG", "INVALID_TARGET", target, "You're not in that channel")
			return nil
		}
	}

	d := reactDoc{Seq: seq, Account: c.account, React: react, Off: off, Conn: c.id}
	data, _ := jsonMarshal(d)
	res, err := c.srv.appendLog(c.ctx, notebook.AppendReq{
		Ref: log, Type: typeReact, Data: data, ObjectKey: objectKey(),
		TTL: c.srv.cfg.historyTTL, IfGeneration: gen,
	})
	var gerr *notebook.GenerationError
	if errors.As(err, &gerr) {
		// The log was deleted, a room with it, and this node missed it.
		if ch != nil && ch.room {
			c.net.lostRoom(ch.folded, gen)
		}
		return unknown()
	}
	if err != nil {
		c.log.Warn("irc: appending a reaction to a log", zap.String("err", err.Error()))
		return unavailable()
	}
	entry := notebook.Entry{Seq: res.Seq, At: res.At, Type: typeReact, Data: data}
	if ch != nil {
		ch.offer(res.Generation, entry)
		c.net.publishSaid(ch.folded, res, typeReact, data)
		c.rc.AddFuel(ch.fanOutFuel())
		return nil
	}
	peer := facts["target"].(string)
	cv, err := c.net.open(c.ctx, c.account, peer, false)
	if err != nil {
		// Logged; the nodes holding the conversation read it.
		c.log.Warn("irc: opening a conversation", zap.String("err", err.Error()))
		c.sendReact(peer, mid, msgid(id, res.Generation, res.Seq), d, res.At, "")
		return nil
	}
	cv.offer(res.Generation, entry)
	c.net.publishDM(cv, res, typeReact, data)
	c.rc.AddFuel(1)
	return nil
}

// reactOf reads a typeReact entry.
func reactOf(e notebook.Entry) (reactDoc, bool) {
	var d reactDoc
	if json.Unmarshal(e.Data, &d) != nil || d.Seq <= 0 || d.Account == "" || !validReact(d.React) {
		return reactDoc{}, false
	}
	return d, true
}

// sendReact tells c, if it can be told, of a reaction to the message id:
// live, or in a history batch. own is the reaction's own msgid. Someone
// c's account has muted isn't heard here either, and the connection that
// reacted hears it only with echo-message.
func (c *client) sendReact(target, id, own string, d reactDoc, at time.Time, batch string) {
	if !c.has(capMessageTags) || (d.Account != c.account && c.mutes(d.Account)) ||
		(d.Conn == c.id && !c.has(capEchoMessage)) {
		return
	}
	tags := map[string]string{tagReply: id, "msgid": own}
	if d.Off {
		tags[tagUnreact] = d.React
	} else {
		tags[tagReact] = d.React
	}
	if c.has(capServerTime) {
		tags["time"] = at.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	if c.has(capAccountTag) {
		tags["account"] = d.Account
	}
	if batch != "" {
		tags["batch"] = batch
	}
	c.send(tags, d.Account+"!"+d.Account+"@"+cloak(d.Account), "TAGMSG", target)
}

// reactLocked takes a reaction from a channel's log, in order: everyone
// here who was sent its message, and can be told, is.
func (ch *channel) reactLocked(e notebook.Entry) {
	d, ok := reactOf(e)
	if !ok {
		return
	}
	id, own := msgid(ch.chanID, ch.gen, d.Seq), msgid(ch.chanID, ch.gen, e.Seq)
	for m, since := range ch.members {
		if d.Seq >= since {
			m.sendReact(ch.name, id, own, d, e.At, "")
		}
	}
}

// reactLocked takes a reaction from a conversation's log, in order, for
// both accounts' connections here.
func (cv *convo) reactLocked(e notebook.Entry) {
	d, ok := reactOf(e)
	if !ok {
		return
	}
	id, own := msgid(cv.id, cv.gen, d.Seq), msgid(cv.id, cv.gen, e.Seq)
	for _, m := range cv.net.clientsOf(cv.a, cv.b) {
		if m.hearsDM(cv.id) {
			m.sendReact(sentTo(d.Account, cv.a, cv.b), id, own, d, e.At, "")
		}
	}
}
