# olx-mcp

`olx-mcp` is a Go [MCP](https://modelcontextprotocol.io) server for **OLX.ua**. Use it to search ads, read an ad, or save a search and check it for new ads and price drops. It runs as one static binary, starts in about 5 ms, and needs no separate runtime.

The server uses OLX’s internal REST API (`GET /api/v1/offers`). No login is required.

**Privacy:** The server doesn’t request phone numbers, parse the API’s seller objects, or return separate fields for seller names or contact details. It does return the seller’s ad description, which may include a name or phone number the seller entered.

## Install

Download a binary from [GitHub Releases](https://github.com/scarletbean01/olx-mcp/releases) or build it from source:

```sh
devenv shell -- build          # creates bin/olx-mcp
```

The server speaks MCP over stdio. In the examples below, replace `/absolute/path/to/bin/olx-mcp` with the full path to your binary (`olx-mcp.exe` on Windows).

### Claude Code

```sh
claude mcp add --scope user olx -- "/absolute/path/to/bin/olx-mcp"
```

### Pi

Use [Pi’s built-in MCP support](https://github.com/earendil-works/pi/blob/main/packages/coding-agent/docs/mcp.md):

```sh
pi mcp add olx --exposure direct -- "/absolute/path/to/bin/olx-mcp"
pi mcp list
```

This adds the server for your user account and exposes its tools directly. If Pi is already open, run `/reload`, then `/mcp` to check the connection.

### OpenCode

In [OpenCode v2](https://opencode.ai/docs/mcp-servers/), run:

```sh
opencode mcp add olx --global -- "/absolute/path/to/bin/olx-mcp"
opencode mcp list
```

For [OpenCode v1](https://opencode.ai/v1/docs/mcp-servers/), add `olx` directly under `mcp` in your project’s `opencode.json` or in `~/.config/opencode/opencode.json` for all projects:

```json
{
  "mcp": {
    "olx": {
      "type": "local",
      "command": ["/absolute/path/to/bin/olx-mcp"]
    }
  }
}
```

### Oh My Pi (OMP)

Add `olx` under `mcpServers` in `~/.omp/agent/mcp.json` (user) or `.omp/mcp.json` (project). If you use a named profile, see [OMP’s config paths](https://github.com/can1357/oh-my-pi/blob/main/docs/mcp-config.md#profiles).

```json
{
  "mcpServers": {
    "olx": {
      "type": "stdio",
      "command": "/absolute/path/to/bin/olx-mcp"
    }
  }
}
```

In OMP, run `/mcp reload` to load the change and `/mcp test olx` to check the connection.

### Hermes Agent

Use the [Hermes MCP CLI](https://hermes-agent.nousresearch.com/docs/user-guide/features/mcp#adding-a-server-from-the-command-line):

```sh
hermes mcp add olx --command "/absolute/path/to/bin/olx-mcp"
hermes mcp test olx
```

Keep the tools you want when prompted. Start a new Hermes session or run `/reload mcp` in your current session.

To try any of these setups without contacting OLX, ask your agent to run `olx_categories` with `refresh=false`.

## Tools

| Tool | What it does |
|---|---|
| `olx_search` | Search ads. Filter by `query`, `category_id`, `city_id`, `price_from`, or `price_to`. Set `sort` to `relevance`, `newest`, `price_asc`, or `price_desc`. Page through results with `limit` (up to 100) and `offset`. |
| `olx_ad` | Get the details of one ad by numeric ID or OLX.ua URL. An uncached URL takes one extra request to resolve to an ID. |
| `olx_categories` | List top-level categories. By default, use the built-in snapshot or this process’s last live refresh without a network request. Set `refresh=true` to fetch the live menu. |
| `olx_watch_add` / `olx_watch_list` / `olx_watch_remove` | Add, list, or remove saved searches in SQLite. |
| `olx_watch_check` | Re-run one watch or all watches. The first check records a baseline; later checks report changes. |

Search results use one plain-text line per ad to save tokens:

```text
id | price | title | place | date | flags | url
943855421 | 26 800 грн. | Apple Macbook Air 13'' M1 | Рівне | 12-14 14:40 | вживане,biz | https://www.olx.ua/d/uk/obyavlenie/...
```

`flags` can include the condition (`нове` or `вживане`), `delivery`, `biz` (business seller), and `promoted`.

### How watches work

- `NEW`: The ad was posted since the previous check.
- `OLD`: The ad was posted earlier, but the watch is seeing it for the first time.
- `DROP`: The ad’s price fell since the watch last saw it.

A watch checks up to its `limit` (at most 50) of the most recently **bumped** ads. OLX can sort by last bump but not by when an ad was first posted. Reports show the size of the window, for example: `inspected the 50 most recently bumped of ~90 matching ads; older ones are not checked`. If an ad appears and falls out of that window between checks, the watch can miss it.

A check that gets stale or partial data fails without changing the watch. Re-adding a watch with the same settings leaves its baseline alone. Changing its settings resets the baseline. Checks run one at a time within a process. If two processes check the same watch, a check can save its results only if the watch hasn’t changed since it started.

## How requests are paced

- **Rate limiter:** All tools in one server process share a rate limiter. By default, it leaves at least 1.2 seconds between requests. Jitter adds a random delay; it never shortens the gap. Retries and redirect hops count too. Separate server processes have separate rate limiters, so their request rates add up.
- **Allowed URLs:** Requests and redirects must use HTTPS on port 443, target `olx.ua` or a subdomain of `olx.ua`, and contain no credentials. The server rejects other URLs, including loopback, before making a request. This also applies to `OLX_BASE_URL`.
- **Circuit breaker:** OLX can return HTTP `403` when an IP sends too many requests. The server opens the circuit breaker as soon as it sees the status, before reading the response body. That process stops sending requests for the cooldown period (10 minutes by default), and the error says how long to wait. Retrying early can extend the ban.
- **HTTP `429`:** If OLX sends a `Retry-After` of 30 seconds or less, all callers in the process wait until that deadline, then the request is retried. A longer `Retry-After` opens the breaker for the requested time, up to 24 hours, instead of retrying early.
- **Search cache:** The cache stores results by filter set, not by page. The server fetches OLX pages of up to 50 ads as needed. A request for 20 ads can fetch one page; the next 20 can come from the cache without another request.
- **Stale-if-error:** If a refresh fails, the last good result stays in the cache and can be returned as `STALE` for up to 6 hours. If a request fails partway through, it can return a `Partial` result with the reason. Watch checks reject both.
- **Shared searches:** Concurrent identical searches share the same fetch. A caller can stop waiting when its own context is canceled or times out.

## Configuration

| Variable | Default | What it controls |
|---|---|---|
| `OLX_MCP_DB` | `$XDG_DATA_HOME/olx-mcp/state.sqlite3` | Path to the SQLite watch database. |
| `OLX_RATE_INTERVAL` | `1.2s` | Minimum gap between requests in one server process. |
| `OLX_COOLDOWN` | `10m` | How long the circuit breaker stays open after HTTP `403`. |
| `OLX_CACHE_TTL` | `10m` | How long cached results stay fresh. |
| `OLX_BASE_URL`, `OLX_USER_AGENT`, `OLX_API_VERSION`, `OLX_SITECODE`, `OLX_LANG` | Built-in defaults | Override OLX connection settings if the internal API changes. `OLX_BASE_URL` must still be an allowed OLX HTTPS origin. |

The server opens SQLite only when you first use a watch tool. If opening the database fails, that call reports the error and the next watch call tries again. Searching doesn’t need the database.

## OLX API notes (verified live on 2026-12-18)

OLX doesn’t document these details for its internal API. The client relies on them, and tests cover most of them.

- **Paging limits:** The upstream API accepts a `limit` of at most **50**. A larger value returns HTTP `400`. The sum of `offset + limit` cannot exceed **1000**, even when `visible_total_count` reports more matches.
- **Promoted ads:** These ads match the query and filters. OLX adds them on top of `limit` and lists their positions in `metadata.source.promoted`. The promoted results can change between requests. The same ad can show up as a promoted result on one request and at its organic position on the next, or appear twice on one page. The client keeps promoted matches, flags them as `promoted`, and removes duplicate ads.
- **Organic offsets:** `offset` counts only organic results. The organic window `(offset=0, limit=40)` matches the combined windows `(0, 20)` and `(20, 20)`. A page can contain fewer organic ads than `limit` without being the last page. Even if every ad on a page is a duplicate, the cursor still advances by the number of organic ads OLX returned.
- **Empty versus invalid responses:** An empty `data` array (`[]`) means no results. A missing, `null`, or non-array `data` field is a malformed response, not an empty page.
- **Sorting:** `sort_by=created_at:desc` uses the last refresh (bump), not the original post date. OLX silently ignores `created_time:desc`. It accepts `filter_float_price:asc|desc`; ascending order starts with price-0 ads (free or exchange). Promoted ads don’t follow the upstream sort, so the client sorts each fetched page before adding it to the cached list. That keeps previously returned positions stable within the cached list, but the order is **per page**, not global.
- **Filter parameters:** Send them directly. OLX silently ignores filters wrapped in `search[...]`.
- **Categories:** `/api/v1/categories` is deprecated and returns “access denied.” The live category menu comes from the home page HTML.
- **Ad URLs:** Slugs such as `...-ID11nFAj.html` can’t be decoded into numeric IDs. The client reads the numeric ID from the ad page footer.

## Development

```sh
devenv shell        # Go, gopls, golangci-lint, jj (or use: direnv allow)
t                   # go test -race ./... (offline)
lint                # golangci-lint
build               # creates bin/olx-mcp
smoke               # live tests with -tags live; about 7 requests, not part of t
```

| Path | What’s there |
|---|---|
| `cmd/olx-mcp` | The stdio server entrypoint. |
| `cmd/gen-categories` | The tool that regenerates the built-in category snapshot. |
| `internal/olx` | The OLX client and parsers. Its `olxtest` package provides an in-process test transport. |
| `internal/policy` | The circuit breaker and TTL cache. |
| `internal/store` | SQLite storage for watches and the ads they’ve seen. |
| `internal/server` | MCP tools and text formatting. |

The offline tests use `olx.WithTransport(olxtest.Transport(h))` to connect an `http.Handler` without opening a socket. Live tests compile only with `-tags live`, so plain `go test ./...` doesn’t contact OLX.

To regenerate the category snapshot from a saved copy of the home page, run the command below. It reads the file and writes JSON to stdout without using the network.

```sh
go run ./cmd/gen-categories home.html > internal/olx/categories.json
```

This is a colocated [Jujutsu](https://jj-vcs.github.io/jj/) repo. Use `jj st` to check status, `jj describe` to set a change description, and `jj new` to start a new change.

See [AGENTS.md](AGENTS.md) for contributor and agent guidance. Packages with their own `AGENTS.md` document the rules their code relies on.
