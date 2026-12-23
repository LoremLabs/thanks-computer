package irc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tidwall/gjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/auth/throttle"
	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/egress"
	"github.com/loremlabs/thanks-computer/chassis/fetch"
	"github.com/loremlabs/thanks-computer/chassis/htmlextract"
	"github.com/loremlabs/thanks-computer/chassis/notebook"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/server/personality/tcp"
)

// Link previews (pause docs/0038). After a PRIVMSG is stored and
// delivered, the node that took it looks at the links in it, on a
// goroutine of its own as a NOTIFY run is, and nothing waits for it:
//
//  1. Links are http(s), found as a client finds them, at most
//     maxUnfurlLinks, without their fragment.
//  2. One UNFURL run decides, and must return allow. Its facts name the
//     links' hosts, never a path or a query, and never the text: a trace
//     may keep facts. The fetch is outside any run, so the links and what
//     they answered are in no trace.
//  3. Each link's card is fetched once for the network, through the
//     node's egress guard, and kept in the chassis's own KV for a day (a
//     failure for minutes); while one node fetches a link, the others wait
//     for its card rather than fetch it too.
//  4. The card is a typeUnfurl entry in the message's own log, naming the
//     message's seq: so it reaches every node in log order, as a deletion
//     does, and is read back with the message's history. It is written
//     only if the message hasn't been deleted meanwhile, and once (its
//     object key).
//
// A message deleted takes its cards with it: REDACT rewrites them as
// typeUnfurlGone (eraseCards), and a card written as it is deleted is
// rewritten by its writer, which looks again once it has written it. One
// of the two always sees the other: REDACT rewrites the message before
// it looks for cards, and a card's writer looks at the message after it
// writes the card.
//
// A connection that asked for capUnfurl is sent each card as UNFURL
// <target> <msgid>, the card in the thanks.computer/unfurl tag; nobody
// else is sent anything.
//
// The entry has no "to": a node from before this passes it over, in a
// conversation's log too, where it takes anything with one for a message.

const (
	maxUnfurlLinks = 3                // links of one message looked at
	maxUnfurlURL   = 1000             // bytes; a longer link is left alone
	unfurlTimeout  = 20 * time.Second // the run, the fetches and the writes
	unfurlCardTTL  = 24 * time.Hour   // how long a card is kept for the next to post its link
	unfurlFailTTL  = 10 * time.Minute // and a link that couldn't be read
	unfurlLockTTL  = 15 * time.Second // one node fetching a link
	unfurlLockWait = 8 * time.Second  // how long another waits for its card
	unfurlPoll     = 250 * time.Millisecond
	unfurlSlots    = 4  // fetches in flight on a node
	unfurlPerMin   = 30 // fetches a minute, for one network on a node
	unfurlMaxBytes = 1 << 20
	// unfurlTagBudget is what a card may take of a line's tags, escaped:
	// a server's tags are 4094 bytes, and time and batch go with it.
	unfurlTagBudget = 3800
	unfurlTag       = "thanks.computer/unfurl"
)

// card is what a link says of itself. The page's own words are cleaned
// and clipped (cleanCard); a field it didn't say is left out.
type card struct {
	N      int    `json:"n"`               // which of the message's links, from 0
	URL    string `json:"url"`             // as it was found, without its fragment
	Final  string `json:"final,omitempty"` // where it ended up, if elsewhere
	Status int    `json:"status,omitempty"`
	Type   string `json:"type,omitempty"` // the Content-Type sent
	Size   int64  `json:"size"`           // Content-Length, else the bytes read; -1 unknown
	More   bool   `json:"more,omitempty"` // the page went on past what was read: at least Size
	Title  string `json:"title,omitempty"`
	Desc   string `json:"desc,omitempty"`
	Site   string `json:"site,omitempty"`
	Image  string `json:"image,omitempty"` // og:image, resolved; for a client that draws it
	Err    string `json:"err,omitempty"`   // why there's nothing more: "http 404", "timeout"…
	Until  int64  `json:"until,omitempty"` // an upload's: when its link stops, Unix seconds (upload.go)
}

