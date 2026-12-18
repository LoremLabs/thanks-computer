package irc

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A first sign-in that brings an invitation link's token as PASS (pause
// docs/0026): the stack is told it is invited, and by whom; the link is
// held for the identity, then used; who made it is kept in the account's
// record.

// gateRules is roomRules with the gate pause's rules add (docs/0026, M2):
// a new identity is let in only with an invitation.
func gateRules(facts map[string]any) (map[string]any, error) {
	if facts["cmd"] == "LOGIN" && facts["new"] == true && facts["invited"] != true {
		return map[string]any{"action": "deny", "reason": "pause is by invitation: ask someone on pause for an invitation link"}, nil
	}
	return roomRules(facts)
}

// authWith begins registration as ircevent does with a server password,
// PASS first ("" for none), and signs in with SASL PLAIN. It returns the
// server's answer: the 900, or the 902 or 904 refusing it.
func (c *testClient) authWith(pass, nick, token string) string {
	c.t.Helper()
	c.sendAuth(pass, nick, token)
	return c.authAnswer()
}

// sendAuth sends a whole sign-in, without reading its answer.
func (c *testClient) sendAuth(pass, nick, token string) {
	c.t.Helper()
	if pass != "" {
		c.send("PASS " + pass)
	}
	c.send("CAP LS 302", "CAP REQ sasl", "NICK "+nick, "USER "+nick+" s e :chat")
	c.expect("CAP * LS")
	c.expect("CAP ")
	c.send("AUTHENTICATE PLAIN")
	c.expect("AUTHENTICATE +")
	c.send(plain(nick, token)...)
}

// authAnswer reads a sign-in's answer: the 900, or a 902 or 904.
func (c *testClient) authAnswer() string {
	c.t.Helper()
	for {
		l := c.line()
		for _, code := range []string{" 900 ", " 902 ", " 904 "} {
			if strings.Contains(l, code) {
				return l
			}
		}
	}
}

// registered finishes registration after a 900.
func (c *testClient) registered() {
	c.t.Helper()
	c.expect(" 903 ")
	c.send("CAP END")
	c.expect(" 001 ")
	c.expect(" 422 ")
}

// lastLogin is the facts of the latest LOGIN run.
func lastLogin(h *harness) map[string]any {
	h.t.Helper()
	runs := h.eventsWith("LOGIN")
	if len(runs) == 0 {
		h.t.Fatal("no LOGIN run")
	}
	return runs[len(runs)-1]
}

// acctOf is the account record of the test issuer's sub, and whether
// there is one.
func acctOf(h *harness, s *server, sub string) (acctDoc, bool) {
	h.t.Helper()
	raw, found, err := s.kv.Get(context.Background(), "t1", nsAcct, acctKey(testIssuer, sub))
	if err != nil {
		h.t.Fatal(err)
	}
	var d acctDoc
	if found {
		if err := json.Unmarshal(raw, &d); err != nil {
			h.t.Fatal(err)
		}
	}
	return d, found
}

// noTokens checks no token is in a run's facts, or in the log.
func noTokens(h *harness, tokens ...string) {
	h.t.Helper()
	h.mu.Lock()
	events := strings.Join(h.events, "\n")
	h.mu.Unlock()
	logs := h.logs.All()
	for _, tok := range tokens {
		for _, form := range []string{tok, strings.ToUpper(tok)} {
			if strings.Contains(events, form) {
				h.t.Errorf("a token is in a run")
			}
			for _, e := range logs {
				if strings.Contains(e.Message, form) || strings.Contains(fmt.Sprint(e.ContextMap()), form) {
					h.t.Errorf("a token is in the log: %s", e.Message)
				}
			}
		}
	}
}

