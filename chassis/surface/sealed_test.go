package surface

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// sf is a frame as a sealed share's publisher sends one: the header the
// hub reads, and what stands in here for the sealed body.
func sf(kind byte, n uint64, body string) []byte {
	b := make([]byte, sealedHeader, sealedHeader+len(body)+sealedTag)
	b[0], b[1] = sealedVersion, kind
	binary.BigEndian.PutUint64(b[3:], n)
	b = append(b, body...)
	return append(b, make([]byte, sealedTag)...)
}

const (
	whole    = kindFull | kindFirst | kindLast // a full screen in one frame
	wholeAll = whole | kindAll                 // one for everyone
)

type controller interface {
	Control(ctx context.Context, typ string, data []byte) error
}

func say(t *testing.T, c controller, typ, msg string) {
	t.Helper()
	if err := c.Control(context.Background(), typ, []byte(msg)); err != nil {
		t.Fatalf("%s %s: %v", typ, msg, err)
	}
}

// until reads frames until one that ok takes, and returns it.
func (r *reader) until(t *testing.T, what string, ok func(f frame) bool) frame {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case f, open := <-r.ch:
			if !open {
				t.Fatalf("ended, waiting for %s", what)
			}
			if ok(f) {
				return f
			}
		case <-deadline:
			t.Fatalf("never got %s", what)
		}
	}
}

type toldWatchers struct {
	Type  string   `json:"type"`
	Nicks []string `json:"nicks"`
	Who   []Who    `json:"who"`
	Rate  int      `json:"rate"`
	Burst int      `json:"burst"`
}

// told waits for the publisher to be told of n watchers that said hello.
func (r *reader) told(t *testing.T, n int) toldWatchers {
	t.Helper()
	var w toldWatchers
	r.until(t, "the watchers", func(f frame) bool {
		w = toldWatchers{}
		return f.text && json.Unmarshal(f.data, &w) == nil && w.Type == "watchers" && len(w.Who) == n
	})
	return w
}

func (r *reader) asked(t *testing.T) {
	t.Helper()
	r.until(t, "a request for a full screen", func(f frame) bool { return f.text && string(f.data) == `{"type":"keyframe"}` })
}

func isKeyMsg(f frame) bool {
	var m struct {
		Type string `json:"type"`
	}
	return f.text && json.Unmarshal(f.data, &m) == nil && m.Type == "key"
}

// sealedShare is a sealed share on h, and what its publisher hears.
func sealedShare(t *testing.T, h *Hub) (*Pub, *reader) {
	t.Helper()
	pub := mustShare(t, h, shareGrant("matt"))
	pr := read(pub)
	say(t, pub, "hello", `{"type":"hello","v":2}`)
	return pub, pr
}

// keyed is a watcher of pub's share on h that said hello and was given
// its box.
func keyed(t *testing.T, h *Hub, pub *Pub, pr *reader, account string) *Sub {
	t.Helper()
	w := mustWatch(t, h, watchGrant(account, "matt"))
	say(t, w, "hello", `{"type":"hello","v":2,"suite":1,"key":"key-of-`+account+`"}`)
	id := ""
	pr.until(t, account+" among the watchers", func(f frame) bool {
		var tw toldWatchers
		if !f.text || json.Unmarshal(f.data, &tw) != nil {
			return false
		}
		for _, who := range tw.Who {
			if who.Nick == account && who.Key == "key-of-"+account && who.ID == w.id {
				id = who.ID
			}
		}
		return id != ""
	})
	say(t, pub, "key", `{"type":"key","to":"`+id+`","box":"box-for-`+account+`"}`)
	return w
}

