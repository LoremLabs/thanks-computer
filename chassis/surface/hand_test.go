package surface

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// handed is a sealed share with typing on, and what its publisher hears.
func typing(lim Limits) Limits {
	lim.Input = true
	if lim.KeyEvery == 0 {
		lim.KeyEvery = 5 * time.Millisecond
	}
	return lim
}

func isType(typ string) func(frame) bool {
	return func(f frame) bool {
		var m struct {
			Type string `json:"type"`
		}
		return f.text && json.Unmarshal(f.data, &m) == nil && m.Type == typ
	}
}

// silent fails the test if the publisher hears an input or a hand within
// d. (It may hear other things: a watcher still wants its full screen.)
func (r *reader) silent(t *testing.T, d time.Duration) {
	t.Helper()
	if got := r.count(d); got != 0 {
		t.Fatalf("heard %d inputs or hands, wanted none", got)
	}
}

// count is how many inputs and hands the publisher hears within d.
func (r *reader) count(d time.Duration) (n int) {
	end := time.After(d)
	for {
		select {
		case f, ok := <-r.ch:
			if !ok {
				return n
			}
			if isType("input")(f) || isType("hand")(f) {
				n++
			}
		case <-end:
			return n
		}
	}
}

// heard reads what the publisher hears until the next input or hand.
func (r *reader) heard(t *testing.T) string {
	t.Helper()
	return string(r.until(t, "what a watcher sent", func(f frame) bool {
		return isType("input")(f) || isType("hand")(f)
	}).data)
}

// TestTyping: the publisher names one watcher, and what that watcher
// sends reaches it, in order, a hand before any input that waits. What
// anyone else sends doesn't, nor what the one named sent before it was
// named. A note reaches the watcher it is for and no other.
func TestTyping(t *testing.T) {
	h := newHub(t, newMemStore(), "a", typing(Limits{}))
	pub, pr := sealedShare(t, h)
	if tw := pr.told(t, 0); tw.Type != "watchers" {
		t.Fatalf("told %+v", tw)
	}
	pat := keyed(t, h, pub, pr, "pat")
	sam := keyed(t, h, pub, pr, "sam")
	rp, rs := read(pat), read(sam)
	rp.until(t, "pat's box", isKeyMsg)
	rs.until(t, "sam's box", isKeyMsg)

	// Nobody is named yet: nothing is carried.
	say(t, pat, "input", `{"type":"input","data":"early"}`)
	say(t, pub, "open", `{"type":"open","to":"`+pat.id+`"}`)
	say(t, sam, "input", `{"type":"input","data":"not-yours"}`)
	say(t, pat, "input", `{"type":"input","data":"one"}`)
	say(t, pat, "input", `{"type":"input","data":"two"}`)
	if got, want := pr.heard(t), `{"type":"input","from":"`+pat.id+`","data":"one"}`; got != want {
		t.Fatalf("heard %s, want %s", got, want)
	}
	if got, want := pr.heard(t), `{"type":"input","from":"`+pat.id+`","data":"two"}`; got != want {
		t.Fatalf("heard %s, want %s", got, want)
	}

	// A hand goes before input that is waiting. (Nothing reads the
	// publisher's end while these are sent.)
	pub.s.mu.Lock()
	pub.s.inputLocked(pat.id, false, "typed")
	pub.s.inputLocked(pat.id, true, "release")
	pub.s.mu.Unlock()
	pub.s.signal()
	if got := pr.heard(t); !strings.Contains(got, `"type":"hand"`) || !strings.Contains(got, `"release"`) {
		t.Fatalf("heard %s first, want the hand", got)
	}
	if got := pr.heard(t); !strings.Contains(got, `"typed"`) {
		t.Fatalf("heard %s, want the input", got)
	}

	// Naming another drops what the first sent and wasn't read, and what
	// it sends from then on.
	pub.s.mu.Lock()
	pub.s.inputLocked(pat.id, false, "stale")
	pub.s.mu.Unlock()
	say(t, pub, "open", `{"type":"open","to":"`+sam.id+`"}`)
	say(t, pat, "input", `{"type":"input","data":"late"}`)
	say(t, sam, "input", `{"type":"input","data":"sam-now"}`)
	if got := pr.heard(t); !strings.Contains(got, `"sam-now"`) || !strings.Contains(got, sam.id) {
		t.Fatalf("heard %s, want sam's", got)
	}
	say(t, pub, "open", `{"type":"open"}`)
	say(t, sam, "input", `{"type":"input","data":"closed"}`)
	pr.silent(t, 50*time.Millisecond)

	// A note is for one watcher.
	say(t, pub, "note", `{"type":"note","to":"`+pat.id+`","data":"for-pat"}`)
	rp.want(t, true, `{"type":"note","data":"for-pat"}`)
	rs.quiet(t, 50*time.Millisecond)

	// What may not be sent.
	for _, bad := range []struct {
		c        controller
		typ, msg string
	}{
		{pat, "input", `{"type":"input"}`},
		{pat, "input", `{"type":"input","data":"` + strings.Repeat("x", maxInputText+1) + `"}`},
		{pat, "hand", `{"type":"hand","data":"` + strings.Repeat("x", maxHandText+1) + `"}`},
		{pub, "note", `{"type":"note","data":"nobody"}`},
		{pub, "note", `{"type":"note","to":"x","data":"` + strings.Repeat("x", maxInputText+1) + `"}`},
	} {
		if err := bad.c.Control(context.Background(), bad.typ, []byte(bad.msg)); err == nil {
			t.Errorf("%s %.40s was taken", bad.typ, bad.msg)
		}
	}
}

