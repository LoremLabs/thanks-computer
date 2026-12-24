package irc

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ergochat/irc-go/ircmsg"
	"github.com/ergochat/irc-go/ircutils"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/notebook"
	"github.com/loremlabs/thanks-computer/chassis/oidc"
	"github.com/loremlabs/thanks-computer/chassis/server/personality/tcp"
)

const (
	// maxLine bounds a client's line, tags included (IRCv3: 4096 bytes of
	// client tags plus the 512-byte message).
	maxLine = 8704
	// maxBody is the classic line limit, which applies to everything but
	// tags, in both directions.
	maxBody = 512
	// maxSASL bounds a decoded SASL response: an id_token and two nicks.
	maxSASL = oidc.MaxTokenBytes + 64
	// maxJoinTargets per JOIN (TARGMAX).
	maxJoinTargets = 10
	// historyMax is the most lines one CHATHISTORY returns (CHATHISTORY=).
	historyMax = 100
)

// The capabilities offered. sasl is a prerequisite for signing in at all.
type capBit uint32

const (
	capSASL capBit = 1 << iota
	capServerTime
	capMessageTags
	capEchoMessage
	capBatch
	capChathistory
	capAccountTag
	capMultiPrefix
	capReadMarker
	capRedact
	capUnfurl
	capUpload
)

var capNames = map[string]capBit{
	"sasl": capSASL, "server-time": capServerTime, "message-tags": capMessageTags,
	"echo-message": capEchoMessage, "batch": capBatch, "draft/chathistory": capChathistory,
	"account-tag": capAccountTag, "multi-prefix": capMultiPrefix, "draft/read-marker": capReadMarker,
	"draft/message-redaction": capRedact, unfurlTag: capUnfurl, uploadTag: capUpload,
}

const capList = "account-tag batch draft/chathistory draft/message-redaction draft/read-marker echo-message message-tags multi-prefix sasl server-time " + unfurlTag + " " + uploadTag

// errQuit ends the connection in good order.
var errQuit = errors.New("quit")

// client is one connection. Its fields are its reader goroutine's, except
// those marked: other connections' goroutines deliver to it through
// enqueue, and read rc, account and caps.
type client struct {
	srv  *server
	ctx  context.Context
	rc   tcp.RoutedConn // read by others
	log  *zap.Logger
	host string // the server's name, as this connection reaches it

	// id names the connection to the network: in what the other nodes are
	// told of it, and on what it says. It is its connect run's rid, or,
	// for a connection another node handed on, the one it had there
	// (resume.go). Set before anyone else can see the connection.
	id string

	out      *sendq        // the send queue
	done     chan struct{} // closed when the connection is ending
	doneOnce sync.Once
	wrote    sync.WaitGroup
	ended    chan struct{}          // closed when ServeConn returns
	kicked   atomic.Pointer[string] // why the node is ending the connection (Drain)

	// Handing the connection on to another node (resume.go). detached and
	// handed are the reader's; flushed is the writer's, read once it has
	// ended.
	detached bool // out of its channels and conversations already
	handed   bool // released: another node carries the session on
	flushed  bool // the writer ended with nothing left to send
	// evening: this node chose the connection to hand on while it goes on
	// serving (rebalance.go), so its release needn't wait for the node to
	// stop. Set from the node's own goroutine before the park.
	evening atomic.Bool

	// dms, while dmsOn, are the only conversations that deliver to this
	// connection: one being released or resumed hears each conversation up
	// to an exact seq, or from one (resume.go).
	dmMu  sync.Mutex
	dmsOn bool
	dms   map[string]struct{}

	caps atomic.Uint32 // read by others

	// Who the account has muted, and whether the connection has asked to
	// hear what the account makes of people (people.go).
	muted    atomic.Pointer[mutedSet]
	muteMu   sync.Mutex // for changing muted
	peopleOn atomic.Bool

	// Registration.
	negotiating bool   // CAP LS seen, CAP END not yet
	nick        string // the nick asked for, folded
	gotUser     bool
	sasl        ircutils.SASLBuffer
	saslOn      bool
	failures    int
	account     string // set on sign-in, then fixed; read by others
	registered  bool
	// The account's device this connection is (device.go), from its
	// token: set on sign-in, then fixed; read by others. "" for a token
	// that names none. signin is the rest of what the token said, for
	// keeping the device.
	device     string
	signin     oidc.Claims
	helloed    bool        // it has said DEVICE HELLO
	devicesOn  atomic.Bool // it has said DEVICE HELLO or LIST, so hears DEVICE REMOVED
	devRemoved atomic.Bool // its device was removed: why it was kicked
	// invitation is an invitation's code (or a link's token from before
	// codes, validInvitation), given as PASS by someone
	// without an account yet (pause docs/0026), until they are signed in.
	// A bearer secret: never logged, never in a fact, never in a reply.
	invitation string

	net      *network
	channels map[string]*channel // by folded name
	why      string              // why the connection ended, for QUIT
	how      string              // how it ended, as the metrics count it (metrics.go)
	pingSent bool

	// The allowance of cards (surface_self.go): how many may be sent now,
	// as of cardAt, when one last was.
	cardLeft float64
	cardAt   time.Time

	// slow: the send queue filled, and the connection was dropped for it.
	slow atomic.Bool
}

func newClient(s *server, ctx context.Context, rc tcp.RoutedConn) *client {
	host := rc.Host
	if !strings.Contains(host, ".") {
		host = "irc.thanks.computer"
	}
	return &client{
		srv: s, ctx: ctx, rc: rc, host: host, id: rc.RID,
		log:      s.log.With(zap.String("rid", rc.RID)),
		out:      newSendq(s.cfg.sendQ),
		done:     make(chan struct{}),
		ended:    make(chan struct{}),
		channels: map[string]*channel{},
	}
}

func (c *client) has(b capBit) bool { return capBit(c.caps.Load())&b != 0 }

func (c *client) serve() error {
	c.wrote.Add(1)
	go c.writer()
	defer c.finish()

	// A connection another node handed on carries its session on from
	// where that node left it, or is ended (resume.go).
	if c.rc.Resumed != nil && !c.resume(c.rc.Resumed) {
		return nil
	}

	r := bufio.NewReaderSize(c.rc.Conn, 4096)
	registerBy := c.srv.now().Add(c.srv.cfg.registerTimeout)
	var pingBy time.Time
	for {
		deadline := c.srv.now().Add(c.srv.cfg.pingInterval)
		if c.pingSent {
			deadline = pingBy
		}
		if !c.registered && registerBy.Before(deadline) {
			deadline = registerBy
		}
		if err := c.rc.Conn.SetReadDeadline(deadline); err != nil {
			return err
		}
		if why := c.kicked.Load(); why != nil {
			c.bye(*why)
			c.how = c.kickedHow()
			return nil
		}
		line, tooLong, rest, err := readLine(r)
		if err != nil {
			var ne net.Error
			switch {
			case errors.Is(err, tcp.ErrParked):
				// Every whole line the client sent has been answered:
				// the session can be handed on (resume.go).
				c.release(rest, tooLong)
				return nil
			case errors.As(err, &ne) && ne.Timeout():
				switch {
				case c.kicked.Load() != nil:
					c.bye(*c.kicked.Load())
					c.how = c.kickedHow()
					return nil
				case !c.registered && !c.srv.now().Before(registerBy):
					c.bye("Registration timed out")
					c.how = endRegister
					return nil
				case c.pingSent:
					c.bye("Ping timeout: " + c.srv.cfg.pingTimeout.String())
					c.how = endPing
					return nil
				}
				c.pingSent, pingBy = true, c.srv.now().Add(c.srv.cfg.pingTimeout)
				c.send(nil, "", "PING", c.host)
				continue
			case errors.Is(err, io.EOF):
				c.why, c.how = "Connection closed", endClosed
				return nil
			}
			c.why, c.how = "Connection closed", endClosed
			if c.closing() {
				return nil
			}
			return err
		}
		c.pingSent = false
		if tooLong {
			c.numeric("417", "Input line was too long")
			continue
		}
		msg, err := ircmsg.ParseLineStrict(line, true, maxBody)
		if errors.Is(err, ircmsg.ErrorBodyTooLong) {
			c.numeric("417", "Input line was too long")
			continue
		}
		if err != nil {
			continue // an empty or unparseable line: nothing to answer
		}
		if err := c.handle(msg); err != nil {
			if errors.Is(err, errQuit) {
				return nil
			}
			// The node began to stop before the stack could be asked
			// about this line: it goes on with the session, unanswered
			// (resume.go), where the connection can be handed on.
			if errors.Is(err, tcp.ErrStopping) && c.handOnWith(r, line) {
				return nil
			}
			return err
		}
	}
}

