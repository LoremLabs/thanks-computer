package irc

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/notebook"
	"github.com/loremlabs/thanks-computer/chassis/oidc"
	"github.com/loremlabs/thanks-computer/chassis/server/personality/tcp"
)

// Handing a connection on to another node.
//
// A node that stops ends its connections, and each client signs in again
// through another node: a few seconds, and for the node a sign-in, a JOIN
// run per channel and a read of what was missed, for every client at
// once. Where something in front of the node holds the client's socket
// (tcp.RoutedConn's Park and Release), the node hands the session on
// instead, and the client never learns of it:
//
//   - Drain parks the connection: the client's input stops, and the
//     reader, having answered every whole line, is told so (ErrParked).
//     A reader that finds the node stopping first, because the stack
//     can no longer be asked about a line, parks its own (handOnWith).
//   - release takes the connection out of its channels and conversations,
//     noting for each log the first seq it was not sent, writes that as a
//     ticket in KV, flushes what is queued for the client, and gives the
//     ticket's token back with whatever part of a line was read.
//   - The node the connection lands on next is handed the token
//     (Resumed). resume spends the ticket and puts the session back as it
//     was: the same account, capabilities and connection id, each channel
//     and conversation from the seq it had reached.
//
// A seq is noted, and a connection put back, under its log's own lock,
// where delivery runs: so each entry is sent before the move or after it,
// never both and never neither.
//
// Nothing is run. Signing in and joining were allowed once, for this
// session, and the session goes on: the stack hears no QUIT, LOGIN or
// JOIN. What is checked again is what delivery itself depends on: a
// room's record must still name the account a member, as for a JOIN.
//
// Whatever can't be done exactly isn't done. A connection that can't be
// released is ended as Drain always ended one (`ERROR :Server
// restarting`), and one that can't be resumed likewise: the client signs
// in again, and is told then whatever it is that changed.
//
// The ticket is like a surface ticket (surface.go): kept under its
// token's hash, good once and briefly. The token is all that leaves the
// node, so whoever carries it holds nothing to read or to forge.

const (
	resumeV   = 1
	resumeTTL = time.Minute
	// resumeReread bounds what a resumed connection is read back from one
	// log: a move takes seconds, and one that would need more than this
	// is better served by the client's own CHATHISTORY after it signs in.
	resumeReread = 2000
	// resumeWait bounds a release's or a resume's own reads and writes.
	resumeWait = 5 * time.Second
	// resumeUnread bounds what a release hands on unanswered: a line, and
	// whatever the client sent behind it.
	resumeUnread = 64 << 10
)

// resumeTicket is a session as it was released. Spent replaces it once it
// has been used, until it would have expired.
type resumeTicket struct {
	V       int    `json:"v,omitempty"`
	ID      string `json:"id,omitempty"` // the connection's id
	Account string `json:"a,omitempty"`
	Caps    uint32 `json:"caps,omitempty"`
	Exp     int64  `json:"exp,omitempty"` // Unix seconds
	People  bool   `json:"pp,omitempty"`  // it had listed its account's people (people.go)
	// Device is the account's device it is, and Devices that it hears of
	// them (device.go). The next node reads again whether the device was
	// removed.
	Device  string `json:"dv,omitempty"`
	Devices bool   `json:"dvs,omitempty"`

	Chans []resumeLog `json:"ch,omitempty"`
	// DMs are the account's conversations as the node held them. DMsAll
	// says that was all of them, as its index listed them: then one the
	// next node finds that is not here began since.
	DMs    []resumeLog `json:"dm,omitempty"`
	DMsAll bool        `json:"dmall,omitempty"`

	Spent bool `json:"spent,omitempty"`
}

// resumeLog is where a connection stood in one log: a channel's (Name is
// the channel's) or a conversation's (its id).
type resumeLog struct {
	Name string `json:"n"`
	Room bool   `json:"room,omitempty"`
	Gen  int64  `json:"g,omitempty"`
	// Next is the first seq the connection was not sent. 0: delivery had
	// not started there, so there is nowhere to read back from.
	Next int64 `json:"s,omitempty"`
	// A channel's nicks and topic as the connection knew them, hashed:
	// neither is in the log, so they are compared, and said again only if
	// they changed.
	Names string `json:"names,omitempty"`
	Topic string `json:"topic,omitempty"`
}

