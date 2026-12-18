# olx-mcp

An [MCP](https://modelcontextprotocol.io) server for **OLX.ua** in Go: one static binary, no runtime,
~5 ms to start. Search ads, read one ad, and watch searches for new ads and price drops.

It talks to OLX's internal REST API (`GET /api/v1/offers`) with no login.

**Privacy.** It never requests phone numbers, and its output has no seller-name or contact fields; the
API's seller objects are not even parsed. An ad's *description* is written by the seller and is passed
through as written, so it can contain a phone number or a name the seller chose to put there.

## Tools

| Tool | What it does |
|---|---|
| `olx_search` | Search. Filters: `query`, `category_id`, `city_id`, `price_from/to`; `sort` = `relevance`, `newest`, `price_asc`, `price_desc`; paging via `limit` (≤100) and `offset`. |
| `olx_ad` | One ad in full. Takes a numeric id or an olx.ua URL (a URL costs one extra request). |
| `olx_categories` | Top-level categories. A built-in snapshot (or this process's last live refresh), no request; `refresh=true` always fetches live. |
| `olx_watch_add` / `olx_watch_list` / `olx_watch_remove` | Manage saved searches (SQLite). |
| `olx_watch_check` | Re-run one watch or all. Reports `NEW` (posted since last check), `OLD` (posted earlier, first seen now) and `DROP` (price fell). The first check records a baseline. |

**What a watch can and cannot see.** A check inspects a bounded window: the watch's `limit` (≤ 50) most
recently *bumped* ads, because OLX has no creation-time sort. Every report says how much it looked at
(`inspected the 50 most recently bumped of ~90 matching ads; older ones are not checked`). An ad that
appears and then falls out of that window between two checks is not detected, so detection is best-effort,
not guaranteed. A check never records stale or truncated data: if OLX answers only partly, it fails and
leaves the watch untouched. Re-adding a watch with identical filters changes nothing; different filters
replace it and reset its baseline. Checks of one watch cannot overlap or race across processes: each
check commits only if the watch is unchanged since it started.

Results are plain text, one ad per line, to save tokens:

```
id | price | title | place | date | flags | url
943855421 | 26 800 грн. | Apple Macbook Air 13'' M1 | Рівне | 12-14 14:40 | вживане,biz | https://www.olx.ua/d/uk/obyavlenie/...
```

`flags` can hold the condition (`нове`/`вживане`), `delivery`, `biz` (business seller) and `promoted`.

## Install

```sh
devenv shell -- build          # -> bin/olx-mcp
claude mcp add --scope user olx -- /absolute/path/to/bin/olx-mcp
```

Any MCP client works: the server speaks MCP over stdio.

## Being polite to OLX

OLX answers `403` to an IP that sends too much, and retrying only extends the ban. So:

- **One shared rate limiter** (default 1 request / 1.2 s, plus jitter that can only widen the gap) covers
  every tool. It is **per process**: two MCP clients running two servers do not share it, so the combined
  rate is the sum. Every outbound attempt passes it, including retries and redirect hops.
- **Only olx.ua is ever contacted.** Requests and redirects must be `https`, host `olx.ua` or `*.olx.ua`,
  port 443, no credentials. A pasted URL pointing anywhere else (loopback, another host, another port)
  is rejected before any request, and `OLX_BASE_URL` is held to the same rule.
- **A 403 opens a circuit breaker** (default 10 min), opened before the response body is read. While open,
  *no* request leaves the machine, and the error tells the model how long to wait. A `429` with a short
  `Retry-After` (≤ 30 s) is waited out as a deadline shared by every caller and retried; a longer one opens
  the breaker for exactly that long (up to 24 h) instead of being cut short.
- **Results are cached per filter set, not per page.** Pages are fetched lazily at the maximum size of 50,
  so 20 ads cost 1 request and the next 20 cost none.
- **Stale-if-error.** If OLX fails, the last good result is served and marked `STALE`, for at most 6 h.
  A refresh that fails never discards that last good result. A result cut short by an error is returned
  marked `Partial` with its cause. A watch check refuses to record either.
- Concurrent identical searches share one request, and a caller waiting for it still honours its own
  context (cancelling or timing out frees it immediately).

## Configuration

| Variable | Default | |
|---|---|---|
| `OLX_MCP_DB` | `$XDG_DATA_HOME/olx-mcp/state.sqlite3` | watch database, opened lazily |
| `OLX_RATE_INTERVAL` | `1.2s` | minimum gap between any two requests |
| `OLX_COOLDOWN` | `10m` | how long to stop after a 403 |
| `OLX_CACHE_TTL` | `10m` | how long results stay fresh |
| `OLX_BASE_URL`, `OLX_USER_AGENT`, `OLX_API_VERSION`, `OLX_SITECODE`, `OLX_LANG` | | OLX rotates internal details; nothing is baked in. `OLX_BASE_URL` must still be an `https` olx.ua origin |

The database is opened on first use of a watch tool. If that fails (full disk, bad path) the call reports
it and the next call tries again; searches never need it.

## OLX API notes (verified live, 2026-12-18)

These are not documented anywhere; most cost a bug to learn, and most are pinned by a test.

- `limit` is capped at **50** (`>50` is HTTP 400). `offset + limit` is capped at **1000**; `visible_total_count`
  is the real number of matches.
- **Promoted ads are real matches**, not filler: they satisfy the query and filters. They are injected *on top of*
  `limit`, listed in `metadata.source.promoted`, and **differ from request to request**. An ad can appear *only*
  as a promoted extra on one call and in its organic slot on the next; it can even appear twice on one page.
  Dropping them loses results and makes watches flaky. They are kept and flagged `promoted`.
- `offset` counts organic ads, and organic windows compose exactly (`(0,40)` = `(0,20)+(20,20)`). A page may hold
  fewer than `limit` organic ads without being the last one, and a page whose ads were all seen before still
  advances the cursor by what OLX consumed.
- A response whose `data` is missing, `null` or not an array is a malformed response (an error), never an
  empty page; only a real `[]` means "no results".
- Sorting: `sort_by=created_at:desc` orders by **last refresh (bump)**, not creation. `created_time:desc` is
  silently ignored. `filter_float_price:asc|desc` works; ascending starts with price-0 (free/exchange) ads.
  Promoted extras ignore the sort, so each fetched page is sorted client-side **within itself**. Positions
  already returned never move: later pages are appended, so an offset keeps meaning the same ads. The cost
  is that a sorted list is ordered per page, not globally.
- Filter params must **not** be wrapped as `search[...]` (silently ignored).
- `/api/v1/categories` is deprecated ("access denied"). Categories come from the home page HTML.
- URL slugs (`...-ID11nFAj.html`) are not numerically decodable; the numeric id is read from the ad page footer.

## Development

```sh
devenv shell        # Go, gopls, golangci-lint, jj  (or: direnv allow)
t                   # go test -race ./...
lint                # golangci-lint
build               # bin/olx-mcp
smoke               # live tests (go test -tags live); ~7 requests, never part of `t`
```

Layout: `internal/olx` (client, parsing; `olxtest` is its in-process test transport),
`internal/policy` (circuit breaker, TTL cache), `internal/store` (SQLite watches),
`internal/server` (MCP tools + formatting), `cmd/olx-mcp`, `cmd/gen-categories`.

Tests never open a socket: they plug an `http.Handler` in through `olx.WithTransport(olxtest.Transport(h))`.
The live tests only compile with `-tags live`, so a plain `go test ./...` cannot reach olx.ua.

To refresh the built-in category snapshot from a saved copy of the home page (reads a file, writes stdout,
no network): `go run ./cmd/gen-categories home.html > internal/olx/categories.json`.

The repo is a colocated [jujutsu](https://jj-vcs.github.io/jj/) repo (`jj st`, `jj describe`, `jj new`).

Contributor and agent guidance: [`AGENTS.md`](AGENTS.md) at the root, plus one `AGENTS.md` per package
with that package's invariants.