// readLine reads one line without its CRLF. A line longer than maxLine is
// read to its end and reported as tooLong. With an error, rest is the
// part of a line read before it, and tooLong says that part was already
// past maxLine, so rest is not all of it.
func readLine(r *bufio.Reader) (line string, tooLong bool, rest []byte, err error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(buf)+len(chunk) <= maxLine {
			buf = append(buf, chunk...)
		} else {
			tooLong = true
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return "", tooLong, buf, err
		}
		break
	}
	if tooLong {
		return "", true, nil, nil
	}
	return string(bytes.TrimRight(buf, "\r\n")), false, nil, nil
}

// handle answers one message. An error ends the connection.
func (c *client) handle(m ircmsg.Message) error {
	cmd := strings.ToUpper(m.Command)
	c.srv.met.received(cmd)
	switch cmd {
	case "CAP":
		return c.capCmd(m)
	case "PING":
		c.send(nil, c.host, "PONG", c.host, param(m, 0))
		return nil
	case "PONG":
		return nil
	case "QUIT":
		reason := "Quit"
		if p := param(m, 0); p != "" && cleanText(p) == "" {
			reason = "Quit: " + p
		}
		c.bye(reason)
		c.how = endQuit
		return errQuit
	case "NICK":
		return c.nickCmd(m)
	case "USER":
		if c.registered {
			c.numeric("462", "You may not reregister")
			return nil
		}
		if len(m.Params) < 4 {
			c.numeric("461", "USER", "Not enough parameters")
			return nil
		}
		c.gotUser = true
		return c.tryRegister()
	case "AUTHENTICATE":
		return c.authenticate(m)
	case "PASS":
		// The password is the SASL one. Before sign-in, a PASS that is an
		// invitation's code, or a link's token from before codes, is kept,
		// for a first sign-in to bring (login); anything else is ignored,
		// as it always was.
		if c.account == "" && len(m.Params) == 1 {
			if t := strings.ToLower(m.Params[0]); validInvitation(t) {
				c.invitation = t
			}
		}
		return nil
	}
	if !c.registered {
		c.numeric("451", "You have not registered")
		return nil
	}
	switch cmd {
	case "JOIN":
		return c.joinCmd(m)
	case "PART":
		c.partCmd(m)
	case "PRIVMSG", "NOTICE":
		return c.sayCmd(cmd, m)
	case "REDACT":
		return c.redactCmd(m)
	case "TAGMSG":
		return c.tagmsgCmd(m)
	case "NAMES":
		c.namesCmd(m)
	case "CHATHISTORY":
		c.historyCmd(m)
	case "MARKREAD":
		c.markreadCmd(m)
	case "PEOPLE":
		c.peopleCmd(m)
	case "ROOM":
		return c.roomCmd(m)
	case "SURFACE":
		return c.surfaceCmd(m)
	case "DEVICE":
		return c.deviceCmd(m)
	case "UPLOAD":
		return c.uploadCmd(m)
	case "INVITE":
		return c.inviteCmd(m)
	case "KICK":
		return c.kickCmd(m)
	case "MODE":
		return c.modeCmd(m)
	case "WHO":
		c.whoCmd(m)
	case "TOPIC":
		return c.topicCmd(m)
	case "AWAY":
		if param(m, 0) == "" {
			c.numeric("305", "You are no longer marked as being away")
		} else {
			c.numeric("306", "You have been marked as being away")
		}
	case "WHOIS":
		c.numeric("318", param(m, len(m.Params)-1), "End of /WHOIS list")
	case "LIST":
		c.listCmd()
	default:
		c.numeric("421", m.Command, "Unknown command")
	}
	return nil
}

func param(m ircmsg.Message, i int) string {
	if i >= 0 && i < len(m.Params) {
		return m.Params[i]
	}
	return ""
}

// ---- registration

func (c *client) capCmd(m ircmsg.Message) error {
	sub := strings.ToUpper(param(m, 0))
	switch sub {
	case "LS":
		if !c.registered {
			c.negotiating = true
		}
		list := capList
		if v, _ := strconv.Atoi(param(m, 1)); v >= 302 {
			list = strings.Replace(list, "sasl", "sasl=PLAIN", 1)
		}
		c.send(nil, c.host, "CAP", c.target(), "LS", list)
	case "LIST":
		var on []string
		for name, b := range capNames {
			if c.has(b) {
				on = append(on, name)
			}
		}
		c.send(nil, c.host, "CAP", c.target(), "LIST", strings.Join(on, " "))
	case "REQ":
		if !c.registered {
			c.negotiating = true
		}
		asked := param(m, 1)
		caps := capBit(c.caps.Load())
		for _, name := range strings.Fields(asked) {
			off := strings.HasPrefix(name, "-")
			b, ok := capNames[strings.TrimPrefix(name, "-")]
			if !ok || (off && b == capSASL) {
				c.send(nil, c.host, "CAP", c.target(), "NAK", asked)
				return nil
			}
			if off {
				caps &^= b
			} else {
				caps |= b
			}
		}
		c.caps.Store(uint32(caps))
		c.send(nil, c.host, "CAP", c.target(), "ACK", asked)
	case "END":
		if c.negotiating {
			c.negotiating = false
			return c.tryRegister()
		}
	default:
		c.numeric("410", sub, "Invalid CAP command")
	}
	return nil
}

func (c *client) nickCmd(m ircmsg.Message) error {
	n := param(m, 0)
	if n == "" {
		c.numeric("431", "No nickname given")
		return nil
	}
	if c.registered {
		if fold(n) != c.account {
			c.numeric("400", "NICK", "Your nick is your account's, "+c.account+"; it can't change")
		}
		return nil
	}
	if !validNick(n) {
		c.numeric("432", n, "Erroneous nickname: 2 to 16 of a-z, 0-9, _ and -, starting with a letter")
		return nil
	}
	c.nick = fold(n)
	return c.tryRegister()
}

// authenticate is SASL PLAIN (IRCv3 sasl-3.1): AUTHENTICATE PLAIN, then
// the response in 400-byte base64 chunks.
func (c *client) authenticate(m ircmsg.Message) error {
	if c.registered || c.account != "" {
		c.numeric("907", "You have already authenticated")
		return nil
	}
	if !c.has(capSASL) {
		c.numeric("904", "SASL authentication failed: request the sasl capability first")
		return nil
	}
	p := param(m, 0)
	if p == "*" {
		c.saslOn = false
		c.sasl.Clear()
		c.numeric("906", "SASL authentication aborted")
		return nil
	}
	if !c.saslOn {
		if !strings.EqualFold(p, "PLAIN") {
			c.numeric("908", "PLAIN", "are available SASL mechanisms")
			c.numeric("904", "SASL authentication failed")
			return nil
		}
		c.saslOn = true
		c.sasl.Initialize(maxSASL)
		c.send(nil, "", "AUTHENTICATE", "+")
		return nil
	}
	done, data, err := c.sasl.Add(p)
	if !done {
		return nil
	}
	c.saslOn = false
	if err != nil {
		if errors.Is(err, ircutils.ErrSASLLimitExceeded) || errors.Is(err, ircutils.ErrSASLTooLong) {
			c.numeric("905", "SASL message too long")
		} else {
			c.numeric("904", "SASL authentication failed")
		}
		return nil
	}
	return c.login(data)
}

// asAccount is the authcid of a sign-in that asks for no nick: as the
// account the identity has. With none, it is refused (FAIL AUTHENTICATE
// NICK_NEEDED) before any run, and nothing is bound: so a client can
// learn whether to ask someone for a nick before it has them choose one.
const asAccount = "*"

