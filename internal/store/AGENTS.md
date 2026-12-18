# internal/store

SQLite persistence for watches and what each watch has already reported. Imports nothing from this
module (filters are stored as opaque JSON; `server` owns their shape).

- **Seen state is per watch** (`seen(watch, ad_id)`). An ad shown by a plain search must still be new the
  first time a watch sees it. Do not make it global.
- **`Observe` is one transaction**: check the revision, classify (new / price drop / unchanged), upsert,
  set `last_check`, new revision, prune. `Diff.FirstRun` is `last_check IS NULL`. New ids come back in
  input order.
- **Revisions make "sample OLX, then record" safe.** Each watch has a random `rev` token (`newRev`),
  renewed on create, on replace and on every successful `Observe`. A caller reads `Watch.Rev` *before*
  fetching and passes it back; a mismatch returns `ErrWatchChanged` and records nothing. It must be
  random, not a counter: a counter restarts when a watch is deleted and recreated, letting an old check
  match the new watch. Callers must only pass complete, current observations.
- A price drop is reported once: the stored price is always updated. Only `old > new` with both numeric
  counts; `nil -> price` and increases do not.
- **`AddWatch` is one transaction and returns `changed`.** An identical definition (same filters and
  `max_ads`) changes nothing and keeps the baseline. A different one updates the definition, deletes
  `seen`, clears `last_check` and gets a new revision, because changed filters mean a different result set.
- Rows not seen for 90 days are pruned on each `Observe`.
- Driver is `modernc.org/sqlite` (pure Go) so the binary stays static with `CGO_ENABLED=0`. Do not switch
  to a cgo driver.
- `Open` sets WAL, `busy_timeout(5000)` and `_txlock=immediate`: several MCP clients can run several
  server processes on one file, and an immediate transaction takes the write lock up front instead of
  failing when a read upgrades to a write. `SetMaxOpenConns(1)` keeps `:memory:` coherent.
- The path goes into a `file:` URI **escaped** (`net/url`), so `?`, `#` or `%` in a directory name stay
  part of the path. Never build the DSN by concatenation.
- Path: `$OLX_MCP_DB`, else `$XDG_DATA_HOME/olx-mcp/state.sqlite3`.
- **Schema changes need a migration.** `CREATE TABLE IF NOT EXISTS` does not alter existing tables.
  `PRAGMA user_version` records the version (`schemaVersion`); v1 databases lack `rev` and are upgraded
  by `ALTER TABLE` on open, tolerating another process doing it first. Add the next change the same way
  and extend `TestOpenMigratesADatabaseWithoutRevisions`.
- Tests use a temp dir; `s.now` is injectable for the pruning test. Cross-process behaviour is tested
  with two `Store`s on one file (`twoStores`).