var errResume = errors.New("irc: that session can't be carried on")

func resumeKey(hash string) string { return "resume." + hash }

func hashNames(nicks []string) string {
	sum := sha256.Sum256([]byte(strings.Join(nicks, "\n")))
	return hex.EncodeToString(sum[:8])
}

func hashTopic(t topicDoc) string {
	sum := sha256.Sum256([]byte(t.Setter + "\n" + t.At.UTC().Format(time.RFC3339Nano) + "\n" + t.Text))
	return hex.EncodeToString(sum[:8])
}

// hears reports whether the connection is sent a message: its own only
// with echo-message.
func (c *client) hears(s said) bool {
	return s.Conn != c.id || c.has(capEchoMessage)
}

// hearsDM reports whether a conversation delivers to the connection just
// now: all do, but for one being released or resumed (dms). It is asked
// under the conversation's lock.
func (c *client) hearsDM(id string) bool {
	c.dmMu.Lock()
	defer c.dmMu.Unlock()
	if !c.dmsOn {
		return true
	}
	_, ok := c.dms[id]
	return ok
}

// park asks for the connection to be handed on, from another goroutine:
// its input stops, and its reader releases it (serve). false: nobody
// holds this connection's socket, so it can only be ended.
func (c *client) park(ctx context.Context) bool {
	if c.rc.Park == nil || c.rc.Release == nil {
		return false
	}
	if err := c.rc.Park(ctx); err != nil {
		c.log.Info("irc: couldn't park a connection; ending it", zap.String("err", err.Error()))
		return false
	}
	return true
}

// ---- releasing

// handOnWith hands the session on from a reader that was answering line
// when the node began to stop, so the stack was never asked about it
// (tcp.ErrStopping; every command asks before it does anything). The
// line is not lost with the node: it is handed on unanswered, with
// whatever the client sent behind it, and the next node answers it. r is
// the reader's. false: the connection can't be handed on, and ends as it
// would have.
func (c *client) handOnWith(r *bufio.Reader, line string) bool {
	if !c.registered || c.rc.Park == nil || c.rc.Release == nil {
		return false
	}
	// The head's context ending is what says so to the server
	// (ServeConn), on a goroutine of its own: this reader may be ahead of
	// it.
	c.srv.shuttingDown()
	ctx, cancel := context.WithTimeout(context.Background(), resumeWait)
	defer cancel()
	if err := c.rc.Park(ctx); err != nil {
		return false
	}
	unread := append([]byte(line), '\r', '\n')
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		unread = append(unread, buf[:n]...)
		if len(unread) > resumeUnread {
			return false
		}
		if errors.Is(err, tcp.ErrParked) {
			break
		}
		if err != nil {
			return false
		}
	}
	c.release(unread, false)
	return true
}

// release hands the session on, once the reader has been told the
// client's input stopped. unread is the part of a line read before that;
// tooLong, that it was already too long to keep. A session that can't be
// handed on exactly is ended instead, as a node stopping always ended
// one.
func (c *client) release(unread []byte, tooLong bool) {
	end := func(why string) {
		c.log.Info("irc: ending a connection that couldn't be handed on", zap.String("why", why))
		c.bye("Server restarting")
		c.how = endRestart
	}
	switch {
	case c.rc.Release == nil:
		end("nobody holds its socket")
		return
	case !c.registered:
		end("not signed in yet")
		return
	case tooLong:
		end("part of an overlong line was read")
		return
	case !c.srv.draining.Load() && !c.evening.Load():
		// A node that is stopping says nothing of who leaves it
		// (cluster.draining), and one that goes on serving must have
		// chosen this connection to hand on (rebalance.go), and go on
		// listing it: otherwise the others would see a QUIT.
		end("the node isn't stopping, and didn't choose this connection")
		return
	}
	// The node's own context has ended by now (ServeConn).
	ctx, cancel := context.WithTimeout(context.Background(), resumeWait)
	defer cancel()

	t := c.detach()
	c.detached = true
	token, hash, err := newLinkToken()
	var raw []byte
	if err == nil {
		t.Exp = c.srv.now().Add(resumeTTL).Unix()
		raw, err = json.Marshal(t)
	}
	if err == nil {
		err = c.srv.kv.Set(ctx, c.rc.Tenant, clusterNS, resumeKey(hash), raw, resumeTTL)
	}
	if err != nil {
		end("keeping the session: " + err.Error())
		return
	}
	// Everything queued must reach the client first: what comes after is
	// read back from each log's noted seq, and nothing before it is.
	c.doneOnce.Do(func() { close(c.done) })
	c.wrote.Wait()
	if !c.flushed {
		c.log.Info("irc: ending a connection that couldn't be handed on", zap.String("why", "its queue didn't empty"))
		_ = c.srv.kv.Delete(ctx, c.rc.Tenant, clusterNS, resumeKey(hash))
		return
	}
	if c.evening.Load() && !c.srv.draining.Load() {
		// Handed on so that another node has it: this one turns it away
		// if it comes straight back (rebalance.go).
		c.srv.sentOn(hash)
	}
	if err := c.rc.Release([]byte(token), unread); err != nil {
		c.log.Info("irc: ending a connection that couldn't be handed on", zap.String("why", "release: "+err.Error()))
		_ = c.srv.kv.Delete(ctx, c.rc.Tenant, clusterNS, resumeKey(hash))
		return
	}
	c.handed = true
	c.log.Info("irc: handed a connection on", zap.String("account", c.account),
		zap.String("conn", c.id), zap.Int("channels", len(t.Chans)), zap.Int("conversations", len(t.DMs)))
}

