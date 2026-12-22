package irc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Invitations as codes (invitecode.go): luc-apple-otter-mango, its
// maker's nick and three words; links made before them work until they
// expire; wrong ones are capped, 10 a day.

// TestInviteWords — the words are the file pause embeds too, pinned by
// its SHA-256: 1295 of 3 to 5 lowercase letters, sorted, each once.
func TestInviteWords(t *testing.T) {
	sum := sha256.Sum256([]byte(inviteWordsFile))
	if got := hex.EncodeToString(sum[:]); got != "baa6dcee905fb968891ff3e7b55143ed048fac42c144ddf2a2de601f51568cf1" {
		t.Fatalf("invitewords.txt's SHA-256 is %s: pause's copy must be the same file", got)
	}
	if len(inviteWords) != 1295 {
		t.Fatalf("%d words", len(inviteWords))
	}
	word := regexp.MustCompile(`^[a-z]{3,5}$`)
	for i, w := range inviteWords {
		if !word.MatchString(w) || i > 0 && inviteWords[i-1] >= w || !inviteWord(w) {
			t.Fatalf("word %d, %q: not 3 to 5 lowercase letters, in order, once", i, w)
		}
	}
}

// TestInviteCodes — a code made is its maker's folded nick and three of
// the words, and passes the check, whatever the nick (it may have '-' in
// it); one with a word not on the list, in another case, or of another
// shape doesn't. A token from before codes is an invitation still.
func TestInviteCodes(t *testing.T) {
	seen := map[string]bool{}
	for _, nick := range []string{"Luc", "a-b", "x_", "m-", "z9", strings.Repeat("q", nickLen)} {
		for range 100 {
			code, hash, err := newInviteCode(nick)
			if err != nil {
				t.Fatal(err)
			}
			m := inviteCodeShape.FindStringSubmatch(code)
			if !inviteCode(code) || !validInvitation(code) || m == nil || m[1] != fold(nick) || hash != linkHash(code) {
				t.Fatalf("a code made for %s: %q", nick, code)
			}
			seen[code] = true
		}
	}
	if len(seen) < 590 {
		t.Fatalf("600 codes made, %d of them different", len(seen))
	}
	for _, nick := range []string{"", "x", "1uc", "luc!", strings.Repeat("q", nickLen+1)} {
		if _, _, err := newInviteCode(nick); err == nil {
			t.Fatalf("a code made for %q", nick)
		}
	}

	if inviteWord("zzzzz") || inviteWord("qqq") {
		t.Fatal("the test's non-words are words")
	}
	w0, w1, w2 := inviteWords[0], inviteWords[1], inviteWords[len(inviteWords)-1]
	for _, good := range []string{
		"luc-" + w0 + "-" + w1 + "-" + w2,
		"a-b-" + w0 + "-" + w1 + "-" + w2,
		"m--" + w0 + "-" + w1 + "-" + w2,
	} {
		if !inviteCode(good) || !validInvitation(good) {
			t.Fatalf("%q isn't a code", good)
		}
	}
	for _, bad := range []string{
		"",
		"luc-" + w0 + "-" + w1 + "-zzzzz", // a word not on the list
		"luc-qqq-" + w1 + "-" + w2,        // the same, first
		"Luc-" + w0 + "-" + w1 + "-" + w2, // not lower case
		"luc-" + w0 + "-" + strings.ToUpper(w1) + "-" + w2,
		"luc-" + w0 + "-" + w1,            // two words
		w0 + "-" + w1 + "-" + w2,          // no nick
		"1uc-" + w0 + "-" + w1 + "-" + w2, // no nick's shape
		"l-" + w0 + "-" + w1 + "-" + w2,   // a nick too short
		strings.Repeat("q", nickLen+1) + "-" + w0 + "-" + w1 + "-" + w2,
		"luc-" + w0 + "-" + w1 + "-" + w2 + "-", // more after
		"luc " + w0 + " " + w1 + " " + w2,       // spaces: the client's to fold
		"luc-" + w0 + "-" + w1 + "-" + w2 + "\x00",
	} {
		if inviteCode(bad) || validInvitation(bad) {
			t.Fatalf("%q is a code", bad)
		}
	}
	token, _, err := newLinkToken()
	if err != nil || !validInvitation(token) || inviteCode(token) {
		t.Fatalf("a token from before codes: %v", err)
	}
}

