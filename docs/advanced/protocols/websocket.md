# WebSocket — a live session in the browser

_The `websocket` personality turns a WebSocket connection into a chassis-owned
session: the upgrade is an ordinary web request a stack accepts, every message
the client sends is one bounded run, and the stack answers through
`txco://websocket/*` ops. The socket never enters processor execution; an idle
connection runs nothing._

Enable it with `websocket` in `--personalities` alongside `web` (`txco dev`
has it on). There is no listener of its own: sessions arrive through the web
head's Upgrade handoff.

## Upgrade → accept

A request carrying `Upgrade: websocket` runs through the stack's web ops like
any other, with two extra chassis-stamped facts:

| Envelope field | Meaning |
|---|---|
| `@websocket.upgrade` | `true` — this request asks to upgrade |
| `@websocket.session.id` | the id the session will have if accepted (`ws_…`, minted, unguessable) |
| `@websocket.subprotocols` | what the client offered in `Sec-WebSocket-Protocol`, if anything |

Nothing upgrades until a rule EXECs **`txco://websocket/accept`**. Which
paths become sessions, for whom, with which Origin policy — all of that is the
stack's WHEN clause:

```txcl
WHEN @websocket.upgrade == true
  && @web.req.url.path == "/chat"
  && ._sess.email != ""
  EXEC "txco://websocket/accept"
  WITH state.email = ._sess.email,
       events = &array("close")
```

| `accept` WITH | |
|---|---|
| `state` | an object (≤ 4 KiB) stamped verbatim on every message as `@websocket.session.state` — the already-resolved principal, a room, whatever the session should carry; null members are dropped |
| `origins` | host patterns allowed cross-origin (`&array("app.example")`); `"*"` disables the check. Default: same-host, or no `Origin` header (a non-browser client) |
| `subprotocols` | what the stack will speak, in preference order; the negotiated one is `@websocket.session.subprotocol` |
| `subprotocol_required` | `true` refuses the upgrade (400) when the client offers none of them |
| `events` | extra runs beyond messages: `&array("close")` |
| `idle_timeout` | per-session, up to `--websocket-max-idle-timeout` |
| `max_message_bytes` | per-session, up to `--websocket-max-message-bytes` |
| `into` | output key, default `_websocket` |

Output: `_websocket.accepted = true`, `_websocket.session.id`. When the run
ends the chassis completes the handshake (`101`). An upgrade request with no
accept renders as ordinary HTTP — the stack's `401`/`404`/`426`, or the default
projection — so a refused upgrade is a normal HTTP error response, never a
half-open socket. The chassis refuses on its own only for the connection caps
and drain (`503` + `Retry-After`) and for a bad handshake or Origin (`400`/`403`).

A stack may accept one path, several, a regex, or all; every session of a
stack enters the same `<stack>/_websocket/0`, and the accepting path
(`@websocket.req.path`) plus the accept-time `state` are how the `_websocket`
ops tell endpoints apart.

## Message → envelope

Each complete inbound message (fragments are reassembled) is **one run** of
`<stack>/_websocket/0`, strictly in order per session — the next message
waits for this run to finish, so per-session state never races. The route is
pre-stamped, so the boot pipeline promotes it straight to the sub-stack.

| Envelope field | From |
|---|---|
| `@src` | `websocket` |
| `@websocket.phase` | `message`, or `close` for the opt-in close run |
| `@websocket.session.{id, stack, subprotocol, connected_at, seq}` | the session; `seq` counts its runs |
| `@websocket.session.state` | the accept op's `state`, verbatim |
| `@websocket.req.{host, path, origin, user_agent}` | the upgrade request, snapshotted |
| `@websocket.msg.type` | `text` or `binary` |
| `@websocket.msg.text` / `@websocket.msg.data` | the payload — text inline, binary base64 (`data`) |
| `@websocket.msg.bytes` | payload size |
| `@websocket.close.{code, reason, initiated_by}` | close runs only; `initiated_by` is `client`, `stack`, or `chassis` |
| `@websocket.tenant` | tenant slug |
| `@client.ip` | the client's address: the socket peer, or behind [`--web-trusted-proxies`](../serve.md#behind-a-reverse-proxy-whose-address-is-it) the client the proxies recorded — never a header the client chose |

