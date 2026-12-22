package irc

import (
	"errors"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/ergochat/irc-go/ircmsg"
	"go.uber.org/zap"
)

// The commands for rooms (rooms.go): ROOM, and JOIN, INVITE, KICK, MODE
// and LIST as they apply to rooms.
//
//	ROOM CREATE <#name> <public|private>  claim a name; ROOM CREATED <name> <mode>
//	ROOM LIST                             ROOM LIST <name> <role> <by> <mode> …, ROOM LISTEND
//	ROOM LEAVE <room>                     stop being a member (an owner can't)
//	ROOM DECLINE <room>                   drop an invitation
//	ROOM DELETE <room>                    end a room, and its history
//	ROOM LINK <room>                      an invitation link: ROOM LINK <room> <token> <expires, unix>
//	ROOM REDEEM <token>                   take one: ROOM REDEEMED <room> <by> <mode>, then JOIN
//	ROOM REVOKE <room>                    close the links you made (all, for the owner): ROOM REVOKED <room> <n>
//	ROOM INTEREST <kind>                  say the user would want a kind of room
//
// CREATE, DELETE, LINK, INVITE, KICK, a mode change and a JOIN are runs
// of the stack, with @irc.cmd and facts saying what is asked, and each
// needs its allow. LIST, LEAVE, DECLINE, REDEEM and REVOKE are the
// account's own business: no run. A link's token is said once, to the
// connection that asked, and is in no run's facts and no log.
//
// ROOM INTEREST <kind> is a run and nothing else, from before rooms:
// @irc.verb = "INTEREST" and @irc.kind, so a stack can count who would
// want a kind of room. Its allow is answered NOTE ROOM INTEREST <kind>
// :<the reason, or "Noted">; without it, nothing was kept, and the answer
// says so.

var (
	roomKind = regexp.MustCompile(`^[a-z]{1,16}$`)
	roomVerb = regexp.MustCompile(`^[A-Z]{1,16}$`) // one echoed back
)

func (c *client) roomCmd(m ircmsg.Message) error {
	verb := strings.ToUpper(param(m, 0))
	switch verb {
	case "":
		c.fail("ROOM", "NEED_MORE_PARAMS", "Missing parameters")
	case "INTEREST":
		return c.roomInterest(m)
	case "CREATE":
		return c.roomCreate(m)
	case "LIST":
		c.roomList()
	case "LEAVE", "DECLINE", "DELETE":
		return c.roomChange(verb, param(m, 1))
	case "LINK":
		if len(m.Params) < 2 {
			return c.ownLinkCmd()
		}
		return c.roomLink(param(m, 1))
	case "REDEEM":
		c.roomRedeem(param(m, 1))
	case "REVOKE":
		if len(m.Params) < 2 {
			c.ownRevoke()
			return nil
		}
		c.roomRevoke(param(m, 1))
	default:
		if !roomVerb.MatchString(verb) {
			verb = "*"
		}
		c.fail("ROOM", "INVALID_PARAMS", verb, "Unknown ROOM command")
	}
	return nil
}

func (c *client) roomInterest(m ircmsg.Message) error {
	kind := strings.ToLower(param(m, 1))
	if !roomKind.MatchString(kind) {
		c.fail("ROOM", "INVALID_PARAMS", "INTEREST", "Say which kind of room: ROOM INTEREST private")
		return nil
	}
	v, err := c.ask(map[string]any{
		"cmd": "ROOM", "verb": "INTEREST", "kind": kind, "account": c.account, "nick": c.account,
	})
	if err != nil {
		if terminal(err) {
			return err
		}
		c.fail("ROOM", "TEMPORARILY_UNAVAILABLE", "INTEREST", kind, "Not noted; try again")
		return nil
	}
	if v.action != "allow" {
		c.fail("ROOM", "NOT_COUNTED", "INTEREST", kind, "This network isn't asking about that"+v.reasonSuffix())
		return nil
	}
	note := "Noted"
	if r := v.reasonSuffix(); r != "" {
		note = r[2:]
	}
	c.send(nil, c.host, "NOTE", "ROOM", "INTEREST", kind, note)
	return nil
}