// unfurlDoc is a typeUnfurl entry: the card of the message at Seq,
// written by Account.
type unfurlDoc struct {
	Seq     int64  `json:"seq"`
	Account string `json:"account"`
	Card    card   `json:"card"`
}

// previewer fetches what a link says of itself: a card with all but N
// and URL, and the fuel it cost. ok is false when it fetched nothing (the
// node was too busy): nothing to keep.
type previewer interface {
	preview(ctx context.Context, link string) (k card, fuel int64, ok bool)
}

// goneDoc is a typeUnfurlGone entry: a preview of the message at Seq,
// deleted with it.
type goneDoc struct {
	Seq int64 `json:"seq"`
}

// unfurls is a node's share of link previews: what fetches them, and the
// limits on how many.
type unfurls struct {
	prev  previewer // nil: no previews on this node
	slots chan struct{}
	rate  *throttle.Throttle
}

func newUnfurls(p previewer) unfurls {
	return unfurls{prev: p, slots: make(chan struct{}, unfurlSlots), rate: throttle.New(unfurlPerMin, time.Minute)}
}

// unfurlAt is where a message was stored: a channel's log, or a
// conversation's with peer.
type unfurlAt struct {
	ch       *channel
	peer     string
	log      notebook.Ref
	gen, seq int64
}

// unfurlLine starts looking at the links in a line just stored, if it
// has any. facts say where it was said, as the line's own run's did.
func (c *client) unfurlLine(at unfurlAt, text string, facts map[string]any) {
	if c.srv.unf.prev == nil && c.srv.uploads == nil {
		return
	}
	links := findLinks(plainText(text))
	if len(links) == 0 {
		return
	}
	ctx := context.WithoutCancel(c.ctx)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, unfurlTimeout)
		defer cancel()
		c.unfurl(ctx, at, links, facts)
	}()
}

func (c *client) unfurl(ctx context.Context, at unfurlAt, links []string, facts map[string]any) {
	facts["cmd"], facts["hosts"] = "UNFURL", hostsOf(links)
	facts["account"], facts["nick"] = c.account, c.account
	res, err := c.rc.Emit(ctx, tcp.Event{Facts: facts})
	if err != nil {
		var denied *tcp.DeniedError
		if !errors.As(err, &denied) && !terminal(err) {
			c.log.Info("irc: an UNFURL run", zap.String("err", err.Error()))
		}
		return
	}
	if gjson.Get(res.Payload.Raw, "_txc.irc.res.action").String() != "allow" {
		return
	}
	for n, link := range links {
		// A link to an upload made here has its card from the upload's
		// record; any other is fetched, where this node fetches.
		k, ok := c.srv.uploadCard(ctx, c.rc.Tenant, link)
		if !ok && c.srv.unf.prev != nil {
			var fuel int64
			k, fuel, ok = c.srv.cardFor(ctx, c.rc.Tenant, link)
			c.rc.AddFuel(fuel)
		}
		if !ok {
			continue
		}
		k.N, k.URL = n, link
		if !c.appendCard(ctx, at, k) {
			return
		}
	}
}

// cardFor is link's card: kept, or fetched and kept, or, while another
// node fetches it, the one that node keeps. ok is false when there is
// none to be had just now.
func (s *server) cardFor(ctx context.Context, tenant, link string) (k card, fuel int64, ok bool) {
	key, lock := cardKeys(link)
	kept := func() (card, bool, error) {
		raw, found, err := s.kv.Get(ctx, tenant, clusterNS, key)
		if err != nil || !found {
			return card{}, false, err
		}
		var k card
		return k, json.Unmarshal(raw, &k) == nil, nil
	}
	if k, found, err := kept(); err != nil || found {
		return k, 1, found
	}
	owner := []byte(strconv.Quote(objectKey()))
	swapped, _, err := s.kv.CAS(ctx, tenant, clusterNS, lock, true, nil, owner, unfurlLockTTL)
	if err != nil {
		return card{}, 1, false
	}
	if !swapped {
		// Another node, or another line here, is fetching it: wait for its
		// card.
		wait := time.NewTimer(unfurlLockWait)
		defer wait.Stop()
		tick := time.NewTicker(unfurlPoll)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return card{}, 1, false
			case <-wait.C:
				return card{}, 1, false
			case <-tick.C:
				if k, found, err := kept(); err != nil || found {
					return k, 1, found
				}
			}
		}
	}
	defer func() { _ = s.kv.Delete(context.WithoutCancel(ctx), tenant, clusterNS, lock) }()
	if allowed, _ := s.unf.rate.Allow(tenant); !allowed {
		return card{}, 1, false
	}
	select {
	case s.unf.slots <- struct{}{}:
	case <-ctx.Done():
		return card{}, 1, false
	}
	k, fuel, ok = s.unf.prev.preview(ctx, link)
	<-s.unf.slots
	if !ok {
		return card{}, fuel, false
	}
	ttl := unfurlCardTTL
	if k.Err != "" {
		ttl = unfurlFailTTL
	}
	if raw, err := json.Marshal(k); err == nil {
		if err := s.kv.Set(ctx, tenant, clusterNS, key, raw, ttl); err != nil {
			s.log.Info("irc: keeping a link's card", zap.String("err", err.Error()))
		}
	}
	return k, fuel, true
}