// detach takes the connection out of its conversations and channels
// without a word to anyone, and returns where it stood in each. For each
// log, the seq noted and the connection's going are one step under that
// log's lock.
func (c *client) detach() resumeTicket {
	t := resumeTicket{V: resumeV, ID: c.id, Account: c.account, Caps: c.caps.Load(), People: c.peopleOn.Load(),
		Device: c.device, Devices: c.devicesOn.Load()}
	if !c.srv.draining.Load() {
		// This node goes on serving: it goes on listing the connection
		// too, and counts it present elsewhere from before it leaves the
		// first channel, so nobody here is told it left one.
		c.net.hold(c)
	}
	c.detachDMs(&t)
	c.detachChannels(&t)
	c.net.disconnect(c, "")
	return t
}

// detachDMs stops the account's conversations delivering to c, noting
// where each stood. From its first step only those it lists deliver to c,
// so one that begins after that is not in the ticket and was not heard
// here: the next node reads it from its start.
func (c *client) detachDMs(t *resumeTicket) {
	n := c.net
	n.mu.Lock()
	var cvs []*convo
	for _, cv := range n.convos {
		if cv.a == c.account || cv.b == c.account {
			cvs = append(cvs, cv)
		}
	}
	if p := n.people[c.account]; p != nil {
		t.DMsAll = p.loaded
	}
	c.dmMu.Lock()
	c.dmsOn, c.dms = true, make(map[string]struct{}, len(cvs))
	for _, cv := range cvs {
		c.dms[cv.id] = struct{}{}
	}
	c.dmMu.Unlock()
	n.mu.Unlock()
	for _, cv := range cvs {
		cv.mu.Lock()
		c.dmMu.Lock()
		delete(c.dms, cv.id)
		c.dmMu.Unlock()
		t.DMs = append(t.DMs, resumeLog{Name: cv.id, Gen: cv.gen, Next: cv.next})
		cv.mu.Unlock()
	}
}

// detachChannels takes c out of its channels, noting where each stood.
// The members left here are not told: they go the same way (leaveAll, for
// a node that is stopping), and what they were shown of who is present
// stays as it was, for their own tickets.
func (c *client) detachChannels(t *resumeTicket) {
	n := c.net
	for _, ch := range c.liveChannels() {
		ch.mu.Lock()
		if _, ok := ch.members[c]; !ok {
			ch.mu.Unlock()
			continue
		}
		t.Chans = append(t.Chans, resumeLog{
			Name: ch.name, Room: ch.room, Gen: ch.gen, Next: ch.next,
			Names: hashNames(ch.nicksLocked()), Topic: hashTopic(ch.topic),
		})
		ch.removeLocked(c)
		ch.mu.Unlock()
		n.release(ch)
	}
	c.channels = map[string]*channel{}
}

// ---- resuming

