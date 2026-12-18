package olx

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

func badInput(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errBadInput, fmt.Sprintf(format, a...))
}

func (p SearchParams) normalize() (SearchParams, error) {
	p.Query = strings.Join(strings.Fields(p.Query), " ")
	switch {
	case p.Limit < 0:
		return p, badInput("limit must be positive")
	case p.Limit == 0:
		p.Limit = DefaultLimit
	case p.Limit > MaxLimit:
		p.Limit = MaxLimit
	}
	if p.Offset < 0 || p.Offset >= MaxResults {
		return p, badInput("offset must be in 0..%d (OLX returns at most %d results per query; narrow the filters instead)", MaxResults-1, MaxResults)
	}
	p.Limit = min(p.Limit, MaxResults-p.Offset)
	if p.CategoryID < 0 || p.CityID < 0 {
		return p, badInput("category_id and city_id must not be negative")
	}
	if p.PriceFrom < 0 || p.PriceTo < 0 {
		return p, badInput("prices must not be negative")
	}
	if p.PriceTo > 0 && p.PriceFrom > p.PriceTo {
		return p, badInput("price_from (%v) is greater than price_to (%v)", p.PriceFrom, p.PriceTo)
	}
	if _, err := p.Sort.apiValue(); err != nil {
		return p, badInput("%v", err)
	}
	return p, nil
}

// Validate reports whether the filters are acceptable, without any I/O. Search
// applies the same rules, so callers (saved watches) can reject bad input early
// and consistently.
func (p SearchParams) Validate() error {
	_, err := p.normalize()
	return err
}

// cacheKey identifies the result list; paging is not part of it because one
// cached list serves every page. The sort is part of it: it changes what OLX returns.
func (p SearchParams) cacheKey() string {
	s, _ := p.Sort.apiValue()
	return fmt.Sprintf("%s|%d|%d|%g|%g|%s", strings.ToLower(p.Query), p.CategoryID, p.CityID, p.PriceFrom, p.PriceTo, s)
}

func (p SearchParams) values(offset, limit int) url.Values {
	q := url.Values{
		"currency": {"UAH"},
		"offset":   {strconv.Itoa(offset)},
		"limit":    {strconv.Itoa(limit)},
	}
	if p.Query != "" {
		q.Set("query", p.Query)
	}
	if p.CategoryID > 0 {
		q.Set("category_id", strconv.Itoa(p.CategoryID))
	}
	if p.CityID > 0 {
		q.Set("city_id", strconv.Itoa(p.CityID))
	}
	// Filter params must NOT be wrapped in search[...]; the wrapped form is silently ignored.
	if p.PriceFrom > 0 {
		q.Set("filter_float_price:from", strconv.FormatFloat(p.PriceFrom, 'f', -1, 64))
	}
	if p.PriceTo > 0 {
		q.Set("filter_float_price:to", strconv.FormatFloat(p.PriceTo, 'f', -1, 64))
	}
	if s, _ := p.Sort.apiValue(); s != "" {
		q.Set("sort_by", s)
	}
	return q
}

// searchState is one query's result list, filled lazily page by page.
//
// The list is APPEND-ONLY: once an ad has a position, it keeps it, so the
// offsets handed to a caller stay valid for as long as the state lives. That
// has two consequences, both deliberate:
//   - an ad first seen as promoted and later at its organic rank stays where it
//     was first placed (its Promoted flag is cleared, but nothing shifts);
//   - sorted queries are ordered per fetched page, not globally. OLX's organic
//     sequence is globally sorted, but promoted extras of later pages can be out
//     of order, and no lazy scheme can both keep offsets stable and re-sort.
type searchState struct {
	lk      chan struct{} // 1-slot lock that can be waited on with a context
	created time.Time

	// guarded by lk
	ads        []Ad
	pos        map[int64]int // ad id -> index in ads
	nextOffset int           // upstream cursor: organic ads consumed so far
	total      int
	exhausted  bool
	pages      int
}

func newSearchState(now time.Time) *searchState {
	return &searchState{lk: make(chan struct{}, 1), created: now, pos: make(map[int64]int)}
}

