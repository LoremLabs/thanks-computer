<!-- nav: TXCL -->

# TXCL

The Thanks Computer Language (TXCL) is a domain specific language which controls when our operators will execute and what they will contribute to the next step in the flow. 

Every clause is optional. When present, clauses appear in this order:

```
[WHEN     <condition> | * ]                          # fire only when this matches
[SET      <path> = <value> [, …] ]                   # set fields before dispatch
[SELECT   * | <branch> [AS <path>] [DEFAULT <v>] … ] # project the op's input
[WITH     <key> = <value> [, …] ]                    # per-call chassis directives
[PRIORITY <int> ]                                    # tie-breaker among matches
[EXEC     "op:// | http(s):// | txco:// | ai://chat | mcp+https:// | workspace://" ]  # dispatch to an operation
[EMIT     <path> = <value> [, …] ]                   # overlay onto the response (after EXEC)
```

## Example

```txcl
WHEN .tz == "ams"
SET .source = "thanks-computer"
WITH timeout = 2000
PRIORITY 5
EXEC "https://timeapi.io/api/v1/time/current/zone?timezone=Europe%2FAmsterdam"
```

## Start here

The smallest resonator emits a value into the flow's next step:

```txcl
EMIT .hello = "world"
```

Every event gets `{"hello": "world"}` merged into its envelope — no condition, no dispatch.

Dispatch to an operation with `EXEC`:

```txcl
EXEC "https://timeapi.io/api/v1/time/current/unix"
```

Forward every event verbatim to the URL; the HTTP response merges into the envelope.

Add a condition:

```txcl
WHEN .tz == "ams" 
EXEC "https://timeapi.io/api/v1/time/current/zone?timezone=Europe%2FAmsterdam"
```

Now only events whose JSON has `.tz == "ams"` reach the handler.

Add a transformation:

```txcl
WHEN .x == 1
SET .source = "thanks-computer"
EXEC "http://localhost:9000/echo"
```

The handler receives `{"x": 1, "source": "thanks-computer"}` (plus the standard envelope fields `_ts`, `_txc`). `SET` before any `SELECT` modifies the input that gets forwarded.

## Clauses

A resonator has up to eight clauses, all optional, in this order:

| Clause     | What it does                                                   |
| ---------- | -------------------------------------------------------------- |
| `WHEN`     | Fire only when this matches (`*` or omitted = always)          |
| `SET`      | Set fields on the event before dispatch                        |
| `SELECT`   | Project — `*`, or a branch list (with optional `AS`/`DEFAULT`) |
| `WITH`     | Per-call chassis directives (e.g., `timeout`)                  |
| `PRIORITY` | Tie-breaker among matches at the same stage (integer)          |
| `EXEC`     | Dispatch target — `op://`, `http(s)://`, `txco://`, `ai://chat`, `mcp+https://` |
| `LOOP`     | Repeat the `EXEC` until a predicate holds ([LOOP](#loop--repeat-an-op)) |
| `EMIT`     | Overlay values onto the response, after `EXEC`                 |

## Lexical structure

### Comments

```txcl
# this is a comment to end of line
WHEN .x == 1   # trailing comments work too
```

### Whitespace

Spaces, tabs, newlines, and carriage returns are equivalent. A resonator on multiple lines is identical to the same resonator on one line.

### Keywords

Written in lower case or in capitals: both `WHEN` and `when` work, both `SELECT` and `select`, and so on (`When` does not). Four words are recognized only where the grammar expects them, in any letter case, and are ordinary identifiers everywhere else: `EVERY` and `MAX` inside a `LOOP` clause, `in` after a path in a predicate, `exists` at the start of one. So `every`, `max`, `in` and `exists` stay usable as WITH keys and path segments.

### Strings

Double-quoted, with `\"` escape for embedded quotes:

```txcl
EXEC "http://example.com/path"
SET .name = "alice \"the great\""
```

A string may span lines. For anything long (a script, a prompt, a page), keep it in its own file and pull it in with [`&include`](#including-files--include) instead of escaping it by hand.

### Numbers

Integers and floats:

```txcl
WHEN .count == 42
WHEN .ratio < 0.75
WHEN .delta == -3
```

Negatives are accepted via a leading `-` directly preceding a digit.

### Booleans and null

```txcl
WHEN .enabled == true
WHEN .draft == false
WHEN .ref == null
SET .cleared = null
```

`null` is a value anywhere a literal goes. In a `WHEN` it is compared as the empty string, so `.ref == null` also matches a missing path and `""`; to test presence itself, use [`exists`](#exists--presence).

### Arrays and objects

Literals are JSON-shaped: arrays in `[...]`, objects in `{...}` with quoted keys, nested as deep as you like, holding strings, numbers, booleans, `null`, arrays and objects.

```txcl
SET .tags = ["a", "b"]
WITH schema = {"type": "object", "required": ["reply"]}
EMIT .config = {"enabled": true, "limits": {"max": 10, "tags": ["a", "b"]}, "optional": null}
```

An object is static data: its values are literals, never a path or a function call (`{"owner": .owner}` is a parse error; build such a value with `&object`). Keys are quoted, no key repeats, and there is no trailing comma. A large or shared value is better kept in a file and pulled in with [`$[path.json]`](#file-backed-literals--pathjson).

## Conditions

- `==  !=  <  <=  >  >=` (numbers, lexical strings),
- `=~` / `!~` (regex, `/pattern/` literals),
- `in` (membership: `.status in ["a", "b"]`),
- `exists` (presence: `exists .path`, `!exists .path`),
- `&&` and `||`,
- prefix `!`, parentheses for grouping.

A comma in `WHEN` is an AND.

### `in` — membership

```txcl
WHEN .status in ["pending", "running", "complete"]
WHEN .code in [200, 201, 202]
WHEN @inspect.noun in $[inspect-nouns.json]
WHEN .role in &array("admin", "owner")
```

True when the path's value equals one element of the array. The array is a literal (scalars only: strings, numbers, booleans, `null`), a [file-backed literal](#file-backed-literals--pathjson), or a literal-arguments function call that returns an array; never a path (`.role in .allowed` is a parse error, for the same reason `WHEN` never compares two paths).

Membership is strict about types, unlike `==`: `"1"` is not `1`, `"true"` is not `true`, `1` equals `1.0`, strings compare exactly and case-sensitively, `null` matches only an explicit `null`, and a missing path is a member of nothing. An array or object on either side never matches.

Negate it in parentheses: `!(.x in [...])`. A bare `!.x in [...]` reads two ways, so it is a parse error.

### `exists` — presence

```txcl
WHEN exists .user.email
WHEN !exists @call.input.run
WHEN exists .a && .status == "ready"
```

True when the path is present, whatever its value: `null`, `""`, `0`, `false`, `[]` and `{}` all exist; only a missing path does not. The operand is a path and nothing else; `!exists` needs no parentheses.

This is not what `=~ /./` tests. That regex is true for a non-empty *string*; `exists` is true for presence. The two answer differently for `""`, `null`, `false` and `0`, so change an existing `=~ /./` to `exists` only where presence is what was meant — op by op, never by search-and-replace.

| envelope | `exists .x` | `.x =~ /./` | `.x != null` | `.x == false` | `.x == 0` | `.x != true` |
| --- | --- | --- | --- | --- | --- | --- |
| `{}` | false | false | false | **true** | **true** | true |
| `{"x": null}` | true | false | false | true | true | true |
| `{"x": ""}` | true | false | false | true | true | true |
| `{"x": false}` | true | true | true | true | true | true |
| `{"x": 0}` | true | true | true | true | true | true |
| `{"x": "a"}` | true | true | true | false | false | true |

**A missing path compares as the zero value** of whatever it is compared to: `""` against a string, `0` against a number, `false` against a boolean. So `.x == false`, `.x == 0` and `.x == ""` are true for a path that was never written, not only for one written with that value, and a rule meant to catch "the step ran and said no" also fires on every run where the step never ran. Say what you mean: `exists .x && .x == false` for "written, and false"; `.x != true` for "anything but true, including absent", which is the common intent. `txco lint` warns on a bare `== false`, `== 0` or `== ""` in a `WHEN`.


### Branch paths

A branch is `.` followed by one or more dot-separated segments. Branches use [gjson](https://github.com/tidwall/gjson) syntax — the dotted form covers the common case:

```txcl
.x
.user.email
._txc.web.req.method
```

Segments may contain hyphens, so HTTP header keys are addressable without quoting:

```txcl
.web.res.headers.content-type.0
```

For a key that contains a character the bare run can't carry — notably a literal `.` or a space — quote that segment with `."..."`. The quote characters are not part of the key; a literal `.` inside is escaped for gjson/sjson so it stays one segment:

```txcl
.a."b.c".d          # path segments: a, "b.c", d
.headers."content-type".0
```

**A segment in digits is an array index when you write.** `EMIT .rows.3 = "r"` makes `rows` an array and fills slots 0–2 with `null`; `.rows.-1` appends. That holds wherever a rule names a path to write — `SET`, `EMIT`, `LOOP SET`, `SELECT … AS`, a `WITH` key, the path argument of `&set`, and a builtin's `into` / `to` / `output_path`. Two consequences:

- A write that would pad an array by more than 65,535 slots is refused: `EMIT`, `SET`, `SELECT` and `into` drop it (logged, not fatal), while `&set`, a `WITH` key and `txco://copy` fail. Before this limit, `EMIT .a.2000000 = 1` built a 10 MB envelope.
- To use digits as an **object key** — an id, a timestamp — under something that doesn't exist yet, force it with a leading `:`. In a txcl path that needs the quotes, `.by_id.":1690000000"`; in a string path it doesn't, `&set(.o, "by_id.:1690000000", v)`. Plain digits are already a key under an object that exists in the document being written — but `EMIT` writes into the op's own response, which starts empty, so force it there.

### Regexes

Regex literals are bounded by `/`, used only as the right-hand side of `=~` (matches) or `!~` (does not match):

```txcl
WHEN .url =~ /^https?:\/\/example\.com\//
WHEN .ua  !~ /(?i)bot|spider|crawler/
```

Forward slashes inside the pattern must be escaped as `\/`. Regex syntax is Go's `regexp` package (RE2).

### String escapes

Double-quoted strings recognize the standard escapes: `\"`, `\\`, `\n`, `\r`, `\t`. Any other `\x` sequence is left as the two literal bytes (so unknown escapes don't silently disappear).

```txcl
SET .body = "line one\nline two\n"   # contains real newline bytes
```

## Shorthand

Two pieces of sugar keep common resonators compact. Both are lexer-level rewrites — the parser, AST, and runtime see ordinary tokens, so the sugars are fully interchangeable with their long forms.

### `@foo` — `._txc.` prefix

`@foo` expands to `._txc.foo` anywhere a branch path is allowed (WHEN, SET, etc.). Use it to keep chassis-control reads and writes readable:

```txcl
WHEN @web.req.url.path == "/healthz"        # equivalent to ._txc.web.req.url.path
SET @halt = true                             # equivalent to ._txc.halt
EXEC "txco://noop"
```

A leading `@` must be followed by an identifier byte (letter or `_`). `@.foo`, bare `@`, and `@1` are lex errors.

### `b64"..."` — base64-encoded string literal

`b64"hello"` is a string literal whose value is the base64 encoding of the UTF-8 bytes of `hello` (`aGVsbG8=`). String escapes apply _before_ encoding — `b64"not found\n"` encodes a real `0x0a` newline, not the two characters `\` and `n`.

```txcl
SET @web.res.body = b64"not found\n"
# the envelope ends up with ._txc.web.res.body = "bm90IGZvdW5kCg=="
```

`b64` only acts as a typed-literal prefix when _immediately_ followed by `"` (no whitespace). Anywhere else it remains an ordinary identifier.

## Including files — `&include`

`&include("path")` puts a file's contents into an op as a string literal, so a script, prompt or page can live as a plain file beside the op instead of an escaped string inside it:

```txcl
# OPS/tools/0100_SETUP/setup.txcl, with setup.sh beside it
WHEN @src == "http" && @web.req.url.path == "/setup"
  EXEC "workspace://tools/exec"
    WITH command = "bash -s",
         stdin   = &include("setup.sh")
```

It is not a runtime function. `txco` replaces each `&include("…")` with a quoted copy of the file when it reads your `OPS/` tree, so `apply`, `push`, `draft`, `dev`, `diff`, `lint`, `status` and package builds all see the expanded op, and the chassis only ever stores and runs the expanded text (as with [`op://` references](#exec--dispatch-target)). Because the replacement happens before parsing, `&include` works anywhere a string literal does, including inside `[...]` arrays and on the right-hand side of `WHEN`:

```txcl
WITH args = ["python3", "-c", &include("server.py")]
```

The rules:

- **One quoted path**, relative to the `.txcl` file's directory. `../` is fine as long as the file stays inside the op's stack directory (`OPS/<stack>/`): that is what a [package](../txco-oci-packages.md) carries, so an op never depends on a file outside its stack. Absolute paths are refused.
- **A regular file.** Symlinks are refused, since packages and uploads drop them.
- **UTF-8 text, at most 1 MiB.** A NUL byte is refused (a txcl string cannot hold one), a leading byte-order mark is dropped, and everything else, trailing newline included, is kept byte for byte.
- **Not recursive.** An included file is data; an `&include` inside it is just text.
- **Errors name the spot:** `OPS/tools/0100_SETUP/setup.txcl:5: &include("setup.sh"): no such file OPS/tools/0100_SETUP/setup.sh`. A bad include stops the command rather than deploying the stack without that op.

Where the file ends up still matters. `ai://chat` treats `{{…}}` in `prompt` and `system` as template markers, and an included prompt gets the same treatment. A script passed in `args` is subject to the operating system's argument limit (128 KiB for one argument on Linux), so feed a large one on `stdin`. Since the chassis never sees the directive, `txco pull` and the admin UI show the expanded text. Keep the file as the source and `txco apply` from it.

`txco dev` watches the files your ops include and re-pushes the stack's draft when one changes. Keep included files outside `FILES/`, which the watcher skips by default and which is also uploaded and served as static assets.

## File-backed literals — `$[path.json]`

`$[path.json]` is `&include` for a value: the named JSON file, written into the op as a literal with its JSON type kept — an array, an object, a string, a number, a boolean or `null`. It goes anywhere a literal goes.

```txcl
WHEN @inspect.noun in $[inspect-nouns.json]      # ["seed", "run", "wake", …]
EXEC "ai://chat"
  WITH schema = $[schemas/reply.json]            # {"type": "object", …}
EMIT .defaults = $[defaults.json]
```

The rules of `&include` apply (relative to the `.txcl`, inside the stack directory, a regular file, UTF-8, at most 1 MiB, not recursive, expanded by `txco` before upload so `txco pull` and the admin UI show the value), and:

- **The name is a plain `*.json`**: letters, digits, `.`, `_`, `-` and `/`, ending in `.json` in lower case.
- **The JSON is parsed when `txco` reads your `OPS/` tree.** A typo fails `txco apply` naming the op, the file, and the line and column, instead of a `WHEN` quietly evaluating false at runtime.
- **The value is written compactly on one line**, keys in the file's order, so the same bytes always expand to the same text. Whitespace and line endings in the file don't matter; key order does.
- **Numbers must be lossless.** The envelope carries float64 and txcl has no exponent syntax, so an integer must be within ±2^53 (9,007,199,254,740,992) and a non-integer must be 0 or between 1e-15 and 2^53 in magnitude. `1e5` becomes `100000.0`; `9007199254740993`, `1e300` and `1e-16` are errors, never approximations.
- **Strings become txcl strings.** `é` becomes `é`; a lone surrogate escape and `\u0000` are errors. A `$[...]` or `&include(...)` inside a JSON string stays text.
- **Not for secrets.** The value becomes part of the op and shows wherever the op does. Use the secret store.

`txco dev` watches these files like included ones.

## Functions

Anywhere a literal or `@path` value is accepted as the right hand side of `SET`, `EMIT`, `WITH`, or `SELECT … DEFAULT`, you can also call a registered runtime function with `&name(args...)`. In `WHEN`, a function call is allowed on the right-hand side only when **every argument is a literal** — see [WHEN — filter](#when--filter) for why. (`&include("file")` looks like a call but isn't one: `txco` replaces it before the op is parsed — see [Including files](#including-files--include).)

```txcl
SET .id  = &uuid()
SET .ts  = &now("rfc3339")
SET .x   = &concat("hello-", @user.name)
SET .obj = &object("a", 1, "b", &array("nested"))
```

Function calls compose — arguments can be literals, `@`-paths, or other function calls — so multi-step value computation that previously required chaining `EXEC` ops with intermediate envelope keys collapses to one nested expression:

```txcl
# Decode a base64 body and parse the result as JSON in one shot
SET @rpc = &json(&b64decode(@web.req.body))
```

### Functions vs ops

- **`&fn(...)` functions** are **side-effect-free** runtime computation. Synchronous, inline, no bus dispatch, no per-call trace span, no Unit access (no secret store, no HTTP client, no KV). Cheap, quick, composable.
- **`txco://` ops** stay the right shape for anything with **side effects or I/O** — HTTP calls, MCP egress, secret-store reads, KV writes, anything that can suspend via continuation, anything that needs to be visible as its own trace span. Ops dispatch on the bus.

The boundary is firm. The registry is chassis-shipped and curated — operators don't extend it (use a `txco://` op for that). New functions land with discipline: side-effect-free, generally useful across protocol patterns, justified by a real use case.

### Error semantics — strict vs `&try_*`

By default a function call that fails (`&json("not json")`, `&b64decode("xx!")`, `&substr("hi", 0, 99)`) **halts the resonator** — the error surfaces through the op-failure trace surface, no SET/EMIT writes are applied past the failure point. Silently dropping a "couldn't compute this value" write is a footgun (a missing field downstream looks indistinguishable from an explicit empty), so the default is loud.

Each function whose failure mode is recoverable also ships a `&try_*` sibling that returns `null` on the same failure instead of halting:

```txcl
# Strict: malformed body halts the resonator.
SET @rpc = &json(@web.req.body)

# Safe: malformed body produces null; a later WHEN can check.
SET @rpc = &try_json(@web.req.body)
```

Visible at the call site so a reader knows immediately whether failure halts or continues.

### Function registry

#### Codecs

| Function        | Signature       | Notes                                          |
| --------------- | --------------- | ---------------------------------------------- |
| `&b64encode(s)` | string → string | base64 standard encoding                       |
| `&b64decode(s)` | string → string | base64 standard decoding; errors on bad input  |
| `&urlencode(s)` | string → string | percent-encode for query strings / form values |
| `&urldecode(s)` | string → string | percent-decode; errors on malformed `%xx`      |
| `&json(s)`      | string → value  | parse string-of-JSON into an addressable value |
| `&to_json(v)`   | any → string    | serialize a value to a compact JSON string     |

#### JSON path access

For static paths, prefer the native `@a.b.c` syntax — it's shorter and reads better. Reach for `&get` / `&set` / `&has` when the path is computed at runtime or when you're walking an object held in a variable.

| Function              | Signature                    | Notes                                                                |
| --------------------- | ---------------------------- | -------------------------------------------------------------------- |
| `&get(obj, "a.b")`    | value, string → value        | gjson-path lookup; **null on missing path**, error on unwalkable obj |
| `&set(obj, "a.b", v)` | value, string, value → value | sjson-path write; returns the new value                              |
| `&has(obj, "a.b")`    | value, string → bool         | true iff path exists; distinguishes "absent" from "present-but-null" |

The path argument is a string literal (or any value that evaluates to a string), **not** an `@`-path. `&get(@rpc, "params.name")` walks INTO the value at `@rpc`; `@rpc.params.name` walks the envelope directly. Different mental models.

#### Constructors

| Function             | Signature         | Notes                          |
| -------------------- | ----------------- | ------------------------------ |
| `&object()`          | () → object       | empty `{}`                     |
| `&object("k", v, …)` | variadic → object | key-value pairs, left-to-right |
| `&array()`           | () → array        | empty `[]`                     |
| `&array(v, …)`       | variadic → array  | list of values                 |

`&object` semantics on bad inputs (all halt the resonator):

- **Odd arg count** → key without value
- **Non-string key** → object keys must be strings
- **Duplicate key** → last-wins (right-most pair)

#### Generators / time

| Function    | Signature               | Notes                                                                        |
| ----------- | ----------------------- | ---------------------------------------------------------------------------- |
| `&uuid()`   | () → string             | UUID v7 (time-ordered, lexicographically sortable)                           |
| `&hxid()` / `&hxid(prefix)` | ([string]) → string | The chassis's own id format (run grants, tenants, request ids): time-ordered, base58, about 22 characters. With a prefix (a lowercase letter, then up to 15 lowercase letters or digits) the id is `prefix_…`, e.g. `&hxid("run")` → `run_CfdK2BW9oXLJGGF1uqXgi` |
| `&now()`    | () → number             | unix seconds                                                                 |
| `&now(fmt)` | string → string\|number | formats: `"unix"` (default), `"millis"`, `"nanos"`, `"rfc3339"`, `"iso8601"` |
| `&tz(zone, "hour"\|"minute", h [, m])` | string, string, int[, int] → number | the UTC **hour** or **minute** of local wall-clock `h:m` (minute `m` defaults 0) in IANA `zone` today (DST-aware) — bridges UTC `@cron.hour`/`@cron.minute` to a local time, incl. fractional offsets like `+05:30` |
| `&tz_offsets(zone, from, days)` | string, string, int → object | `{zone, offset, changes:[{at, offset}]}` — the zone's UTC offset (minutes east) at RFC3339 `from` and every change over the next `days` (1-400), each `at` exact to the minute. What a sandboxed compute (no tz data, no `Intl`) needs to convert local wall-clock ↔ UTC by arithmetic. `&try_tz_offsets` → null on an unknown zone; gate on `.zone =~ /./` |

#### Strings / hashes

| Function                 | Signature                        | Notes                                                               |
| ------------------------ | -------------------------------- | ------------------------------------------------------------------- |
| `&concat(...)`           | strings → string                 | variadic; a number is written as JSON writes it (`1158519`, never `1.158519e+06`), other non-string args are coerced via `%v`, `nil` becomes empty |
| `&len(s)`                | string\|array\|object\|nil → int | length of string, array, or map; `nil` is 0                         |
| `&split(s, sep)`         | string, string → array           | mirrors `strings.Split`; empty sep splits into individual bytes     |
| `&join(arr, sep)`        | array, string → string           | inverse of `&split`; elements coerced like `&concat` (nil → empty); halts if `arr` isn't an array |
| `&substr(s, start, end)` | string, int, int → string        | half-open, byte-indexed; halts on out-of-range or negative indices  |
| `&repeat(s, n)`          | string, int → string             | `s` repeated `n` times (Perl `x`); `n == 0` → `""`; negative `n` halts; capped at 1 MiB |
| `&pad(s, width, fill)`   | string, int, string → string     | pad `s` to `abs(width)` bytes with `fill`; **positive `width` = left-pad** (`&pad("42",5,"0")` → `"00042"`), **negative = right-pad** (`&pad("hi",-5," ")` → `"hi   "`); `width == 0` halts; never truncates (already-wide `s` passes through); byte-measured |
| `&sha256(s)`             | string → string                  | lowercase hex digest                                                |

#### Arithmetic

All five take exactly two operands — nest calls to fold more (`&add(&add(.a, .b), .c)`). Operands coerce by representation, not semantics: **numeric strings convert** (`"300"`, `"-1.5"`, `"1e5"` — the same coercion `WHEN .t > 100` already applies), while `null`, booleans, and non-numeric strings **halt**. A result that is a whole number within ±2^53 lands as a JSON integer; otherwise as a float. A non-finite result halts — `NaN`/`Inf` would serialize as invalid JSON and corrupt the envelope.

| Function     | Signature               | Notes                                                                                                             |
| ------------ | ----------------------- | ----------------------------------------------------------------------------------------------------------------- |
| `&add(a, b)` | number, number → number | halts on `null` / bool / non-numeric-string operands (all five do)                                                 |
| `&sub(a, b)` | number, number → number | the age/window idiom: `EMIT ._age = &sub(&now("unix"), .t)`, then `WHEN ._age < 300` in a later scope              |
| `&mul(a, b)` | number, number → number | halts on overflow to a non-finite value                                                                            |
| `&div(a, b)` | number, number → number | halts on division by zero; `&div(6, 3)` → `2`, `&div(7, 2)` → `3.5` — no truncating division; pair with `&mod`     |
| `&mod(a, b)` | int, int → int          | Go semantics (result takes the dividend's sign); halts on zero divisor or fractional operands                      |

Precision ceiling: envelope numbers travel as float64, so integers beyond ±2^53 (~9.0 × 10¹⁵) have already lost exactness before any function runs — results out there stay floats rather than pretending to integer precision. Unix timestamps (seconds or millis) are comfortably inside the range.

#### Safe variants (`&try_*`)

| Strict          | Safe                | Failure mode that becomes null                                      |
| --------------- | ------------------- | ------------------------------------------------------------------- |
| `&json(s)`      | `&try_json(s)`      | malformed JSON                                                      |
| `&b64decode(s)` | `&try_b64decode(s)` | invalid base64                                                      |
| `&urldecode(s)` | `&try_urldecode(s)` | malformed percent-encoding                                          |
| `&get(obj, p)`  | `&try_get(obj, p)`  | unwalkable obj (strict `&get` already returns null on missing path) |
| `&substr(s, …)` | `&try_substr(s, …)` | out-of-range or negative indices                                    |

## Operators

| Operator | Semantics             | Allowed value types          |
| -------- | --------------------- | ---------------------------- |
| `==`     | equals                | string, int, float, bool     |
| `!=`     | not equals            | string, int, float, bool     |
| `<`      | less than             | string (lexical), int, float |
| `<=`     | less than or equal    | string, int, float           |
| `>`      | greater than          | string, int, float           |
| `>=`     | greater than or equal | string, int, float           |
| `=~`     | regex matches         | regex literal                |
| `!~`     | regex does not match  | regex literal                |
| `in`     | member of an array (strict types) | array literal of scalars, `$[file.json]`, or `&fn(...)` returning an array |
| `exists` | path is present (unary: `exists .x`, `!exists .x`) | a path |

## WHEN — filter

A resonator with no `WHEN` clause fires for every input. Equivalent to `WHEN *`.

```txcl
WHEN *                        # always
WHEN .src == "cron"           # equality
WHEN .x != null               # present and not "" (null compares as "")
WHEN exists .x                # present, whatever the value
WHEN .priority < 5            # comparison
WHEN .url =~ /\.json$/        # regex
WHEN .status in ["a", "b"]    # membership
WHEN .src == "cron", .x == 1  # AND: all must match
```

Comma-separated conditions are conjunctive (every condition must match).

The **left side is always a path**. The right side is a literal — a string, number, bool, null, or regex; after `in`, an array — or a function call whose arguments are **all literals** (nested calls included):

```txcl
WHEN @cron.hour   == &tz("Asia/Kolkata", "hour", 9)
  && @cron.minute == &tz("Asia/Kolkata", "minute", 9)   # 09:00 IST, in one rule
```

A literal-args call is envelope-independent — a computed *constant* for that evaluation — so the predicate still compares one path against one known value. That's the line, and it's deliberate: a path argument (`&concat("", .owner)`) would turn the comparison into path-vs-path, which `WHEN` must not express — the key-shape authorization pattern (construct the lookup key from the authenticated identity instead of writing `sender == owner` checks) relies on it being impossible. Path args are a parse error.

Two more `WHEN`-specific rules: `=~` / `!~` take a regex literal only, and a call that **fails** (divide by zero, unknown zone, unregistered name) makes the condition **false** — never an error, even under `!=`. WHEN is a total filter; one bad rule must not halt every request through its scope. The cost is a silent no-match, which is why `txco lint` flags unknown function names in WHEN at authoring time.

To gate on a value computed **from the envelope**, `EMIT` it in an earlier scope and compare against a literal (`EMIT`, not `SET` — SET only shapes its own op's input view and is discarded at scope advance; EMIT merges into the envelope the next scope sees):

```txcl
# scope 100: compute
EMIT ._age = &sub(&now("unix"), ._verify.t)

# scope 200: gate
WHEN ._age < 300
```

This is deliberate, not a gap. A predicate that can't compare two paths keeps access control **key-shaped** — you construct a lookup key from the authenticated identity instead of writing `sender == owner` checks — and a predicate that can't call functions stays total: it evaluates to true or false, never halts mid-filter.

## SET — set fields

`SET` writes values onto the event before `EXEC` dispatches. Comma-separate multiple fields:

```txcl
SET .meta.tag = "scheduled"
SET .a = "x", .b = 7, .c = true
```

A value may be a string, int, float, bool, or a function call (`&uuid()`, `&json(…)` — see [Functions](#functions)).

## SELECT — projection

```txcl
SELECT *                                   # whole envelope (same as omitting SELECT)
SELECT .body, .headers                     # the op receives ONLY these branches
SELECT .body AS .payload                   # rename on the way in
SELECT @web.req.url.query.q.0 AS .q DEFAULT "fallback"   # rename + fallback
```

`SELECT` governs `input → op`: what the operation *receives*. If you don't write a `SELECT` clause, the whole input passes through. `SELECT *` is just an explicit way to spell "everything." With one or more branches, the dispatched input becomes **only the assigned destinations**, plus the standard envelope identity — `_ts`, and `_txc.op`/`_txc.step` for handler transports (`txco://`, `http(s)://`, `compute://`). Everything else — including the rest of `_txc.*` — is dropped before dispatch, which is how you keep internal envelope state out of an external service.

The pieces compose per branch:

- `SELECT .a` is shorthand for `SELECT .a AS .a`.
- `AS <dest>` renames: the op sees the value at `<dest>`.
- `DEFAULT <literal>` substitutes when the source path is **missing or the empty string**. Without a `DEFAULT`, a missing source still writes the destination as `""` — a selected key always has at-least-empty presence.
- `SELECT *` must stand alone (no mixing with a branch list).

Selected values also **persist**: each assignment is overlaid onto the rule's response (like a synthetic `EMIT`, with your own `EMIT` winning on conflict), so a `SELECT` with no `EXEC` works as a plain envelope write that merges into the scope — the "use the query param if present, else fall back" one-liner. Persistence is additive; the projection narrows only what the op receives, never what the scope keeps. A value the envelope already holds at its destination (`SELECT .a`, or `.a AS .a`) is not written back, so its lists are not appended to themselves and the op's own answer under that key merges as usual.

Two interactions worth knowing: `WITH` values resolve against the **full** pre-projection input, so a chassis directive may reference paths the projection drops; and `ai://chat` prompt templates render over the op's input, so a `{{@path}}` of an unselected path renders empty — select what the prompt needs.

## WITH — per-call modifiers

```txcl
WITH timeout = 1000                  # 1 second, expressed as ms
WITH timeout = "500ms"               # also valid: any time.ParseDuration string
WITH timeout = 2000, label = "v2"    # free-form key/value pairs
```

WITH carries **directives about this op** — metadata beside the payload, not merged into it. The chassis consumes `timeout` itself; every other key rides along to the op as its parameters — `txco://` ops read them, `secrets.*` splices credentials, `ai://chat` takes its prompt from them. For `timeout`, numeric values are treated as milliseconds; string values are parsed by Go's `time.ParseDuration` (so `"500ms"`, `"2s"`, etc. all work). Bad parse falls back to the global `--op-timeout` default (5s), or to `--loop-timeout` (60s) for a rule with a [LOOP](#loop--repeat-an-op) clause.

A per-op `timeout` is capped by `--op-timeout-max` (default `10m`). A resonator asking for more is rejected at dispatch with a chassis-level error log; the op is dropped from the merge for that request.

Keys the op does not know are ignored by it.

### `redact` and `omit` — trace-log scrubbing

```txcl
WITH redact = "user.email, user.ssn"           # mask these paths with "[REDACTED]"
WITH omit   = "_classify.transcript"           # delete these paths entirely
```

Three reserved WITH keys scrub **trace logs** only — runtime data is untouched: the resonator's own WHEN and SELECT still read the full envelope (though what the EXEC *receives* is the SELECT-projected view when the rule selects). Both take a comma-separated list of gjson dot-paths (exact match, no wildcards):

- `redact` masks each value with `"[REDACTED]"` (the field stays — use when "something was here" matters, e.g. credentials).
- `omit` deletes the path entirely (use for bulky data like attachments or raw bodies).
- `trace_secret` names a value in the op's own output, a kept password read back, and removes it **by value** from every later record of the request, raw and base64. Reach for it when the value moves, into a response body say, where a path cannot follow. See [Trace logs](../trace.md#a-value-read-back).

A hint starts when the request reaches its stack, so it protects what your stack adds, not what arrived with the request. Credential headers, cookies and raw mail are scrubbed by the chassis on every record ([trace](../trace.md#always-scrubbed)). A path listed in both → **omit wins**. Hints are static (literal strings only; an `@path` is skipped), scoped per `(tenant, stack)` with union semantics across an EXEC jump, and picked up by `txco apply` without a restart. See [trace.md](../trace.md).

## PRIORITY — tie-breaker

```txcl
PRIORITY 2
```

A signed integer. When multiple resonators at the same stage match, but you want only the highest-priority resonator to win the selection. Default is 0. Everything of the same priority
fires in parallel.

## EXEC — dispatch target

```txcl
EXEC "op://classify"                # sandboxed nano-op (your JS/TS)
EXEC "https://api.example.com/op"   # your HTTP service (POST)
EXEC "txco://sendmail"              # chassis builtin
EXEC "ai://chat"                    # a model, via the AI registry
EXEC "mcp+https://mcp.example.com"  # a tool on an external MCP server
EXEC "workspace://pony/paris/exec"  # a command in a persistent workspace
```

The schemes:

| Scheme | Dispatch path |
| --- | --- |
| `op://NAME` | A sandboxed WebAssembly [nano-op](../../authoring/nano-ops.md) compiled from your JS/TS, run in-process on the chassis — no service to deploy. |
| `http://` / `https://` | POSTs the envelope as JSON to the URL — the SELECT-projected view when the rule selects; the response body merges back in (`https` adds TLS). |
| `txco://NAME` | In-process chassis [builtin](../builtins.md) via `ExecCore`; the name after `txco://` is looked up in the registry (`noop`, `static`, `sendmail`, …). |
| `ai://chat` | A chat model via the chassis's AI registry — see [ai](../../ai.md). |
| `mcp+http://` / `mcp+https://` | Calls a tool on an external [MCP](../protocols/mcp.md) server (egress). |
| `workspace://NAME/VERB` | A command in an owned, stateful [workspace](../../workspaces.md) — files persist between calls; exit codes are data, not errors. The verb is the last segment (`exec`, `destroy`, `sleep`). |
| `outlet://NAME/OP` | A declared external service, such as Postgres, through a pool the chassis holds — see [outlets](../../outlets.md). |
| `cap://NAME` | On a node: a [capability](../capabilities.md#cap) of its parent chassis, decided there under the run's grant. |
| `call://STACK`, `call://STACK/SCOPE` | Runs another stack in process, inside this request, and answers with one result object under `WITH into` — see [calls](../calls.md). |
| `goto://STACK/SCOPE`, `goto://SCOPE` | A stage jump, the same as `EMIT @goto`; a bare scope is in the current stack — see [control flow](#control-flow-via-_txc). |
| `STACK/SCOPE` | The unschemed stage jump, used for the boot → service handoff. |


## EMIT — response overlay

Where `SET` shapes the input before dispatch, `EMIT` overlays values onto this resonator's **response**, after `EXEC`. Pair it with `EXEC` to enrich a handler's response, or use it alone as a synthetic emitter:

```txcl
EXEC "https://api.example.com/lookup"
EMIT .checked_at = &now("rfc3339")     # add a field to the merged response

EMIT .hello = "world"                  # no EXEC — emit a value directly
```

`EMIT` also drives streaming and HTTP response control — see [Streaming the response body](#streaming-the-response-body).

### `EMIT @delete` — prune the envelope

The envelope only ever grows: every op's output merges in and is carried
to the next scope, into the trace, and into a continuation if the request
suspends. `@delete` takes paths back out.

```txcl
EMIT @delete = ["london", "tokyo"]        # drop two branches
EMIT @delete = "raw.big_blob"             # a single path is fine too
EMIT @delete = ["@web.req.body"]          # `@` is sugar for `_txc.`
```

Paths are ordinary dotted envelope paths (`london.year` works), and a
leading `@` expands to `_txc.` exactly as it does elsewhere.

**When it applies.** After the scope merges, not at the moment the rule
runs. So a later op in the *same* scope still sees the value, and a rule
at scope 200 can read `.london.time` before a rule at scope 300 deletes
`.london`. The directive is stripped once applied, so it neither reaches
the client nor re-fires on the next scope.

**What it affects.** The merged envelope itself — so the deletion is
visible to every transport and to the trace's final output, not just the
web projection. That is the point: use it to drop a big value before it
rides the rest of the pipeline.

```txcl
# The upload has been stored; don't carry 30 MB of base64 any further.
EXEC "txco://blob/put"
EMIT @delete = ["@web.req.body"]
```

**What you may delete.** Anything you may write, plus the inbound facts
the chassis stamped that an op has consumed: `@web.req.body`,
`@web.req.body_ref`,
`@imap.msg.{text,html,headers}`, `@calendar.{ical,event,prior}`,
`@contacts.{vcard,card,prior}`, `@websocket.msg.{text,data}`. Any other
reserved `_txc.*` target is refused (logged, not fatal) — deleting a
stamped identity or budget field would be a control-plane bypass, so the
same guard that stops you writing `@tenant` stops you deleting it.

## Worked examples

### Filter and forward

```txcl
WHEN .user.id =~ /^u_/
EXEC "https://hook.example.com/users"
```

### Enrich, with timeout and priority

```txcl
WHEN ._txc.src == "http"
SET .meta.source = "txco"
WITH timeout = 2000
PRIORITY 5
EXEC "https://hook.example.com/processed"
EMIT .meta.processed_at = &now("rfc3339")
```

`SET` decorates and `SELECT` projects the request before dispatch; `EMIT` adds to the response after.

### Cron heartbeat

```txcl
WHEN ._txc.src == "cron"
EXEC "txco://heartbeat"
```

Fires only on cron-tick events; routes to a local op named `heartbeat`.

## Merging responses

When `EXEC` succeeds and the target returns JSON, the response is **deep-merged** into the envelope before the next stage. Object fields are merged recursively; arrays are appended; scalars are overwritten.

```
existing: {"output":["hello"]}
response: {"output":["world"]}
result:   {"output":["hello","world"]}

existing: {"output":"hello"}
response: {"output":["world"]}
result:   {"output":["world"]}        # type change wins
```

There's no guaranteed merge order across parallel resonators at the same stage. Design your responses to compose by namespacing into distinct branches.

## Control flow via `_txc.*`

`_txc` is the chassis's internal namespace within the JSON envelope. Inlets populate it with request metadata (`_txc.src`, `_txc.rid`, `_txc.web.req.*`); ops can set it in their **response body** to direct the chassis at runtime. Control fields are read after each stage's responses are merged, then **stripped** from the envelope so they don't accumulate or leak to the user.

| Field       | Type   | Description                                                                                                                                                                                                                   |
| ----------- | ------ | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `_txc.halt` | bool   | If truthy on any op at the current stage, terminate the pipeline after this stage's responses are merged. Remaining stages are not run; the merged envelope (sans `_txc.halt`) is returned to the inlet.                      |
| `_txc.goto` | string | Jump to the named stage. Numeric values (`"1008"`) are interpreted as a scope within the current stack. Fully-qualified values (`"boot/foo/3"`) jump to that exact stage. Stripped from the envelope after the jump is taken. |

The convention is **transport-agnostic**: an HTTP op signals control flow by including `_txc.*` in its JSON response, exactly the same way a local `txco://` op would. Examples:

```jsonc
// HTTP responder ending the pipeline early
{ 
    "reason": "duplicate", 
    "_txc": { 
        "halt": true 
        } 
    }
```

```jsonc
// HTTP responder jumping to a different stage or stack
{ 
    "_txc": { 
        "goto": "users/signup-fast/0" 
        } 
}
```

A rule can write the same jump three ways, and they behave alike:

```txcl
EMIT @goto = "billing/100"        # the control field itself; the value may be computed (@goto = ._next)
EXEC "goto://billing/100"         # the same jump as an EXEC target; "goto://300" is a scope in this stack
EXEC "billing/100"                # the unschemed form, used for the boot → service handoff
```

`goto://` takes a literal target only, `<stack>/<scope>` or `<scope>`, and `txco apply` refuses any other. Like `@goto`, it moves the
stage but not the run's stack identity (`_txc.stack`), so kv, read-file and dataset defaults in the target still resolve against the
stack the run entered; `txco apply` warns on a cross-stack target. To move the identity too, re-pin with `txco://route`. All three
cost the same [fuel](../fuel.md): one `EXEC` dispatch for the jump, plus the scope it enters.

A jump hands the request over and nothing comes back. To run another stack and **get an answer**, call it:

```txcl
WITH input = &object("job", ._job), into = "_orient"
EXEC "call://app/_orient"           # app/_orient runs here, now, on a fresh envelope, and returns
WHEN ._orient.ok == true …          # the next scope reads the result object
```

A call runs the named stack and only it (never a parent's scopes), gives it `@call.input` and nothing else of the caller's
envelope, and writes one object — `{ok, output, error, stack, version, ms}` — under `into`. A `@halt` in the callee ends the
callee, not the request. It is not a security boundary: the callee runs with the request's authority. See [calls](../calls.md).

Other `_txc.*` fields exist for things like setting the HTTP response status (`_txc.web.res.status`) — those are read by the inlet, not the pipeline. New control verbs slot in under the same namespace as needs arise. Each inlet stamps its own read-only facts there too (`@web.req.*`, `@lmtp.*`, `@imap.*`, `@dns.*`, `@websocket.*`, `@irc.*`); see [protocols](../protocols/README.md).

**What you may write under `_txc`.** Only the response and control fields: `@web.res`, `@lmtp.res`, `@dns.res`, `@imap.res`, `@source.res`, `@calendar.res`, `@contacts.res`, `@tcp.res`, `@irc.res`, `@goto`, `@halt`, `@delete`, `@telemetry`, and `@llm.{reject,upstream,headers,context}` — plus `@ttl`, downward only. Everything else there is the chassis's: who the request is (`@tenant`, `@src`, `@imap.account`, …), what it may spend (`@fuel_used`, `@_seen`), and what a builtin verified (`@computed.*`). This holds however the write arrives:

- `EMIT`, `SET` after EXEC and `LOOP SET` to a reserved path are dropped (logged, not fatal), as is a reserved field in the response of an `http(s)://`, `op://`, `mcp+…` or mocked op.
- A builtin's **result target** — `WITH into`, or `txco://copy`'s `to` — follows the same rule. `txco://copy` fails the op; a builtin that takes `into` ignores a reserved target and reports at its default (`_kv`, `_files`, …) instead, because several resolve `into` only after their side effect and failing there would hide a write that already happened.
- `output_path` / `configured_path` on `txco://hmac-sign`, `hmac-verify`, `basic-auth-encode` and `basic-auth-verify` may additionally sit under `@computed.*` — the value is the builtin's own verdict, never yours. Any other reserved path fails the op.

The check is made on the keys the path resolves to, not on how it is spelled: a `\`-escaped or `:`-prefixed spelling of a reserved path is refused like the plain one.

## LOOP — repeat an op

An op can re-run its EXEC inside one dispatch until a predicate holds, merging each pass locally and handing the scope **one** payload. The scope does not advance until the loop finishes — the property a `@goto` loop cannot give you, because a goto re-enters the stage and every sibling op fires again.

```txcl
EXEC "https://api.example.com/jobs/42"
LOOP UNTIL .status == "done"
```

Call the endpoint, merge its response, check `.status`, call again if it is not `"done"`: at most 10 times, 50 milliseconds apart, inside a minute. Without the second line the rule runs once.

```
LOOP [EVERY <duration>] [SET <path> = <value>, …] UNTIL <predicate> [MAX <n>]
```

| part | meaning | default |
| --- | --- | --- |
| `UNTIL <predicate>` | The exit condition, checked after every pass against the **view**: the envelope plus everything the loop has merged so far. WHEN's grammar exactly — `.path <op> literal`, `.path in [...]`, `exists .path`, `&&`, `\|\|`, `!`, parentheses, comma as AND. | required |
| `MAX <n>` | Pass ceiling; capped by `--op-loop-max` (1000). | 10 |
| `EVERY <duration>` | Pause between passes, paid only when the loop continues (never after the last pass). `"2s"`, `"50ms"`, or a number of milliseconds. Floor 2ms. | 50ms |
| `SET <path> = <value>, …` | Applied before every repeat, never before the first pass: resolved against the view, written onto the op's input and the view. Same value forms as SET. Assignments apply in order and each sees the writes before it, so a counter can drive a lookup (`SET ._n = &add(._n, 1), ._cell = &get(._cells, &concat("", ._n))`). How a pass feeds a cursor or counter to the next one. | none |

The parts may be written in any order; `EVERY` and `MAX` are words the parser recognizes only inside a LOOP, so `max` and `every` remain ordinary WITH keys elsewhere. Write LOOP after EXEC and before EMIT.

**Two rules of thumb.**

- **A missing path reads as the zero value**, as in WHEN. `._page.next == ""` is exactly the cursor-drain exit; `.more == false` is already true before the op has written anything and exits after the first pass, as are `!exists ._p.next` and `!(._p.status in [...])`. `txco apply` warns about all of them.
- **Passes merge with the scope-merge rules**: scalars overwrite, objects deep-merge, **arrays append**. A paged op that returns one page's rows per pass accumulates all of them; an op that returns a cumulative array would double up — return the delta.

### Feeding the next pass

Three ways a pass learns from the previous one. WITH values are re-resolved before every pass against the view, so a parameter that names the op's own output advances by itself:

```txcl
EXEC "txco://kv/list"
  WITH after = ._kv.next            # re-read every pass
LOOP EVERY "2ms" UNTIL ._kv.next == "" MAX 500
```

`WITH url` is a WITH value too, so a cursor that rides a query string needs nothing else:

```txcl
EXEC "https://api.example.com/v1/items"
  WITH method = "GET",
       url = &concat("https://api.example.com/v1/items?after=", ._items.next),
       into = "_items"
LOOP EVERY "2ms" UNTIL ._items.next == "" MAX 100
```

A cursor that must travel in the request body — the op's input, which is otherwise frozen for the whole loop — goes through `SET`. Pass one posts the input as-is; every later pass posts it with the cursor written in:

```txcl
SELECT .customer_id
EXEC "https://api.example.com/v1/items/search"
  WITH into = "_items"
LOOP EVERY "2ms" SET .cursor = ._items.next UNTIL ._items.next == "" MAX 100
```

A `SET` can read its own previous value from the view, so a page number counts up: `SET .page = 1 … LOOP SET .page = &add(.page, 1) UNTIL ._items.has_more != true`.

### How a loop ends

One of six reasons, checked in this order after each pass:

| stop      | meaning                                                                                              |
| --------- | ---------------------------------------------------------------------------------------------------- |
| `error`   | a pass failed, or a SET / WITH value failed to resolve; the earlier passes' output is kept            |
| `fuel`    | the request crossed `--max-fuel-per-request` (each pass pays the EXEC cost)                          |
| `timeout` | the op's `WITH timeout` (default `--loop-timeout`, 60s) or the request deadline ran out              |
| `halted`  | a sibling op at the same stage emitted `@halt`; the loop stops at once, mid-pass or mid-pause         |
| `done`    | the predicate held                                                                                   |
| `max`     | `MAX` passes ran                                                                                     |

None of them fails the run: the loop truncates and keeps what it has. A sibling's `@goto` does not cut the loop — it is a later part of the stage lifecycle, and the loop's output rides into the target stage. What happened is written to the envelope at `_txc.runtime.loop.<op name>` as `{"passes": N, "stop": "…", "elapsed_ms": N, "error": "…"}` — chassis-owned (no op can forge it), so a later scope can gate on it:

```txcl
WHEN @runtime.loop.blobs.stop != "done" EMIT .partial = true
```

The [trace](../trace.md) shows one step for the loop, spanning every pass, with `passes` and `stop_reason` (`txco trace <rid> --step <name>` prints them); each pass also writes an `op.pass` timeline event to the file sink.

**What cannot loop.** `txco apply` rejects a LOOP with no EXEC, on `txco://noop`, on a stage jump, or combined with `WITH mode = "async"` / `"continuable"`. This version admits `txco://`, `http(s)://`, `mcp+http(s)://`, `workspace://` and `outlet://<name>/query` EXECs; `compute://`, `ai://` and `outlet://<name>/exec` are held back (a looping write could repeat a statement whose outcome is unknown).

## Streaming the response body

For an HTTP response the chassis normally buffers the whole body and writes it once, at the end of the pipeline. To stream instead — flushing bytes to the client as the pipeline produces them — write `@web.res.body` in a **non-terminal** scope (one the pipeline continues past). Each such write is flushed to the client immediately and then cleared, so the next scope starts fresh:

```txcl
# scope 100 — open the response and flush the first piece (no @halt:
# the pipeline continues, so this body is sent as a chunk)
EMIT @web.res.status = 200,
     @web.res.headers.content-type.0 = "text/plain; charset=utf-8",
     @web.res.body = b64"first part\n"

# scope 200 — flush more as later work completes
EMIT @web.res.body = b64"second part\n"

# scope 1000 — the final piece, with @halt, ends the stream
EMIT @web.res.body = b64"done\n",
     @halt = true
```

Two consequences follow from how HTTP works, not from a chassis choice:

- **The first flushed byte locks the head.** Status and headers are captured at the first `@web.res.body` flush; setting `@web.res.status` or a header in a later scope has no effect once streaming has begun (the bytes are already on the wire).
- **Streamed responses use chunked transfer encoding** — there is no `Content-Length`.

A body written in the **terminal** scope (the common case: `@web.res.body` + `@halt` in the same `EMIT`) is **not** streamed; it's buffered and written once with a `Content-Length`, exactly as before. So nothing changes for ordinary single-body endpoints — streaming is opt-in purely by writing the body across more than one scope. Breakpoints (`--debug-breakpoints`) suppress streaming so the full envelope can still be dumped.

## Stack overlay and lanes

Stack names with slashes form a hierarchy: `website`, `website/canary`, `website/canary/eu`. When the runtime looks up resonators at `(stack, scope)` and finds nothing, it peels the trailing slash-segment and retries — `(website/canary, 500)` falls back to `(website, 500)`, then `(  , 500)`, then gives up. Storage stays sparse: an empty `website/canary` tree means _fully fall back to `website`_; a `website/canary` tree containing only scope 100 means _override 100, inherit everything else_.

Wildcard stack patterns (the boot lookup uses `boot/%`) skip the fallback walk — a wildcard already matches across stacks at one level, and peeling it would surface unrelated resonators.

To put an event into a lane, write a boot resonator that sets `_txc.goto`:

```txcl
WHEN @web.req.headers.x-canary == "1"
EMIT @goto = "website/canary/0"
```

(A `SET` before the `EXEC` would not do it: that `SET` decorates the op's input, and a jump is read from what the rule answers.)

(`@` is the shorthand for `._txc.` — see [Shorthand](#shorthand). Hyphenated header keys work in branch paths without quoting.)

From there, prefix fallback handles per-scope inheritance automatically. There's no `slot` column or per-lane materialization; lane _is_ the stack prefix.


## `WITH` — directives

| Key | Applies to | Meaning |
|---|---|---|
| `timeout` | any EXEC | Per-call wall clock (ms or `"2h"`); capped by `--op-timeout-max`. On an `http(s)` `mode = "async"` op it is the worker's runtime budget instead (default `--async-runtime-default`, not capped). Bounds a whole [LOOP](#loop--repeat-an-op) |
| `method` | http(s) | HTTP verb override (default POST) |
| `secrets.headers.<h>.secret` / `.format` | http(s), builtins | Splice a stored secret into the request; `format = "Bearer {}"` templates it ([runbook](../runbook-secret-store.md)) |
| `secrets.body.<path>.secret` | http(s) | Same, into the JSON body (the projected body when the rule SELECTs) |
| `mode = "async"` | http(s), mcp+ | Worker acks 202 now, calls back later ([continuations](../../continuations.md)). HTTP-shaped by design — async *is* the worker-callback contract |
| `join_at_scope` | async | Dispatch now, merge the result just before the first scope ≥ N in this stack runs; the scopes in between run meanwhile ([deferred join](../deferred-join.md)). Refused with `continuable` |
| `mode = "continuable"` | any EXEC | Answer synchronously if quick; promote to a continuation at the deadline. Op-level metadata, not a scheme gate — `ai://chat`, `mcp+`, `txco://`, anything |
| `continue_after` | continuable | The promotion deadline (default `--continue-after-default`, 5s) |
| `trace_tags` | continuable | Strings naming what the trace is about, shown on both traces of a run and in the list: `trace_tags = &object("pony", ._p.slug)`. See [Trace logs](../trace.md#naming-a-trace) |
| `redact` / `omit` | any | Scrub paths from [trace](../trace.md) artifacts (runtime data untouched) |
| `debug = true` | any | Surface extra op debug detail to the trace |
| `prompt`, `system`, `messages`, `model`, `provider`, `schema`, `intent`, `cache_key`, `reasoning`, `api`, `limits.*` | ai://chat | The chat request — see [ai](../../ai.md) |
| `tools`, `tool_choice`, `parallel`, `strict`, `repair`, `into` | ai://chat | Tool calling: the definitions offered, how the model may choose, where the answer lands — see [tools](../../ai.md#tools--the-model-calls-your-capabilities) |
| `input`, `into`, `name`, `cap_into` | cap:// | What the capability is asked, where its output lands, the capability picked from data, and where the facts about the call land when several are made in one scope. See [`cap://`](../capabilities.md#cap) |
| `workspace` | workspace:// | Pick the workspace from data (`WITH workspace = ._in.slug`); replaces the ref's name — see [workspaces](../../workspaces.md) |
| `command` / `args` | workspace:// | The command: a shell line, or an argv array (no shell). One or the other |
| `stdin`, `cwd`, `env` | workspace:// | Bytes fed to the process; where the command starts (beneath the workspace, `$TXCO_STACK_DIR/…` for the stack's own files, or an absolute path; see [Where a command starts](../../workspaces.md#where-a-command-starts-cwd)); extra environment (an object) |
| `stream = true` | workspace:// | Send the command's stdout to the client as it is produced, instead of returning it in the envelope ([workspaces](../../workspaces.md#streaming-output)) |
| `secrets.env.<NAME>.secret` / `.format` | workspace:// | A stored secret materialized into the command's environment; its value is scrubbed from stdout/stderr afterwards |
| `checkpoint = true`, `comment` | workspace:// | Snapshot the workspace after an exec that exits 0 (`comment` labels it; also the `checkpoint` verb's label) |
| `into` | workspace://, builtins | Where the result lands (workspace default `_workspace`) |

## `SET` vs `SET PRE`

"SET PRE" and "SET POST" name **positions**, not keywords — `PRE` never
appears in the syntax. A `SET` written **before** any `SELECT` (or in a
rule with no `SELECT` at all) is the PRE form: it decorates **only this
op's input** — the value never merges forward. A `SET` written **after**
the `SELECT` is the POST form: it overlays the merged envelope after the
scope completes (set-if-absent). Use the PRE form for scratch values a
prompt template or handler needs once:

```txcl
SET @body_text = .ticket.description
WITH prompt = "Summarize: {{@body_text}}"
EXEC "ai://chat"
```

Ordering with the other input-shaping clauses: pre-`SELECT` `SET`
decoration runs first, `WITH` values resolve next (against that
decorated, still-full input), and `SELECT` projection runs last, just
before dispatch. So a `SET` value is visible to `WITH` and usable as a
`SELECT` source, but it reaches the dispatched input only if the rule
selects it (or has no `SELECT` at all).