// login checks a PLAIN response: authzid NUL authcid NUL passwd, where the
// authcid is the nick asked for (or asAccount) and passwd an id_token.
// passwd is a bearer secret: it is never logged, never in a fact, never in
// a reply.
func (c *client) login(data []byte) error {
	parts := bytes.SplitN(data, []byte{0}, 3)
	if len(parts) != 3 {
		return c.loginFailed("SASL authentication failed", "malformed PLAIN response")
	}
	authzid, authcid, passwd := string(parts[0]), string(parts[1]), string(parts[2])
	if authzid != "" && authzid != authcid {
		return c.loginFailed("SASL authentication failed", "authzid differs from authcid")
	}
	if authcid != asAccount && !validNick(authcid) {
		return c.loginFailed("SASL authentication failed: a nick is 2 to 16 of a-z, 0-9, _ and -, starting with a letter", "invalid nick")
	}
	asked := fold(authcid)

	claims, err := c.srv.verify.Verify(c.ctx, passwd)
	if err != nil {
		return c.loginFailed("SASL authentication failed", err.Error())
	}
	tenant := c.rc.Tenant
	bound, err := c.srv.accts.lookup(c.ctx, tenant, claims.Issuer, claims.Subject)
	if err != nil {
		c.log.Warn("irc: reading an account binding", zap.String("err", err.Error()))
		return c.loginFailed("SASL authentication failed: try again", "account lookup failed")
	}
	if authcid == asAccount && bound == "" {
		// Whoever the token is has no account, and asked for no nick: said
		// to them alone, since the token checked.
		c.fail("AUTHENTICATE", "NICK_NEEDED", "Choose a nick")
		return c.loginFailed("SASL authentication failed: choose a nick", "no account, and no nick asked for")
	}
	// A device removed from the account (device.go) is refused, before
	// any run: the client is told why, so it can forget the sign-in.
	if claims.Device != "" && bound != "" {
		d, err := c.srv.readDevices(c.ctx, tenant, bound)
		if err != nil {
			c.log.Warn("irc: reading an account's devices", zap.String("err", err.Error()))
			return c.loginFailed("SASL authentication failed: try again", "devices unreadable")
		}
		if d.removed(claims.Device) {
			c.fail("AUTHENTICATE", "DEVICE_REMOVED", devicesWhy)
			return c.loginFailed("SASL authentication failed: "+strings.ToLower(devicesWhy[:1])+devicesWhy[1:], "a removed device")
		}
	}
	nick := bound
	if nick == "" {
		nick = asked
	}
	// A first sign-in may bring an invitation (PASS): the stack is told
	// whether it does, and by whom, never the code (pause docs/0026).
	// One with an account already uses none. Each lookup is one of the
	// identity's guesses for the day (takeGuess), given back unless it
	// finds no open invitation; with none left, it brings none.
	var (
		n   *network // only with an invitation to look up
		inv invitation
	)
	if bound == "" && c.invitation != "" {
		n = c.srv.network(tenant)
		key := idGuessesKey(claims.Issuer, claims.Subject)
		since, left, err := n.takeGuess(c.ctx, key)
		if err != nil {
			c.log.Warn("irc: counting an invitation's guesses", zap.String("err", err.Error()))
			return c.loginFailed("SASL authentication failed: try again", "invitation guesses unreadable")
		}
		if left {
			inv, err = n.invitationFor(c.ctx, c.invitation)
			if err != nil || inv.ok() {
				n.giveBack(c.ctx, key, since)
			}
			if err != nil {
				c.log.Warn("irc: looking up an invitation", zap.String("err", err.Error()))
				return c.loginFailed("SASL authentication failed: try again", "invitation lookup failed")
			}
		}
	}
	facts := map[string]any{
		"cmd": "LOGIN", "iss": claims.Issuer, "sub": claims.Subject, "aud": claims.Audience,
		"nick": nick, "account": nick, "new": bound == "", "invited": inv.ok(),
	}
	if inv.ok() {
		facts["by"], facts["via"] = inv.by, inv.via
	}
	if claims.Device != "" {
		facts["device"] = claims.Device
	}
	// The stack decides, and must say yes: no verdict is no.
	v, err := c.ask(facts)
	if err != nil {
		if terminal(err) {
			return err
		}
		return c.loginFailed("SASL authentication failed: sign-in is unavailable just now", "login run: "+err.Error())
	}
	if v.action != "allow" {
		if bound == "" && v.need == "invitation" {
			// The stack would let this identity in with an invitation
			// link: said, so that a client can ask the person for one, and
			// sign in again bringing it (PASS).
			why := strings.TrimPrefix(v.reasonSuffix(), ": ")
			if why == "" {
				why = "An invitation link is needed"
			}
			c.fail("AUTHENTICATE", "INVITATION_NEEDED", why)
		}
		return c.loginFailed("SASL authentication failed"+v.reasonSuffix(), "the stack did not allow it")
	}
	if bound == "" {
		// Who invited them: the invitation's maker, or with none that
		// works, whoever the stack says (stackOrigin).
		from := origin{By: inv.by, Via: inv.via}
		if !inv.ok() {
			from = c.stackOrigin(v)
		}
		bound, err = c.srv.accts.bind(c.ctx, tenant, claims.Issuer, claims.Subject, asked, from)
		if errors.Is(err, errNickTaken) {
			c.failures++
			c.numeric("902", asked+" belongs to someone else; sign in with another nick")
			return c.tooManyFailures()
		}
		if err != nil {
			c.log.Warn("irc: binding a nick", zap.String("err", err.Error()))
			return c.loginFailed("SASL authentication failed: try again", "binding failed")
		}
		// Bound, take it: by a room's link, the account is invited to the
		// room (a failure leaves the link as it was, for its ROOM REDEEM);
		// by someone's own, their conversation begins.
		switch inv.via {
		case "room":
			if _, _, _, err := n.redeemLink(c.ctx, c.invitation, bound); err != nil {
				c.log.Warn("irc: using a first sign-in's invitation", zap.String("err", err.Error()))
			}
		case "link":
			c.welcome(n, bound, inv.by)
		}
	}
	c.invitation = ""
	c.account = bound
	c.device, c.signin = claims.Device, claims
	c.log.Info("irc: signed in", zap.String("account", bound), zap.String("issuer", claims.Issuer))
	c.numeric("900", c.mask(), bound, "You are now logged in as "+bound)
	c.numeric("903", "SASL authentication successful")
	return nil
}

// loginFailed refuses a sign-in: reply is the client's, why the log's.
func (c *client) loginFailed(reply, why string) error {
	c.failures++
	c.log.Info("irc: sign-in refused", zap.String("why", why))
	c.numeric("904", reply)
	return c.tooManyFailures()
}

func (c *client) tooManyFailures() error {
	if c.failures >= c.srv.cfg.maxLogins {
		c.bye("Too many failed sign-ins")
		c.how = endRefused
		return errQuit
	}
	return nil
}

