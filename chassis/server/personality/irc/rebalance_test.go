package irc

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// evenSettings are a cluster's, with evening out on and quick: a node
// looks every tick, acts once it has been over its share for a moment,
// and holds what it handed on for a second and a half.
func evenSettings(s *settings) {
	clusterSettings(s)
	s.rebalanceEvery, s.rebalanceAfter, s.rebalancePace = 100*time.Millisecond, 300*time.Millisecond, 2*time.Millisecond
	s.moveHold, s.moveRefuse = 1500*time.Millisecond, 400*time.Millisecond
}

func newEvenHarness(t *testing.T, tune func(*settings), nodes int) (*harness, []*server) {
	h := newHarness(t, tune)
	h.env.KVShared, h.env.NotebookShared = true, true
	h.hub = newHub()
	var out []*server
	for i := range nodes {
		out = append(out, h.addNode("node-"+string(rune('a'+i))))
	}
	return h, out
}

// ear is everything a client is sent from the moment it starts listening,
// read as it comes: a client nobody reads blocks its node's writer, and a
// connection whose queue can't be emptied can't be handed on.
type ear struct {
	mu    sync.Mutex
	lines []string
}

func (c *testClient) listen() *ear {
	e := &ear{}
	go func() {
		for {
			_ = c.conn.SetReadDeadline(time.Now().Add(30 * time.Second))
			l, err := c.r.ReadString('\n')
			if err != nil {
				return
			}
			e.mu.Lock()
			e.lines = append(e.lines, strings.TrimRight(l, "\r\n"))
			e.mu.Unlock()
		}
	}()
	return e
}

// with lists the lines heard that contain any of the words.
func (e *ear) with(words ...string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, l := range e.lines {
		for _, w := range words {
			if strings.Contains(l, w) {
				out = append(out, l)
				break
			}
		}
	}
	return out
}

