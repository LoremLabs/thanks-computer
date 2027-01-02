# edgecache — a disk cache for answers that say they are public

A [Caddy](https://caddyserver.com) HTTP handler, `http.handlers.edge_cache`,
for a Caddy that terminates TLS in front of an upstream and should answer
what it safely can without asking it again.

It keeps an answer **only on its author's explicit word**, on **local
disk**, and **never in memory**: an answer streams to the client as it
always did, with a copy going to a file, and a hit is served from that file.

**Why it exists:** the general HTTP caches for Caddy hold every answer whole
in memory before sending a byte, take `Range` off the request they pass on,
and keep an answer that carries no `Cache-Control` for a default lifetime.
In front of large downloads, streams and signed-in pages, none of the three
is acceptable. This does one narrow job instead.

## Use

```sh
xcaddy build v2.11.4 \
  --with github.com/loremlabs/thanks-computer/caddy/edgecache@<commit-or-tag>
```

```caddyfile
example.com {
	encode zstd gzip
	edge_cache {
		dir /var/cache/edge
	}
	reverse_proxy upstream:8080
}
```

| Option | Default | |
|---|---|---|
| `dir` | required | The cache's directory, an absolute path. **Emptied when the handler starts.** It refuses a directory that holds anything but a cache of its own (it leaves a `.txco-edge-cache` file to know one by). Handlers that name the same directory share one cache. |
| `max_size` | `1GiB` | The most bytes on disk. Past it, the least recently used answers go. |
| `max_object` | `32MiB` | The largest answer kept. A larger one passes through. |
| `max_ttl` | `1h` | The longest an answer is served for, whatever its `max-age` says. |
| `max_entries` | `20000` | The most answers kept. It bounds the index, which is in memory: about 400 bytes an entry, so 8 MB at the default. |
| `name` | `txco-edge` | The cache's name in the `Cache-Status` header. |

The directive takes a matcher (`edge_cache @static { … }`) as any handler
does. Its place in the order is just inside `encode`; see
[With `encode`](#with-encode).

## What is kept

An answer is kept only if **all** of these hold:

- it is a `200`, to a `GET` with no `Range`;
- its `Cache-Control` says `public` or `immutable`;
- and says none of `private`, `no-store`, `no-cache`;
- and states a lifetime: `s-maxage`, else `max-age`, above zero;
- it sets no cookie;
- its `Vary` is not `*`, names neither `Cookie` nor `Authorization`, and
  names at most eight headers;
- it is no larger than `max_object`;
- its body arrived whole.

There is no default lifetime and `Expires` is not read, so **an answer with
no `Cache-Control` is never kept**, and neither is `max-age=60` on its own:
a page for a signed-in visitor may well say that for the browser's sake.
This is deliberately narrower than what RFC 9111 lets a shared cache keep.

An upstream's own `Age` counts against the lifetime.

## The key

The scheme, the hostname (lower case, without its port), and the request
target **as the client sent it**: path and query string, before any
rewrite, nothing reordered or cleaned. Under that, one variant for each set
of values of the request headers the answer's `Vary` names.

Each entry records the request it answers in full, and a hit compares it,
so two requests whose keys collide are never given each other's answer.

## Which requests are looked up

`GET` and `HEAD`, with no `Authorization` and no `Upgrade`. Every other
request passes through as if the handler were not there.

What the client's own `Cache-Control` asks is honoured:

- `no-cache`, `max-age=0` or `Pragma: no-cache` (a reload) goes to the
  upstream, and what comes back replaces the entry;
- `no-store` goes to the upstream and nothing is kept.

A `HEAD` or a `Range` that finds no entry is the upstream's to answer, and
that answer is not kept: only a whole `GET` fills the cache.

## A hit

Served from the file by Go's `http.ServeContent`, so ranges, `If-Range`,
`If-None-Match`, `If-Modified-Since` and `HEAD` are the standard
library's. The kept headers are sent as they were, less the connection's
own, with three added:

- `Age`, the seconds since the answer arrived (plus the `Age` it arrived
  with). A browser subtracts it from `max-age`, so the author's lifetime
  bounds the whole of an answer's life, not each cache's share of it.
- `X-Cache`: `HIT`, as the CDNs write it. An answer to a request that was
  looked up and went to the upstream carries `MISS`.
- `Cache-Status` ([RFC 9211](https://www.rfc-editor.org/rfc/rfc9211)),
  which says why.

| `X-Cache` | `Cache-Status` | |
|---|---|---|
| `HIT` | `txco-edge; hit; ttl=42` | Served from disk; 42 seconds of its life left. |
| `MISS` | `txco-edge; fwd=uri-miss; stored` | Nothing was held for the URL. The answer is being kept. |
| `MISS` | `txco-edge; fwd=vary-miss; stored` | Held, but not for these request headers. |
| `MISS` | `txco-edge; fwd=stale; stored` | Held, and expired. |
| `MISS` | `txco-edge; fwd=request; stored` | The client asked for the upstream's own answer: a reload, or a browser's developer tools with the cache turned off. |
| `MISS` | `…; detail=<why>` in place of `stored` | Not kept: `no-policy`, `not-public`, `private`, `no-store`, `no-cache`, `no-lifetime`, `set-cookie`, `vary`, `status`, `partial`, `too-large`, `disk`. |
| none | none | The request was not looked up at all. |

There is no third `X-Cache` value: a request that was not looked up has no
header, where some CDNs would write `MISS` or `PASS`.

A hit never reaches the upstream: whatever the upstream counts, logs or
checks per request, it does not for a hit.

## With `encode`

`edge_cache` is ordered just inside `encode`: it keeps the upstream's own
answer, one copy, and `encode` compresses a hit for each client as it does
a miss. So a hit costs a compression, as every answer does without a cache.

Outside `encode` a hit would cost none, with one copy per
`Accept-Encoding`. But `encode` puts `Vary: Accept-Encoding` only on an
answer it compressed, so the plain copy made for a client that accepts no
encoding would be served to every client after it. Do not reorder it with
`order` unless the upstream itself sends that `Vary` on every answer.

## On disk

```
<dir>/.txco-edge-cache                  marks the directory as a cache's
<dir>/tmp/                              bodies on their way in
<dir>/<hostname>/<url>/<variant>        one answer: body | meta | meta's length
```

Names are hashes. One file holds one answer and is put in place by one
rename, so an entry is never half there. A hostname's answers are one
directory.

The index is in memory only. That is why the directory is emptied at start:
what an earlier process left cannot be trusted, and a cache is cheap to
refill.

## What it does not do

It does not revalidate an expired entry with the upstream (it fetches it
again in full), serve stale while revalidating or on error, coalesce
concurrent requests for one URL (each goes to the upstream; the last to
finish is the one kept), keep redirects or errors, or take a purge call.

## Metrics

In Caddy's registry, under `caddy_http_edge_cache_`: `lookups_total{result}`
(`hit`, `uri-miss`, `vary-miss`, `stale`, `request`), `stored_total`,
`skipped_total{why}`, `entries`, `bytes`.

## Tests

```sh
go test -race ./...
# and inside a real Caddy built with the module:
EDGECACHE_CADDY=/path/to/caddy go test -run TestRealCaddy ./...
```
