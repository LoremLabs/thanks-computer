<!-- nav: KV store -->

# KV store — persist values across requests

_`txco://kv/*` is the one place an op can both read AND write durable state. The
envelope lives for a single request; the KV store outlives it, so rules can keep
counters, flags, locks, cached lookups — any small JSON — between requests._

Pick a backend with `--kvstore`:

- **`boltdb`** (default) — an embedded on-disk store, local to that one chassis.
  Zero setup; right for a single chassis or dev.
- **`redis`** — a shared redis that several chassis point at (`--kvstore-addrs`),
  so they all read and write the same keys. Use it when more than one chassis
  serves the same tenants and they need to see each other's writes.

The ops are identical either way.

## The ops

| Op | WITH | Does |
|---|---|---|
| `txco://kv/get` | `key`, `into?`, `fallback?` | Read a value into the envelope. |
| `txco://kv/set` | `key`, `value?` / `from?`, `ttl?` | Write a value. |
| `txco://kv/delete` | `key` | Remove a value. |
| `txco://kv/incr` | `key`, `by?`, `ttl?`, `ttl_from?`, `into?` | Atomically add to an integer. |
| `txco://kv/cas` | `key`, `value?` / `from?`, `expected?`, `ttl?`, `into?` | Check-and-set. |
| `txco://kv/mget` | `items`, `into?` | Read many keys — each in its own namespace, if you like — in one dispatch. |
| `txco://kv/mset` | `items`, `ttl?` | Write many keys in one atomic step: all or none. |
| `txco://kv/mdelete` | `items` | Delete many keys in one atomic step. |
| `txco://kv/list` | `after?`, `limit?`, `values?`, `into?` | List a namespace's keys (and values), one sorted page at a time. |

And for a key that holds many [fields](#hashes--many-fields-under-one-key):

| Op | WITH | Does |
|---|---|---|
| `txco://kv/hset` | `key`, `fields` or `field` + `value?` / `from?`, `ttl?` | Set fields in one atomic step. |
| `txco://kv/hadd` | `key`, `field`, `value?` / `from?`, `max?`, `ttl?`, `into?` | Set a field only if it's absent. |
| `txco://kv/hget` | `key`, `field` or `fields`, `fallback?`, `into?` | Read the fields you name. |
| `txco://kv/hgetall` | `key`, `into?` | Read a whole hash of up to 200 fields. |
| `txco://kv/hscan` | `key`, `after?`, `limit?`, `into?` | Read a hash of any size, a page at a time. |
| `txco://kv/hincr` | `key`, `field`, `by?`, `ttl?`, `ttl_from?`, `into?` | Atomically add to an integer field. |
| `txco://kv/hlen` | `key`, `into?` | Count the fields. |
| `txco://kv/hdel` | `key`, `field` or `fields`, `into?` | Remove fields. |
| `txco://kv/hdrop` | `key` | Remove the whole hash. |

Every op also takes an optional `namespace` (see below).

## Keys are scoped per tenant + namespace

Each key is stored under **`<tenant>/<namespace>/<key>`**:

- **tenant** — the request's resolved tenant. You can't reach another tenant's keys.
- **namespace** — defaults to the **stack** serving the request, so one stack's
  keys never collide with another's. A `_`-nested inlet sub-stack
  (`<stack>/_mail`, `<stack>/_websocket`) defaults to its app stack's
  namespace (`<stack>`): the app owns its state across inlets. Pass
  `namespace = "shared"` (any name) to
  share keys across a tenant's stacks. Names starting with `_txc` are reserved
  for the chassis' own indexes (the blob name index lives in `_txc.blob`, the
  WebSocket session directory in `_txc.websocket`) and
  are refused by every `kv/*` op and by `KV/` seed packs.
- **key** — yours; no `/` (use a namespace to group).

So `kv/incr key="hits"` from stack `web` of tenant `acme` touches `acme/web/hits`.

## Values are JSON; results land at `into`

Values are arbitrary JSON. `kv/get` / `kv/incr` / `kv/cas` write their result into
the envelope at `into` (default `_kv`). `_kv` is `_`-prefixed, so it's dropped
from the default web response — a scratch slot the client never sees. Point
`into` at a non-private path to surface a value, e.g. `into = ".count"`.

