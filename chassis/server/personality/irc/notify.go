package irc

import (
	"context"
	"encoding/json"
	"maps"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	kvstore "github.com/loremlabs/thanks-computer/chassis/kv"
	"github.com/loremlabs/thanks-computer/chassis/server/personality/tcp"
)

// NOTIFY runs: after a direct message or a channel line is stored and
// delivered, each account it was for is a run of its own, so the stack can
// tell them another way, such as by email or a push to a phone, if it is
// still unread a while later. Each run says whether the account is on: has
// a connection anywhere on the network. Who is told, how and when is the
// stack's to decide. Who it was for:
//
//   - a direct message: its recipient;
//   - a PRIVMSG to a channel: each account the line names (a mention, as
//     a client marks one: the nick as a whole word, in any case) that may
//     read the channel: a room's members, or anyone with a nick, for a
//     channel of the network's own, such as #lobby. Nobody outside a
//     private room learns of it.
//   - a PRIVMSG to a group (rooms.go) of at most maxGroupNotify people:
//     everyone else in it, as a direct message is its recipient's (kind
//     "group"), with what the group is called for them (title). A bigger
//     group is a room's: its mentions.
//
// A NOTICE is never one. What a run says changes nothing here, and nothing
// waits for it: it runs on its own goroutine, after the fact.
const (
	maxGroupNotify  = 10               // people a group may have for every line to be a run for each
	maxMentionWords = 20               // distinct nick-shaped words of a line looked up
	maxNotifies     = 5                // NOTIFY runs one line can start
	notifyTimeout   = 30 * time.Second // to work out who, and run them
)

// notifyDirect is the NOTIFY run for a direct message to peer.
func (c *client) notifyDirect(peer, convID, msgID string, at time.Time, text string, action, first bool) {
	facts := c.notifyFacts("direct", convID, msgID, at, text, action)
	facts["first"] = first
	ctx := context.WithoutCancel(c.ctx)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, notifyTimeout)
		defer cancel()
		c.runNotify(ctx, peer, facts, c.net.stillOn(peer))
	}()
}

// notifyLine is the NOTIFY runs for a channel line: each account it names
// that may read the channel, at most maxNotifies. Those who aren't on the
// network come first, so naming people who are never costs someone away
// their run; those who are on get the runs left. gen is the generation the
// line was written at.
func (c *client) notifyLine(ch *channel, gen int64, private bool, msgID string, at time.Time, text string, action bool) {
	plain := plainText(text)
	words := mentioned(plain, c.account)
	if len(words) == 0 {
		return
	}
	facts := c.notifyFacts("mention", ch.chanID, msgID, at, text, action)
	facts["channel"], facts["room"], facts["private"] = ch.name, ch.room, private
	ctx := context.WithoutCancel(c.ctx)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, notifyTimeout)
		defer cancel()
		readers, err := c.net.mayRead(ctx, ch, gen, words)
		if err != nil {
			c.log.Warn("irc: working out who a line names", zap.String("err", err.Error()))
			return
		}
		var away, on []string
		for _, a := range readers {
			if c.net.stillOn(a) {
				on = append(on, a)
			} else {
				away = append(away, a)
			}
		}
		for i, a := range append(away, on...) {
			if i == maxNotifies {
				break
			}
			c.runNotify(ctx, a, facts, i >= len(away))
		}
	}()
}

// notifyGroup is the NOTIFY runs for a line in a group: one for each of
// the others in it, while it has at most maxGroupNotify people; past
// that, its mentions', as a room's (notifyLine).
func (c *client) notifyGroup(ch *channel, gen int64, msgID string, at time.Time, text string, action bool) {
	facts := c.notifyFacts("group", ch.chanID, msgID, at, text, action)
	facts["channel"], facts["room"], facts["private"] = ch.name, true, true
	ctx := context.WithoutCancel(c.ctx)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, notifyTimeout)
		defer cancel()
		doc, found, err := c.net.room(ctx, ch.folded)
		if err != nil {
			c.log.Warn("irc: reading a group", zap.String("err", err.Error()))
			return
		}
		if !found || !doc.live() || doc.Gen != gen || !doc.group() {
			return
		}
		if doc.memberCount() > maxGroupNotify {
			c.notifyLine(ch, gen, true, msgID, at, text, action)
			return
		}
		if doc.hashed() {
			if err := c.net.loadAll(ctx, &doc); err != nil {
				c.log.Warn("irc: reading a group", zap.String("err", err.Error()))
				return
			}
		}
		for _, a := range doc.memberNames() {
			if a == c.account {
				continue
			}
			f := maps.Clone(facts)
			f["title"] = groupTitle(doc, a)
			c.runNotify(ctx, a, f, c.net.stillOn(a))
		}
	}()
}