// cardKeys are where link's card is kept, and the lock on fetching it.
func cardKeys(link string) (key, lock string) {
	sum := sha256.Sum256([]byte(link))
	h := hex.EncodeToString(sum[:16])
	return "unfurl." + h, "unfurl-lock." + h
}

// appendCard writes k to the message's log, and delivers it here and to
// the other nodes. It reports false if the message has gone (deleted, or
// its room with it), when there is no point in the rest.
func (c *client) appendCard(ctx context.Context, at unfurlAt, k card) bool {
	e, found, err := c.srv.entryAt(ctx, at.log, at.gen, at.seq)
	if err != nil {
		c.log.Warn("irc: reading a message to preview", zap.String("err", err.Error()))
		return false
	}
	if !found || (e.Type != typePrivmsg && e.Type != typeNotice) {
		return false // deleted while its links were looked at
	}
	data, _ := jsonMarshal(unfurlDoc{Seq: at.seq, Account: c.account, Card: fitCard(k)})
	var gen int64 // a room's log is written only at its generation (rooms.go)
	if at.ch != nil && at.ch.room {
		gen = at.gen
	}
	res, err := c.srv.appendLog(ctx, notebook.AppendReq{
		Ref: at.log, Type: typeUnfurl, Data: data, TTL: c.srv.cfg.historyTTL, IfGeneration: gen,
		ObjectKey: "unfurl." + strconv.FormatInt(at.seq, 36) + "." + strconv.Itoa(k.N),
	})
	var gerr *notebook.GenerationError
	if errors.As(err, &gerr) {
		if at.ch != nil && at.ch.room {
			c.net.lostRoom(at.ch.folded, gen)
		}
		return false
	}
	if err != nil {
		c.log.Warn("irc: appending a link's card to a log", zap.String("err", err.Error()))
		return false
	}
	if res.Existed {
		return true
	}
	typ := typeUnfurl
	if e, found, err := c.srv.entryAt(ctx, at.log, at.gen, at.seq); err == nil && found && e.Type == typeRedacted {
		// Deleted as the card was written: it goes too, and what is
		// delivered in its place, to keep the log's order, says nothing.
		if _, err := c.srv.eraseCard(ctx, at.log, at.gen, res.Seq, at.seq); err != nil {
			c.log.Warn("irc: deleting a link's card", zap.String("err", err.Error()))
		}
		typ, data = typeUnfurlGone, mustJSON(goneDoc{Seq: at.seq})
	}
	entry := notebook.Entry{Seq: res.Seq, At: res.At, Type: typ, Data: data}
	if at.ch != nil {
		at.ch.offer(res.Generation, entry)
		c.net.publishSaid(at.ch.folded, res, typ, data)
		c.rc.AddFuel(at.ch.fanOutFuel())
		return true
	}
	cv, err := c.net.open(ctx, c.account, at.peer, false)
	if err != nil {
		// Logged; the nodes holding the conversation read it.
		c.log.Warn("irc: opening a conversation", zap.String("err", err.Error()))
		return true
	}
	cv.offer(res.Generation, entry)
	c.net.publishDM(cv, res, typ, data)
	c.rc.AddFuel(1)
	return true
}

