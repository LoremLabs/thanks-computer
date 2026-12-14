# proxytlv — PROXY v2 TLVs for caddy-l4

A [caddy-l4](https://github.com/mholt/caddy-l4) handler,
`layer4.handlers.proxy_tlv`, for a Caddy that terminates TLS in front of a
TCP service and needs to tell that service what it saw. And a second,
[`proxy_custody`](#proxy_custody-keep-the-client-when-the-upstream-restarts),
which also keeps the client's connection when the upstream restarts.

It writes one **PROXY protocol v2** header ahead of the client's stream:

| Header part | Value |
|---|---|
| source / destination | the real client, and the address it dialled (taken from an earlier `proxy_protocol` handler when there is one, else the socket) |
| `PP2_TYPE_AUTHORITY` (`0x02`) | the SNI hostname |
| `PP2_TYPE_ALPN` (`0x01`) | the negotiated application protocol, if any |
| `PP2_TYPE_SSL` (`0x20`) | client-leg TLS, with `PP2_SUBTYPE_SSL_VERSION` (`"TLS 1.3"`) |

That header is the whole contract. The receiver needs to know nothing
about Caddy — HAProxy's `send-proxy-v2-ssl` with
`proxy-v2-options authority` produces the same thing — and the thanks,
computer chassis reads it on a [`;proxy=` tcp listener](../../docs/advanced/protocols/tcp.md#behind-a-tls-terminating-edge),
where the SNI becomes the hostname a connection is routed by.

**Why it exists:** caddy-l4's `proxy` handler can send a PROXY header, but
without TLVs, so the hostname never reaches the upstream. When `proxy`
learns to emit them, delete this module.

## Use

```sh
xcaddy build v2.11.4 \
  --with github.com/mholt/caddy-l4@v0.1.2 \
  --with github.com/loremlabs/thanks-computer/caddy/proxytlv@<commit-or-tag>
```

```caddyfile
{
	layer4 {
		:6697 {
			route {
				# optional: the hop in front of Caddy speaks PROXY too
				proxy_protocol {
					allow 172.16.0.0/12
					timeout 2s
				}
				tls
				proxy_tlv
				proxy {
					upstream chassis.internal:16697
				}
			}
		}
	}
}
```

Order matters: after `tls` (there is nothing to report before the
handshake), before `proxy`. Do **not** also set `proxy_protocol` on the
`proxy` handler — the upstream would get two headers. `proxy_tlv` takes no
options.

The upstream must only accept this header from the edge's addresses; on
the chassis that is the listener's `;proxy=CIDR|CIDR` list.

## proxy_custody: keep the client when the upstream restarts

With `proxy`, the client's connection lasts as long as the upstream's: a
node that restarts disconnects everyone on it. `proxy_custody` keeps the
client's connection itself. A node that is stopping hands each session
back, the handler opens a connection to another node, and the client
never reconnects. It is the edge's side of the chassis's
[custody contract](../../docs/advanced/protocols/tcp.md#an-edge-that-keeps-the-clients-connection).

It ends a route, in place of `proxy_tlv` and `proxy`, and writes the same
header `proxy_tlv` does, with the contract's TLV:

```caddyfile
route {
	tls
	proxy_custody chassis.internal:16697
}
```

```caddyfile
proxy_custody {
	upstream     chassis.internal:16697
	wait         15s     # how long a released connection waits for a node
	dial_timeout 5s
	max_held     4000    # across every proxy_custody in the process; 0: no limit
}
```

- **One upstream, a name that reaches whichever node is serving** (a load
  balancer's, Flycast's). There is no node list and no health check: a
  node that refuses a released connection is passed over, and the name is
  dialled again.
- **While a connection is between nodes** the client hears nothing and
  its keepalive goes unanswered, so `wait` stays well under a client's
  own timeout. Past it the client's connection is closed, and the client
  reconnects, as it would have without this handler.
- **Only the upstream's handler can hand a session on.** One that can't
  ends the connection as before, and so does a node that dies: the
  client reconnects.
- **A config reload keeps held connections.** They belong to the handler
  that took them, and `max_held` counts them across reloads.
- **The upstream must speak the contract.** A chassis that doesn't know
  the TLV closes the connection, so the chassis is deployed first.

Metrics, on Caddy's registry: `caddy_layer4_proxy_custody_held`,
`_moved_total`, `_parked_seconds` and `_ended_total{how}` (`closed`,
`no_node`, `full`, `error`).

Measured on one build, a plaintext route with 1,000 idle connections: about
33 KB a connection, against about 58 KB for `proxy_tlv` + `proxy`.
Measure on the machine it will run on before relying on that.

## Notes

- A nested Go module on purpose: `xcaddy --with` resolves only this
  directory's `go.mod` (Caddy, caddy-l4, go-proxyproto), never the chassis's
  dependency graph. It imports nothing from `chassis/`. Tags take the
  nested-module form, `caddy/proxytlv/v0.1.0`.
- `internal/edgeproxy` is therefore a copy of the chassis's own
  `chassis/edgeproxy/custody.go` and `holder.go`: the contract's wire and
  the edge's side of it. A test compares them. After changing either in
  the chassis: `cp chassis/edgeproxy/{custody,holder}.go caddy/proxytlv/internal/edgeproxy/`.
- Built against Caddy v2.11.4 and caddy-l4 v0.1.2, the pair the edge
  builds. xcaddy refuses a module that wants a newer Caddy than the one
  it builds, so this `go.mod` moves only when the edge's Caddy does.
  `golang.org/x/text` is raised past Caddy's own pick for an advisory in
  `unicode/norm`, which hostname normalization reaches; nothing else is.
- The handler hands `next` a `cx.Wrap` of the connection, never a
  `layer4.Connection` built by hand: in caddy-l4 v0.1.x the vars and the
  replacer live in unexported fields that only `Wrap` copies.
- No client-certificate TLVs: the edge does not ask for client certs.
  `PP2_TYPE_SSL`'s verify field is therefore always non-zero.

## Test

```sh
go test -race ./...
```

The root `make test` runs this too. For a live check, point `upstream` at
`nc -l 16697 | xxd` and connect with
`openssl s_client -connect localhost:6697 -servername irc.example.test`:
the dump starts with the v2 signature (`0d0a0d0a000d0a515549540a`) and
carries the `0x20`, `0x02` and `0x01` TLVs.

`proxy_custody` has a test that runs it inside a Caddy built with this
module, through its upstream's node being replaced and a config reload.
It is skipped unless there is one to run:

```sh
PROXYTLV_CADDY=/path/to/caddy go test -run TestRealCaddy ./...
```