// spendResume reads the ticket a token names, and spends it: of two nodes
// handed the same token, one carries the session on.
func (s *server) spendResume(ctx context.Context, tenant, token string) (resumeTicket, error) {
	if !linkToken.MatchString(token) {
		return resumeTicket{}, errResume
	}
	key := resumeKey(linkHash(token))
	raw, found, err := s.kv.Get(ctx, tenant, clusterNS, key)
	if err != nil {
		return resumeTicket{}, err
	}
	var t resumeTicket
	if !found || json.Unmarshal(raw, &t) != nil || t.Spent {
		return resumeTicket{}, errResume
	}
	left := time.Unix(t.Exp, 0).Sub(s.now())
	if left <= 0 {
		return resumeTicket{}, errResume
	}
	spent, _ := json.Marshal(resumeTicket{Spent: true})
	swapped, _, err := s.kv.CAS(ctx, tenant, clusterNS, key, false, raw, spent, left)
	if err != nil {
		return resumeTicket{}, err
	}
	// A ticket this node can't read whole is spent all the same: no node
	// that could read it should carry on what this one was handed.
	if !swapped || t.V != resumeV || t.ID == "" || !validNick(t.Account) {
		return resumeTicket{}, errResume
	}
	return t, nil
}

// resume puts back the session another node released, before the first
// line is read: the reader's goroutine, as registration is. false: it
// can't be, and the connection has been told it is ending.
func (c *client) resume(token []byte) bool {
	ctx, cancel := context.WithTimeout(c.ctx, resumeWait)
	defer cancel()
	refuse := func(why string) bool {
		c.log.Info("irc: a session couldn't be carried on; ending the connection", zap.String("why", why))
		c.bye("Server restarting")
		c.how = endRestart
		return false
	}
	t, err := c.srv.spendResume(ctx, c.rc.Tenant, string(token))
	if err != nil {
		return refuse("its ticket: " + err.Error())
	}
	n := c.srv.network(c.rc.Tenant)
	n.mu.Lock()
	_, here := n.local[t.ID]
	n.mu.Unlock()
	if here {
		return refuse("its connection is on this node already")
	}

	c.id, c.account, c.nick = t.ID, t.Account, t.Account
	c.caps.Store(t.Caps)
	c.peopleOn.Store(t.People)
	if oidc.ValidDevice(t.Device) {
		c.device = t.Device
		c.devicesOn.Store(t.Devices)
	}
	c.loadMutes(ctx) // before its channels and conversations catch it up
	c.gotUser, c.registered, c.net = true, true, n
	// No conversation delivers to it until that conversation has been
	// read back (resumeDMs).
	c.dmMu.Lock()
	c.dmsOn, c.dms = true, map[string]struct{}{}
	c.dmMu.Unlock()
	// A connection this node handed on itself, come back to it: its entry
	// is taken up again as it was, so the other nodes see nothing change.
	back := n.takeBack(ctx, c)
	if !back {
		n.connect(ctx, c)
	}
	if c.device != "" {
		// Removed while it was between nodes: read now it can be told.
		go c.deviceArrived()
	}

	// Put back or not, it is no longer counted as present elsewhere.
	defer n.settled(c.id)

	for i := range t.Chans {
		if err := c.resumeChannel(ctx, &t.Chans[i]); err != nil {
			return refuse("the channel " + t.Chans[i].Name + ": " + err.Error())
		}
	}
	if err := c.resumeDMs(ctx, t); err != nil {
		return refuse("a conversation: " + err.Error())
	}
	c.log.Info("irc: carrying on a connection another node handed on", zap.String("account", c.account),
		zap.String("conn", c.id), zap.Int("channels", len(t.Chans)), zap.Int("conversations", len(t.DMs)))
	c.srv.met.arrived(arriveCarriedOn)
	return true
}

// resumeChannel puts the connection back in one channel. A room's record
// is read as a JOIN reads it, and must still say what the ticket does.
func (c *client) resumeChannel(ctx context.Context, at *resumeLog) error {
	if !validChannel(at.Name) || at.Next <= 0 {
		return fmt.Errorf("%w: no place in it to carry on from", errResume)
	}
	f := fold(at.Name)
	doc, found, err := c.net.room(ctx, f, c.account)
	if err != nil {
		return err
	}
	var rj *roomJoin
	switch {
	case found != at.Room:
		return fmt.Errorf("%w: a room was made, or deleted, under its name", errResume)
	case found:
		if !doc.live() || !doc.member(c.account) {
			return errRoomGone
		}
		rj = &roomJoin{gen: doc.Gen}
	}
	ch, err := c.net.joinAt(ctx, c, at.Name, "", rj, at)
	if err != nil {
		return err
	}
	c.channels[ch.folded] = ch
	return nil
}

