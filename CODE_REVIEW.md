# OLX MCP code review

**Scope:** Full working tree, including the Go stdio entrypoint, MCP tools, OLX client and parsers, request and cache policy, SQLite watches, tests, and development setup.

The package layout is sound. Keep the existing separation between `internal/olx`, `internal/server`, `internal/store`, and `internal/policy`. Prioritize enforcing the OLX-only network boundary, preventing invalid watch updates, and making pagination stable over a broad rewrite.

## P1 — Fix first

### Ad URL resolution accepts local destinations

**References:** [URL resolution](internal/olx/html.go#L192), [redirect policy](internal/olx/client.go#L59), [host predicate](internal/olx/client.go#L95).

The production validator allows loopback for `httptest`, and the redirect policy uses the same predicate. Neither restricts ports. A tool advertised as OLX-only should not make requests to local services.

**Recommendation:** Restrict user-supplied URLs and redirects to approved HTTPS OLX origins with an explicit port policy. Inject a test transport or test-only origin policy instead of relaxing production validation.

### An in-flight check can overwrite a replacement watch’s baseline

**References:** [watch check](internal/server/server.go#L377), [watch replacement](internal/store/store.go#L95), [observation transaction](internal/store/store.go#L190).

The server reads the watch, fetches using its filters, then commits observations by name alone. A concurrent replacement or delete-and-recreate can receive the old watch’s results. Overlapping checks can also commit in an order different from the order in which they sampled OLX. The replacement upsert and deletion of existing observations are separate writes. **Confirmed** with two SQLite connections.

**Recommendation:** Reset the definition and observations in one transaction. Use a persisted revision that changes on replacement and successful observation; require the revision captured before the fetch to match when committing. Preserve the baseline when re-adding an identical watch, or correct the tool’s idempotency and destructiveness hints.

### Incomplete or malformed results can advance watch state

**References:** [partial search results](internal/olx/search.go#L166), [page decoding](internal/olx/search.go#L252), [watch validation before commit](internal/server/server.go#L391).

When a later page fails, search can return partial ads and a warning. Watches reject `Stale` but accept these partial results, advancing `last_check`. Ads missed on that run can later be labeled `OLD` instead of `NEW`. A successful HTTP response with a missing or `null` `data` field can also be mistaken for an empty page. **Confirmed** with a failed second page and a response missing `data`.

**Recommendation:** Validate the response envelope. Distinguish a genuine empty array from a malformed payload. Represent completeness and freshness explicitly, and retain the typed cause so all-watch checks can recognize upstream refusals. Commit only complete, fresh observations; interactive search can still display partial or stale data with a warning.

### Numeric offsets can repeat and skip ads within the same cache lifetime

**References:** [promotion replacement and result ordering](internal/olx/search.go#L95), [page merge](internal/olx/search.go#L268), [continuation output](internal/server/format.go#L124).

When a promoted ad appears later in its organic slot, the cache removes the promoted copy and shifts ranks the caller already consumed. Later promotions can also reorder the prefix of a sorted list. The advertised next offset then points into a different list. **Confirmed** a duplicate and an omission across two client pages.

**Recommendation:** Freeze positions already returned within a paging session, or materialize a fixed snapshot before promising global sort order. With arbitrary later promotions, lazy fetching cannot guarantee both stable offsets and strict global sort. Keep cursor progress separate from deduplication: a page with no new organic IDs can still advance the upstream offset. Don’t advertise offset `1000` when the tool rejects it, and don’t inflate the upstream total for an empty page beyond the end.

## P2 — Robustness and correctness

| Finding | Recommendation |
| --- | --- |
| **Refresh failure handling can race and discard the last good search.** [`Search` reads `st.ads` outside the state mutex](internal/olx/search.go#L185). A replacement is published before it fetches successfully, and fallback doesn’t enforce [`MaxStale`](internal/olx/config.go#L28). | Keep the last usable snapshot separate from the in-flight refresh; coordinate publication and cleanup. Bound stale retention, preserve a known-good empty result where it covers the request, and let waiting callers honor cancellation. |
| **Actual HTTP sends don’t follow the documented pacing policy.** [Jitter follows limiter admission](internal/olx/client.go#L104), so it can shorten spacing between sends. Redirect hops bypass admission, a `403` trips the breaker only after reading the body, and [`Retry-After`](internal/olx/client.go#L174) initially pauses only the receiving caller and can be shortened by the parser. | Apply the shared gate at every outbound attempt, including redirects. Trip on refusal headers, use a shared deadline for `429`, and end the current call rather than retrying before a valid long deadline. Document that the policy is per process unless processes coordinate. |
| **A missing numeric price becomes zero.** [`parseOffer`](internal/olx/parse.go#L105) unmarshals JSON `null` into a `float64`, so an unknown price can sort as free or trigger a false `DROP`. **Confirmed.** | Decode into a nullable value and test missing, null, and explicit zero separately. |
| **Watches accept filters that search rejects or ignores.** [`watchAdd`](internal/server/server.go#L271) accepts inverted price bounds; negative IDs can pass its filter check and then be dropped when [building the query](internal/olx/search.go#L53). The inverted-range case is **confirmed**. | Share filter validation and run it before opening SQLite. Reject negative IDs and invalid price ranges consistently. |
| **Privacy claims exceed what the implementation guarantees.** The [fixtures](internal/olx/testdata/ad.json#L81) contain populated seller/contact name fields. The parser ignores those structured fields, but [ad detail](internal/server/format.go#L160) passes through seller-authored descriptions. | Sanitize captured fixtures before publishing. Document the actual guarantee: no separate contact lookup and no structured seller identity in tool output; listing text can contain information entered by the seller. |

## P3 — Contract and usability cleanup

- [Category refresh](internal/olx/html.go#L164): a warm live cache can make `refresh=true` skip the fetch and make `refresh=false` return live-cached data. Honor the stated contract or document the cache behavior.
- [Photo count](internal/server/server.go#L217): `photos=0` is allowed but returns the default three photos. Distinguish omission from explicit zero. Apply consistent line and delimiter escaping to output fields that are still interpolated directly.
- [Ad detail](internal/olx/client.go#L259): validate that the returned ad ID is positive and matches the requested ID before caching it.
- [Lazy database open](cmd/olx-mcp/main.go#L43): the first open error remains cached for the life of the process. Keep lazy initialization, but allow a later call to retry a transient failure. [Escape the SQLite filename](internal/store/store.go#L65) when constructing the URI so reserved characters remain part of the path.

## Recommended follow-up

1. **Add deterministic regression tests at the existing seams.** Use scripted OLX responses to assert exact upstream offsets and emitted ad IDs over several pages with changing promotions. Verify whether the [search fixture](internal/olx/testdata/search_page.json#L1344) was trimmed before using its five organic rows and advertised next offset of 40 as an offset contract. Use two SQLite connections for watch replacement tests and a fake clock or transport for cancellation, refresh races, redirect pacing, and `Retry-After`.
2. **Explain the watch window.** Watches are manually checked and inspect a bounded window ordered by the last bump. They don’t guarantee detection of every new listing or price change. Report how many ads were inspected and whether the window was capped. Keep the compact text format unless a client needs structured output.
3. **Make ordinary tests offline and read-only by construction.** Move [snapshot regeneration](internal/olx/categories_test.go#L69) to an explicit command and isolate [live smoke tests](internal/olx/live_test.go#L12) from [normal test targets](devenv.nix#L31). Add the real stdio handshake and lazy-database check to CI.

## Verification

- Passed the existing race-enabled test suite, `go vet`, `golangci-lint`, module verification, and a `CGO_ENABLED=0` static build.
- A local stdio smoke test initialized the server, listed all seven tools, returned the built-in category snapshot, and exited cleanly without creating a watch database.
- Six temporary regression probes confirmed unstable paging, a missing `data` field accepted as empty, a null price interpreted as zero, a partial check advancing the baseline, invalid watch price bounds being saved, and an in-flight check committing to a replacement watch. The probes were not added to the repository.
- No live OLX requests or dependency vulnerability scan were performed.