func (c *client) roomCreate(m ircmsg.Message) error {
	if strings.EqualFold(param(m, 1), kindGroup) {
		return c.groupCreate(m.Params[2:])
	}
	busy := func() { c.fail("ROOM", "TEMPORARILY_UNAVAILABLE", "CREATE", "No room made; try again") }
	name, mode := fold(param(m, 1)), strings.ToLower(param(m, 2))
	if !validRoomName(name) {
		c.fail("ROOM", "INVALID_NAME", "CREATE", "A room's name is # then lowercase letters, digits, - _ or ., without spaces, 40 characters at most: #book-club")
		return nil
	}
	if mode != modePublic && mode != modePrivate {
		c.fail("ROOM", "INVALID_PARAMS", "CREATE", name, "Say who may join: ROOM CREATE "+name+" public, or private")
		return nil
	}
	taken, err := c.net.nameTaken(c.ctx, name)
	if err != nil {
		c.log.Warn("irc: reading a room", zap.String("err", err.Error()))
		busy()
		return nil
	}
	if taken {
		c.fail("ROOM", "NAME_TAKEN", "CREATE", name, "That name is taken")
		return nil
	}
	views, err := c.net.myRooms(c.ctx, c.account)
	if err != nil {
		c.log.Warn("irc: reading an account's rooms", zap.String("err", err.Error()))
		busy()
		return nil
	}
	owned, rooms := roomCounts(views)
	if rooms >= c.srv.cfg.limits.rooms {
		c.fail("ROOM", "TOO_MANY_ROOMS", "CREATE", "You're in as many rooms as you can be")
		return nil
	}
	v, err := c.ask(map[string]any{
		"cmd": "ROOM", "verb": "CREATE", "channel": name, "kind": mode,
		"owned": owned, "rooms": rooms, "account": c.account, "nick": c.account,
	})
	if err != nil {
		if terminal(err) {
			return err
		}
		busy()
		return nil
	}
	if v.action != "allow" {
		c.fail("ROOM", "NOT_ALLOWED", "CREATE", name, "You can't make a room here"+v.reasonSuffix())
		return nil
	}
	doc, err := c.net.createRoom(c.ctx, c.account, name, mode)
	if errors.Is(err, errNameTaken) {
		c.fail("ROOM", "NAME_TAKEN", "CREATE", name, "That name is taken")
		return nil
	}
	if err != nil {
		c.log.Warn("irc: making a room", zap.String("err", err.Error()))
		busy()
		return nil
	}
	c.send(nil, c.host, "ROOM", "CREATED", doc.Name, doc.mode())
	c.rc.AddFuel(1)
	return nil
}

// groupCreate is ROOM CREATE group <nick> [<nick>…]: with the stack's
// allow, a group (rooms.go) of c and the people named, each a member at
// once, and told so by an INVITE on every node; someone who has muted c is
// only invited, which they never see. Its name is core's, said back in
// ROOM CREATED.
func (c *client) groupCreate(nicks []string) error {
	busy := func() { c.fail("ROOM", "TEMPORARILY_UNAVAILABLE", "CREATE", "No group started; try again") }
	var people []string
	seen := map[string]bool{c.account: true}
	for _, n := range nicks {
		for _, nick := range strings.Split(n, ",") {
			if nick == "" {
				continue
			}
			if !validNick(nick) {
				c.numeric("401", nick, "No such nick")
				return nil
			}
			if f := fold(nick); !seen[f] {
				seen[f] = true
				people = append(people, f)
			}
		}
	}
	switch {
	case len(people) == 0:
		c.fail("ROOM", "NEED_MORE_PARAMS", "CREATE", "Say who with: ROOM CREATE group <nick> [<nick>…]")
		return nil
	case len(people)+1 > c.srv.newPeopleCap():
		c.fail("ROOM", "ROOM_FULL", "CREATE", "That's more people than a group can have")
		return nil
	}
	for _, p := range people {
		_, exists, err := c.srv.kv.Get(c.ctx, c.net.tenant, nsNick, p)
		if err != nil {
			c.log.Warn("irc: looking up an account", zap.String("err", err.Error()))
			busy()
			return nil
		}
		if !exists {
			c.numeric("401", p, "No such nick")
			return nil
		}
	}
	views, err := c.net.myRooms(c.ctx, c.account)
	if err != nil {
		c.log.Warn("irc: reading an account's rooms", zap.String("err", err.Error()))
		busy()
		return nil
	}
	owned, rooms := roomCounts(views)
	if rooms >= c.srv.cfg.limits.rooms {
		c.fail("ROOM", "TOO_MANY_ROOMS", "CREATE", "You're in as many rooms as you can be")
		return nil
	}
	name, err := newGroupName()
	if err != nil {
		busy()
		return nil
	}
	v, err := c.ask(map[string]any{
		"cmd": "ROOM", "verb": "CREATE", "channel": name, "kind": kindGroup, "people": len(people) + 1,
		"owned": owned, "rooms": rooms, "account": c.account, "nick": c.account,
	})
	if err != nil {
		if terminal(err) {
			return err
		}
		busy()
		return nil
	}
	if v.action != "allow" {
		c.fail("ROOM", "NOT_ALLOWED", "CREATE", "You can't start a group here"+v.reasonSuffix())
		return nil
	}
	invite := map[string]bool{}
	for _, p := range people {
		if c.net.mutedBy(c.ctx, p, c.account) {
			invite[p] = true
		}
	}
	doc, err := c.net.createGroup(c.ctx, name, c.account, people, invite)
	if err != nil {
		c.log.Warn("irc: starting a group", zap.String("err", err.Error()))
		busy()
		return nil
	}
	c.send(nil, c.host, "ROOM", "CREATED", doc.Name, kindGroup)
	for _, p := range people {
		c.net.invited(c.account, p, doc.Name)
		c.net.publishInvite(c.account, p, doc.Name)
	}
	c.rc.AddFuel(1 + int64(len(people))/5)
	return nil
}