// groupTitle is what group doc is called for account: its name (its
// topic), or the others in it, as a client calls it: "emma, luc", then
// "+3" past three.
func groupTitle(doc roomDoc, account string) string {
	if t := doc.topic().Text; t != "" {
		return t
	}
	var others []string
	for _, a := range doc.memberNames() {
		if a != account {
			others = append(others, a)
		}
	}
	if len(others) > 3 {
		return strings.Join(others[:3], ", ") + " +" + strconv.Itoa(len(others)-3)
	}
	return strings.Join(others, ", ")
}

// notifyFacts are what every NOTIFY run says, but whom it is for.
func (c *client) notifyFacts(kind, convID, msgID string, at time.Time, text string, action bool) map[string]any {
	return map[string]any{
		"cmd": "NOTIFY", "kind": kind, "account": c.account, "nick": c.account,
		"text": plainText(text), "action": action, "msgid": msgID, "at_ms": at.UnixMilli(),
		"conv": convID, "title": "",
	}
}

// runNotify is one NOTIFY run, for target. on is whether target has a
// connection anywhere on the network: connected is not looking, so a stack
// that tells people who are on usually waits a little first, and asks the
// read marker.
func (c *client) runNotify(ctx context.Context, target string, base map[string]any, on bool) {
	// Not for someone who would rather not hear the sender (people.go). A
	// newcomer's first line comes before its connection has a network.
	if sender, _ := base["account"].(string); c.srv.network(c.rc.Tenant).mutedBy(ctx, target, sender) {
		return
	}
	facts := maps.Clone(base)
	facts["target"] = target
	facts["on"] = on
	facts["read_key"] = readKey(target, base["conv"].(string))
	if _, err := c.rc.Emit(ctx, tcp.Event{Facts: facts}); err != nil && !terminal(err) {
		c.log.Info("irc: a NOTIFY run", zap.String("err", err.Error()))
	}
}

// mayRead returns those of accounts (folded) who may read ch: a room's
// members, at the generation the line was written at; anyone with a nick,
// for the network's own channels.
func (n *network) mayRead(ctx context.Context, ch *channel, gen int64, accounts []string) ([]string, error) {
	var out []string
	if ch.room {
		doc, found, err := n.room(ctx, ch.folded, accounts...)
		if err != nil || !found || !doc.live() || doc.Gen != gen {
			return nil, err
		}
		for _, a := range accounts {
			if doc.member(a) {
				out = append(out, a)
			}
		}
		return out, nil
	}
	refs := make([]kvstore.Ref, len(accounts))
	for i, a := range accounts {
		refs[i] = kvstore.Ref{Namespace: nsNick, Key: a}
	}
	hits, err := n.srv.kv.GetMany(ctx, n.tenant, refs)
	if err != nil {
		return nil, err
	}
	for i, a := range accounts {
		var d nickDoc
		if hits[i].Found && json.Unmarshal(hits[i].Value, &d) == nil && d.Sub != "" {
			out = append(out, a)
		}
	}
	return out, nil
}

// mentioned returns the accounts text may name, as a client marks a mention:
// nick-shaped words, whole, folded, each once, in the order named, not
// by, and at most maxMentionWords of them.
func mentioned(text, by string) []string {
	var out []string
	seen := map[string]bool{}
	start := -1
	for i := 0; i <= len(text); i++ {
		if i < len(text) && isNickByte(text[i]) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start < 0 {
			continue
		}
		w := text[start:i]
		start = -1
		if !validNick(w) {
			continue
		}
		f := fold(w)
		if f == by || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
		if len(out) == maxMentionWords {
			break
		}
	}
	return out
}

// isNickByte is a byte a nick may hold, where a mention's word ends: ASCII
// letters and digits, and _-[]\`^{}|.
func isNickByte(c byte) bool {
	return isLetter(c) || isDigit(c) || strings.IndexByte("_-[]\\`^{}|", c) >= 0
}

// plainText is text as a person reads it: a /me without its CTCP
// wrapping, and without IRC's formatting codes, a colour's numbers
// included.
func plainText(text string) string {
	if strings.HasPrefix(text, "\x01ACTION ") {
		text = strings.TrimSuffix(text[len("\x01ACTION "):], "\x01")
	}
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case c == 0x03:
			i = skipColour(text, i)
		case c < 0x20 && formatting[c]:
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// skipColour returns the index of the last byte of the colour code that
// starts at text[i] (\x03): up to two digits, then a comma and up to two
// more.
func skipColour(text string, i int) int {
	digits := func(j int) int {
		for k := 0; k < 2 && j+1 < len(text) && isDigit(text[j+1]); k++ {
			j++
		}
		return j
	}
	j := digits(i)
	if j > i && j+2 < len(text) && text[j+1] == ',' && isDigit(text[j+2]) {
		j = digits(j + 1)
	}
	return j
}
