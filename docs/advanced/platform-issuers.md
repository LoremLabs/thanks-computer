# Platform issuers

A platform built on a chassis often wants a tenant for each of its own customers, projects or apps, created by a program and not by a person at a browser. A **platform issuer** is how: the chassis trusts the platform to sign short tokens for its own subjects, and a machine holding such a token enrolls a key. The subject's first enroll creates its tenant.

It is the pattern a CI system uses to sign in to a cloud. The cloud trusts the CI system's tokens, and a rule says what each subject may do.

The chassis learns nothing about the platform. It knows an issuer, a subject and a tenant, as it does for a person who signs in.

## What an issuer can do

| It can | It cannot |
|---|---|
| Create tenants, up to its quota, each named with its prefix | Reach a tenant another issuer's subject created, or a person's |
| Enroll keys into the tenants its own subjects created | Take a tenant name without its prefix |
| Give a key the tenant owner's capabilities, or fewer | Give a key more than a tenant's owner holds |

One subject is one tenant. A platform that wants two tenants for one customer signs for two subjects.

## The operator: trusting an issuer

Only a super-admin adds an issuer. The chassis fetches the issuer's keys from its URL, so that URL never comes from a tenant or from a token.

```sh
txco admin issuer add https://issuer.example \
     --audience thanks-computer --prefix op- --quota 50
txco admin issuer list
txco admin issuer set https://issuer.example --quota 200
txco admin issuer disable https://issuer.example
```

| Flag | Default | Meaning |
|---|---|---|
| `--audience` | required | The `aud` every token must name |
| `--prefix` | required | What every tenant slug the issuer creates starts with. 2 to 32 characters |
| `--quota` | 0 | The most tenants it may create. Zero is none, so a new issuer can do nothing until you set one |
| `--token-seconds` | 300 | The longest token lifetime accepted, `exp` minus `iat`. At most 3600 |
| `--key-claim` | true | A token must name the key it enrolls |
| `--jwks-uri` | empty | Where the keys are. Empty reads it from the issuer's discovery document |

The issuer URL must be `https`. Plain `http` is accepted only on a loopback address, for development.

Whoever holds an issuer's signing key owns every tenant that issuer created. If the key is stolen: rotate it at the issuer, `disable` the issuer here, and revoke the actors enrolled since.

Disabling an issuer stops new enrolls. Its tenants, and the keys already enrolled, keep working.

The issuer for people is a different thing. It is the `--cloud-oauth-issuer` setting, and `txco login` uses it. `txco admin issuer list` shows it marked `settings`, and these verbs cannot change it.

## The platform: the token

A JWT, signed with a key the issuer publishes. RS256, ES256 and EdDSA are accepted. Every published key must carry `alg` and `kid`, and the token's header must carry the `kid`.

| Claim | Required | Meaning |
|---|---|---|
| `iss` | yes | The issuer, exactly as the operator added it |
| `sub` | yes | The platform's subject. Opaque to the chassis. One subject is one tenant |
| `aud` | yes | The issuer's audience |
| `iat`, `exp` | yes | No further apart than the issuer's token lifetime |
| `jti` | yes | Unique to this token. A token enrolls a key once |
| `cnf.jkt` | yes, unless the operator turned it off | The RFC 7638 thumbprint of the key being enrolled |
| `txco_caps` | no | A list of capabilities for this key, within the tenant owner's. Absent means all of the owner's |
| `txco_label` | no | A label for the key's actor |

Three of these make a copied token worth little. It names one key, so it is useless with another. It lives minutes. It works once.

`cnf.jkt` is the confirmation claim of RFC 7800, as DPoP uses it. The thumbprint of an Ed25519 key is the base64url SHA-256 of this exact text, with the key's 32 bytes as base64url in `x`:

```json
{"crv":"Ed25519","kty":"OKP","x":"<key>"}
```

A platform does not have to compute it. The machine prints it, as below.

## The machine: enrolling

The key exists before the token does, because the token names it.

```sh
# 1. Make the key. Print its thumbprint.
JKT=$(txco auth init --name bakery --thumbprint)

# 2. Hand $JKT to the platform. It returns a token whose cnf.jkt is $JKT.

# 3. Enroll. The token arrives on stdin, never as an argument.
txco cloud enroll --id-token-file - \
     --tenant op-bakery --profile bakery < token

# 4. The profile is ready.
txco apply --yes --profile bakery
```

- `--id-token-file` takes a path, or `-` for standard input. `TXCO_CLOUD_ID_TOKEN` supplies the token from the environment.
- `--profile` is required. It names the key, `$TXCO_HOME/keys/<profile>.ed25519`, and the profile that is written.
- Nothing prompts. Without `--tenant`, the chassis suggests a slug that carries the prefix, and the command takes it.
- The chassis is `--chassis`, or `--dev`, or the built-in address.
- No sign-in session is read or stored.

`txco auth init --name NAME --thumbprint` is safe to run again. For a key that exists it prints that key's thumbprint and changes nothing.

A second machine for the same subject makes its own key, gets its own token, and joins the same tenant.

## An issuer written as a stack

An issuer anywhere on the internet needs nothing from the chassis. It serves a discovery document and its keys, and signs tokens however it likes.

A platform that is itself a tenant can be its own issuer, in rules. Three builtins do the cryptography, and no rule ever holds the private key.

| Builtin | Does |
|---|---|
| `txco://jwt/sign` | Signs claims with a key from the secret store. Sets `iat`, `exp` and `jti` itself |
| `txco://jwt/jwks` | Returns the public half as a key set, safe to publish |
| `txco://jwt/verify` | Checks a token against a key set. For the stack's own use; the chassis does its own checking at enroll |

