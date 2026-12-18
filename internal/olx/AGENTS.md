# internal/olx

Client for OLX.ua's internal REST API. The most fragile package: it encodes undocumented behaviour.
The authoritative list is in `types.go` (package doc) and the README "OLX API notes". Read both before
changing search, paging or sorting.

## Invariants

- **One door to the network: the `gate` RoundTripper** (`client.go`), installed on the `http.Client`, so it
  sees every attempt, including retries and redirect hops. In order it: checks the origin, checks the
  breaker, waits on the shared limiter, re-checks the breaker, sends, and **trips the breaker on 401/403
  before any body is read**. `get` only interprets statuses. `ResolveAdID`, `Categories`, `Ad` and
  `Search` all use it. Do not bypass it or add a second `http.Client`.
- **Origin policy** (`originAllowed`): `https`, host `olx.ua` or `*.olx.ua`, port empty or 443, no
  userinfo. It applies to the configured base URL, to pasted ad URLs (http is upgraded to https first)
  and to every redirect. There is no loopback exception; tests use `WithTransport`, not a local server.
- **Pacing is per process.** Jitter is applied *before* the limiter, so it can only widen the gap. A
  `Retry-After` becomes a shared deadline (`holdUntil`) that every caller waits out. One longer than
  `MaxRetryWait` trips the breaker for exactly that long (capped at 24 h) and ends the call.
- **A response `data` that is missing, `null` or not an array is an error** (`decodePage`), never an empty
  page. Only a real `[]` is "no results".
- **Promoted ads are real matches.** Keep them, flag `Ad.Promoted`. Never filter them out by default.
  OLX can return an ad only as a promoted extra on one call, and the same ad twice on one page.
- **Positions are stable.** `searchState.ads` is append-only and `pos` maps an id to its index. A repeated
  id keeps its *first* position; if the repeat is organic it only clears `Promoted` in place. Nothing
  already returned moves, so an offset always means the same ads. Do not "improve" this by replacing or
  re-sorting what was already served.
- **Paging:** request `limit=50` (400 above that). The cursor (`nextOffset`) advances by the *organic*
  count OLX consumed, **independent of dedupe**: a page of already-seen ads still advances it. A short
  organic page is NOT the last page. Stop on: an empty page, no organic ads, `offset >= total`, or
  `offset >= MaxResults` (1000). `More` is never true at 1000, and an empty page past the end does not
  raise `Total`. `maxPagesPerCall` only bounds a runaway loop.
- **Sorting:** `newest` = `created_at:desc` = last refresh. `created_time:desc` is ignored by OLX, so it is
  not a valid `Sort`. Promoted extras ignore the sort, so `sortBatch` sorts each *fetched page* by itself
  and the pages are appended. The result is ordered per page, not globally, by design (see above).
- **Cache is per filter set, not per page** (`SearchParams.cacheKey` excludes limit/offset). Each key has
  a `searchEntry` with `cur` (last good state) and `next` (a refresh in flight). Concurrent callers share
  one refresh. `settleSearch` promotes `next` to `cur` only if at least one page was fetched, so a
  **failed refresh never replaces the last good state**. `MaxAge < 0` forces a refetch. Least-recently-used
  entries are evicted above `maxSearches`. The per-state lock is a 1-slot channel so a waiting caller
  honours its own context.
- **Stale-if-error:** on a failure `Search`/`Ad` serve cached data marked `Stale` (with `Age`, `Cause`,
  `Warning`) when `isServeStale(err)`, and only within `MaxStale`. That includes a known-good *empty*
  result. Never for not-found, bad input or cancellation. A result cut short by an error comes back with
  `Partial` set and the typed `Cause` (so `errors.As(*BlockedError)` works); `Complete()` is
  `!Stale && !Partial`. Anything that records state must require `Complete()`.
- `parseOffer` is tolerant: unknown fields are ignored, odd param shapes skipped, a malformed offer is
  dropped without failing its page. **A price of `null`/missing is unknown (nil), not 0.** `Ad` has no
  seller or phone fields on purpose.
- `Ad(id)` rejects id <= 0 and a response whose id differs from the request, before caching.
- `Categories(ctx, refresh)`: `refresh=true` always fetches; `false` returns the live copy if one exists,
  else the built-in snapshot, and never makes a request.
- HTML is used only for the category menu and for resolving an ad URL to its numeric id (slugs like
  `-ID11nFAj` cannot be decoded). Match `data-testid`/`data-cy` only, never CSS classes.
- `SearchParams.Validate()` is the one rule set for filters; `server` calls it for watches too.

## Tests

- No test opens a socket. Build a client with `New(testConfig(), WithTransport(olxtest.Transport(h)))`;
  `olxtest.Forbidden` fails the test if it is ever reached. `hardening_test.go` has `scripted` (fixed
  pages by offset, records offsets) and `fakeClock` for time-dependent cases; `client_test.go` has
  `fakeOLX` (mimics promoted extras and 50-item pages). Reuse them. `c.now`/`c.sleep` can be overridden.
- Write a regression test first and prove it fails without the fix. Several tests here were checked by
  deleting their fix: keep them able to fail.
- `live_test.go` carries `//go:build live`; `smoke` runs it; only on request.
- `testdata/` fixtures are sanitized captures (see its README). `categories.json` is generated:
  `go run ./cmd/gen-categories home.html > internal/olx/categories.json`.

## When OLX changes

Probe with a handful of `curl` calls (a few seconds apart, honest User-Agent), update the package doc and
the README notes, add a test that pins the new behaviour, then fix the code.