// TestTypingAllowance: input past what a watcher's connection may send is
// dropped, and its hand still arrives: stopping is never held up by
// typing. So is input past what may wait for the publisher.
func TestTypingAllowance(t *testing.T) {
	h := newHub(t, newMemStore(), "a", typing(Limits{InputRate: 1, InputBurst: 30, InputQueue: 2}))
	pub, pr := sealedShare(t, h)
	pat := keyed(t, h, pub, pr, "pat")
	say(t, pub, "open", `{"type":"open","to":"`+pat.id+`"}`)

	// 50 characters, of which 30 are allowed: three arrive, and so does
	// the hand sent after the two that didn't. (Each is read before the
	// next is sent: only two may wait for the publisher, here.)
	ten := strings.Repeat("k", 10)
	for i := 0; i < 3; i++ {
		say(t, pat, "input", `{"type":"input","data":"`+ten+`"}`)
		if got := pr.heard(t); !strings.Contains(got, `"type":"input"`) || !strings.Contains(got, ten) {
			t.Fatalf("heard %s, want input %d", got, i)
		}
	}
	for i := 0; i < 2; i++ {
		say(t, pat, "input", `{"type":"input","data":"`+ten+`"}`)
	}
	say(t, pat, "hand", `{"type":"hand","data":"release"}`)
	if got := pr.heard(t); !strings.Contains(got, `"type":"hand"`) {
		t.Fatalf("heard %s, want the hand: the input before it was over the allowance", got)
	}
	pr.silent(t, 50*time.Millisecond)

	// Hands have their own, small allowance: one was spent above.
	for i := 0; i < 3*handRate; i++ {
		say(t, pat, "hand", `{"type":"hand","data":"h"}`)
	}
	if n := pr.count(50 * time.Millisecond); n != handRate-1 {
		t.Fatalf("%d hands arrived, want %d", n, handRate-1)
	}

	// Only so much waits for a publisher that isn't reading: of inputs,
	// and, apart from them, of hands.
	s := pub.s
	s.mu.Lock()
	for i := 0; i < 10; i++ {
		s.inputLocked(pat.id, false, "typed")
		s.inputLocked(pat.id, true, "hand")
	}
	waiting, handsWaiting := len(s.inq), len(s.handq)
	s.inq, s.handq = nil, nil
	s.mu.Unlock()
	if waiting != 2 || handsWaiting != handRoom {
		t.Fatalf("%d inputs and %d hands waited, want 2 and %d", waiting, handsWaiting, handRoom)
	}

	// A watcher without its box sends nothing.
	sam := mustWatch(t, h, watchGrant("sam", "matt"))
	say(t, sam, "hello", `{"type":"hello","v":2,"suite":1,"key":"k"}`)
	say(t, pub, "open", `{"type":"open","to":"`+sam.id+`"}`)
	say(t, sam, "input", `{"type":"input","data":"no-box"}`)
	pr.until(t, "sam among the watchers", isType("watchers"))
	pr.silent(t, 50*time.Millisecond)
}