func (c *client) roomList() {
	views, err := c.net.myRooms(c.ctx, c.account)
	if err != nil {
		c.log.Warn("irc: reading an account's rooms", zap.String("err", err.Error()))
		c.fail("ROOM", "TEMPORARILY_UNAVAILABLE", "LIST", "Your rooms are unavailable just now")
		return
	}
	for _, v := range views {
		if v.role == roleInvited && c.mutes(v.by) {
			continue // an invitation from someone muted (people.go)
		}
		c.send(nil, c.host, "ROOM", "LIST", v.doc.Name, v.role, v.by, v.doc.listed())
	}
	c.send(nil, c.host, "ROOM", "LISTEND", "End of ROOM LIST")
	c.rc.AddFuel(1)
}

// roomChange is LEAVE, DECLINE and DELETE.
func (c *client) roomChange(verb, name string) error {
	echo := name
	if !validChannel(echo) {
		echo = "*"
	}
	nosuch := func() { c.fail("ROOM", "NO_SUCH_ROOM", verb, echo, "No such room") }
	busy := func() { c.fail("ROOM", "TEMPORARILY_UNAVAILABLE", verb, echo, "Nothing changed; try again") }
	if !validChannel(name) {
		nosuch()
		return nil
	}
	f := fold(name)
	doc, found, err := c.net.room(c.ctx, f, c.account)
	if err != nil {
		c.log.Warn("irc: reading a room", zap.String("err", err.Error()))
		busy()
		return nil
	}
	if !found || !doc.live() {
		nosuch()
		return nil
	}
	member, invited := doc.member(c.account), doc.invited(c.account)
	switch verb {
	case "LEAVE":
		switch {
		case !member && !invited:
			c.fail("ROOM", "NOT_MEMBER", verb, doc.Name, "You aren't in that room")
			return nil
		case doc.Owner == c.account:
			c.fail("ROOM", "OWNER_CANNOT_LEAVE", verb, doc.Name, "You own this room, so it stays yours; PART hides it")
			return nil
		case invited:
			err = c.net.withdraw(c.ctx, f, c.account)
		default:
			err = c.net.removeMember(c.ctx, f, c.account, c.account, "")
		}
		if err == nil {
			if doc.group() {
				c.net.endIfEmpty(c.ctx, f, c.account) // the last one out
			}
			c.send(nil, c.host, "ROOM", "LEFT", doc.Name)
		}
	case "DECLINE":
		switch {
		case member:
			c.fail("ROOM", "NOT_INVITED", verb, doc.Name, "You're in this room; ROOM LEAVE leaves it")
			return nil
		case !invited:
			c.fail("ROOM", "NOT_INVITED", verb, doc.Name, "You weren't invited to that room")
			return nil
		}
		if err = c.net.withdraw(c.ctx, f, c.account); err == nil {
			c.send(nil, c.host, "ROOM", "DECLINED", doc.Name)
		}
	case "DELETE":
		v, aerr := c.ask(map[string]any{
			"cmd": "ROOM", "verb": "DELETE", "channel": doc.Name, "owner": doc.Owner == c.account,
			"member": member, "private": doc.private(), "members": doc.people(),
			"account": c.account, "nick": c.account,
		})
		if aerr != nil {
			if terminal(aerr) {
				return aerr
			}
			busy()
			return nil
		}
		if v.action != "allow" {
			c.fail("ROOM", "NOT_ALLOWED", verb, doc.Name, "You can't delete this room"+v.reasonSuffix())
			return nil
		}
		if _, err = c.net.deleteRoom(c.ctx, f, c.account); err == nil {
			c.send(nil, c.host, "ROOM", "DELETED", doc.Name)
		}
	}
	switch {
	case err == nil:
		c.rc.AddFuel(1)
	case errors.Is(err, errRoomGone), errors.Is(err, errNotMember), errors.Is(err, errNotInvited):
		nosuch() // changed underneath: as it stands now
	default:
		c.log.Warn("irc: changing a room", zap.String("err", err.Error()))
		busy()
	}
	return nil
}