```txcl
# read a counter into the response, defaulting to 0 when unset
WITH key = "hits", into = ".hits", fallback = 0
EXEC "txco://kv/get"
```

> The fallback param is `fallback`, not `default` — `default` is a reserved txcl keyword.

## set / delete

```txcl
# a literal value
WITH key = "greeting", value = "hello"
EXEC "txco://kv/set"

# a value pulled from an envelope path
WITH key = "ua", from = "@web.req.headers.user-agent.0"
EXEC "txco://kv/set"

WITH key = "greeting"
EXEC "txco://kv/delete"
```

## TTL — values can expire (opt-in)

`kv/set` and `kv/incr` take an optional `ttl` in **seconds**. Omit it (the
default) and the key is **persistent** — it lives until you overwrite or delete
it. With a `ttl`, the key vanishes once it lapses.

```txcl
# a 10-minute cache entry
WITH key = "rates", from = ".fetched", ttl = 600
EXEC "txco://kv/set"
```

An operator can cap the maximum with `--kv-max-ttl` (a larger requested `ttl`
clamps down to it).

## Atomic counters — `kv/incr`

`kv/incr` adds `by` (default `1`) to an integer key and writes the new value to
`into`. The store adds it in one step, so any number of requests at once all
count, even across chassis sharing one redis. `by` is signed, so a **negative
`by` decrements**.

**A `ttl` starts again on every increment**, so the counter expires that long after
the *last* one. For a rate limit that means the count only clears once the caller
has been quiet for the whole `ttl`. **`ttl_from = "first"`** counts it from the
first increment instead, a fixed window: later ones leave the clock alone, and
the count starts again when it runs out.

```txcl
WITH key = "page:hits", by = 1, into = ".count"
EXEC "txco://kv/incr"

WITH key = "inventory", by = -1, into = ".left"
EXEC "txco://kv/incr"

# at most so many an hour: the hour starts at the first
WITH key = &concat("ip:", ._ip), ttl = 3600, ttl_from = "first", into = "._count"
EXEC "txco://kv/incr"
```

## Check-and-set — `kv/cas`

`kv/cas` writes a new value **only if** the current value equals `expected` —
or, with `expected` omitted, **only if the key is absent**. It reports
`{swapped, current}` at `into`: `swapped` is whether it wrote, and `current` is
the value now in the store. On a failed check `current` is the *real* current,
so you can recompute and retry.

```txcl
# optimistic update — write only if nobody changed it since you read it
WITH key = "config", expected = .prev, value = .next
EXEC "txco://kv/cas"
#   ._kv.swapped == false → ._kv.current holds the latest; retry against it
```

With `expected` omitted it's a **lock** — only the first caller wins:

```txcl
# scope 100 — try to take the lock
WITH key = "job:42:lock", value = "me"
EXEC "txco://kv/cas"

# scope 200 — proceed only if we got it (later scope: same-scope ops run in parallel)
WHEN ._kv.swapped == true
EMIT .status = "running"
```

That's also how you build a safe state machine: `kv/get` to read, decide in a
rule, then `kv/cas` with the value you read as `expected` — the write only lands
if the world hasn't moved under you.

## Read many keys at once — `kv/mget`

`kv/mget` reads a list of keys in **one** dispatch. `items` is an array; each
item is a bare key string or an object `{key, namespace?}`. An item without its
own `namespace` uses the call's (`WITH namespace`, else the stack's default),
so one call can read across namespaces:

```txcl
# ._cells was built by an earlier op:
#   [{"key": "triggers", "namespace": "pony-ada"},
#    {"key": "triggers", "namespace": "pony-bo"}]
WITH items = ._cells, into = "_trig"
EXEC "txco://kv/mget"
```

It writes `{items, count, found}` at `into` (default `_kv`):

```json
{
  "items": [
    {"namespace": "pony-ada", "key": "triggers", "found": true, "value": {"at": "09:00"}},
    {"namespace": "pony-bo", "key": "triggers", "found": false}
  ],
  "count": 2,
  "found": 1
}
```

- **In order.** `items[i]` answers the i-th item you asked for. A key listed
  twice is read, and reported, twice.
