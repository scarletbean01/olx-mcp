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
- Defaults trim output: 3 photos, description cut at 2000 chars, watch baseline previews 10 ads.

## Schemas

`schemaFor[T]` infers from struct tags (`jsonschema:"description"`), then adds enums and bounds that tags
cannot express (`sort` enum, `limit`/`offset` ranges). The SDK validates input before the handler runs
and returns a tool error naming the valid values, so the model can self-correct. Use `0` as "unset" for
optional numbers; pointers make the schema nullable.

## Errors

Return `error` from a handler: the SDK turns it into an `IsError` result the model can read. Write the
message for the model: say what happened and what to do (`olx.BlockedError` says how long to wait and
not to retry). Never `panic`; never write to stdout.

## Watches

- `checkOne` searches with `Sort: newest`, `Limit: w.MaxAds` and `MaxAge: -1` (a check must see
  current data, never a cached list).
- **It refuses to record stale data**: if `res.Stale`, return an error and leave state untouched, or
  "last checked" lies and new ads can be hidden.
- Labels: `NEW` = posted after the previous check; `OLD` = posted earlier but first seen by this watch
  (bumped back into the newest-50 window, or boosted into view); `DROP` = price fell. The first check is
  a baseline.
- Checking all watches stops at the first `BlockedError` rather than hammering a banned IP.
- Watch filters persist as `watchFilters` JSON in `store`; adding a field is backwards compatible,
  renaming one is not.

## Tests

`setup(t)` starts a fake OLX over `httptest` and connects a real MCP client through
`mcp.NewInMemoryTransports()`. Test through the protocol (`e.call(...)`), not by calling handlers.
