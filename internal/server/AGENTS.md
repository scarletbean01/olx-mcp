# internal/server

MCP tool layer: input schemas, handlers, text formatting. Depends on `olx` and `store`.

## Token budget (the point of this package)

- Tool results are **compact plain text**, never JSON. Handlers return `(*mcp.CallToolResult, any, error)`
  with `Out = any` and fill `Content` themselves, so the SDK adds no `StructuredContent` and nothing is
  sent twice. `server_test.go` fails if a tool returns `StructuredContent` or an output schema.
- Ad line format: `id | price | title | place | date | flags | url`. The legend lives **once**, in the
  `olx_search` description and the server instructions, not in every reply. If you change a column,
  update both texts and `TestSearchOutputIsCompactLines`.
- Tool definitions are paid for every session. `TestToolsAreListedWithTightSchemas` caps the total at
  9000 bytes (currently ~4.5 KB). Keep descriptions short; put detail in field `jsonschema` tags only
  when the model needs it.
- Defaults trim output: 3 photos (`photos` is a `*int`: omitted = 3, an explicit 0 = none; keep it
  optional in the schema), description cut at 2000 chars, watch baseline previews 10 ads.
- **Every interpolated field goes through `clean` (text) or `cleanURL` (URLs).** `clean` turns control
  characters, including newlines, into spaces and replaces the `|` delimiter; `cleanURL` drops control
  characters and escapes spaces and `|`. Model-supplied text (the search label) and OLX-supplied text
  (titles, slugs, photo URLs, warnings) are both untrusted. `TestModelControlledTextCannotBreakTheLineFormat`
  guards it; a new output field needs the same treatment.

## Schemas

`schemaFor[T]` infers from struct tags (`jsonschema:"description"`), then adds enums and bounds that tags
cannot express (`sort` enum, `limit`/`offset` ranges). The SDK validates input before the handler runs
and returns a tool error naming the valid values, so the model can self-correct. Use `0` as "unset" for
optional numbers *unless 0 is a meaningful value* (`photos`), in which case use a pointer.

## Errors

Return `error` from a handler: the SDK turns it into an `IsError` result the model can read. Write the
message for the model: say what happened and what to do (`olx.BlockedError` says how long to wait and
not to retry). Never `panic`; never write to stdout.

## Watches

- `checkOne` searches with `Sort: newest`, `Limit: w.MaxAds` and `MaxAge: -1` (a check must see
  current data, never a cached list).
- **It refuses to record anything that is not `res.Complete()`** (stale *or* partial): return an error and
  leave state untouched, or "last checked" lies and the ads it missed later surface as `OLD`. The error
  wraps `res.Cause` with `%w`, so the all-watches loop can still recognise a `BlockedError` and stop.
- **Revision guard.** `watchCheck` takes `checkSem` (one check at a time per process) *before* it reads
  watches, then passes the `Rev` it read to `st.Observe`. Taking the lock after reading would make a queued
  call hold a revision the call ahead of it is about to replace. `ErrWatchChanged` (replaced, recreated,
  or checked elsewhere meanwhile) is reported for that watch and nothing is recorded.
- `olx_watch_add` runs `olx.SearchParams.Validate()` before opening SQLite, so a watch that every check
  would reject (inverted prices, negative ids) is never saved. Identical re-add: "baseline is kept";
  changed: "saved" and the baseline resets, hence `DestructiveHint`.
- A check inspects a bounded window (the `MaxAds` most recently bumped). Output always says so through
  `windowNote`; do not drop it, it is how the model knows detection is not exhaustive.
- Labels: `NEW` = posted after the previous check; `OLD` = posted earlier but first seen by this watch
  (bumped back into the newest-50 window, or boosted into view); `DROP` = price fell. The first check is
  a baseline.
- Checking all watches stops at the first `BlockedError` rather than hammering a banned IP.
- Watch filters persist as `watchFilters` JSON in `store`; adding a field is backwards compatible,
  renaming one is not.

## Tests

`setup(t)` plugs a fake OLX into the client through `olxtest.Transport` (no sockets) and connects a real
MCP client through `mcp.NewInMemoryTransports()`. `setupWith(t, handler)` serves a custom upstream.
`e.store()` opens a second connection to the same database, which is how another server process would
see it. Test through the protocol (`e.call(...)`), not by calling handlers.