- **A miss is `found: false` with no `value`**, and so is an expired key.
- **At most 200 items; above that the whole call is refused.** It never
  returns a partial answer, because a dropped item would look exactly like a
  missing key. Split larger reads across calls.
- **One bad item refuses the whole call**, before anything is read: an empty
  key, a `/` in a key or namespace, or a reserved `_txc` namespace.
- `items = []` is not an error; it writes `{items: [], count: 0, found: 0}`.

Compared with N `kv/get`s, this saves N−1 dispatches (25 fuel each), and the
store reads the batch together: one `MGET` per 500 keys on `redis`, one read
transaction on `boltdb`.

## Write or delete many keys at once — `kv/mset` / `kv/mdelete`

`kv/mset` writes a batch **atomically**: every key lands or none does, and no
other request sees the batch half-written. `items` is an array of
`{key, value}` objects. Each item may also carry a `namespace`, a `ttl` in
seconds, or `from` (an envelope path) in place of `value`, exactly as for
`kv/set`. A `namespace` or `ttl` on the call is the default for items without
one.

```txcl
# ._batch was built by an earlier op:
#   [{"key": "state", "namespace": "pony-ada", "value": {"step": 3}},
#    {"key": "state", "namespace": "pony-bo", "value": {"step": 1}, "ttl": 3600}]
WITH items = ._batch
EXEC "txco://kv/mset"
```

`kv/mdelete` removes a batch atomically. Its `items` are `kv/mget`'s: bare keys,
or `{key, namespace?}` objects. Deleting a key that isn't there is not an error.

```txcl
WITH namespace = "drips", items = ._purge.keys
EXEC "txco://kv/mdelete"
```

Both follow the same batch rules as `kv/mget`:

- **At most 200 items; above that the whole call is refused.**
- **One bad item refuses the whole call, before anything is written**: a
  missing key or value, a `/` in a key or namespace, a reserved `_txc`
  namespace, invalid JSON, or a value over the size cap.
- **`kv/mset` refuses a key listed twice**, since the batch would have no single
  answer for it. `kv/mdelete` doesn't mind a repeat.
- `items = []` does nothing and is not an error.

On `boltdb` a batch is one transaction. On `redis`, `kv/mset` runs as one script
and `kv/mdelete` as one `DEL`, and redis runs each without interleaving any
other command; only the redis server itself failing partway through a script
could leave part of a batch written.

A batch is atomic, not conditional — it overwrites whatever is there. To write
only if nothing has changed since you read it, use `kv/cas` on the keys that
matter. Like `kv/set` and `kv/delete`, neither op writes anything into the
envelope.

## List a namespace — `kv/list`

`kv/list` returns one page of a namespace's keys, sorted: up to `limit`
(default and maximum 200) that sort after the `after` cursor.

```txcl
WITH namespace = "subscribers", limit = 100, into = "_subs"
EXEC "txco://kv/list"
#   ._subs = {"keys": ["a@x", "b@x", …], "next": "b@x", "count": 100}
```

`next` is the cursor for the following call — pass it back as `after`. It is
`""` once the namespace is exhausted.

Add `values = true` to get each key's value alongside it, as `rows`, instead of
following up with a `kv/get` per key. `keys`, `next` and `count` are still
written:

```txcl
WITH namespace = "subscribers", values = true, into = "_subs"
EXEC "txco://kv/list"
#   ._subs.rows = [{"key": "a@x", "value": {…}}, …]
```

To read a whole namespace, drain it with a `LOOP`. Arrays append across passes,
so `rows` collects every page:

```txcl
WITH namespace = "subscribers", values = true, after = ._kv.next
EXEC "txco://kv/list"
LOOP EVERY "2ms" UNTIL ._kv.next == "" MAX 50
```

There is no per-key prefix filter: the namespace *is* the prefix. Give a set
you'll want to list — subscribers, a queue — a namespace of its own.

**Listing is not cheap, and paging doesn't make it cheaper.** The store has no
cursor, so every page reads the *whole* namespace, sorts it, and returns a
window. Listing 10,000 keys 200 at a time reads the namespace 50 times. On
`redis` it is worse again: each page scans the entire keyspace, not just your
namespace. `kv/list` suits small namespaces and occasional sweeps; don't list a
large namespace on every request. `values = true` adds no store work — the
values are read either way.

## Hashes — many fields under one key