// seedOldOwnLink keeps, as account's own link, one made before codes,
// open until expires, as makeOwnLink kept them: its token.
func seedOldOwnLink(h *harness, account string, expires time.Time) string {
	h.t.Helper()
	token, hash, err := newLinkToken()
	if err != nil {
		h.t.Fatal(err)
	}
	ctx := context.Background()
	ld, _ := json.Marshal(linkDoc{By: account})
	d, _ := json.Marshal(ownLinkDoc{Token: token, At: expires.Add(-linkTTL).UTC(), Expires: expires.UTC()})
	if err := h.srv.kv.Set(ctx, "t1", clusterNS, linkKey(hash), ld, linkTTL); err != nil {
		h.t.Fatal(err)
	}
	if err := h.srv.kv.Set(ctx, "t1", clusterNS, ownLinkKey(account), d, linkTTL); err != nil {
		h.t.Fatal(err)
	}
	return token
}

// seedOldRoomLink opens a link to room by by, made before codes, as
// makeLink opened them: its token.
func seedOldRoomLink(h *harness, room, by string) string {
	h.t.Helper()
	token, hash, err := newLinkToken()
	if err != nil {
		h.t.Fatal(err)
	}
	ctx := context.Background()
	doc := roomOf(h, h.srv, room)
	ld, _ := json.Marshal(linkDoc{Room: doc.Name, Gen: doc.Gen})
	if err := h.srv.kv.Set(ctx, "t1", clusterNS, linkKey(hash), ld, linkTTL); err != nil {
		h.t.Fatal(err)
	}
	now := h.srv.now().UTC()
	l := roomLink{By: by, At: now, Expires: now.Add(linkTTL)}
	if doc.hashed() {
		b, _ := json.Marshal(l)
		if err := h.srv.kv.HSet(ctx, "t1", setsNS, setKey(doc, setLinks), map[string]json.RawMessage{hash: b}); err != nil {
			h.t.Fatal(err)
		}
		return token
	}
	if _, err := h.srv.network("t1").editRoom(ctx, doc.Name, doc.Gen, 0, func(d *roomDoc) error {
		d.Links[hash] = l
		return nil
	}); err != nil {
		h.t.Fatal(err)
	}
	return token
}

// ownLinkRecord is invite.<account>.
func ownLinkRecord(h *harness, account string) ownLinkDoc {
	h.t.Helper()
	var d ownLinkDoc
	raw, found, err := h.srv.kv.Get(context.Background(), "t1", clusterNS, ownLinkKey(account))
	if err != nil || found && json.Unmarshal(raw, &d) != nil {
		h.t.Fatalf("%s's own link: %v", account, err)
	}
	return d
}

// linkKept reports whether link.<hash> of token is kept.
func linkKept(h *harness, token string) bool {
	h.t.Helper()
	_, found, err := h.srv.kv.Get(context.Background(), "t1", clusterNS, linkKey(linkHash(token)))
	if err != nil {
		h.t.Fatal(err)
	}
	return found
}

// TestInvitationCodes — own links and room links are made as codes,
// their maker's nick first: a newcomer brings one as PASS, in any case,
// and is let in by it; an account redeems one. No code is in a run or the
// log.
func TestInvitationCodes(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(roomRules) // alice and bob came before the gate
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	h.setRules(gateRules)

	own, _ := alice.ownLinkOf()
	room := alice.makeRoom("#club", "private")
	link := alice.linkOf(room, h.srv.now)
	for _, code := range []string{own, link} {
		if m := inviteCodeShape.FindStringSubmatch(code); m == nil || m[1] != "alice" {
			t.Fatalf("a code: %q", code)
		}
	}
	if own == link {
		t.Fatal("two links, one code")
	}

	// A newcomer brings each, as PASS.
	lej := h.dial("lejamon")
	if l := lej.authWith(strings.ToUpper(own), "lejamon", h.token("l", "chat-app")); !strings.Contains(l, " 900 ") {
		t.Fatalf("the newcomer by alice's own: %q", l)
	}
	lej.registered()
	if f := lastLogin(h); f["new"] != true || f["invited"] != true || f["by"] != "alice" || f["via"] != "link" {
		t.Fatalf("the newcomer's run: %v", f)
	}
	alice.expect("lejamon!lejamon@user/lejamon PRIVMSG alice :\x01ACTION joined with alice's invitation\x01")
	mo := h.dial("mo")
	if l := mo.authWith(link, "mo", h.token("m", "chat-app")); !strings.Contains(l, " 900 ") {
		t.Fatalf("the newcomer by the room's: %q", l)
	}
	mo.registered()
	if f := lastLogin(h); f["invited"] != true || f["by"] != "alice" || f["via"] != "room" {
		t.Fatalf("mo's run: %v", f)
	}
	if d := roomOf(h, h.srv, room); d.Invited["mo"].By != "alice" {
		t.Fatalf("the room after mo: %+v", d.Invited)
	}

	// An account redeems each.
	bob.send("ROOM REDEEM " + own)
	bob.expect("ROOM REDEEMED * alice link")
	bob.send("ROOM REDEEM " + strings.ToUpper(link))
	bob.expect("ROOM REDEEMED " + room + " alice private")
	if d := roomOf(h, h.srv, room); d.Invited["bob"].By != "alice" || len(d.Links) != 1 {
		t.Fatalf("the room after bob: %+v", d)
	}
	noTokens(h, own, link)
}