// roomOf reads the live room name, for verb, which c must be a member of.
// false means it was answered.
func (c *client) roomOf(verb, name string) (roomDoc, bool) {
	return c.roomFor("ROOM", verb, name)
}

// roomFor is roomOf for a verb of the command cmd, which is what a
// refusal is a FAIL of. What the room's sets say of others is read too.
func (c *client) roomFor(cmd, verb, name string, others ...string) (roomDoc, bool) {
	echo := name
	if !validChannel(echo) {
		echo = "*"
	}
	if !validChannel(name) {
		c.fail(cmd, "NO_SUCH_ROOM", verb, echo, "No such room")
		return roomDoc{}, false
	}
	doc, found, err := c.net.room(c.ctx, fold(name), append([]string{c.account}, others...)...)
	switch {
	case err != nil:
		c.log.Warn("irc: reading a room", zap.String("err", err.Error()))
		c.fail(cmd, "TEMPORARILY_UNAVAILABLE", verb, echo, "Nothing changed; try again")
	case !found || !doc.live():
		c.fail(cmd, "NO_SUCH_ROOM", verb, echo, "No such room")
	case !doc.member(c.account):
		c.fail(cmd, "NOT_MEMBER", verb, doc.Name, "You aren't in that room")
	default:
		return doc, true
	}
	return roomDoc{}, false
}

// roomLink is ROOM LINK <room>: by a member, with the stack's allow, an
// invitation link that brings in anyone who has it, for 30 days. Its
// token is said once, here.
func (c *client) roomLink(name string) error {
	doc, ok := c.roomOf("LINK", name)
	if !ok {
		return nil
	}
	busy := func() { c.fail("ROOM", "TEMPORARILY_UNAVAILABLE", "LINK", doc.Name, "No link made; try again") }
	open, err := c.net.openLinksOf(c.ctx, &doc)
	switch {
	case err != nil:
		c.log.Warn("irc: reading a room's links", zap.String("err", err.Error()))
		busy()
		return nil
	case open >= c.srv.cfg.limits.links:
		c.fail("ROOM", "TOO_MANY_LINKS", "LINK", doc.Name, "This room has as many open links as it can; ROOM REVOKE closes yours")
		return nil
	case doc.people() >= c.srv.peopleCap(doc):
		c.fail("ROOM", "ROOM_FULL", "LINK", doc.Name, "This room is full")
		return nil
	}
	v, err := c.ask(map[string]any{
		"cmd": "ROOM", "verb": "LINK", "channel": doc.Name, "room": true, "private": doc.private(),
		"owner": doc.Owner == c.account, "members": doc.people(), "links": open,
		"account": c.account, "nick": c.account,
	})
	if err != nil {
		if terminal(err) {
			return err
		}
		busy()
		return nil
	}
	if v.action != "allow" {
		c.fail("ROOM", "NOT_ALLOWED", "LINK", doc.Name, "You can't make a link to this room"+v.reasonSuffix())
		return nil
	}
	token, expires, err := c.net.makeLink(c.ctx, doc.Name, c.account, doc.Gen)
	switch {
	case errors.Is(err, errManyLinks):
		c.fail("ROOM", "TOO_MANY_LINKS", "LINK", doc.Name, "This room has as many open links as it can; ROOM REVOKE closes yours")
	case errors.Is(err, errRoomFull):
		c.fail("ROOM", "ROOM_FULL", "LINK", doc.Name, "This room is full")
	case errors.Is(err, errRoomGone), errors.Is(err, errNotMember):
		c.fail("ROOM", "NO_SUCH_ROOM", "LINK", doc.Name, "No such room")
	case err != nil:
		c.log.Warn("irc: making a link", zap.String("err", err.Error()))
		busy()
	default:
		c.send(nil, c.host, "ROOM", "LINK", doc.Name, token, strconv.FormatInt(expires.Unix(), 10))
		c.rc.AddFuel(1)
	}
	return nil
}

