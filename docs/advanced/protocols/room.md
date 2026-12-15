# Rooms — talk to your stacks from a terminal

_A room is a named, shared conversation a tenant's people post into. Each message
becomes an ordinary event, `@src == "room"`, that runs through the tenant's `_room`
stack like a web request or a mail does; what the stack answers is the reply. There is
no separate assistant path: a room message is traced, metered and checked like any
other run._

## Send a message

```sh
thanks --room support "why did ticket 184 fail?"    # one-shot: prints the reply
txco room --room support "why did ticket 184 fail?" # the same; thanks is txco room
thanks --room support                               # the live feed: type to send, Ctrl-D to leave
```

`thanks` is the `txco` binary under a second name. With no `--room` the room is
`general`. `--tenant`, `--profile` and `--addr` pick the tenant and chassis as the
other commands do.

Over the admin API, a message is `POST /v1/tenants/{tenant}/rooms/{room}/messages`
and the feed is `GET /v1/tenants/{tenant}/rooms/{room}/stream` (server-sent events).
Any member of the tenant may post to and read its rooms.

## From a program: one line in, one line out

From a pipe, `thanks` takes each line of stdin as a message, and writes each reply
as a line of stdout. A message nothing answers writes nothing; one that fails is
said on stderr, and the next goes on. Messages go one at a time: each is sent once
the one before it has been answered.

```sh
program | thanks | other-program
```

A program's lines go to the room `pipe` unless `--room` names another, so they stay
apart from `general`, where people type, and a stack's rules tell the two apart by
`@room.name` without anyone naming a room.

A stack that answers a program answers in one line: `EMIT .text = &to_json(...)`
does. A program can send JSON the same way, a line at a time, and a rule parses it:
`EMIT .msg = &try_json(@room.text)` hands it to the scopes after.

`txco pipe [<dir>]` does the same with no tenant at all. It starts a chassis of its
own (only the admin head, where the room inlet is, on a free port), loads the
workspace's `_room` stack and no other, and stops the chassis when stdin ends:

```sh
echo hello | txco pipe examples/room-hello         # echo: hello
```

stdout carries only replies; the chassis's log and state are in
`<dir>/.txco/pipe/` (`--keep-data=false` for a scratch directory instead). It
answers within about a second the first time and after an edit, and within a fifth
of a second otherwise. The same stack runs on a tenant unchanged: `txco push _room`
it there and read the pipe with `thanks`. A chat client that runs a bot as a
program, messages in and replies out, can run `txco pipe ./mybot` as that
program.

## The event

The chassis routes every room message to the tenant's `_room/0`; no hostname binding
is involved. A tenant with no `_room` stack gets no reply, as an unrouted request
gets a 404. The rule sees:

| Field | What |
|---|---|
| `@room.text` | The message |
| `@room.name` | The room |
| `@room.actor` | Who posted it |
| `@room.message_id` | The message's id |
| `@room.tenant` | The tenant |
| `@room.source.kind`, `@room.source.command` | Where it came from (`cli`, `thanks`) |

The reply is whatever the stack leaves at `.text`:

```txcl
# OPS/_room/100/echo.txcl
WHEN @src == "room"
  EMIT .text = &concat("echo: ", @room.text)
```

Replace the echo with real work: a model, a lookup, a hand-off to a person.

## The feed and its history

Both the message and the reply are published to the room's live feed, so everyone
watching sees them as they happen. The feed keeps a short backfill of recent
messages for someone who just joined; the record of a room is its runs, in the
[trace](../trace.md) like any other event (`txco trace last`).

On one node the feed is in process. A fleet needs a relay so a message posted to one
node reaches watchers on another: `--room-relay` names one a build registers. Open
core ships none, so the default (empty) is single-node.

## Example

[`examples/room-hello`](../../../examples/room-hello) — the echo stack above, ready to
`txco apply`.
