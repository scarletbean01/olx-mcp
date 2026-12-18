# internal/store

SQLite persistence for watches and what each watch has already reported. Imports nothing from this
module (filters are stored as opaque JSON; `server` owns their shape).

- **Seen state is per watch** (`seen(watch, ad_id)`). An ad shown by a plain search must still be new the
  first time a watch sees it. Do not make it global.
- **`Observe` is one transaction**: classify (new / price drop / unchanged), upsert, set `last_check`,
  prune. `Diff.FirstRun` is `last_check IS NULL`. New ids come back in input order.
- A price drop is reported once: the stored price is always updated. Only `old > new` with both numeric
  counts; `nil -> price` and increases do not.
- **Re-adding a watch resets its baseline** (`AddWatch` clears `seen` and `last_check`), because changed
  filters mean a different result set.
- Rows not seen for 90 days are pruned on each `Observe`.
- Driver is `modernc.org/sqlite` (pure Go) so the binary stays static with `CGO_ENABLED=0`. Do not switch
  to a cgo driver.
- `Open` sets WAL + `busy_timeout(5000)` because several MCP clients can run several server processes
  on one file. `SetMaxOpenConns(1)` keeps `:memory:` coherent; do not raise it without checking.
- Path: `$OLX_MCP_DB`, else `$XDG_DATA_HOME/olx-mcp/state.sqlite3`. Schema changes need a migration
  story: `CREATE TABLE IF NOT EXISTS` does not alter existing tables.
- Tests use a temp dir; `s.now` is injectable for the pruning test.
