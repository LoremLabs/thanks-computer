package irc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ergochat/irc-go/ircmsg"

	"github.com/loremlabs/thanks-computer/chassis/egress"
	_ "github.com/loremlabs/thanks-computer/chassis/egress/private"
	"github.com/loremlabs/thanks-computer/chassis/fetch"
)

// fakePreviewer stands in for the fetcher: each link's card is made up,
// or the one it was given, and every call is counted. With a gate, a call
// waits for it.
type fakePreviewer struct {
	mu    sync.Mutex
	calls []string
	cards map[string]card
	gate  chan struct{}
}

func (f *fakePreviewer) preview(ctx context.Context, link string) (card, int64, bool) {
	f.mu.Lock()
	f.calls = append(f.calls, link)
	gate := f.gate
	k, ok := f.cards[link]
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return card{}, 0, false
		}
	}
	if !ok {
		k = card{Status: 200, Type: "text/html", Size: 1234, Title: "the page at " + link}
	}
	return k, 50, true
}

func (f *fakePreviewer) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// unfurlRules is redactRules, and previews of every link.
func unfurlRules(facts map[string]any) (map[string]any, error) {
	if facts["cmd"] == "UNFURL" {
		return map[string]any{"action": "allow"}, nil
	}
	return redactRules(facts)
}

var unfurlCaps = append(slices.Clone(redactCaps), unfurlTag)

// previews gives s the fake previewer, and returns it.
func previews(s *server) *fakePreviewer {
	f := &fakePreviewer{cards: map[string]card{}}
	s.unf.prev = f
	return f
}

// cardOf reads an UNFURL line: its target, msgid and card.
func cardOf(t *testing.T, l string) (target, id string, k card) {
	t.Helper()
	m, err := ircmsg.ParseLine(l)
	if err != nil || m.Command != "UNFURL" || len(m.Params) != 2 {
		t.Fatalf("not an UNFURL: %q", l)
	}
	_, raw := m.GetTag(unfurlTag)
	if err := json.Unmarshal([]byte(raw), &k); err != nil {
		t.Fatalf("the card in %q: %v", l, err)
	}
	return m.Params[0], m.Params[1], k
}

// eventually waits for cond, or fails.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestUnfurl — a line with links gets a card for each, after it, from the
// server: to everyone in the channel who asked for cards, live and in
// history. The stack is asked once, told the hosts and nothing else of
// what was said. A link is fetched once, however often it is posted.
func TestUnfurl(t *testing.T) {
	h := newHarness(t, nil)
	fp := previews(h.srv)
	h.setRules(unfurlRules)
	alice, bob, carol := h.dial("alice"), h.dial("bob"), h.dial("carol")
	alice.signIn("alice", h.token("a", "chat-app"), unfurlCaps...)
	bob.signIn("bob", h.token("b", "chat-app"), unfurlCaps...)
	carol.signIn("carol", h.token("c", "chat-app"), redactCaps...)
	for _, c := range []*testClient{alice, bob, carol} {
		c.join("#lobby")
	}

	id := alice.say("#lobby", "look: https://example.com/a?b=secret#frag, and (http://Example.org/x).")
	for _, c := range []*testClient{alice, bob} {
		for n, want := range []string{"https://example.com/a?b=secret", "http://Example.org/x"} {
			target, mid, k := cardOf(t, c.expect(" UNFURL "))
			if target != "#lobby" || mid != id || k.N != n || k.URL != want || k.Title != "the page at "+want || k.Size != 1234 {
				t.Errorf("%s: card %d: %s %s %+v", c.name, n, target, mid, k)
			}
		}
	}
	carol.heardNo("UNFURL")

	runs := h.eventsWith("UNFURL")
	if len(runs) != 1 {
		t.Fatalf("%d UNFURL runs, want 1", len(runs))
	}
	f := runs[0]
	hosts, _ := f["hosts"].([]any)
	if len(hosts) != 2 || hosts[0] != "example.com" || hosts[1] != "example.org" ||
		f["target"] != "#lobby" || f["account"] != "alice" || f["room"] != false || f["private"] != false {
		t.Errorf("the run's facts = %v", f)
	}
	for k, v := range f {
		if b, _ := json.Marshal(v); k == "text" || strings.Contains(string(b), "secret") || strings.Contains(string(b), "/a") {
			t.Errorf("the run was told more than the hosts: %s = %s", k, b)
		}
	}

	// History: each card after its message, in the batch.
	got := bob.history("#lobby", "*")
	if len(got) != 3 || !strings.Contains(got[0], "PRIVMSG #lobby :look") ||
		!strings.Contains(got[1], " UNFURL #lobby "+id) || !strings.Contains(got[2], " UNFURL #lobby "+id) ||
		tag(got[1], "batch") == "" {
		t.Errorf("bob's history:\n%s", strings.Join(got, "\n"))
	}
	if got := strings.Join(carol.history("#lobby", "*"), "\n"); strings.Contains(got, "UNFURL") {
		t.Errorf("carol, who didn't ask, was sent cards:\n%s", got)
	}

	// Posted again, by anyone: the card kept, not fetched again.
	again := bob.say("#lobby", "https://example.com/a?b=secret")
	_, mid, k := cardOf(t, alice.expect(" UNFURL "))
	if mid != again || k.N != 0 || k.Title != "the page at https://example.com/a?b=secret" {
		t.Errorf("the second card: %s %+v", mid, k)
	}
	if calls := fp.called(); len(calls) != 2 {
		t.Errorf("fetched %v, want each link once", calls)
	}
}