// tryRegister finishes registration once NICK, USER and CAP END are in.
// Signing in is the only way onto the network.
func (c *client) tryRegister() error {
	if c.registered || c.negotiating || c.nick == "" || !c.gotUser {
		return nil
	}
	if c.account == "" {
		c.numeric("904", "Sign in with SASL: an id_token as the password")
		c.bye("Sign in with SASL to use this network")
		c.how = endRefused
		return errQuit
	}
	c.registered = true
	c.nick = c.account
	c.loadMutes(c.ctx) // before anything can be sent to it
	c.net = c.srv.network(c.rc.Tenant)
	c.net.connect(c.ctx, c)
	c.srv.met.arrived(arriveSignedIn)
	if c.device != "" {
		go c.deviceArrived()
	}

	network := c.host
	c.numeric("001", "Welcome to the "+network+" IRC network, "+c.account)
	c.numeric("002", "Your host is "+c.host+", running thanks-computer")
	c.numeric("003", "This server was created "+c.srv.start.UTC().Format(time.RFC1123))
	c.numeric("004", c.host, "thanks-computer", "i", "bimnt")
	c.numeric("005",
		"NETWORK="+network, "CASEMAPPING=ascii", "CHANTYPES=#", "NICKLEN="+strconv.Itoa(nickLen),
		"CHANNELLEN="+strconv.Itoa(channelLen), "CHANLIMIT=#:"+strconv.Itoa(c.srv.cfg.limits.channels()), "TOPICLEN="+strconv.Itoa(topicLen),
		"PREFIX=(ov)@+", "CHANMODES=b,,,imnt", "TARGMAX=PRIVMSG:1,NOTICE:1,KICK:1,JOIN:"+strconv.Itoa(maxJoinTargets),
		"CHATHISTORY="+strconv.Itoa(historyMax), "MSGREFTYPES=msgid,timestamp", "UTF8ONLY",
		"are supported by this server")
	// ROOMS: rooms people make (ROOM CREATE), public and private, so a
	// client can tell before asking.
	// SURFACE: a screen can be shared with a room (SURFACE SHARE, surface.go).
	// PEOPLE: stars and mutes kept with the account (people.go).
	// DEVICES: an account's devices, and removing one (device.go).
	// CLIENTTAGDENY: only a reaction's client tags are passed on (react.go).
	extra := []string{"KICKLEN=" + strconv.Itoa(kickLen), "ROOMS=public,private", "PEOPLE", "DEVICES", clientTagDeny}
	if c.srv.surf != nil {
		extra = append(extra, "SURFACE")
	}
	c.numeric("005", append(extra, "are supported by this server")...)
	c.numeric("422", "There is no message of the day")
	return nil
}

// ---- channels

func (c *client) joinCmd(m ircmsg.Message) error {
	if len(m.Params) < 1 {
		c.numeric("461", "JOIN", "Not enough parameters")
		return nil
	}
	if m.Params[0] == "0" {
		for _, ch := range c.liveChannels() {
			c.net.part(c, ch, "Left all channels")
			delete(c.channels, ch.folded)
		}
		return nil
	}
	names := strings.Split(m.Params[0], ",")
	if len(names) > maxJoinTargets {
		names = names[:maxJoinTargets]
	}
	for _, name := range names {
		if !validChannel(name) {
			c.numeric("479", name, "Illegal channel name")
			continue
		}
		if ch, _ := c.joined(name); ch != nil {
			continue
		}
		if len(c.liveChannels()) >= c.srv.cfg.limits.channels() {
			c.numeric("405", name, "You have joined too many channels")
			continue
		}
		doc, found, err := c.net.room(c.ctx, fold(name), c.account)
		if err != nil {
			c.log.Warn("irc: reading a room", zap.String("err", err.Error()))
			c.fail("JOIN", "TEMPORARILY_UNAVAILABLE", name, "Couldn't join just now; try again")
			continue
		}
		if found && doc.live() {
			if err := c.joinRoom(doc); err != nil {
				return err
			}
			continue
		}
		if found {
			c.numeric("403", name, "No such channel") // a room being deleted
			continue
		}
		// Not a room: one of the network's own channels, if the stack
		// says so.
		v, err := c.ask(map[string]any{"cmd": "JOIN", "channel": name, "room": false, "account": c.account, "nick": c.account})
		if err != nil {
			if terminal(err) {
				return err
			}
			c.fail("JOIN", "TEMPORARILY_UNAVAILABLE", name, "Couldn't join just now; try again")
			continue
		}
		if v.action != "allow" { // like a sign-in, a JOIN fails closed
			c.numeric("474", name, "Cannot join channel"+v.reasonSuffix())
			continue
		}
		// Read markers: the channel's, before the end of its names.
		mark := ""
		if c.has(capReadMarker) {
			at, err := c.srv.readMark(c.ctx, c.rc.Tenant, c.account, chanID(fold(name)))
			if err != nil {
				c.log.Warn("irc: reading a read marker", zap.String("err", err.Error()))
			}
			mark = markParam(at)
		}
		ch, err := c.net.join(c.ctx, c, name, mark, nil)
		if err != nil {
			c.log.Warn("irc: joining a channel", zap.String("err", err.Error()))
			c.fail("JOIN", "TEMPORARILY_UNAVAILABLE", name, "Couldn't join just now; try again")
			continue
		}
		c.channels[ch.folded] = ch
	}
	return nil
}

func (c *client) partCmd(m ircmsg.Message) {
	if len(m.Params) < 1 {
		c.numeric("461", "PART", "Not enough parameters")
		return
	}
	reason := param(m, 1)
	if cleanText(reason) != "" {
		reason = ""
	}
	for _, name := range strings.Split(m.Params[0], ",") {
		ch, _ := c.joined(name)
		if ch == nil {
			c.numeric("442", name, "You're not on that channel")
			continue
		}
		c.net.part(c, ch, reason)
		delete(c.channels, ch.folded)
	}
}

func (c *client) namesCmd(m ircmsg.Message) {
	for _, name := range strings.Split(param(m, 0), ",") {
		if ch, _ := c.joined(name); ch != nil {
			c.names(ch.name, ch.nicks(), "")
		} else {
			c.numeric("366", name, "End of /NAMES list")
		}
	}
}

// names is RPL_NAMREPLY in lines that fit, then RPL_ENDOFNAMES. A JOIN's
// carries the channel's read marker (mark) before the end, for a client
// that asked for read markers.
func (c *client) names(channel string, nicks []string, mark string) {
	var line []string
	size := 0
	for _, n := range nicks {
		if size+len(n)+1 > 400 {
			c.numeric("353", "=", channel, strings.Join(line, " "))
			line, size = nil, 0
		}
		line = append(line, n)
		size += len(n) + 1
	}
	if len(line) > 0 {
		c.numeric("353", "=", channel, strings.Join(line, " "))
	}
	if mark != "" {
		c.send(nil, c.host, "MARKREAD", channel, mark)
	}
	c.numeric("366", channel, "End of /NAMES list")
}

func (c *client) modeCmd(m ircmsg.Message) error {
	target := param(m, 0)
	if !strings.HasPrefix(target, "#") {
		if fold(target) == c.account {
			c.numeric("221", "+")
		} else {
			c.numeric("502", "Can't change mode for other users")
		}
		return nil
	}
	ch, _ := c.joined(target)
	switch {
	case ch == nil:
		c.numeric("442", target, "You're not on that channel")
	case len(m.Params) == 1:
		modes := "+nt"
		if private, _ := ch.roomFacts(); private {
			modes = "+int"
		}
		c.numeric("324", ch.name, modes)
	case ch.room:
		return c.roomMode(ch, m)
	case m.Params[1] == "b" || m.Params[1] == "+b":
		c.numeric("368", ch.name, "End of channel ban list")
	default:
		c.numeric("482", ch.name, "You're not a channel operator")
	}
	return nil
}

func (c *client) whoCmd(m ircmsg.Message) {
	target := param(m, 0)
	if ch, _ := c.joined(target); ch != nil {
		for _, n := range ch.nicks() {
			c.numeric("352", ch.name, n, cloak(n), c.host, n, "H", "0 "+n)
		}
	}
	c.numeric("315", target, "End of /WHO list")
}