```json
{
  "_ts": "2026-09-04T12:00:00Z",
  "_txc": {
    "src": "websocket",
    "rid": "CcAvW7aoT26xqmjgGVZbw",
    "client": { "ip": "203.0.113.7" },
    "route": { "tenant": "acme", "stack": "counter/_websocket", "to": "counter/_websocket/0",
               "ingress": "host:counter.local.thanks.computer", "hostname_verified": true },
    "websocket": {
      "tenant": "acme",
      "phase": "message",
      "session": { "id": "ws_01K4BZ…", "stack": "counter", "subprotocol": "",
                   "connected_at": "2026-09-04T11:59:00Z", "seq": 3,
                   "state": { "email": "a@b.c" } },
      "req": { "host": "counter.local.thanks.computer", "path": "/ws",
               "origin": "https://counter.local.thanks.computer", "user_agent": "Mozilla/5.0 …" },
      "msg": { "type": "text", "text": "{\"type\":\"increment\"}", "bytes": 20 }
    }
  }
}
```

Every `@websocket.*` fact is chassis-stamped and read-only for rules; a stack
may `EMIT @delete = &array("@websocket.msg.text")` (or `.data`) once it has
consumed a large payload, so it stays out of the trace and any continuation.
Parse text with the ordinary builtins: `EMIT .msg = &json(@websocket.msg.text)`.

**KV namespace:** these runs' stack is `<stack>/_websocket`, and `txco://kv/*`
defaults to the **app stack's** namespace (`<stack>`) — a `_`-nested inlet
sub-stack shares its app's state, the same rule `<stack>/_mail` follows — so a
web request and a session see the same keys. `WITH namespace` still overrides.

## Stack → client

A stack talks back with ops — there is no `@websocket.res`. Ops work mid-run
(stream a long answer as several frames), from other runs (a cron pushes to
a session id it stored in KV), and after a continuation resumes.

| Op | WITH | Output |
|---|---|---|
| `txco://websocket/send` | `session_id`; `text` (a string as-is, any other value as JSON text) **or** `data` (base64 → binary frame) | `_websocket.sent.{session_id, bytes, type}` |
| `txco://websocket/reply` | as `send` without `session_id` — the session this envelope came from; only inside a websocket run (or its resumed continuation) | same |
| `txco://websocket/close` | `session_id` (implicit inside a session run), `code` (default 1000; 1000, 1001, 1003, 1007–1011, 3000–4999), `reason` (≤ 123 bytes) | `_websocket.closed.{session_id, code}` |

```txcl
WHEN .msg.type == "increment"
  EXEC "txco://websocket/reply"
  WITH text.count = ._kv          # sent as {"count": 42}
```

Errors land at `<into>.error.{code, message}` and the run continues:
`txco_websocket_session_not_found` (no live session with that id for this
tenant on this node — a closed session, a wrong id, or another tenant's; the
three are indistinguishable), `_session_closed`, `_write_timeout` (the client
did not read within `--websocket-write-timeout`; the session was closed),
`_message_too_large`, `_not_session_run` (`reply` outside a session run),
`_not_upgrade` (`accept` outside an upgrade run), `_invalid_close_code`,
`_bad_argument`, `_state_too_large`, `_disabled` (the personality is off on
this node — every op is registered regardless, so a stack can branch).

A WITH path that resolves to nothing arrives as `null`: `text = .missing` is
`txco_websocket_bad_argument`, never an empty frame.

