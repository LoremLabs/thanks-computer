package irc

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A first sign-in that brings an invitation link's token as PASS (pause
// docs/0026): the stack is told it is invited, and by whom; they are
// invited to the link's room, which stays open for anyone else with it;
// who made it is kept in the account's record.

// gateRules is roomRules with the gate pause's rules add (docs/0026, M2):
// a new identity is let in only with an invitation.
func gateRules(facts map[string]any) (map[string]any, error) {
	if facts["cmd"] == "LOGIN" && facts["new"] == true && facts["invited"] != true {
		return map[string]any{"action": "deny", "need": "invitation", "reason": "pause is by invitation: ask someone on pause for an invitation link"}, nil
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
// in, invited to the room, and their record says who invited them.
// Redeemed again by them, it says they are invited; and it lets in
// anyone else who has it, the same. An account that exists takes none.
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
	if d := roomOf(h, h.srv, room); len(d.Links) != 1 || len(d.Invited) != 0 {
		t.Fatalf("an account's sign-in took the link: %+v", d)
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
	if len(d.Links) != 1 || d.Invited["lejamon"].By != "alice" {
		t.Fatalf("the room after: links %+v, invited %+v", d.Links, d.Invited)
	}

	// pause's `pause join` redeems after signing in: it is told it is
	// invited, and joins.
	lej.send("ROOM REDEEM " + token)
	lej.expect("ROOM REDEEMED " + room + " alice private")
	lej.join(room)
	alice.expect("lejamon!lejamon@user/lejamon JOIN " + room)

	// Anyone else who has it, the same.
	mo := h.dial("mo")
	if l := mo.authWith(token, "mo", h.token("m", "chat-app")); !strings.Contains(l, " 900 ") {
		t.Fatalf("mo: %q", l)
	}
	mo.registered()
	if f := lastLogin(h); f["new"] != true || f["invited"] != true || f["by"] != "alice" {
		t.Fatalf("mo's run: %v", f)
	}
	if d, _ := acctOf(h, h.srv, "m"); d.By != "alice" || d.Via != "room" {
		t.Fatalf("mo's record: %+v", d)
	}
	mo.send("ROOM REDEEM " + token)
	mo.expect("ROOM REDEEMED " + room + " alice private")
	if d := roomOf(h, h.srv, room); len(d.Links) != 1 || d.Invited["mo"].By != "alice" {
		t.Fatalf("the room after mo: %+v", d)
	}

	noTokens(h, token)
}

// TestAnInvitationAcrossATakenNick — a newcomer whose nick is taken is
// bound to nothing, and keeps their invitation: their next sign-in, with
// another nick, is let in by the same link. Someone else with it,
// meanwhile, is let in too.
func TestAnInvitationAcrossATakenNick(t *testing.T) {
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
	if _, ok := acctOf(h, h.srv, "n"); ok {
		t.Fatal("a refused nick is bound")
	}

	other := h.dial("other")
	if l := other.authWith(token, "other", h.token("o", "chat-app")); !strings.Contains(l, " 900 ") {
		t.Fatalf("someone else with the link: %q", l)
	}

	// The newcomer again, as pause does, on a new connection.
	n2 := h.dial("newt2")
	if l := n2.authWith(token, "newt", h.token("n", "chat-app")); !strings.Contains(l, " 900 ") {
		t.Fatalf("the newcomer's second sign-in: %q", l)
	}
	n2.registered()
	if d, ok := acctOf(h, h.srv, "n"); !ok || d.Nick != "newt" || d.By != "alice" {
		t.Fatalf("the newcomer's record: %+v", d)
	}
	if d := roomOf(h, h.srv, room); len(d.Links) != 1 || d.Invited["newt"].By != "alice" || d.Invited["other"].By != "alice" {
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
		c.sendAuth(pass, name, h.token(name, "chat-app"))
		c.expect("FAIL AUTHENTICATE INVITATION_NEEDED :pause is by invitation: ask someone on pause for an invitation link")
		l := c.authAnswer()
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

// TestOneLinkOnTwoNodes — two newcomers bring one link at once, on two
// nodes: both are let in, and invited.
func TestOneLinkOnTwoNodes(t *testing.T) {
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
	for _, l := range []string{x.authAnswer(), y.authAnswer()} {
		if !strings.Contains(l, " 900 ") {
			t.Fatalf("an answer: %q", l)
		}
	}
	for sub, nick := range map[string]string{"x": "xavier", "y": "yolanda"} {
		if d, ok := acctOf(h, a, sub); !ok || d.Nick != nick || d.By != "alice" {
			t.Fatalf("%s's record: %+v", nick, d)
		}
	}
	if d := roomOf(h, a, room); len(d.Links) != 1 || d.Invited["xavier"].By != "alice" || d.Invited["yolanda"].By != "alice" {
		t.Fatalf("the room after: %+v", d)
	}
	noTokens(h, token)
}

// ownLinkOf has c ask for its own invitation link, open for 30 days
// from when it was made, and returns its code and expiry.
func (c *testClient) ownLinkOf() (string, int64) {
	c.t.Helper()
	c.send("ROOM LINK")
	f := strings.Fields(c.expect(" ROOM LINK * "))
	if len(f) != 6 || !inviteCode(f[4]) {
		c.t.Fatalf("an own link: %q", f)
	}
	exp, err := strconv.ParseInt(f[5], 10, 64)
	if err != nil {
		c.t.Fatalf("an own link's expiry: %q", f[5])
	}
	return f[4], exp
}

// TestOwnLinks — anyone makes their own link to the network (pause
// docs/0026, M1): one, the same until it expires or is revoked, asked of
// the stack only when made. Everyone new who brings it is let in, told
// whose it was, and begins a conversation with them, which both see and
// whose maker is notified of it; ROOM REDEEM says whose it is. Revoked or
// expired, it is no invitation, and the next is another.
func TestOwnLinks(t *testing.T) {
	h := newHarness(t, nil)
	var skew atomic.Int64
	h.srv.now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	h.setRules(roomRules) // alice and nolinks came before the gate
	start := time.Now().Add(-time.Minute)
	alice, nolinks := h.dial("alice"), h.dial("nolinks")
	alice.signIn("alice", h.token("a", "chat-app"))
	nolinks.signIn("nolinks", h.token("z", "chat-app"))
	h.setRules(gateRules)

	// The stack may say no, and says why.
	nolinks.send("ROOM LINK")
	nolinks.expect("FAIL ROOM NOT_ALLOWED LINK * :You can't make an invitation link: not you")

	token, exp := alice.ownLinkOf()
	if left := time.Unix(exp, 0).Sub(time.Now()); left < linkTTL-time.Minute || left > linkTTL {
		t.Fatalf("an own link's expiry: %v from now", left)
	}
	if again, exp2 := alice.ownLinkOf(); again != token || exp2 != exp {
		t.Fatal("asked again, an own link is another")
	}
	if runs := h.eventsWith("LINK"); len(runs) != 2 || runs[1]["account"] != "alice" { // nolinks', then alice's once
		t.Fatalf("LINK runs: %v", runs)
	}

	// A newcomer brings it: let in, told whose it was, and their
	// conversation with alice begins; alice, on, sees it.
	lej := h.dial("lejamon")
	if l := lej.authWith(token, "lejamon", h.token("l", "chat-app")); !strings.Contains(l, " 900 ") {
		t.Fatalf("the newcomer: %q", l)
	}
	lej.registered()
	if f := lastLogin(h); f["new"] != true || f["invited"] != true || f["by"] != "alice" || f["via"] != "link" {
		t.Fatalf("the newcomer's run: %v", f)
	}
	if d, ok := acctOf(h, h.srv, "l"); !ok || d.Nick != "lejamon" || d.By != "alice" || d.Via != "link" {
		t.Fatalf("the newcomer's record: %+v", d)
	}
	first := "lejamon!lejamon@user/lejamon PRIVMSG alice :\x01ACTION joined with alice's invitation\x01"
	alice.expect(first)
	runs := notifies(t, h, 1)
	if r := runs[0]; r["kind"] != "direct" || r["target"] != "alice" || r["account"] != "lejamon" ||
		r["action"] != true || r["first"] != true || r["text"] != "joined with alice's invitation" {
		t.Fatalf("the NOTIFY run: %v", r)
	}

	// The newcomer, on another device, finds the conversation.
	caps := []string{"batch", "message-tags", "server-time", "draft/chathistory"}
	lej2 := h.dial("lejamon2")
	lej2.signIn("lejamon", h.token("l", "chat-app"), caps...)
	lej2.send("CHATHISTORY TARGETS " + stamp(start) + " " + stamp(time.Now().Add(time.Minute)) + " 10")
	lej2.expect("CHATHISTORY TARGETS alice ")
	lej2.send("CHATHISTORY LATEST alice * 10")
	lej2.expect(first)

	// pause join's redeem after: whose it is, nothing taken.
	lej.send("ROOM REDEEM " + token)
	lej.expect("ROOM REDEEMED * alice link")

	// Anyone else new who brings it, the same.
	mo := h.dial("mo")
	if l := mo.authWith(token, "mo", h.token("m", "chat-app")); !strings.Contains(l, " 900 ") {
		t.Fatalf("mo: %q", l)
	}
	alice.expect("mo!mo@user/mo PRIVMSG alice :\x01ACTION joined with alice's invitation\x01")

	// Revoked, it is no invitation, and the next is another.
	alice.send("ROOM REVOKE")
	alice.expect("ROOM REVOKED * 1")
	alice.send("ROOM REVOKE")
	alice.expect("ROOM REVOKED * 0")
	late := h.dial("late")
	if l := late.authWith(token, "late", h.token("late", "chat-app")); !strings.Contains(l, "pause is by invitation") {
		t.Fatalf("a revoked link: %q", l)
	}
	lej.send("ROOM REDEEM " + token)
	lej.expect("FAIL ROOM INVALID_LINK REDEEM")
	next, _ := alice.ownLinkOf()
	if next == token {
		t.Fatal("a revoked link made again")
	}

	// Expired, the same.
	skew.Store(int64(linkTTL + time.Minute))
	later := h.dial("later")
	if l := later.authWith(next, "later", h.token("later", "chat-app")); !strings.Contains(l, "pause is by invitation") {
		t.Fatalf("an expired link: %q", l)
	}
	if last, _ := alice.ownLinkOf(); last == next {
		t.Fatal("an expired link given again")
	}
	noTokens(h, token, next)
}

// TestAnInviterFromTheStack — a new identity the stack lets in with no
// invitation that works, saying who invited it (pause docs/0043: someone
// a waitlist let in): its record keeps it, a cohort or an account's nick.
// Anything unreadable is kept as none; an invitation that works is kept
// over it; an account that exists writes nothing.
func TestAnInviterFromTheStack(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(roomRules) // alice came before
	alice := h.dial("alice")
	alice.signIn("alice", h.token("a", "chat-app"))
	room := alice.makeRoom("#club", "private")
	token := alice.linkOf(room, h.srv.now)

	// Each sub: the inviter the stack says, and how.
	says := map[string][2]string{
		"c":  {"202651", "waitlist"},
		"r":  {"alice", "link"},
		"x1": {"Alice!", "waitlist"},
		"x2": {strings.Repeat("2", 40), "waitlist"},
		"x3": {"202651 x", "waitlist"},
		"x4": {"202651", "wait list"},
		"x5": {"202651", ""},
		"i":  {"202651", "waitlist"}, // brings a link that works
		"a":  {"202651", "waitlist"}, // alice, who has an account
	}
	h.setRules(func(facts map[string]any) (map[string]any, error) {
		if o, ok := says[fmt.Sprint(facts["sub"])]; ok && facts["cmd"] == "LOGIN" {
			return map[string]any{"action": "allow", "by": o[0], "via": o[1]}, nil
		}
		return roomRules(facts)
	})
	in := func(sub, nick, pass string) acctDoc {
		t.Helper()
		c := h.dial(nick)
		if l := c.authWith(pass, nick, h.token(sub, "chat-app")); !strings.Contains(l, " 900 ") {
			t.Fatalf("%s: %q", nick, l)
		}
		c.registered()
		d, ok := acctOf(h, h.srv, sub)
		if !ok {
			t.Fatalf("%s: no record", nick)
		}
		return d
	}

	if d := in("c", "cee", ""); d.Nick != "cee" || d.By != "202651" || d.Via != "waitlist" {
		t.Fatalf("a cohort: %+v", d)
	}
	if d := in("r", "arr", ""); d.By != "alice" || d.Via != "link" {
		t.Fatalf("a person: %+v", d)
	}
	for _, x := range []struct{ sub, nick string }{{"x1", "xone"}, {"x2", "xtwo"}, {"x3", "xthree"}, {"x4", "xfour"}, {"x5", "xfive"}} {
		if d := in(x.sub, x.nick, ""); d.By != "" || d.Via != "" {
			t.Fatalf("%s, unreadable, is kept: %+v", x.nick, d)
		}
	}
	if d := in("i", "eye", token); d.By != "alice" || d.Via != "room" {
		t.Fatalf("with a link that works: %+v", d)
	}
	if d := roomOf(h, h.srv, room); d.Invited["eye"].By != "alice" || d.Invited["arr"].By != "" {
		t.Fatalf("the room: only the link brings anyone in: %+v", d.Invited)
	}
	if d := in("a", "alice", ""); d.By != "" || d.Via != "" {
		t.Fatalf("an account that exists: %+v", d)
	}
}