// topicCmd reads a channel's topic or, with the stack's leave, changes it.
// Like a +t channel's, a change needs an affirmative allow: a topic is
// shown to everyone who joins.
func (c *client) topicCmd(m ircmsg.Message) error {
	target := param(m, 0)
	ch, _ := c.joined(target)
	if ch == nil {
		c.numeric("442", target, "You're not on that channel")
		return nil
	}
	if len(m.Params) == 1 {
		ch.mu.Lock()
		t := ch.topic
		ch.mu.Unlock()
		if t.Text == "" {
			c.numeric("331", ch.name, "No topic is set")
		} else {
			c.sendTopic(ch.name, t)
		}
		return nil
	}
	text := m.Params[1]
	if why := cleanText(text); why != "" {
		c.fail("TOPIC", "INVALID_TEXT", ch.name, why)
		return nil
	}
	text = truncTopic(text)
	private, owner := ch.roomFacts()
	v, err := c.ask(map[string]any{
		"cmd": "TOPIC", "channel": ch.name, "topic": text, "account": c.account, "nick": c.account,
		"room": ch.room, "private": private, "owner": ch.room && owner == c.account, "group": ch.isGroup(),
	})
	if err != nil {
		if terminal(err) {
			return err
		}
		c.fail("TOPIC", "TEMPORARILY_UNAVAILABLE", ch.name, "Topic not changed; try again")
		return nil
	}
	if v.action != "allow" {
		c.numeric("482", ch.name, "You can't change this channel's topic"+v.reasonSuffix())
		return nil
	}
	t := topicDoc{Text: text, Setter: c.account, At: c.srv.now().UTC()}
	if ch.room {
		// A room's topic is in its record, changed only at its
		// generation, so it goes with the room.
		switch err := c.net.setTopic(c.ctx, ch.folded, ch.generation(), t); {
		case errors.Is(err, errRoomGone):
			c.numeric("442", ch.name, "You're not on that channel")
		case err != nil:
			c.log.Warn("irc: changing a room's topic", zap.String("err", err.Error()))
			c.fail("TOPIC", "TEMPORARILY_UNAVAILABLE", ch.name, "Topic not changed; try again")
		default:
			c.rc.AddFuel(ch.fanOutFuel())
		}
		return nil
	}
	if err := c.srv.topics.put(c.ctx, c.net.tenant, ch.chanID, t); err != nil {
		c.log.Warn("irc: storing a channel's topic", zap.String("err", err.Error()))
		c.fail("TOPIC", "TEMPORARILY_UNAVAILABLE", ch.name, "Topic not changed; try again")
		return nil
	}
	data, _ := jsonMarshal(t)
	res, err := c.srv.appendLog(c.ctx, notebook.AppendReq{
		Ref: ch.ref, Type: typeTopic, Data: data, ObjectKey: objectKey(), TTL: c.srv.cfg.historyTTL,
	})
	if err != nil {
		// Stored, so it is what anyone joining from now on is shown; those
		// in the channel now hear of it with the next change.
		c.log.Warn("irc: appending to a channel's log", zap.String("err", err.Error()))
		c.fail("TOPIC", "TEMPORARILY_UNAVAILABLE", ch.name, "Topic stored but not announced")
		return nil
	}
	ch.offer(res.Generation, notebook.Entry{Seq: res.Seq, At: res.At, Type: typeTopic, Data: data})
	c.net.publishSaid(ch.folded, res, typeTopic, data)
	c.rc.AddFuel(ch.fanOutFuel())
	return nil
}

// sendTopic is RPL_TOPIC and RPL_TOPICWHOTIME.
func (c *client) sendTopic(channel string, t topicDoc) {
	c.numeric("332", channel, t.Text)
	c.numeric("333", channel, t.Setter, strconv.FormatInt(t.At.Unix(), 10))
}

// ---- messages

// sayCmd is PRIVMSG and NOTICE, to a channel: the stack's run, then the
// channel's log, then everyone in it. A NOTICE is never answered with an
// error.
func (c *client) sayCmd(cmd string, m ircmsg.Message) error {
	notice := cmd == "NOTICE"
	refuse := func(code string, params ...string) {
		if !notice {
			c.numeric(code, params...)
		}
	}
	if len(m.Params) < 1 {
		refuse("411", "No recipient given ("+cmd+")")
		return nil
	}
	target := m.Params[0]
	text := param(m, 1)
	switch {
	case strings.Contains(target, ","):
		refuse("407", target, "Too many targets")
		return nil
	case !strings.HasPrefix(target, "#"):
		return c.sayTo(cmd, target, text)
	case text == "":
		refuse("412", "No text to send")
		return nil
	}
	ch, _ := c.joined(target)
	if ch == nil {
		refuse("404", target, "You're not in that channel")
		return nil
	}
	if why := cleanText(text); why != "" {
		refuse("404", ch.name, why)
		return nil
	}
	if c.tooLongToSend(cmd, ch.name, text) {
		refuse("417", "Message too long")
		return nil
	}
	action := strings.HasPrefix(text, "\x01ACTION ")
	private, _ := ch.roomFacts()
	v, err := c.ask(map[string]any{
		"cmd": cmd, "target": ch.name, "text": text, "action": action,
		"account": c.account, "nick": c.account, "room": ch.room, "private": private,
	})
	if err != nil {
		if terminal(err) {
			return err
		}
		if !notice {
			c.fail(cmd, "TEMPORARILY_UNAVAILABLE", ch.name, "Not sent; try again")
		}
		return nil
	}
	if v.action == "deny" {
		refuse("404", ch.name, "Message refused"+v.reasonSuffix())
		return nil
	}
	if _, ok := ch.since(c); !ok {
		refuse("404", ch.name, "You're not in that channel") // removed while the run ran
		return nil
	}
	typ := typePrivmsg
	if notice {
		typ = typeNotice
	}
	if v.action == "shadow" {
		c.shadow(typ, ch.name, ch.chanID, text) // sent, as far as the sender can tell (shadow.go)
		return nil
	}
	data, _ := jsonMarshal(said{Nick: c.account, Account: c.account, Text: text, Conn: c.id})
	var gen int64 // a room's log is written only at its generation (rooms.go)
	if ch.room {
		gen = ch.generation()
	}
	res, err := c.srv.appendLog(c.ctx, notebook.AppendReq{
		Ref: ch.ref, Type: typ, Data: data, ObjectKey: objectKey(), TTL: c.srv.cfg.historyTTL, IfGeneration: gen,
	})
	var gerr *notebook.GenerationError
	if errors.As(err, &gerr) {
		// The room was deleted, and this node missed it.
		c.net.lostRoom(ch.folded, gen)
		refuse("404", ch.name, "You're not in that channel")
		return nil
	}
	if err != nil {
		c.log.Warn("irc: appending to a channel's log", zap.String("err", err.Error()))
		if !notice {
			c.fail(cmd, "TEMPORARILY_UNAVAILABLE", ch.name, "Not sent; try again")
		}
		return nil
	}
	ch.offer(res.Generation, notebook.Entry{Seq: res.Seq, At: res.At, Type: typ, Data: data})
	c.net.publishSaid(ch.folded, res, typ, data)
	switch {
	case notice:
	case ch.isGroup():
		c.notifyGroup(ch, res.Generation, msgid(ch.chanID, res.Generation, res.Seq), res.At, text, action)
	default:
		c.notifyLine(ch, res.Generation, private, msgid(ch.chanID, res.Generation, res.Seq), res.At, text, action)
	}
	if !notice {
		c.unfurlLine(unfurlAt{ch: ch, log: ch.ref, gen: res.Generation, seq: res.Seq}, text,
			map[string]any{"target": ch.name, "room": ch.room, "private": private, "group": ch.isGroup()})
	}
	// Fan-out is work outside the run: about a fuel per 20 deliveries.
	c.rc.AddFuel(ch.fanOutFuel())
	return nil
}