// catchUpLocked sends c what the channel's log gained from at on, up to
// where delivery here stands: after it, c is where every member here is,
// and can be made one. An entry that takes c itself out (its kick, the
// room's end) means the session can't go on as it was.
func (ch *channel) catchUpLocked(ctx context.Context, c *client, since int64, at *resumeLog) error {
	if !ch.sameLogLocked(at) {
		return fmt.Errorf("%w: its log is at generation %d, seq %d here, and the session knew generation %d, seq %d", errResume, ch.gen, ch.next, at.Gen, at.Next)
	}
	if ch.next < at.Next {
		// This node is behind the one c came from: it reads up to there
		// first, for the members it has.
		if err := ch.advanceLocked(ctx, at.Next-1); err != nil {
			return err
		}
		if !ch.sameLogLocked(at) {
			return errResume
		}
	}
	gone := false
	err := ch.rereadLocked(ctx, at.Next, resumeReread, func(e notebook.Entry) {
		gone = ch.sayToLocked(c, since, e) || gone
	})
	if err != nil {
		return err
	}
	if gone {
		return errRoomGone
	}
	return nil
}

// sameLogLocked reports whether delivery here is of the log a session
// stood in at at: running, and of that generation. A session that knew no
// log (generation 0: nothing had been said yet) stands at the start of
// whichever there is now.
func (s *seqr) sameLogLocked(at *resumeLog) bool {
	return s.next != 0 && (at.Gen == 0 || s.gen == at.Gen)
}

// sayToLocked says one of the log's entries to c alone, as deliverLocked
// said it to the members here when it came, and reports whether it takes
// c out of the channel. A topic is not said: it is compared afterwards
// (sayChangedLocked).
func (ch *channel) sayToLocked(c *client, since int64, e notebook.Entry) (gone bool) {
	switch e.Type {
	case typePrivmsg, typeNotice:
		var s said
		if json.Unmarshal(e.Data, &s) == nil && e.Seq >= since && c.hears(s) {
			c.sendSaid(ch.name, e, s, msgid(ch.chanID, ch.gen, e.Seq), "")
		}
	case typeRedact:
		var d redactDoc
		if json.Unmarshal(e.Data, &d) == nil && d.Seq > 0 && d.By != "" && d.Seq >= since {
			c.sendRedact(d.By, ch.name, msgid(ch.chanID, ch.gen, d.Seq), e.At, "")
		}
	case typeUnfurl:
		var d unfurlDoc
		if json.Unmarshal(e.Data, &d) == nil && d.Seq > 0 && d.Seq >= since {
			c.sendCard(ch.name, msgid(ch.chanID, ch.gen, d.Seq), d.Account, e.At, d.Card, "")
		}
	case typeReact:
		if d, ok := reactOf(e); ok && d.Seq >= since {
			c.sendReact(ch.name, msgid(ch.chanID, ch.gen, d.Seq), msgid(ch.chanID, ch.gen, e.Seq), d, e.At, "")
		}
	case typeKick:
		var k kickDoc
		if !ch.room || json.Unmarshal(e.Data, &k) != nil || k.Account == "" {
			return false
		}
		switch {
		case k.Account == c.account:
			return true
		case k.By == k.Account:
			c.sendFrom(k.Account, "PART", ch.name, k.Reason)
		default:
			c.sendFrom(k.By, "KICK", ch.name, k.Account, k.Reason)
		}
	case typeAdd:
		var a addDoc
		if ch.room && json.Unmarshal(e.Data, &a) == nil && a.Account != "" && !c.mutes(a.By) {
			c.sendFrom(a.By, "INVITE", a.Account, ch.name)
		}
	case typeMode:
		var md modeDoc
		if !ch.room || json.Unmarshal(e.Data, &md) != nil {
			return false
		}
		if params, ok := ch.modeParams(md); ok {
			c.sendFrom(md.By, "MODE", params...)
		}
	case typeEnd:
		return ch.room
	}
	return false
}