// Without the stack's allow, nothing is fetched, and nobody is sent a card.
func TestUnfurlNeedsAllow(t *testing.T) {
	h := newHarness(t, nil)
	fp := previews(h.srv)
	h.setRules(redactRules)
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"), unfurlCaps...)
	bob.signIn("bob", h.token("b", "chat-app"), unfurlCaps...)
	alice.join("#lobby")
	bob.join("#lobby")
	alice.say("#lobby", "https://example.com/")
	eventually(t, "an UNFURL run", func() bool { return len(h.eventsWith("UNFURL")) == 1 })
	time.Sleep(50 * time.Millisecond)
	bob.heardNo("UNFURL")
	if calls := fp.called(); len(calls) != 0 {
		t.Errorf("fetched %v without an allow", calls)
	}
	// Nor for a line without a link, nor a NOTICE: no run at all.
	alice.say("#lobby", "no links here, http:// nor xhttps://example.com")
	alice.send("NOTICE #lobby :https://example.com/notice")
	bob.expect("NOTICE #lobby")
	if runs := h.eventsWith("UNFURL"); len(runs) != 1 {
		t.Errorf("%d UNFURL runs, want just the first", len(runs))
	}
}

// A message deleted while its links are fetched gets no card; and a card
// already given goes when its message does, from history.
func TestUnfurlDeleted(t *testing.T) {
	h := newHarness(t, nil)
	fp := previews(h.srv)
	fp.gate = make(chan struct{})
	h.setRules(unfurlRules)
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"), unfurlCaps...)
	bob.signIn("bob", h.token("b", "chat-app"), unfurlCaps...)
	alice.join("#lobby")
	bob.join("#lobby")
	lobby := chanRef("t1", chanID("#lobby"))

	id := alice.say("#lobby", "oops https://example.com/private")
	eventually(t, "the fetch", func() bool { return len(fp.called()) == 1 })
	alice.send("REDACT #lobby " + id)
	bob.expect(" REDACT #lobby " + id)
	close(fp.gate)
	time.Sleep(100 * time.Millisecond)
	bob.heardNo("UNFURL")
	for _, e := range h.logOf(lobby) {
		if e.Type == typeUnfurl {
			t.Errorf("a card for a deleted message: %s", e.Data)
		}
	}

	// One with its card, then deleted: history has neither.
	id2 := alice.say("#lobby", "this https://example.com/b")
	bob.expect(" UNFURL #lobby " + id2)
	key, _ := cardKeys("https://example.com/b")
	if _, found, _ := h.env.KV.Get(context.Background(), "t1", clusterNS, key); !found {
		t.Fatalf("the card isn't kept")
	}
	alice.send("REDACT #lobby " + id2)
	bob.expect(" REDACT #lobby " + id2)
	// The log keeps nothing of where it linked.
	gone := 0
	for _, e := range h.logOf(lobby) {
		if strings.Contains(string(e.Data), "example.com") || e.Type == typeUnfurl {
			t.Errorf("the log still has it: %s %s", e.Type, e.Data)
		}
		if e.Type == typeUnfurlGone {
			gone++
		}
	}
	if gone != 1 {
		t.Errorf("%d cards rewritten, want 1", gone)
	}
	if _, found, _ := h.env.KV.Get(context.Background(), "t1", clusterNS, key); found {
		t.Errorf("the card is still kept for the next to post it")
	}
	dave := h.dial("dave")
	dave.signIn("dave", h.token("d", "chat-app"), unfurlCaps...)
	dave.join("#lobby")
	if got := strings.Join(dave.history("#lobby", "*"), "\n"); strings.Contains(got, "UNFURL") || strings.Contains(got, "example.com") {
		t.Errorf("dave's history:\n%s", got)
	}
}