// eraseCards rewrites the cards of the message at seq, said at at, as
// typeUnfurlGone, and forgets the cards kept for its links: the next to
// post one has it fetched again. A card is written within unfurlTimeout
// of its message, so only the log's next stretch is read, and only its
// cards.
func (s *server) eraseCards(ctx context.Context, tenant string, log notebook.Ref, gen, seq int64, at time.Time) error {
	req := notebook.ReadReq{
		Ref: log, After: notebook.Cursor{Generation: gen, Seq: seq}, Type: typeUnfurl,
		Until: at.Add(unfurlTimeout + time.Minute), // a minute for the nodes' clocks
	}
	for range 10 {
		res, err := s.logs.Read(ctx, req)
		if err != nil {
			return err
		}
		for _, e := range res.Entries {
			var d unfurlDoc
			if json.Unmarshal(e.Data, &d) != nil || d.Seq != seq {
				continue
			}
			if _, err := s.eraseCard(ctx, log, gen, e.Seq, seq); err != nil {
				return err
			}
			key, _ := cardKeys(d.Card.URL)
			if err := s.kv.Delete(ctx, tenant, clusterNS, key); err != nil {
				return err
			}
		}
		if res.Next == (notebook.Cursor{}) {
			return nil
		}
		req.After = res.Next
	}
	return nil
}

