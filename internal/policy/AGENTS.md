# internal/policy

Generic politeness primitives. **No OLX knowledge here**: do not import `internal/olx`, and do not add
HTTP, status codes or OLX field names.

- `Breaker`: time-based circuit breaker. `Allow` returns `*OpenError` while open. `Trip(d, reason)` never
  *shortens* an existing ban (a short 429 cool-off must not cut a 10-minute 403 ban). `Reset` closes it.
- `Cache[K,V]`: bounded TTL cache that keeps entries for `maxStale` so callers can fall back to them
  when OLX refuses. `Get` returns a `Hit` with `Age` and `Fresh`; staleness is the caller's decision.
  Eviction when full drops the oldest entry.
- Both take an injectable clock (`func() time.Time`); `nil` means `time.Now`. Tests use a fake clock and
  never sleep. Keep it that way.
- Both are safe for concurrent use (mutex inside). Keep the lock scope tiny: no I/O under the lock.
- Resetting an entry's age is impossible by design (`Set` always stamps `now`). If you need to restore an
  old entry with its original age, add an explicit method rather than re-`Set`-ing it.