// In a conversation with one person, both of them get the card, its
// target whoever the message was sent to, as a REDACT's is.
func TestUnfurlDirect(t *testing.T) {
	h := newHarness(t, nil)
	previews(h.srv)
	h.setRules(unfurlRules)
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"), unfurlCaps...)
	bob.signIn("bob", h.token("b", "chat-app"), unfurlCaps...)
	id := alice.say("bob", "for you https://example.com/dm")
	for _, c := range []*testClient{alice, bob} {
		target, mid, k := cardOf(t, c.expect(" UNFURL "))
		if target != "bob" || mid != id || k.URL != "https://example.com/dm" {
			t.Errorf("%s: %s %s %+v", c.name, target, mid, k)
		}
	}
	f := h.eventsWith("UNFURL")
	if len(f) != 1 || f[0]["direct"] != true || f[0]["target"] != "bob" {
		t.Errorf("the run's facts = %v", f)
	}
	if got := bob.history("alice", "*"); len(got) != 2 || !strings.Contains(got[1], " UNFURL bob "+id) {
		t.Errorf("bob's history:\n%s", strings.Join(got, "\n"))
	}
}

// The node that took the message fetches; the card reaches the others'
// members through the relay.
func TestUnfurlAcrossNodes(t *testing.T) {
	h, a, b := newClusterHarness(t)
	fa, fb := previews(a), previews(b)
	h.setRules(unfurlRules)
	alice, bob := h.dialTo(a, "alice"), h.dialTo(b, "bob")
	alice.signIn("alice", h.token("a", "chat-app"), unfurlCaps...)
	bob.signIn("bob", h.token("b", "chat-app"), unfurlCaps...)
	alice.join("#lobby")
	bob.join("#lobby")
	id := alice.say("#lobby", "https://example.com/far")
	bob.expect("PRIVMSG #lobby")
	if _, mid, k := cardOf(t, bob.expect(" UNFURL ")); mid != id || k.URL != "https://example.com/far" {
		t.Errorf("bob, on the other node: %s %+v", mid, k)
	}
	if len(fa.called()) != 1 || len(fb.called()) != 0 {
		t.Errorf("fetched on a %v, on b %v", fa.called(), fb.called())
	}
	// Posted on the other node, it is the card kept: no fetch there.
	bob.say("#lobby", "https://example.com/far again")
	alice.expect(" UNFURL ")
	if len(fb.called()) != 0 {
		t.Errorf("b fetched %v", fb.called())
	}
}

