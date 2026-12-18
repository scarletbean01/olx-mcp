# Test fixtures

`ad.json` and `search_page.json` are captured OLX API responses, **sanitized**:

- seller objects (`user`, `contact`, `shop`, `partner`) are replaced by placeholders,
  because they carry real names, account ids and sometimes a phone number used as a display name;
- `map` coordinates are zeroed;
- `links` (which echo the original query) and `metadata.search_id` are removed;
- phone-like digit runs in `title` and `description` are masked.

Listing content that the parser reads (ids, titles, prices, locations, photo URLs, promoted/organic
indexes) is untouched, so the tests still exercise real payload shapes.

When adding a fixture, strip the same fields before committing. Never commit seller identity or
contact details; `TestFixturesCarryNoSellerData` fails if they come back.
