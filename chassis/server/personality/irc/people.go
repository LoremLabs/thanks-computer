package irc

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ergochat/irc-go/ircmsg"
	"go.uber.org/zap"
)

// The people an account has starred or muted (pause docs/0030): PEOPLE.
//
// A star means "I would like to encounter this person again"; a mute, "I
// would rather not hear this person". A person is one or the other, or
// neither. Both are kept with the account in the tenant's KV
// (irc.people/<account>), so every connection of it agrees, on any node
// and from any client. They are private: nobody else is told, and
// nothing counts them.
//
// A mute is applied here, as each logged line is sent to a connection
// (sendSaid), and to the account's conversations (TARGETS), its room
// invitations (INVITE, ROOM LIST) and its NOTIFY runs: so a client, and
// a stack's email or push, need do nothing to keep a muted person out.
// The muted person isn't told. Their messages are logged as anyone's, and
// a read after an unmute has them again.
//
//	PEOPLE LIST           PEOPLE STAR <nick> and PEOPLE MUTE <nick> for
//	                      each, then PEOPLE LISTEND; the connection hears
//	                      changes from then on
//	PEOPLE STAR <nick>    PEOPLE STAR <nick>, to every connection of the
//	PEOPLE MUTE <nick>    account that has listed, on every node; a change
//	PEOPLE CLEAR <nick>   that changes nothing is answered with the state
//
// A profile is a line an account says of itself, with at most one link,
// and it is public: anyone signed in may read anyone's.
//
//	PEOPLE PROFILE <nick>       PEOPLE PROFILE <nick> :<text>, empty if none
//	PEOPLE SETPROFILE [:<text>] PEOPLE PROFILE <you> :<text>; none clears it
const (
	nsPeople = "irc.people"
	// maxPeople is how many an account may star and mute, in all.
	maxPeople = 1000

	personStar  = "STAR"
	personMute  = "MUTE"
	personClear = "CLEAR"

	nsProfile = "irc.profile"
	// profileLen is how long a profile may be, in characters.
	profileLen = 140
)

type profileDoc struct {
	Text string `json:"text"`
}

// profileWhy says why text can't be a profile, or "" when it can: it is
// what a message may be (cleanText), at most profileLen characters, with
// at most one link, https.
func profileWhy(text string) string {
	if why := cleanText(text); why != "" {
		return why
	}
	if utf8.RuneCountInString(text) > profileLen {
		return "A profile is at most 140 characters"
	}
	links := 0
	for _, w := range strings.Fields(strings.ToLower(text)) {
		if !strings.Contains(w, "://") && !strings.HasPrefix(w, "www.") {
			continue
		}
		if links++; !strings.HasPrefix(w, "https://") {
			return "A profile's link must begin https://"
		}
	}
	if links > 1 {
		return "A profile has at most one link"
	}
	return ""
}

// readProfile reads what account says of itself: "" if nothing.
func (s *server) readProfile(ctx context.Context, tenant, account string) (string, error) {
	raw, found, err := s.kv.Get(ctx, tenant, nsProfile, account)
	if err != nil || !found {
		return "", err
	}
	var d profileDoc
	if err := json.Unmarshal(raw, &d); err != nil {
		return "", errors.New("irc: a profile is unreadable")
	}
	return d.Text, nil
}

// setProfile keeps what account says of itself; "" takes it away.
func (s *server) setProfile(ctx context.Context, tenant, account, text string) error {
	if text == "" {
		return s.kv.Delete(ctx, tenant, nsProfile, account)
	}
	raw, _ := json.Marshal(profileDoc{Text: text})
	return s.kv.Set(ctx, tenant, nsProfile, account, raw, 0)
}

var errTooManyPeople = errors.New("irc: too many people starred and muted")

type peopleDoc struct {
	Star []string `json:"star,omitempty"`
	Mute []string `json:"mute,omitempty"`
}

// state is what the account has made of nick: STAR, MUTE or CLEAR.
func (d *peopleDoc) state(nick string) string {
	switch {
	case slices.Contains(d.Star, nick):
		return personStar
	case slices.Contains(d.Mute, nick):
		return personMute
	}
	return personClear
}

