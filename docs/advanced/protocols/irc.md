# IRC — a chat network on a stack's hostname

_The `irc` handler serves IRC on the [TCP head](./tcp.md): any IRC client
connects to a stack's hostname, signs in with an OpenID Connect id_token, and
chats. Each sign-in, JOIN and message is one bounded run of the stack's `_irc`
inlet before anything happens, so who may enter, which channels exist and what
may be said are the stack's rules. What is said is kept in a notebook per
channel, in order, and replayed with `CHATHISTORY`._

One node is a whole network. Several nodes can serve the same networks, so
that losing or restarting one drops only its own connections; see
[Several nodes](#several-nodes).

## Turning it on

Give a TCP listener the handler, and say which id_tokens it accepts:

```sh
txco serve --personalities web,admin,tcp \
  --tcp-listen-addrs "irc=:6697;tls;handler=irc" \
  --irc-oidc-issuers "https://id.example.com=chat-app"
```

The handler needs the node's notebook store (history) and KV store (nick
bindings and topics). Without a KV store it refuses to start. A notebook store
that failed to open (a database that couldn't be reached when the node
started) costs the node its chat, not its start: the node leaves the IRC
port closed, so clients, and an edge with a session to hand on, go to a
node that can serve them; it reports itself not ready
([Health](../serve.md#health)); the log says why; and chat comes back when
the node restarts. On one node any store works; both must be shared once
several nodes serve one network.

A connection is routed like any on the TCP head: by hostname (TLS SNI, or the
edge's PROXY header) into `<stack>/_irc`, or for a plaintext local listener by
the listener's name in the ingress YAML:

```yaml
ingress:
  tcp:
    listeners:
      irc:
        tenant: default
        stack: chat/_irc
```

The network is the tenant: channels and nick bindings are shared by every
stack and hostname of the tenant.

| Flag | Default | |
|---|---|---|
| `--irc-oidc-issuers` | none | `ISSUER=AUD\|AUD,…` — the issuers whose id_tokens are accepted, each with the audiences (OAuth client ids) it is accepted for. https only, or http on a loopback address. Empty: every sign-in is refused |
| `--irc-ping-interval` | `30s` | a quiet connection is sent a PING |
| `--irc-ping-timeout` | `30s` | …and closed if nothing comes back within this |
| `--irc-sendq` | `1024` | lines queued for a slow client before it is dropped |
| `--irc-history-ttl` | `720h` | how long a channel keeps what was said |
| `--irc-relay` | none | how nodes serving the same networks reach each other: a relay backend the build registers (thanks-computer-service: `nats`) |

## Signing in

There is one way in: **SASL PLAIN**, with the nick asked for as the login and
an **id_token as the password**. A client that registers without signing in is
told so (`904`) and disconnected. In order:

1. The token is verified in Go before any run: its signature against the
   issuer's keys (found by OpenID discovery, cached, refetched for an unknown
   `kid` at most once a minute), `exp`, `sub`, and an issuer and audience
   listed in `--irc-oidc-issuers`. Keys are never fetched from an issuer not
   listed, and a token for another application never reaches a stack.
2. The stack's `_irc` inlet runs with `@irc.cmd == "LOGIN"`. **Signing in fails
   closed**: it goes ahead only on `@irc.res.action = "allow"`. No verdict, a
   failed run and a timed-out run all refuse (`904`).
3. The nick is bound to the identity: on its first sign-in, the one it asked
   for, if nobody holds it (`902` if somebody does); after that, always that
   one, whatever it asks for. The account name is the nick.

A token may name the device it was given to, as its `device_id` claim (16 to
64 of `0-9`, `a-z`, `_` and `-`; anything else refuses the token). The run is
then told `device`, and the connection is that device of the account's
([devices](#devices)). A device the account has removed is refused before any
run, with `FAIL AUTHENTICATE DEVICE_REMOVED :<reason>` before the `904`, so
that a client can forget its sign-in.

Three failed sign-ins on one connection close it.

**An invitation can come with a first sign-in.** A client may send `PASS` with
an [invitation link](#rooms)'s token, a room's or an account's own, before signing in (as a server
password: IRC clients send it first). The chassis reads it only when the
identity has no nick yet, and an account that exists takes none. If the token
is a link that is open, the `LOGIN` run is told `invited = true`, who made the
link (`by`) and how it invites (`via`: `room` or `link`); a stack can require
that of every new identity. On the stack's allow, once the nick is bound, a
room's link invites the account as `ROOM REDEEM` invites it; an account's own
begins their conversation with its maker, with one line in it, as if the
newcomer had said it (`* lejamon joined with luc's invitation`), which both
see, and which tells its maker as a direct message does (`NOTIFY`). Who made
the link is kept, for good, in the account's record (`irc.acct`, as `by` and
`via`),
where the tenant's rules can read it. Like the id_token, the token is never a
fact, a log line or a reply.

A stack that refuses someone new for want of an invitation can say so
(`need = "invitation"`): the chassis then sends `FAIL AUTHENTICATE
INVITATION_NEEDED :<reason>` before the `904`, so that a client can ask the
person for a link, after they have signed in to the issuer, and sign in again
bringing it.

**The token stays in the handler.** It is not a fact, a body, a log line, an
error message or part of a trace, whatever the trace settings.

```txcl
WHEN @irc.cmd == "LOGIN" && @irc.aud == "chat-app"
  EMIT @irc.res.action = "allow"
```

## Events

Every event runs `<stack>/_irc` with `@src == "irc"`, its facts under
`@irc.*`, and the connection's `@tcp.*` facts beside them. The stack answers
under `@irc.res.*`.

| `@irc.cmd` | Facts | Verdict | Without a verdict |
|---|---|---|---|
| `LOGIN` | `iss`, `sub`, `aud` (the audience it was accepted for), `nick`, `account`, `new` (true on the identity's first sign-in), `invited` (true when a first sign-in brings an open invitation link as `PASS`), and with it `by` (who made the link) and `via` (`room`, a room's link; `link`, an account's own); never the token | `action = "allow"`; `reason` is shown on a refusal; on refusing someone new, `need = "invitation"` says an invitation link would let them in (`FAIL AUTHENTICATE INVITATION_NEEDED :<reason>` before the `904`) | refused |
| `JOIN` | `channel`, `room` (whether a [room](#rooms) has the name), `account`, `nick`; of a room, also `private`, `member`, `invited`, `owner` (each true or false), `members` (its members, invitations and open links), and for someone not yet a member `rooms` (how many rooms they own or are in) | `action = "allow"`; `reason` is shown on a refusal (`474`) | refused (`474`) |
| `PRIVMSG`, `NOTICE` to a channel | `target` (the channel), `room`, `private` (true in a private room), `text`, `action` (true for `/me`), `account`, `nick` | `action = "deny"`, `reason` → `404`; `action = "shadow"` → [echoed to its sender only](#shadowing-a-message) | sent |
| `PRIVMSG`, `NOTICE` to a nick (a [direct message](#direct-messages)) | `target` (the recipient's account), `direct` (true), `first` (true on the pair's first message), `text`, `action`, `account`, `nick` | `action = "allow"`; `action = "deny"`, `reason` → `FAIL PRIVMSG MESSAGE_REFUSED`; `action = "shadow"` → [echoed to its sender only](#shadowing-a-message) | refused: `401 … :Direct messages are off` |
| `TOPIC` (a change) | `channel`, `topic` (empty to clear it), `room`, `private`, `owner` (whether the account owns the room), `account`, `nick` | `action = "allow"`; `reason` is shown on a refusal (`482`) | refused |
| `ROOM` with `verb = "CREATE"` (`ROOM CREATE <#name> <public\|private>`) | `channel` (the name), `kind` (`public` or `private`), `owned` (rooms the account owns), `rooms` (rooms it owns or is in), `account`, `nick` | `action = "allow"`; `reason` is shown on a refusal (`FAIL ROOM NOT_ALLOWED`) | refused |
| `ROOM` with `verb = "DELETE"` | `channel`, `owner`, `member` (whether the account owns or is in the room), `private`, `members`, `account`, `nick` | `action = "allow"`; `reason` is shown on a refusal | refused |
| `ROOM` with `verb = "LINK"` (`ROOM LINK <room>`, by a member: an invitation link) | `channel`, `room` (true), `private`, `owner`, `members` (members, invitations and open links), `links` (open links), `account`, `nick`; never the token | `action = "allow"`; `reason` is shown on a refusal (`FAIL ROOM NOT_ALLOWED`) | refused |
| `LINK` (`ROOM LINK` with no room: an account's own invitation link, asked only when a new one is made) | `account`, `nick`; never the token | `action = "allow"`; `reason` is shown on a refusal (`FAIL ROOM NOT_ALLOWED LINK *`) | refused |
| `ROOM` with `verb = "INTEREST"` (`ROOM INTEREST <kind>`: a client says its user would want a kind of room) | `kind` (lowercase), `account`, `nick` | `action = "allow"` → `NOTE ROOM INTEREST <kind> :<reason, or Noted>`; anything else → `FAIL ROOM NOT_COUNTED` | `FAIL ROOM NOT_COUNTED` |
| `INVITE` (to a room, by a member) | `channel`, `target` (the invitee's account), `room` (true), `private`, `owner`, `members`, `invited` (already invited), `account`, `nick` | `action = "allow"`; `reason` is shown on a refusal (`482`) | refused |
| `KICK` (from a room, by a member) | `channel`, `target`, `reason`, `room` (true), `private`, `owner`, `invited` (the target is only invited: the invitation is withdrawn), `account`, `nick` | `action = "allow"`; `reason` is shown on a refusal (`482`) | refused |
| `MODE` (a change to a room, by a member) | `channel`, `mode` (`+i`, `-i`, `+b` or `-b`), `target` (for a ban), `room` (true), `private`, `owner`, `account`, `nick` | `action = "allow"`; `reason` is shown on a refusal (`482`) | refused |
| `REDACT` ([deleting a message](#deleting-a-message)) | `channel`, `room`, `private`, `owner` (whether the account owns the room); or, of a direct message, `target` (the other account) and `direct` (true); and `author` (who wrote the message), `own` (whether that is the account asking), `age` (seconds since it was said), `account`, `nick`. Never the message's text | `action = "allow"`; `reason` is shown on a refusal (`FAIL REDACT REDACT_FORBIDDEN`) | refused |
| `REACT` ([reactions](#reactions), a `TAGMSG` with a reaction) | as `REDACT`'s, and `off` (true when it takes one back). Never the reaction or the message's text | `action = "allow"`; `reason` is shown on a refusal (`FAIL TAGMSG REACT_FORBIDDEN`) | refused |
| `UNFURL` ([link previews](#link-previews), after a `PRIVMSG` with links is sent) | `hosts` (the links' hosts, lowercase: never a path or a query), `target` (the channel, or the recipient's account), `account`, `nick`; of a channel `room`, `private` and `group`; of a direct message `direct` (true). Never the message's text | `action = "allow"`: the links are fetched | nothing is fetched |
| `UPLOAD` ([uploads](#uploads), an image to show in a chat) | as `REDACT`'s, of the channel or the other account (and `group`), with `type` (its media type) and `size` (bytes), `account`, `nick` | `action = "allow"` and `link`, what the upload's link begins with (`https://…/`, or `http://` to this machine); `reason` is shown on a refusal (`FAIL UPLOAD NOT_ALLOWED`) | refused |
| `SURFACE` ([sharing a screen](#sharing-a-screen), by a member of a room) | `verb` (`share` or `watch`), `channel`, `room` (true), `private`, `owner`, `target` (whose screen: the account itself to share), `account`, `nick` | `action = "allow"`; `reason` is shown on a refusal | refused |
| `QUIT` | `reason`, `account`, `nick` | none: it runs after the connection has gone | — |
| `NOTIFY` (see "Telling people", below) | `kind` (`direct`, `mention` or `group`), `target` (whom it's for), `on` (whether `target` has a connection anywhere on the network), `account` and `nick` (who wrote), `text` (as a person reads it: no formatting codes, a `/me` unwrapped), `action`, `msgid`, `at_ms` (when it was stored, Unix ms), `conv` (the conversation or channel's id), `read_key` (`target`'s read marker, in `irc.read`); for a direct message `first`, for a mention `channel`, `room` and `private`, for a group's line `channel`, `room`, `private` and `title` (what the group is called for `target`: its name, or the others in it) | none: it runs after the fact | — |

A JOIN of several channels is one run per channel. **A JOIN fails closed**,
like a sign-in: without `allow` it is refused, so a network has exactly the
channels its stack lets people into. A failed or timed-out run other than a
sign-in refuses that one command and keeps the connection: a JOIN or PRIVMSG
is answered `FAIL <cmd> TEMPORARILY_UNAVAILABLE`, and a NOTICE, which by IRC
convention gets no reply, is dropped.

```txcl
# One channel of the network's own (a refusal with a reason, then the allow).
WHEN @irc.cmd == "JOIN" && @irc.channel != "#lobby" && @irc.room != true
  EMIT @irc.res.action = "deny",
       @irc.res.reason = "this network has one channel, #lobby"
WHEN @irc.cmd == "JOIN" && @irc.channel == "#lobby"
  EMIT @irc.res.action = "allow"

# Direct messages between anyone signed in.
WHEN @irc.direct == true
  EMIT @irc.res.action = "allow"
```

Fan-out costs fuel beyond the run: about one per 20 deliveries, charged to the
sender's next event.

## What a client gets

- Commands: `CAP` (302), `AUTHENTICATE`, `NICK`, `USER`, `PING`/`PONG`,
  `JOIN`, `PART`, `PRIVMSG`, `NOTICE` (to a channel, or to a nick),
  `NAMES`, `TOPIC`, `CHATHISTORY LATEST` and `TARGETS`, `MARKREAD`,
  `REDACT` ([deleting a message](#deleting-a-message)),
  `TAGMSG` ([reactions](#reactions)),
  `ROOM`, `INVITE`, `KICK`, `MODE` and `LIST` ([rooms](#rooms)),
  `PEOPLE` ([stars, mutes and profiles](#stars-mutes-and-profiles)),
  `DEVICE` ([devices](#devices)), `QUIT`,
  and minimal `WHO`, `WHOIS` and `AWAY` replies. `ISUPPORT` says
  `ROOMS=public,private`, `PEOPLE`, `DEVICES` and
  `CLIENTTAGDENY=*,-draft/react,-draft/unreact,-draft/reply`, so a client
  can tell they are there before asking.
- **`ROOM INTEREST <kind>`** is a run and nothing else: no room is made. A
  stack that keeps who asked, as below, can count who would want a kind of
  room before anyone builds it. `ROOM` is not a standard IRC command; an
  unknown verb is refused (`FAIL ROOM INVALID_PARAMS`) without a run.

  ```txcl
  # Scope 100: one key per account, so asking twice counts once.
  WHEN @irc.cmd == "ROOM" && @irc.kind == "private"
    EXEC "txco://kv/cas"
    WITH key = &concat("interest.private.", @irc.account), value = true, into = "._interest"

  # Scope 200: say so, once it is kept.
  WHEN @irc.cmd == "ROOM" && exists ._interest
    EMIT @irc.res.action = "allow", @irc.res.reason = "Noted, thanks."
  ```
- **Topics.** Anyone in a channel can read its topic, and a client is sent it
  on joining. Changing it needs the stack's `allow`, as on a `+t` channel: a
  topic is shown to everyone who joins. A change is announced to the channel
  and kept until the next one (not subject to `--irc-history-ttl`); up to 390
  bytes (`TOPICLEN`).
- Capabilities: `sasl` (PLAIN), `server-time`, `message-tags`, `echo-message`,
  `batch`, `draft/chathistory`, `draft/read-marker`,
  `draft/message-redaction`, `account-tag`, `multi-prefix`,
  `thanks.computer/unfurl` ([link previews](#link-previews)), and
  `thanks.computer/upload` ([uploads](#uploads)).
- Every message carries a `msgid`, and `account` and `time` tags for clients
  that asked for them.
- **Presence follows the account, not the connection.** One account may be
  connected several times; others see it join a channel when its first
  connection does, and leave when its last one does. A second connection, or
  one dropping while another stays, shows them nothing.
- Names: a nick is 2–16 of `A-Z a-z 0-9 _ -`, starting with a letter; a
  channel is `#` and up to 49 of `A-Z a-z 0-9 _ . -`; case-insensitive (ASCII).
  Text must be UTF-8 without control characters, bar IRC's formatting codes.

## History

Each channel's messages go to a notebook in the chassis-reserved `_txc.irc`
namespace, which no rule can append to or delete, with the
`--irc-history-ttl` expiry. Members hear messages in log order, each once.
Topic changes go in the log too, so that they are heard in order with what is
said, but `CHATHISTORY` returns messages only.
`CHATHISTORY LATEST <channel> * <n>` (up to 100) answers in a `chathistory`
batch; `CHATHISTORY LATEST <channel> msgid=<id> <n>` or `timestamp=<t>`
returns what came after. `CHATHISTORY LATEST <nick> …` does the same for the
conversation with that account (below).

`CHATHISTORY TARGETS <timestamp> <timestamp> <n>` lists the channels the
connection is in, and its account's conversations, whose latest message
falls between the two times, each as `CHATHISTORY TARGETS <target> <time>`
in a `draft/chathistory-targets` batch. A client back after a while learns
from it who wrote while it was away.

**Read markers** (`draft/read-marker`). `MARKREAD <target> timestamp=<t>`
records the time of the last message the account has read in a channel it
is in, or in a conversation it has; `MARKREAD <target>` asks for it (`*` when
there is none). A marker only moves forward: an older time is answered with
the one that stands. When it moves, every connection of the account that
asked for read markers is told, on every node. A JOIN brings the channel's
marker before the end of its names. Markers are the tenant's, in KV
(`irc.read`, key `<account>.<id>`, value `{at, ms}`: `ms` is `at` in Unix
milliseconds, for rules), one write per move.

**Telling people.** After a direct message or a channel line is stored and
delivered, each account it was for is a `NOTIFY` run of its own, so the
stack can tell them another way, such as by email or a push to their phone.
A direct message is for its recipient. A channel line (a `PRIVMSG`, never a
`NOTICE`) is for each account it names the way a client marks a mention (the
nick as a whole word, in any case) that may read the channel: a room's
members, or, in one of the network's own channels, any account with a nick.
So nobody outside a private room learns of it. A line in a group of at most
10 people is for everyone else in it, as a direct message is (`kind` =
`group`); a bigger group's lines are a room's. A channel line starts at most 5 runs,
for those who aren't on first, then those who are, and a speaker naming
themselves none. Nothing waits for a
`NOTIFY` run, and what it says changes nothing.

Whom to tell, how and when is the stack's to decide:

- **`on`** is whether the account has a connection anywhere on the network
  as the run starts. Connected is not looking: a client left open on a desk
  is on. An op that should only reach people who are away gates on
  `@irc.on != true`.
- **Still unread later.** To tell someone only if they haven't read it in a
  while, an op can `txco://schedule` the run's facts (`schedule_in`). When
  it fires, it compares the marker at `read_key` (its `ms`, absent until one
  is set) with `at_ms`. Someone on usually needs a shorter wait than someone
  away.

```txcl
# Email only people who are away; the scheduled run checks the marker.
WHEN @irc.cmd == "NOTIFY" && @irc.on != true
  EXEC "txco://schedule"
  WITH idempotency_key = &concat("notify.", @irc.target, ".", @irc.msgid),
       schedule_in = 300,
       payload = &object("job", "notify", "target", @irc.target,
                         "read_key", @irc.read_key, "at_ms", @irc.at_ms)
```

## Shadowing a message

A stack can answer a `PRIVMSG` or `NOTICE` with `@irc.res.action = "shadow"`:
to its sender the message was sent, and nobody else ever has it. It is for a
stack's own rate limits, where a refusal would tell a flooder exactly how fast
it may go.

```txcl
# ._over was worked out in an earlier scope, from a counter in KV.
WHEN @irc.cmd in ["PRIVMSG", "NOTICE"] && ._over == true
  EMIT @irc.res.action = "shadow"
```

- **The sender is echoed**, on the connection that sent it, if it asked for
  `echo-message`: the same line any message of its own comes back as, with a
  time and a msgid.
- **Nothing is kept or sent on.** There is no log entry, so no history (the
  sender's own included, once it reconnects), no relay frame, and for a
  direct message no conversation: the pair still hasn't spoken. A flood that
  is shadowed fills no storage.
- **The msgid names nothing.** It is unlike a kept message's, so `REDACT` of
  it is `UNKNOWN_MSGID`.
- **The sender's other connections don't see it**, as they would a message
  that was sent.

## Deleting a message

`REDACT <target> <msgid>` (IRCv3 `draft/message-redaction`) deletes a
message from a channel or room the connection is in, or from its
conversation with a nick. **It needs the stack's allow**, so a network whose
stack says nothing about it has no deleting, and the stack decides who may:

```txcl
# Anyone their own messages; a room's owner anyone's in it.
WHEN @irc.cmd == "REDACT" && @irc.own == true
  EMIT @irc.res.action = "allow"
WHEN @irc.cmd == "REDACT" && @irc.room == true && @irc.owner == true
  EMIT @irc.res.action = "allow"
```

- **The text leaves the log.** The message's entry is rewritten where it
  stands as a tombstone: who wrote it and who deleted it, and nothing of
  what was said. From then on `CHATHISTORY` returns the message to nobody.
  The tombstone expires when the message would have. (Database backups and
  write-ahead logs keep the old row for as long as they keep anything.)
- **Everyone who was sent it is told**, on every node, in the log's order:
  `:<who deleted it> REDACT <target> <msgid>`, with the target the message
  had. The asker hears it too, and that is the answer to a `REDACT` that
  worked. A lost relay frame is read back from the log, as a message's is.
- **Only clients that asked for `draft/message-redaction` are told**, and
  only they may send `REDACT` (`421` otherwise). An older client keeps
  showing what it was sent until it reads history again.
- **History says so to a client that still has the line.** A deletion made
  within the entries a `CHATHISTORY LATEST` reads is sent in the batch as a
  `REDACT`, after where the message was, and doesn't count toward the limit.
  The message itself is not sent.
- **A msgid that names nothing the connection may read** gets one answer,
  `FAIL REDACT UNKNOWN_MSGID`, and no run: a msgid of another channel, of an
  earlier generation of the log, of something that isn't a message, or of a
  message said in a room before the account joined (whose deletion it isn't
  told of either). A channel the connection isn't in, a private room among
  them, is `FAIL REDACT INVALID_TARGET`.
- **Asking again is safe.** A `REDACT` of a message already deleted runs the
  stack again and is answered to the asker alone. A reason given with a
  `REDACT` is not kept or sent on.

## Reactions

A reaction is a `TAGMSG` to a channel or room the connection is in, or to
a nick, with IRCv3's client tags: `+draft/reply` names the message, and
`+draft/react` is the reaction. `+draft/unreact` (proposed alongside it)
takes one back. **It needs the stack's allow**:

```txcl
# Anyone, to anything they can see.
WHEN @irc.cmd == "REACT"
  EMIT @irc.res.action = "allow"
```

```
→ @+draft/reply=<msgid>;+draft/react=👍 TAGMSG #lobby
← @msgid=<its own>;time=…;+draft/reply=<msgid>;+draft/react=👍 :eve!eve@user/eve TAGMSG #lobby
```

- **The server keeps no tally.** Each reaction, and each taking back, is an
  entry of its own in the message's log, sent to everyone who was sent the
  message, on every node, in the log's order. A client keeps each account's
  latest for each reaction. Given, taken back and given again is three
  entries.
- **What a reaction is, is the clients'.** The server takes up to 32 bytes
  of UTF-8 with no space or control character in it (an emoji, with its
  joiners), and answers anything else `FAIL TAGMSG INVALID_REACTION`.
- **Only to a message**, not to a deleted one, nor to a reaction. A msgid
  that names nothing the connection may react to is `FAIL TAGMSG
  UNKNOWN_MSGID`, and no run, as for a `REDACT`; a channel it isn't in,
  `FAIL TAGMSG INVALID_TARGET`.
- **Only clients that asked for `message-tags` are told**, and only they may
  send a `TAGMSG` (`421` otherwise). The connection that reacted hears its
  own only with `echo-message`. Someone an account has muted isn't heard
  reacting either.
- **History plays them back.** A reaction within the entries a
  `CHATHISTORY LATEST` reads is sent in the batch, also when its message is
  older than the batch, and doesn't count toward the limit. Many reactions
  can leave a batch short of its limit, and a reaction counts as the
  conversation's latest activity in `TARGETS`.
- **Nothing else is passed on.** A `TAGMSG` with no reaction (a typing
  notice) is let go without an answer, and no other client tag is relayed.
- **Quiet.** A reaction starts no `NOTIFY` and no email.

## Link previews

When a `PRIVMSG` with links in it has been sent, the node that took it looks
at them, so people can see what a link is before they open it. Nothing waits
for this: the message is delivered first.

```txcl
# Previews everywhere.
WHEN @irc.cmd == "UNFURL"
  EMIT @irc.res.action = "allow"
```

- **One run a message, and only `allow` fetches.** The run is told the links'
  hosts and where the message was, never its text or a link's path or query,
  so a trace holds no more than that. A stack that says nothing about
  `UNFURL` has no previews.
- **Which links.** `http` and `https` ones, found as a client finds them: a
  link runs to the next space, and punctuation that more likely ends the
  sentence (`.,;:!?'*`), or a closing bracket the link didn't open, is left
  off. At most three different links a message, each up to 1,000 bytes; the
  `#fragment` is left off before anything is fetched.
- **The fetch** goes through the node's egress guard, as every op's does
  (no private, loopback or metadata addresses, checked again at each
  redirect and at connect time), with up to three redirects, ports 80 and 443,
  no cookies, five seconds, and the agent `txco-unfurl/<version>
  (+https://www.thanks.computer)`. A web page (`text/html`,
  `application/xhtml+xml`) is read up to 1 MiB and parsed up to the end of
  its `<head>`; anything else is its headers alone, and its body is not
  read. The fetch is outside any run, so neither the link nor its page is in
  a trace.
- **Once for the network.** A link's card is kept in the chassis's own KV
  for a day (a link that couldn't be read, ten minutes), so it is fetched
  once however often, and by whomever, it is posted; while one node fetches
  a link, the others wait for its card. A node fetches four links at a time,
  and thirty a minute for a network; past that a message gets no card.
- **A card is part of the message's history.** It is an entry in the
  message's own log, naming the message, delivered to everyone who was sent
  the message, on every node, after it. `CHATHISTORY LATEST` sends a card
  after its message when the message is in the batch, and doesn't count it
  toward the limit.
- **On the wire**, only to clients that asked for `thanks.computer/unfurl`:

  ```
  @time=…;thanks.computer/unfurl={"n":0,"url":"https://bit.ly/x1","final":"https://github.com/loremlabs/pause","status":200,"type":"text/html; charset=utf-8","size":412000,"title":"loremlabs/pause","desc":"…","site":"GitHub"} :irc.example UNFURL #lobby <msgid>
  ```

  The card is JSON in the tag: `n` (which of the message's links, from 0),
  `url` (as it was found, without its fragment), and when known `final`
  (where it ended up, if elsewhere), `status`, `type` (the `Content-Type`),
  `size` (the `Content-Length`, else the bytes read, `-1` unknown; with
  `more`, the page went on past 1 MiB), `title`, `desc`, `site`, `image`
  (`og:image`, resolved), and `err` when nothing more could be had
  (`http 404`, `timeout`, `refused`, `no such host`, `unreachable`, `too many
  redirects`, `unreadable`, `invalid`, `no type`). A page's words have
  control, format and bidirectional characters removed, whitespace
  collapsed, and are cut to 200 bytes (`title`), 300 (`desc`) and 80
  (`site`); `final` and `image` are `http` or `https` and up to 500 bytes.
  A card too long for a line's tags loses its `image`, then its `desc`, then
  its `title`. For a direct message the target is whoever the message was
  sent to, as for a `REDACT`. A client treats all of it as the page's say,
  not the network's.
- **A deleted message takes its cards with it.** `REDACT` rewrites them as
  tombstones that say nothing of the link, and a card for a message deleted
  while its link was fetched is never sent.
- **A link to an upload made here** ([uploads](#uploads)) is never fetched:
  its card is made from the upload, `type`, `size` and `until` (when its link
  stops, Unix seconds), with `status` 200, as long as the link lasts.

## Uploads

An image someone shows in a chat: the client puts it to a store, and says a
link to it in an ordinary `PRIVMSG`, which any client shows and anyone with
the link can open, until it runs out (`--irc-upload-ttl`, a day) or the
message is deleted. The bytes go from the client to the store and from the
store to whoever opens the link, never through the chat. Off unless
`--irc-uploads` names a store (`disk`, for a server on its own, or one a
build registers), and only for clients that asked for
`thanks.computer/upload`.

```txcl
# Uploads anywhere, with links on the chat's own host, which a web rule
# of the stack answers (below).
WHEN @irc.cmd == "UPLOAD"
  EMIT @irc.res.action = "allow", @irc.res.link = "https://chat.example/i/"
```

- **Asking for a place:** `UPLOAD <target> <ref> <type> <size>`. `target` is
  a channel the connection is in, or a nick; `ref` the client's name for the
  upload (`[A-Za-z0-9_-]{1,32}`), sent back; `type` `image/png`,
  `image/jpeg`, `image/gif` or `image/webp`, and nothing else, so nothing a
  browser opens as a page; `size` its bytes, up to `--irc-upload-max` (10
  MiB). An account may make `--irc-uploads-day` (50) a day and
  `--irc-upload-day-bytes` (200 MiB), counted in KV across the nodes.
- **The answer** carries where to put the bytes in its tag, the URL being
  longer than a line:

  ```
  @thanks.computer/upload=https://store…/put… :irc.example UPLOAD #lobby r1 https://chat.example/i/<token> <until>
  ```

  `PUT` the bytes there within ten minutes, with the `Content-Type` and
  length asked for; a store refuses any other. Then say the link. A refusal
  is `FAIL UPLOAD <code> <target> <ref> :why`, the code `TOO_LARGE`,
  `BAD_TYPE`, `LIMIT`, `NOT_ALLOWED`, `DISABLED` or `TEMPORARILY_UNAVAILABLE`.
- **The link** is the run's `link` and a token of 128 random bits. The chassis
  keeps the upload's record in its own KV, by the token's hash, until the link
  runs out. Opening it is the stack's web rule's, with `txco://upload/open`,
  which gives `url`, where the bytes are for five minutes, to redirect to, or
  `gone`:

  ```txcl
  WHEN @src == "http" && @web.req.url.path =~ /^\/i\/[a-z2-7]{26}$/
    EXEC "txco://upload/open" WITH path = @web.req.url.path, into = "._upload"
  ```

  The token is a credential: a URL whose path ends in one is logged and
  traced with it masked (`/i/<token>`), from the request's first record, and
  the op keeps the URL it gives out of every record after it.
- **Deleting the message deletes the upload**, when its author made it: a
  `REDACT` of a message with the link ends the link at once, and deletes
  the bytes. A link to someone else's upload, deleted, deletes nothing.

## Direct messages

`PRIVMSG <nick>` and `NOTICE <nick>` are direct messages between two
accounts. **They need the stack's allow**: a network whose stack says
nothing about them has none (`401 … :Direct messages are off on this
network`), so adding them is the stack's choice. A nick nobody holds is
`401 No such nick`, without a run; a message to yourself is `FAIL PRIVMSG
INVALID_TARGET`.

- Each pair of accounts has one conversation, with a log of its own beside
  the channels' (same namespace, same `--irc-history-ttl`). A message gets a
  `msgid` and is heard in log order, each once, as in a channel.
- It reaches every connection of the recipient, and the sender's other
  connections; the sending one only with `echo-message`. On the wire, the
  target is the recipient, for both of them.
- Someone not connected gets it from history: `CHATHISTORY TARGETS` names
  the sender, and `CHATHISTORY LATEST <nick>` reads the conversation. Only
  its two accounts can read it.
- Its text never reaches a trace: `@irc.text` is removed from every trace
  record, as mail content is, for channel messages too, and so are
  `@irc.topic` and `@irc.reason` (`--trace-no-scrub`, which `txco dev`
  turns on, keeps them). Rules still read them.
- `@irc.first` marks a pair's first message, so a stack can limit how many
  new conversations an account starts (`txco://kv/incr` with a TTL) without
  a KV command per message.
- Which conversations an account has is an index in KV (in the reserved
  `_txc.irc` namespace), written once per pair and read when the account
  connects to a node: never per message. An account may have up to 1,000.

## Stars, mutes and profiles

An account can star people ("I would like to encounter this person
again") and mute them ("I would rather not hear this person"). A person
is one or the other, or neither. Both are kept with the account, in KV
(`irc.people/<account>`), so all of its connections agree, on every node.
They are private: nobody else is told, and nothing counts them. `PEOPLE`
is not a standard IRC command.

| Sent | Answer |
|---|---|
| `PEOPLE LIST` | `PEOPLE STAR <nick>` and `PEOPLE MUTE <nick>` for each, then `PEOPLE LISTEND`. From then on, the connection hears every change. |
| `PEOPLE STAR <nick>`, `PEOPLE MUTE <nick>`, `PEOPLE CLEAR <nick>` | `PEOPLE <state> <nick>`, the person's state, to each connection of the account that has listed, on every node. A change that changes nothing is answered with the state as it stands. |

Refusals:
- `FAIL PEOPLE INVALID_PARAMS`, for what isn't a nick, or for yourself;
- `FAIL PEOPLE LIMIT_EXCEEDED`, past 1,000 people starred and muted in all.

Each `PEOPLE` costs a fuel unit.

**A mute is applied by the server,** so that every client, and a stack's email or push, keeps a muted person out without doing anything. For each of the account's connections:
- their messages, in channels and rooms and directly, aren't sent, live or as history;
- `CHATHISTORY TARGETS` leaves out their conversation;
- their room invitations aren't sent, and `ROOM LIST` leaves them out;
- no `NOTIFY` run is started for a message or a mention of theirs.

The muted person isn't told: their messages are logged as anyone's. After
`PEOPLE CLEAR`, history has them again. Stars change nothing on the server.

**A profile** is a line an account says of itself, and it is public: anyone signed in may read anyone's. `PEOPLE SETPROFILE :<text>` keeps yours, and nothing after `SETPROFILE` takes it away. `PEOPLE PROFILE <nick>` reads one. Both are answered with `PEOPLE PROFILE <nick> :<text>`, where the text is empty when there is none. A profile must be:
- what a message may be;
- at most 140 characters;
- with at most one link, which begins `https://`.

Otherwise the answer is `FAIL PEOPLE INVALID_PARAMS SETPROFILE`, saying why. Profiles are kept in KV (`irc.profile/<account>`), and are never in a run's facts or in the log.

## Devices

When the issuer names devices (a token's `device_id`, [signing
in](#signing-in)), an account can see its devices and remove one it has lost.
A removed device's connections end at once, on every node, sessions carried
on from another node included, and it can't sign in here again. With
`--irc-oidc-device-revoke-url`, the issuer is asked to end that device's
sign-in too, so that it gets no new tokens. `DEVICE` is not a standard IRC
command.

| Sent | Answer |
|---|---|
| `DEVICE HELLO <key> <platform>` | Nothing. What the device says of itself: a public key, as its client writes one (16 to 128 of base64url), and what it runs on (`mac`, `ios`, up to 16 of `a-z`, `0-9` and `-`). Once a connection, and only from one whose token names a device. |
| `DEVICE LIST` | `DEVICE ITEM <id> <platform> <key> <first> <last> [<removed> <by>]` for each device, the first seen first, then `DEVICE END`. `*` is a platform or key not said; times are Unix seconds; `by` is the device that removed it (`*`: a sign-in that named none). |
| `DEVICE REMOVE <id>` | A run with `@irc.cmd == "DEVICE"`, `@irc.verb == "REMOVE"`, `@irc.target` (the id) and `@irc.device` (the asker's own, when it has one); only `allow` removes. Then `DEVICE REMOVED <id> <by> <at>`. |

`DEVICE REMOVED <id> <by> <at>` is told to each of the account's connections
that has sent `HELLO`, `LIST` or `REMOVE`, on every node. The removed
device's own are told, then ended (`ERROR :Closing link: This device was
removed from your account`).

Refusals:
- `FAIL DEVICE OWN REMOVE <id>`: a connection can't remove its own device;
  signing out is its client's;
- `FAIL DEVICE UNKNOWN REMOVE <id>`, for a device the account hasn't had;
- `FAIL DEVICE NOT_ALLOWED REMOVE <id>`, without the stack's allow;
- `FAIL DEVICE NO_DEVICE HELLO`, from a sign-in that names no device;
- `FAIL DEVICE INVALID_PARAMS` and `FAIL DEVICE TEMPORARILY_UNAVAILABLE`.

Each `DEVICE` costs a fuel unit, besides `REMOVE`'s run.

A token that names no device signs in as before, and is no device: nothing
can remove it. An issuer that names devices should name them on every token,
refreshes included.

The devices are kept in KV (`devices.<account>`, in the chassis' own
namespace, which no rule can read or write): for each, its key and platform,
the issuer, audience and subject it signed in with (for revoking), when it
was first and last seen, and when it was removed and by which device. At most
100 devices are kept; past that, the least recently seen goes, one not
removed first.

**The revoke** is a `POST` to `--irc-oidc-device-revoke-url`, with
`Authorization: Bearer` and `--irc-oidc-device-revoke-secret`, and the body
`{"client_id": <the token's audience>, "sub": <its subject>, "device_id":
<the device>}`, answered `2xx`. It is asked only for a device that signed in
with an issuer at the URL's scheme and host, up to four times in about a
minute. Neither the secret nor any token is logged.

```txcl
# Anyone may remove one of their own devices.
WHEN @irc.cmd == "DEVICE" && @irc.verb == "REMOVE"
  EMIT @irc.res.action = "allow"
```

## Rooms

A room is a channel someone made, whose members the chassis keeps. Rooms
share one namespace with the network's own channels: a room's name is the
one its owner claimed, first come, first served. A room is **public**, which
anyone may join and `LIST` shows, or **private**, which only the people
invited may join. The chassis keeps the rooms, their members, invitations
and bans in the reserved `_txc.irc` namespace of the tenant's KV, which no
rule can read or write. The stack decides only who may do what, by runs
that each need `allow` (see [Events](#events)).

- **Names.** `#` and a letter or digit, then lowercase letters, digits,
  `-`, `_` and `.`, 40 characters at most (`#book-club`); names are
  case-insensitive. A name a room has, or one a channel has been spoken in
  (`#lobby`), can't be claimed. A stack keeps others for itself by refusing
  `ROOM CREATE` for them.
- **`ROOM CREATE <#name> <public|private>`** claims a name for a room owned
  by the account: `ROOM CREATED <name> <mode>`, or `FAIL ROOM NAME_TAKEN`.
  Its owner is its first member.
- **`JOIN <room>`**: into a public room, anyone not banned; into a private
  one, only someone invited (`473 … (+i)` otherwise). A banned account gets
  `474 … (+b)` and a full room `471 … (+l)`. Once in, the account is a
  member until it leaves or is removed, and a client rejoins its rooms as it
  connects.
- **`INVITE <nick> <room>`**, by a member, with the stack's allow, invites an
  account: `341`, and the invitee's connections, on every node, get
  `INVITE <nick> <room>`. Someone not connected sees it in `ROOM LIST`.
  `JOIN` accepts it, and **`ROOM DECLINE <room>`** drops it.
- **`ROOM LINK <room>`**, by a member, with the stack's allow, makes an
  invitation link: `ROOM LINK <room> <token> <expiry, Unix seconds>`. The
  token is 128 random bits in lowercase base32, said once, to that
  connection only. It is in no run's facts and no log, and the chassis keeps
  only its SHA-256. A link brings in anyone who has it, for 30 days unless
  revoked, and counts as one among the room's people while it is open. How many may be open is the
  stack's to say, from the run's `links`; past the chassis's failsafe it is
  `FAIL ROOM TOO_MANY_LINKS`.
- **`ROOM REDEEM <token>`**, by anyone signed in, takes a link: the account
  is invited as if by whoever made it (`INVITE` to its connections, then
  `ROOM REDEEMED <room> <who invited> <mode>`), and `JOIN` goes in. The link
  stays open for anyone else. A link that was revoked or has expired, or
  whose room was deleted, is `FAIL ROOM INVALID_LINK`, the same for each. A
  banned account gets `FAIL ROOM BANNED`; past the room's failsafe on people
  it is `FAIL ROOM ROOM_FULL`. Someone already in the room or invited (as a
  first sign-in that brought the link is) is told `ROOM REDEEMED`. It is not
  a run.
- **`ROOM REVOKE <room>`** closes the open links the account made, or, for
  the room's owner, all of them: `ROOM REVOKED <room> <how many>`. It is
  not a run. Deleting a room closes its links.
- **`ROOM LINK`**, with no room, is the account's own invitation link, to the
  network itself: `ROOM LINK * <token> <expiry>`. An account has one at a
  time, open to anyone who has it for 30 days; asked for again while it is
  open, it is the same link (so its token is kept, where only the chassis
  reads it), and only a new one is a `LINK` run. **`ROOM REDEEM`** of one
  takes nothing, and says whose it is: `ROOM REDEEMED * <who> link`, for the
  client to open their conversation. **`ROOM REVOKE`**, with no room, closes
  it: `ROOM REVOKED * <0 or 1>`; the next is another.
- **`ROOM LIST`** lists the account's rooms and invitations, one
  `ROOM LIST <name> <owner|member|invited> <owner, or who invited> <mode>`
  each, then `ROOM LISTEND`.
- **`LIST`** shows the network's channels the client is in, then the public
  rooms, with how many are in each and its topic. It never shows a private
  room.
- **`KICK <room> <nick> [:reason]`**, with the stack's allow, removes a
  member, on every node: everyone in the room hears one `KICK`. Removed from
  a private room, an account can't come back unless invited again; from a
  public one, it can, unless banned. Kicking someone only invited withdraws
  the invitation (`NOTE KICK INVITATION_WITHDRAWN`). The owner can't be
  removed, nor anyone by themselves.
- **`MODE <room> +i`** makes a room private, and **`-i`** public; **`+b
  <nick>`** bans an account, removing it if it is in the room, and **`-b
  <nick>`** lifts the ban. Each needs the stack's allow, and everyone in the
  room hears it as `MODE`. `MODE <room>` says `+int` for a private room and
  `+nt` for a public one, and `MODE <room> b` lists the bans.
- **`ROOM LEAVE <room>`** leaves for good (a `PART`, to the others); an
  owner can't. It is not a run.
- **`ROOM DELETE <room>`**, with the stack's allow, ends the room: each
  member is sent `KICK <room> <nick> :This room was deleted`, its history,
  topic, read markers and records go, and its name is free again.
- **History starts at joining**, in every room: a member reads what was said
  from when they joined (`CHATHISTORY LATEST`), not before, so making a
  private room public doesn't show its past. Removed and back, from the new
  join.
- **A private room's name is all anyone else can learn.** To someone who
  isn't a member, every command about what is in it (`NAMES`, `WHO`,
  `TOPIC`, `MODE`, `PRIVMSG`, `CHATHISTORY`, `INVITE`, `KICK`, `MARKREAD`,
  …) answers exactly as it does for a name nobody made, and runs nothing;
  `JOIN` is refused without a run. That the name is taken shows, at `JOIN`
  and `ROOM CREATE`, so a name shouldn't say what is secret.
- **A deleted room's name can be claimed again at once.** A node that missed
  the deletion can't write into the new room: every write to a room's log
  names the log's generation, which a deletion ends.
- **Limits are the stack's.** Its runs are told how many there are:
  `owned` and `rooms` at `ROOM CREATE`, `rooms` and `members` at a `JOIN`
  into a room, `members` at `INVITE`, and `members` and `links` at `ROOM
  LINK`. The chassis keeps only failsafes, far past any network's policy:
  1,000 rooms an account owns or is in (`CHANLIMIT` is 1,001, with the
  network's channel); 10,000 members, invitations and open links in a room,
  of which at most 1,000 open links; 2,000 bans in a room (`478` past it);
  1,000 pending invitations an account is shown, the newest; 1,000 public
  rooms in `LIST`.

```txcl
# Anyone may make a room, up to 10 of their own, but not one of the
# network's names; its owner invites, removes and bans people, makes up to
# 20 links at once, sets its topic and its mode; only the operator deletes
# rooms.
WHEN @irc.cmd == "ROOM" && @irc.verb == "CREATE" && @irc.owned < 10 && @irc.channel !~ /^#(lobby|help|ops)$/
  EMIT @irc.res.action = "allow"
WHEN @irc.cmd == "ROOM" && @irc.verb == "DELETE" && @irc.account == "operator"
  EMIT @irc.res.action = "allow"
WHEN @irc.cmd == "JOIN" && @irc.room == true
  EMIT @irc.res.action = "allow"
WHEN (@irc.cmd == "INVITE" || @irc.cmd == "KICK" || @irc.cmd == "MODE") && @irc.owner == true
  EMIT @irc.res.action = "allow"
WHEN @irc.cmd == "ROOM" && @irc.verb == "LINK" && @irc.owner == true && @irc.links < 20
  EMIT @irc.res.action = "allow"
WHEN @irc.cmd == "TOPIC" && @irc.room == true && @irc.owner == true
  EMIT @irc.res.action = "allow"
```

### Groups

A **group** is a private room with no name of its own and no owner. Everyone in it is equal.

- **`ROOM CREATE group <nick> [<nick>…]`** starts one, of the account and the people named. The reply is `ROOM CREATED <group> group`.
  - The chassis names it `#_` and 16 lowercase base32 letters. No room's name can have that form, so nobody can claim one.
  - Everyone named is a member at once, not invited. Their connections, on every node, are told with `INVITE <nick> <group>`.
  - Someone who has muted the account starting it is only invited, which they never see ([stars and mutes](#stars-mutes-and-profiles)).
  - It's the `ROOM CREATE` run, with `kind` = `group` and `people` (how many in all).
- **`JOIN <group>`** is answered as for any room, then `ROOM MEMBERS <group> :<nick> …`: everyone in it, online or not, for a client to name it by.
- **`INVITE <nick> <group>`**, by anyone in it, adds someone.
  - With the stack's allow (`group` = true, `owner` = false), they're a member at once and read from then on.
  - Everyone in the group hears it as `INVITE <nick> <group>` from whoever added them, as IRCv3's `invite-notify` has it.
  - By someone the nick has muted, it's only an invitation, which they never see.
- **`TOPIC <group>`** is its name. It's a run with `group` = true.
- **Every line** in a group of at most 10 people is a `NOTIFY` run for each of the others in it, with `kind` = `group` and `title`, what the group is called for them (see "Telling people" under [History](#history)). A bigger group's lines tell only those they name, as a room's do.
- **`ROOM LEAVE <group>`** is open to anyone in it. Everyone in it hears the `PART`, online or not, and the last one out deletes it.
- **No modes:** `MODE` changes are refused (`482`). Nobody can be removed but by themselves, since `KICK` needs an owner.
- **`ROOM LIST`** says `group` where it says a room's mode, and who added the account where it says the owner.

```txcl
# Anyone in a group adds people and names it.
WHEN @irc.cmd == "INVITE" && @irc.group == true && @irc.members < 50
  EMIT @irc.res.action = "allow"
WHEN @irc.cmd == "TOPIC" && @irc.room == true && @irc.group == true
  EMIT @irc.res.action = "allow"
```

## Sharing a screen

A member of a room can share a screen with it, and another member watch it.
The screen never goes through IRC, which
would run the stack for every frame, store it and trace it. IRC's part is
to say who may, since a connection here is already signed in and only it
can ask the tenant's rules:

```
SURFACE SHARE <room>           → SURFACE TICKET <room> share <nick> <token> <seconds>
SURFACE WATCH <room> <nick>    → SURFACE TICKET <room> watch <nick> <token> <seconds>
```

The account must be a member of the room, which must have a record (a
network channel such as `#lobby` has none); to watch, `<nick>` must be a
member who is sharing there. Then the stack is asked (`@irc.cmd ==
"SURFACE"`, above) and must answer `allow`: which rooms a screen may be
shared in is the stack's to say (`@irc.private`). A refusal is
`FAIL SURFACE <code> <verb> [<room>] :why`: `NOT_MEMBER`, `NO_SUCH_ROOM`,
`NOT_SHARING` (also for someone who isn't in the room: it doesn't say who
is), `NOT_ALLOWED`, `UNAVAILABLE` (nothing on this node relays screens).
`SURFACE` in ISUPPORT says the command is there.

The ticket is 128 random bits, kept only as its hash, good once and for a
minute, and names the room's generation, so one for a room since deleted
grants nothing in a room made again under its name. The client presents it
when it opens the WebSocket the frames go over, where
[`txco://surface/redeem`](./websocket.md#shared-screens) spends it;
membership is read again then. From there the grant is watched: the
moment its account is removed from the room, leaves it or is banned, or
the room is deleted, that end of the share is closed, on whichever node
holds it — told by the room's log, and by a re-read of the room's record
every 15 seconds in case the relay lost that.

A room's members are told as a share begins and as it ends, however it
ends, so that a client can say who there is to watch; and anyone in the
room can ask who is sharing now, as a client does on joining:

```
SURFACE SHARING <room> <nick>      to the room's members, as a share begins
SURFACE STOPPED <room> <nick>      … and as it ends
SURFACE LIST <room>            → SURFACE SHARING <room> <nick>, for each; then SURFACE END <room>
```

Between nodes the news rides the IRC relay, which may lose it: `LIST`
reads the directory of shares itself, and is what makes up for that. A
share that the same account replaces from another connection has not
stopped. `LIST` asks nothing of the stack: it says only who is sharing in
a room the account is already in.

## Several nodes

With `--irc-relay`, every node running the `irc` handler serves the same
networks: people on different nodes share channels, presence and history. The
nodes need a shared KV store (`--kvstore redis`) and a shared notebook store
(Postgres), as well as the relay; the handler refuses to start with a relay
and either store node-local.

- **What is said** is appended to the channel's log, which orders it, and
  relayed so that members on other nodes hear it at once. A frame the relay
  loses or delivers late only delays a message: a node reads the gap from the
  log, and after the relay reconnects it reads whatever came after the last
  message it delivered.
- **Direct messages** go the same way, through the conversation's log, to
  whichever nodes either account is connected to. A conversation that is new
  to a node starts from its first message, so one whose frames were all
  lost is read in full once the relay reconnects. A moved read marker is a
  frame too.
- **Presence** follows one rule: a node is the authority only for the
  connections attached to it. Each node keeps a snapshot of its connections
  per tenant in KV (in the reserved `_txc.irc` namespace) and relays each
  change to them. The other nodes derive who is where from those snapshots
  and changes, and a node's snapshot counts only while its lease (a KV key
  with a 30 s TTL, renewed every 10 s) is live. KV is written when presence
  changes, and for the lease, never per message.
- **A node that dies** says nothing. Its lease runs out, and within about 40
  s the other nodes see its people leave, unless they are already back
  through another node, in which case nobody sees them leave at all.
- **A node that stops** (SIGTERM) ends each connection with `ERROR :Server
  restarting`, spread over `--tcp-drain-timeout`, and says nothing more about
  them. A client that reconnects to another node before the lease runs out is
  never seen to leave.
- **Behind an edge that keeps the client's connection**
  ([tcp](tcp.md#an-edge-that-keeps-the-clients-connection)), a node that
  stops hands each session on instead, and the client never reconnects:
  another node carries it on, with the same account, capabilities and
  channels, from the exact message it had reached. The stack hears no QUIT,
  LOGIN or JOIN. A session that can't be handed on exactly is ended with
  `ERROR :Server restarting`, as above.
- **Evening out.** Such connections stay where they land, so after every
  node has restarted in turn they are all on one, and a node that joins
  takes none. A node that has held more than its share of a network (the
  connections over the nodes serving, give or take a tenth) for
  `--irc-rebalance-after` hands the excess on the same way, a few a second,
  while it goes on serving. It goes on listing each for a minute, until the
  node that took it has said so, and nobody sees anyone leave. `0` or `off`
  turns it off. Connections no edge keeps are never moved. Where one lands
  is the edge's upstream's choice, and a load balancer that doesn't count
  connections sends as many back as on: so for five seconds the node turns
  away a connection it has just handed on, and the edge tries again. After
  that it takes it back, if nowhere else would.
- **A node cut off** from KV, or stalled, for longer than its lease is counted
  dead by the others while it may still be serving: they see its people
  leave. When it renews its lease again it lists itself, rewrites its
  snapshots and asks the others to read them, and they see its people return.

The relay is a small interface (`irc.Relay`) open core defines and ships no
backend for: thanks-computer-service registers `nats`, one wildcard
subscription per node on `txco.irc.>`.

## Metrics

Each node reports, on its OpenTelemetry meter, counts and kinds only: never an
account, a channel, a tenant or what was said.

| Metric | What it counts |
| --- | --- |
| `chassis.irc.connections` | Connections open on the node |
| `chassis.irc.arrivals` | By `irc.how`: `signed_in`, or `carried_on` from another node |
| `chassis.irc.departures` | By `irc.how`: `quit`, `closed`, `ping_timeout`, `register_timeout`, `refused`, `send_queue_full`, `restart`, `device_removed`, `handed_on` |
| `chassis.irc.commands` | By `irc.command`; one not listed is `other` |
| `chassis.irc.lines_out`, `chassis.irc.bytes_out` | Written to clients |
| `chassis.irc.relay.frames`, `chassis.irc.relay.bytes` | By `irc.direction`; frames received also by `irc.kind` |
| `chassis.irc.relay.missed` | Times the relay said frames may have been lost |
| `chassis.irc.turned_away` | Sessions turned away while evening out |
| `chassis.irc.append.duration` | A log taking a line, in ms |
| `chassis.irc.snapshot.bytes` | A presence snapshot written |

A run's own timing is `chassis.events.response_time` with `txco.events.source`
`irc`.

See [`examples/irc-hello`](../../../examples/irc-hello/) for a stack to try it
with.