// eraseCard rewrites the card at seq, of the message at of, as
// typeUnfurlGone; false if it is one already.
func (s *server) eraseCard(ctx context.Context, log notebook.Ref, gen, seq, of int64) (bool, error) {
	return s.logs.Rewrite(ctx, notebook.RewriteReq{
		Ref: log, Seq: seq, IfGeneration: gen, IfType: typeUnfurl, Type: typeUnfurlGone, Data: mustJSON(goneDoc{Seq: of}),
	})
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// sendCard tells c, if it asked to be told, a message's card: live, or in
// a history batch. author wrote the message: someone c's account has
// muted isn't heard here either.
func (c *client) sendCard(target, id, author string, at time.Time, k card, batch string) {
	if !c.has(capUnfurl) || (author != c.account && c.mutes(author)) {
		return
	}
	raw, err := json.Marshal(k)
	if err != nil {
		return
	}
	tags := map[string]string{unfurlTag: string(raw)}
	if c.has(capServerTime) {
		tags["time"] = at.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	if batch != "" {
		tags["batch"] = batch
	}
	c.send(tags, c.host, "UNFURL", target, id)
}

// unfurlLocked takes a card from a channel's log, in order: everyone here
// who was sent its message, and asked for cards, is sent it.
func (ch *channel) unfurlLocked(e notebook.Entry) {
	var d unfurlDoc
	if json.Unmarshal(e.Data, &d) != nil || d.Seq <= 0 {
		return
	}
	id := msgid(ch.chanID, ch.gen, d.Seq)
	for m, since := range ch.members {
		if d.Seq >= since {
			m.sendCard(ch.name, id, d.Account, e.At, d.Card, "")
		}
	}
}

// unfurlLocked takes a card from a conversation's log, in order, for both
// accounts' connections here.
func (cv *convo) unfurlLocked(e notebook.Entry) {
	var d unfurlDoc
	if json.Unmarshal(e.Data, &d) != nil || d.Seq <= 0 {
		return
	}
	id := msgid(cv.id, cv.gen, d.Seq)
	for _, m := range cv.net.clientsOf(cv.a, cv.b) {
		if m.hearsDM(cv.id) {
			m.sendCard(sentTo(d.Account, cv.a, cv.b), id, d.Account, e.At, d.Card, "")
		}
	}
}

// ---- finding links

// findLinks returns the http(s) links in text, each once, in order, at
// most maxUnfurlLinks, without their fragments: found as pause finds
// them (its internal/ui/links.go), so what it previews is what it shows
// as a link. A link runs to the next space or character no URL holds;
// punctuation that more likely ends the sentence (.,;:!?'*) is left off
// its end, and so is a closing bracket it didn't open.
func findLinks(s string) []string {
	var out []string
	lower := strings.ToLower(s)
	for i := 0; i < len(s) && len(out) < maxUnfurlLinks; {
		j := strings.Index(lower[i:], "http")
		if j < 0 {
			break
		}
		start := i + j
		rest := lower[start+4:]
		if !strings.HasPrefix(rest, "://") && !strings.HasPrefix(rest, "s://") {
			i = start + 4
			continue
		}
		if start > 0 {
			// Not the end of a word: "xhttp://" is no link.
			if r, _ := utf8.DecodeLastRuneInString(s[:start]); unicode.IsLetter(r) || unicode.IsDigit(r) {
				i = start + 4
				continue
			}
		}
		end := start
		for end < len(s) {
			r, size := utf8.DecodeRuneInString(s[end:])
			if unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune("<>\"`"+urlStops, r) {
				break
			}
			end += size
		}
		end = start + trimURL(s[start:end])
		i = max(end, start+4)
		link, _, _ := strings.Cut(s[start:end], "#")
		p, err := url.Parse(link)
		if err != nil || p.Host == "" || len(link) > maxUnfurlURL || !utf8.ValidString(link) {
			continue
		}
		if p.Scheme = strings.ToLower(p.Scheme); p.Scheme != "http" && p.Scheme != "https" {
			continue
		}
		dup := false
		for _, o := range out {
			dup = dup || o == link
		}
		if !dup {
			out = append(out, link)
		}
	}
	return out
}

// urlStops end a URL wherever they are: CJK punctuation, which text runs
// up against without a space.
const urlStops = "。、，！？（）「」『』【】《》〈〉"

// trimURL returns the length of u without the punctuation that ends a
// sentence rather than the URL.
func trimURL(u string) int {
	pairs := map[byte]byte{')': '(', ']': '[', '}': '{'}
	for u != "" {
		last := u[len(u)-1]
		if strings.IndexByte(".,;:!?'*", last) >= 0 {
			u = u[:len(u)-1]
			continue
		}
		if open, ok := pairs[last]; ok && strings.Count(u, string(open)) < strings.Count(u, string(last)) {
			u = u[:len(u)-1]
			continue
		}
		break
	}
	return len(u)
}

// hostsOf is the links' hosts, each once, lowercase: all the UNFURL run
// is told of them.
func hostsOf(links []string) []string {
	var out []string
	for _, l := range links {
		p, err := url.Parse(l)
		if err != nil {
			continue
		}
		h := strings.ToLower(p.Hostname())
		dup := false
		for _, o := range out {
			dup = dup || o == h
		}
		if !dup && h != "" {
			out = append(out, h)
		}
	}
	return out
}

// ---- the card

// Clips, in bytes, of what a page says of itself.
const (
	maxCardTitle = 200
	maxCardDesc  = 300
	maxCardSite  = 80
	maxCardURL   = 500 // the final and image URLs
	maxCardType  = 100
)

// fitCard keeps k within what a line's tags can carry: its image goes
// first, then its description, then its title.
func fitCard(k card) card {
	for _, drop := range []func(*card){nil, func(k *card) { k.Image = "" }, func(k *card) { k.Desc = "" }, func(k *card) { k.Title = "" }} {
		if drop != nil {
			drop(&k)
		}
		raw, _ := json.Marshal(k)
		if tagEscapedLen(string(raw)) <= unfurlTagBudget {
			return k
		}
	}
	return card{N: k.N, URL: k.URL, Size: k.Size, Err: k.Err}
}

// tagEscapedLen is len(s) as an IRCv3 tag value: ; space \ CR LF take two
// bytes.
func tagEscapedLen(s string) int {
	n := len(s)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ';', ' ', '\\', '\r', '\n':
			n++
		}
	}
	return n
}

// cleanCardText is a page's text as a card keeps it: control, format and
// bidi characters gone, whitespace collapsed, and clipped to max bytes,
// an ellipsis where it was cut.
func cleanCardText(s string, max int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1 // bidi overrides and isolates, zero-width marks, BOMs
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	return clip(s, max, "…")
}

// clip cuts s to at most max bytes on a rune boundary, with more in
// place of what was cut.
func clip(s string, max int, more string) string {
	if len(s) <= max {
		return s
	}
	cut := max - len(more)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimRight(s[:cut], " ") + more
}