A hash is one key that holds many **fields**, each a JSON value you read and
write on its own. Two requests that write different fields of one hash don't
overwrite each other, as they would by each rewriting one JSON object with
`kv/set`.

```txcl
# one field
WITH key = "reader:42", field = "city", value = "Oslo"
EXEC "txco://kv/hset"

# many, all or none: ._seen was built by an earlier op, {"book-1": 3, "book-2": 1}
WITH key = "reader:42", fields = ._seen
EXEC "txco://kv/hset"

# a counter in a field
WITH key = "reader:42", field = "opens", into = ".opens"
EXEC "txco://kv/hincr"

# everything, in one read
WITH key = "reader:42", into = "_reader"
EXEC "txco://kv/hgetall"
#   ._reader = {"fields": {"city": "Oslo", "book-1": 3, "book-2": 1, "opens": 1}, "count": 4}
```

**When to use one.** Use a hash for facts about one thing that you read
together: it takes one read, where `kv/list` reads a whole namespace and
`kv/mget` needs to know the names. Use separate keys when each value needs its
own expiry, `kv/cas`, or a listing: there is no op that lists the hashes in a
namespace, so keep the names somewhere if you'll need them.

- **A hash and a value of the same name are separate.** `kv/set key="x"` and
  `kv/hset key="x"` never touch each other, and `kv/get`, `kv/delete` and
  `kv/list` don't see hashes. Remove one with `kv/hdrop`.
- **Field names follow the rules for keys**: up to 256 bytes, no `/`. A name with a dot
  in it, such as an email address, is stored fine but is awkward to reach by
  path, so read it with `field = …`, or use `kv/hscan`'s rows.
- **`ttl` is for the whole hash, not a field.** `kv/hset`, `kv/hadd` and
  `kv/hincr` with a `ttl` set the hash to expire that many seconds from now;
  without one they leave its expiry as it is. `kv/hadd` only does so when it
  adds. A hash never given a `ttl` stays until you drop it.
- **At most 200 fields** in one `kv/hset`, `kv/hget` or `kv/hdel`; above that the
  whole call is refused, as is one with a bad field name or value.

**`kv/hget`** with one `field` puts its value at `into`, and takes a `fallback`,
as `kv/get` does. With `fields`, an array of names, it writes
`{fields: {name: value}, count}`; a field the hash doesn't have isn't there.

**`kv/hadd`** writes `{added, full}`. Exactly one of any number of callers
adding the same field gets `added: true`, so it records something once. `max`
caps the hash: when it already holds that many fields, nothing is written and
`full` is true.

```txcl
WITH key = "event:9:guests", field = .user, value = true, max = 50, into = "_rsvp"
EXEC "txco://kv/hadd"
```

**`kv/hincr`** is `kv/incr` for a field: any number of callers at once all count.
It fails on a field that isn't an integer. `ttl_from = "first"` sets the hash's
expiry only if it has none yet.

**`kv/hdel`** writes `{removed}`, how many of the fields were there.

**`kv/hgetall`** reads the hash as it was at one moment. It refuses one with more
than 200 fields rather than return part of it. Page through a larger one:

```txcl
WITH key = "event:9:guests", after = ._kv.next
EXEC "txco://kv/hscan"
LOOP EVERY "2ms" UNTIL ._kv.next == "" MAX 50
#   ._kv.rows = [{"field": "ada", "value": true}, …]
```

Stop on `next == ""`, never on an empty page. On `redis` the fields come in no
order, `limit` (default and maximum 200) is a hint, so a page can be larger or
empty, and a field can appear twice if the hash changes while you read it. On
`boltdb` pages are exact and sorted. Code that allows for the first works on
both.

## Notes

- KV ops pay normal [fuel](./fuel.md) and appear in [traces](./trace.md).
  `kv/mget`, `kv/list` with `values = true`, `kv/hget` with `fields`,
  `kv/hgetall` and `kv/hscan` also pay 100 fuel per MiB of values returned, and
  `kv/mset` and `kv/hset` 100 per MiB written — rounded up, so any such
  call that moves a value pays at least 100.
- Values over `--kv-max-value-bytes` (default 64 KiB) are rejected.
- With `boltdb` each chassis keeps its own store; switch to `redis` when several
  chassis must share state.
