package irc

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/ergochat/irc-go/ircmsg"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/notebook"
)

// Deleting a message (IRCv3 draft/message-redaction): REDACT <target>
// <msgid>, with the stack's allow.
//
// It is two writes to the message's log, in this order:
//
//  1. The message's entry is rewritten where it stands (notebook.Rewrite)
//     as a tombstone, typeRedacted: who wrote it and who deleted it, and
//     no text. History reads only messages, so from then on nobody is
//     sent it, on any node, whatever this one does next. Its links'
//     previews, which say what it linked to, are rewritten likewise
//     (unfurl.go).
//  2. A typeRedact entry is appended, naming the message's seq. It is
//     delivered in log order like anything else in the log, on every
//     node, and a node that lost its frame reads it back: so everyone who
//     was sent the message is sent the REDACT, after it.
//
// Text first: if the second write fails, the message is gone and the
// people who have it on screen are told when the sender asks again. The
// append is keyed by the message's seq, so asking again, or two people
// asking at once, makes one entry.
//
// Neither entry has a "to": a node from before this passes both over, in
// a conversation's log too, where it takes anything with one for a
// message.

// tombDoc is what is kept of a deleted message.
type tombDoc struct {
	Account string `json:"account"` // who wrote it
	By      string `json:"by"`      // who deleted it
}

// redactDoc is a typeRedact entry: the message at Seq, written by
// Account, was deleted by By.
type redactDoc struct {
	Seq     int64  `json:"seq"`
	By      string `json:"by"`
	Account string `json:"account"`
}

