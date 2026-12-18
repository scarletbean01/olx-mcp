# olx-mcp

An [MCP](https://modelcontextprotocol.io) server for **OLX.ua** in Go: one static binary, no runtime,
~5 ms to start. Search ads, read one ad, and watch searches for new ads and price drops.

It talks to OLX's internal REST API (`GET /api/v1/offers`) with no login. It never fetches or returns
phone numbers or seller names.

## Tools

| Tool | What it does |
|---|---|
| `olx_search` | Search. Filters: `query`, `category_id`, `city_id`, `price_from/to`; `sort` = `relevance`, `newest`, `price_asc`, `price_desc`; paging via `limit` (≤100) and `offset`. |
| `olx_ad` | One ad in full. Takes a numeric id or an olx.ua URL (a URL costs one extra request). |
| `olx_categories` | Top-level categories. Served from a built-in snapshot, no request; `refresh=true` fetches live. |
| `olx_watch_add` / `olx_watch_list` / `olx_watch_remove` | Manage saved searches (SQLite). |
| `olx_watch_check` | Re-run one watch or all. Reports `NEW` (posted since last check), `OLD` (posted earlier, first seen now) and `DROP` (price fell). The first check records a baseline. |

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

- **One shared rate limiter** (default 1 request / 1.2 s + jitter) covers every tool.
- **A 403 opens a circuit breaker** (default 10 min). While open, *no* request leaves the machine, and the
  error tells the model how long to wait. `429` is retried with backoff, honouring `Retry-After`.
- **Results are cached per filter set, not per page.** Pages are fetched lazily at the maximum size of 50,
  so 20 ads cost 1 request and the next 20 cost none.
- **Stale-if-error.** If OLX refuses, the last good result is served and marked `STALE`. A watch check
  refuses to record stale data instead.
- Concurrent identical searches share one request.

## Configuration

| Variable | Default | |
|---|---|---|
| `OLX_MCP_DB` | `$XDG_DATA_HOME/olx-mcp/state.sqlite3` | watch database, opened lazily |
| `OLX_RATE_INTERVAL` | `1.2s` | minimum gap between any two requests |
| `OLX_COOLDOWN` | `10m` | how long to stop after a 403 |
| `OLX_CACHE_TTL` | `10m` | how long results stay fresh |
| `OLX_BASE_URL`, `OLX_USER_AGENT`, `OLX_API_VERSION`, `OLX_SITECODE`, `OLX_LANG` | | OLX rotates internal details; nothing is baked in |

## OLX API notes (verified live, 2026-12-18)

These are not documented anywhere; most cost a bug to learn, and most are pinned by a test.

- `limit` is capped at **50** (`>50` is HTTP 400). `offset + limit` is capped at **1000**; `visible_total_count`
  is the real number of matches.
- **Promoted ads are real matches**, not filler: they satisfy the query and filters. They are injected *on top of*
  `limit`, listed in `metadata.source.promoted`, and **differ from request to request**. An ad can appear *only*
  as a promoted extra on one call and in its organic slot on the next; it can even appear twice on one page.
  Dropping them loses results and makes watches flaky. They are kept and flagged `promoted`.
- `offset` counts organic ads, and organic windows compose exactly (`(0,40)` = `(0,20)+(20,20)`). A page may hold
  fewer than `limit` organic ads without being the last one.
- Sorting: `sort_by=created_at:desc` orders by **last refresh (bump)**, not creation. `created_time:desc` is
  silently ignored. `filter_float_price:asc|desc` works; ascending starts with price-0 (free/exchange) ads.
  Promoted extras ignore the sort, so sorted queries are re-sorted client-side.
- Filter params must **not** be wrapped as `search[...]` (silently ignored).
- `/api/v1/categories` is deprecated ("access denied"). Categories come from the home page HTML.
- URL slugs (`...-ID11nFAj.html`) are not numerically decodable; the numeric id is read from the ad page footer.

## Development

```sh
devenv shell        # Go, gopls, golangci-lint, jj  (or: direnv allow)
t                   # go test -race ./...
lint                # golangci-lint
build               # bin/olx-mcp
smoke               # live tests against olx.ua (~7 requests); never part of `t`
```

Layout: `internal/olx` (client, parsing), `internal/policy` (circuit breaker, TTL cache),
`internal/store` (SQLite watches), `internal/server` (MCP tools + formatting), `cmd/olx-mcp`.

To refresh the built-in category snapshot from a saved home page:
`OLX_UPDATE_CATEGORIES=home.html go test ./internal/olx -run UpdateCategories`.

The repo is a colocated [jujutsu](https://jj-vcs.github.io/jj/) repo (`jj st`, `jj describe`, `jj new`).

Contributor and agent guidance: [`AGENTS.md`](AGENTS.md) at the root, plus one `AGENTS.md` per package
with that package's invariants.