// cleanCardURL is a URL a card names, or "": http(s), within maxCardURL,
// and with nothing in it a terminal would act on.
func cleanCardURL(s string) string {
	if len(s) > maxCardURL || !utf8.ValidString(s) {
		return ""
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) {
			return ""
		}
	}
	p, err := url.Parse(s)
	if err != nil || p.Host == "" || (p.Scheme != "http" && p.Scheme != "https") {
		return ""
	}
	return s
}

// unfurlSelectors are what a page is asked for: every place it may say
// its title, description, image and site name (as OnePony's unfurler
// asks), each matched in any case, og: tags written as name= too.
const unfurlSelectors = `{
 "title":          {"selector": "title", "text": true},
 "description":    {"selector": "meta[name='description' i]", "attr": "content"},
 "og_title":       {"selector": "meta[property='og:title' i], meta[name='og:title' i]", "attr": "content"},
 "og_description": {"selector": "meta[property='og:description' i], meta[name='og:description' i]", "attr": "content"},
 "og_image":       {"selector": "meta[property='og:image' i], meta[name='og:image' i], meta[property='og:image:url' i]", "attr": "content"},
 "og_site_name":   {"selector": "meta[property='og:site_name' i], meta[name='og:site_name' i]", "attr": "content"},
 "tw_title":       {"selector": "meta[name='twitter:title' i], meta[property='twitter:title' i]", "attr": "content"},
 "tw_description": {"selector": "meta[name='twitter:description' i], meta[property='twitter:description' i]", "attr": "content"},
 "tw_image":       {"selector": "meta[name='twitter:image' i], meta[property='twitter:image' i], meta[name='twitter:image:src' i]", "attr": "content"},
 "base":           {"selector": "base[href]", "attr": "href"}
}`

// pageCard fills in k from the values a page's tags gave (data, by
// unfurlSelectors' names): its title from og:, else twitter:, else
// <title>; its description likewise; its image from og:, else twitter:,
// resolved against its <base> or final URL; its site name from og:.
func pageCard(k card, data map[string]string, final string) card {
	first := func(names ...string) string {
		for _, n := range names {
			if v := strings.TrimSpace(data[n]); v != "" {
				return v
			}
		}
		return ""
	}
	k.Title = cleanCardText(first("og_title", "tw_title", "title"), maxCardTitle)
	k.Desc = cleanCardText(first("og_description", "tw_description", "description"), maxCardDesc)
	k.Site = cleanCardText(first("og_site_name"), maxCardSite)
	if img := first("og_image", "tw_image"); img != "" {
		base, err := url.Parse(final)
		if b := first("base"); err == nil && b != "" {
			if bu, err := base.Parse(strings.Join(strings.Fields(b), "")); err == nil && (bu.Scheme == "http" || bu.Scheme == "https") {
				base = bu
			}
		}
		if err == nil {
			if iu, err := base.Parse(strings.Join(strings.Fields(img), "")); err == nil {
				k.Image = cleanCardURL(iu.String())
			}
		}
	}
	return k
}

// fetchPreviewer is the previewer: the chassis's fetcher, through the
// node's egress guard, and its DOM extractor.
type fetchPreviewer struct {
	f      *fetch.Fetcher
	specs  []htmlextract.Spec
	limits htmlextract.Limits
}

func newFetchPreviewer(guard egress.Guard) (*fetchPreviewer, error) {
	return previewerWith(fetch.Options{Guard: guard})
}

// previewerWith is the previewer, fetching with o's guard (and, in tests,
// its resolver and dial).
func previewerWith(o fetch.Options) (*fetchPreviewer, error) {
	o.MaxBytes, o.MaxRedirects, o.Timeout = unfurlMaxBytes, 3, 5*time.Second
	// A page is read, its top at least; anything else is its headers.
	o.MediaTypes = []string{"text/html", "application/xhtml+xml"}
	o.Accept = "text/html,application/xhtml+xml;q=0.9,*/*;q=0.5"
	o.Prefix = true
	f, err := fetch.New(o)
	if err != nil {
		return nil, err
	}
	limits := htmlextract.DefaultLimits()
	specs, err := htmlextract.ParseSpecs(unfurlSelectors, limits)
	if err != nil {
		return nil, err
	}
	return &fetchPreviewer{f: f, specs: specs, limits: limits}, nil
}