// sayTo is PRIVMSG and NOTICE to a nick: a direct message, logged in the
// pair's conversation (dm.go) and delivered to both accounts'
// connections. Unlike a channel message it needs the stack's allow, so a
// network whose stack says nothing about direct messages has none.
func (c *client) sayTo(cmd, target, text string) error {
	notice := cmd == "NOTICE"
	refuse := func(code string, params ...string) {
		if !notice {
			c.numeric(code, params...)
		}
	}
	failed := func(code string, rest ...string) {
		if !notice {
			c.fail(cmd, code, rest...)
		}
	}
	peer := fold(target)
	switch {
	case !validNick(target):
		refuse("401", target, "No such nick")
		return nil
	case peer == c.account:
		failed("INVALID_TARGET", target, "You can't send a message to yourself")
		return nil
	case text == "":
		refuse("412", "No text to send")
		return nil
	}
	if why := cleanText(text); why != "" {
		failed("INVALID_TEXT", target, why)
		return nil
	}
	if c.tooLongToSend(cmd, peer, text) {
		refuse("417", "Message too long")
		return nil
	}
	exists, first, err := c.net.knows(c.ctx, c.account, peer)
	if err != nil {
		c.log.Warn("irc: looking up a direct message's recipient", zap.String("err", err.Error()))
		failed("TEMPORARILY_UNAVAILABLE", target, "Not sent; try again")
		return nil
	}
	if !exists {
		refuse("401", target, "No such nick")
		return nil
	}
	action := strings.HasPrefix(text, "\x01ACTION ")
	v, err := c.ask(map[string]any{
		"cmd": cmd, "target": peer, "direct": true, "first": first, "text": text, "action": action,
		"account": c.account, "nick": c.account,
	})
	if err != nil {
		if terminal(err) {
			return err
		}
		failed("TEMPORARILY_UNAVAILABLE", target, "Not sent; try again")
		return nil
	}
	switch v.action {
	case "allow":
	case "shadow":
		// Sent, as far as the sender can tell (shadow.go): before the
		// conversation is opened, so the other side has nothing of it.
		typ := typePrivmsg
		if notice {
			typ = typeNotice
		}
		c.shadow(typ, peer, convoID(c.account, peer), text)
		return nil
	case "deny":
		failed("MESSAGE_REFUSED", target, "Message refused"+v.reasonSuffix())
		return nil
	default:
		refuse("401", target, "Direct messages are off on this network")
		return nil
	}
	cv, err := c.net.open(c.ctx, c.account, peer, first)
	if errors.Is(err, errTooManyPeers) {
		failed("TOO_MANY_CONVERSATIONS", target, "Not sent: too many conversations")
		return nil
	}
	if err != nil {
		c.log.Warn("irc: opening a conversation", zap.String("err", err.Error()))
		failed("TEMPORARILY_UNAVAILABLE", target, "Not sent; try again")
		return nil
	}
	typ := typePrivmsg
	if notice {
		typ = typeNotice
	}
	data, _ := jsonMarshal(said{Nick: c.account, Account: c.account, Text: text, Conn: c.id, To: peer})
	res, err := c.srv.appendLog(c.ctx, notebook.AppendReq{
		Ref: cv.ref, Type: typ, Data: data, ObjectKey: objectKey(), TTL: c.srv.cfg.historyTTL,
	})
	if err != nil {
		c.log.Warn("irc: appending to a conversation's log", zap.String("err", err.Error()))
		failed("TEMPORARILY_UNAVAILABLE", target, "Not sent; try again")
		return nil
	}
	cv.offer(res.Generation, notebook.Entry{Seq: res.Seq, At: res.At, Type: typ, Data: data})
	c.net.publishDM(cv, res, typ, data)
	if !notice {
		c.notifyDirect(peer, cv.id, msgid(cv.id, res.Generation, res.Seq), res.At, text, action, first)
		c.unfurlLine(unfurlAt{peer: peer, log: cv.ref, gen: res.Generation, seq: res.Seq}, text,
			map[string]any{"target": peer, "direct": true})
	}
	c.rc.AddFuel(1)
	return nil
}

// tooLongToSend reports whether the message, as relayed with this
// connection's prefix, would pass the line limit.
func (c *client) tooLongToSend(cmd, channel, text string) bool {
	n := len(":"+c.prefix()+" "+cmd+" "+channel+" :"+text) + 2
	return n > maxBody
}

// historyCmd is CHATHISTORY LATEST, the form a client uses on joining: the
// latest lines, or those after a msgid or timestamp. Its target is a
// channel the connection is in, or a nick: the conversation with that
// account, which only its two accounts can read. TARGETS lists where
// there is something; the other forms come later.
func (c *client) historyCmd(m ircmsg.Message) {
	sub := strings.ToUpper(param(m, 0))
	if sub == "TARGETS" {
		c.targetsCmd(m)
		return
	}
	target, ref := param(m, 1), param(m, 2)
	if sub != "LATEST" {
		c.fail("CHATHISTORY", "INVALID_PARAMS", sub, "Only LATEST and TARGETS are supported")
		return
	}
	limit, err := strconv.Atoi(param(m, 3))
	if err != nil || limit <= 0 {
		c.fail("CHATHISTORY", "INVALID_PARAMS", param(m, 3), "Invalid limit")
		return
	}
	limit = min(limit, historyMax)
	var log notebook.Ref
	var id, name string
	var since int64 // the first seq the caller may read
	direct := !strings.HasPrefix(target, "#")
	if !direct {
		ch, from := c.joined(target)
		if ch == nil {
			c.fail("CHATHISTORY", "INVALID_TARGET", sub, target, "You're not in that channel")
			return
		}
		log, id, name, since = ch.ref, ch.chanID, ch.name, from
	} else {
		if !validNick(target) {
			c.fail("CHATHISTORY", "INVALID_TARGET", sub, target, "No such nick")
			return
		}
		name = fold(target)
		id = convoID(c.account, name)
		log = dmRef(c.rc.Tenant, id)
	}
	var afterGen, afterSeq int64
	var afterTime time.Time
	switch {
	case ref == "*":
	case strings.HasPrefix(ref, "msgid="):
		if mid, gen, seq, ok := parseMsgid(strings.TrimPrefix(ref, "msgid=")); ok && mid == id {
			afterGen, afterSeq = gen, seq
		}
	case strings.HasPrefix(ref, "timestamp="):
		t, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(ref, "timestamp="))
		if err != nil {
			c.fail("CHATHISTORY", "INVALID_PARAMS", ref, "Invalid timestamp")
			return
		}
		afterTime = t
	default:
		c.fail("CHATHISTORY", "INVALID_PARAMS", ref, "Invalid message reference")
		return
	}
	head, ok, err := c.srv.logs.Stat(c.ctx, log)
	var entries []notebook.Entry
	if err == nil && ok {
		if afterGen != head.Generation {
			afterSeq = 0 // a msgid from before the log was made again
		}
		entries, err = c.latest(log, head.Generation, limit, max(since, afterSeq+1), afterTime)
	}
	if err != nil {
		c.log.Warn("irc: reading history", zap.String("err", err.Error()))
		c.fail("CHATHISTORY", "MESSAGE_ERROR", sub, target, "History is unavailable just now")
		return
	}
	batch := ""
	if c.has(capBatch) {
		batch = objectKey()[:10]
		c.send(nil, c.host, "BATCH", "+"+batch, "chathistory", name)
	}
	sent := map[int64]bool{} // the messages in the batch, by seq
	for _, e := range entries {
		if e.Type == typeUnfurl {
			// A link's card: after its message, and only if that is in
			// the batch (so never a deleted one's).
			var d unfurlDoc
			if jsonUnmarshal(e.Data, &d) != nil || !sent[d.Seq] {
				continue
			}
			to := name
			if direct {
				to = sentTo(d.Account, c.account, name)
			}
			c.sendCard(to, msgid(id, head.Generation, d.Seq), d.Account, e.At, d.Card, batch)
			continue
		}
		if e.Type == typeRedact {
			// A message deleted: said after it, for a client that still
			// has it, and only of one this caller was sent.
			var d redactDoc
			if jsonUnmarshal(e.Data, &d) != nil || d.Seq < since {
				continue
			}
			to := name
			if direct {
				to = d.sentTo(c.account, name)
			}
			c.sendRedact(d.By, to, msgid(id, head.Generation, d.Seq), e.At, batch)
			continue
		}
		if e.Type == typeReact {
			// A reaction: after its message, and only to one this caller
			// was sent; also when that is older than the batch, for a
			// client that has it from before.
			d, ok := reactOf(e)
			if !ok || d.Seq < since {
				continue
			}
			to := name
			if direct {
				to = sentTo(d.Account, c.account, name)
			}
			c.sendReact(to, msgid(id, head.Generation, d.Seq), msgid(id, head.Generation, e.Seq), d, e.At, batch)
			continue
		}
		var s said
		if jsonUnmarshal(e.Data, &s) != nil {
			continue
		}
		to := name
		if s.To != "" {
			to = s.To // a direct message's recipient: one of the two
		}
		c.sendSaid(to, e, s, msgid(id, head.Generation, e.Seq), batch)
		sent[e.Seq] = true
	}
	if batch != "" {
		c.send(nil, c.host, "BATCH", "-"+batch)
	}
}