**The key** is one generated secret: 32 random bytes, used as an Ed25519 seed.

```sh
txco auth tenant secrets generate ISSUER_KEY --byte-len 32 > /dev/null
```

The command prints the value once, on standard output. For a signing key nobody should keep it, so send that to `/dev/null`. Do not also pipe the command: some shells then copy standard output to the pipe as well.

**The stack** serves two documents and signs. Each rule below is its own scope, in this order. They were run on a dev chassis in this shape, with a stand-in for the platform's own check.

The discovery document:

```text
WHEN @src == "http" && @web.req.url.path == "/.well-known/openid-configuration"
  EMIT @web.res.status = 200,
       @web.res.headers.content-type.0 = "application/json",
       @web.res.body = &b64encode(&to_json(&object(
         "issuer",   "https://issuer.example",
         "jwks_uri", "https://issuer.example/jwks"))),
       @halt = true
```

The key set, in two scopes: one makes it, the next answers with it.

```text
WHEN @src == "http" && @web.req.url.path == "/jwks"
  WITH secrets.key.secret = "ISSUER_KEY",
       into = "_jwks"
  EXEC "txco://jwt/jwks"
```

```text
WHEN @src == "http" && @web.req.url.path == "/jwks" && ._jwks.keys.0.kid =~ /./
  EMIT @web.res.status = 200,
       @web.res.headers.content-type.0 = "application/json",
       @web.res.body = &b64encode(&to_json(._jwks)),
       @halt = true
```

Signing, after the platform's own check that this caller may have this subject. The thumbprint is the one the machine printed:

```text
WHEN ._enroll.allowed == true
  EMIT ._enroll.claims = &object(
         "iss", "https://issuer.example",
         "sub", ._enroll.subject,
         "aud", "thanks-computer",
         "cnf", &object("jkt", ._enroll.jkt))
```

```text
WHEN ._enroll.claims.sub =~ /./
  WITH secrets.key.secret = "ISSUER_KEY",
       claims = ._enroll.claims,
       ttl    = "5m",
       into   = "_token"
  EXEC "txco://jwt/sign"
# → _token.jwt, _token.kid, _token.jti, _token.expires_at
```

A problem with a call comes back at `_token.error`, and the run goes on. So the rule that answers tests for the token, never for a missing error:

```text
WHEN ._token.jwt =~ /./
  EMIT @web.res.status = 200,
       @web.res.headers.content-type.0 = "application/json",
       @web.res.body = &b64encode(&to_json(&object("jwt", ._token.jwt))),
       @halt = true
```

**The issuer's address** is the stack's hostname, and it must be one whose owner is proven. Run the chassis with `--require-hostname-verification`: without it, another tenant could claim the issuer's name and serve its own keys.

**Rotation** uses two secret names, because the store hands an operation only a secret's current value:

1. Generate the new key under a new name.
2. Publish both: `secrets.key.secret` is the new one, `secrets.previous.secret` the old, with `secrets.previous.optional = true`.
3. Sign with the new one.
4. Drop the old secret once every token it signed has expired and the chassis has refetched the key set. It refetches at once for a key id it has not seen, at most once a minute.

## Refusals

A token that fails its signature, issuer, audience or expiry is `401 invalid_token` with no more said. Once the signature has checked out, the caller is the platform's own machine, and the answer names what is wrong.

| Answer | `reason` | Cause |
|---|---|---|
| 401 `invalid_token` | `no_key_claim` | No `cnf.jkt`, and the issuer requires one |
| 401 `invalid_token` | `key_claim_mismatch` | `cnf.jkt` is another key's thumbprint |
| 401 `invalid_token` | `token_lifetime` | `exp` minus `iat` is over the issuer's limit |
| 401 `invalid_token` | `no_iat`, `no_jti` | The claim is missing |
| 401 `invalid_token` | `token_used` | This token already enrolled a key |
| 401 `invalid_token` | `txco_caps`, `txco_label` | The claim is malformed, or names an unknown capability |
| 403 `capability_exceeds_granter` | | `txco_caps` asks for more than a tenant owner holds |
| 403 `issuer_quota_exhausted` | | The issuer has created every tenant its operator allowed |
| 409 `tenant_slug_invalid` | | The slug lacks the issuer's prefix. The answer carries `slug_prefix` and a suggestion |
| 409 `tenant_slug_taken` | | The slug is in use. The answer carries a suggestion |
| 404 `not_found` | | The chassis trusts no issuer |

A token is spent only when it succeeds. A slug that is taken, or a quota that is reached, leaves the token good to try again within its lifetime.

## Things to know

- **A key does not expire.** Removing a machine from a tenant is revoking its actor, which today is an operator's verb.
- **Enrolling a key again replaces what it holds.** A second token for the same key and subject gives that key the new token's capabilities, and brings back a revoked membership. The token is the authority.
- **The enroll endpoint is throttled** at 10 requests a minute for each caller address, shared with the other unsigned endpoints. Behind a proxy every caller may look like one address. A platform that enrolls many machines at once should expect `429` and retry.
- **Nothing here limits what a tenant's stacks do at run time.** A tenant a platform created can send mail from its hostname, call out, and start workspaces, as any tenant can.
- **Enroll runs on the admin node.** No other node verifies a platform's tokens.

Endpoints: [admin-api.md](./admin-api.md). Settings: `--cloud-oauth-issuer` and `--cloud-oauth-audience` in [flags.md](./flags.md).
