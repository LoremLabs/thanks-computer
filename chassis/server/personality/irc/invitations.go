package irc

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/notebook"
)

// An account's own invitation link (pause docs/0026, M1): a link to the
// network itself, not to a room, that anyone may make. Each account has
// at most one, open to anyone who has it for 30 days (linkTTL) unless
// revoked; asked for again while it is open, it is the same link. So its
// code is kept, in invite.<account>, in clusterNS, which only the
// chassis reads (no rule can), and which is the truth about it; and
// link.<hash> finds its maker from a code, as a room link's finds its
// room (linkDoc.By, with no Room).
//
// One made before codes (a linkToken) is asked for again as a code: the
// code takes its place, and it stays open beside it (Was) until it would
// have expired, so that a link already given out keeps working.
//
// A newcomer it lets in is not invited anywhere: the first line of their
// conversation with its maker is written instead (firstLine).

// ownLinkDoc is invite.<account>: an account's own open link.
type ownLinkDoc struct {
	Token   string    `json:"token"`
	At      time.Time `json:"at"`
	Expires time.Time `json:"expires"`

	// Was is the link made before codes that Token took the place of,
	// open still until WasExpires, when it was made to expire.
	Was        string    `json:"was,omitempty"`
	WasExpires time.Time `json:"was_expires,omitempty"`
}

func ownLinkKey(account string) string { return "invite." + account }

// open reports whether d is a link, open at now.
func (d ownLinkDoc) open(now time.Time) bool {
	return validInvitation(d.Token) && now.Before(d.Expires)
}

// wasOpen reports whether d keeps a link it took the place of, open at
// now.
func (d ownLinkDoc) wasOpen(now time.Time) bool {
	return validInvitation(d.Was) && now.Before(d.WasExpires)
}

// ownLink is account's own link, and whether it has one open.
func (n *network) ownLink(ctx context.Context, account string) (ownLinkDoc, bool, error) {
	raw, found, err := n.srv.kv.Get(ctx, n.tenant, clusterNS, ownLinkKey(account))
	if err != nil || !found {
		return ownLinkDoc{}, false, err
	}
	var d ownLinkDoc
	if json.Unmarshal(raw, &d) != nil || !d.open(n.srv.now()) {
		return ownLinkDoc{}, false, nil
	}
	return d, true, nil
}

// makeOwnLink is account's own link: the code open, or, with none, a new
// one (made). One open that was made before codes is kept beside the new
// one (Was), open until it would have expired; the record lasts linkTTL
// from now, past both. The new one's entry in link.<hash> goes first, so
// the record never names a link that can't be found; a code made by
// another connection meanwhile, from none or from the same old link,
// wins, and this one's entry goes.
func (n *network) makeOwnLink(ctx context.Context, account string) (d ownLinkDoc, made bool, err error) {
	if d, ok, err := n.ownLink(ctx, account); err != nil || ok && inviteCode(d.Token) {
		return d, false, err
	}
	code, hash, err := n.newLinkEntry(ctx, account, linkDoc{By: account})
	if err != nil {
		return ownLinkDoc{}, false, err
	}
	now := n.srv.now().UTC()
	d, err = editJSON(ctx, n, ownLinkKey(account), linkTTL, func(cur *ownLinkDoc, found bool) error {
		made = false
		open := found && cur.open(n.srv.now())
		if open && inviteCode(cur.Token) {
			return errUnchanged
		}
		mine := ownLinkDoc{Token: code, At: now, Expires: now.Add(linkTTL)}
		if open {
			mine.Was, mine.WasExpires = cur.Token, cur.Expires
		}
		*cur, made = mine, true
		return nil
	})
	if err != nil || !made {
		n.dropLinkEntry(ctx, hash)
	}
	if err != nil {
		return ownLinkDoc{}, false, err
	}
	return d, made, nil
}

// revokeOwnLink closes account's own link, and the one made before codes
// it took the place of, and says how many it closed: 1 if either was
// open, or 0.
func (n *network) revokeOwnLink(ctx context.Context, account string) (int, error) {
	raw, found, err := n.srv.kv.Get(ctx, n.tenant, clusterNS, ownLinkKey(account))
	if err != nil || !found {
		return 0, err
	}
	var d ownLinkDoc
	closed := 0
	if json.Unmarshal(raw, &d) == nil {
		for _, token := range []string{d.Token, d.Was} {
			if !validInvitation(token) {
				continue
			}
			if err := n.srv.kv.Delete(ctx, n.tenant, clusterNS, linkKey(linkHash(token))); err != nil {
				return 0, err
			}
		}
		if now := n.srv.now(); d.open(now) || d.wasOpen(now) {
			closed = 1
		}
	}
	return closed, n.srv.kv.Delete(ctx, n.tenant, clusterNS, ownLinkKey(account))
}

// ownInvitation is the invitation an account's own link is, found by
// its code's hash, or by the hash of the one made before codes that it
// took the place of while that is open: open, it is from by, "link".
func (n *network) ownInvitation(ctx context.Context, by, hash string) (invitation, error) {
	d, ok, err := n.ownLink(ctx, by)
	if err != nil || !ok {
		return invitation{}, err
	}
	if linkHash(d.Token) != hash && (!d.wasOpen(n.srv.now()) || linkHash(d.Was) != hash) {
		return invitation{}, nil
	}
	return invitation{by: by, via: "link"}, nil
}