Sending to a closed session errors; nothing reconnects on the stack's behalf.
A reconnecting client is a new session with a new id — continuity across
reconnects is the application's, through the authenticated identity in
`state` or a key the client presents (doc: "WebSocket is live transport;
durability is the continuation store / pub-sub").

## Limits and timeouts

| Flag | Default | |
|---|---|---|
| `--websocket-max-conns` | 8192 | open sessions per node; past it an upgrade is `503` + `Retry-After`. A memory guard (an idle session is ~50 KB and no processor time), not a throughput limit; keep it under the process's file-descriptor limit and any front proxy's connection cap |
| `--websocket-max-conns-per-tenant` | 2048 | per tenant per node, same refusal; stops one tenant taking a node's whole budget |
| `--websocket-max-message-bytes` | 256 KiB | one complete message, in or out; a larger inbound one closes the session with `1009` |
| `--websocket-inbound-queue` | 16 | messages waiting behind the running one; a full queue closes with `1013` rather than growing memory |
| `--websocket-run-timeout` | 60s | the run one message makes; a late result is discarded, the session stays |
| `--websocket-idle-timeout` | 5m | no application message either way → `1000 idle timeout` (ping/pong does not count); per-session up to `--websocket-max-idle-timeout` (1h) |
| `--websocket-ping-interval` | 25s | chassis liveness pings; a missing pong closes with `1011`. Under fly-proxy's ~60s HTTP idle on the Flycast hop |
| `--websocket-write-timeout` | 10s | one `send`/`reply` write; a peer that will not read is closed (`1011`) — messages are never silently dropped |
| `--websocket-drain-timeout` | 5s | shutdown: every session gets `1001 going away`; this bounds the wait |
| `--websocket-relay` | (none) | cross-node delivery: names a registered relay backend (the hosted build: `nats`); needs a shared `--kvstore` (redis), where the chassis records which node owns each session. Empty = a session is reachable only on its own node |

**Admission** runs per message like any run (the `_sys` → tenant pin fires
once per run): a `429` (rate limit, concurrency) drops that message and keeps
the socket; `402`/`403` close with `1008`; `503` closes with `1013`. A
suspended tenant's upgrade request is denied before its accept op can run.

**Backpressure, as built:** inbound is the bounded queue above; outbound is
one bounded write per `send` — the library serializes concurrent writers, so
a slow client stalls senders for at most the write timeout, then loses the
session. No outbound queue in v1, by choice: correctness over silent drops
with far less machinery.

**Fuel:** connection lifetime is not processor lifetime. An open, idle socket
meters nothing; each message run meters as a run, each op as an op; ping/pong
never reaches a stack. Outbound bytes are not metered separately in v1.

**Continuations:** a message run that suspends is "finished" from the
session's point of view; when it resumes (on whichever node the callback or
poll landed), `txco://websocket/reply` still reaches the session (the resume
re-pins the source, and with `--websocket-relay` the socket's node is found
through the directory), and `send` with `session_id = @websocket.session.id`
is the belt-and-braces spelling.

**Streaming:** `@web.res.body` written from a websocket run is drained and
ignored — the socket is the transport; use `reply`, as many times as needed.

## Attached transports (a PTY or a service on a session)

