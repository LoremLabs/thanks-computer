package irc

import (
	"github.com/loremlabs/thanks-computer/chassis/notebook"
)

// A shadowed message is one the stack answered with
// @irc.res.action = "shadow": to its sender it was sent, and nobody else
// ever has it. It is echoed to the connection that sent it, as any message
// is to a client that asked for echo-message, and that is all: no log
// entry, so no history, no sequencer and no relay frame, and for a direct
// message no conversation. A flood that is shadowed fills nothing.
//
// It is for a stack's rate limits (pause docs/0009): a refusal tells a
// flooder to slow down just enough, and this doesn't.

// shadow echoes a message said to target (a channel's name, or the other
// account of a direct message) to c alone. base is what the target's
// msgids start with.
func (c *client) shadow(typ, target, base, text string) {
	c.rc.AddFuel(1)
	if !c.has(capEchoMessage) {
		return
	}
	s := said{Nick: c.account, Account: c.account, Text: text, Conn: c.rc.RID}
	c.sendSaid(target, notebook.Entry{At: c.srv.now(), Type: typ}, s, shadowID(base), "")
}

// shadowID is a msgid for a message that was never kept: unlike any real
// one (parseMsgid reads three parts, and this has four), so it names no
// entry of any log, and REDACT and CHATHISTORY say they don't know it.
func shadowID(base string) string {
	return base + "-0-0-" + objectKey()
}