// TestAnOldOwnLinkUpgraded — an own link made before codes is, asked for
// again, a code: a new link, asked of the stack, and the old one stays
// open beside it until it would have expired. Both let newcomers in, and
// ROOM REDEEM says whose they are; revoked, both close. The stack
// refusing a code, the old link is the answer still.
func TestAnOldOwnLinkUpgraded(t *testing.T) {
	h := newHarness(t, nil)
	var skew atomic.Int64
	h.srv.now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	h.setRules(roomRules) // all came before the gate
	alice, bob, nolinks := h.dial("alice"), h.dial("bob"), h.dial("nolinks")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	nolinks.signIn("nolinks", h.token("z", "chat-app"))
	h.setRules(gateRules)

	old := seedOldOwnLink(h, "alice", h.srv.now().Add(time.Hour))
	runs := len(h.eventsWith("LINK"))
	code, exp := alice.ownLinkOf()
	if m := inviteCodeShape.FindStringSubmatch(code); m == nil || m[1] != "alice" {
		t.Fatalf("an old link made a code: %q", code)
	}
	if left := time.Unix(exp, 0).Sub(h.srv.now()); left < linkTTL-time.Minute || left > linkTTL {
		t.Fatalf("the code's expiry: %v from now", left)
	}
	if n := len(h.eventsWith("LINK")); n != runs+1 {
		t.Fatalf("%d LINK runs for the code, want 1", n-runs)
	}
	if d := ownLinkRecord(h, "alice"); d.Token != code || d.Was != old || !d.WasExpires.After(h.srv.now()) ||
		d.WasExpires.After(h.srv.now().Add(time.Hour)) {
		t.Fatalf("the record: %+v", d)
	}
	if again, _ := alice.ownLinkOf(); again != code {
		t.Fatal("asked again, the code is another")
	}

	// Both let newcomers in, and both are alice's.
	for i, pass := range []string{old, code} {
		nick := []string{"lejamon", "mo"}[i]
		c := h.dial(nick)
		if l := c.authWith(pass, nick, h.token(nick, "chat-app")); !strings.Contains(l, " 900 ") {
			t.Fatalf("%s: %q", nick, l)
		}
		if f := lastLogin(h); f["invited"] != true || f["by"] != "alice" || f["via"] != "link" {
			t.Fatalf("%s's run: %v", nick, f)
		}
		bob.send("ROOM REDEEM " + pass)
		bob.expect("ROOM REDEEMED * alice link")
	}

	// Past when the old one was made to expire, only the code is open.
	skew.Store(int64(2 * time.Hour))
	late := h.dial("late")
	if l := late.authWith(old, "late", h.token("late", "chat-app")); !strings.Contains(l, "pause is by invitation") {
		t.Fatalf("an old link past its expiry: %q", l)
	}
	bob.send("ROOM REDEEM " + old)
	bob.expect("FAIL ROOM INVALID_LINK REDEEM :That invitation link was revoked or has expired")
	bob.send("ROOM REDEEM " + code)
	bob.expect("ROOM REDEEMED * alice link")
	if again, _ := alice.ownLinkOf(); again != code {
		t.Fatal("the code changed when the old link expired")
	}

	// Revoked, both close.
	old2 := seedOldOwnLink(h, "bob", h.srv.now().Add(10*24*time.Hour))
	code2, _ := bob.ownLinkOf()
	if d := ownLinkRecord(h, "bob"); d.Token != code2 || d.Was != old2 {
		t.Fatalf("bob's record: %+v", d)
	}
	bob.send("ROOM REVOKE")
	bob.expect("ROOM REVOKED * 1")
	for _, pass := range []string{old2, code2} {
		alice.send("ROOM REDEEM " + pass)
		alice.expect("FAIL ROOM INVALID_LINK REDEEM :That invitation link was revoked or has expired")
		if linkKept(h, pass) {
			t.Fatal("a revoked link is kept")
		}
	}
	gone := h.dial("gone")
	if l := gone.authWith(old2, "gone", h.token("gone", "chat-app")); !strings.Contains(l, "pause is by invitation") {
		t.Fatalf("an old link revoked: %q", l)
	}
	bob.send("ROOM REVOKE")
	bob.expect("ROOM REVOKED * 0")

	// The stack refusing a code, the old link is the answer, as it was.
	old3 := seedOldOwnLink(h, "nolinks", h.srv.now().Add(time.Hour))
	nolinks.send("ROOM LINK")
	nolinks.expect("ROOM LINK * " + old3 + " ")
	if d := ownLinkRecord(h, "nolinks"); d.Token != old3 || d.Was != "" {
		t.Fatalf("a refused code changed the record: %+v", d)
	}
	noTokens(h, old, code, old2, code2, old3)
}