// roomRedeem is ROOM REDEEM <code>: an invitation link taken, its room
// is said, and c is invited to it; JOIN goes in. Every connection of c's
// hears the invitation, as for INVITE. Each is one of c's guesses for the
// day (takeGuess), given back unless it finds no open invitation; with
// none left, nothing is looked up.
func (c *client) roomRedeem(token string) {
	token = strings.ToLower(token)
	bad := func() {
		c.fail("ROOM", "INVALID_LINK", "REDEEM", "That invitation link was revoked or has expired")
	}
	if !validInvitation(token) {
		bad()
		return
	}
	key := acctGuessesKey(c.account)
	since, left, err := c.net.takeGuess(c.ctx, key)
	switch {
	case err != nil:
		c.log.Warn("irc: counting a redeem's guesses", zap.String("err", err.Error()))
		c.fail("ROOM", "TEMPORARILY_UNAVAILABLE", "REDEEM", "Nothing changed; try again")
		return
	case !left:
		c.fail("ROOM", "INVALID_LINK", "REDEEM", "Too many wrong invitation codes today: try again tomorrow")
		return
	}
	wrong := false
	defer func() {
		if !wrong {
			c.net.giveBack(c.ctx, key, since)
		}
	}()
	switch by, own, err := c.net.ownLinkOf(c.ctx, token); {
	case err != nil:
		c.log.Warn("irc: reading a link", zap.String("err", err.Error()))
		c.fail("ROOM", "TEMPORARILY_UNAVAILABLE", "REDEEM", "Nothing changed; try again")
		return
	case own && by == "":
		wrong = true
		bad()
		return
	case own:
		// Someone's own link: nothing to take, but whose it is, for the
		// client to open their conversation.
		c.send(nil, c.host, "ROOM", "REDEEMED", "*", by, "link")
		c.rc.AddFuel(1)
		return
	}
	doc, by, used, err := c.net.redeemLink(c.ctx, token, c.account)
	switch {
	case errors.Is(err, errBadLink):
		wrong = true
		bad()
		return
	case errors.Is(err, errBanned):
		c.fail("ROOM", "BANNED", "REDEEM", doc.Name, "You're banned from that room")
		return
	case errors.Is(err, errRoomFull):
		c.fail("ROOM", "ROOM_FULL", "REDEEM", doc.Name, "That room is full")
		return
	case err != nil:
		c.log.Warn("irc: redeeming a link", zap.String("err", err.Error()))
		c.fail("ROOM", "TEMPORARILY_UNAVAILABLE", "REDEEM", "Nothing changed; try again")
		return
	}
	if used {
		c.net.invited(by, c.account, doc.Name)
		c.net.publishInvite(by, c.account, doc.Name)
	}
	c.send(nil, c.host, "ROOM", "REDEEMED", doc.Name, by, doc.listed())
	c.rc.AddFuel(1)
}

// roomRevoke is ROOM REVOKE <room>: the open links to it that c made, or,
// for its owner, all of them, closed.
func (c *client) roomRevoke(name string) {
	doc, ok := c.roomOf("REVOKE", name)
	if !ok {
		return
	}
	n, err := c.net.revokeLinks(c.ctx, doc.Name, c.account)
	switch {
	case errors.Is(err, errRoomGone), errors.Is(err, errNotMember):
		c.fail("ROOM", "NO_SUCH_ROOM", "REVOKE", doc.Name, "No such room")
	case err != nil:
		c.log.Warn("irc: revoking links", zap.String("err", err.Error()))
		c.fail("ROOM", "TEMPORARILY_UNAVAILABLE", "REVOKE", doc.Name, "Nothing changed; try again")
	default:
		c.send(nil, c.host, "ROOM", "REVOKED", doc.Name, strconv.Itoa(n))
		c.rc.AddFuel(1)
	}
}

// joinRoom is a JOIN of a room (doc): a member, or anyone not banned to
// a public room, or someone invited to a private one, gets in, with the
// stack's allow, and is a member from then on.
func (c *client) joinRoom(doc roomDoc) error {
	name, f := doc.Name, doc.Name
	busy := func() { c.fail("JOIN", "TEMPORARILY_UNAVAILABLE", name, "Couldn't join just now; try again") }
	member, invited := doc.member(c.account), doc.invited(c.account)
	refused := func(err error) bool {
		switch {
		case errors.Is(err, errBanned):
			c.numeric("474", name, "Cannot join channel (+b)")
		case errors.Is(err, errNotInvited):
			c.numeric("473", name, "Cannot join channel (+i)")
		case errors.Is(err, errRoomFull):
			c.numeric("471", name, "Cannot join channel (+l)")
		case errors.Is(err, errRoomGone):
			c.numeric("403", name, "No such channel")
		default:
			return false
		}
		return true
	}
	switch {
	case member:
	case doc.banned(c.account):
		refused(errBanned)
		return nil
	case doc.private() && !invited:
		refused(errNotInvited)
		return nil
	case !invited && c.net.full(c.ctx, &doc):
		refused(errRoomFull)
		return nil
	}
	facts := map[string]any{
		"cmd": "JOIN", "channel": name, "account": c.account, "nick": c.account,
		"room": true, "private": doc.private(), "member": member, "invited": invited,
		"owner": doc.Owner == c.account, "members": doc.people(),
	}
	if !member {
		views, err := c.net.myRooms(c.ctx, c.account)
		if err != nil {
			c.log.Warn("irc: reading an account's rooms", zap.String("err", err.Error()))
			busy()
			return nil
		}
		_, rooms := roomCounts(views)
		if rooms >= c.srv.cfg.limits.rooms {
			c.numeric("405", name, "You have joined too many channels")
			return nil
		}
		facts["rooms"] = rooms
	}
	v, err := c.ask(facts)
	if err != nil {
		if terminal(err) {
			return err
		}
		busy()
		return nil
	}
	if v.action != "allow" {
		c.numeric("474", name, "Cannot join channel"+v.reasonSuffix())
		return nil
	}
	if !member {
		if err := c.net.enter(c.ctx, f, c.account, doc.Gen); err != nil {
			if !refused(err) {
				c.log.Warn("irc: joining a room", zap.String("err", err.Error()))
				busy()
			}
			return nil
		}
	}
	mark := ""
	if c.has(capReadMarker) {
		at, err := c.srv.readMark(c.ctx, c.rc.Tenant, c.account, chanID(f))
		if err != nil {
			c.log.Warn("irc: reading a read marker", zap.String("err", err.Error()))
		}
		mark = markParam(at)
	}
	ch, err := c.net.join(c.ctx, c, name, mark, &roomJoin{gen: doc.Gen})
	if errors.Is(err, errRoomGone) {
		c.numeric("403", name, "No such channel")
		return nil
	}
	if err != nil {
		c.log.Warn("irc: joining a room", zap.String("err", err.Error()))
		busy()
		return nil
	}
	c.channels[ch.folded] = ch
	return nil
}

