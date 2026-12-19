package irc

import (
	"fmt"
	"strings"
	"testing"
)

// startGroup has c start a group with people, and returns its name.
func (c *testClient) startGroup(people string) string {
	c.t.Helper()
	c.send("ROOM CREATE group " + people)
	l := c.expect(" ROOM CREATED #_")
	f := strings.Fields(l)
	if len(f) < 5 || f[4] != "group" || len(f[3]) != 18 {
		c.t.Fatalf("ROOM CREATED: %q", l)
	}
	return f[3]
}

// TestGroups — a group (pause docs/0031): started with people, who are in
// it at once and told; anyone in it names it, adds someone (who reads
// from then on) and leaves, the one who started it too; it has no modes;
// and the last one out deletes it.
func TestGroups(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(roomRules)
	matt, luc, emma, carol := h.dial("matt"), h.dial("luc"), h.dial("emma"), h.dial("carol")
	matt.signIn("matt", h.token("m", "chat-app"))
	luc.signIn("luc", h.token("l", "chat-app"))
	emma.signIn("emma", h.token("e", "chat-app"))
	carol.signIn("carol", h.token("c", "chat-app"), "batch", "draft/chathistory")

	matt.send("ROOM CREATE group", "ROOM CREATE group nobody", "ROOM CREATE group matt")
	matt.expect("FAIL ROOM NEED_MORE_PARAMS CREATE")
	matt.expect(" 401 matt nobody ")
	matt.expect("FAIL ROOM NEED_MORE_PARAMS CREATE")
	matt.send("ROOM CREATE #_abcdefghijklmnop private") // nobody claims a group's kind of name
	matt.expect("FAIL ROOM INVALID_NAME CREATE")

	g := matt.startGroup("luc Emma,luc matt")
	if runs := h.eventsWith("ROOM"); runs[len(runs)-1]["kind"] != "group" || fmt.Sprint(runs[len(runs)-1]["people"]) != "3" {
		t.Fatalf("the CREATE's run: %v", runs[len(runs)-1])
	}
	luc.expect(":matt!matt@user/matt INVITE luc " + g)
	emma.expect(":matt!matt@user/matt INVITE emma " + g)
	carol.quiet()

	for _, c := range []*testClient{matt, luc, emma} {
		c.send("JOIN " + g)
		c.expect(" 366 ")
		c.expect(" ROOM MEMBERS " + g + " :emma luc matt")
	}
	luc.send("ROOM LIST")
	luc.expect(" ROOM LIST " + g + " member matt group")
	matt.send("ROOM LIST")
	matt.expect(" ROOM LIST " + g + " member matt group")

	// Anyone in it names it.
	luc.send("TOPIC " + g + " :TinyGo experiments")
	matt.expect(":luc!luc@user/luc TOPIC " + g + " :TinyGo experiments")
	emma.expect("TOPIC " + g + " :TinyGo experiments")
	luc.expect("TOPIC " + g + " :TinyGo experiments")
	matt.send("PRIVMSG " + g + " :before carol")
	luc.expect(":before carol")
	emma.expect(":before carol")

	// Anyone in it adds someone, who is in it at once and reads from then.
	emma.send("INVITE carol " + g)
	emma.expect(" 341 emma carol :" + g)
	carol.expect(":emma!emma@user/emma INVITE carol " + g)
	for _, c := range []*testClient{matt, luc} { // and emma, before or after her 341
		c.expect(":emma!emma@user/emma INVITE carol " + g)
	}
	if runs := h.eventsWith("INVITE"); runs[len(runs)-1]["group"] != true || runs[len(runs)-1]["owner"] != false {
		t.Fatalf("the INVITE's run: %v", runs[len(runs)-1])
	}
	carol.send("JOIN " + g)
	carol.expect(" ROOM MEMBERS " + g + " :carol emma luc matt")
	carol.send("CHATHISTORY LATEST " + g + " * 10")
	carol.expect("BATCH +")
	carol.expect("BATCH -", "before carol")
	emma.send("INVITE luc " + g)
	emma.expect(" 443 emma luc " + g)

	// No modes, and nobody's removed but by themselves.
	matt.send("MODE "+g+" -i", "MODE "+g+" +b carol", "KICK "+g+" carol")
	matt.expect(" 482 matt " + g + " :A group has no modes")
	matt.expect(" 482 matt " + g + " :A group has no modes")
	matt.expect(" 482 matt " + g + " ")
	if d := roomOf(h, h.srv, g); !d.private() || !d.group() || d.Owner != "" || len(d.Members) != 4 {
		t.Fatalf("the group: %+v", d)
	}

	// Whoever started it leaves like anyone; the others hear it.
	matt.send("ROOM LEAVE " + g)
	matt.expect(" ROOM LEFT " + g)
	luc.expect(":matt!matt@user/matt PART " + g)
	carol.expect(":matt!matt@user/matt PART " + g)
	for _, c := range []*testClient{luc, emma} {
		c.send("ROOM LEAVE " + g)
		c.expect(" ROOM LEFT " + g)
	}
	if d := roomOf(h, h.srv, g); !d.live() || len(d.Members) != 1 {
		t.Fatalf("with carol left in it: %+v", d)
	}
	carol.send("ROOM LEAVE " + g)
	carol.expect(" ROOM LEFT " + g)
	if d := roomOf(h, h.srv, g); d.live() {
		t.Fatalf("empty, and still here: %+v", d)
	}
	carol.send("ROOM LIST")
	carol.expect(" ROOM LISTEND ", g)
}

