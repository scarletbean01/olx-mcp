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
| `smoke` | live tests against olx.ua (~7 requests). Only when asked; never in `t`. |

Outside an interactive shell: `devenv shell -- bash -c 'build && lint && t'`. A `devenv shell` call costs
~18 s of evaluation, so batch commands into one call.

## Layout

```
cmd/olx-mcp        entry point: wiring only
internal/olx       OLX client: HTTP, rate limit, breaker, cache, parsing
internal/policy    circuit breaker + TTL cache (no OLX knowledge)
internal/store     SQLite: saved watches and per-watch seen ads
internal/server    MCP tools, input schemas, text formatting
```

Dependency direction: `cmd -> server -> olx, store`; `olx -> policy`. `store` and `policy` import nothing
from this module. Keep it that way.

## Rules that are easy to break

1. **stdout is the MCP protocol channel.** Never `fmt.Print*` or log to stdout. Diagnostics go to stderr.
2. **Every OLX request goes through `olx.Client.get`.** It is the only place that applies the shared rate
   limiter and the 403 circuit breaker. Do not create another `http.Client` or call OLX around it.
3. **Never fetch, store or return phone numbers or seller names.** `Ad` deliberately has no such fields.
4. **Tests must not touch the network.** Use `httptest`. Live checks live in `live_test.go`, gated by
   `OLX_LIVE=1`, and only run when the user asks. OLX bans IPs that send bursts.
5. **No JSON in tool results.** Results are compact text; tools return `Out = any` so the SDK adds no
   `StructuredContent`. A test enforces it.
6. **Don't put a username or other personal detail in code, module path, User-Agent or requests.**
   The module is `olx-mcp`.

## Conventions

- Comments explain *why*, mostly OLX behaviour that was verified live. Keep dates on such claims.
- Fix a bug with a regression test first; confirm it fails without the fix.
- When OLX behaviour turns out different from what the code assumes, update the README "OLX API notes"
  in the same change.
- Errors shown to the model must say what to do next (see `olx.BlockedError`).
- Prefer the standard library; keep dependencies few. Current deps: go-sdk, x/net/html, x/sync,
  x/time, modernc.org/sqlite (pure Go, which keeps the build cgo-free).

## Version control

Colocated jujutsu repo: use `jj`, not `git`. `jj st`, `jj describe -m`, `jj commit -m`, `jj new`.
Do not push unless asked. Commit messages end with the attribution line the session requires.