// roomRecord reads the record of the room ch, which c is in, for cmd, and
// what its sets say of others. false means it was answered: the record
// couldn't be read, the room is gone (and ended here), or c is no longer
// a member (its kick is on its way).
func (c *client) roomRecord(cmd string, ch *channel, others ...string) (roomDoc, bool) {
	doc, found, err := c.net.room(c.ctx, ch.folded, append([]string{c.account}, others...)...)
	if err != nil {
		c.log.Warn("irc: reading a room", zap.String("err", err.Error()))
		c.fail(cmd, "TEMPORARILY_UNAVAILABLE", ch.name, "Nothing changed; try again")
		return roomDoc{}, false
	}
	gen := ch.generation()
	if !found || !doc.live() || doc.Gen != gen {
		c.net.lostRoom(ch.folded, gen)
		c.numeric("442", ch.name, "You're not on that channel")
		return roomDoc{}, false
	}
	if !doc.member(c.account) {
		c.numeric("442", ch.name, "You're not on that channel")
		return roomDoc{}, false
	}
	return doc, true
}

// inviteCmd is INVITE <nick> <room>: by a member, with the stack's allow.
// The invitee's connections hear it at once, on every node; it waits in
// their ROOM LIST until they JOIN or ROOM DECLINE.
func (c *client) inviteCmd(m ircmsg.Message) error {
	if len(m.Params) < 2 {
		c.numeric("461", "INVITE", "Not enough parameters")
		return nil
	}
	nick, name := m.Params[0], m.Params[1]
	busy := func() { c.fail("INVITE", "TEMPORARILY_UNAVAILABLE", name, "Not invited; try again") }
	ch, _ := c.joined(name)
	if ch == nil {
		c.numeric("442", name, "You're not on that channel")
		return nil
	}
	if !ch.room {
		c.fail("INVITE", "INVALID_TARGET", ch.name, "Only rooms take invitations")
		return nil
	}
	if !validNick(nick) {
		c.numeric("401", nick, "No such nick")
		return nil
	}
	target := fold(nick)
	doc, ok := c.roomRecord("INVITE", ch, target)
	if !ok {
		return nil
	}
	switch {
	case doc.member(target):
		c.numeric("443", nick, doc.Name, "is already on channel")
		return nil
	case doc.banned(target):
		c.fail("INVITE", "BANNED", doc.Name, nick, "They're banned from this room")
		return nil
	}
	_, exists, err := c.srv.kv.Get(c.ctx, c.net.tenant, nsNick, target)
	if err != nil {
		c.log.Warn("irc: looking up an account", zap.String("err", err.Error()))
		busy()
		return nil
	}
	if !exists {
		c.numeric("401", nick, "No such nick")
		return nil
	}
	if !doc.invited(target) && c.net.full(c.ctx, &doc) {
		c.fail("INVITE", "ROOM_FULL", doc.Name, "This room is full")
		return nil
	}
	v, err := c.ask(map[string]any{
		"cmd": "INVITE", "channel": doc.Name, "target": target, "room": true, "private": doc.private(),
		"owner": doc.Owner == c.account, "group": doc.group(), "members": doc.people(), "invited": doc.invited(target),
		"account": c.account, "nick": c.account,
	})
	if err != nil {
		if terminal(err) {
			return err
		}
		busy()
		return nil
	}
	if v.action != "allow" {
		c.numeric("482", doc.Name, "You can't invite to this room"+v.reasonSuffix())
		return nil
	}
	var err2 error
	switch {
	case doc.group() && !c.net.mutedBy(c.ctx, target, c.account):
		// In a group, a member at once; its members hear it from the log.
		_, err2 = c.net.addToGroup(c.ctx, ch.folded, target, c.account, doc.Gen)
	default:
		// Or, by someone the invitee has muted, an invitation they never
		// see (people.go), in a group too.
		err2 = c.net.invite(c.ctx, ch.folded, target, c.account, doc.Gen)
	}
	switch err := err2; {
	case errors.Is(err, errRoomFull):
		c.fail("INVITE", "ROOM_FULL", doc.Name, "This room is full")
		return nil
	case errors.Is(err, errBanned):
		c.fail("INVITE", "BANNED", doc.Name, nick, "They're banned from this room")
		return nil
	case errors.Is(err, errRoomGone):
		c.numeric("442", name, "You're not on that channel")
		return nil
	case err != nil:
		c.log.Warn("irc: inviting to a room", zap.String("err", err.Error()))
		busy()
		return nil
	}
	c.numeric("341", target, doc.Name)
	c.net.invited(c.account, target, doc.Name)
	c.net.publishInvite(c.account, target, doc.Name)
	c.rc.AddFuel(1)
	return nil
}

