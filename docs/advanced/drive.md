# Drive

A stack can keep a **mutable document space** — a folder tree a person
mounts in Finder, syncs with rclone, or that a pony's documents live in —
under a collection the `webdav` personality serves at
`https://<host>/drive/` and the `txco://drive/*` ops write and read. `FILES/`
is a stack's `/usr/share`: deployed with the code, public. Blobs are its
`/var/lib`: named content, permissioned, over the immutable content store.
The drive is its `/home`: files with paths that clients rename, rewrite and
delete, where the thing that stays fixed is the **resource id**.

> A path is where a resource is. A resource id is which resource it is.
> An etag is which version of it you have.

Three storage planes, then, and the drive is the only mutable one. Bytes
live in an ordinary object store (a directory in open core; S3 in the
hosted build) under keys the store mints, one per version, never
rewritten. Names, hierarchy, sizes, etags and the change sequence live in a
SQL index (a SQLite file in open core; Postgres in the hosted build). A put
streams the body to a fresh object first and writes the row second, so an
object without a row is an orphan the sweeper reclaims — never a row
without bytes.

## Identity

| fact | field | changes when |
|---|---|---|
| which resource | `resource_id` (`dr_…`, minted once) | never — a rename keeps it; delete + recreate mints a new one |
| where it is | `path` (below the collection root, NFC, `/`-joined) | move |
| which version | `etag` (sha256 of the current bytes; `""` for a directory) | every content change |
| when, in order | `modseq` (the collection's `sync_token` at the row's last change) | every change to the row |

A consumer that keys on the resource id survives renames; one that keys on
the etag re-processes every content change; one that remembers a
`sync_token` and asks `drive/list since = <token> include_deleted = true`
learns every change since, deletions included, in one page.

Deleted resources leave a **tombstone** (their row with `deleted_at` set
and a bumped `modseq`) for `--drive-tombstone-retention` (7 days) so a
`since` listing can report the deletion; the path is free at once, and the
bytes are reclaimed after `--drive-sweep-grace` regardless, unless the
collection keeps what it was (below): then the bytes of a deleted or
replaced file stay for as long as it keeps.

## Collections and accounts

