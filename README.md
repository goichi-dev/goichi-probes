# goichi-probes

[![Probes](https://github.com/goichi-dev/goichi-probes/actions/workflows/probes.yml/badge.svg)](https://github.com/goichi-dev/goichi-probes/actions/workflows/probes.yml)

Attacker-side runtime checks for [goichi](https://github.com/goichi-dev/goichi).
They start real goichi servers on loopback and send them what an attacker would:
smuggled requests, path traversal, deeply nested JSON, forged proxy headers,
forged or expired tokens, DNS-rebinding origins. A check passes when goichi
refuses it the way it promises to. Go fuzz targets hold the same promises
against generated input.

goichi keeps no tests in its own repository; these checks live here instead and
run against goichi's `master` every night, so a change that weakens a defence is
found the day after it is merged.

## What is checked

| Set | Checks |
|---|---|
| `release` | the README quick start; routing; path traversal on `Static`; JSON nesting up to 2M levels; request smuggling (CL+TE, duplicate Content-Length, malformed Transfer-Encoding, bare LF, CR in headers) directly and through the reverse proxy; forwarding headers from untrusted and trusted proxies, for HTTP and WebSocket; MQTT and raw-TCP MCP auth; secrets kept out of logs |
| `ipv6` | every protocol server and the TCP proxy on `::1`; `IPHash` sends a client's WebSocket to the backend its HTTP requests reach |
| `mcphttp` | MCP Streamable HTTP: Origin and DNS rebinding, cross-site form posts, methods, batches, sizes, nesting, proxied clients without auth, bad, expired and `alg: none` tokens, claims, tool timeouts and panics, through the official MCP Go SDK |
| `errors` | what a client, `Logger`, `Prometheus` and middleware calling `Context.AnswerError` see when a handler or a middleware fails: handler errors, validation and bind errors, errors under `Timeout`, errors a middleware creates or wraps, a middleware that maps an error to its own response, and panics, with goichi's default error handler and an app's own; the error text never reaches the client, the `ErrorHandler` runs once, the requests in flight return to idle, `Context.JSON` replaces the body, values set under `Timeout` survive; an app's own validator is used by `Bind`, also under `Timeout`, and its error text stays from the client |
| `panics` | each case in a process of its own: a panic in a handler under `Timeout`, in the callbacks of WebSocket, the TCP proxy, MCP and MQTT leaves the server running for the next client and stays out of the reply; a handler that outlives `Timeout` while it writes locals or its session |
| `shutdown` | `App.Stop`, `App.Shutdown`, SIGTERM and multiprocess mode: running requests finish, new ones are refused, a client that never lets go of a connection, a gRPC stream or a WebSocket does not outlast the time limit, an event stream behind several `Timeout`s is told, `OnShutdown` runs once, no child process stays behind; an app that cannot start says why in the log |
| `http` | custom 404 and 405 answers keep the middleware, the security headers and `Allow`; no `Server` header, also on answers the HTTP server gives itself; `FormValue` never reads the URL; response headers cannot be split; content types; exposed headers only for allowed origins; a `Context.Status` code outside 200-599 answers 500 through the error handler (and the middleware sees 500), with the next answer on the connection still its own; `App.Test` returns the answer a client sees, also to a request refused before all of it was read |
| `websocket` | `websocket.Handle`: authentication before the upgrade, values of other requests, cross-site connections, limits, silent and stalled clients, panics and errors, shutdown, concurrent writers, leaks; `WebSocketServer`, each case in a process of its own: broadcast storms, a client that does not read, a message without end |
| `proxy` | the upstream reads the same path the middleware in front of the proxy saw, for requests and upgrades; a dead upstream is not named to the client; proxied WebSocket tunnels end with either side; a client reaches only the upstreams the app listed, while they change under load; the `Host` sent upstream; a POST is not carried out twice; streamed answers (`proxystream`) arrive as they are sent, end with either side, with a silent upstream and with the app, never look whole when they broke off, and leave the connections of other requests alone |
| `crosstalk` | many clients at once on every kind of route (handlers, `Bind`, `Timeout`, `Compress`, `Cache`, SSE, WebSocket, the proxy, `httpclient`, sessions, MCP tools): no answer and no request sent upstream holds anything of another client; a goroutine that keeps `c.Context()` or a net/http handler's `r.Context()` reads only its own request's values and sees the context end with the request, except after a WebSocket upgrade or while an answer streams; a net/http handler that outlives its answer cannot read a later request's body; in front of a protocol server `Timeout` gives the handler its own copy of the request and refuses an upgrade, a context middleware kept ends with the request, and `TrustedProxies` counts; behind `Timeout` `context.Cause` names what ended the request, a handler that stops because its time is up, or a connection or `httpclient` in it does, never answers instead of the 503, and it works in and out of `testing/synctest` bubbles |
| `logs` | line breaks, terminal codes and broken UTF-8 in a path, an error or a panic cannot write log lines, for every kind of route |
| `docs` | an existing Swagger document is served unchanged, cannot put markup into the page and stays behind the middleware given for it; the script of the page is pinned by hash; the automatic OpenAPI document lists exactly the typed routes (not plain, hidden or filtered ones) with unique operationIds, its parameters, required fields, lengths and enums agree with what the route answers 422 to, upload fields stay out of the JSON body, it holds no default, example or handler value, and merged into a Spec it keeps the Spec's paths, schemas and operationIds; self-referring types and infinite limits do not stop the start, `required` on numbers and bools, pointer `omitempty`, arrays of structs, upload limits, `SetDefaults` and fields filled from two places are documented as the route enforces them, paths that differ only in parameter names and Specs with a key twice stop the start, a typed route refuses fields `Bind` cannot fill, and a nil pointer fails `required` after other rules |
| `httpclient` | in both modes: private, loopback, link-local and metadata addresses in every notation, names that resolve to them and redirects to them; malformed URLs, request splitting, endless and slow answers, tokens and bodies on a redirect to another origin, https to http, wrong certificates, cancellation, a POST is never sent twice, answers of parallel requests |
| `ratelimit` | who shares a budget (addresses, IPv6 /64, keys, no key), parallel requests, over a million addresses within bounded memory, a store that fails, hangs, panics or lies still leaves a limit, keys unreadable in the store; with `REDIS_ADDR` set, two instances sharing one limit in Redis |
| `cors` | origins that only look like an allowed one, `null`, a missing origin, credentials off by default and refused with `*` or `null`, `Vary: Origin` on every answer |
| `session` | server-side sessions: an ID the client made up is never adopted, login changes the ID, malformed cookies, logout, a request in flight cannot revive a session that logout or login ended, idle and absolute timeouts, cookie attributes, a failing store answers 500 without its error text, anonymous traffic stores nothing; with `REDIS_ADDR` set, all of it again on `session/redisstore` |
| `upload` | `SaveUpload`: hostile file names, content that is not what its name and `Content-Type` say, sizes around the limit, nothing left on disk after a refusal, file mode |
| `options` | `AllowedHosts` lets in the app's own names only, look-alikes and a second name in the request line included, on routes and protocols, and stops a site that rebinds its name to the app from passing `CSRF` and the origin check of WebSockets; every two middleware in both orders (`PAIRS=3`: every three) answer as the bare handler does, to the right user, refuse who has no right, and log the status sent; 22 stacks of middleware leave the answers of random handlers, others every day, as they are; authentication, rate limits, errors and panics of middleware in `UseAll` hold in front of GraphQL, MCP over HTTP, WebSocket and Connect, on the shared port and on their own, whatever the spelling of the path; protocols that run no middleware are named in the log; a cache in front of a protocol keeps no answer to a token, and `Idempotency` before auth replays none to another client; every configuration option that no other set covers does what its documentation says: caching never hands one caller the answer of another, limits of MQTT, gRPC, GraphQL, MCP and WebSocket servers hold before a client has logged in, half a TLS configuration never serves clear text, each protocol on a shared port or on a listener it was given is encrypted, every protocol can be stopped and started again, hostile GraphQL queries stay cheap, silent clients are dropped; a request that is too large gets its `413` or `431` and not a connection reset, on every kind of port, without letting its client hold the connection, and GraphQL, MCP and WebSocket on a port of their own answer the same; `Start` and `Stop` of those in a row or at once leave no client, goroutine or error behind |
| `nethttp` | `WrapHTTP`: a net/http handler sees the path the middleware in front of it checked, whatever the encoding, dot segments or slashes, and the route parameters; headers of middleware stay unless the handler sets the same one, also on the 500 after a panic; panics cannot write log lines; `http.ErrAbortHandler` drops the connection; streaming and WebSocket work, and behind `Timeout` the handler gets neither; `http.FileServer` stays in its directory; body limit; a gqlgen server behind `KeyAuth`; parallel clients keep their own headers, parameters and context values; its context ends for the reason a goichi handler sees, whatever middleware set, and one made from the fasthttp `RequestCtx` does not stop the process at shutdown |
| `pubsub` | `pubsub.Hub`: every subscriber of a topic and no other gets each message, the publisher's buffer is copied, a subscriber that never reads is ended with `ErrSlow` instead of slowing `Publish`, `Close` ends everything, topic and size limits, parallel publishers and subscribers; a broker that fails, panics or stops leaves local delivery working and is retried with backoff, `OnError` may close the hub; with `REDIS_ADDR` set, two instances on `pubsub/redisbroker`: each message arrives once, plain and forged messages from other programs, oversized ones and bad channel names, a prefix holding glob characters, reconnecting after Redis drops the connection |
| `idempotency` | `middleware.Idempotency`: a retry gets the first answer and never another client's (token subject, `Authorization`, address), the same key on a different method, host, path, query, content type or body gets 422, a retry while the first runs gets 409, failures, errors and panics are not kept, malformed and repeated headers, multipart retries with a new boundary, a full memory store makes room instead of shutting everyone out, an answer kept for a request whose lock had expired is not overwritten, a malformed stored answer is not replayed; with `REDIS_ADDR` set, two instances on `middleware/redisidempotency`, keys hashed under the prefix, a Redis that is down answers 503 |
| `webhook` | `middleware.Webhook`: each scheme (Standard Webhooks, GitHub, Stripe, Slack, LINE) accepts its own signature, made by a signer written from the sender's documentation, and refuses another secret, a changed body, a missing or repeated header, another scheme's signature and a timestamp more than five minutes away either way; the published Standard Webhooks and GitHub examples pass; any listed signature or secret may match but an old Stripe `t=` in front of the signed one is refused; multipart bodies are refused; a cache in front does not serve a forged request; no secret panics |
| `cachestore` | `middleware.Cache` with a `Store`: two instances share answers and every rule of the memory cache (query, host, Authorization, Cookie, Set-Cookie, no-store, 5xx, oversized bodies), store keys are hashes, a store that is down or hangs slows nothing and is called once per rest, stored values are checked before use (version, status, lengths, control bytes in Content-Type); with `REDIS_ADDR` set, two instances on `middleware/rediscache`, the TTL reaches Redis, a Redis that is down leaves the app running uncached |
| `autotls` | `ServerConfig.TLSConfig` and the `autotls` module against Pebble, Let's Encrypt's test CA, with the probe's own DNS: a name not in `Hosts` (other names, no name, an IP, look-alikes) never gets a handshake or an order, parallel handshakes for a new name send one order and all get the certificate, letter case, HTTP-01 when the CA cannot reach the TLS port, the port-80 handler redirects GET for listed names only and to the same name, a restart orders nothing again; a CA that refuses is asked once and then left alone, a CA that keeps failing holds handshakes at most about 20 s; TLS below 1.2 is refused whatever the configuration says and the application's configuration is not changed; both certificate sources, no certificate source and `Multiprocess` with ACME are refused |
| `typed` | typed handlers (`goichi.Get`, `Post`, `Put`, `Patch`, `Delete`): the status of each method (POST 201, others 200, an empty struct 204), an `In` of `struct{}` never reads the body, validate tags always hold (422) and a body that cannot be read gets 400 before the handler runs, errors and panics reach the central error handler, `Logger`, `Prometheus` and `AnswerError` with the status the client gets, `HTTPError` answers its status and message (also wrapped, from a plain handler and through an app's `ErrorHandler`) and a status outside 400-599 answers 500 without the message, `Reply` sets the status and one outside 200-599 answers 500 with the next answer on the connection still its own, strings are text and `[]byte` octet-stream, route middleware runs before the body is bound, groups and the `Router`, `param` / `query` / `header` fields come from their source only |
| `fuzz` | Go fuzz targets in [`fuzz/`](fuzz): the router against a reference matcher (priority, parameter names, catch-alls); `Redirect` and `RedirectExternal` against a browser's reading of the URL; `ClientIP` spoofing; `Static`, `SendFile`, `SendFS`, `Download` (files outside the root, `Range`, `Content-Disposition`); `SetCookie` attribute injection; SSE event framing; `Bind` and its validation; JWT and JWKS key and algorithm choice; MCP Streamable HTTP replies; `pubsub` topics, limits and delivery; `Idempotency-Key` header reading against RFC 8941 strings; webhook signatures against signers written from each sender's documentation; values read back from a cache store; the `autotls` port-80 handler, whose redirects must lead to the listed name it was asked for in a browser's reading and which answers 404 for every other Host; `AllowedHosts`, where a link built from a Host it let in must lead to the app; `WrapHTTP` against goichi: a net/http handler must read the path, route parameters, query, form, files, headers and cookies as the middleware in front of it did; a typed route against `Bind` written by hand: the same request gets the same status, Content-Type and body |

## Running

Needs Go and Python 3. The checks use loopback ports 3000, 3120-3123, 3130,
3183-3186, 3190-3192, 3401-3407, 3500-3501 and 3520-3526 (3524 also UDP). The
`autotls` set installs Pebble with `go install`, so it needs the network the first time.

```bash
bash run.sh                        # against the goichi version in go.mod
GOICHI_REF=master bash run.sh      # against goichi master, or any tag or commit
PROBES=mcphttp bash run.sh         # one set (release, ipv6, mcphttp, errors, panics, cors, session, upload, options, nethttp, pubsub, idempotency, webhook, cachestore, autotls, typed, fuzz)
SKIP="options pubsub" bash run.sh      # every set but these
GOICHI_DIR=../goichi bash run.sh   # against a local goichi checkout, before pushing
REDIS_ADDR=127.0.0.1:6379 PROBES=session bash run.sh   # the session set on Redis too; uses keys under probe:
PROBES=fuzz FUZZTIME=2m bash run.sh                    # fuzz every target for 2 minutes
PROBES=fuzz FUZZTIME=10m FUZZ=FuzzRouter bash run.sh   # one target
```

`run.sh` puts `go.mod` back the way it was when it finishes. On Windows, point
`PYTHON` at a Windows Python.

Without `FUZZTIME` the fuzz targets run once over their seed inputs, as ordinary
tests. A failure names the promise that broke but not the input behind it; set
`FUZZ_DETAIL=1` to print the values. An input that fails while fuzzing is saved
under `fuzz/testdata/fuzz/`, where `go test` replays it on every run until it is
deleted.

## In CI

- Every night at 02:17 (UTC+7) the probes run against goichi `master`. A failure
  opens an issue labelled `probe-failure`, or comments on the open one.
- The Go sets run a second time with the race detector, every night and on every
  push and pull request.
- Every night each fuzz target also runs for three minutes against goichi
  `master`, two of them in each job, continuing from the corpus of the last run of
  that job that passed, which is kept in the Actions cache. A failure opens or
  comments on the same issue. Run logs are public, so a failure there does not show
  the input: rerun that target locally (`FUZZ=<target>` above) to find it.
- **Run workflow** on the Probes workflow takes any goichi tag, branch or commit,
  for checking a commit before it is tagged, and how long to fuzz each target.
- Pushes and pull requests here run against the version pinned in `go.mod`, with
  the fuzz targets over their seed inputs only.

## Licence

MIT, see [LICENSE](LICENSE). Report vulnerabilities in goichi through
[goichi's security policy](https://github.com/goichi-dev/goichi/security/policy).