// set makes nick's state, which is one of the three.
func (d *peopleDoc) set(nick, state string) error {
	d.Star = slices.DeleteFunc(d.Star, func(n string) bool { return n == nick })
	d.Mute = slices.DeleteFunc(d.Mute, func(n string) bool { return n == nick })
	if state != personClear && len(d.Star)+len(d.Mute) >= maxPeople {
		return errTooManyPeople
	}
	switch state {
	case personStar:
		d.Star = append(d.Star, nick)
	case personMute:
		d.Mute = append(d.Mute, nick)
	}
	return nil
}

// readPeople reads an account's people: none, if it has made nothing of
// anyone.
func (s *server) readPeople(ctx context.Context, tenant, account string) (peopleDoc, error) {
	var d peopleDoc
	raw, found, err := s.kv.Get(ctx, tenant, nsPeople, account)
	if err != nil || !found {
		return d, err
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return peopleDoc{}, errors.New("irc: an account's people are unreadable")
	}
	return d, nil
}

// setPerson makes nick's state for account, and returns the account's
// people as they now stand, and whether that changed them.
func (s *server) setPerson(ctx context.Context, tenant, account, nick, state string) (peopleDoc, bool, error) {
	for range 5 {
		raw, found, err := s.kv.Get(ctx, tenant, nsPeople, account)
		if err != nil {
			return peopleDoc{}, false, err
		}
		var d peopleDoc
		if found && json.Unmarshal(raw, &d) != nil {
			return peopleDoc{}, false, errors.New("irc: an account's people are unreadable")
		}
		if d.state(nick) == state {
			return d, false, nil
		}
		if err := d.set(nick, state); err != nil {
			return peopleDoc{}, false, err
		}
		next, _ := json.Marshal(d)
		swapped, _, err := s.kv.CAS(ctx, tenant, nsPeople, account, !found, raw, next, 0)
		if err != nil {
			return peopleDoc{}, false, err
		}
		if swapped {
			return d, true, nil
		}
	}
	return peopleDoc{}, false, errors.New("irc: an account's people kept changing")
}

// mutedSet is who a connection's account has muted. It is never changed
// once stored: a change stores another (mutePerson), so mutes, asked as
// every line is sent, takes no lock.
type mutedSet map[string]bool

// mutes reports whether c's account has muted account.
func (c *client) mutes(account string) bool {
	m := c.muted.Load()
	return m != nil && (*m)[account]
}

// setMutes stores who c's account has muted.
func (c *client) setMutes(accounts []string) {
	m := make(mutedSet, len(accounts))
	for _, a := range accounts {
		m[a] = true
	}
	c.muteMu.Lock()
	c.muted.Store(&m)
	c.muteMu.Unlock()
}

// mutePerson changes whether c's account has muted account.
func (c *client) mutePerson(account string, on bool) {
	c.muteMu.Lock()
	defer c.muteMu.Unlock()
	next := mutedSet{}
	if m := c.muted.Load(); m != nil {
		for a := range *m {
			next[a] = true
		}
	}
	if on {
		next[account] = true
	} else {
		delete(next, account)
	}
	c.muted.Store(&next)
}

// loadMutes reads who c's account has muted, as it signs in or is
// carried on, before a line is sent to it. If the read fails, nobody is
// held back until the account's list changes or it connects again: a
// mute is a preference, and the client holds it too.
func (c *client) loadMutes(ctx context.Context) {
	d, err := c.srv.readPeople(ctx, c.rc.Tenant, c.account)
	if err != nil {
		c.log.Warn("irc: reading an account's people", zap.String("err", err.Error()))
	}
	c.setMutes(d.Mute)
}

