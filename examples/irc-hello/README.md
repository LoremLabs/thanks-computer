# irc-hello

The smallest IRC network: a `chat` stack whose `_irc` inlet lets in anyone
with an id_token issued for `chat-app`, and has one channel, `#lobby`. Every
sign-in, JOIN and message is a run of `chat/_irc`; what is said is kept, and a
client that joins later gets it back with `CHATHISTORY`.

```
OPS/chat/100/home.txcl         the web front door (says where the chat is)
OPS/chat/_irc/100/login.txcl   who may sign in: tokens for "chat-app"
OPS/chat/_irc/100/lobby.txcl   who may join #lobby: anyone (a JOIN needs an allow)
OPS/chat/_irc/100/join.txcl    which channels exist: #lobby, the rest refused with a reason
OPS/chat/_irc/100/topic.txcl   who may set a topic: change "you" to your nick
ingress.yaml                   routes the plaintext listener to chat/_irc
```

## Run it

You need an OpenID Connect issuer whose tokens the node will trust, and the
client id your chat client signs in with. A development issuer may be plain
http on a loopback address. Below, the issuer is `http://127.0.0.1:45480` and
the client id `chat-app`: put your own in their place, here and in
`login.txcl`.

```sh
cd examples/irc-hello
TXCO_TCP_LISTEN_ADDRS="irc=127.0.0.1:6667;handler=irc" \
TXCO_IRC_OIDC_ISSUERS="http://127.0.0.1:45480=chat-app" \
TXCO_INGRESS_CONFIG=$PWD/ingress.yaml \
txco dev --tcp
```

`txco dev` applies `chat` and `chat/_irc`, and the log says
`irc: trusting id_tokens` for the issuer.

## Connect

Point a client at `127.0.0.1:6667` without TLS, and sign in with SASL
PLAIN: your nick as the login and an id_token as the password (WeeChat:
`/set irc.server.<name>.sasl_mechanism plain`, `sasl_username` your nick,
`sasl_password` the token), then `/join #lobby`. `/join #anything-else` is refused by `join.txcl`:

```
474 you #elsewhere :Cannot join channel: this network has one channel, #lobby
```

Your first sign-in binds the nick to your identity; after that you sign in as
that nick whatever you ask for, and nobody else can take it.

## Make it yours

- Who may sign in: `login.txcl` sees the verified `@irc.iss`, `@irc.sub` and
  `@irc.aud`. Without `@irc.res.action = "allow"` nobody gets in.
- What may be said: a rule on `@irc.cmd == "PRIVMSG"` with
  `@irc.res.action = "deny"` refuses a message, with `@irc.res.reason` shown to
  the sender.
- `txco trace last` shows each run with its `@irc.*` facts. The token is never
  among them.

See [the IRC protocol doc](../../docs/advanced/protocols/irc.md).