// redactCmd is REDACT <target> <msgid>: delete a message from a channel
// the connection is in, or from its conversation with a nick. A reason,
// if given, is ignored: nothing of a deletion is kept but who and what.
func (c *client) redactCmd(m ircmsg.Message) error {
	if !c.has(capRedact) {
		c.numeric("421", m.Command, "Unknown command")
		return nil
	}
	if len(m.Params) < 2 {
		c.numeric("461", "REDACT", "Not enough parameters")
		return nil
	}
	target, mid := m.Params[0], m.Params[1]
	// One answer for every msgid that names nothing the connection may
	// read: a wrong one, another log's, one from before it joined.
	unknown := func() error {
		c.fail("REDACT", "UNKNOWN_MSGID", target, mid, "No such message")
		return nil
	}
	unavailable := func() error {
		c.fail("REDACT", "TEMPORARILY_UNAVAILABLE", target, mid, "Not deleted; try again")
		return nil
	}

	var ch *channel
	var log notebook.Ref
	var logID string
	facts := map[string]any{"cmd": "REDACT", "account": c.account, "nick": c.account}
	id, gen, seq, ok := parseMsgid(mid)
	if strings.HasPrefix(target, "#") {
		var since int64
		if ch, since = c.joined(target); ch == nil {
			c.fail("REDACT", "INVALID_TARGET", target, "You're not in that channel")
			return nil
		}
		if !ok || id != ch.chanID || seq < since {
			return unknown()
		}
		target, log, logID = ch.name, ch.ref, ch.chanID
		private, owner := ch.roomFacts()
		facts["channel"], facts["room"], facts["private"] = ch.name, ch.room, private
		facts["owner"] = ch.room && owner == c.account
	} else {
		peer := fold(target)
		if !validNick(target) || peer == c.account {
			c.fail("REDACT", "INVALID_TARGET", target, "No such conversation")
			return nil
		}
		// The id is a hash of the two accounts, so only they can name it.
		if logID = convoID(c.account, peer); !ok || id != logID {
			return unknown()
		}
		log = dmRef(c.rc.Tenant, logID)
		facts["target"], facts["direct"] = peer, true
	}

	e, found, err := c.entryAt(log, gen, seq)
	if err != nil {
		c.log.Warn("irc: reading a message to delete", zap.String("err", err.Error()))
		return unavailable()
	}
	if !found || (e.Type != typePrivmsg && e.Type != typeNotice && e.Type != typeRedacted) {
		return unknown()
	}
	var wrote struct {
		Account string `json:"account"`
		Text    string `json:"text"`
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
		c.fail("REDACT", "REDACT_FORBIDDEN", target, mid, "You can't delete that message"+v.reasonSuffix())
		return nil
	}
	if ch != nil {
		if _, ok := ch.since(c); !ok { // removed while the run ran
			c.fail("REDACT", "INVALID_TARGET", target, "You're not in that channel")
			return nil
		}
	}

	// The text goes first. An entry already a tombstone is left as it is:
	// this is someone asking again, and only the second write is owed.
	if e.Type != typeRedacted {
		// Before it, the uploads it links to that its author made: the
		// links stop now, and asked again, the text is still here to find
		// them in.
		if err := c.srv.deleteUploads(c.ctx, c.rc.Tenant, wrote.Account, wrote.Text); err != nil {
			c.log.Warn("irc: deleting a message's uploads", zap.String("err", err.Error()))
			return unavailable()
		}
		tomb, _ := jsonMarshal(tombDoc{Account: wrote.Account, By: c.account})
		if _, err := c.srv.logs.Rewrite(c.ctx, notebook.RewriteReq{
			Ref: log, Seq: seq, IfGeneration: gen, IfType: e.Type, Type: typeRedacted, Data: tomb,
		}); err != nil {
			c.log.Warn("irc: deleting a message", zap.String("err", err.Error()))
			return unavailable()
		}
	}
	// Asked again too: a preview written meanwhile goes the same way.
	if err := c.srv.eraseCards(c.ctx, c.rc.Tenant, log, gen, seq, e.At); err != nil {
		c.log.Warn("irc: deleting a message's link previews", zap.String("err", err.Error()))
		return unavailable()
	}
	data, _ := jsonMarshal(redactDoc{Seq: seq, By: c.account, Account: wrote.Account})
	res, err := c.srv.appendLog(c.ctx, notebook.AppendReq{
		Ref: log, Type: typeRedact, Data: data, ObjectKey: "redact." + strconv.FormatInt(seq, 36),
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
		c.log.Warn("irc: appending a deletion to a log", zap.String("err", err.Error()))
		return unavailable()
	}
	if res.Existed {
		// Told already, by the entry that is there: only the asker hears.
		c.sendRedact(c.account, target, mid, c.srv.now(), "")
		return nil
	}
	entry := notebook.Entry{Seq: res.Seq, At: res.At, Type: typeRedact, Data: data}
	if ch != nil {
		ch.offer(res.Generation, entry)
		c.net.publishSaid(ch.folded, res, typeRedact, data)
		c.rc.AddFuel(ch.fanOutFuel())
		return nil
	}
	cv, err := c.net.open(c.ctx, c.account, facts["target"].(string), false)
	if err != nil {
		// Deleted and logged; the nodes holding the conversation read it.
		c.log.Warn("irc: opening a conversation", zap.String("err", err.Error()))
		c.sendRedact(c.account, target, mid, res.At, "")
		return nil
	}
	cv.offer(res.Generation, entry)
	c.net.publishDM(cv, res, typeRedact, data)
	c.rc.AddFuel(1)
	return nil
}

// entryAt reads the entry at seq of a log, as it is at generation gen;
// found is false if the log is no longer at that generation, or the entry
// has gone.
func (c *client) entryAt(log notebook.Ref, gen, seq int64) (e notebook.Entry, found bool, err error) {
	return c.srv.entryAt(c.ctx, log, gen, seq)
}

// entryAt is client.entryAt, for work that outlives a connection.
func (s *server) entryAt(ctx context.Context, log notebook.Ref, gen, seq int64) (e notebook.Entry, found bool, err error) {
	head, ok, err := s.logs.Stat(ctx, log)
	if err != nil || !ok || head.Generation != gen || seq > head.HighSeq {
		return notebook.Entry{}, false, err
	}
	req := notebook.ReadReq{Ref: log, UpTo: seq, Limit: 1}
	if seq > 1 {
		req.After = notebook.Cursor{Generation: gen, Seq: seq - 1}
	}
	res, err := s.logs.Read(ctx, req)
	var stale *notebook.StaleCursorError
	if errors.As(err, &stale) {
		return notebook.Entry{}, false, nil // deleted since the Stat
	}
	if err != nil || len(res.Entries) != 1 || res.Entries[0].Seq != seq {
		return notebook.Entry{}, false, err
	}
	return res.Entries[0], true, nil
}

// sendRedact tells c, if it can be told, that a message was deleted: live,
// or in a history batch.
func (c *client) sendRedact(by, target, id string, at time.Time, batch string) {
	if !c.has(capRedact) {
		return
	}
	tags := map[string]string{}
	if c.has(capServerTime) {
		tags["time"] = at.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	if c.has(capAccountTag) {
		tags["account"] = by
	}
	if batch != "" {
		tags["batch"] = batch
	}
	c.send(tags, by+"!"+by+"@"+cloak(by), "REDACT", target, id)
}

// redactLocked takes a deletion from a channel's log, in order: everyone
// here who was sent the message, and can be told, is.
func (ch *channel) redactLocked(e notebook.Entry) {
	var d redactDoc
	if json.Unmarshal(e.Data, &d) != nil || d.Seq <= 0 || d.By == "" {
		return
	}
	id := msgid(ch.chanID, ch.gen, d.Seq)
	for m, since := range ch.members {
		if d.Seq >= since {
			m.sendRedact(d.By, ch.name, id, e.At, "")
		}
	}
}

// redactLocked takes a deletion from a conversation's log, in order, for
// both accounts' connections here.
func (cv *convo) redactLocked(e notebook.Entry) {
	var d redactDoc
	if json.Unmarshal(e.Data, &d) != nil || d.Seq <= 0 || d.By == "" {
		return
	}
	id := msgid(cv.id, cv.gen, d.Seq)
	for _, m := range cv.net.clientsOf(cv.a, cv.b) {
		if m.hearsDM(cv.id) {
			m.sendRedact(d.By, d.sentTo(cv.a, cv.b), id, e.At, "")
		}
	}
}

// sentTo is who a deleted direct message was sent to, of its
// conversation's two accounts: the REDACT's target, as it was the
// message's, for both of them.
func (d redactDoc) sentTo(a, b string) string { return sentTo(d.Account, a, b) }

// sentTo is who a direct message by author was sent to, of its
// conversation's two accounts a and b.
func sentTo(author, a, b string) string {
	if author == a {
		return b
	}
	return a
}
