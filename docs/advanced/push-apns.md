<!-- nav: Apple push -->

# push-apns — send an Apple push notification

_`txco://push/apns` sends one push notification to one Apple device, signed
with your own Apple key. The key stays in the secret store: no op ever
holds it, or the token made from it._

Apple's push service (APNs) wants a token signed with your team's key, kept
for 20 to 60 minutes, sent over HTTP/2 on a connection that belongs to one
team. The op does all of that. Your op builds the notification and decides
whom to send it to.

## Set the key

In your Apple developer account, make a key with Apple Push Notifications
enabled. Apple gives you a `.p8` file once, and shows the key's 10-character
Key ID and your 10-character Team ID. Store the file, whole, as a tenant
secret:

```sh
txco auth tenant secrets set APNS_KEY < AuthKey_ABC123DEFG.p8
```

The secret can also hold the file's base64 body on one line. Anything else
answers `txco_apns_bad_key`, and nothing is sent.

- **Make one key per environment,** Sandbox and Production. A
  topic-specific key, limited to your app, is the narrowest.
- **Rotate under a new name.** Store the new key as a new secret, change
  your op's `key_id` and secret name in one push, then revoke the old key
  at Apple. Changing the secret in place would sign the old Key ID with the
  new key for a while, which Apple refuses.

## Send

```txcl
WITH secrets.key.secret = "APNS_KEY",
     key_id      = "ABC123DEFG",
     team_id     = "DEF123GHIJ",
     environment = ._device.environment,
     device      = ._device.token,
     topic       = "com.example.chat",
     collapse_id = ._conv.id,
     expires_in  = 900,
     payload     = ._notice,
     omit        = "_device.token, _notice",
     into        = "_apns"
EXEC "txco://push/apns"
```

`._notice` is the notification as Apple reads it, for example:

```json
{"aps": {"alert": {"title": "bob wrote to you", "body": "lunch?"}, "sound": "default", "thread-id": "c-42"}}
```

The answer lands at `into` (default `_apns`):

```json
{"ok": true, "status": 200, "apns_id": "eabeae54-14a8-11e5-b60b-1697f925ec7b", "environment": "production"}
```

## The request

| Field | Required | Default | |
|---|---|---|---|
| `secrets.key.secret` | yes | | the tenant secret holding the `.p8` key |
| `key_id` | yes | | Apple's 10-character Key ID |
| `team_id` | yes | | Apple's 10-character Team ID |
| `environment` | yes | | `production`, or `development` for Apple's sandbox. A device token works in only one: a development build's in `development` |
| `device` | yes | | the device token, in hex |
| `topic` | yes | | the app's bundle ID, with Apple's suffix where a push type needs one (`.voip`, `.complication`, `.push-type.liveactivity`) |
| `push_type` | no | `alert` | Apple's `apns-push-type`: `alert`, `background`, `liveactivity`, `voip`, `complication`, `fileprovider`, `location`, `mdm`, `pushtotalk`, `widgets`, `controls` |
| `payload` | yes | | a JSON object, at most 4096 bytes compact (5120 for `voip`). Sent as it is |
| `priority` | no | Apple's, 10 | 10, 5 or 1 |
| `expires_in` | no | Apple's storage policy | seconds Apple may keep trying, up to 30 days; 0 is now or never |
| `collapse_id` | no | | up to 64 bytes: pushes with the same one replace each other on the device |
| `id` | no | Apple makes one | a UUID for `apns-id` |

- **Unknown fields are refused,** so a typo fails here instead of being
  ignored.
- **No host, path or header comes from your op.** `--apns-production-url`
  and `--apns-development-url` exist only for tests.

## What comes back

| Answer | Meaning |
|---|---|
| `{ok: true, status: 200, apns_id}` | Apple accepted the push. It doesn't say the device showed it |
| `{ok: false, status, reason, apns_id}` | Apple refused it. `reason` is Apple's, such as `BadDeviceToken` or `TopicDisallowed` |
| `{ok: false, status: 410, reason, gone: true, gone_at_ms}` | The device token is no longer valid for the app. Forget the device if you stored it before `gone_at_ms` |
| `{ok: false, error: {code, message}}` | Nothing was sent, or no answer came: `txco_apns_` + `invalid_request`, `missing_secret`, `bad_key`, `disabled`, `no_tenant`, `busy`, `rate_limited`, `timeout` or `unreachable` |

The op never retries. Apple's advice, for your op to act on:
- retry a `5xx` after 15 minutes;
- retry `TooManyRequests` later;
- never retry `BadDeviceToken`, `DeviceTokenNotForTopic`, `Forbidden`,
  `ExpiredToken`, `Unregistered` or `PayloadTooLarge`.

Apple drops connections that see too many errors, so stop sending to a
device that keeps failing.

## How Apple is called

- **A pool per tenant, environment, team and key, on each node.** Apple
  ties a connection to one team. A pool opens with the first push that
  needs it and closes after an hour without one.
- **A token per pool,** signed ES256 with the key, used for 40 minutes, then
  made again. If Apple refuses a token (`ExpiredProviderToken`,
  `InvalidProviderToken`), the token and the pool's connections are dropped
  and the next push starts fresh.
- **HTTP/2 only, through the egress policy.** Every address dialled passes
  the policy; a quiet connection is pinged.

## Limits

| Flag | Default | |
|---|---|---|
| `--apns` | `true` | off: the op answers `txco_apns_disabled` |
| `--apns-timeout` | `5s` | one call; the op's own deadline can only shorten it |
| `--apns-concurrency` | `64` | pushes in flight on a node |
| `--apns-tenant-concurrency` | `16` | one tenant's pushes in flight on a node; one more is `txco_apns_busy` |
| `--apns-rate-per-min` | `600` | pushes one tenant may start a minute on a node; more are `txco_apns_rate_limited` |

## Fuel

A push sent is 50 fuel, on top of the dispatch (25) and the 100 for the
secret: 175 a push. A request refused before sending pays only the
dispatch and the secret.

## What is kept, and what traces show

- **Nothing about a push is kept.** The token and the pools are in memory,
  on the node.
- **The trace's `push.apns.completion` event** has the environment, the
  push type, the payload's size, Apple's status, reason and `apns-id`, and
  the time taken. It never has the device token, the payload, the token or
  the key.
- **Your envelope** holds the device token and the payload, and a trace
  records the envelope at each step. Leave them out with `omit`, naming
  their paths, as in the example ([trace](./trace.md)).
- **Apple sees the payload.** Send only what you would show on a locked
  screen, or a short notice that the app fills in when opened.
