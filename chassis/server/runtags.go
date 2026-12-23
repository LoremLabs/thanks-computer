package server

import (
	"fmt"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/trace"
)

// runTags are the tags the chassis puts on a run's trace. A stack's own tag
// of the same name wins: it is written later.
//
//   - tcp.conn: a TCP event's run names its connection (@tcp.conn). Each of
//     a connection's runs is a trace of its own, and the tag lists them
//     together and lets a grep find them, an archive's too.
//   - about: what the request was, in a few words (aboutBySrc), so a list of
//     traces tells one request from the next.
func runTags(src, raw string) map[string]string {
	var tags map[string]string
	set := func(k, v string) {
		if v == "" {
			return
		}
		if tags == nil {
			tags = map[string]string{}
		}
		tags[k] = v
	}
	if conn := gjson.Get(raw, "_txc.tcp.conn"); conn.Type == gjson.String {
		set("tcp.conn", conn.String())
	}
	set("about", about(src, raw))
	return tags
}

// aboutPart is one piece of an about: the values of its paths run together
// (a host, then its path), put after the piece before with sep, " " when
// empty. A part with no value is left out, and its sep with it.
type aboutPart struct {
	sep   string
	paths []string
}

// aboutBySrc names, for each head, the envelope paths that say what its
// request was. Only what the inbound record keeps anyway, and never a query
// string, a header or what anyone wrote (trace.Scrub drops IRC text and mail
// bodies, and a query string can carry a session or a token). A head with no
// entry gets no about.
var aboutBySrc = map[string][]aboutPart{
	"http": {
		{paths: []string{"_txc.web.req.method"}},
		{paths: []string{"_txc.web.req.host", "_txc.web.req.url.path"}},
	},
	"websocket": {
		{paths: []string{"_txc.websocket.phase"}},
		{paths: []string{"_txc.websocket.req.host", "_txc.websocket.req.path"}},
	},
	"irc": {
		{paths: []string{"_txc.irc.cmd"}},
		{paths: []string{"_txc.irc.verb"}},
		{paths: []string{"_txc.irc.channel"}},
		{paths: []string{"_txc.irc.target"}},
		{sep: " by ", paths: []string{"_txc.irc.nick"}},
	},
	"tcp": {
		{paths: []string{"_txc.tcp.listener"}},
		{paths: []string{"_txc.tcp.host"}},
	},
	"lmtp": {
		{paths: []string{"_txc.lmtp.mail.from"}},
		{sep: " → ", paths: []string{"_txc.lmtp.rcpt"}},
	},
	"cron":      {{paths: []string{"_txc.cron.job"}}},
	"scheduled": {{paths: []string{"_txc.scheduled.idempotency_key"}}},
	"dns": {
		{paths: []string{"_txc.dns.q.type"}},
		{paths: []string{"_txc.dns.q.name"}},
	},
}

// about is what src's request in raw was, from aboutBySrc, cut to a tag's
// length. "" for a head with no entry or a request with none of its paths.
func about(src, raw string) string {
	parts := aboutBySrc[src]
	if len(parts) == 0 || raw == "" {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		var v strings.Builder
		for _, path := range p.paths {
			v.WriteString(aboutValue(gjson.Get(raw, path)))
		}
		if v.Len() == 0 {
			continue
		}
		if b.Len() > 0 {
			sep := p.sep
			if sep == "" {
				sep = " "
			}
			b.WriteString(sep)
		}
		b.WriteString(v.String())
	}
	return trace.CutTag(trace.MaskToken(b.String())) // a link's token, at the end of a path
}

// aboutValue is a path's value as a word: a string or a number as it is, the
// first of a list with how many more ("a@x.com +2"), nothing for the rest.
func aboutValue(r gjson.Result) string {
	switch r.Type {
	case gjson.String:
		return strings.TrimSpace(r.String())
	case gjson.Number:
		return r.Raw
	}
	if r.IsArray() {
		items := r.Array()
		if len(items) == 0 {
			return ""
		}
		first := aboutValue(items[0])
		if first == "" || len(items) == 1 {
			return first
		}
		return fmt.Sprintf("%s +%d", first, len(items)-1)
	}
	return ""
}