func (s *searchState) acquire(ctx context.Context) error {
	select {
	case s.lk <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *searchState) release() { <-s.lk }

// covers reports whether the list can answer p without another request.
// Caller holds the lock.
func (s *searchState) covers(p SearchParams) bool {
	return s.exhausted || len(s.ads) >= p.Offset+p.Limit
}

// slice builds the result for p from what is cached. Caller holds the lock.
func (s *searchState) slice(p SearchParams) *SearchResult {
	res := &SearchResult{Offset: p.Offset, Total: s.total}
	if p.Offset < len(s.ads) {
		// copy: the state keeps mutating (flags, appends) after the lock is released
		res.Ads = slices.Clone(s.ads[p.Offset:min(len(s.ads), p.Offset+p.Limit)])
	}
	next := p.Offset + len(res.Ads)
	// Never advertise an offset the tool itself would reject.
	res.More = next < MaxResults && (len(s.ads) > next || (!s.exhausted && len(res.Ads) == p.Limit))
	if len(res.Ads) > 0 && res.Total < next {
		res.Total = next // OLX under-reported; an empty page beyond the end must not inflate it
	}
	return res
}

// sortBatch orders one fetched page. Promoted extras sit in fixed slots whatever
// the sort, so for sorted queries they are merged into place within the batch.
func sortBatch(batch []Ad, sort Sort) {
	switch sort {
	case SortNewest:
		slices.SortStableFunc(batch, func(a, b Ad) int { return b.Refreshed.Compare(a.Refreshed) })
	case SortPriceAsc, SortPriceDesc:
		slices.SortStableFunc(batch, func(a, b Ad) int {
			switch { // ads without a numeric price go last in both directions
			case a.Price.Value == nil && b.Price.Value == nil:
				return 0
			case a.Price.Value == nil:
				return 1
			case b.Price.Value == nil:
				return -1
			}
			c := cmp.Compare(*a.Price.Value, *b.Price.Value)
			if sort == SortPriceDesc {
				c = -c
			}
			return c
		})
	}
}

// searchEntry is the cache slot of one query: the last usable snapshot and, while
// a refresh runs, the state it is filling. A failed refresh never replaces cur.
type searchEntry struct {
	mu   sync.Mutex // guards the fields below; never held during I/O
	used time.Time
	cur  *searchState
	next *searchState
}

// acquireSearch returns the state to read from, and (when it had to start a
// refresh) the older snapshot to fall back on.
func (c *Client) acquireSearch(key string, maxAge time.Duration) (st, fallback *searchState) {
	now := c.now()
	c.mu.Lock()
	e := c.searches[key]
	if e == nil {
		e = &searchEntry{}
		c.searches[key] = e
	}
	e.used = now
	for len(c.searches) > maxSearches { // evict the least recently used other entry
		var oldK string
		var oldT time.Time
		for k, o := range c.searches {
			if k != key && (oldK == "" || o.used.Before(oldT)) {
				oldK, oldT = k, o.used
			}
		}
		delete(c.searches, oldK)
	}
	c.mu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cur != nil && now.Sub(e.cur.created) <= maxAge {
		return e.cur, nil
	}
	if e.cur != nil && now.Sub(e.cur.created) <= c.cfg.MaxStale {
		fallback = e.cur
	}
	if e.next == nil { // concurrent callers share one in-flight refresh
		e.next = newSearchState(now)
	}
	return e.next, fallback
}

// settleSearch ends a refresh: a state that fetched at least one page becomes
// the current snapshot; one that fetched nothing is dropped and cur stays.
func (c *Client) settleSearch(key string, st *searchState, fetched bool) {
	c.mu.Lock()
	e := c.searches[key]
	c.mu.Unlock()
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.next == st {
		e.next = nil
		if fetched {
			e.cur = st
		}
	}
}

// Search runs a query. Results are cached per filter set (not per page), the API
// is hit with the maximum page size, promoted ads are kept (they are real matches,
// flagged Promoted), and when OLX refuses, the last good snapshot is served marked
// Stale. Partial and stale results carry Cause so callers that must not act on
// incomplete data (saved watches) can tell.
func (c *Client) Search(ctx context.Context, p SearchParams) (*SearchResult, error) {
	p, err := p.normalize()
	if err != nil {
		return nil, err
	}
	maxAge := p.MaxAge
	if maxAge == 0 {
		maxAge = c.cfg.CacheTTL
	}
	key := p.cacheKey()
	st, fallback := c.acquireSearch(key, maxAge)

	res, fetched, err := c.fill(ctx, st, p)
	c.settleSearch(key, st, fetched)
	if err == nil {
		return res, nil
	}
	if len(res.Ads) > 0 { // fresh but incomplete
		return res, nil // fill marked it Partial
	}
	if fallback != nil && isServeStale(err) {
		if stale, ok := c.serveStale(ctx, fallback, p, err); ok {
			return stale, nil
		}
	}
	return nil, err
}

// serveStale answers p from an older snapshot, if it can do so honestly: either
// it covers the request (including a known-good empty result) or it has something to show.
func (c *Client) serveStale(ctx context.Context, old *searchState, p SearchParams, cause error) (*SearchResult, bool) {
	if old.acquire(ctx) != nil {
		return nil, false
	}
	defer old.release()
	res := old.slice(p)
	if !old.covers(p) && len(res.Ads) == 0 {
		return nil, false
	}
	res.Stale, res.Age, res.Cause, res.Warning = true, c.now().Sub(old.created), cause, cause.Error()
	return res, true
}

const maxPagesPerCall = 25 // 25 x 50 > MaxResults: a bound, never a limit that is reached

// fill fetches pages until the state can satisfy p, then slices it. fetched
// reports whether the state holds at least one successfully fetched page. On error
// it still returns whatever was gathered; a non-empty result is marked Partial.
func (c *Client) fill(ctx context.Context, s *searchState, p SearchParams) (res *SearchResult, fetched bool, err error) {
	if err := s.acquire(ctx); err != nil {
		return &SearchResult{Offset: p.Offset}, false, err
	}
	defer s.release()
	need := p.Offset + p.Limit
	for n := 0; !s.exhausted && len(s.ads) < need && n < maxPagesPerCall; n++ {
		if err = c.fetchPage(ctx, s, p); err != nil {
			break
		}
	}
	res = s.slice(p)
	if err != nil && len(res.Ads) > 0 {
		res.Partial, res.Cause, res.Warning = true, err, "partial result: "+err.Error()
	}
	return res, s.pages > 0, err
}

// decodePage validates the response envelope. A 200 whose "data" is missing, null
// or not an array is a malformed payload, not an empty result set.
func decodePage(body []byte) (searchPage, []json.RawMessage, error) {
	var pg searchPage
	if err := json.Unmarshal(body, &pg); err != nil {
		return pg, nil, fmt.Errorf("decoding search page: %w", err)
	}
	if d := bytes.TrimSpace(pg.Data); len(d) == 0 || d[0] != '[' {
		return pg, nil, errors.New("malformed OLX response: \"data\" is missing or not an array")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(pg.Data, &items); err != nil {
		return pg, nil, fmt.Errorf("decoding search page data: %w", err)
	}
	return pg, items, nil
}

func (c *Client) fetchPage(ctx context.Context, s *searchState, p SearchParams) error {
	limit := min(pageSize, MaxResults-s.nextOffset)
	if limit <= 0 {
		s.exhausted = true
		return nil
	}
	body, err := c.getJSON(ctx, "/api/v1/offers", p.values(s.nextOffset, limit))
	if err != nil {
		return err
	}
	pg, items, err := decodePage(body)
	if err != nil {
		return err
	}
	promoted := make(map[int]bool, len(pg.Metadata.Source.Promoted))
	for _, i := range pg.Metadata.Source.Promoted {
		promoted[i] = true
	}

	var batch []Ad
	inBatch := map[int64]int{}
	organic := 0
	for i, raw := range items {
		isPromo := promoted[i]
		if !isPromo {
			organic++
		}
		ad, err := parseOffer(raw)
		if err != nil { // one malformed offer must not sink the page
			continue
		}
		ad.Promoted = isPromo
		// OLX can return one ad twice: in a promoted slot AND at its organic rank.
		// Keep the first position; an organic sighting clears the promoted flag.
		if idx, dup := s.pos[ad.ID]; dup {
			if !isPromo {
				s.ads[idx].Promoted = false
			}
			continue
		}
		if idx, dup := inBatch[ad.ID]; dup {
			if !isPromo {
				batch[idx].Promoted = false
			}
			continue
		}
		inBatch[ad.ID] = len(batch)
		batch = append(batch, ad)
	}
	sortBatch(batch, p.Sort)
	for _, ad := range batch {
		s.pos[ad.ID] = len(s.ads)
		s.ads = append(s.ads, ad)
	}

	if pg.Metadata.VisibleTotalCount > 0 {
		s.total = pg.Metadata.VisibleTotalCount
	}
	s.pages++
	// The cursor advances by what OLX consumed, whether or not it was new to us:
	// a page of already-seen ads is not the end, only a page with no organic ads is.
	s.nextOffset += organic
	if len(items) == 0 || organic == 0 || s.nextOffset >= MaxResults ||
		(s.total > 0 && s.nextOffset >= s.total) {
		s.exhausted = true
	}
	return nil
}
