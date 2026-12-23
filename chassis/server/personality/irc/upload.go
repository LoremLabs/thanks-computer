package irc

import (
	"context"
	"errors"
	"regexp"
	"strconv"

	"github.com/ergochat/irc-go/ircmsg"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/uploads"
)

// Uploads (chassis/uploads, --irc-uploads): an image a client puts, to
// show in a chat by a link that opens it for a while.
// The bytes go from the client straight to the store, never through
// here; the message with the link is an ordinary PRIVMSG, which any
// client shows.
//
//	UPLOAD <target> <ref> <type> <size>
//	    target is a channel the connection is in, or a nick; ref is the
//	    client's own name for the upload, sent back; type one of
//	    uploads.Types; size in bytes. A run with @irc.cmd = "UPLOAD",
//	    with the target's facts as a REDACT's, @irc.type and @irc.size,
//	    must answer allow, and give @irc.res.link: what the link begins
//	    with, https, the token after it (uploads.LinkPrefix). Answered
//	    @thanks.computer/upload=<put URL> UPLOAD <target> <ref> <link>
//	    <until>: PUT the bytes to the URL, as the type, before
//	    uploads.PutFor runs out; the link opens them until <until>, Unix
//	    seconds. The URL, being long, is in the tag.
//	FAIL UPLOAD <code> <target> <ref> <why>
//	    TOO_LARGE, BAD_TYPE, LIMIT (the account's day is used up),
//	    NOT_ALLOWED (the run), DISABLED (no uploads here),
//	    TEMPORARILY_UNAVAILABLE.
//
// Only a connection that asked for the capability may.
//
// A message deleted takes its uploads with it, those its author made
// (deleteUploads, from REDACT), and a link to one is given a card from its
// record, never fetched (uploadCard, from unfurl).

const uploadTag = "thanks.computer/upload"

var uploadRef = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

func (c *client) uploadCmd(m ircmsg.Message) error {
	if !c.has(capUpload) {
		c.numeric("421", m.Command, "Unknown command")
		return nil
	}
	if len(m.Params) < 4 {
		c.numeric("461", "UPLOAD", "Not enough parameters")
		return nil
	}
	target, ref, typ := m.Params[0], m.Params[1], m.Params[2]
	size, err := strconv.ParseInt(m.Params[3], 10, 64)
	if !uploadRef.MatchString(ref) || err != nil {
		c.fail("UPLOAD", "INVALID_PARAMS", target, "Not an upload")
		return nil
	}
	no := func(code, why string) error {
		c.fail("UPLOAD", code, target, ref, why)
		return nil
	}
	up := c.srv.uploads
	switch {
	case up == nil:
		return no("DISABLED", "Nothing can be uploaded here")
	case !uploads.Types[typ]:
		return no("BAD_TYPE", "Only PNG, JPEG, GIF and WebP images can be uploaded")
	case size <= 0 || size > up.Limits().Max:
		return no("TOO_LARGE", "An upload is "+strconv.FormatInt(up.Limits().Max>>20, 10)+" MB at most")
	}

	facts := map[string]any{"cmd": "UPLOAD", "account": c.account, "nick": c.account, "type": typ, "size": size}
	var ch *channel
	if len(target) > 0 && target[0] == '#' {
		if ch, _ = c.joined(target); ch == nil {
			c.fail("UPLOAD", "INVALID_TARGET", target, ref, "You're not in that channel")
			return nil
		}
		target = ch.name
		private, owner := ch.roomFacts()
		facts["channel"], facts["room"], facts["private"] = ch.name, ch.room, private
		facts["owner"] = ch.room && owner == c.account
		facts["group"] = ch.room && ch.isGroup()
	} else {
		peer := fold(target)
		if !validNick(target) || peer == c.account {
			c.fail("UPLOAD", "INVALID_TARGET", target, ref, "No such conversation")
			return nil
		}
		facts["target"], facts["direct"] = peer, true
	}

	v, err := c.ask(facts)
	if err != nil {
		if terminal(err) {
			return err
		}
		return no("TEMPORARILY_UNAVAILABLE", "Not uploaded; try again")
	}
	if v.action != "allow" {
		return no("NOT_ALLOWED", "You can't upload here"+v.reasonSuffix())
	}
	prefix := v.link
	if !uploads.LinkPrefix(prefix) {
		c.log.Warn("irc: an UPLOAD run allowed it, with no link to give it (@irc.res.link)")
		return no("DISABLED", "Nothing can be uploaded here")
	}
	r, put, err := up.Begin(c.ctx, c.rc.Tenant, prefix, uploads.Record{Account: c.account, Target: fold(target), Type: typ, Size: size})
	switch {
	case errors.Is(err, uploads.ErrLimit):
		return no("LIMIT", "That's all you can upload today")
	case errors.Is(err, uploads.ErrTooLarge), errors.Is(err, uploads.ErrType):
		return no("TOO_LARGE", "Not an upload that's taken")
	case err != nil:
		c.log.Warn("irc: making an upload", zap.String("err", err.Error()))
		return no("TEMPORARILY_UNAVAILABLE", "Not uploaded; try again")
	}
	c.rc.AddFuel(1)
	c.send(map[string]string{uploadTag: put}, c.host, "UPLOAD", target, ref, r.Link, strconv.FormatInt(r.Until, 10))
	return nil
}

// uploadCard is the card of a link to an upload made here, from its
// record: what the link opens, with nothing fetched. Fetching it would
// follow its redirect and keep where that went, a URL that is the
// right to the bytes. ok is false for any other link.
func (s *server) uploadCard(ctx context.Context, tenant, link string) (card, bool) {
	if s.uploads == nil {
		return card{}, false
	}
	r, ok, err := s.uploads.ForLink(ctx, tenant, link)
	if err != nil || !ok {
		return card{}, false
	}
	return card{Status: 200, Type: r.Type, Size: r.Size, Until: r.Until}, true
}

// deleteUploads deletes the uploads author made that text links to, as
// the message holding it is deleted. A link to anyone else's is left.
func (s *server) deleteUploads(ctx context.Context, tenant, author, text string) error {
	if s.uploads == nil {
		return nil
	}
	for _, link := range findLinks(plainText(text)) {
		if _, err := s.uploads.Delete(ctx, tenant, link, author); err != nil {
			return err
		}
	}
	return nil
}
