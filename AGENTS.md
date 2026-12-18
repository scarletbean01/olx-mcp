# AGENTS.md

MCP server (stdio) for OLX.ua, in Go. Read `README.md` first: it documents the OLX API behaviour this
code depends on. Each package has its own `AGENTS.md` with that package's invariants.

## Commands

Everything runs inside devenv (`devenv shell`, or `direnv allow`). Go is not installed on the host.

| Command | Does |
|---|---|
| `t` | `CGO_ENABLED=1 go test -race ./...` (offline) |
| `lint` | `golangci-lint run ./...` (must stay at 0 issues) |
| `build` | `bin/olx-mcp`, static, `CGO_ENABLED=0` |
| `smoke` | `go test -tags live`: live tests against olx.ua (~7 requests). Only when asked; never in `t`. |

Outside an interactive shell: `devenv shell -- bash -c 'build && lint && t'`. A `devenv shell` call costs
~18 s of evaluation, so batch commands into one call.

## Layout

```
cmd/olx-mcp        entry point: wiring only (plus a real-stdio test)
cmd/gen-categories regenerates the built-in category snapshot from a saved home page
internal/olx       OLX client: HTTP, rate limit, breaker, cache, parsing
internal/olx/olxtest  in-process test transport (no sockets)
internal/policy    circuit breaker + TTL cache (no OLX knowledge)
internal/store     SQLite: saved watches and per-watch seen ads
internal/server    MCP tools, input schemas, text formatting
```

Dependency direction: `cmd -> server -> olx, store`; `olx -> policy`. `store` and `policy` import nothing
from this module. Keep it that way.

## Rules that are easy to break

1. **stdout is the MCP protocol channel.** Never `fmt.Print*` or log to stdout. Diagnostics go to stderr.
2. **Every OLX request goes through the client's `gate` transport** (`olx.Client`). It is the only place
   that enforces the origin policy (https, olx.ua, port 443), the shared rate limiter and the 403 circuit
   breaker, and it sees every attempt: retries and redirect hops included. Do not create another
   `http.Client` or call OLX around it.
3. **Never request phone numbers, and never expose seller identity.** `Ad` has no such fields and the
   seller objects are not parsed. Descriptions are seller-authored and pass through as written; do not
   claim they are scrubbed.
4. **Tests must not touch the network.** Plug a handler in with `olx.WithTransport(olxtest.Transport(h))`
   (or `olxtest.Forbidden` to prove no request happens). Never point a test at a loopback listener: the
   origin policy is the production one. Live checks sit behind `//go:build live` in `live_test.go` and only
   run when the user asks. OLX bans IPs that send bursts.
5. **No JSON in tool results.** Results are compact text; tools return `Out = any` so the SDK adds no
   `StructuredContent`. A test enforces it. Every interpolated field goes through `clean`/`cleanURL`.
6. **Don't put a username or other personal detail in code, module path, User-Agent or requests.**
   The module is `olx-mcp`.

## Conventions

- Comments explain *why*, mostly OLX behaviour that was verified live. Keep dates on such claims.
- Fix a bug with a regression test first; confirm it fails without the fix (mutate the fix away and
  watch the test go red; a test that cannot fail is not a regression test).
- Fixtures are real captures with seller data stripped (`internal/olx/testdata/README.md`). A test fails
  if it comes back.
- When OLX behaviour turns out different from what the code assumes, update the README "OLX API notes"
  in the same change.
- Errors shown to the model must say what to do next (see `olx.BlockedError`).
- Prefer the standard library; keep dependencies few. Current deps: go-sdk, x/net/html, x/sync,
  x/time, modernc.org/sqlite (pure Go, which keeps the build cgo-free).

## Version control

Colocated jujutsu repo: use `jj`, not `git`. `jj st`, `jj describe -m`, `jj commit -m`, `jj new`.
Do not push unless asked. Commit messages end with the attribution line the session requires.
