package irc

import (
	"regexp"
	"strings"

	"github.com/ergochat/irc-go/ircmsg"
)

// ROOM is the command for the rooms people will make: private rooms first,
// then public ones. Only INTEREST exists yet.
//
// ROOM INTEREST <kind> says the person would want that kind of room
// ("private"), before there are any: a fake door. It is a run of the
// stack with @irc.cmd = "ROOM", @irc.verb = "INTEREST" and @irc.kind, so
// the stack can keep who said so. Like a sign-in it needs the stack's
// allow, which is answered NOTE ROOM INTEREST <kind> :<the reason, or
// "Noted">. Without it, nothing was kept, and the answer says so: a
// network whose stack says nothing about rooms isn't counting.

var (
	roomKind = regexp.MustCompile(`^[a-z]{1,16}$`)
	roomVerb = regexp.MustCompile(`^[A-Z]{1,16}$`) // one echoed back
)

func (c *client) roomCmd(m ircmsg.Message) error {
	verb := strings.ToUpper(param(m, 0))
	switch verb {
	case "":
		c.fail("ROOM", "NEED_MORE_PARAMS", "Missing parameters")
		return nil
	case "INTEREST":
	default:
		if !roomVerb.MatchString(verb) {
			verb = "*"
		}
		c.fail("ROOM", "INVALID_PARAMS", verb, "There are no rooms to make here yet")
		return nil
	}
	kind := strings.ToLower(param(m, 1))
	if !roomKind.MatchString(kind) {
		c.fail("ROOM", "INVALID_PARAMS", "INTEREST", "Say which kind of room: ROOM INTEREST private")
		return nil
	}
	v, err := c.ask(map[string]any{
		"cmd": "ROOM", "verb": verb, "kind": kind, "account": c.account, "nick": c.account,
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
