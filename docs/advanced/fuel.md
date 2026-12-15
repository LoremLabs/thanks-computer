# Fuel and TTL — loop and cost budgets

_Operator reference for the per-request budget guards: how the chassis
stops runaway loops and expensive work, and how to read the errors when
it does._

Every request carries two budgets, working as a pair:

| Guard | Envelope field   | Question it answers      | Exhaustion error           |
| ----- | ---------------- | ------------------------ | -------------------------- |
| TTL   | `_txc.ttl`       | "Is this a loop?"        | `txcl_scope_ttl_exhausted` |
| Fuel  | `_txc.fuel_used` | "Is this expensive work?"| `txco_fuel_exhausted`      |

The two codes are deliberately distinct so an operator can tell a loop
from costly-but-legitimate work at a glance. Implementation:
`chassis/processor/budget.go`.

## TTL — the hop counter

`_txc.ttl` is a countdown, decremented once per stage entry (every
scope advance, `@goto`, or stage-jump `EXEC`, `goto://` or unschemed). It starts at
`--op-scope-ttl-max` (default `500`); `0` disables the guard.

A [call](./calls.md#depth-and-fuel) (`call://`, or a capability answered in
process) counts on a countdown of its own, started at the same ceiling: the
guard is for the shape of one flow, and a sub-flow is one. The request's
countdown is not touched by the frames it calls; depth (8) bounds the
total.

A rule may voluntarily *lower* its remaining budget —
`EMIT @ttl = 20` before entering a polling loop — but can never raise
it (the IP-TTL idiom: writes are clamped to the current value). Use
this to give a known-risky subflow a tight sub-budget without touching
the chassis-wide cap.

## Fuel — the work meter

`_txc.fuel_used` counts up against `--max-fuel-per-request` (default
`100000`; `0` = unlimited). Costs are weighted per action:

| Action                       | Fuel        |
| ---------------------------- | ----------- |
| Entering a scope             | 10          |
| `EXEC` dispatch              | 25          |
| A jump written by a rule with no `EXEC` (`EMIT @goto`, or `SET @goto` after `SELECT`) | 25 (the jump is its dispatch, so it costs what `EXEC "goto://…"` does) |
| `LOOP` pass                  | 25 (the EXEC cost, once per pass) |
| `call://` | 25 for the dispatch; then the callee's scopes and ops at these rates, on the same ledger ([calls](./calls.md)) |
| Nano-op compute, per ms      | 10, or `--fuel-compute-per-ms` |
| `workspace://` wall clock, per started 100 ms | 1 (10 a second) |
| Secret materialization       | 100         |
| Repeated stage transition    | 50          |
| Blob put / get, per MiB moved | 100        |
| Notebook read / export, per MiB returned | 100 |
| KV mget / list with values, per MiB returned; mset, per MiB written | 100 |
| `txco://html/extract`: the fetch, on top of the dispatch; per started MiB downloaded; per started ms parsing and matching | 50; 100; 10 |
| `txco://html/read`: the same three charges, the last per started ms parsing and rendering | 50; 100; 10 |
| `txco://web/search`: the request, on top of the dispatch and the 100 for reading the tenant's key (175 a search) | 50 |
| `txco://web/feed`: the same three charges as `html/extract`, the last per started ms reading the feed | 50; 100; 10 |
| `txco://push/apns`: the push, on top of the dispatch and the 100 for the key (175 a push) | 50 |
| TCP connection accepted (`--tcp-conn-fuel`) | 100 |
| TCP bytes through a connection, per MiB (exact, not rounded up) | 100 |

Calibration: 1 fuel ≈ 100 µs of typical chassis work. So a 1 ms
nano-op costs 35 total (25 dispatch + 10 compute); an op wrapping a
1-second LLM call costs ~10,000 — meaning the default cap tolerates
roughly ten such calls per request before cutting off.

A `workspace://` exec is charged a thousand times less than nano-op
compute for the same wall clock, because the provider's machine does the
work while the chassis holds a socket: a 4 second exec is 40 fuel, a 15
minute one 9,000. It is still the meter that bounds long work — a
subsystem whose own caps are loose (a page limit, a time limit) is meant
to run until it is too expensive, not until it hits an arbitrary
number. An attach or connect lease heartbeats at the same rate and bills
per heartbeat rather than spending one request's budget.