// peopleCmd is PEOPLE.
func (c *client) peopleCmd(m ircmsg.Message) {
	verb := strings.ToUpper(param(m, 0))
	switch verb {
	case "":
		c.fail("PEOPLE", "NEED_MORE_PARAMS", "Missing parameters")
	case "LIST":
		d, err := c.srv.readPeople(c.ctx, c.rc.Tenant, c.account)
		if err != nil {
			c.log.Warn("irc: reading an account's people", zap.String("err", err.Error()))
			c.fail("PEOPLE", "TEMPORARILY_UNAVAILABLE", "LIST", "The people you starred and muted are unavailable just now")
			return
		}
		c.setMutes(d.Mute)
		c.peopleOn.Store(true)
		for _, n := range d.Star {
			c.send(nil, c.host, "PEOPLE", personStar, n)
		}
		for _, n := range d.Mute {
			c.send(nil, c.host, "PEOPLE", personMute, n)
		}
		c.send(nil, c.host, "PEOPLE", "LISTEND", "End of PEOPLE LIST")
		c.rc.AddFuel(1)
	case personStar, personMute, personClear:
		target := param(m, 1)
		if !validNick(target) {
			c.fail("PEOPLE", "INVALID_PARAMS", "*", "Say who: PEOPLE "+verb+" <nick>")
			return
		}
		peer := fold(target)
		if peer == c.account {
			c.fail("PEOPLE", "INVALID_PARAMS", peer, "That's you")
			return
		}
		d, changed, err := c.srv.setPerson(c.ctx, c.rc.Tenant, c.account, peer, verb)
		switch {
		case errors.Is(err, errTooManyPeople):
			c.fail("PEOPLE", "LIMIT_EXCEEDED", peer, "You can star and mute 1000 people in all")
			return
		case err != nil:
			c.log.Warn("irc: changing an account's people", zap.String("err", err.Error()))
			c.fail("PEOPLE", "TEMPORARILY_UNAVAILABLE", peer, "Nothing changed; try again")
			return
		}
		c.rc.AddFuel(1)
		state := d.state(peer)
		if !changed {
			c.send(nil, c.host, "PEOPLE", state, peer)
			return
		}
		c.net.peopleChanged(c.account, peer, state)
		c.net.publishPeople(c.account, peer, state)
		if !c.peopleOn.Load() {
			c.send(nil, c.host, "PEOPLE", state, peer) // it hears changes only once it has listed
		}
	case "PROFILE":
		target := param(m, 1)
		if !validNick(target) {
			c.fail("PEOPLE", "INVALID_PARAMS", "PROFILE", "Say whose: PEOPLE PROFILE <nick>")
			return
		}
		peer := fold(target)
		text, err := c.srv.readProfile(c.ctx, c.rc.Tenant, peer)
		if err != nil {
			c.log.Warn("irc: reading a profile", zap.String("err", err.Error()))
			c.fail("PEOPLE", "TEMPORARILY_UNAVAILABLE", "PROFILE", "Profiles are unavailable just now")
			return
		}
		c.rc.AddFuel(1)
		c.send(nil, c.host, "PEOPLE", "PROFILE", peer, text)
	case "SETPROFILE":
		text := strings.TrimSpace(param(m, 1))
		if why := profileWhy(text); why != "" {
			c.fail("PEOPLE", "INVALID_PARAMS", "SETPROFILE", why)
			return
		}
		if err := c.srv.setProfile(c.ctx, c.rc.Tenant, c.account, text); err != nil {
			c.log.Warn("irc: keeping a profile", zap.String("err", err.Error()))
			c.fail("PEOPLE", "TEMPORARILY_UNAVAILABLE", "SETPROFILE", "Nothing changed; try again")
			return
		}
		c.rc.AddFuel(1)
		c.send(nil, c.host, "PEOPLE", "PROFILE", c.account, text)
	default:
		if !roomVerb.MatchString(verb) {
			verb = "*"
		}
		c.fail("PEOPLE", "INVALID_PARAMS", verb, "Unknown PEOPLE command")
	}
}

// peopleChanged tells an account's connections here that what it made of
// nick changed: each holds the change to its mutes, and those that
// listed hear of it.
func (n *network) peopleChanged(account, nick, state string) {
	for _, m := range n.clientsOf(account) {
		m.mutePerson(nick, state == personMute)
		if m.peopleOn.Load() {
			m.send(nil, m.host, "PEOPLE", state, nick)
		}
	}
}

// publishPeople tells the other nodes. If the frame is lost, a
// connection there keeps the old list until it connects again.
func (n *network) publishPeople(account, nick, state string) {
	cl := n.srv.cl
	if cl == nil {
		return
	}
	b, _ := json.Marshal(frame{Kind: framePeople, Inst: cl.inst, Acct: account, Target: nick, Type: state})
	cl.relay.Publish(n.tenant, b)
}

// mutedBy reports whether account has muted sender, for a NOTIFY run: as
// a connection of account here holds it, or else as KV has it. If that
// can't be read, the run goes ahead.
func (n *network) mutedBy(ctx context.Context, account, sender string) bool {
	if cs := n.clientsOf(account); len(cs) > 0 {
		return cs[0].mutes(sender)
	}
	d, err := n.srv.readPeople(ctx, n.tenant, account)
	if err != nil {
		n.srv.log.Warn("irc: reading an account's people", zap.String("err", err.Error()))
		return false
	}
	return slices.Contains(d.Mute, sender)
}
