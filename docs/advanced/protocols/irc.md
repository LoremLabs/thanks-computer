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
  --irc-oidc-issuers "https://auth.ident.agency=pause"
```

The handler needs the node's notebook store (history) and KV store (nick
bindings and topics). Without a KV store it refuses to start. A notebook store
that failed to open (a database that couldn't be reached when the node
started) costs the node its chat, not its start: each IRC connection is told
`ERROR :Closing link: Chat is unavailable on this server; try again`, the log
says why, and chat comes back when the node restarts. On one node any store
works; both must be shared once several nodes serve one network.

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

Three failed sign-ins on one connection close it.

**The token stays in the handler.** It is not a fact, a body, a log line, an
error message or part of a trace, whatever the trace settings.

```txcl
WHEN @irc.cmd == "LOGIN" && @irc.aud == "pause"
  EMIT @irc.res.action = "allow"
```

## Events

Every event runs `<stack>/_irc` with `@src == "irc"`, its facts under
`@irc.*`, and the connection's `@tcp.*` facts beside them. The stack answers
under `@irc.res.*`.

| `@irc.cmd` | Facts | Verdict | Without a verdict |
|---|---|---|---|
| `LOGIN` | `iss`, `sub`, `aud` (the audience it was accepted for), `nick`, `account`, `new` (true on the identity's first sign-in) | `action = "allow"`; `reason` is shown on a refusal | refused |
| `JOIN` | `channel`, `account`, `nick` | `action = "deny"`, `reason` → `474` | joins |
| `PRIVMSG`, `NOTICE` | `target` (the channel), `text`, `action` (true for `/me`), `account`, `nick` | `action = "deny"`, `reason` → `404` | sent |
| `TOPIC` (a change) | `channel`, `topic` (empty to clear it), `account`, `nick` | `action = "allow"`; `reason` is shown on a refusal (`482`) | refused |
| `QUIT` | `reason`, `account`, `nick` | none: it runs after the connection has gone | — |

A JOIN of several channels is one run per channel. A failed or timed-out run
other than a sign-in refuses that one command and keeps the connection: a JOIN
or PRIVMSG is answered `FAIL <cmd> TEMPORARILY_UNAVAILABLE`, and a NOTICE,
which by IRC convention gets no reply, is dropped.

```txcl
# One channel only.
WHEN @irc.cmd == "JOIN" && @irc.channel != "#lobby"
  EMIT @irc.res.action = "deny",
       @irc.res.reason = "this network has one channel, #lobby"
```

Fan-out costs fuel beyond the run: about one per 20 deliveries, charged to the
sender's next event.

## What a client gets

- Commands: `CAP` (302), `AUTHENTICATE`, `NICK`, `USER`, `PING`/`PONG`,
  `JOIN`, `PART`, `PRIVMSG`, `NOTICE`, `NAMES`, `TOPIC`, `CHATHISTORY
  LATEST`, `QUIT`, and minimal `MODE`, `WHO`, `WHOIS`, `AWAY` and `LIST`
  replies.
- **Topics.** Anyone in a channel can read its topic, and a client is sent it
  on joining. Changing it needs the stack's `allow`, as on a `+t` channel: a
  topic is shown to everyone who joins. A change is announced to the channel
  and kept until the next one (not subject to `--irc-history-ttl`); up to 390
  bytes (`TOPICLEN`).
- Capabilities: `sasl` (PLAIN), `server-time`, `message-tags`, `echo-message`,
  `batch`, `draft/chathistory`, `account-tag`, `multi-prefix`.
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
returns what came after.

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
- **A node cut off** from KV, or stalled, for longer than its lease is counted
  dead by the others while it may still be serving: they see its people
  leave. When it renews its lease again it lists itself, rewrites its
  snapshots and asks the others to read them, and they see its people return.

The relay is a small interface (`irc.Relay`) open core defines and ships no
backend for: thanks-computer-service registers `nats`, one wildcard
subscription per node on `txco.irc.>`.

See [`examples/irc-hello`](../../../examples/irc-hello/) for a stack to try it
with.
