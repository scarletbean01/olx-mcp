# cmd/olx-mcp

Entry point. **Wiring only**: no business logic here.

- Builds `olx.Client` from `olx.ConfigFromEnv()`, hands `server.New` a *lazy* store opener, runs the
  server on `mcp.StdioTransport` until SIGINT/SIGTERM.
- The store opens on first use (`sync.Once`), so a plain search never touches SQLite and a broken
  database path cannot stop search from working. Keep it lazy.
- **stdout belongs to the protocol.** Only `version` and `help` may print to stdout/stderr, and only
  because they exit before the server starts. Everything else uses `slog` on stderr.
- Version comes from `-X olx-mcp/internal/olx.Version=...` (the `build` script sets it). The same
  value is the MCP server version and part of the User-Agent.
- New environment variables belong in `olx.ConfigFromEnv`, not here. Update `usage` and the README table.
- No tests here on purpose; behaviour is covered through `internal/server` (in-memory MCP transport).
  Check the real binary with a stdio JSON-RPC session when changing startup or shutdown.