// latest reads up to limit of the newest messages in a log, oldest first:
// from seq floor on, and after afterTime if set. Other entries (topic
// changes, kicks, what is left of a deleted message) are passed over, and
// the log read further back to make up the number, a few pages at most.
// The deletions, links' cards and reactions met on the way (typeRedact,
// typeUnfurl, typeReact) come back too, in their places, and don't count
// toward limit.
func (c *client) latest(log notebook.Ref, gen int64, limit int, floor int64, afterTime time.Time) ([]notebook.Entry, error) {
	var got []notebook.Entry // newest first
	var upTo int64
	n := 0 // the messages in got
	for range 4 {
		req := notebook.ReadReq{Ref: log, Tail: limit - n, UpTo: upTo}
		if floor > 1 {
			req.After = notebook.Cursor{Generation: gen, Seq: floor - 1}
		}
		if !afterTime.IsZero() {
			req.Since = afterTime.Add(time.Nanosecond) // Since is "at or after"
		}
		res, err := c.srv.logs.Read(c.ctx, req)
		if err != nil {
			return nil, err
		}
		for i := len(res.Entries) - 1; i >= 0; i-- {
			switch e := res.Entries[i]; e.Type {
			case typePrivmsg, typeNotice:
				got = append(got, e)
				n++
			case typeRedact, typeUnfurl, typeReact:
				got = append(got, e)
			}
		}
		if len(res.Entries) < req.Tail || n >= limit {
			break
		}
		if upTo = res.Entries[0].Seq - 1; upTo < max(floor, 1) {
			break
		}
	}
	slices.Reverse(got)
	return got, nil
}

// targetsCmd is CHATHISTORY TARGETS <timestamp> <timestamp> <limit>: the
// conversations and channels whose latest message falls between the two
// times (both excluded), ordered by it in the direction the times go.
// The channels are those the connection is in; the conversations, its
// account's.
func (c *client) targetsCmd(m ircmsg.Message) {
	bound := func(p string) (time.Time, bool) {
		ts, ok := strings.CutPrefix(p, "timestamp=")
		t, err := time.Parse(time.RFC3339Nano, ts)
		return t, ok && err == nil
	}
	from, ok1 := bound(param(m, 1))
	to, ok2 := bound(param(m, 2))
	limit, err := strconv.Atoi(param(m, 3))
	if !ok1 || !ok2 || err != nil || limit <= 0 {
		c.fail("CHATHISTORY", "INVALID_PARAMS", "TARGETS", "Invalid parameters")
		return
	}
	limit = min(limit, historyMax)
	lo, hi := from, to
	if hi.Before(lo) {
		lo, hi = hi, lo
	}

	type found struct {
		name string
		at   time.Time
	}
	var refs []notebook.Ref
	var names []string
	for _, ch := range c.liveChannels() {
		refs, names = append(refs, ch.ref), append(names, ch.name)
	}
	c.net.mu.Lock()
	var peers []string
	p := c.net.people[c.account]
	loaded := p != nil && p.loaded
	if loaded {
		for q := range p.peers {
			peers = append(peers, q)
		}
	}
	c.net.mu.Unlock()
	if !loaded {
		if peers, err = c.net.readPeers(c.ctx, c.account); err != nil {
			c.log.Warn("irc: reading an account's conversations", zap.String("err", err.Error()))
			c.fail("CHATHISTORY", "MESSAGE_ERROR", "TARGETS", "History is unavailable just now")
			return
		}
	}
	for _, q := range peers {
		if c.mutes(q) {
			continue // muted: not a conversation to list (people.go)
		}
		refs, names = append(refs, dmRef(c.rc.Tenant, convoID(c.account, q))), append(names, q)
	}
	var out []found
	for i, r := range refs {
		head, ok, err := c.srv.logs.Stat(c.ctx, r)
		if err != nil {
			c.log.Warn("irc: reading history", zap.String("err", err.Error()))
			c.fail("CHATHISTORY", "MESSAGE_ERROR", "TARGETS", "History is unavailable just now")
			return
		}
		if ok && head.HighSeq > 0 && head.UpdatedAt.After(lo) && head.UpdatedAt.Before(hi) {
			out = append(out, found{names[i], head.UpdatedAt})
		}
	}
	slices.SortFunc(out, func(a, b found) int { return a.at.Compare(b.at) })
	if to.Before(from) {
		slices.Reverse(out)
	}
	out = out[:min(len(out), limit)]
	c.rc.AddFuel(1 + int64(len(refs))/20)

	var tags map[string]string
	batch := ""
	if c.has(capBatch) {
		batch = objectKey()[:10]
		tags = map[string]string{"batch": batch}
		c.send(nil, c.host, "BATCH", "+"+batch, "draft/chathistory-targets")
	}
	for _, f := range out {
		c.send(tags, c.host, "CHATHISTORY", "TARGETS", f.name, f.at.UTC().Format("2006-01-02T15:04:05.000Z"))
	}
	if batch != "" {
		c.send(nil, c.host, "BATCH", "-"+batch)
	}
}

// ---- policy

// verdict is a run's answer, under @irc.res.
// verdict is what the stack said of a run: its action, and why, shown on
// a refusal. need, on a refused first sign-in, is what would let the
// identity in: "invitation", an invitation link (pause docs/0026). by and
// via, on an allowed first sign-in with no invitation that works, are who
// invited the identity, and how (stackOrigin). link, on an allowed
// UPLOAD, is what the upload's link begins with (upload.go).
type verdict struct{ action, reason, need, by, via, link string }

// stackOrigin is who the stack says invited a new identity that brought
// no invitation that works (pause docs/0043): someone a waitlist let in,
// by whoever invited them before their link ran out, or by their cohort,
// the week they asked (202651), a name no account can have. It is kept
// in the account's record as an invitation's maker is, but nothing else
// follows: no room, no first conversation. Anything unreadable is none.
func (c *client) stackOrigin(v verdict) origin {
	if v.by == "" && v.via == "" {
		return origin{}
	}
	if !validOriginBy(v.by) || !validVia(v.via) {
		c.log.Info("irc: a first sign-in's inviter from the stack is unreadable, and not kept")
		return origin{}
	}
	return origin{By: v.by, Via: v.via}
}

// reasonSuffix is the stack's reason as the end of a reply: ": reason".
func (v verdict) reasonSuffix() string {
	r := v.reason
	if r == "" || cleanText(r) != "" {
		return ""
	}
	if len(r) > 200 {
		r = r[:200]
	}
	return ": " + r
}

// ask runs one event in the connection's `_irc` stack. Its facts land
// under @irc.*. Nothing secret goes in: no token, no raw line.
func (c *client) ask(facts map[string]any) (verdict, error) {
	res, err := c.rc.Emit(c.ctx, tcp.Event{Facts: facts})
	if err != nil {
		var denied *tcp.DeniedError
		if errors.As(err, &denied) {
			return verdict{action: "deny", reason: denied.Reason}, nil
		}
		return verdict{}, err
	}
	return verdict{
		action: gjson.Get(res.Payload.Raw, "_txc.irc.res.action").String(),
		reason: gjson.Get(res.Payload.Raw, "_txc.irc.res.reason").String(),
		need:   gjson.Get(res.Payload.Raw, "_txc.irc.res.need").String(),
		by:     gjson.Get(res.Payload.Raw, "_txc.irc.res.by").String(),
		via:    gjson.Get(res.Payload.Raw, "_txc.irc.res.via").String(),
		link:   gjson.Get(res.Payload.Raw, "_txc.irc.res.link").String(),
	}, nil
}

// terminal reports an Emit error that ends the connection.
func terminal(err error) bool {
	return errors.Is(err, tcp.ErrRerouted) || errors.Is(err, tcp.ErrStopping)
}

// ---- leaving

// bye ends the connection with ERROR, as servers do; why is what the
// others hear in the QUIT.
// kick has the node end the connection, from another goroutine: the read
// loop wakes, says why, and finishes as for any other ending.
func (c *client) kick(why string) {
	c.kicked.Store(&why)
	_ = c.rc.Conn.SetReadDeadline(time.Now())
}

// kickedHow is how a kicked connection ended, as the metrics count it.
func (c *client) kickedHow() string {
	if c.devRemoved.Load() {
		return endRemoved
	}
	return endRestart
}

func (c *client) bye(why string) {
	c.why = why
	c.send(nil, "", "ERROR", "Closing link: "+why)
}