A TCP connection's own cost has no run to be counted in, so it is
carried onto the connection's **next** run as that run's starting
`_txc.fuel_used` — see [tcp](./protocols/tcp.md#fuel).

The final fuel value is logged on the per-request `usage` line
(`fuel=N`) — single-tenant deployments can ignore it; tenant-aware
deployments aggregate it for quota or billing.

A tenant can also give part of its work a fuel budget of its own — so much
per hour, day or month for one customer, agent or feature — with
[allowances](./allowances.md). A request that enters one has its ceiling
lowered to what the allowance has left.

## Weighing compute

Compute is the one cost with a setting of its own. At the built-in 10 a millisecond, one unit of fuel is 100 µs of chassis work, and a compute that runs to a 2-second wall costs 20,000: a fifth of the default ceiling for one step. The same two seconds on a workspace cost 20, and a model call costs 25 whatever its size.

That ratio was set when a compute had 250 ms. A tenant whose stacks are mostly compute, an agent loop for one, then spends most of its fuel on its own plumbing. Measured on such a run: 135 compute steps taking 8 seconds were 56% of its fuel, 55 seconds on its workspace under 1%.

`--fuel-compute-per-ms` lets an operator weigh it. It changes what a request costs and so what a fuel ceiling allows: lower the rate and the same `--max-fuel-per-request` admits more compute. Where fuel is billed, it changes the bill.

## Repeat transitions: backpressure before the kill

The chassis keeps a per-request seen-set of stage transitions
(`"from->to"`, carried as `_txc._seen`). The first time a transition
happens it's free; every repeat charges 50 fuel **and** sleeps
`--op-repeat-penalty-ms` (default `20`, `0` disables) before
proceeding. A tight loop therefore degrades gracefully — it slows
down, burns fuel measurably, and shows up in traces — rather than
spinning the CPU until the hard cap lands.

An in-op loop (the `LOOP` clause, see
[txcl](./txcl/txcl.md#loop--repeat-an-op)) is not a stage transition:
no TTL tick, no repeat charge, no penalty sleep. Each pass pays the
EXEC cost, and the loop checks the fuel ceiling between passes and
stops with `stop: "fuel"` instead of running to `MAX` — the
accumulated output is kept and the next scope entry raises the
exhaustion as usual. Its governors are `MAX` (default 10, capped by
`--op-loop-max`), `EVERY` (the pause between passes, default 50ms,
floor 2ms), and the op's `WITH timeout` (default `--loop-timeout`).

## Envelope mechanics

All three fields (`_txc.fuel_used`, `_txc.ttl`, `_txc._seen`) ride the
envelope, so budgets propagate through `@goto`, `EXEC` stage jumps,
continuations, and deferred-join fan-out the same way `_txc.tenant`
does — a flow can't shed its budget by jumping stacks. They are
stripped from the response before it reaches the inlet client (after
the fuel value is captured for usage accounting).

A [call](./calls.md) spends the same budget: the callee's scopes and ops
charge the request's ledger, and exhaustion inside the callee ends the
callee (its result says so) and then the request at its next charge. The
repeat-transition history is the one thing a call keeps to itself — each
call starts with an empty one — so a sub-flow called twice in one request
pays no repeat penalty for being the same sub-flow, while a tight loop
inside one call still does.

## Reading an exhaustion

Both errors return a structured JSON payload as the request's final
response, including the stage where the request gave up and the last
three transitions — usually enough to spot the cycle without opening a
trace:

```json
{"code":"txco_fuel_exhausted","max_fuel":100000,"fuel_used":100025,
 "last_stage":"billing/0","last_transitions":["retry/0->billing/0","billing/0->retry/0","retry/0->billing/0"]}
```

```json
{"code":"txcl_scope_ttl_exhausted","max_ttl":500,"consumed":500,
 "last_stage":"poll/0","last_transitions":["poll/0->poll/0","poll/0->poll/0","poll/0->poll/0"]}
```

For the full step-by-step picture, pull the [trace](./trace.md) for
that rid.

An exhausted request still bills what it burned: the chassis stamps
`_txc.fuel_used` and the routed `_txc.stack` onto the payload, so the
`usage` line counts the request at its real cost against the stack that
ran it, and strips the fuel before the client sees the body.

## Apply-time lint: catching typos before runtime

The runtime guards always catch loops eventually; `txco apply` also
lints the assembled stack for the unambiguous mistakes
(`chassis/cli/loop_lint.go`):

- **Unconditional self-loop** — a rule with no `WHEN` and no
  `EMIT @halt` that `@goto`s or `EXEC`s back into its own
  `(stack, scope)`. Usually a typo: `@goto = "self/0"` meant as
  `"self/1"`.
- **Unconditional 2-stack ping-pong** — stage A unconditionally points
  to B, and B unconditionally back to A.
- **`LOOP` mistakes** — a predicate that already holds before the op
  has run (`== false`, `!= true` — a missing path reads as false), a
  `MAX` above the default ceiling, an EXEC scheme the loop does not
  admit yet, or an unconditional `@halt` sibling at the same stage that
  cuts the loop at its first pass. (A LOOP with no EXEC, on
  `txco://noop`, on a stage jump, or with `mode = "async"` is a parse
  error, not a warning.)

Warnings only (printed to stderr; `apply` proceeds). The lint is
deliberately conservative: conditional state-machine loops and
intentional polling pass unflagged — those are the runtime guards' job.

## Flags

| Flag                     | Default  | Meaning                                  |
| ------------------------ | -------- | ---------------------------------------- |
| `--max-fuel-per-request` | `100000` | Fuel cap; `0` = unlimited                |
| `--fuel-compute-per-ms`  | `10`     | Fuel for each millisecond a compute runs; at least 1 |
| `--op-scope-ttl-max`     | `500`    | Starting hop budget; `0` = disabled      |
| `--op-repeat-penalty-ms` | `20`     | Sleep per repeated transition; `0` = off |
| `--op-loop-max`          | `1000`   | Ceiling on `LOOP … MAX`; `0` = none      |
| `--loop-timeout`         | `60s`    | Default timeout for a `LOOP` rule        |