// TestFirstSignInWithAnInvitation — a newcomer brings a room's link as
// PASS: the run is told they are invited, by whom and how; they are let
// in, invited to the room, and their record says who invited them. The
// link is used: redeemed again by them it says they are invited, and
// to anyone else it is used. An account that exists uses none.
func TestFirstSignInWithAnInvitation(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(roomRules)
	alice := h.dial("alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	room := alice.makeRoom("#club", "private")
	alice.join(room)
	token := alice.linkOf(room, h.srv.now)

	// An account that exists brings one, and nothing happens to it.
	again := h.dial("alice2")
	if l := again.authWith(token, "alice", h.token("a", "chat-app")); !strings.Contains(l, " 900 ") {
		t.Fatalf("alice again: %q", l)
	}
	again.registered()
	if f := lastLogin(h); f["new"] != false || f["invited"] != false || f["by"] != nil {
		t.Fatalf("an account's sign-in: %v", f)
	}
	if d := roomOf(h, h.srv, room); len(d.Links) != 1 {
		t.Fatalf("an account's sign-in used the link: %+v", d.Links)
	}

	// The newcomer, whatever case the token is in.
	lej := h.dial("lejamon")
	if l := lej.authWith(strings.ToUpper(token), "lejamon", h.token("l", "chat-app")); !strings.Contains(l, " 900 ") {
		t.Fatalf("the newcomer: %q", l)
	}
	lej.registered()
	if f := lastLogin(h); f["new"] != true || f["invited"] != true || f["by"] != "alice" || f["via"] != "room" {
		t.Fatalf("the newcomer's run: %v", f)
	}
	if d, ok := acctOf(h, h.srv, "l"); !ok || d.Nick != "lejamon" || d.By != "alice" || d.Via != "room" {
		t.Fatalf("the newcomer's record: %+v", d)
	}
	d := roomOf(h, h.srv, room)
	if len(d.Links) != 0 || d.Invited["lejamon"].By != "alice" {
		t.Fatalf("the room after: links %+v, invited %+v", d.Links, d.Invited)
	}

	// pause's `pause join` redeems after signing in: it is told it is
	// invited, and joins.
	lej.send("ROOM REDEEM " + token)
	lej.expect("ROOM REDEEMED " + room + " alice private")
	lej.join(room)
	alice.expect("lejamon!lejamon@user/lejamon JOIN " + room)

	// To anyone else it is used: not an invitation at sign-in, and not
	// a way into the room.
	mal := h.dial("mallory")
	if l := mal.authWith(token, "mallory", h.token("m", "chat-app")); !strings.Contains(l, " 900 ") {
		t.Fatalf("mallory: %q", l) // the gate is off: let in, uninvited
	}
	mal.registered()
	if f := lastLogin(h); f["new"] != true || f["invited"] != false || f["by"] != nil {
		t.Fatalf("mallory's run: %v", f)
	}
	if d, _ := acctOf(h, h.srv, "m"); d.By != "" || d.Via != "" {
		t.Fatalf("mallory's record: %+v", d)
	}
	mal.send("ROOM REDEEM " + token)
	mal.expect("FAIL ROOM INVALID_LINK REDEEM")

	noTokens(h, token)
}

// TestAnInvitationHeldAcrossATakenNick — a newcomer whose nick is taken
// keeps their invitation: the link is held for their identity, so no one
// else can use it, and their next sign-in, with another nick, is let in
// by it.
func TestAnInvitationHeldAcrossATakenNick(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(roomRules) // alice and bob came before the gate
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	h.setRules(gateRules)
	room := alice.makeRoom("#club", "public")
	token := alice.linkOf(room, h.srv.now)

	n1 := h.dial("newt")
	if l := n1.authWith(token, "bob", h.token("n", "chat-app")); !strings.Contains(l, " 902 ") {
		t.Fatalf("a taken nick: %q", l)
	}
	if l, ok := roomOf(h, h.srv, room).Links[linkHash(token)]; !ok || l.For != acctKey(testIssuer, "n") {
		t.Fatalf("the link isn't held for the newcomer: %+v", l)
	}
	if _, ok := acctOf(h, h.srv, "n"); ok {
		t.Fatal("a refused nick is bound")
	}

	// Someone else, meanwhile: not invited by it, so not let in.
	other := h.dial("other")
	if l := other.authWith(token, "other", h.token("o", "chat-app")); !strings.Contains(l, " 904 ") ||
		!strings.Contains(l, "pause is by invitation") {
		t.Fatalf("someone else with the held link: %q", l)
	}
	if f := lastLogin(h); f["invited"] != false {
		t.Fatalf("someone else's run: %v", f)
	}
	// Nor into the room, though it is public.
	bob.send("ROOM REDEEM " + token)
	bob.expect("FAIL ROOM INVALID_LINK REDEEM")

	// The newcomer again, as pause does, on a new connection.
	n2 := h.dial("newt2")
	if l := n2.authWith(token, "newt", h.token("n", "chat-app")); !strings.Contains(l, " 900 ") {
		t.Fatalf("the newcomer's second sign-in: %q", l)
	}
	n2.registered()
	if d, ok := acctOf(h, h.srv, "n"); !ok || d.Nick != "newt" || d.By != "alice" {
		t.Fatalf("the newcomer's record: %+v", d)
	}
	if d := roomOf(h, h.srv, room); len(d.Links) != 0 || d.Invited["newt"].By != "alice" {
		t.Fatalf("the room after: links %+v, invited %+v", d.Links, d.Invited)
	}
	noTokens(h, token)
}

// TestTheGate — with pause's gate, a newcomer without an invitation is
// refused with its reason, and nothing is written: no token, a PASS that
// is no token, a link expired or revoked. Accounts that exist are let in
// as before.
func TestTheGate(t *testing.T) {
	h := newHarness(t, nil)
	var skew atomic.Int64
	h.srv.now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	h.setRules(roomRules) // alice came before the gate
	alice := h.dial("alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	h.setRules(gateRules)
	room := alice.makeRoom("#club", "private")
	revoked := alice.linkOf(room, h.srv.now)
	alice.send("ROOM REVOKE " + room)
	alice.expect("ROOM REVOKED " + room + " 1")
	expired := alice.linkOf(room, h.srv.now)

	refused := func(name, pass string) {
		t.Helper()
		c := h.dial(name)
		l := c.authWith(pass, name, h.token(name, "chat-app"))
		if !strings.HasSuffix(l, ":SASL authentication failed: pause is by invitation: ask someone on pause for an invitation link") {
			t.Fatalf("%s: %q", name, l)
		}
		if f := lastLogin(h); f["new"] != true || f["invited"] != false {
			t.Fatalf("%s's run: %v", name, f)
		}
		if _, ok := acctOf(h, h.srv, name); ok {
			t.Fatalf("%s: a refused sign-in wrote an account", name)
		}
		if _, found, _ := h.srv.kv.Get(context.Background(), "t1", nsNick, name); found {
			t.Fatalf("%s: a refused sign-in bound a nick", name)
		}
	}
	refused("nobody", "")
	refused("guess", "hunter2")
	refused("late", revoked)
	skew.Store(int64(linkTTL + time.Minute))
	refused("later", expired)

	// An account that exists, as ever.
	again := h.dial("alice2")
	if l := again.authWith("", "alice", h.token("a", "chat-app")); !strings.Contains(l, " 900 ") {
		t.Fatalf("alice again: %q", l)
	}
	noTokens(h, revoked, expired)
}

// TestAnInvitationRacedOnTwoNodes — two newcomers bring one link at once,
// on two nodes: exactly one is let in.
func TestAnInvitationRacedOnTwoNodes(t *testing.T) {
	h, a, b := newClusterHarness(t)
	h.setRules(roomRules) // alice came before the gate
	alice := h.dialTo(a, "alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	h.setRules(gateRules)
	room := alice.makeRoom("#club", "private")
	token := alice.linkOf(room, a.now)

	x, y := h.dialTo(a, "xavier"), h.dialTo(b, "yolanda")
	x.sendAuth(token, "xavier", h.token("x", "chat-app"))
	y.sendAuth(token, "yolanda", h.token("y", "chat-app"))
	lx, ly := x.authAnswer(), y.authAnswer()
	in := 0
	for _, l := range []string{lx, ly} {
		switch {
		case strings.Contains(l, " 900 "):
			in++
		case strings.Contains(l, "that invitation was just used"), strings.Contains(l, "pause is by invitation"):
		default:
			t.Fatalf("an answer: %q", l)
		}
	}
	if in != 1 {
		t.Fatalf("%d let in by one link: %q, %q", in, lx, ly)
	}
	_, xin := acctOf(h, a, "x")
	_, yin := acctOf(h, a, "y")
	if xin == yin {
		t.Fatalf("records: x %v, y %v", xin, yin)
	}
	noTokens(h, token)
}