// ownLinkOf is, for a code or a token, whether it is an account's own
// link (own), and whose, if it is open ("" if not). A room's link, or no
// link, is not own.
func (n *network) ownLinkOf(ctx context.Context, token string) (by string, own bool, err error) {
	hash := linkHash(token)
	raw, found, err := n.srv.kv.Get(ctx, n.tenant, clusterNS, linkKey(hash))
	if err != nil || !found {
		return "", false, err
	}
	var ld linkDoc
	if json.Unmarshal(raw, &ld) != nil || ld.Room != "" {
		return "", false, nil
	}
	inv, err := n.ownInvitation(ctx, ld.By, hash)
	return inv.by, true, err
}

// dropLinkEntry deletes link.<hash>, logging a failure: the record it
// would name is the truth, and doesn't.
func (n *network) dropLinkEntry(ctx context.Context, hash string) {
	if err := n.srv.kv.Delete(ctx, n.tenant, clusterNS, linkKey(hash)); err != nil {
		n.srv.log.Warn("irc: deleting a link not made", zap.String("err", err.Error()))
	}
}

// ownLinkCmd is ROOM LINK with no room: c's own invitation link, to the
// network, that anyone who has it may sign up by for 30 days; the code
// open, or, with the stack's allow, a new one. One open that was made
// before codes is asked of the stack as a new one: refused, it is the
// answer still. Answered ROOM LINK * <code> <expiry, Unix seconds>, to
// this connection only.
func (c *client) ownLinkCmd() error {
	busy := func() { c.fail("ROOM", "TEMPORARILY_UNAVAILABLE", "LINK", "*", "No link made; try again") }
	d, ok, err := c.net.ownLink(c.ctx, c.account)
	if err != nil {
		c.log.Warn("irc: reading an own link", zap.String("err", err.Error()))
		busy()
		return nil
	}
	if !ok || !inviteCode(d.Token) {
		v, err := c.ask(map[string]any{"cmd": "LINK", "account": c.account, "nick": c.account})
		if err != nil {
			if terminal(err) {
				return err
			}
			busy()
			return nil
		}
		switch {
		case v.action == "allow":
			if d, _, err = c.net.makeOwnLink(c.ctx, c.account); err != nil {
				c.log.Warn("irc: making an own link", zap.String("err", err.Error()))
				busy()
				return nil
			}
		case !ok:
			c.fail("ROOM", "NOT_ALLOWED", "LINK", "*", "You can't make an invitation link"+v.reasonSuffix())
			return nil
		}
	}
	c.send(nil, c.host, "ROOM", "LINK", "*", d.Token, strconv.FormatInt(d.Expires.Unix(), 10))
	c.rc.AddFuel(1)
	return nil
}

// ownRevoke is ROOM REVOKE with no room: c's own link closed. Answered
// ROOM REVOKED * <how many>: 1, or 0 with none open.
func (c *client) ownRevoke() {
	closed, err := c.net.revokeOwnLink(c.ctx, c.account)
	if err != nil {
		c.log.Warn("irc: revoking an own link", zap.String("err", err.Error()))
		c.fail("ROOM", "TEMPORARILY_UNAVAILABLE", "REVOKE", "*", "Nothing changed; try again")
		return
	}
	c.send(nil, c.host, "ROOM", "REVOKED", "*", strconv.Itoa(closed))
	c.rc.AddFuel(1)
}

// welcome begins the conversation of newcomer, whose first sign-in an
// account's own link let in, with by, whose link it was: one line, as if
// the newcomer had said it, "* lejamon joined with luc's invitation". It
// is in both their lists of conversations, so each sees it, on every
// device; by hears of it as of any private message, by NOTIFY. A failure
// is only logged: the newcomer is in all the same.
func (c *client) welcome(n *network, newcomer, by string) {
	if newcomer == by || by == "" {
		return
	}
	warn := func(what string, err error) {
		c.log.Warn("irc: welcoming a newcomer: "+what, zap.String("err", err.Error()))
	}
	cv, err := n.open(c.ctx, newcomer, by, true)
	if err != nil {
		warn("opening their conversation", err)
		return
	}
	text := "\x01ACTION joined with " + by + "'s invitation\x01"
	data, _ := jsonMarshal(said{Nick: newcomer, Account: newcomer, Text: text, To: by})
	res, err := c.srv.appendLog(c.ctx, notebook.AppendReq{
		Ref: cv.ref, Type: typePrivmsg, Data: data, ObjectKey: objectKey(), TTL: c.srv.cfg.historyTTL,
	})
	if err != nil {
		warn("writing its first line", err)
		return
	}
	cv.offer(res.Generation, notebook.Entry{Seq: res.Seq, At: res.At, Type: typePrivmsg, Data: data})
	n.publishDM(cv, res, typePrivmsg, data)
	facts := map[string]any{
		"cmd": "NOTIFY", "kind": "direct", "account": newcomer, "nick": newcomer,
		"text": plainText(text), "action": true, "msgid": msgid(cv.id, res.Generation, res.Seq),
		"at_ms": res.At.UnixMilli(), "conv": cv.id, "first": true,
	}
	ctx := context.WithoutCancel(c.ctx)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, notifyTimeout)
		defer cancel()
		c.runNotify(ctx, by, facts, n.stillOn(by))
	}()
}