// TestSealedShare: a sealed share's publisher is told each watcher's key,
// the box it sends back reaches that watcher and no other, and frames go
// only to watchers who have their box. An older client, which never says
// hello, is sent nothing and told to upgrade.
func TestSealedShare(t *testing.T) {
	h := newHub(t, newMemStore(), "a", Limits{KeyEvery: 5 * time.Millisecond, HelloFor: 200 * time.Millisecond})
	pub, pr := sealedShare(t, h)
	if w := pr.until(t, "what it may send", func(f frame) bool {
		var tw toldWatchers
		return json.Unmarshal(f.data, &tw) == nil && tw.Rate > 0
	}); string(w.data) != `{"type":"watchers","nicks":[],"rate":262144,"burst":1048576}` {
		t.Fatalf("the publisher was told %s", w.data)
	}

	pat := mustWatch(t, h, watchGrant("pat", "matt"))
	old := mustWatch(t, h, watchGrant("old", "matt"))
	rp, ro := read(pat), read(old)
	pr.until(t, "both watchers", func(f frame) bool {
		var tw toldWatchers
		return json.Unmarshal(f.data, &tw) == nil && len(tw.Nicks) == 2
	})
	pr.quiet(t, 30*time.Millisecond) // nobody can open a full screen yet: none is asked for

	say(t, pat, "hello", `{"type":"hello","v":2,"suite":1,"key":"cGF0"}`)
	tw := pr.told(t, 1)
	if w := tw.Who[0]; w.Nick != "pat" || w.Key != "cGF0" || w.Suite != 1 || w.ID == "" || w.Have {
		t.Fatalf("who: %+v", tw.Who)
	}
	id := tw.Who[0].ID
	// A second hello doesn't change the key the publisher seals to.
	say(t, pat, "hello", `{"type":"hello","v":2,"suite":1,"key":"b3RoZXI="}`)
	pr.quiet(t, 30*time.Millisecond)

	say(t, pub, "key", `{"type":"key","to":"nobody","box":"eA=="}`)
	say(t, pub, "key", `{"type":"key","to":"`+id+`","box":"Ym94"}`)
	rp.want(t, true, `{"type":"key","box":"Ym94"}`)
	pr.asked(t) // now someone can open one
	// A watcher has one box.
	say(t, pub, "key", `{"type":"key","to":"`+id+`","box":"c2Vjb25k"}`)

	first, change := sf(wholeAll, 1, "the screen"), sf(0, 2, "a change")
	for _, f := range [][]byte{first, change} {
		if _, err := pub.Write(f); err != nil {
			t.Fatal(err)
		}
	}
	rp.want(t, false, string(first))
	rp.want(t, false, string(change))
	ro.quiet(t, 20*time.Millisecond)
	pr.quiet(t, 30*time.Millisecond) // and it is following: no more is asked

	// Hello again, a moment later, gets the box again and nothing else.
	say(t, pat, "hello", `{"type":"hello","v":2,"suite":1,"key":"cGF0"}`)
	rp.want(t, true, `{"type":"key","box":"Ym94"}`)

	// The older client is sent the one frame that has it say it needs
	// upgrading, and then its part is ended.
	ro.want(t, false, "\x02")
	ro.ended(t)
	if got := old.ExitReason(); got != ReasonUpgrade {
		t.Fatalf("the older client's reason is %q", got)
	}
}

// answering is a publisher that sends a full screen whenever it is asked
// for one, as a client does, and changes when the test says. It numbers
// what it sends.
type answering struct {
	t     *testing.T
	pub   *Pub
	mu    sync.Mutex
	n     uint64
	fulls int
	quiet bool // don't answer: as if the ask, or the answer, were lost
}

func answer(t *testing.T, pub *Pub, pr *reader) *answering {
	a := &answering{t: t, pub: pub}
	go func() {
		for f := range pr.ch {
			if f.text && string(f.data) == `{"type":"keyframe"}` {
				a.mu.Lock()
				quiet := a.quiet
				a.mu.Unlock()
				if !quiet {
					a.write(whole)
				}
			}
		}
	}()
	return a
}

func (a *answering) write(kind byte) []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.n++
	if kind&kindFull != 0 {
		a.fulls++
	}
	f := sf(kind, a.n, "frame")
	if _, err := a.pub.Write(f); err != nil {
		a.t.Errorf("writing: %v", err)
	}
	return f
}

func (a *answering) sent() (fulls int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.fulls
}

func (a *answering) hush(on bool) {
	a.mu.Lock()
	a.quiet = on
	a.mu.Unlock()
}

// isLive reports whether the hub has the watcher down as following.
func (w *Sub) isLive() bool {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	return w.live
}

