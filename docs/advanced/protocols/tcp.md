# TCP — line-delimited JSON

_The TCP head (`--tcp-listen-addrs`, default `:5050`) is the raw
socket channel: one JSON object per line in, one response line out,
connection held open. A listener can speak another protocol instead —
see [Protocol handlers](#protocol-handlers)._

## Wire protocol

- **In:** newline-delimited messages, up to 10 MB per line (an
  over-limit line is consumed and dropped; the connection stays open).
  Each line becomes one event.
- **Out:** by default, the merged envelope as one JSON line
  (`_`-prefixed fields stripped). A rule can write raw bytes instead
  via `@tcp.res.write` (base64-decoded on the way out), or close the
  connection with `@tcp.res.action = "close"` (after any write).
- On accept, a **connect event** fires first (before any line). Accept
  is implicit: the connection stays open unless the run was denied,
  failed, or set `@tcp.res.action = "close"`. A `@tcp.res.write` on the
  connect run is the greeting; the envelope itself is never echoed
  there. Then the read loop: line → message event → response, repeated
  until idle timeout or close.
- Admission denials are written as a `"<status> <reason>"` line, then
  the connection closes. A draining or full node answers a new
  connection with `503 draining` / `503 too many connections` and
  closes before any connect run.

The verdict subtree follows the same pattern as the other protocol
heads: `@tcp.*` holds facts the chassis observed (read-only),
`@tcp.res.*` is what the stack decides.

## Envelope fields

| Field | Meaning |
|---|---|
| `@tcp.conn` | The connection's id: the rid of its connect run. Every event is a run with its own rid and trace; each trace is tagged `tcp.conn`, so `txco trace --grep <conn>` lists a connection's runs |
| `@tcp.seq` | Which of the connection's runs this is: 0 for the connect run, then 1, 2, … |
| `@tcp.listener` | Listener name (`--tcp-listen-addrs=webhooks=:5050,iot=:5051`; bare addresses are `default`) |
| `@tcp.local.{ip,port}` | The address the client connected *to* — route on raw port without any ingress config |
| `@tcp.remote.port` | The client's port (`@client.ip` is its address) |
| `@client.ip` | Client address — behind a trusted edge, the real client's, not the edge's |
| `@client.body` | The incoming line, base64-encoded (absent on the connect event) |
| `@tcp.res.write` | Verdict: base64 bytes to write to the socket |
| `@tcp.res.action` | Verdict: `"close"` hangs up after any write |
| `@tcp.inlet` | The inlet a hostname routes this listener's connections into: `_tcp`, or `_NAME` under `;handler=NAME` |
| `@tcp.host` | The connection's canonical hostname (TLS SNI, lower-cased, port and trailing dot dropped) — the routing fact detect-tenant reads |
| `@tcp.tls.enabled` | Whether the client's connection is TLS |
| `@tcp.tls.{sni,alpn,version}` | What the handshake observed (`sni` is the raw name; `host` above is its canonical form) |
| `@tcp.resumed` | `true` on every event of a connection another node handed on ([below](#an-edge-that-keeps-the-clients-connection)); absent otherwise. Its connect run is this node's first look at it, not the client's arrival |

The `@tcp.host` / `@tcp.tls.*` facts read the same whether the chassis
terminated TLS itself (`;tls`) or a trusted edge did and reported it
(`;proxy=`, below). A stack never needs to know which.

## Routing

A connection is routed once, on the connect event, through the same
`_sys/boot` path as every other source (`txco://detect-tenant`):

1. `@tcp.host` (the SNI — ours, or the one a trusted edge reported) is
   matched against the tenant's **verified** hostnames — the same gate a
   certificate needs, whatever `--require-hostname-verification` says for
   HTTP — and the connection enters that hostname's stack's **`_tcp`
   inlet**: hostname → stack `shop` → `shop/_tcp`. (On a listener with a
   [protocol handler](#protocol-handlers) it is that protocol's inlet
   instead: `shop/_echo`.)
2. Otherwise the listener name is matched against `ingress.tcp.listeners`
   in the [routing YAML](../../routing.md) — the single-destination case,
   where the operator names the stack outright.
3. Otherwise the connection is **closed** before any line is read. An
   unknown hostname never lands in a default tenant.

The connection is then **pinned**: every later event on it carries the
route the connect run chose, so it lands in the same stack without being
routed again. Pinning does not outlive the opt-in, though — before each
event the head asks the router whether that route still stands, and if it
no longer does (the inlet deactivated, the hostname revoked or re-bound)
the connection closes without running the event. Admission (a suspended
tenant, a rate limit) still applies to every event.

### Opting in: the `_tcp` inlet

TCP is **opt-in per stack**. A verified hostname that serves a stack over
HTTP is not a TCP endpoint until that stack has an active `_tcp` inlet —
a nested stack beside its other channels, like `_mail`:

```text
OPS/shop/0100_…            ← the stack's HTTP rules: never see a TCP event
OPS/shop/_tcp/0100_GREET/greet.txcl
```

```txcl
# OPS/shop/_tcp/0100_GREET/greet.txcl — the connect run (no line yet)
WHEN @client.body == ""
  EMIT @tcp.res.write = "aGVsbG8K"
```

```sh
txco push shop/_tcp        # a nested inlet is its own stack: push it by name
```

No `_tcp` inlet → step 1 misses and the connection is closed without a
single rule running, so opening a TCP port never exposes the stacks that
did not ask for it. `txco deactivate shop/_tcp` closes the door again:
new connections are refused, and open ones close at their next event. The
inlet shares its parent's hostname, and everything in it is
`@src == "tcp"` by construction — no source guards needed.

## TLS

```text
--tcp-listen-addrs "irc=:6697;tls,raw=:5050"
```

`;tls` terminates TLS on that listener with the bundled cert manager (the
same certificates the web and IMAPS heads serve; needs `--web-tls-addr`
or `--imap-tls-addrs` with the `dns` personality to exist). The
handshake's SNI becomes `@tcp.host`. For local development `;self-signed`
mints a dev certificate (loopback + `*.local.thanks.computer`, written
beside the data dir) instead — never for a public deployment.

```sh
openssl s_client -connect 127.0.0.1:6697 -servername irc.moo.local.thanks.computer
```

## Behind a TLS-terminating edge

```text
--tcp-listen-addrs "edge=:16697;proxy=172.16.0.0/12|fdaa::/8"
```

When an edge proxy terminates TLS in front of the chassis, the chassis
never sees the handshake — so the edge says what it saw. The contract is
one thing: a **PROXY protocol v2** header ahead of the stream, carrying

| Header part | Becomes |
|---|---|
| source / destination address | `@client.ip`, `@tcp.remote.port`, `@tcp.local.{ip,port}` |
| `PP2_TYPE_AUTHORITY` (the SNI) | `@tcp.tls.sni`, and canonicalised, `@tcp.host` |
| `PP2_TYPE_ALPN` | `@tcp.tls.alpn` |
| `PP2_TYPE_SSL` (+ `SSL_VERSION`) | `@tcp.tls.enabled`, `@tcp.tls.version` |

`;proxy=` lists the networks the edge connects from (`|`-separated CIDRs
or IPs — never spaces or commas inside an entry: both separate *entries*,
on the flag and in `TXCO_TCP_LISTEN_ADDRS`). The listener is an **edge-only door**: the header is required
from those networks, and a connection from anywhere else — or one that
skips or stalls the header — is closed before any event runs. A header an
outsider sends is never parsed. Keep the port off the public internet
anyway; the CIDR list is the trust boundary, not a substitute for one.

`;proxy=` does not combine with `;tls`: a listener either observes the
handshake or trusts an edge that did. Any proxy that writes this header
works (HAProxy's `send-proxy-v2-ssl` + `proxy-v2-options authority`
does); for Caddy, whose layer4 proxy sends no TLVs, the
[`caddy/proxytlv`](https://github.com/loremlabs/thanks-computer/tree/main/caddy/proxytlv)
module adds them.

### An edge that keeps the client's connection

An edge already holds the client's socket and opens one of its own to the
chassis. Tied together, the client is disconnected whenever the node
behind it stops. An edge that takes **custody** unties them: a node that
stops gives each session back, the edge opens a connection to another
node, and the client never reconnects.

The edge asks with one more TLV in its header:

| TLV | Value |
|---|---|
| `0xE1` | One byte, the version (`1`), then the state the last handler released; empty for a new connection |

With it, what follows the header is frames, both ways: a type byte, a
3-byte big-endian length, the payload.

| Frame | Direction | Meaning |
|---|---|---|
| `1` data | both | The client's bytes, or bytes for it |
| `2` accepted | to the edge | The connection reached its handler |
| `3` park | to the edge | Stop reading the client |
| `4` parked | to the chassis | It has stopped, and every byte read was sent |
| `5` release | to the edge | The handler is done: 2-byte length and state, then what it read and did not act on |

- A connection the chassis closes without `release` is over: the edge
  closes the client's.
- One closed before `accepted` reached no handler, so nothing was done
  with its state. The edge may take it to another node. A refusal at the
  door (`503 draining`) is a line, not a frame, and comes before
  `accepted`.
- After `release` the edge sends the state in the next connection's TLV,
  and the unread bytes as its first data frame.
- A version the chassis does not know closes the connection before any
  run.

Only a handler that can carry a session on releases one; today that is
`irc`. The line handler and `echo` work over frames and are ended as
before. `chassis/edgeproxy` has both sides: `Custody` for the chassis,
and `Holder`, which an edge builds its proxy around.

A stack sees none of this but `@tcp.resumed`. The connect run runs again
on the new node, so the route must still stand, and a `@tcp.res.write`
there is sent to a client that has been connected all along: a stack
that greets tests `@tcp.resumed`.

## Protocol handlers

```text
--tcp-listen-addrs "raw=:5050,echo=:7007;tls;handler=echo"
```

Everything above — accept, caps, TLS or the edge header, the connect run,
routing, drain — is the head's, whatever is spoken afterwards. What
happens to the bytes *after* a connection is accepted belongs to the
listener's **handler**. `;handler=NAME` picks it; without the option a
listener speaks `line`, the protocol this page describes.

| Handler | Speaks | Inlet | Events |
|---|---|---|---|
| `line` (default) | one event per newline-terminated line | `<stack>/_tcp` | `@src == "tcp"` |
| `echo` | raw bytes written straight back; hangs up after 500 | `<stack>/_echo` | one `@src == "echo"` when the connection ends |
| `irc` | an IRC network: sign-in with an id_token, channels, history — see [IRC](./irc.md) | `<stack>/_irc` | `@src == "irc"`: one per sign-in, JOIN, message and QUIT |

The handler's name does three jobs, so that a port's protocol is the
operator's choice and speaking it is each stack's:

- it is the **inlet** a hostname routes into — `_NAME` (`_tcp` for
  `line`). A stack opts into a protocol, not into "TCP": `shop/_tcp` does
  not make `shop` an echo endpoint;
- it is the **`@src`** of the events the handler emits, with the
  handler's facts under `@NAME.*`. The connection's `@tcp.*` facts and
  `@client.ip` ride along on every one of them;
- an unknown name refuses to boot — a typo never falls back to `line`.

The **connect run is the same on every listener**: a `@src == "tcp"`
event in the handler's inlet, answered on `@tcp.res.*`. So any protocol
can be greeted or refused in txcl before the handler reads a byte.

`echo` is the worked example — useful on its own for checking a listener,
an edge and a hostname end to end:

```txcl
# OPS/shop/_echo/0100_GREET/greet.txcl — the connect run
WHEN @src == "tcp"
  EMIT @tcp.res.write = "ZWNobyByZWFkeQo="

# OPS/shop/_echo/0200_CLOSED/closed.txcl — after the connection ended
WHEN @src == "echo"
  EMIT .echoed = @echo.bytes       # @echo.reason: limit | eof | idle | error
```

```sh
txco push shop/_echo
openssl s_client -quiet -connect 127.0.0.1:7007 -servername shop.local.thanks.computer
```

### Writing a handler

A handler is Go, compiled into the chassis, registered at init:

```go
func init() {
    tcp.RegisterHandler("irc", func(pu *processor.Unit, env tcp.Env) (tcp.Handler, error) {
        return &ircHandler{lim: env.Limits, notebooks: env.Notebook}, nil
    })
}

func (h *ircHandler) ServeConn(ctx context.Context, rc tcp.RoutedConn) error {
    // rc.Conn is the decrypted stream; rc.Tenant / rc.Stack / rc.Host are trusted.
    res, err := rc.Emit(ctx, tcp.Event{Body: line, Facts: map[string]any{"cmd": "PRIVMSG"}})
    switch {
    case errors.Is(err, tcp.ErrRerouted), errors.Is(err, tcp.ErrStopping):
        return err // the connection is over
    case err != nil:
        // this event failed (timed out, run failed, denied): say so, carry on
    }
    // read the stack's verdict from res.Payload — @irc.res.*
    return nil
}
```

- `RoutedConn` carries only what the head observed or the router decided.
  A handler never learns a tenant from an envelope, or from the client.
- `Emit` is the only way to run an event. It stamps the source, the
  connection facts and the pinned route itself — after the handler's
  facts, so a handler cannot displace them — re-checks the route, and
  returns the run's result. `ErrRerouted` and `ErrStopping` end the
  connection; `ErrRunTimeout`, `ErrRunFailed` and a `*DeniedError` are
  about one event, and the handler answers it in its protocol's words.
  Facts under `res` are refused: `@irc.res.*` is the stack's answer.
- The factory runs once per handler name, at start, so one handler value
  serves every connection on every listener that names it, concurrently.
  Its `tcp.Env` carries the head's limits, the node id, a logger, the
  notebook store and a KV handle (nil when the node has none). A factory
  error stops the node from starting.
  A panic in `ServeConn` costs that connection, not the chassis.
- A handler that is also a `tcp.Drainer` ends its own connections when
  the node stops: `Stop` closes the listeners, calls `Drain(ctx)` (the
  context ends after `--tcp-drain-timeout`), and only then closes what is
  left. `irc` uses it to say `ERROR :Server restarting`, spread over the
  window. The server cancels `ServeConn`'s context before `Stop`, so a
  Drainer's connections must not end on that context alone.
- Where the edge keeps the client's connection, `rc.Park` and
  `rc.Release` are set, and a handler can hand its session on instead of
  ending it. `Park` stops the client's input: `rc.Conn.Read` then returns
  `tcp.ErrParked` once every byte the client sent has been read.
  `Release(state, unread)` gives the connection back, with what the next
  handler needs and whatever was read and not acted on. The next node's
  handler finds the state in `rc.Resumed` and reads the unread bytes
  first. State is at most 1,024 bytes and has passed through the edge:
  keep the session yourself and release a reference to it, good once, as
  `irc` does. Both are nil on a connection nobody keeps.
- A handler that is also a `tcp.Unready`, and says why, could be built
  but can't serve on this node: the head opens no port for its listeners,
  and the node reports itself not ready ([Health](../serve.md#health)). A
  closed port is what tells a load balancer, and an edge that would try
  another node, not to send it connections. `irc` uses it when the node
  has no notebook store.
- A handler that is also a `tcp.Admitter` may turn a connection away after
  the connect run and before `ServeConn`: `Admit(rc)` returning an error
  closes it with nothing said. Behind an edge that keeps the client's
  connection the edge has not yet been sent `accepted`, so it takes the
  connection, and the state it carries, to another node. `irc` uses it to
  refuse, briefly, a session it has just handed on to even its nodes out.
  `Admit` must not act on `rc.Resumed`.
- The stack's verdict for a new source needs its own author-writable
  subtree (`@irc.res.*`), allow-listed alongside `tcp.res` when the
  handler lands. Names another head owns (`mail`, `http`, `cron`, …) are
  refused at registration.
- Work a handler does itself, outside any run, is charged with
  `rc.AddFuel(n)` (see [Fuel](#fuel)); the connect and every byte through
  `rc.Conn` are charged for it already.
- There is no per-connection *budget*: each event is bounded like any
  other run, a connection's lifetime total is metered but not capped.

## Fuel

Every run on a connection — the connect run, each line, each handler
event — is an ordinary metered run with its own `usage` line. What a
connection costs *between* runs has no run to be counted in, so the head
meters it and carries it onto the connection's **next** run, as that
run's starting `_txc.fuel_used`. It lands on the same usage event,
attributed to the same tenant, as everything else the run cost.

| Charged | Fuel | Lands on |
|---|---|---|
| Accepting the connection (`--tcp-conn-fuel`) | 100 | the connect run |
| Bytes in and out, per MiB (exact; fractions carried) | 100 | the next event |
| Handler work (`rc.AddFuel`) | what the handler says | the next event |

- A connection that is never routed is nobody's: its connect fee reaches
  no tenant.
- At most half of `--max-fuel-per-request` is carried onto one run, so a
  connection that moved a lot between events never makes its next run
  arrive exhausted; the rest follows on later runs.
- Time is not charged. An idle socket does no work; what it holds is
  capacity, which `--tcp-max-conns` and `--tcp-max-conns-per-tenant` bound.
- The close log line carries the lifetime figures — `bytes_in`,
  `bytes_out`, `conn_fuel`, and `conn_fuel_unbilled`: whatever accrued
  after the last run (a final response's bytes, a handler that never
  emits) and so reached no usage event.

## Timeouts and limits

| Flag | Default | Guards |
|---|---|---|
| `--tcp-connect-resp-timeout` | `3s` | The connect event's rule response |
| `--tcp-resp-timeout` | `10s` | Each message event's rule response (and the write back) |
| `--tcp-max-idle-timeout` | `5s` | Silence between lines (`echo`: between reads) |
| `--tcp-max-conns` | `0` (unlimited) | Open connections on this node, all listeners |
| `--tcp-max-conns-per-tenant` | `0` (unlimited) | Open connections per tenant, counted once the connect run has routed |
| `--tcp-conn-fuel` | `100` | Fuel charged per accepted connection ([Fuel](#fuel)); `0` = none |
| `--tcp-handshake-timeout` | `5s` | The TLS handshake on a `;tls` listener, or the PROXY header on a `;proxy=` one |
| `--tcp-drain-timeout` | `5s` | How long shutdown waits for open connections to unwind after closing them |
