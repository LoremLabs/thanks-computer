# Web — HTTP in, HTTP out

_The web head (`--web-addr`, default `:8080`) turns HTTP requests into
envelopes and the merged flow back into responses._

## Request → envelope

| Envelope field | From |
|---|---|
| `@web.req.method` | HTTP verb |
| `@web.req.url.{full,scheme,path,hostname,port,query.<k>.0,query.raw}` | URL parts; query values are arrays |
| `@web.req.headers.<name>` | Headers (arrays) |
| `@web.req.cookies.<name>` | Parsed cookies |
| `@web.req.body` | Body, base64-encoded; absent when empty. Capped by `--web-max-body-bytes` (30 MiB by default): a larger body is refused with 413 before it is read |
| `@web.req.host` / `@web.req.proto` | Host header / protocol |
| `@client.ip` | The client's address: the socket peer, or behind [`--web-trusted-proxies`](../serve.md#behind-a-reverse-proxy-whose-address-is-it) the client your proxies recorded. **Key rate limits on this.** `@web.req.headers.X-Forwarded-For` is a request header like any other — a client can send whatever it likes in it |
| `@rid` | The run's request id, which the chassis makes and returns in the answer's `X-Request-ID`. A client's own `X-Request-ID` is only a header (`@web.req.headers.X-Request-Id`); `txco abort` accepts it too ([aborting a run](../../abort.md#naming-a-run)) |

```json
{
  "_ts": "2026-06-18T16:58:59+02:00",
  "_txc": {
    "_seen": [
      "boot/0->boot/50",
      "boot/50->boot/100"
    ],
    "flag_breakpoint": true,
    "fuel_used": 105,
    "hostname_verified": true,
    "ingress": "host:build-1.local.thanks.computer",
    "rid": "CcAvW7aoT26xqmjgGVZbw",
    "src": "http",
    "stack": "build-1",
    "tenant": "default",
    "ttl": 497,
    "web": {
      "req": {
        "headers": {
          "Accept-Encoding": [
            "gzip"
          ],
          "User-Agent": [
            "Go-http-client/1.1"
          ]
        },
        "host": "build-1.local.thanks.computer",
        "method": "GET",
        "proto": "HTTP/1.1",
        "url": {
          "full": "/",
          "path": "/"
        }
      }
    }
  }
}
```


## Envelope → response

Rules (or ops) shape the response by writing:

- `@web.res.status` — defaults to `200`
- `@web.res.headers.<name>` — response headers
- `@web.res.body` — base64; decoded and written raw
- `@halt` — `true` — stop execution of further steps.

With no `@web.res.body`, the response is the merged envelope as JSON,
with `_`-prefixed fields stripped (the privacy convention).

```json
{
  "_txc": {
    "halt": true,
    "web": {
      "res": {
        "body": b64"Thanks, Computer",
        "headers": {
          "content-type": [
            "text/plain; charset=utf-8"
          ]
        },
        "status": 200
      }
    }
  }
}
```

Which renders as:

```http
HTTP/1.1 200 OK
Content-Type: text/plain; charset=utf-8
Server-Timing: total;dur=10
X-Request-Id: CcAw2fqr8j3PmWf5eG9qP
X-Txco-Served-By: imac; sid=CcAvUzHFQWxDcsc44kADw
Date: Thu, 18 Jun 2026 15:05:54 GMT
Content-Length: 17

Thanks, Computer
```

### Headers

A header's value is an array, written as `@web.res.headers.<name>.0`.
Ops' outputs merge by appending, so when two ops set the same header the
array holds both values, the later op's last.

The chassis sends every distinct value as its own header line, in that
order. An exact repeat is sent once.

- That is what HTTP means by a repeated header. For a list-valued header
  (`Vary`, `Link`, `Cache-Control`), two lines mean the same as one
  comma-joined line. `Set-Cookie` must repeat, one line per cookie:

  ```txcl
  EMIT @web.res.headers.set-cookie.0 = "sid=…; Path=/; HttpOnly; Secure",
       @web.res.headers.set-cookie.1 = "cohort=2026-W40; Path=/"
  ```

- A single-value header (`Content-Type`, `Location`, `Content-Length`,
  `Content-Disposition`, …) with two different values is a bug in the stack:
  two ops both set it. The chassis doesn't pick one. It sends both, and logs
  a warning naming the header and the request id. Browsers may reject such a
  response; Chrome fails one with two different `Location`,
  `Content-Disposition` or `Content-Length` values.
- To replace a header an earlier op set, delete it in one scope and set it
  in a later one. `@delete` applies after its scope merges, so a delete and
  a set in the same op leave nothing:

  ```txcl
  # scope 500
  EMIT @delete = ["@web.res.headers.content-type"]

  # scope 600
  EMIT @web.res.headers.content-type.0 = "text/plain; charset=utf-8"
  ```

**Headers the chassis adds.** On a host whose stack has a `_markdown` inlet,
every page answer gets `Vary: Accept` (merged into any `Vary` the stack set),
and an HTML page with a markdown file gets a `Link` to it, `rel="alternate"`.
Nothing is added on any other host. See
[markdown for agents](../static-files.md#markdown-for-agents).

**Streaming:** setting `@web.res.body` in a *non-terminal* scope locks
the status + headers and switches to chunked transfer — each
subsequent chunk flushes immediately, with natural backpressure (the
processor blocks until the flush completes). HEAD requests and
1xx/204/304 statuses omit body bytes.

## Limits and timeouts

- Headers capped at 256 KiB.
- The per-request deadline derives from `--op-timeout-max` (10m) —
  deliberately separate from `--web-write-timeout` (15s), which guards
  header reads (slowloris), so long-running ops aren't cut off by the
  socket timeout.

## TLS

Plain HTTP by default — a front proxy terminates TLS. With
`--web-tls-addr` (e.g. `:8443`) the chassis terminates TLS itself,
serving certificates per SNI from its cert manager (ACME DNS-01;
requires the `dns` personality and `--acme-email`).

## Special request signals

| Signal | Effect |
|---|---|
| `?_txc.continuation=<id>` | Poll a suspended run ([continuations](../../continuations.md)) |
| `?_txc.break=N` or `=stack/N` | Breakpoint gate — only with `--debug-breakpoints` |
| `X-Txco-Mocks: <patterns>` | Request-scoped [mock](../../authoring/mocks.md) patterns — only with `--web-mock-header` |
| `_txc.admission.*` (set by rules) | Denials translate to HTTP status + headers before normal render |