// TestTypingOff: without Limits.Input the messages are unknown, and the
// publisher isn't told it may hand its keyboard over.
func TestTypingOff(t *testing.T) {
	h := newHub(t, newMemStore(), "a", Limits{KeyEvery: 5 * time.Millisecond})
	pub, pr := sealedShare(t, h)
	pat := keyed(t, h, pub, pr, "pat")
	var told struct {
		Input bool `json:"input"`
	}
	pub.s.mu.Lock()
	pub.s.watchers = true
	pub.s.mu.Unlock()
	pub.s.signal()
	f := pr.until(t, "the watchers", isType("watchers"))
	if json.Unmarshal(f.data, &told); told.Input {
		t.Fatal("the publisher was told it may hand its keyboard over")
	}
	for _, m := range []struct {
		c        controller
		typ, msg string
	}{
		{pub, "open", `{"type":"open","to":"` + pat.id + `"}`},
		{pub, "note", `{"type":"note","to":"` + pat.id + `","data":"x"}`},
		{pat, "input", `{"type":"input","data":"x"}`},
		{pat, "hand", `{"type":"hand","data":"x"}`},
	} {
		if err := m.c.Control(context.Background(), m.typ, []byte(m.msg)); err == nil || !strings.Contains(err.Error(), "unknown control type") {
			t.Errorf("%s: %v", m.typ, err)
		}
	}

	// On, it is told.
	on := newHub(t, newMemStore(), "a", typing(Limits{}))
	_, pr2 := sealedShare(t, on)
	pr2.until(t, "the watchers, saying it may", func(f frame) bool {
		told.Input = false
		return isType("watchers")(f) && json.Unmarshal(f.data, &told) == nil && told.Input
	})
}

// TestTypingAcrossNodes: a watcher on another node than the publisher's
// is heard like one on its own, and is sent its notes.
func TestTypingAcrossNodes(t *testing.T) {
	f, a, b := twoNodes(t, typing(Limits{Refresh: 40 * time.Millisecond}))
	pub, pr := sealedShare(t, a)
	pat := keyed(t, b, pub, pr, "pat")
	sam := keyed(t, b, pub, pr, "sam")
	rp, rs := read(pat), read(sam)
	rp.until(t, "pat's box", isKeyMsg)
	rs.until(t, "sam's box", isKeyMsg)

	say(t, pub, "open", `{"type":"open","to":"`+pat.id+`"}`)
	say(t, sam, "input", `{"type":"input","data":"not-yours"}`)
	say(t, pat, "input", `{"type":"input","data":"one"}`)
	say(t, pat, "input", `{"type":"input","data":"two"}`)
	say(t, pat, "hand", `{"type":"hand","data":"release"}`)
	var got []string
	for len(got) < 3 {
		got = append(got, pr.heard(t))
	}
	all := strings.Join(got, "\n")
	one, two := strings.Index(all, `"one"`), strings.Index(all, `"two"`)
	if one < 0 || two < one || !strings.Contains(all, `"type":"hand","from":"`+pat.id+`","data":"release"`) || strings.Contains(all, "not-yours") {
		t.Fatalf("heard:\n%s", all)
	}
	pr.silent(t, 50*time.Millisecond)
	if n := f.count("a", MsgInput); n != 3 {
		t.Fatalf("%d inputs crossed, want 3 (sam's is dropped where the publisher is)", n)
	}

	say(t, pub, "note", `{"type":"note","to":"`+pat.id+`","data":"for-pat"}`)
	rp.until(t, "pat's note", func(f frame) bool { return string(f.data) == `{"type":"note","data":"for-pat"}` })
	rs.quiet(t, 50*time.Millisecond)

	// From a node the share hasn't listed, or of a watcher it hasn't,
	// nothing is taken.
	up, _ := json.Marshal(upDoc{From: pat.id, Data: "forged"})
	a.deliver(Message{Kind: MsgInput, Tenant: pub.s.tenant, Share: pub.s.id, From: "elsewhere", Data: up})
	up, _ = json.Marshal(upDoc{From: "nobody", Data: "forged"})
	say(t, pub, "open", `{"type":"open","to":"nobody"}`)
	a.deliver(Message{Kind: MsgInput, Tenant: pub.s.tenant, Share: pub.s.id, From: "b", Data: up})
	pr.silent(t, 50*time.Millisecond)
}