A session can bind a **live resource in a workspace** to itself and stop
running the stack per frame. Two kinds exist. `workspace://<name>/attach`,
run inside a message, hands the socket a real pseudo-terminal (see
[workspaces](../../workspaces.md#attach--an-interactive-terminal) and
[`examples/workspace-terminal`](../../../examples/workspace-terminal)).
`workspace://<name>/connect` hands it a service the workspace is already
running — named from a chassis-owned table, never addressed by port — such
as its VNC display (see
[workspaces](../../workspaces.md#connect--a-workspace-local-service-on-a-session)
and [`examples/workspace-connect`](../../../examples/workspace-connect)).
The personality cannot tell the two apart: the binding lives in its own
registry rather than in the message path, and everything below applies to
both.

The model is the chassis's own: the stack evaluates the upgrade and the
attach message with everything it normally has and **grants** the binding,
once. From then on the bytes flow over the capability it granted — the same
way possession of a continuation's rcid is authorization, and the stack does
not re-run to move each byte. An attachment is a *granted capability, not a
bypass*.

**Framing.** The chassis sends one `{"type":"attached"}` status frame the
moment the binding is live, before any resource byte — a client that does
not greet first (VNC is the exception) waits for it before sending. After
it, the reader routes frames straight to the binding instead of the
per-message queue:

| Direction | Binary frame | Text frame |
|---|---|---|
| client → process | stdin bytes, verbatim | control: `{"type":"resize","cols","rows"}`, `{"type":"signal","signal":"INT"}`, `{"type":"detach"}` |
| process → client | stdout bytes (a TTY merges stderr in) | status: `{"type":"attached"}` (once, first), `{"type":"exit","code":N}`, `{"type":"expired"}`, `{"type":"error","error":"…"}` |

Keeping terminal traffic as bytes avoids both base64 and UTF-8 boundary
problems. Unknown control types get one error frame and the session stays —
as do `resize` and `signal` on a service binding, which has nothing to
resize or signal.

**Lifecycle.** The socket closing (tab closed, idle, write timeout) cancels
the process, exactly as a timeout does. The process exiting flushes the last
output, sends `exit`, and closes `1000`. `{"type":"detach"}` cancels the
process and the lease and returns the socket to ordinary per-message runs.
`max_duration` sends `expired` then `exit`. A service closing its end of a
`connect` binding reads as a process exit with code 0. Both directions count
as activity, so the idle timeout never fires on a live terminal —
`max_duration`, not idle, is what bounds it.

**Flow control** copies streaming's shape: the pump does a bounded, blocking
write per read whose deadline is `--websocket-write-timeout`, so a client
too slow to drain is closed rather than buffered without limit. No credit
protocol.

**Around the binding's edges.** A frame the client sends right behind the
message that binds, before it has seen `attached`, is the resource's, as
it would have been a moment later: it never becomes a run of the stack.
When a binding ends for any reason but a detach, the session stays
attached until its socket has closed, so a frame still on its way in is
dropped, not run. And a binding that something other than its session
ends (an expiry, the resource's owner) is closed between writes, never
during one: the client gets the exit frame and a `1000`, not a `1011`.

**Node affinity.** The session runs on the node holding the socket, and the
lease records that node id. `txco://websocket/send` to an attached session
is refused with `txco_websocket_attached` (cross-node too) rather than
racing the pump. Persistence, scrollback and reattach are the workspace's
job (run `tmux new -A -s main`), never the chassis's. Secrets are refused on
an attach: an interactive user can type a value back out.

## Shared screens

`txco://surface/redeem` and `txco://surface/attach` make a session one
end of a **share**: one session publishes frames and others, each granted
it, receive them. It is the attached-transport model with many receivers:
the grant is made once, in runs of the stack, and after it the frames
move through a hub (`chassis/surface`) with no run, nothing stored and
nothing traced. The hub never looks inside a frame.

Who may publish or watch is the IRC personality's to say: a member of a
room, allowed by the tenant's rules, is given a one-use ticket there
([`SURFACE`](./irc.md#sharing-a-screen)). Without that personality on the
node both ops refuse (`txco_surface_disabled`).

```txcl
# the stack's web rules: the ticket is the upgrade's Authorization header
WHEN @websocket.upgrade == true && @web.req.url.path == "/surface"
  EXEC "txco://surface/redeem"
  WITH ticket = @web.req.headers.Authorization.0, into = "._surface"

# a later scope: take only a connection whose ticket granted something
WHEN @websocket.upgrade == true && ._surface.granted == true
  EXEC "txco://websocket/accept"

# <stack>/_websocket: the first message binds the session
WHEN @websocket.phase == "message"
  EXEC "txco://surface/attach"
```

| Op | Where | Returns (at `into`, default `_surface`) |
|---|---|---|
| `txco://surface/redeem` WITH `ticket` (the token, or `Bearer <token>`) | the upgrade request's run | `granted`, `verb` (`share` or `watch`), `room`, `account`, `of` (whose screen, to watch). The ticket is spent, and what it granted is held for that session id for 30 seconds |
| `txco://surface/attach` (no arguments) | the session's first message run | `attached`, `verb`, `room`, `account`, `of`. The session is bound, and no later message makes a run |

Two steps because the upgrade's run has the headers and only a message
run can bind. The ticket travels in a header, whose value no trace keeps,
and as a WITH value, which no trace records; `attach` takes nothing from
the client or the stack. Errors land at `<into>.error.{code, message}`:
`txco_surface_refused` (a ticket that grants nothing, whatever was wrong
with it), `_not_upgrade`, `_not_session_run`, `_no_grant`,
`_already_attached`, `_not_sharing`, `_full`, `_too_many`, `_busy`,
`_disabled`.

**Frames.** The chassis says `{"type":"attached"}` first, as for any
attachment. Then:

| Direction | Binary frame | Text frame |
|---|---|---|
| publisher → chassis | one frame for the watchers, passed on as it is (≤ 256 KiB) | `{"type":"hb"}`, which only counts as activity |
| chassis → publisher | — | `{"type":"watchers","nicks":[…]}` first and on every change; `{"type":"keyframe"}` when a watcher needs a whole frame (at most one a second) |
| watcher → chassis | dropped | `{"type":"keyframe"}` (it missed a frame), `{"type":"hb"}` |
| chassis → watcher | the publisher's frames, in order | `{"type":"resync"}`: it fell behind, and what was queued for it was dropped |

Either end closes with `{"type":"exit","code":0,"reason":…}` and `1000`:
`ended` (the publisher stopped), `kicked` (no longer in the room),
`replaced` (the account started another share to the room), `lost` (the
publisher's node went away), `full`, `too fast`, `frame too large`,
`bad frame`, `upgrade`, `allowance` (the account has published as much
as it may today).

**Nobody waits for a watcher.** Each has a queue of 20 frames or 1 MiB;
past it the queue is dropped and the watcher told to resync. A publisher
may send 256 KiB a second on average (1 MiB at once), and a share has at
most 128 watchers. A publisher is told who is watching, so it can send
nothing while nobody is.

**What one account may do** is counted on each node, in memory:

| Limit | Default | Flag |
|---|---|---|
| Tickets asked for (`SURFACE SHARE`, `WATCH`, `LIST`) | 60 in 5 minutes; then `FAIL SURFACE TOO_MANY` | `--surface-asks` |
| Connections watching one share | 2; one more ends the oldest as `replaced` | `--surface-watch-conns` |
| Screens shared at once, with rooms and with itself together | 64; one more is refused by `txco://surface/attach` as `txco_surface_too_many` | `--surface-shares` |
| Bytes published in a day (UTC), over all its shares | 1 GiB; then the share ends as `allowance`, and `SURFACE SHARE` answers `FAIL SURFACE ALLOWANCE` | `--surface-day-bytes` |

**A grant runs out.** It lasts `--surface-max-age` (8 hours), and then
ends as something to ask for again: the share to its publisher as
`ended`, a watcher's part as `lost`. A client answers either by asking
for a ticket, so a grant can outlive what it was given for (a sign-in, a
rule) by no more than that. A `Grants` ends a grant the same way, with
`surface.ReasonRenew`, when the answer might now be different: the IRC
personality does when a room is made public or private, and the tenant's
rules then decide at the next ask.

**Sealed shares.** A publisher whose first text frame is
`{"type":"hello","v":2}` sends frames only it and its watchers can open,
and the hub (`chassis/surface/sealed.go`) carries the key between them
without being able to read it:

| Direction | Text frame |
|---|---|
| watcher → chassis | `{"type":"hello","v":2,"suite":1,"key":"…"}`: its public key, kept as it came, at most 1,024 bytes as JSON. The first hello of a connection is the one that counts |
| chassis → publisher | `watchers` gains `"who":[{"id","nick","suite","key"}]`, one entry for each watcher that said hello, and `"rate"`, `"burst"`: the bytes a second and at once it may send |
| publisher → chassis | `{"type":"key","to":"<id>","box":"…"}`: the share's key sealed for that watcher |
| chassis → watcher | `{"type":"key","box":"…"}`, to that watcher alone. It may come again, the same, after a resync |

A sealed frame begins with two bytes the publisher leaves readable, and
the hub reads nothing else of it:

```
byte 0   2
byte 1   kind bits: 0x01 full screen | 0x02 its first part | 0x04 its last | 0x08 for everyone
```

- A frame with no bits is a **change**, and goes to watchers that are
  following: those sent every frame since a full screen.
- A **full screen** goes to watchers that are waiting, and to no others:
  one that has just been given its box, one that fell behind, one that
  asked. Its last part makes them followers. One marked for everyone (a
  share's first, or a new size) goes to all.
- A watcher is sent nothing before its box, so a client that never says
  hello is sent no frame. After 10 seconds it is sent one byte, `0x02`,
  which an older client answers by saying it needs upgrading, and its
  part is ended with `upgrade`.
- **A watcher that falls behind** waits for its next full screen: 1 s,
  then 2, 4, 8 and 16 s if it keeps falling behind, by account, until it
  has kept up for 30 s. The hub asks the publisher for a full screen when
  a waiting watcher is due one, at most once a second, and again after
  3 s if none comes.
- A share is sealed or it isn't: a publisher that sends the other kind
  of frame, or a kind there isn't, is ended with `bad frame`.

What is sealed, how, and what that does and doesn't protect is the
client's to say.

**In one of the network's channels**
(`chassis/server/personality/irc/surface_chan.go`). A channel that is no
room, which anyone the tenant's rules let in may join, can have screens
shared in it too. It is asked for and told as a room's is, by the
channel's name (`SURFACE SHARE #lobby`, `WATCH #lobby <nick>`,
`LIST #lobby`), by a connection that has joined the channel.

- The rules are asked with `room` false and `sharers`, how many others
  are sharing there now, so they say which channels, and how many at
  once. A set of rules that allows `SURFACE` only where `room` is true
  refuses it.
- A channel has no record of who is in it. So whoever may join it may
  share and watch there for as long as a grant lasts, nobody is removed
  from it, and leaving it ends nothing.
- The ticket names the room `+` and the channel's folded name, which no
  room can be called, so the hub carries it as any other.
- Who is sharing there is kept in a record of its own
  (`surface-chan.<channel>`), since there is no list of members to ask
  about one by one. It is a hint: `LIST`, and the count the rules are
  told, ask the hub about each name in it, and drop those that are gone.

**With yourself** (`--surface-self`, off by default;
`chassis/server/personality/irc/surface_self.go`). An account may share
a screen with its own other connections and nobody else. It is asked for
over IRC like a room's share, with `@` where the room would be and an id
the client made for that screen (two runs of 16 hex digits):

| Asked | Answered, to that account's connections only |
|---|---|
| `SURFACE SHARE @ <id>` | `SURFACE TICKET @ share <id> <token> <seconds>`, then `SURFACE SHARING @ <id>` once it is up |
| `SURFACE WATCH @ <id>` | `SURFACE TICKET @ watch <id> <token> <seconds>`, or `FAIL SURFACE NOT_SHARING WATCH @ <id>` |
| `SURFACE LIST @` | `SURFACE SHARING @ <id>` for each one up, each followed by its cards, then `SURFACE END @` |
| `SURFACE CARD @ <id> <machine> <card>` | the same line |

- A card is what a client says of one of its screens to the account's
  other machines: up to 400 characters of base64url, sealed by the
  client for the machine named (16 hex digits), which the server
  carries and never reads. No rules are run for one, and a connection
  may send 16 at once and 2 a second after.
  - For a screen the account is sharing, it is kept beside the share,
    for at most 8 machines, told again by `LIST`, and dropped when the
    share ends. The same card again is told to nobody.
  - For an id the account isn't sharing, it is passed on to the
    account's connections, on every node, and not kept: a client whose
    screen isn't shared can still tell the account's other machines how
    its program is. `LIST` never has it.
- The ticket names the room `@<id>`, which no room can be called. The
  hub hashes a room's name and never reads it, so it carries the share
  as any other, and one account may have several at once.
- Only the same account is given a ticket to watch, and there is no
  member to be removed, so nothing ends the grant but its time
  (`--surface-max-age`), when it is asked for again.
- The tenant's rules are asked with `self` true, `room` false and no
  `private`, so rules that allow screens in private rooms and deny the
  rest deny this until they say otherwise.
- This proves a connection is signed in as the account, and nothing
  about which of its machines it is. Which connections are given the
  screen's key is decided by the one sharing, from keys the server never
  holds.

**Typing** (`--surface-input`, off by default; `chassis/surface/hand.go`).
The publisher of a sealed share may hand its keyboard to one watcher.
What that watcher types goes to the publisher, and the publisher's notes
go back to one watcher, both sealed between the two: the hub passes them
unread, and decides only how much there may be. With the flag off every
frame type here is refused as unknown, and `watchers` doesn't say
`"input":true`.

| Direction | Text frame |
|---|---|
| chassis → publisher | `watchers` gains `"input":true`: it may hand its keyboard over |
| publisher → chassis | `{"type":"open","to":"<id>"}`: the one watcher it will hear from; with no `to`, nobody |
| publisher → chassis | `{"type":"open","to":"<id>","hands":true}`: the same, and a `hand` from any watcher is passed on, not only that one's. For a share whose watchers may each ask for the keyboard unprompted. An `input` is still passed on only from the one named |
| watcher → chassis | `{"type":"input","data":"…"}`: what it typed. `{"type":"hand","data":"…"}`: its word about the handover (taking it, giving it back) |
| chassis → publisher | `{"type":"input","from":"<id>","data":"…"}` and `{"type":"hand","from":"<id>","data":"…"}`, each kind in the order sent, a `hand` before any `input` that is waiting |
| publisher → chassis | `{"type":"note","to":"<id>","data":"…"}` |
| chassis → watcher | `{"type":"note","data":"…"}`, to that watcher alone |

- Only what the watcher named by `open` sends is passed on. What anyone
  else sends is dropped on the publisher's node, and so is what waited
  from the one named before, when another is named.
- A watcher is heard only once it has its box.
- `data` is at most 2,048 characters for `input` and `note`, 256 for
  `hand`: more is refused.
- **Allowances**, counted in characters of `data` as received. `input`:
  4,096 a second and 16,384 at once, for each watcher's connection.
  `hand`: 4 frames a second, apart from `input`, so that typing never
  holds back the word that ends it. `note`: 64 frames a second and 128
  at once, for the share. Past an allowance a frame is dropped, with no
  word: nothing is kept to send later or sent twice, and it is for the
  two ends to notice (they number what they send).
- 32 `input` frames and 4 `hand` frames may wait for a publisher that
  isn't reading. More are dropped. A `note` for a watcher whose queue is
  full is dropped.
- Between nodes these are three more kinds of the relay's message, which
  carries any kind. A node that doesn't know them drops them.

**Drops** (`--surface-drops`, off by default; `chassis/surface/drop.go`).
With typing on, the watcher typing may give the publisher's program a
file, as one pastes an image or drops a file on a terminal. The bytes go
beside the share, to a store that keeps them for minutes; the publisher
asks for a place for them, passes the URL to put them to on to that
watcher in a `note`, and keeps the URL to fetch them from. The watcher
seals the bytes with a key that reaches the publisher alone, inside an
`input`: the hub and the store see only a size.

| Direction | Text frame |
|---|---|
| chassis → publisher | `watchers` gains `"drops":<bytes>`: it may ask for places, each of at most that many bytes |
| publisher → chassis | `{"type":"slot","to":"<id>","size":<n>,"ref":"…"}`: a place for n bytes, for the watcher named by `open` |
| chassis → publisher | `{"type":"slot","ref":"…","id":"…","put":"<url>","get":"<url>","for":<seconds>}`, or `{"type":"slot","ref":"…","error":"…"}` |
| publisher → chassis | `{"type":"dropped","id":"…"}`: it has the drop, which is deleted |

- The bytes are PUT to `put`, with their length, which must be the size
  asked for, and fetched with a GET of `get`. Both last `for` seconds
  (600). A drop not said to be dropped is deleted when they run out, and
  when the share ends.
- `error` is `off` (nobody named by `open`), `not typing` (`to` isn't the
  one named), `too large`, `too many` (the share has 4 drops not yet
  dropped), `allowance` (the account's drops or bytes for the day are
  spent) or `failed` (the store made no place).
- **Limits:** a drop is at most `--surface-drop-max` bytes (20 MiB); an
  account may ask for `--surface-drops-day` (100) of them a day and
  `--surface-drop-day-bytes` (500 MiB) of them, by this node's count.
  A refused ask isn't counted.
- `--surface-drops=disk` keeps them on the node's own disk, under
  `--surface-drops-dir`, and its web head takes and serves them at
  `/_txc/drop/<token>` on `--signed-url-base`: for a server on its own.
  Otherwise the flag names a registered `DropStore` backend.
- Only the publisher asks, so nothing about a drop crosses between nodes.

**Usage.** A bound session writes a billable usage event a minute, and
one as it ends, with `src = "surface"`, `stack = <app>/surface/<verb>`
and the bytes it moved, priced per MiB as a TCP stream's are. One that
moved nothing writes none.

**Metrics.** Each node reports, on its OpenTelemetry meter, counts and
sizes only: never an account, a room or a tenant
(`chassis/surface/metrics.go`).

| Metric | What it counts |
|---|---|
| `chassis.surface.shares` | Shares published from the node, now |
| `chassis.surface.mirrors` | Shares published on another node and watched on this one, now |
| `chassis.surface.watchers` | Connections watching a share on the node, now |
| `chassis.surface.bytes_in` | Bytes of frames publishers sent the node |
| `chassis.surface.bytes_out` | Bytes given to watchers on the node |
| `chassis.surface.relay.messages`, `chassis.surface.relay.bytes` | Sent to and taken from other nodes, by `surface.direction`; bytes are the messages' bodies, without the relay's own headers |

**Several nodes** is `--surface-relay`, which names a registered relay
backend (the hosted build: `nats`) and needs a shared `--kvstore`
(redis), where the directory of shares is (namespace `_txc.surface`). A
watcher's node tells the publisher's which of its accounts are watching,
every 15 seconds, and is sent frames, addressed to it alone, only while
it is listed; frames are numbered per node, so a lost one is noticed and
answered with a resync. Without the flag a share is watched only through
the node holding its publisher's session.

## Deployment

- **Cross-node delivery** is `--websocket-relay`. A session lives where its
  socket is; a `send`, `reply` or `close` that runs on another node looks the
  owner up in the shared KV (namespace `_txc.websocket`, one lease per
  session, written on open, refreshed while it lives, deleted on close,
  expired if the node dies) and hands the request to that node over the
  relay, which answers with the same errors a local write would. A node that
  is gone answers nothing, which reads as `session_not_found`; a bus or
  directory outage is `txco_websocket_relay_unavailable`. Without the flag a
  session is reachable only on its own node, and a `send` from another
  answers `session_not_found`. The chassis refuses to boot with the flag set
  but no shared KV or no working relay: a node that silently stayed local
  would hide every cross-node send as an application error.
- Fronting proxies must pass Upgrade and keep the stream: on the hosted edge,
  Caddy's `reverse_proxy` does by default, with `stream_close_delay` set so an
  edge reload drains sessions instead of severing them; keep `stream_timeout`
  unset. Fly's connection-based concurrency counts each session as a
  connection — set the limits accordingly.
- Hostname classes behind Cloudflare's proxy inherit its ~100s idle window;
  `*.stacks.thanks.computer` and custom domains are gray-cloud (direct to the
  edge), so the chassis pings alone hold the connection.
- A chassis terminating TLS itself (`--web-tls-addr`) negotiates HTTP/2;
  browsers open an HTTP/1.1 connection for `wss://` so this works, but an h2
  client cannot upgrade (RFC 8441 is not implemented).
- The access log records an upgrade as `status=101 size=0`; every session
  logs one `websocket open` and one `websocket close` line (counts, duration,
  code, who closed) and never a payload. Metrics:
  `chassis.websocket.{upgrades,messages,closes,connections}`.

See [`examples/websocket-counter`](../../../examples/websocket-counter) for the
whole shape in eight small ops.
