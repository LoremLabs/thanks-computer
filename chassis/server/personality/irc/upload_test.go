package irc

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ergochat/irc-go/ircmsg"

	"github.com/loremlabs/thanks-computer/chassis/uploads"
)

// fakeStore keeps nothing, and says what it was asked.
type fakeStore struct {
	mu      sync.Mutex
	puts    []string // keys
	deleted []string
}

func (f *fakeStore) Put(_ context.Context, key string, size int64, typ string, _ time.Duration) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts = append(f.puts, key)
	return "https://store.example/put/" + key + "?size=" + strconv.FormatInt(size, 10) + "&type=" + typ, nil
}

func (f *fakeStore) Get(_ context.Context, key, _ string, _ time.Duration) (string, error) {
	return "https://store.example/get/" + key, nil
}

func (f *fakeStore) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, key)
	return nil
}

func (f *fakeStore) gone() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.deleted)
}

const linkPrefix = "https://chat.example/i/"

var uploadLimits = uploads.Limits{Max: 1 << 20, PerDay: 2, BytesPerDay: -1, TTL: 24 * time.Hour}

// withUploads gives h's server uploads on a fake store, and returns it.
func withUploads(h *harness) *fakeStore {
	f := &fakeStore{}
	h.srv.uploads = uploads.New(f, h.env.KV, "_txc.uploads", uploadLimits, nil)
	return f
}

// uploadRules is unfurlRules, and uploads anywhere, with links on
// linkPrefix.
func uploadRules(facts map[string]any) (map[string]any, error) {
	if facts["cmd"] == "UPLOAD" {
		return map[string]any{"action": "allow", "link": linkPrefix}, nil
	}
	return unfurlRules(facts)
}

var uploadCaps = append(slices.Clone(unfurlCaps), uploadTag)

// uploaded reads an UPLOAD answer: where to put the bytes, the link, and
// until when it lasts.
func uploaded(t *testing.T, l string) (put, link string, until int64) {
	t.Helper()
	m, err := ircmsg.ParseLine(l)
	if err != nil || m.Command != "UPLOAD" || len(m.Params) != 4 {
		t.Fatalf("not an UPLOAD answer: %q", l)
	}
	_, put = m.GetTag(uploadTag)
	until, _ = strconv.ParseInt(m.Params[3], 10, 64)
	return put, m.Params[2], until
}

// An upload is answered with where to put it, in the tag, and its link;
// a line with the link has a card from the upload, nothing fetched; and
// deleting the line deletes the upload.
func TestUpload(t *testing.T) {
	h := newHarness(t, nil)
	fp := previews(h.srv)
	store := withUploads(h)
	h.setRules(uploadRules)
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"), uploadCaps...)
	bob.signIn("bob", h.token("b", "chat-app"), unfurlCaps...)
	alice.join("#lobby")
	bob.join("#lobby")

	alice.send("UPLOAD #lobby r1 image/png 1234")
	put, link, until := uploaded(t, alice.expect(" UPLOAD #lobby r1 "))
	if !strings.HasPrefix(put, "https://store.example/put/") || !strings.Contains(put, "size=1234") || !strings.Contains(put, "type=image/png") {
		t.Errorf("put to %q", put)
	}
	tok, ok := uploads.TokenOf(link)
	if !ok || link != linkPrefix+tok || strings.Contains(put, tok) {
		t.Errorf("the link %q, put %q", link, put)
	}
	if d := until - time.Now().Unix(); d < int64(23*time.Hour/time.Second) || d > int64(25*time.Hour/time.Second) {
		t.Errorf("until %d, %ds from now", until, d)
	}
	runs := h.eventsWith("UPLOAD")
	if len(runs) != 1 {
		t.Fatalf("%d UPLOAD runs", len(runs))
	}
	if f := runs[0]; f["channel"] != "#lobby" || f["account"] != "alice" || f["type"] != "image/png" || f["size"] != float64(1234) && f["size"] != int64(1234) {
		t.Errorf("the run's facts: %v", f)
	}

	id := alice.say("#lobby", "look "+link)
	_, mid, k := cardOf(t, bob.expect(" UNFURL "))
	if mid != id || k.URL != link || k.Type != "image/png" || k.Size != 1234 || k.Until != until || k.Final != "" || k.Status != 200 {
		t.Errorf("the card: %s %+v", mid, k)
	}
	if calls := fp.called(); len(calls) != 0 {
		t.Errorf("fetched %v: an upload's link is never fetched", calls)
	}

	// The same token after another host is no upload: fetched as any link.
	alice.say("#lobby", "https://evil.example/i/"+tok)
	_, _, k = cardOf(t, bob.expect(" UNFURL "))
	if k.Until != 0 || k.Type == "image/png" {
		t.Errorf("another host's card: %+v", k)
	}

	// Someone else's line with the link, deleted: the upload stays.
	other := bob.say("#lobby", "again "+link)
	bob.send("REDACT #lobby " + other)
	bob.expect(" REDACT #lobby " + other)
	if _, ok, _ := h.srv.uploads.ForLink(context.Background(), "t1", link); !ok || len(store.gone()) != 0 {
		t.Errorf("bob's deletion took alice's upload: %v", store.gone())
	}

	// Alice's, deleted: the link stops, and its bytes go.
	alice.send("REDACT #lobby " + id)
	bob.expect(" REDACT #lobby " + id)
	if _, ok, _ := h.srv.uploads.ForLink(context.Background(), "t1", link); ok {
		t.Error("the link still opens")
	}
	if gone := store.gone(); len(gone) != 1 || gone[0] != store.puts[0] {
		t.Errorf("deleted %v, want %v", gone, store.puts)
	}
}