// TestHandsFromAnyone: a publisher that asks for every watcher's hands
// hears a hand from any of them, named or not, and still no input but
// the named one's. One that doesn't ask hears as before. Naming another
// watcher then keeps the hands that were waiting, and drops the input.
func TestHandsFromAnyone(t *testing.T) {
	h := newHub(t, newMemStore(), "a", typing(Limits{}))
	pub, pr := sealedShare(t, h)
	if tw := pr.told(t, 0); tw.Type != "watchers" {
		t.Fatalf("told %+v", tw)
	}
	pat := keyed(t, h, pub, pr, "pat")
	sam := keyed(t, h, pub, pr, "sam")
	rp, rs := read(pat), read(sam)
	rp.until(t, "pat's box", isKeyMsg)
	rs.until(t, "sam's box", isKeyMsg)

	// As it was: nobody named, nothing heard, a hand included.
	say(t, sam, "hand", `{"type":"hand","data":"take"}`)
	pr.silent(t, 50*time.Millisecond)

	// Every watcher's hands, and nobody's input.
	say(t, pub, "open", `{"type":"open","hands":true}`)
	say(t, sam, "input", `{"type":"input","data":"not-heard"}`)
	say(t, sam, "hand", `{"type":"hand","data":"sam-asks"}`)
	if got := pr.heard(t); !strings.Contains(got, `"type":"hand"`) || !strings.Contains(got, `"sam-asks"`) || !strings.Contains(got, sam.id) {
		t.Fatalf("heard %s, want sam's hand", got)
	}
	// sam is named: its input is heard now, and pat's hand still is, and
	// pat's input still isn't.
	say(t, pub, "open", `{"type":"open","to":"`+sam.id+`","hands":true}`)
	say(t, pat, "input", `{"type":"input","data":"pat-typed"}`)
	say(t, sam, "input", `{"type":"input","data":"sam-typed"}`)
	if got := pr.heard(t); !strings.Contains(got, `"sam-typed"`) {
		t.Fatalf("heard %s, want sam's input", got)
	}
	say(t, pat, "hand", `{"type":"hand","data":"pat-asks"}`)
	if got := pr.heard(t); !strings.Contains(got, `"pat-asks"`) || !strings.Contains(got, pat.id) {
		t.Fatalf("heard %s, want pat's hand", got)
	}

	// A hand waiting when another is named is kept; input waiting isn't.
	pub.s.mu.Lock()
	pub.s.inputLocked(sam.id, false, "stale-input")
	pub.s.inputLocked(sam.id, true, "kept-hand")
	pub.s.mu.Unlock()
	say(t, pub, "open", `{"type":"open","to":"`+pat.id+`","hands":true}`)
	if got := pr.heard(t); !strings.Contains(got, `"kept-hand"`) {
		t.Fatalf("heard %s, want the hand that was waiting", got)
	}
	pr.silent(t, 50*time.Millisecond)

	// Asked for no longer: only the named one's.
	say(t, pub, "open", `{"type":"open","to":"`+pat.id+`"}`)
	say(t, sam, "hand", `{"type":"hand","data":"too-late"}`)
	pr.silent(t, 50*time.Millisecond)
}