func TestFindLinks(t *testing.T) {
	for in, want := range map[string][]string{
		"see https://w.org/a_(b)).":                           {"https://w.org/a_(b)"},
		"HTTPS://X.Y/Z, http://x.y/#only-a-fragment":          {"HTTPS://X.Y/Z", "http://x.y/"},
		"a https://a.b b https://a.b c":                       {"https://a.b"},
		"xhttps://no.pe ftp://no.pe http:// https:/no.pe":     nil,
		"1 http://a.b 2 http://c.d 3 http://e.f 4 http://g.h": {"http://a.b", "http://c.d", "http://e.f"},
		"日本語https://jp.example/パス。終わり":                        nil, // runs into letters: not a link
		"日本語 https://jp.example/パス。終わり":                       {"https://jp.example/パス"},
		"<https://angle.example/x>":                           {"https://angle.example/x"},
		"https://" + strings.Repeat("a", maxUnfurlURL) + ".b": nil,
	} {
		if got := findLinks(in); !slices.Equal(got, want) {
			t.Errorf("findLinks(%q) = %q, want %q", in, got, want)
		}
	}
	if got := hostsOf([]string{"https://A.example:8443/x", "http://a.example/y", "https://b.example"}); !slices.Equal(got, []string{"a.example", "b.example"}) {
		t.Errorf("hostsOf = %q", got)
	}
}