// What is refused, and how.
func TestUploadRefused(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(uploadRules)
	alice, old := h.dial("alice"), h.dial("old")
	alice.signIn("alice", h.token("a", "chat-app"), uploadCaps...)
	old.signIn("old", h.token("o", "chat-app"), unfurlCaps...)
	alice.join("#lobby")

	old.send("UPLOAD #lobby r1 image/png 10")
	old.expect(" 421 old UPLOAD ")

	// No uploads on this node.
	alice.send("UPLOAD #lobby r1 image/png 10")
	alice.expect("FAIL UPLOAD DISABLED #lobby r1 ")

	withUploads(h)
	for _, c := range []struct{ line, want string }{
		{"UPLOAD #lobby r2 image/svg+xml 10", "FAIL UPLOAD BAD_TYPE #lobby r2 "},
		{"UPLOAD #lobby r3 text/html 10", "FAIL UPLOAD BAD_TYPE #lobby r3 "},
		{"UPLOAD #lobby r4 image/png 2000000", "FAIL UPLOAD TOO_LARGE #lobby r4 "},
		{"UPLOAD #lobby r5 image/png 0", "FAIL UPLOAD TOO_LARGE #lobby r5 "},
		{"UPLOAD #den r6 image/png 10", "FAIL UPLOAD INVALID_TARGET #den r6 "},
		{"UPLOAD alice r7 image/png 10", "FAIL UPLOAD INVALID_TARGET alice r7 "},
		{"UPLOAD #lobby r8! image/png 10", "FAIL UPLOAD INVALID_PARAMS #lobby "},
		{"UPLOAD #lobby r9 image/png", " 461 alice UPLOAD "},
	} {
		alice.send(c.line)
		alice.expect(c.want)
	}

	// The account's day: two, then no more.
	alice.send("UPLOAD bob d1 image/png 10")
	alice.expect(" UPLOAD bob d1 https://")
	alice.send("UPLOAD bob d2 image/png 10")
	alice.expect(" UPLOAD bob d2 https://")
	alice.send("UPLOAD bob d3 image/png 10")
	alice.expect("FAIL UPLOAD LIMIT bob d3 ")
	if f := h.eventsWith("UPLOAD"); f[len(f)-1]["direct"] != true || f[len(f)-1]["target"] != "bob" {
		t.Errorf("a direct upload's facts: %v", f[len(f)-1])
	}

	// The rules: not allowed; allowed with no link, or a link that isn't one.
	h.setRules(unfurlRules)
	alice.send("UPLOAD #lobby n1 image/png 10")
	alice.expect("FAIL UPLOAD NOT_ALLOWED #lobby n1 ")
	for _, link := range []string{"", "http://chat.example/i/", "https://chat.example/i"} {
		h.setRules(func(facts map[string]any) (map[string]any, error) {
			if facts["cmd"] == "UPLOAD" {
				return map[string]any{"action": "allow", "link": link}, nil
			}
			return unfurlRules(facts)
		})
		alice.send("UPLOAD #lobby n2 image/png 10")
		alice.expect("FAIL UPLOAD DISABLED #lobby n2 ")
	}
}

// In a conversation with one person, the upload's link is a link like any
// other, with its card for both.
func TestUploadDirect(t *testing.T) {
	h := newHarness(t, nil)
	previews(h.srv)
	withUploads(h)
	h.setRules(uploadRules)
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"), uploadCaps...)
	bob.signIn("bob", h.token("b", "chat-app"), unfurlCaps...)
	alice.send("UPLOAD bob r1 image/webp 99")
	_, link, _ := uploaded(t, alice.expect(" UPLOAD bob r1 "))
	alice.say("bob", link)
	for _, c := range []*testClient{alice, bob} {
		if _, _, k := cardOf(t, c.expect(" UNFURL ")); k.Type != "image/webp" || k.Size != 99 {
			t.Errorf("%s's card: %+v", c.name, k)
		}
	}
}
