# internal/olx

Client for OLX.ua's internal REST API. The most fragile package: it encodes undocumented behaviour.
The authoritative list is in `types.go` (package doc) and the README "OLX API notes". Read both before
changing search, paging or sorting.

## Invariants

- **One door to the network: `Client.get`** (`client.go`). Limiter -> breaker -> request -> status
  handling. 403/401 trips the breaker and is never retried; 429 retries with backoff then trips.
  `ResolveAdID`, `Categories` and `Ad`/`Search` all use it. Do not bypass it.
- **Promoted ads are real matches.** Keep them, flag `Ad.Promoted`. Never filter them out by default.
  OLX can return an ad only as a promoted extra on one call, and the same ad twice on one page.
- **Organic copy beats promoted copy** when one id appears twice (`fetchPage` / `dropPromotedCopy`).
- **Paging:** request `limit=50` (400 above that), advance `nextOffset` by the *organic* count.
  A short organic page is NOT the last page. Stop on: empty page, nothing new, `offset >= total`,
  or `offset >= MaxResults` (1000).
- **Sorting:** `newest` = `created_at:desc` = last refresh. `created_time:desc` is ignored by OLX, so it
  is not a valid `Sort`. Promoted extras ignore the sort, so `searchState.ordered` re-sorts the merged
  list client-side for `newest` and `price_*`; `relevance` keeps server order.
- **Cache is per filter set, not per page** (`SearchParams.cacheKey` excludes limit/offset). One
  `searchState` grows page by page under its own mutex, which also makes concurrent identical searches
  share one request. `MaxAge < 0` forces a refetch; the old state stays as the stale fallback.
- **Stale-if-error:** `Search`/`Ad` serve cached data marked `Stale` when `isServeStale(err)`. Never for
  not-found, bad input or cancellation.
- `parseOffer` is deliberately tolerant: unknown fields ignored, odd param shapes skipped, a malformed
  offer is dropped without failing its page. `Ad` has no seller or phone fields on purpose.
- HTML is used only for the category menu (refresh) and for resolving an ad URL to its numeric id
  (slugs like `-ID11nFAj` cannot be decoded). Match `data-testid`/`data-cy` only, never CSS classes.

## Tests

- `client_test.go` uses `fakeOLX` (an `httptest` server that mimics promoted extras and 50-item pages).
  Reuse it. Set `RateInterval` tiny via `testConfig`. `c.now` can be overridden to age the cache.
- `live_test.go` hits olx.ua; gated by `OLX_LIVE=1`; run only on request.
- Fixtures in `testdata/` are trimmed captures. `categories.json` is generated:
  `OLX_UPDATE_CATEGORIES=<home.html> go test ./internal/olx -run UpdateCategories`.
- `isLoopback` in `isOLXHost` exists so tests can point at `httptest`; do not widen it.

## When OLX changes

Probe with a handful of `curl` calls (a few seconds apart, honest User-Agent), update the package doc,
add a test that pins the new behaviour, then fix the code.