// unfurlAgent is the User-Agent a preview's fetch says: what it is, and
// where to read about it.
func unfurlAgent(ctx context.Context) string {
	v, _ := ctx.Value(config.CtxKeyVersion).(string)
	if v == "" {
		v = "dev"
	}
	return "txco-unfurl/" + v + " (+https://www.thanks.computer)"
}

func (p *fetchPreviewer) preview(ctx context.Context, link string) (card, int64, bool) {
	fuel := processor.FuelCostHTMLExtract
	res, err := p.f.Get(ctx, fetch.Request{URL: link, UserAgent: unfurlAgent(ctx)})
	if err != nil {
		var fe *fetch.Error
		if !errors.As(err, &fe) {
			return card{}, fuel, false
		}
		fuel += perMiB(fe.Bytes)
		k := card{Status: fe.Status, Type: clip(cleanCardText(fe.ContentType, maxCardType), maxCardType, ""), Size: sizeOf(fe.Length)}
		if f := cleanCardURL(fe.FinalURL); f != "" && f != link {
			k.Final = f
		}
		switch fe.Code {
		case fetch.CodeUnsupportedType:
			if fe.ContentType == "" {
				k.Err = "no type"
			}
			// Otherwise not a page: its type and size are what it says.
		case fetch.CodeHTTPError:
			k.Err = "http " + strconv.Itoa(fe.Status)
		case fetch.CodeTimeout:
			k.Err = "timeout"
		case fetch.CodeDestinationDenied:
			k.Err = "refused"
		case fetch.CodeDNSFailed:
			k.Err = "no such host"
		case fetch.CodeConnectionFailed:
			k.Err = "unreachable"
		case fetch.CodeRedirectLimit:
			k.Err = "too many redirects"
		case fetch.CodeUnsupportedEncoding:
			k.Err = "unreadable"
		default:
			k.Err = "invalid"
		}
		return k, fuel, true
	}
	fuel += perMiB(res.Bytes)
	k := card{Status: res.Status, Type: clip(cleanCardText(res.ContentType, maxCardType), maxCardType, ""),
		Size: sizeOf(res.Length), More: res.Truncated && res.Length < 0}
	if k.Size < 0 {
		k.Size = int64(len(res.Body)) // all of it, or, with More, the most it is at least
	}
	final := cleanCardURL(res.FinalURL)
	if final != "" && final != link {
		k.Final = final
	}
	if final == "" {
		final = link
	}
	start := time.Now()
	out, err := htmlextract.Extract(ctx, headOf(res.Body), res.ContentType, p.specs, p.limits)
	fuel += (time.Since(start).Milliseconds() + 1) * processor.FuelCostHTMLExtractPerMs
	if err != nil {
		return k, fuel, true // a page too much to read: its type and size are something
	}
	var data map[string]any
	if json.Unmarshal(out.Data, &data) != nil {
		return k, fuel, true
	}
	vals := map[string]string{}
	for name, v := range data {
		if s, ok := v.(string); ok {
			vals[name] = s
		}
	}
	return pageCard(k, vals, final), fuel, true
}

// headOf is a page up to the end of its <head>, where everything a card
// says is: the rest isn't parsed, so a page of any length costs what its
// head does, and an <svg>'s <title> in its body isn't taken for its own.
// A page whose head doesn't end (or isn't ASCII-compatible) is read
// whole.
func headOf(page []byte) []byte {
	const end = "</head"
	for i := 0; i+len(end) <= len(page); {
		j := bytes.IndexByte(page[i:], '<')
		if j < 0 {
			break
		}
		i += j
		if i+len(end) <= len(page) && bytes.EqualFold(page[i:i+len(end)], []byte(end)) {
			return page[:i]
		}
		i++
	}
	return page
}

// sizeOf is a Content-Length as a card says it: -1 for none.
func sizeOf(n int64) int64 {
	if n < 0 {
		return -1
	}
	return n
}

// perMiB is the fuel for n bytes read: FuelCostHTMLPerMiB a started MiB.
func perMiB(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return (n + 1<<20 - 1) >> 20 * processor.FuelCostHTMLPerMiB
}