func TestCardText(t *testing.T) {
	for in, want := range map[string]string{
		"  A \n title\t ":                     "A title",
		"evil\u202egnp.exe":                   "evilgnp.exe",
		"bell\x07 and \x1b[31mred":            "bell and [31mred",
		"zero\u200bwidth \u2066isolate\u2069": "zerowidth isolate",
		strings.Repeat("é", 150):              strings.Repeat("é", 98) + "…",
		"\xff\xfeinvalid":                     "invalid",
	} {
		if got := cleanCardText(in, maxCardTitle); got != want {
			t.Errorf("cleanCardText(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"https://ok.example/i.png": "https://ok.example/i.png",
		"javascript:alert(1)":      "",
		"https://x.example/\x1b]8": "",
		"//no-scheme.example/i":    "",
	} {
		if got := cleanCardURL(in); got != want {
			t.Errorf("cleanCardURL(%q) = %q, want %q", in, got, want)
		}
	}

	// Too big for a line's tags: the image goes, then the description.
	k := card{URL: "https://x.example/" + strings.Repeat("a", 900), Final: "https://y.example/" + strings.Repeat("b", 480),
		Title: strings.Repeat("t ", 100), Desc: strings.Repeat("d ", 150), Image: "https://z.example/" + strings.Repeat("c", 480), Size: 1}
	k.URL += strings.Repeat("u", 2500) // past the budget with everything in
	fit := fitCard(k)
	raw, _ := json.Marshal(fit)
	if tagEscapedLen(string(raw)) > unfurlTagBudget || fit.Image != "" || fit.URL != k.URL {
		t.Errorf("fitCard kept %d bytes: image %q desc %d", tagEscapedLen(string(raw)), fit.Image, len(fit.Desc))
	}
	small := card{URL: "https://x.example/", Title: "t", Image: "https://x.example/i"}
	if fitCard(small) != small {
		t.Errorf("fitCard changed a card that fits")
	}
}

func TestPageCard(t *testing.T) {
	k := pageCard(card{}, map[string]string{
		"title": "<title> text", "og_title": " OG  title ", "tw_title": "tw",
		"description": "plain", "tw_description": "tw desc",
		"og_image": "/img/a b.png", "base": "https://cdn.example/base/",
		"og_site_name": "Site",
	}, "https://www.example/page")
	if k.Title != "OG title" || k.Desc != "tw desc" || k.Site != "Site" || k.Image != "https://cdn.example/img/ab.png" {
		t.Errorf("pageCard = %+v", k)
	}
	k = pageCard(card{}, map[string]string{"title": "Only", "tw_image": "rel.png", "base": "javascript:x"}, "https://h.example/d/p")
	if k.Title != "Only" || k.Image != "https://h.example/d/rel.png" || k.Desc != "" {
		t.Errorf("pageCard, plain = %+v", k)
	}
	if k = pageCard(card{}, map[string]string{"og_image": "data:image/png;base64,AAAA"}, "https://h.example/"); k.Image != "" {
		t.Errorf("a data: image kept: %q", k.Image)
	}
}

// The real previewer, against pages served here: a page's tags, a file's
// type and size without its body, an error, a redirect, and a page too
// big that is read from its top.
func TestFetchPreviewer(t *testing.T) {
	big := "<html><head><title>Big</title></head><body>" + strings.Repeat("<p>x</p>", 1<<18) + "</body></html>"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<html><head><title>Plain</title>
<meta property="og:title" content="The &amp; title">
<meta name="description" content="What it is.">
<meta property="og:image" content="/i.png">
<meta property="og:site_name" content="Example">
</head><body>hi</body></html>`)
		case "/file.pdf":
			w.Header().Set("Content-Type", "application/pdf")
			w.Header().Set("Content-Length", "48000000")
			w.WriteHeader(200)
			w.Write([]byte("%PDF-1.7 and then it stops"))
		case "/short":
			http.Redirect(w, r, "http://pub.example/page", http.StatusFound)
		case "/big":
			w.Header().Set("Content-Type", "text/html")
			w.(http.Flusher).Flush() // no Content-Length
			fmt.Fprint(w, big)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	guard, err := egress.Open("private", egress.Config{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := previewerWith(fetch.Options{
		Guard:    guard,
		Resolver: resolverFunc(func(string) []netip.Addr { return []netip.Addr{netip.MustParseAddr("93.184.215.14")} }),
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Listener.Addr().String())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for link, want := range map[string]card{
		"http://pub.example/page":     {Status: 200, Type: "text/html; charset=utf-8", Title: "The & title", Desc: "What it is.", Site: "Example", Image: "http://pub.example/i.png"},
		"http://pub.example/file.pdf": {Status: 200, Type: "application/pdf", Size: 48000000},
		"http://pub.example/gone":     {Status: 404, Type: "text/plain; charset=utf-8", Err: "http 404"},
		"http://pub.example/short":    {Status: 200, Type: "text/html; charset=utf-8", Final: "http://pub.example/page", Title: "The & title", Desc: "What it is.", Site: "Example", Image: "http://pub.example/i.png"},
		"http://pub.example/big":      {Status: 200, Type: "text/html", Size: unfurlMaxBytes, More: true, Title: "Big"},
	} {
		k, fuel, ok := p.preview(ctx, link)
		if want.Size == 0 && !want.More && want.Err == "" && want.Type != "application/pdf" {
			want.Size = k.Size // a page's own size: whatever it came to
		}
		if want.Err != "" {
			want.Size = k.Size
		}
		if !ok || k != want || fuel < 50 {
			t.Errorf("%s:\n got %+v (fuel %d, ok %v)\nwant %+v", link, k, fuel, ok, want)
		}
	}
	// A private address is refused, and says so.
	pp, _ := previewerWith(fetch.Options{
		Guard:    guard,
		Resolver: resolverFunc(func(string) []netip.Addr { return []netip.Addr{netip.MustParseAddr("10.0.0.1")} }),
	})
	if k, _, ok := pp.preview(ctx, "http://inside.example/"); !ok || k.Err != "refused" {
		t.Errorf("a private address: %+v %v", k, ok)
	}
	if _, err := newFetchPreviewer(guard); err != nil {
		t.Errorf("newFetchPreviewer: %v", err)
	}
}

func TestHeadOf(t *testing.T) {
	for in, want := range map[string]string{
		"<html><head><title>t</title></HEAD><body><svg><title>x</title></svg>": "<html><head><title>t</title>",
		"<title>no head end</title><p>body":                                    "<title>no head end</title><p>body",
		"<head></head":                                                         "<head>",
		"a < b </hea":                                                          "a < b </hea",
	} {
		if got := string(headOf([]byte(in))); got != want {
			t.Errorf("headOf(%q) = %q, want %q", in, got, want)
		}
	}
}

type resolverFunc func(host string) []netip.Addr

func (r resolverFunc) LookupNetIP(_ context.Context, _ string, host string) ([]netip.Addr, error) {
	return r(host), nil
}