// TestAnOldOwnLinkUpgradedOnce — connections upgrading one old link at
// once make one code, which each of them is given.
func TestAnOldOwnLinkUpgradedOnce(t *testing.T) {
	h := newHarness(t, nil)
	n := h.srv.network("t1")
	old := seedOldOwnLink(h, "alice", h.srv.now().Add(time.Hour))
	const many = 8
	var (
		wg   sync.WaitGroup
		got  [many]ownLinkDoc
		made [many]bool
		errs [many]error
	)
	for i := range many {
		wg.Go(func() { got[i], made[i], errs[i] = n.makeOwnLink(context.Background(), "alice") })
	}
	wg.Wait()
	makers := 0
	for i := range many {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if made[i] {
			makers++
		}
		if got[i].Token != got[0].Token || !inviteCode(got[i].Token) || got[i].Was != old {
			t.Fatalf("connection %d was given %+v; connection 0, %+v", i, got[i], got[0])
		}
	}
	if d := ownLinkRecord(h, "alice"); makers != 1 || d.Token != got[0].Token || d.Was != old {
		t.Fatalf("%d made it; the record: %+v", makers, d)
	}
	if !linkKept(h, old) || !linkKept(h, got[0].Token) {
		t.Fatal("a link is lost")
	}
}

// TestOldRoomLinks — a room's link made before codes lets newcomers in,
// and is redeemed, as ever, until revoked.
func TestOldRoomLinks(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(roomRules) // alice and bob came before the gate
	alice, bob := h.dial("alice"), h.dial("bob")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	h.setRules(gateRules)
	room := alice.makeRoom("#club", "private")
	old := seedOldRoomLink(h, room, "alice")

	lej := h.dial("lejamon")
	if l := lej.authWith(old, "lejamon", h.token("l", "chat-app")); !strings.Contains(l, " 900 ") {
		t.Fatalf("the newcomer: %q", l)
	}
	lej.registered()
	if f := lastLogin(h); f["invited"] != true || f["by"] != "alice" || f["via"] != "room" {
		t.Fatalf("the newcomer's run: %v", f)
	}
	bob.send("ROOM REDEEM " + strings.ToUpper(old))
	bob.expect("ROOM REDEEMED " + room + " alice private")
	if d := roomOf(h, h.srv, room); d.Invited["lejamon"].By != "alice" || d.Invited["bob"].By != "alice" {
		t.Fatalf("the room after: %+v", d.Invited)
	}

	alice.send("ROOM REVOKE " + room)
	alice.expect("ROOM REVOKED " + room + " 1")
	late := h.dial("late")
	if l := late.authWith(old, "late", h.token("late", "chat-app")); !strings.Contains(l, "pause is by invitation") {
		t.Fatalf("a revoked link: %q", l)
	}
	noTokens(h, old)
}

// guessesOf is a badinv.* count.
func guessesOf(h *harness, key string) guessesDoc {
	h.t.Helper()
	var d guessesDoc
	raw, found, err := h.srv.kv.Get(context.Background(), "t1", clusterNS, key)
	if err != nil || !found || json.Unmarshal(raw, &d) != nil {
		h.t.Fatalf("the count %s: found %v, %v", key, found, err)
	}
	return d
}