func waitLive(t *testing.T, w *Sub) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !w.isLive() {
		if time.Now().After(deadline) {
			t.Fatal("the watcher was never sent a full screen")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestSlowWatcherCostsNobody: a watcher that falls behind is dropped to a
// full screen that is sent to it alone. One keeping up is sent every
// change and no full screen, and the one behind waits longer each time,
// whichever of its connections it is.
func TestSlowWatcherCostsNobody(t *testing.T) {
	lim := Limits{QueueFrames: 4, KeyEvery: 10 * time.Millisecond, WaitMax: 80 * time.Millisecond, LiveFor: time.Hour}
	h := newHub(t, newMemStore(), "a", lim)
	pub, pr := sealedShare(t, h)
	fast := keyed(t, h, pub, pr, "fast")
	rf := read(fast)
	rf.until(t, "its box", isKeyMsg)
	pr.asked(t)
	a := answer(t, pub, pr)
	rf.want(t, false, string(a.write(wholeAll)))

	for i := 1; i <= 3; i++ {
		// The slow account's next connection, which nobody reads yet.
		before := a.sent()
		slow := mustWatch(t, h, watchGrant("slow", "matt"))
		say(t, slow, "hello", `{"type":"hello","v":2,"suite":1,"key":"slow"}`)
		say(t, pub, "key", `{"type":"key","to":"`+slow.id+`","box":"box-for-slow"}`)
		waitLive(t, slow) // its first full screen, once its wait from last time has passed
		if i == 1 && a.sent() != before+1 {
			t.Fatalf("%d full screens were sent for one new watcher", a.sent()-before)
		}
		// The screen changes and it reads nothing: it falls behind.
		for range 8 {
			rf.want(t, false, string(a.write(0)))
		}
		if got := pub.s.waitsOf("slow"); got != i {
			t.Fatalf("connection %d: the hub counts %d times behind", i, got)
		}
		if slow.isLive() {
			t.Fatal("a watcher that fell behind is still down as following")
		}
		// Now it reads: it was told to start again, has its box, and what
		// comes next is a full screen, with nothing from before it.
		rs := read(slow)
		rs.want(t, true, `{"type":"resync"}`)
		rs.want(t, true, `{"type":"key","box":"box-for-slow"}`)
		if f := rs.next(t); f.text || f.data[1] != whole {
			t.Fatalf("after falling behind it was sent %q", f.data)
		}
		next := a.write(0)
		rf.want(t, false, string(next))
		rs.want(t, false, string(next))
		_ = slow.Close()
	}
	// The one keeping up was sent every change in order (each want above)
	// and so not one of the full screens the slow one needed.
	if a.sent() < 6 {
		t.Fatalf("only %d full screens were sent", a.sent())
	}
	rf.quiet(t, 30*time.Millisecond)
}

// TestSealedAsksAgain: the request for a full screen, or the full screen,
// may be lost, and a watcher sent nothing can't know to ask. The hub goes
// on asking until one is on its way, and then stops.
func TestSealedAsksAgain(t *testing.T) {
	h := newHub(t, newMemStore(), "a", Limits{KeyEvery: 10 * time.Millisecond, AskAgain: 30 * time.Millisecond})
	pub, pr := sealedShare(t, h)
	pat := keyed(t, h, pub, pr, "pat")
	rp := read(pat)
	rp.until(t, "its box", isKeyMsg)
	for range 4 {
		pr.asked(t) // and nothing is sent
	}
	first := sf(wholeAll, 1, "the screen")
	_, _ = pub.Write(first)
	rp.want(t, false, string(first))
	time.Sleep(15 * time.Millisecond) // an ask already on its way
	for len(pr.ch) > 0 {
		<-pr.ch
	}
	pr.quiet(t, 100*time.Millisecond)

	// A watcher that says a frame didn't follow waits like one that fell
	// behind; saying so again while it waits adds nothing.
	for range 5 {
		say(t, pat, "keyframe", `{"type":"keyframe"}`)
	}
	if got := pub.s.waitsOf("pat"); got != 1 {
		t.Fatalf("five asks in a row count as %d times behind", got)
	}
	rp.want(t, true, `{"type":"resync"}`)
	rp.want(t, true, `{"type":"key","box":"box-for-pat"}`)
	pr.asked(t)
}

// TestSealedFullScreens: a full screen for everyone (a new size) goes to
// watchers who are following too. One in several parts goes whole or not
// at all: a watcher who becomes able to take one partway through waits
// for the next.
func TestSealedFullScreens(t *testing.T) {
	h := newHub(t, newMemStore(), "a", Limits{KeyEvery: 5 * time.Millisecond})
	pub, pr := sealedShare(t, h)
	pat := keyed(t, h, pub, pr, "pat")
	rp := read(pat)
	rp.until(t, "its box", isKeyMsg)
	n := uint64(0)
	write := func(kind byte) string {
		n++
		f := sf(kind, n, "frame")
		if _, err := pub.Write(f); err != nil {
			t.Fatal(err)
		}
		return string(f)
	}
	rp.want(t, false, write(wholeAll))
	rp.want(t, false, write(0))

	// A new size, in three parts: pat, who is following, takes all three.
	for _, kind := range []byte{kindFull | kindFirst | kindAll, kindFull | kindAll, kindFull | kindLast | kindAll} {
		rp.want(t, false, write(kind))
	}
	rp.want(t, false, write(0))

	// A full screen for those waiting, in three parts. Sam gets the key
	// after the first has gone by.
	sam := mustWatch(t, h, watchGrant("sam", "matt"))
	rs := read(sam)
	say(t, sam, "hello", `{"type":"hello","v":2,"suite":1,"key":"sam"}`)
	write(kindFull | kindFirst)
	say(t, pub, "key", `{"type":"key","to":"`+sam.id+`","box":"box-for-sam"}`)
	rs.want(t, true, `{"type":"key","box":"box-for-sam"}`)
	write(kindFull)
	write(kindFull | kindLast)
	rp.want(t, false, write(0)) // pat was sent none of it
	rs.quiet(t, 20*time.Millisecond)
	if sam.isLive() {
		t.Fatal("a watcher is following after the end of a full screen whose start it wasn't sent")
	}
	// The next one, whole.
	for _, kind := range []byte{kindFull | kindFirst, kindFull, kindFull | kindLast} {
		rs.want(t, false, write(kind))
	}
	change := write(0)
	rp.want(t, false, change)
	rs.want(t, false, change)
}

// TestSealedOrNot: a share is sealed or it isn't, and a publisher that
// sends the other kind of frame, or one that isn't a frame, is ended.
func TestSealedOrNot(t *testing.T) {
	for name, frames := range map[string][][]byte{
		"an unsealed frame from a sealed share": {sf(wholeAll, 1, "x"), []byte("\x01 an old frame")},
		"an unsealed frame after hello":         {[]byte("\x01 an old frame")},
		"a kind there isn't":                    {sf(kindFirst, 1, "x")},
		"a frame too short to be sealed":        {sf(0, 1, "")[:sealedHeader+sealedTag-1]},
	} {
		h := newHub(t, newMemStore(), "a", Limits{})
		pub, _ := sealedShare(t, h)
		var err error
		for _, f := range frames {
			_, err = pub.Write(f)
		}
		if err == nil || pub.ExitReason() != ReasonBadFrame {
			t.Errorf("%s: %v, ended for %q", name, err, pub.ExitReason())
		}
	}
	// And one that began unsealed stays so: a later hello changes nothing.
	h := newHub(t, newMemStore(), "a", Limits{})
	pub := mustShare(t, h, shareGrant("matt"))
	if _, err := pub.Write([]byte("\x01 an old frame")); err != nil {
		t.Fatal(err)
	}
	say(t, pub, "hello", `{"type":"hello","v":2}`)
	if _, err := pub.Write(sf(wholeAll, 1, "x")); err == nil || pub.ExitReason() != ReasonBadFrame {
		t.Errorf("a sealed frame from an unsealed share: %v, ended for %q", err, pub.ExitReason())
	}
}

// TestSealedAcrossNodes: a watcher on another node is told of to the
// publisher with its key, gets its box, and is sent frames from then; a
// full screen crosses only to a node that asked; and a box, an ask or a
// frame the relay loses is made up for.
func TestSealedAcrossNodes(t *testing.T) {
	f, a, b := twoNodes(t, Limits{KeyEvery: 5 * time.Millisecond, Refresh: 40 * time.Millisecond})
	pub, pr := sealedShare(t, a)
	n := uint64(0)
	write := func(kind byte) string {
		n++
		fr := sf(kind, n, "frame")
		if _, err := pub.Write(fr); err != nil {
			t.Fatal(err)
		}
		return string(fr)
	}

	pat := keyed(t, b, pub, pr, "pat")
	rp := read(pat)
	rp.want(t, true, `{"type":"key","box":"box-for-pat"}`)
	pr.asked(t)
	rp.want(t, false, write(wholeAll))
	rp.want(t, false, write(0))

	// Someone on the publisher's own node needs a full screen: it does
	// not cross to the other, where pat is following.
	alex := keyed(t, a, pub, pr, "alex")
	ra := read(alex)
	ra.want(t, true, `{"type":"key","box":"box-for-alex"}`)
	pr.asked(t)
	before := f.count("b", MsgFrame)
	ra.want(t, false, write(whole))
	change := write(0)
	ra.want(t, false, change)
	rp.want(t, false, change)
	if got := f.count("b", MsgFrame) - before; got != 1 {
		t.Fatalf("%d frames crossed for a full screen nobody there needed and one change", got)
	}

	// A lost box: the watcher's node says, with the watchers it lists
	// each Refresh, that sam is without, and it is sent again. Losing it
	// leaves a hole in what the other node was sent, so pat starts again.
	var lost atomic.Int32
	f.lose(func(_ string, m Message) bool { return m.Kind == MsgBox && lost.Add(1) == 1 })
	sam := keyed(t, b, pub, pr, "sam")
	rs := read(sam)
	rs.until(t, "its box, sent again", isKeyMsg)
	if lost.Load() < 2 {
		t.Fatalf("%d boxes were sent", lost.Load())
	}
	f.lose(nil)
	rp.until(t, "its box again, after the hole", isKeyMsg)
	an := answer(t, pub, pr)
	an.mu.Lock()
	an.n = n
	an.mu.Unlock()
	waitLive(t, sam)
	waitLive(t, pat)
}

// TestSealedAskLostAcrossNodes: a watcher on another node that needs a
// full screen has its node ask the publisher's, and ask again if nothing
// comes.
func TestSealedAskLostAcrossNodes(t *testing.T) {
	f, a, b := twoNodes(t, Limits{KeyEvery: 5 * time.Millisecond, AskAgain: 20 * time.Millisecond, Refresh: time.Hour})
	pub, pr := sealedShare(t, a)
	var asks atomic.Int32
	f.lose(func(_ string, m Message) bool { return m.Kind == MsgKey && asks.Add(1) <= 3 })
	pat := keyed(t, b, pub, pr, "pat")
	rp := read(pat)
	rp.want(t, true, `{"type":"key","box":"box-for-pat"}`)
	answer(t, pub, pr)
	if f := rp.next(t); f.text || f.data[1] != whole {
		t.Fatalf("it was sent %q", f.data)
	}
	if got := asks.Load(); got < 4 {
		t.Fatalf("a full screen came after %d asks, with the first three lost", got)
	}
}

// waitsOf is how many times running an account has fallen behind.
func (s *share) waitsOf(account string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.waits[account]; w != nil {
		return w.n
	}
	return 0
}

// TestFullShareFitsPause: a share with as many watchers as it may have,
// each with the longest key and name a hello may give, is told of them
// in a message pause can read (its read limit is 256 KiB and 4096 bytes).
// A key that would take more is not passed on, however it is spelled.
func TestFullShareFitsPause(t *testing.T) {
	const pauseReads = 256<<10 + 4096
	h := newHub(t, newMemStore(), "a", Limits{})
	_, pr := sealedShare(t, h)
	key, _ := json.Marshal(strings.Repeat("k", maxHelloKey-2))
	n := h.lim.Watchers
	for i := range n {
		w := mustWatch(t, h, watchGrant(fmt.Sprintf("w%015d", i), "matt"))
		say(t, w, "hello", `{"type":"hello","v":2,"suite":1,"key":`+string(key)+`}`)
	}
	if _, err := h.Watch(context.Background(), watchGrant("one-too-many", "matt")); !errors.Is(err, ErrFull) {
		t.Fatalf("watcher %d: %v", n+1, err)
	}
	var size int
	pr.until(t, "every watcher", func(f frame) bool {
		var tw toldWatchers
		if !f.text || json.Unmarshal(f.data, &tw) != nil || len(tw.Who) != n {
			return false
		}
		size = len(f.data)
		return true
	})
	if size > pauseReads {
		t.Errorf("%d watchers are told in %d bytes, more than pause reads (%d)", n, size, pauseReads)
	}

	// Each spelling below takes more than maxHelloKey once told.
	h2 := newHub(t, newMemStore(), "a", Limits{})
	_, pr2 := sealedShare(t, h2)
	for i, k := range []string{strings.Repeat("k", maxHelloKey-1), strings.Repeat("<", maxHelloKey/6+1), strings.Repeat("\x01", maxHelloKey/6+1)} {
		w := mustWatch(t, h2, watchGrant(fmt.Sprintf("long%d", i), "matt"))
		b, _ := json.Marshal(map[string]any{"type": "hello", "v": 2, "suite": 1, "key": k})
		say(t, w, "hello", string(b))
	}
	say(t, mustWatch(t, h2, watchGrant("short", "matt")), "hello", `{"type":"hello","v":2,"suite":1,"key":"key-of-short"}`)
	pr2.until(t, "short among the watchers", func(f frame) bool {
		var tw toldWatchers
		if !f.text || json.Unmarshal(f.data, &tw) != nil || !slices.ContainsFunc(tw.Who, func(w Who) bool { return w.Nick == "short" }) {
			return false
		}
		if len(tw.Who) != 1 {
			t.Errorf("told of %d watchers, wanted only short", len(tw.Who))
		}
		return true
	})
}
