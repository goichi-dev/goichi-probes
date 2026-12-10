# goichi-probes

[![Probes](https://github.com/goichi-dev/goichi-probes/actions/workflows/probes.yml/badge.svg)](https://github.com/goichi-dev/goichi-probes/actions/workflows/probes.yml)

Attacker-side runtime checks for [goichi](https://github.com/goichi-dev/goichi).
They start real goichi servers on loopback and send them what an attacker would:
smuggled requests, path traversal, deeply nested JSON, forged proxy headers,
forged or expired tokens, DNS-rebinding origins. A check passes when goichi
refuses it the way it promises to.

goichi keeps no tests in its own repository; these checks live here instead and
run against goichi's `master` every night, so a change that weakens a defence is
found the day after it is merged.

## What is checked

| Set | Checks |
|---|---|
| `release` | the README quick start; routing; path traversal on `Static`; JSON nesting up to 2M levels; request smuggling (CL+TE, duplicate Content-Length, malformed Transfer-Encoding, bare LF, CR in headers) directly and through the reverse proxy; forwarding headers from untrusted and trusted proxies, for HTTP and WebSocket; MQTT and raw-TCP MCP auth; secrets kept out of logs |
| `ipv6` | every protocol server and the TCP proxy on `::1`; `IPHash` sends a client's WebSocket to the backend its HTTP requests reach |
| `mcphttp` | MCP Streamable HTTP: Origin and DNS rebinding, cross-site form posts, methods, batches, sizes, nesting, proxied clients without auth, bad, expired and `alg: none` tokens, claims, tool timeouts and panics, through the official MCP Go SDK |

## Running

Needs Go and Python 3. The checks use loopback ports 3000, 3120-3123, 3130,
3183-3186, 3190-3192, 3401-3407 and 3500-3501.

```bash
bash run.sh                        # against the goichi version in go.mod
GOICHI_REF=master bash run.sh      # against goichi master, or any tag or commit
PROBES=mcphttp bash run.sh         # one set
GOICHI_DIR=../goichi bash run.sh   # against a local goichi checkout, before pushing
```

`run.sh` puts `go.mod` back the way it was when it finishes. On Windows, point
`PYTHON` at a Windows Python.

## In CI

- Every night at 02:17 (UTC+7) the probes run against goichi `master`. A failure
  opens an issue labelled `probe-failure`, or comments on the open one.
- **Run workflow** on the Probes workflow takes any goichi tag, branch or commit,
  for checking a commit before it is tagged.
- Pushes and pull requests here run against the version pinned in `go.mod`.

## Licence

MIT, see [LICENSE](LICENSE). Report vulnerabilities in goichi through
[goichi's security policy](https://github.com/goichi-dev/goichi/security/policy).