// kickCmd is KICK <room> <nick> [:reason]: with the stack's allow, the
// member is taken out, on every node. From a private room they can't come
// back unless invited again; to a public one, unless banned. An
// invitation is withdrawn the same way.
func (c *client) kickCmd(m ircmsg.Message) error {
	if len(m.Params) < 2 {
		c.numeric("461", "KICK", "Not enough parameters")
		return nil
	}
	name, nick := m.Params[0], m.Params[1]
	busy := func() { c.fail("KICK", "TEMPORARILY_UNAVAILABLE", name, "Nobody removed; try again") }
	reason := param(m, 2)
	if cleanText(reason) != "" {
		reason = ""
	}
	if len(reason) > kickLen {
		reason = strings.ToValidUTF8(reason[:kickLen], "")
	}
	ch, _ := c.joined(name)
	if ch == nil {
		c.numeric("442", name, "You're not on that channel")
		return nil
	}
	if !ch.room {
		c.numeric("482", ch.name, "You're not a channel operator")
		return nil
	}
	if !validNick(nick) {
		c.numeric("401", nick, "No such nick")
		return nil
	}
	target := fold(nick)
	doc, ok := c.roomRecord("KICK", ch, target)
	if !ok {
		return nil
	}
	switch {
	case target == c.account:
		c.fail("KICK", "CANNOT_KICK", nick, "You can't remove yourself; ROOM LEAVE leaves the room")
		return nil
	case target == doc.Owner:
		c.fail("KICK", "CANNOT_KICK", nick, "The room's owner can't be removed")
		return nil
	}
	member, invited := doc.member(target), doc.invited(target)
	if !member && !invited {
		c.numeric("441", nick, doc.Name, "They aren't on that channel")
		return nil
	}
	v, err := c.ask(map[string]any{
		"cmd": "KICK", "channel": doc.Name, "target": target, "reason": reason,
		"room": true, "private": doc.private(), "owner": doc.Owner == c.account, "invited": invited && !member,
		"account": c.account, "nick": c.account,
	})
	if err != nil {
		if terminal(err) {
			return err
		}
		busy()
		return nil
	}
	if v.action != "allow" {
		c.numeric("482", doc.Name, "You can't remove people from this room"+v.reasonSuffix())
		return nil
	}
	if member {
		err = c.net.removeMember(c.ctx, ch.folded, target, c.account, reason)
	} else {
		err = c.net.withdraw(c.ctx, ch.folded, target)
		if err == nil {
			c.send(nil, c.host, "NOTE", "KICK", "INVITATION_WITHDRAWN", doc.Name, target, "Invitation withdrawn")
		}
	}
	switch {
	case err == nil:
		c.rc.AddFuel(ch.fanOutFuel())
	case errors.Is(err, errNotMember), errors.Is(err, errNotInvited):
		c.numeric("441", nick, doc.Name, "They aren't on that channel")
	case errors.Is(err, errRoomGone):
		c.numeric("442", name, "You're not on that channel")
	default:
		c.log.Warn("irc: removing someone from a room", zap.String("err", err.Error()))
		busy()
	}
	return nil
}