A **collection** is a named folder tree of the tenant (`name` is a URL
segment; a pony's collection is its slug). An **account** is a Basic-auth
login for the `webdav` head — `<local>@<domain>` where the domain is a
verified hostname or delegated zone of the tenant, the same rule the
calendar and contacts heads apply, so usernames are globally unique by
construction — bound to exactly ONE collection, which is the root the
login sees. The account holds no password: its username signs in as its
`principal`, with a [credential](./users.md#credentials) whose scopes name
the drive (`drive:<collection_id>:*`). The same credential can open the
pony's mailbox, calendar and contacts too, if its scopes name them.

```txcl
EXEC "txco://drive/collection" WITH name = ._pc.slug, into = "_dc"
EXEC "txco://drive/account"
  WITH username   = ._imapacct.username,
       principal  = &concat("pony:", ._pc.slug),
       collection = ._pc.slug,
       into       = "_drvacct"
# → _drvacct = {username, created, principal, collection_id, collection, mount: "/drive/paris/"}
```

## Operations

All thirteen are `txco://drive/*`, tenant-scoped, and answer at `into` (default
`_drive`, private to the flow). Errors are `<into>.error.{code, message}`
with the op's own result absent — handle with `WHEN ._drive.error`. A
collection is always addressed by `collection` (its name); a resource by
`path` or, where noted, `resource_id`.

| op | WITH | result |
|---|---|---|
| `drive/collection` | `name`; `remove` (+ `force` to remove a non-empty one); `policy` (what a CLIENT may do, by subtree — see below); `links` (other collections shown inside this one, each at a folder — see below); `keep` (how many seconds the collection keeps what it was — see below) | `{id, name, sync_token, bytes_used, resource_count, created, policy?, links?, keep, kept_from?}` or `{name, removed}` |
| `drive/collections` | `after` (a collection's name), `limit` (≤ 500, default 200) | `{items[], count, next}`: the tenant's collections by name, each `{id, name, sync_token, bytes_used, resource_count, keep, kept_from?, bytes_kept}`. `bytes_kept` is what its past holds beyond its live files. It is how a stack that looks after many collections finds them all |
| `drive/account` | `username`, `collection` (on create), `principal` (on create); `status` `active` \| `disabled` | `{username, created, principal, collection_id, collection, mount}` |
| `drive/put` | `collection`, `path`; `from` XOR `value` XOR `from_sha` (a sha256 the tenant already holds in the blob store — streamed, not buffered, so the op cap does not apply) XOR `from_body = true` (the web request's body, inline or [kept by reference](./protocols/web.md#a-large-body-by-reference); a referenced one is streamed, and the op cap does not apply); `encoding` `base64` (default) \| `utf8`; `content_type`; `if_match`, `if_none_match` (an etag, an RFC 7232 list of them, or `*`); `parents` (create missing ancestors) | `{resource_id, path, etag, size, created, noop, modseq}` — `noop` when the bytes were already there |
| `drive/get` | `collection`; `path` XOR `resource_id`; `encoding` `base64` (default) \| `utf8` \| `auto`; `max_bytes` | `{resource_id, path, name, etag, size, content_type, modseq, content, encoding}` |
| `drive/stat` | `collection`; `path` XOR `resource_id` (`path = ""` is the root) | `{exists, resource?}` — a miss is a result |
| `drive/list` | `collection`; `path` (a directory, `""` = root); `recursive`; `since` (a sync token; implies recursive); `include_deleted`; `hidden` (default `true`; `false` leaves out everything below `path` that has a path segment beginning with a dot, such as `.history/` or `.DS_Store`, before `limit` counts); `limit` (≤ 1000, default 200); `after` | `{items[], count, next, sync_token}` |
| `drive/delete` | `collection`; `path` XOR `resource_id`; `if_match` (as `drive/put`) | `{deleted, resource_id?, path?, kind?, modseq?}` — a miss is `{deleted: false}`; a directory takes everything below it |
| `drive/mkdir` | `collection`, `path`; `parents` | `{resource_id, path, created, modseq}` — an existing directory is `created: false` |
| `drive/move` | `collection`, `path`, `to`; `overwrite`; `parents` (for `to`) | `{resource_id, path, from, kind, etag, modseq}` — the id is kept |
| `drive/copy` | `collection`, `path`, `to`; `overwrite`; `parents` | the same shape; a NEW id (every descendant too) |
| `drive/sign` | `collection`; `path` XOR `resource_id`; `ttl` (seconds, default 600, at most 3600); `filename` (the name the download is served under — a bare name, no slashes, up to 255 bytes; the document's own name otherwise) | `{url, expires_at, ttl, resource_id, path, name, filename, size, content_type, sha256}` — a short-lived URL for that exact document; see [signed URLs](#signed-urls-a-file-by-reference) |
| `drive/send` | `collection`; `path` XOR `resource_id`; `filename` (as `drive/sign`); `cache_control` | answers the web request with the file and halts; see [sending a file](#sending-a-file) |

Every item of `list`, and `stat`'s `resource`, is
`{resource_id, kind (file | dir), path, name, parent, size, content_type,
etag, modseq, created_at, updated_at, deleted?, deleted_at?}`.

Bytes through the ops are buffered JSON, capped by `--drive-op-max-bytes`
(32 MiB): a larger file is stored and served by the head but an op reads it
only up to the cap (`txco_drive_too_large`, or lower with `max_bytes`).
`put` and `get` pay `FuelCostDrivePerMiB` per MiB moved on top of the
dispatch fuel (`sign` pays it for the read it authorizes, `send` for the
file it sends); the head is not fuel-metered.

Error codes: `txco_drive_{no_tenant, disabled, invalid_arg, not_found,
exists, no_parent, is_directory, not_directory, precondition, quota,
too_large, cycle, not_empty, username_taken, domain_not_owned,
sign_unavailable, unsupported, store}`. `unsupported` is a `send` with no
web response to answer.

## Signed URLs: a file by reference

`drive/get` puts a file's bytes IN the run, base64, under the op cap. That
is the wrong shape for a document on its way to something outside the
chassis — a parser, a transcoder, a model that takes a URL: the bytes ride
every envelope between the read and the call, and a large file cannot make
the trip at all. `drive/sign` hands out a reference instead:

```txcl
EXEC "txco://drive/sign"
  WITH collection = ._ing.slug, resource_id = ._ing.resource_id, into = "_sig"
# → _sig = {url: "https://…/_txc/signed/v1.…", expires_at, ttl: 600,
#           resource_id, path, name, size, content_type, sha256}

EXEC "op://parse_doc"
  WITH content_url = ._sig.url, content_sha256 = ._sig.sha256, …
```

The URL answers `GET` and `HEAD` (ranges included) on the web head, with no
other credential: **whoever holds it can read that document until it
expires.** What keeps that narrow:

- **One document, exactly.** The URL names the file's content (`sha256`) as
  well as its address. If the file is rewritten the URL answers `410 Gone`
  — it never reads bytes that were not there when it was signed. A rename
  keeps the `resource_id`, so the URL survives it; a delete ends it.
- **Short-lived.** Ten minutes by default, an hour at most. The fetch must
  *start* inside the window; a download already streaming is not cut off.
- **Nothing to guess.** Malformed, forged, expired, deleted, and "that
  tenant is suspended" are the same bare `404`.
- **Inert.** The path answers on every ordinary hostname the web head
  serves, so the response is always an attachment — `nosniff`, sandboxed,
  `no-store` — and can never render as a page on someone's origin. The
  attachment is named: `Content-Disposition: attachment; filename="…";
  filename*=UTF-8''…` carries the document's own name, or the `filename`
  the signer chose (a file stored under an id, served under its name). A
  browser following a link to the URL saves it under that name; an `<img>`
  pointing at it still renders.
- **Stateless.** The token is the claims and an HMAC under a key derived
  from the secret store's master key; nothing is stored, and any node of a
  fleet sharing that key serves any node's URLs. No master key on the node ⇒
  `txco_drive_sign_unavailable`. Rotating the master key ends every live URL.

The fetcher should verify what it received against `sha256`: the URL
guarantees it, but the fetcher is the one who can prove it.

Treat the URL as a secret for its lifetime. The chassis keeps the token out
of its access log (`/_txc/signed/<redacted>`), but the op's result is part of
the run like any other value — it appears in the trace — so keep `ttl` short
and `EMIT @delete` the URL once the call that needed it has been made.

`--signed-url-base` is the public origin the URLs are minted on
(`https://files.example.com`): any name that reaches the web head works,
because the token, not the hostname, decides what is read. Empty derives
from `--continuation-callback-base-url`, then `--fqdn` and the web
listener, which is right for a single node and rarely right behind a proxy.

## Sending a file

To answer a web request with a drive file, send it. The run carries only a
reference; the web head opens the bytes and writes them once the run is over.

```txcl
# scope 100 — /files/<id>, for whoever the stack decided may have it
WHEN @src == "http" && @web.req.url.path == "/file" && ._may.read == true
  WITH collection = ._may.collection, resource_id = ._may.resource_id,
       filename = ._may.name, into = "_sent"
  EXEC "txco://drive/send"

# scope 200 — only reached when there was nothing to send
WHEN ._sent.error.code =~ /./
  EMIT @web.res.status = 404, @web.res.body = "", @halt = true
```

Three ways to hand over a file, and when each fits:

| | Use it when |
|---|---|
| `drive/send` | the request's own client is to receive the file: a download, an image on a page. One request, an `ETag`, a 304 that opens no bytes. |
| `drive/sign` | something outside the chassis fetches it (a parser, a model that takes a URL), or the file must be fetched without the stack's session. |
| `drive/get` | an op needs the content itself. As a way to serve a file it is heavier: the bytes ride the envelope as base64 through every later scope, and into the trace. |

- **The answer** is a 200 with the file's content type, an `ETag` (its
  sha256), and your `cache_control`. A request that already has it
  (`If-None-Match`) gets a 304, and no bytes are opened. `HEAD` gets the
  headers.
- **A range request** (`Range: bytes=…`) for one range gets a 206 with just
  those bytes, and the run pays for those bytes alone, per MiB. The op
  decides the range, so what is charged and what is sent are the same. A
  range outside the file is a 416. Several ranges in one request, a
  malformed header, or an `If-Range` that names another version get the
  whole file, which is always a correct answer. A resumed download and a
  viewer that reads a file in pieces both work.
- **It is always inert**, as a signed URL's answer is: an attachment
  (`Content-Disposition`, named after the document or your `filename`),
  `nosniff`, and `Content-Security-Policy: sandbox; default-src 'none'`. A
  drive file is whatever somebody put there, and this answers on your
  stack's own origin, where an HTML or SVG file shown inline would run as
  your site. The web head sets these itself, so a rule cannot turn them off.
  A link to it saves the file; an `<img>` pointing at it still renders.
- **`cache_control`** defaults to `private, max-age=0, must-revalidate`: the
  client keeps it and asks each time, so your rules decide access on every
  view and an unchanged file costs a 304. The node keeps nothing of a drive
  file, whatever this says.
- **Who may have it is yours to decide** in the rule's `WHEN`. The op checks
  only that the collection is the tenant's.
- **A file that is missing, or a directory,** is `<into>.error` and does not
  halt, so a later scope can answer instead.
- **A file rewritten** between the op and the write, or a store that fails
  then, is a 503 with `Retry-After`, which nothing caches: the answer never
  carries other bytes under the ETag the run chose. The stack can't answer
  in its place.
- **It needs a web response to answer**: from another source, inside a
  `call://`, or once a streamed response has begun, it is
  `txco_drive_unsupported`.
- **An older chassis has no such op**, so the chassis deploys before a stack
  that uses it.

## Reserving a subtree for the stack

A drive can have two writers with different jobs: the person at the mount,
and the stack that curates what the person dropped. A collection's `policy`
says which verbs a **WebDAV client** may use on which subtree, so a folder
the stack owns is not rewritten by a client that thinks it knows better.

```txcl
EXEC "txco://drive/collection"
  WITH name   = "paris",
       policy = &object("Knowledge", &object("write", "deny"))
```

That reads as: a client may list, read, rename, delete and make folders
under `Knowledge/`, but may not write a file's **content** there. Verbs are
`write` (PUT a file), `create` (MKCOL), `delete`, `move_in` and `move_out`
(the two halves of a MOVE; a COPY is judged at its destination). Modes are
`allow` and `deny`; an unnamed prefix, verb or mode allows, so a policy only
names what it refuses. The longest matching prefix decides, so a refused
tree can readmit one folder inside it. Passing `policy` again replaces the
whole thing and `&object()` clears it; leaving it out never disturbs one.

**The policy binds the head, never these ops.** `txco://drive/*` talks to
the store directly and is never checked, which is exactly what lets a stack
keep filing into a tree its clients may only read. It is therefore not a
boundary between principals — one account is bound to one collection, so
there is only ever one client — but a division of labour. A typo in a verb
or mode is refused at the write door rather than ignored, because a policy
that fails open would allow precisely what its author meant to refuse.

Client bookkeeping is exempt from `write`: a dot-file (`.DS_Store`, and the
`._name` AppleDouble sidecars macOS writes into every folder it merely
displays) is always allowed, or browsing a reserved folder in Finder would
be a stream of error dialogs.

## Keeping what a collection was

A delete is final and a put over a file forgets the old bytes, unless the
collection is told to keep:

```
WHEN …
  WITH name = "paris",
       keep = 604800,
       into = "_drvcoll"
  EXEC "txco://drive/collection"
# → _drvcoll = {…, keep: 604800, kept_from: "2026-12-14T12:00:00Z"}
```

`keep` is a number of seconds. From then on the collection can be read
**as it was at any second** of that window. Nothing is copied on a timer:
each change records the state it ends, and a view of a time is put together
when it is asked for. A drive nobody changes stores nothing more.

| what a change ends | what is recorded | what it holds |
|---|---|---|
| a put over a file | the old version | the old bytes |
| a delete (a file, or a folder with everything in it) | each of them | the files' bytes |
| a move | the path it left | nothing: the bytes are the live file's |
| a move or copy that overwrites | what was at the destination | its bytes |

Every writer records, a stack's ops and a WebDAV client alike, because a
view of the past is only right if every change is in it. A live file keeps
its `resource_id` through all of it, and `drive/list since` never shows a
kept version.

- **Given again, it changes nothing.** A stack sets it on every ensure;
  the collection's past does not begin again. Left out, it stays as it is.
- **`kept_from` is when the collection's past begins**: when it was first
  told to keep. A time before it is refused. It moves forward when `keep`
  is raised long after (the states the old window had let go are not
  claimed back) and when the past is cut for space.
- **`0` turns it off** and drops what was kept; the bytes go at the next
  sweep.
- **The operator bounds it.** A `keep` over `--drive-history-max` (30 days)
  is brought down to it, and the answer's `keep` says what was set. A
  chassis from before this ignores the argument and answers no `keep`.
- **The bytes a past holds are outside `bytes_used`** (they are
  `bytes_kept` in `drive/collections`) and
  `--drive-max-collection-bytes`. `--drive-history-max-bytes` (1 GiB a
  collection) bounds them: over it, the sweeper shortens that collection's
  past from the far end until the newest states fit, and `kept_from` moves
  to where it now begins. A view is never given holes: before the new
  beginning it is refused, after it it is whole.
- **Deleted is not gone** while the collection keeps. Whoever can read the
  collection can read what was in it, for the whole window, and nothing
  empties it early except `keep = 0`.
- **Times are whole seconds,** the collection's own, and they never run
  backwards: a change is stamped under the collection's lock, with the
  clock or the collection's last stamp if that is later. A view at a time
  is the collection after every change stamped at or before it. A change
  that began and ended within one second leaves nothing to show.
- **A rolling deploy cannot leave a wrong past.** A node from before this
  changes a collection without recording; the next node that records sees
  it and begins that collection's past again there.

The WebDAV head shows it: `.snapshot/<time>/` at the top of the collection
is the whole drive as it was at that second, read-only
([webdav](protocols/webdav.md#the-drive-as-it-was-snapshot)). A stack does
not read the past itself yet: there is no op for it.

## Linking collections: one login, several drives

An account sees ONE collection. When one person should reach several — a
collection of their own beside the ones it gathers — the collection they
sign in to can **link** the others, each at a folder of its tree:

```txcl
EXEC "txco://drive/collection"
  WITH name  = "home",
       links = &object("teams/red", "red", "teams/blue", "blue")
```

A login bound to `home` then sees `teams/red/` as collection `red`'s root
and `teams/blue/` as `blue`'s; `teams/` itself is shown as a folder holding
them (it need not exist in `home`). Every request below a link is the
LINKED collection's, exactly as if its own account had made it:

- the bytes land in it, its quota counts them, and its mutation events are
  the ones a `_scheduled` stack sees — so whatever files or indexes what
  arrives in `red` does so for a drop through `home` too;
- its policy holds there: a subtree `red` refuses its clients is refused
  through the link;
- a COPY from one collection to another is a copy into the destination (new
  ids, its quota, its events); a MOVE between two is that copy and then a
  delete of the source, so what arrives has new ids there too (a `created`
  event in one collection, a `deleted` one in the other);
- the link itself, and a folder of `home` that holds one, can't be deleted,
  moved, replaced or written to (`403`/`405`): that would take a whole
  collection with it.

A real resource of `home` at or below a link's path is hidden by the link. A
link may name a collection that doesn't exist yet: nothing is shown there
until it does. Links don't nest, and there are at most 1000.

Like a policy, **links bind the head, never the ops**: `txco://drive/*`
addresses each collection by its own name and never follows a link. Passing
`links` replaces them all, `&object()` clears them, leaving it out never
disturbs them. A link is a grant — whoever signs in to `home` reaches `red`
and `blue` — so a stack links only what that login may see.

## Mutation events

Every committed mutation is reported to the tenant's `_scheduled` stack as
one scheduled event, due now, when the node has a scheduled store: the
poller fires `_scheduled/0` with `@src == "scheduled"` and the facts under
`@scheduled.payload`:

```json
{"event": "drive.resource.created",
 "drive": {"tenant": "tnt_…", "collection_id": "dc_…", "collection": "paris",
           "resource_id": "dr_…", "kind": "file", "path": "data/brief.md",
           "etag": "…", "size": 1834, "content_type": "text/markdown",
           "modseq": 42, "at": "2026-09-16T12:00:00Z"}}
```

`event` is one of `drive.resource.{created, updated, deleted, moved}`
(`moved` also carries `from_path`). A directory move, copy or delete
reports the directory's own event first and then one event per FILE below
it, all at the same `modseq` (`moved` per file with its own `from_path`;
`created` per copied file with its new id; `deleted` per file); an
overwriting move or copy reports the replaced destination's `deleted`
events before its own. Subdirectories get no event of their own. So a
consumer that indexes files hears about every file a folder rename or
delete touched without walking the tree. The event carries no bytes: a
consumer that wants them calls `drive/get` by `resource_id`. The
idempotency key is `drive:<resource_id>:<modseq>`, so two quick writes to
one resource are two events.

With `--drive-store` and `--scheduled-store` on the SAME shared database
(the hosted build) the event row commits with the mutation; otherwise it
is enqueued after commit and boot says so.

## Configuration

| flag | default | |
|---|---|---|
| `--drive-store` | `sqlite` | index backend; `postgres` in the hosted build |
| `--drive-db-path` | `./chassis/data/drive.db` | the bundled index file |
| `--drive-objects` | `file` | object backend; `s3` in the hosted build |
| `--drive-objects-file-dir` | `./chassis/data/drive` | the bundled object root |
| `--drive-max-file-bytes` | 4 GiB | one file |
| `--drive-max-collection-bytes` / `--drive-max-resources` | 0 (unlimited) | per collection |
| `--drive-op-max-bytes` | 32 MiB | `put` / `get` through the ops |
| `--signed-url-base` | derived | public origin `drive/sign` mints URLs on |
| `--drive-sweep-period` / `--drive-sweep-grace` / `--drive-tombstone-retention` | 900 s / 1 h / 7 d | the sweeper, on `webdav` nodes |
| `--drive-history-max` / `--drive-history-max-bytes` | 30 d / 1 GiB | the longest a collection may keep what it was, and the bytes its past may hold |

An object backend implements `Put`, `Get`, `Stat`, `List`, `Delete`. It may
also implement `GetRange` (`drive.RangeReader`) to open part of an object;
the S3 backend does. The store returns every object as a seekable reader
sized from the index, so a client's `Range` is positioned before anything
is opened: a backend with `GetRange` serves only that slice, one whose
`Get` returns a seeker (the file backend) is seeked, and any other is read
from the start with the prefix discarded — correct on every backend, cheap
on the ones that matter.

The index opens on a node when `webdav` is in `--personalities` (fatal if
it fails) or when `--drive-store` names a shared backend (warn-and-continue;
the ops answer `txco_drive_disabled` until restart). The head itself is
documented in [protocols/webdav](./protocols/webdav.md).