// finish runs once the read loop ends: the account's presence, the
// stack's QUIT run, and the send queue flushed before the head closes the
// socket.
func (c *client) finish() {
	c.srv.met.departed(c.endedHow())
	if c.handed {
		// Another node carries the session on (resume.go): nobody left,
		// the stack hears no QUIT, and the socket is not this node's to
		// say goodbye on.
		c.doneOnce.Do(func() { close(c.done) })
		c.wrote.Wait()
		return
	}
	if c.registered {
		if !c.detached {
			c.leaveAll()
		}
		facts := map[string]any{"cmd": "QUIT", "reason": c.why, "account": c.account, "nick": c.account}
		_, _ = c.rc.Emit(c.ctx, tcp.Event{Facts: facts}) // after the fact; nothing it says can matter
	}
	c.doneOnce.Do(func() { close(c.done) })
	c.wrote.Wait()
	lingerClose(c.rc.Conn)
}

// endedHow is how the connection ended, for the metrics.
func (c *client) endedHow() string {
	switch {
	case c.handed:
		return endHandedOn
	case c.slow.Load():
		return endSendQ
	case c.how != "":
		return c.how
	}
	return endOther
}

// leaveAll takes the connection out of its channels. If the account is
// still on the network through another connection, a channel it is now
// gone from hears a PART; if not, everyone who shared a channel with it
// hears one QUIT.
func (c *client) leaveAll() {
	reason := c.why
	if reason == "" {
		reason = "Connection closed"
	}
	stillOn := c.net.disconnect(c, reason)
	quiet := c.srv.draining.Load()
	quitTo := map[*client]bool{}
	for _, ch := range c.liveChannels() {
		for _, m := range c.net.leave(c, ch) {
			if quiet {
				continue
			}
			if stillOn {
				m.sendFrom(c.account, "PART", ch.name, reason)
			} else {
				quitTo[m] = true
			}
		}
	}
	c.channels = map[string]*channel{}
	for m := range quitTo {
		m.sendFrom(c.account, "QUIT", reason)
	}
}

// lingerClose half-closes after the last line, so the client reads it
// and a clean EOF rather than a reset, then discards a little of what it
// was still sending.
func lingerClose(conn net.Conn) {
	cw, ok := conn.(interface{ CloseWrite() error })
	if !ok || cw.CloseWrite() != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	_, _ = io.CopyN(io.Discard, conn, 64<<10)
}

// ---- sending

// writer drains the send queue onto the socket. Once the connection is
// ending it writes what is queued, briefly, and stops.
func (c *client) writer() {
	defer c.wrote.Done()
	write := func(b []byte) bool {
		_ = c.rc.Conn.SetWriteDeadline(time.Now().Add(c.srv.lim.RespTimeout))
		if _, err := c.rc.Conn.Write(b); err != nil {
			return false
		}
		c.srv.met.wrote(len(b))
		return true
	}
	for {
		if c.closing() {
			stop := time.Now().Add(time.Second)
			for time.Now().Before(stop) {
				b, ok := c.out.pop()
				if !ok {
					c.flushed = true
					return
				}
				if !write(b) {
					return
				}
			}
			return
		}
		b, ok := c.out.pop()
		if !ok {
			select {
			case <-c.out.ready:
			case <-c.done:
			}
			continue
		}
		if !write(b) {
			c.doneOnce.Do(func() { close(c.done) })
			_ = c.rc.Conn.Close()
			return
		}
	}
}

func (c *client) closing() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// enqueue queues a line for the client. A client too slow to keep up is
// dropped rather than let its queue grow.
func (c *client) enqueue(b []byte) {
	if c.closing() {
		return
	}
	if !c.out.push(b) {
		c.slow.Store(true)
		c.log.Info("irc: send queue full; dropping the connection")
		c.doneOnce.Do(func() { close(c.done) })
		_ = c.rc.Conn.Close()
	}
}

func (c *client) send(tags map[string]string, source, cmd string, params ...string) {
	msg := ircmsg.MakeMessage(tags, source, cmd, params...)
	if trailingText(cmd, len(params)) {
		msg.ForceTrailing()
	}
	b, err := msg.LineBytesStrict(false, 0)
	if err != nil {
		c.log.Debug("irc: unsendable line", zap.String("cmd", cmd), zap.String("err", err.Error()))
		return
	}
	c.enqueue(b)
}

// joined is the channel name, with the first seq this connection may
// read in it, if the connection is in it. Only the reader goroutine
// touches c.channels, but a kick, delivered from another goroutine, takes
// a connection out of the channel's members: what that left behind here
// is dropped as it is found.
func (c *client) joined(name string) (*channel, int64) {
	f := fold(name)
	ch := c.channels[f]
	if ch == nil {
		return nil, 0
	}
	since, ok := ch.since(c)
	if !ok {
		delete(c.channels, f)
		return nil, 0
	}
	return ch, since
}

// liveChannels is the channels the connection is in, dropping any a kick
// took it out of.
func (c *client) liveChannels() []*channel {
	out := make([]*channel, 0, len(c.channels))
	for f, ch := range c.channels {
		if _, ok := ch.since(c); !ok {
			delete(c.channels, f)
			continue
		}
		out = append(out, ch)
	}
	return out
}

// trailingText reports whether a command's last parameter is text, sent
// as a trailing parameter whatever it holds, as servers conventionally do
// (`PRIVMSG #c :hi`, not `PRIVMSG #c hi`): some clients count on it.
func trailingText(cmd string, n int) bool {
	switch cmd {
	case "PRIVMSG", "NOTICE", "PART", "TOPIC":
		return n >= 2
	case "KICK":
		return n >= 3
	case "QUIT", "ERROR":
		return n >= 1
	}
	return len(cmd) == 3 && isDigit(cmd[0]) && n >= 2 // a numeric's text
}

// numeric sends a reply addressed to the client.
func (c *client) numeric(code string, params ...string) {
	c.send(nil, c.host, code, append([]string{c.target()}, params...)...)
}

// fail is a standard reply: FAIL <command> <code> [<context>…] <description>.
func (c *client) fail(cmd, code string, rest ...string) {
	c.send(nil, c.host, "FAIL", append([]string{cmd, code}, rest...)...)
}

// target is how replies address the client.
func (c *client) target() string {
	switch {
	case c.registered:
		return c.account
	case c.nick != "":
		return c.nick
	}
	return "*"
}

// prefix is the connection's source: nick!user@host, where the host is a
// cloak of the account, never the client's address.
func (c *client) prefix() string { return c.account + "!" + c.account + "@" + cloak(c.account) }

func (c *client) mask() string {
	n := c.account
	if n == "" {
		n = c.target()
	}
	return n + "!" + n + "@" + cloak(n)
}

func cloak(account string) string { return "user/" + account }

// sendFrom sends an account's command (JOIN, PART, QUIT) to c, tagged as
// c asked.
func (c *client) sendFrom(account, cmd string, params ...string) {
	// An empty reason is left out; an empty topic is a topic cleared.
	if len(params) > 0 && params[len(params)-1] == "" && cmd != "JOIN" && cmd != "TOPIC" {
		params = params[:len(params)-1]
	}
	var tags map[string]string
	if c.has(capAccountTag) {
		tags = map[string]string{"account": account}
	}
	if c.has(capServerTime) {
		if tags == nil {
			tags = map[string]string{}
		}
		tags["time"] = c.srv.now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	c.send(tags, account+"!"+account+"@"+cloak(account), cmd, params...)
}

// sendSaid sends a logged message to c, live or as history: but one from
// someone c's account has muted (people.go).
func (c *client) sendSaid(channel string, e notebook.Entry, s said, id, batch string) {
	if s.Account != c.account && c.mutes(s.Account) {
		return
	}
	cmd := "PRIVMSG"
	if e.Type == typeNotice {
		cmd = "NOTICE"
	}
	tags := map[string]string{}
	if c.has(capServerTime) {
		tags["time"] = e.At.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	if c.has(capMessageTags) {
		tags["msgid"] = id
	}
	if c.has(capAccountTag) {
		tags["account"] = s.Account
	}
	if batch != "" {
		tags["batch"] = batch
	}
	c.send(tags, s.Nick+"!"+s.Account+"@"+cloak(s.Account), cmd, channel, s.Text)
}