// TestGroupMuted — someone who has muted the one adding them is only
// invited, which they never see: not in a group started with them, nor
// one they're added to; added by someone else, they're in.
func TestGroupMuted(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(roomRules)
	matt, luc, emma := h.dial("matt"), h.dial("luc"), h.dial("emma")
	matt.signIn("matt", h.token("m", "chat-app"))
	luc.signIn("luc", h.token("l", "chat-app"))
	emma.signIn("emma", h.token("e", "chat-app"))
	luc.send("PEOPLE MUTE matt")
	luc.expect(" PEOPLE MUTE matt")

	g := matt.startGroup("luc emma")
	emma.expect(":matt!matt@user/matt INVITE emma " + g)
	luc.quiet()
	luc.send("ROOM LIST")
	luc.expect(" ROOM LISTEND ", g)
	if d := roomOf(h, h.srv, g); d.member("luc") || !d.invited("luc") {
		t.Fatalf("luc, who muted matt: %+v", d)
	}

	// Added by emma, whom luc hasn't muted, luc is in.
	emma.join(g)
	emma.send("INVITE luc " + g)
	luc.expect(":emma!emma@user/emma INVITE luc " + g)
	if d := roomOf(h, h.srv, g); !d.member("luc") || d.invited("luc") {
		t.Fatalf("luc, added by emma: %+v", d)
	}
}

// TestTwoNodesGroup — a group's people on two nodes hear who is added and
// who leaves.
func TestTwoNodesGroup(t *testing.T) {
	h, a, b := newClusterHarness(t)
	h.setRules(roomRules)
	matt := h.dialTo(a, "matt")
	matt.signIn("matt", h.token("m", "chat-app"))
	luc := h.dialTo(b, "luc")
	luc.signIn("luc", h.token("l", "chat-app"))
	emma := h.dialTo(a, "emma")
	emma.signIn("emma", h.token("e", "chat-app"))

	g := matt.startGroup("luc")
	luc.expect(":matt!matt@user/matt INVITE luc " + g)
	matt.join(g)
	luc.send("JOIN " + g)
	luc.expect(" ROOM MEMBERS " + g + " :luc matt")
	matt.send("INVITE emma " + g)
	emma.expect(":matt!matt@user/matt INVITE emma " + g)
	luc.expect(":matt!matt@user/matt INVITE emma " + g)
	emma.join(g)
	luc.send("PRIVMSG " + g + " :from b")
	emma.expect(":luc!luc@user/luc PRIVMSG " + g + " :from b")
	emma.send("ROOM LEAVE " + g)
	luc.expect(":emma!emma@user/emma PART " + g)
	matt.expect(":emma!emma@user/emma PART " + g)
}

// TestGroupNotify — every line in a group is a NOTIFY run for each of the
// others in it, as a direct message is (kind "group"), with what the group
// is called for them; its name, once it has one.
func TestGroupNotify(t *testing.T) {
	h := newHarness(t, nil)
	h.setRules(roomRules)
	matt, luc, emma := h.dial("matt"), h.dial("luc"), h.dial("emma")
	matt.signIn("matt", h.token("m", "chat-app"))
	luc.signIn("luc", h.token("l", "chat-app"))
	emma.signIn("emma", h.token("e", "chat-app"))
	g := matt.startGroup("luc emma")
	matt.join(g)

	matt.send("PRIVMSG " + g + " :anyone around?")
	runs := notifies(t, h, 2)
	titles := map[string]string{}
	for _, r := range runs {
		if r["kind"] != "group" || r["channel"] != g || r["account"] != "matt" || r["text"] != "anyone around?" {
			t.Fatalf("a run: %v", r)
		}
		titles[r["target"].(string)] = r["title"].(string)
	}
	if titles["luc"] != "emma, matt" || titles["emma"] != "luc, matt" || len(titles) != 2 {
		t.Fatalf("the titles: %v", titles)
	}

	matt.send("TOPIC " + g + " :Trip plans")
	matt.expect("TOPIC " + g)
	matt.send("PRIVMSG " + g + " :named now")
	runs = notifies(t, h, 4)
	if r := runs[len(runs)-1]; r["title"] != "Trip plans" {
		t.Fatalf("named: %v", r)
	}
}