// roomMode is MODE on a room c is in: its ban list (MODE <room> b), or,
// with the stack's allow, one change: +i makes it private, -i public, and
// +b and -b ban and unban a nick (or nick!*@*). Everyone in the room
// hears a change as MODE; a change to how things already are does
// nothing.
func (c *client) roomMode(ch *channel, m ircmsg.Message) error {
	change, arg := m.Params[1], param(m, 2)
	busy := func() { c.fail("MODE", "TEMPORARILY_UNAVAILABLE", ch.name, "Nothing changed; try again") }
	switch {
	case (change == "b" || change == "+b") && arg == "":
		doc, ok := c.roomRecord("MODE", ch)
		if !ok {
			return nil
		}
		if doc.hashed() {
			if err := c.net.loadAll(c.ctx, &doc); err != nil {
				c.log.Warn("irc: reading a room's bans", zap.String("err", err.Error()))
				busy()
				return nil
			}
		}
		names := make([]string, 0, len(doc.Banned))
		for a := range doc.Banned {
			names = append(names, a)
		}
		sort.Strings(names)
		for _, a := range names {
			b := doc.Banned[a]
			c.numeric("367", doc.Name, banMask(a), b.By, strconv.FormatInt(b.At.Unix(), 10))
		}
		c.numeric("368", doc.Name, "End of channel ban list")
		return nil
	case change == "+i", change == "-i":
	case (change == "+b" || change == "-b") && arg != "":
	default:
		char := strings.TrimLeft(change, "+-")
		if char == "" {
			char = change
		}
		c.numeric("472", char[:1], "is unknown mode char to me")
		return nil
	}
	target := ""
	if arg != "" {
		nick := arg
		if i := strings.IndexByte(nick, '!'); i >= 0 {
			nick = nick[:i]
		}
		if !validNick(nick) {
			c.numeric("401", arg, "No such nick")
			return nil
		}
		target = fold(nick)
	}
	doc, ok := c.roomRecord("MODE", ch)
	if !ok {
		return nil
	}
	if doc.group() {
		c.numeric("482", doc.Name, "A group has no modes; anyone in it can leave")
		return nil
	}
	if change == "+b" && (target == c.account || target == doc.Owner) {
		c.fail("MODE", "CANNOT_BAN", doc.Name, target, "Neither you nor the room's owner can be banned")
		return nil
	}
	facts := map[string]any{
		"cmd": "MODE", "channel": doc.Name, "mode": change, "room": true, "private": doc.private(),
		"owner": doc.Owner == c.account, "account": c.account, "nick": c.account,
	}
	if target != "" {
		facts["target"] = target
	}
	v, err := c.ask(facts)
	if err != nil {
		if terminal(err) {
			return err
		}
		busy()
		return nil
	}
	if v.action != "allow" {
		c.numeric("482", doc.Name, "You can't change this room's modes"+v.reasonSuffix())
		return nil
	}
	switch change {
	case "+i":
		err = c.net.setMode(c.ctx, ch.folded, c.account, modePrivate, doc.Gen)
	case "-i":
		err = c.net.setMode(c.ctx, ch.folded, c.account, modePublic, doc.Gen)
	case "+b":
		err = c.net.ban(c.ctx, ch.folded, target, c.account, doc.Gen)
	case "-b":
		err = c.net.unban(c.ctx, ch.folded, target, c.account, doc.Gen)
	}
	switch {
	case err == nil:
		c.rc.AddFuel(ch.fanOutFuel())
	case errors.Is(err, errRoomGone):
		c.numeric("442", ch.name, "You're not on that channel")
	case errors.Is(err, errManyBans):
		c.numeric("478", ch.name, "b", "The room's ban list is full")
	default:
		c.log.Warn("irc: changing a room's mode", zap.String("err", err.Error()))
		busy()
	}
	return nil
}

// listCmd is LIST: the channels c is in that aren't rooms (#lobby), then
// the public rooms, each with how many are in it and its topic.
func (c *client) listCmd() {
	for _, ch := range c.liveChannels() {
		if ch.room {
			continue
		}
		ch.mu.Lock()
		n, topic := len(ch.nicksLocked()), ch.topic.Text
		ch.mu.Unlock()
		c.numeric("322", ch.name, strconv.Itoa(n), topic)
	}
	rooms, err := c.net.publicRooms(c.ctx)
	if err != nil {
		c.log.Warn("irc: reading the directory of rooms", zap.String("err", err.Error()))
	}
	for _, d := range rooms {
		c.numeric("322", d.Name, strconv.Itoa(d.memberCount()), d.topic().Text)
	}
	c.numeric("323", "End of /LIST")
	c.rc.AddFuel(1 + int64(len(rooms))/50)
}
