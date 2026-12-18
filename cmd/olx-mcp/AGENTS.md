# cmd/olx-mcp

Entry point. **Wiring only**: no business logic here.

- Builds `olx.Client` from `olx.ConfigFromEnv()`, hands `server.New` a *lazy* store opener, runs the
  server on `mcp.StdioTransport` until SIGINT/SIGTERM.
- The store opens on first use, under a mutex. Only a *success* is cached: a failed open returns its
  error to that call and the next call retries (a full disk or missing directory is often transient).
  A plain search never touches SQLite, so a broken database path cannot stop search from working.
  Keep it lazy, and never cache the error.
- **stdout belongs to the protocol.** Only `version` and `help` may print to stdout/stderr, and only
  because they exit before the server starts. Everything else uses `slog` on stderr.
- Version comes from `-X olx-mcp/internal/olx.Version=...` (the `build` script sets it). The same
  value is the MCP server version and part of the User-Agent.
- New environment variables belong in `olx.ConfigFromEnv`, not here. Update `usage` and the README table.
- `main_test.go` re-executes the test binary as the server (`OLX_MCP_TEST_MAIN=1` in `TestMain`) and talks
  to it over real stdin/stdout. It proves the handshake works (any stray byte on stdout breaks it), that
  no database file is created until a watch tool is used, and that a failed open is retried. The child
  gets a dead `HTTPS_PROXY`, so nothing can reach OLX. Tool behaviour is tested in `internal/server`.
- `cmd/gen-categories` is a separate tool, not part of the server: it reads a saved home page and
  writes the category snapshot JSON to stdout.