// sayChangedLocked tells a connection just put back what changed in the
// channel that its log doesn't hold: the topic as it is now, and who is
// here.
func (ch *channel) sayChangedLocked(c *client, at *resumeLog) {
	if hashTopic(ch.topic) != at.Topic && ch.topic.Setter != "" {
		c.sendFrom(ch.topic.Setter, "TOPIC", ch.name, ch.topic.Text)
	}
	if nicks := ch.nicksLocked(); hashNames(nicks) != at.Names {
		c.names(ch.name, nicks, "")
	}
}

// resumeDMs lets the account's conversations deliver to c again, each
// once c has been sent what it gained from where the ticket left it. It
// goes round until none is left that hasn't been: one may begin as it
// works, and the last look and the lifting of the limit are one step
// under the network's lock, where a conversation is made.
func (c *client) resumeDMs(ctx context.Context, t resumeTicket) error {
	at := make(map[string]resumeLog, len(t.DMs))
	for _, lg := range t.DMs {
		at[lg.Name] = lg
	}
	n := c.net
	for {
		n.mu.Lock()
		var todo []*convo
		c.dmMu.Lock()
		for _, cv := range n.convos {
			if cv.a != c.account && cv.b != c.account {
				continue
			}
			if _, ok := c.dms[cv.id]; !ok {
				todo = append(todo, cv)
			}
		}
		if len(todo) == 0 {
			c.dmsOn, c.dms = false, nil
		}
		c.dmMu.Unlock()
		n.mu.Unlock()
		if len(todo) == 0 {
			return nil
		}
		for _, cv := range todo {
			lg, known := at[cv.id]
			cv.mu.Lock()
			err := cv.catchUpLocked(ctx, c, lg, known, t.DMsAll)
			if err == nil {
				c.dmMu.Lock()
				c.dms[cv.id] = struct{}{}
				c.dmMu.Unlock()
			}
			cv.mu.Unlock()
			if err != nil {
				return err
			}
		}
	}
}

// catchUpLocked sends c what the conversation's log gained from at on.
// One the ticket doesn't know (known false) began after the session was
// released, if the ticket listed them all, and is read from its start.
func (cv *convo) catchUpLocked(ctx context.Context, c *client, at resumeLog, known, all bool) error {
	if cv.next == 0 {
		if err := cv.startLocked(ctx); err != nil {
			return err
		}
	}
	from := int64(1)
	switch {
	case known && at.Next <= 0, !known && !all:
		return nil // nowhere to read from: it carries on from here
	case known:
		if !cv.sameLogLocked(&at) {
			return errResume
		}
		if cv.next < at.Next {
			if err := cv.advanceLocked(ctx, at.Next-1); err != nil {
				return err
			}
			if !cv.sameLogLocked(&at) {
				return errResume
			}
		}
		from = at.Next
	}
	return cv.rereadLocked(ctx, from, resumeReread, func(e notebook.Entry) {
		switch e.Type {
		case typePrivmsg, typeNotice:
			var s said
			if json.Unmarshal(e.Data, &s) == nil && s.To != "" && c.hears(s) {
				c.sendSaid(s.To, e, s, msgid(cv.id, cv.gen, e.Seq), "")
			}
		case typeRedact:
			var d redactDoc
			if json.Unmarshal(e.Data, &d) == nil && d.Seq > 0 && d.By != "" {
				c.sendRedact(d.By, d.sentTo(cv.a, cv.b), msgid(cv.id, cv.gen, d.Seq), e.At, "")
			}
		case typeUnfurl:
			var d unfurlDoc
			if json.Unmarshal(e.Data, &d) == nil && d.Seq > 0 {
				c.sendCard(sentTo(d.Account, cv.a, cv.b), msgid(cv.id, cv.gen, d.Seq), d.Account, e.At, d.Card, "")
			}
		case typeReact:
			if d, ok := reactOf(e); ok {
				c.sendReact(sentTo(d.Account, cv.a, cv.b), msgid(cv.id, cv.gen, d.Seq), msgid(cv.id, cv.gen, e.Seq), d, e.At, "")
			}
		}
	})
}
