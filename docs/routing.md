# Routing 

Routing in [Thanks, Computer](https://www.thanks.computer) is multi-tenant, multi-protocol.


## The Ingress

Each protocol translates its request into a standardized input ingress envelope, and then hands it off to the ingress router for processing.

The ingress router is the chassis's first-class entry point. It runs **before any resonator fires** and decides two things per event:

1. **Which tenant** the event belongs to.
2. **Which op stack** to enter.

If no routing is configured, the chassis falls through to the `boot/%/0` entry. [Single-tenant deployments need none of this; everything works out of the box.]

There are two route sources, both live: **hostname bindings in the database** (mutable at runtime, no restart) and an optional **static YAML file** (restart to change). YAML wins on a conflict; the DB is consulted on a YAML miss.

## Hostname DNS bindings

Assign your hostname to a stack:

```sh
txco auth tenant hostnames add acme.example.com 
```

This will ask you to:

```text
Add this TXT record to your DNS:
    _txco-verify.acme.example.com.  TXT  "txco-verify=tcv_XS6ZBUZDKSX6VR36D4ETD4BESTCLS5W46"
```

The TXT record only proves the name is yours. To send its traffic here, point the name at the deployment's custom-domain target, which the same command prints:

```text
also route traffic for this hostname to the chassis:
    acme.example.com.  CNAME  custom.example.net.
```

The target is the operator's `--custom-domain-target`. On a chassis with none set, the command prints a placeholder and the operator's own docs give the value. An apex domain cannot hold a CNAME, so use your DNS host's ALIAS or flattening record to the same target.

Then run: 

```sh
txco auth tenant hostnames verify acme.example.com
```

To send mail From it, give it a DKIM key with `txco auth tenant hostnames dkim acme.example.com`, and add the record that prints ([sendmail](./advanced/protocols/sendmail.md#which-key-signs)).

Rows land in the `tenant_hostnames` table (mutated via this CLI or the [admin API](./advanced/admin-api.md)); new bindings are visible on the next request — no restart. Rows carry ownership verification (DNS / HTTP-01 challenges via `txco auth tenant hostnames challenge`; `verify` tries each live challenge, newest first, and either proves it); with `--require-hostname-verification=true` unverified rows don't route. An HTTP-01 check fetches the hostname on the chassis's own web port; behind a proxy that takes the hostname's plain HTTP, set `--verify-http-port 80` and have the proxy pass `/.well-known/txco-verify/` to the chassis, whose web head answers it. `--dev-auto-verify-local-hostnames` (default `true`) auto-verifies `localhost`-style names for development.

## Static YAML bindings

Alternatively you can set the file path with `--ingress-config /path/to/file.yaml` or `TXCO_INGRESS_CONFIG`; the default is empty (no YAML layer). Hand-edit it when your routes are few and you want them visible in one reviewable file.

```yaml
ingress:
  http:
    hosts:
      tenant1.example.com:
        tenant: tenant1
        stack: tenant1/web
      acme.local:
        tenant: acme
        stack: acme/web
  tcp:
    listeners:
      smtp-in:
        tenant: tenant1
        stack: tenant1/mail
  cron:
    jobs:
      nightly-reconcile:
        tenant: system
        stack: system/cron
  lmtp:
    listeners:
      default:
        tenant: system
        stack: system/mail_catchall
    recipients:
      "support@acme.example":
        tenant: acme
        stack: acme/support
      "@acme.example":             # @domain wildcard for the rest
        tenant: acme
        stack: acme/catchall
    verified_domains:              # static stand-in for the
      beta.example:                # chassis's tenant_hostnames DB
        tenant: beta               # `anything@beta.example` →
                                   # `beta/_mail/0` (convention).
                                   # See docs/lmtp.md for the full
                                   # routing model.
```

Each source has its own keyspace — a hostname listed under `http.hosts` will not also match as a `tcp.listeners` entry. Sources are siloed.

## What gets stamped on the envelope

On a hit, the chassis stamps the envelope:

| Field | Meaning |
|---|---|
| `_txc.tenant` | The `tenant:` value from the matched entry. |
| `_txc.stack` | The `stack:` value from the matched entry. The chassis enters `<stack>/0`. |
| `_txc.ingress` | The matched key (`tenant1.example.com`, `smtp-in`, `nightly-reconcile`). For observability — log it, switch on it, ignore it. |
| `_txc.hostname_verified` | Whether the matched hostname has passed ownership verification (see below). |

Rule authors read these fields like any other `_txc.*` envelope field. They don't write them — the chassis owns the namespace.

## What gets matched

Matching is exact-string lookup keyed off the source:

| Source (`_txc.src`) | Matched against | Field on envelope |
|---|---|---|
| `http` | HTTP Host header (with port if non-standard). A `GET`/`HEAD` of a page whose `Accept` asks for markdown enters the stack's `<stack>/_markdown` inlet instead, when it has an active one ([markdown for agents](./advanced/static-files.md#markdown-for-agents)) | `_txc.web.req.host` |
| `tcp`  | The connection hostname (TLS SNI on a `;tls` listener, or a trusted edge's report of it on a `;proxy=` one) against **verified** tenant hostnames first — routing into that hostname's stack's inlet for the listener's protocol (`<stack>/_tcp`; `<stack>/_NAME` on a `;handler=NAME` listener), and only if the stack has an active, non-empty one (TCP is opt-in per stack, per protocol); then the listener name (from `--tcp-listen-addrs`, `name=addr` form; bare addrs use `default`) against `tcp.listeners`. No match closes the connection. | `_txc.tcp.host`, `_txc.tcp.inlet`, `_txc.tcp.listener` |
| `cron` | Cron job name | `_txc.cron.job` |
| `lmtp` | Each RCPT TO independently — exact addr / `@domain` / verified domain / listener | per-rcpt; [details](./advanced/protocols/lmtp.md) |

Each protocol head has its own routing peculiarities, for instance, in LMTP routing each `RCPT TO` resolves to its own `(tenant, stack)`, recipients that match the same target get batched into one envelope, and cross-tenant deliveries fan out into one envelope per tenant. 

## Fallback when nothing matches

If the request's signal doesn't match a known tenant — say someone curls a host you didn't configure — the chassis falls back to the legacy `boot/%/0` entry. No tenant fields are stamped. Any txcl boot rule that handled the event before this layer existed will still handle it. This may be fine if you're not using a multi-tenant chassis.

This is the migration-friendly default (`--ingress-miss-action=fallthrough`). For deployments that route everything via hostname bindings, set `--ingress-miss-action=reject`: unmatched requests get a clean HTTP 404 without ever reaching the processor.

## Relationship to auth

`_txc.tenant` is the same tenant the admin API scopes by: admin endpoints live under `/v1/tenants/{tenant}/…`, and tenant membership (who may mutate a tenant's stacks and hostnames) is managed via the members endpoints. The full isolation model — what's tenant-scoped, pinning, memberships — is [tenants.md](./tenants.md); the API detail is [admin-api.md](./advanced/admin-api.md).