// TestWrongInvitationsCapped — ten wrong invitations a day: an account's
// next ROOM REDEEM, even of an open link, is refused, with the FAIL a
// bad link has; a right one between, or one not shaped as an invitation,
// isn't counted. An identity signing in for the first time brings no
// invitation past its tenth wrong one. Others are let be, and a day on,
// each may try again.
func TestWrongInvitationsCapped(t *testing.T) {
	h := newHarness(t, nil)
	var skew atomic.Int64
	h.srv.now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	h.setRules(roomRules) // all came before the gate
	alice, bob, carol := h.dial("alice"), h.dial("bob"), h.dial("carol")
	alice.signIn("alice", h.token("a", "chat-app"))
	bob.signIn("bob", h.token("b", "chat-app"))
	carol.signIn("carol", h.token("c", "chat-app"))
	h.setRules(gateRules)
	right, _ := alice.ownLinkOf()

	// wrong is well formed, and no one's: a token from before codes, or a
	// code of a nick no one has.
	wrong := func(i int) string {
		if i%2 == 0 {
			return strings.Repeat(string(rune('a'+i)), 26)
		}
		return fmt.Sprintf("nobody-%s-%s-%s", inviteWords[i], inviteWords[i+1], inviteWords[i+2])
	}
	const (
		invalid = "FAIL ROOM INVALID_LINK REDEEM :That invitation link was revoked or has expired"
		tooMany = "FAIL ROOM INVALID_LINK REDEEM :Too many wrong invitation codes today: try again tomorrow"
	)

	bob.send("ROOM REDEEM nonsense")
	bob.expect(invalid)
	for i := range maxGuesses {
		if i == maxGuesses/2 {
			bob.send("ROOM REDEEM " + right)
			bob.expect("ROOM REDEEMED * alice link")
		}
		bob.send("ROOM REDEEM " + wrong(i))
		bob.expect(invalid)
	}
	for _, l := range []string{right, wrong(maxGuesses)} {
		bob.send("ROOM REDEEM " + l)
		bob.expect(tooMany)
	}
	if d := guessesOf(h, acctGuessesKey("bob")); d.N != maxGuesses {
		t.Fatalf("bob's count: %+v", d)
	}
	carol.send("ROOM REDEEM " + right)
	carol.expect("ROOM REDEEMED * alice link")

	// Signing in for the first time, by identity: past ten wrong ones, a
	// right one is no invitation.
	for i := range maxGuesses {
		c := h.dial(fmt.Sprintf("guess%d", i))
		c.sendAuth(wrong(i), "guesser", h.token("g", "chat-app"))
		c.expect("FAIL AUTHENTICATE INVITATION_NEEDED")
		c.authAnswer()
	}
	c := h.dial("guess-right")
	c.sendAuth(right, "guesser", h.token("g", "chat-app"))
	c.expect("FAIL AUTHENTICATE INVITATION_NEEDED")
	if l := c.authAnswer(); !strings.Contains(l, "pause is by invitation") {
		t.Fatalf("a right one past the cap: %q", l)
	}
	if f := lastLogin(h); f["new"] != true || f["invited"] != false {
		t.Fatalf("a right one past the cap: %v", f)
	}
	if _, ok := acctOf(h, h.srv, "g"); ok {
		t.Fatal("a right one past the cap let them in")
	}
	if d := guessesOf(h, idGuessesKey(testIssuer, "g")); d.N != maxGuesses {
		t.Fatalf("the identity's count: %+v", d)
	}
	other := h.dial("other")
	if l := other.authWith(right, "other", h.token("o", "chat-app")); !strings.Contains(l, " 900 ") {
		t.Fatalf("someone else with it: %q", l)
	}

	// A day on, each may try again.
	skew.Store(int64(guessWindow + time.Minute))
	bob.send("ROOM REDEEM " + right)
	bob.expect("ROOM REDEEMED * alice link")
	again := h.dial("guess-again")
	if l := again.authWith(right, "guesser", h.token("g", "chat-app")); !strings.Contains(l, " 900 ") {
		t.Fatalf("the guesser a day on: %q", l)
	}
	if f := lastLogin(h); f["invited"] != true || f["by"] != "alice" {
		t.Fatalf("the guesser's run a day on: %v", f)
	}
	noTokens(h, right)
}