// hears waits for a line containing want.
func (e *ear) hears(t *testing.T, who, want string) {
	t.Helper()
	for range 600 {
		if len(e.with(want)) > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	t.Fatalf("%s never heard %q; heard %d lines, the last: %q", who, want, len(e.lines), e.lines[max(0, len(e.lines)-3):])
}

// follow is the edge's part: each time a node hands the client back, it
// is taken to the node pick names, and to the next pick names if that one
// turns it away.
func (hc *held) follow(pick func() *server) {
	go func() {
		for {
			select {
			case <-hc.released:
				for i := 0; !hc.resumeOn(pick()); i++ {
					if i > 200 {
						hc.t.Errorf("%s: no node would take the connection", hc.name)
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
			case <-hc.ended:
				return
			case <-hc.h.ctx.Done():
				return
			}
		}
	}()
}

// here counts the connections that are a node's own for the network.
func here(s *server) int {
	n := s.network("t1")
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.local)
}

// emptiest is the node with the fewest connections, as a load balancer
// that counts them would choose.
func emptiest(nodes ...*server) func() *server {
	return func() *server {
		best := nodes[0]
		for _, s := range nodes[1:] {
			if here(s) < here(best) {
				best = s
			}
		}
		return best
	}
}

// handOn has a node choose one account's connection to hand on, as its
// look at its share does.
func handOn(t *testing.T, s *server, account string) {
	t.Helper()
	n := s.network("t1")
	n.mu.Lock()
	var c *client
	if p := n.people[account]; p != nil {
		for cl := range p.clients {
			c = cl
		}
	}
	n.mu.Unlock()
	if c == nil {
		t.Fatalf("%s has no connection on that node", account)
	}
	c.evening.Store(true)
	if !c.park(context.Background()) {
		t.Fatalf("%s's connection can't be parked", account)
	}
}

// crowd signs n held clients in on one node and joins each to #lobby.
func (h *harness) crowd(on *server, n int) ([]*held, []*ear) {
	h.t.Helper()
	var all []*held
	var ears []*ear
	for i := range n {
		nick := fmt.Sprintf("user%02d", i)
		c := h.dialHeld(on, nick)
		c.signIn(nick, h.token(nick, "chat-app"))
		c.join("#lobby")
		all = append(all, c)
		ears = append(ears, c.listen())
	}
	return all, ears
}

// TestEveningOut — everyone is on one node of three, one of them with
// nobody on it at all: the full node hands its excess on, each node ends
// near its share, everyone is still there and heard, nobody saw anyone
// go, and the stack was run for none of it.
func TestEveningOut(t *testing.T) {
	h, nodes := newEvenHarness(t, evenSettings, 3)
	a, b, c := nodes[0], nodes[1], nodes[2]
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	bobHears := bob.listen()
	const people = 24
	crowd, ears := h.crowd(a, people)
	h.written(a)
	bobHears.hears(t, "bob", fmt.Sprintf("user%02d!", people-1))
	before := h.runs("LOGIN", "JOIN", "QUIT")
	joins := len(bobHears.with(" JOIN "))
	for _, hc := range crowd {
		hc.follow(emptiest(a, b, c))
	}

	// 25 on the network over 3 nodes: 9 each, and 5 over is left alone.
	// It may take more than one round: whoever is emptiest when a node
	// hands a batch on can be sent most of it, and be over its own share.
	// Settled is every node near its share with nothing still held.
	settled := func() (bool, string) {
		na, nb, nc := here(a), here(b), here(c)
		held := 0
		for _, s := range nodes {
			n := s.network("t1")
			n.mu.Lock()
			held += len(n.held) + len(n.away.conns)
			n.mu.Unlock()
		}
		return na <= 14 && nb <= 14 && nc <= 14 && nc > 0 && na+nb+nc == people+1 && held == 0,
			fmt.Sprintf("%d, %d and %d, with %d held", na, nb, nc, held)
	}
	for i := 0; ; i++ {
		ok, how := settled()
		if ok {
			break
		}
		if i > 1500 {
			t.Fatalf("never evened out: %s", how)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// And it stays so: nobody hands on more.
	time.Sleep(4 * h.cfg.rebalanceAfter)
	if ok, how := settled(); !ok {
		t.Errorf("didn't stay even: %s", how)
	}

	// Everyone is still there, on whichever node, and hears and is heard.
	bob.send("PRIVMSG #lobby :roll call")
	for i, e := range ears {
		e.hears(t, crowd[i].name, "bob!bob@user/bob PRIVMSG #lobby :roll call")
		crowd[i].send("PRIVMSG #lobby :here " + crowd[i].name)
	}
	for _, hc := range crowd {
		bobHears.hears(t, "bob", "PRIVMSG #lobby :here "+hc.name)
	}
	if bad := bobHears.with(" QUIT ", " PART "); len(bad) > 0 || len(bobHears.with(" JOIN ")) != joins {
		t.Errorf("bob saw people come or go: %q, and %d JOINs where there were %d", bad, len(bobHears.with(" JOIN ")), joins)
	}
	for i, e := range ears {
		if bad := e.with(" QUIT ", " PART ", "ERROR", " 001 "); len(bad) > 0 {
			t.Errorf("%s heard %q", crowd[i].name, bad)
		}
	}
	if after := h.runs("LOGIN", "JOIN", "QUIT"); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("the stack was run for evening out: %v, then %v", before, after)
	}

	// The roster names the three, whether or not anyone was on them.
	raw, found, err := a.kv.Get(context.Background(), sysTenant, clusterNS, rosterKey)
	var roster nodesDoc
	if err != nil || !found || json.Unmarshal(raw, &roster) != nil || len(roster.Insts) != 3 {
		t.Errorf("the roster: %s, %v, %v", raw, found, err)
	}
}

// TestEmptyNodeTakesItsShare — a node nobody is connected to is serving
// all the same, and counted: a node that knew only of nodes with people
// on them would think itself alone, and keep everyone.
func TestEmptyNodeTakesItsShare(t *testing.T) {
	h, nodes := newEvenHarness(t, evenSettings, 2)
	a, b := nodes[0], nodes[1]
	crowd, ears := h.crowd(a, 16)
	for _, hc := range crowd {
		hc.follow(func() *server { return b })
	}
	for i := 0; here(b) < 6; i++ {
		if i > 800 {
			t.Fatalf("the empty node took %d of %d", here(b), len(crowd))
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(4 * h.cfg.rebalanceAfter)
	if na, nb := here(a), here(b); na+nb != len(crowd) || na < 6 || nb < 6 {
		t.Errorf("ended with %d and %d", na, nb)
	}
	for i, e := range ears {
		if bad := e.with(" QUIT ", " PART ", "ERROR"); len(bad) > 0 {
			t.Errorf("%s heard %q", crowd[i].name, bad)
		}
	}
}

// TestEveningOutPastABalancerThatDoesNotCount — the edge's upstream sends
// every other connection back to the node that handed it on, as one that
// doesn't count connections does. The node turns those away, so each is
// tried again and lands on the other: one round, and they are even.
func TestEveningOutPastABalancerThatDoesNotCount(t *testing.T) {
	h, nodes := newEvenHarness(t, evenSettings, 2)
	a, b := nodes[0], nodes[1]
	crowd, ears := h.crowd(a, 16)
	var turn atomic.Int32
	for _, hc := range crowd {
		hc.follow(func() *server { return nodes[turn.Add(1)%2] })
	}
	for i := 0; here(b) != 8 || here(a) != 8; i++ {
		if i > 800 {
			t.Fatalf("ended with %d and %d, want 8 each", here(a), here(b))
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(4 * h.cfg.rebalanceAfter)
	if na, nb := here(a), here(b); na != 8 || nb != 8 {
		t.Errorf("didn't stay even: %d and %d", na, nb)
	}
	for i, e := range ears {
		if bad := e.with(" QUIT ", " PART ", "ERROR"); len(bad) > 0 {
			t.Errorf("%s heard %q", crowd[i].name, bad)
		}
	}
}

// TestHandedOnWhileServing — a node that goes on serving hands one
// connection on: lines said to a channel and in a conversation all
// through it reach the mover once each, in order; and nobody sees it go,
// on the node it left or any other, then or when the node stops listing
// it.
func TestHandedOnWhileServing(t *testing.T) {
	h, nodes := newEvenHarness(t, func(s *settings) { evenSettings(s); s.rebalanceAfter = 0 }, 2)
	a, b := nodes[0], nodes[1]
	h.setRules(allowDMs)
	alice := h.dialHeld(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	carol := h.dialTo(a, "carol")
	carol.signIn("carol", h.token("c", "chat-app"))
	carol.join("#lobby")
	alice.expect("carol!carol@user/carol JOIN #lobby")
	h.written(a)
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	carol.expect("bob!bob@user/bob JOIN #lobby")
	bob.send("PRIVMSG alice :d 0")
	alice.expect("PRIVMSG alice :d 0")
	aliceHears, carolHears, bobHears := alice.listen(), carol.listen(), bob.listen()
	before := h.runs("LOGIN", "JOIN", "QUIT")

	const total = 120
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		for i := 1; i <= total; i++ {
			_ = bob.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := fmt.Fprintf(bob.conn, "PRIVMSG #lobby :c %d\r\nPRIVMSG alice :d %d\r\n", i, i); err != nil {
				return
			}
			if i == total/3 {
				handOn(t, a, "alice")
				go func() {
					alice.wasReleased()
					alice.resumeOn(b)
				}()
			}
			time.Sleep(time.Millisecond)
		}
	}()
	<-sent
	aliceHears.hears(t, "alice", fmt.Sprintf("PRIVMSG #lobby :c %d", total))
	aliceHears.hears(t, "alice", fmt.Sprintf("PRIVMSG alice :d %d", total))
	next := map[string]int{"c": 1, "d": 1}
	for _, l := range aliceHears.with("PRIVMSG") {
		var kind string
		var n int
		if _, err := fmt.Sscanf(l[strings.LastIndex(l, " :")+2:], "%s %d", &kind, &n); err != nil {
			continue
		}
		if n != next[kind] {
			t.Fatalf("alice heard %q %d where %d was next: %q", kind, n, next[kind], l)
		}
		next[kind]++
	}
	if here(a) != 1 || here(b) != 2 {
		t.Errorf("alice didn't move: %d here, %d there", here(a), here(b))
	}

	// Node a stops listing her, and still nobody is told anything.
	time.Sleep(h.cfg.moveHold + 500*time.Millisecond)
	alice.send("PRIVMSG #lobby :moved")
	carolHears.hears(t, "carol", "alice!alice@user/alice PRIVMSG #lobby :moved")
	bobHears.hears(t, "bob", "alice!alice@user/alice PRIVMSG #lobby :moved")
	for who, e := range map[string]*ear{"alice": aliceHears, "carol": carolHears, "bob": bobHears} {
		if bad := e.with(" QUIT ", " PART ", " JOIN ", "ERROR", " 353 "); len(bad) > 0 {
			t.Errorf("%s heard %q", who, bad)
		}
	}
	if after := h.runs("LOGIN", "JOIN", "QUIT"); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("the stack was run for a move: %v, then %v", before, after)
	}
}

// TestHandedOnComesBack — the edge's upstream sends a connection back to
// the node that handed it on: it is carried on there, its entry as it
// was, and no node sees anything change.
func TestHandedOnComesBack(t *testing.T) {
	h, nodes := newEvenHarness(t, func(s *settings) { evenSettings(s); s.rebalanceAfter = 0 }, 2)
	a, b := nodes[0], nodes[1]
	alice := h.dialHeld(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	h.written(a)
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	alice.expect("bob!bob@user/bob JOIN #lobby")
	id := aliceID(a)

	handOn(t, a, "alice")
	alice.wasReleased()
	// Straight back, it is turned away, untouched: the edge would try
	// another node. With none to take it, it comes home a moment later.
	if alice.resumeOn(a) {
		t.Fatal("the node took straight back a connection it had just handed on")
	}
	bob.quiet()
	time.Sleep(h.cfg.moveRefuse)
	if !alice.resumeOn(a) {
		t.Fatal("the node still turns away a connection it handed on, past the time it does")
	}
	bob.send("PRIVMSG #lobby :still there")
	alice.expect("bob!bob@user/bob PRIVMSG #lobby :still there", "ERROR", " JOIN ", " 353 ")
	alice.send("PRIVMSG #lobby :still here")
	bob.expect("alice!alice@user/alice PRIVMSG #lobby :still here", " QUIT ", " PART ", " JOIN ")
	// Past the hold, which no longer has anything to end.
	bob.quietFor(h.cfg.moveHold + 500*time.Millisecond)

	n := a.network("t1")
	n.mu.Lock()
	d := n.local[id]
	held, away := len(n.held), len(n.away.conns)
	n.mu.Unlock()
	if d == nil || fmt.Sprint(d.Channels) != "[#lobby]" || held != 0 || away != 0 {
		t.Errorf("alice's entry on her node: %+v, with %d held and %d away", d, held, away)
	}
	alice.send("PART #lobby :off")
	bob.expect("alice!alice@user/alice PART #lobby :off")
}

// TestHandedOnAndNobodyTookIt — a connection handed on that no node
// carries on has ended: once the node stops listing it, the others hear
// it go, once, on the node it left and elsewhere.
func TestHandedOnAndNobodyTookIt(t *testing.T) {
	h, nodes := newEvenHarness(t, func(s *settings) { evenSettings(s); s.rebalanceAfter = 0 }, 2)
	a, b := nodes[0], nodes[1]
	alice := h.dialHeld(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	alice.join("#lobby")
	carol := h.dialTo(a, "carol")
	carol.signIn("carol", h.token("c", "chat-app"))
	carol.join("#lobby")
	h.written(a)
	bob := h.dialTo(b, "bob")
	bob.signIn("bob", h.token("b", "chat-app"))
	bob.join("#lobby")
	carol.expect("bob!bob@user/bob JOIN #lobby")
	alice.listen() // she is read, as a client reads: an unread queue can't be handed on

	handOn(t, a, "alice")
	alice.wasReleased()
	began := time.Now()
	bob.expect("alice!alice@user/alice QUIT")
	carol.expect("alice!alice@user/alice QUIT")
	if d := time.Since(began); d < h.cfg.moveHold-200*time.Millisecond {
		t.Errorf("she was said to have gone after %v, before the hold was over", d)
	}
	bob.quiet()
	carol.quiet()
}

// TestNotEvenedOut — a node leaves things alone while it is within the
// slack of its share, and while it hasn't been over it long enough; and
// a connection no edge keeps is never chosen.
func TestNotEvenedOut(t *testing.T) {
	t.Run("within the slack", func(t *testing.T) {
		h, nodes := newEvenHarness(t, evenSettings, 2)
		crowd, _ := h.crowd(nodes[0], 8) // 8 and 0: a share of 4, and 4 over
		time.Sleep(4*h.cfg.rebalanceAfter + time.Second)
		if n := here(nodes[0]); n != len(crowd) {
			t.Errorf("%d of %d are left on the node", n, len(crowd))
		}
	})
	t.Run("not over for long enough", func(t *testing.T) {
		h, nodes := newEvenHarness(t, func(s *settings) { evenSettings(s); s.rebalanceAfter = time.Hour }, 2)
		crowd, _ := h.crowd(nodes[0], 16)
		time.Sleep(time.Second)
		if n := here(nodes[0]); n != len(crowd) {
			t.Errorf("%d of %d are left on the node", n, len(crowd))
		}
	})
	t.Run("nobody keeps their connections", func(t *testing.T) {
		h, nodes := newEvenHarness(t, evenSettings, 2)
		for i := range 16 {
			nick := fmt.Sprintf("user%02d", i)
			c := h.dialTo(nodes[0], nick)
			c.signIn(nick, h.token(nick, "chat-app"))
			c.join("#lobby")
			c.listen()
		}
		time.Sleep(4*h.cfg.rebalanceAfter + time.Second)
		if n := here(nodes[0]); n != 16 {
			t.Errorf("%d of 16 are left on the node", n)
		}
	})
}

// TestRestartIsNotEvenedOut — a node that stops hands everything to the
// other, which then holds the whole network, and is the only node: that
// is its share, and it hands nothing on.
func TestRestartIsNotEvenedOut(t *testing.T) {
	h, nodes := newEvenHarness(t, evenSettings, 2)
	a, b := nodes[0], nodes[1]
	crowd, ears := h.crowd(a, 16)
	h.written(a)
	for _, hc := range crowd {
		hc.follow(func() *server { return b })
	}
	h.drain(a)
	for range 400 {
		if here(b) == len(crowd) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if here(b) != len(crowd) {
		t.Fatalf("%d of %d reached the other node", here(b), len(crowd))
	}
	// Past the first node's lease, and the wait, several times over.
	time.Sleep(h.cfg.leaseTTL + 4*h.cfg.rebalanceAfter + time.Second)
	if here(b) != len(crowd) {
		t.Errorf("the node left serving handed some on: %d of %d are on it", here(b), len(crowd))
	}
	for i, e := range ears {
		if bad := e.with(" QUIT ", " PART ", "ERROR"); len(bad) > 0 {
			t.Errorf("%s heard %q", crowd[i].name, bad)
		}
	}
}
