package olx

import (
	"cmp"
	"context"
	"encoding/json"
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

// searchState is the cached, incrementally filled result list of one query.
// Pages are fetched lazily, so asking for 20 ads costs one request and asking
// for the next 20 afterwards costs none.
type searchState struct {
	mu         sync.Mutex
	created    time.Time
	ads        []Ad // server order, deduped, promoted ads flagged
	ids        map[int64]struct{}
	nextOffset int // organic ads consumed so far = the API's offset
	total      int
	exhausted  bool
}

// dropPromotedCopy removes the promoted entry for id, reporting whether there was one.
func (s *searchState) dropPromotedCopy(id int64) bool {
	for i := range s.ads {
		if s.ads[i].ID == id {
			if !s.ads[i].Promoted {
				return false
			}
			s.ads = append(s.ads[:i], s.ads[i+1:]...)
			return true
		}
	}
	return false
}

// ordered returns the cached ads in presentation order. Promoted extras sit in
// fixed slots whatever the sort, so for sorted queries the merged list is
// re-sorted; relevance keeps the server's order. Caller holds s.mu.
func (s *searchState) ordered(sort Sort) []Ad {
	list := append([]Ad(nil), s.ads...)
	switch sort {
	case SortNewest:
		slices.SortStableFunc(list, func(a, b Ad) int { return b.Refreshed.Compare(a.Refreshed) })
	case SortPriceAsc, SortPriceDesc:
		slices.SortStableFunc(list, func(a, b Ad) int {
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
	return list
}

// slice builds the result for p from what is cached. Caller holds s.mu.
func (s *searchState) slice(p SearchParams) *SearchResult {
	res := &SearchResult{Offset: p.Offset, Total: s.total}
	list := s.ordered(p.Sort)
	if p.Offset < len(list) {
		res.Ads = list[p.Offset:min(len(list), p.Offset+p.Limit)]
	}
	res.More = len(list) > p.Offset+len(res.Ads) || (!s.exhausted && len(res.Ads) == p.Limit)
	if res.Total < p.Offset+len(res.Ads) {
		res.Total = p.Offset + len(res.Ads)
	}
	return res
}

// Search runs a query. Results are cached per filter set (not per page), the
// API is hit with the maximum page size, promoted ads are kept (they are real
// matches, flagged Promoted), and if OLX refuses, the last good result is served
// marked as stale.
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
	st, old := c.searchStateFor(key, maxAge)

	res, err := c.fill(ctx, st, p)
	if err == nil {
		return res, nil
	}
	if len(res.Ads) > 0 { // got part of what was asked for: return it, say so
		res.Warning = "partial result: " + err.Error()
		return res, nil
	}
	if old != nil && isServeStale(err) {
		old.mu.Lock()
		stale := old.slice(p)
		age := c.now().Sub(old.created)
		old.mu.Unlock()
		if len(stale.Ads) > 0 {
			c.restoreSearch(key, st, old)
			stale.Stale, stale.Age, stale.Warning = true, age, err.Error()
			return stale, nil
		}
	}
	if len(st.ads) == 0 {
		c.restoreSearch(key, st, old) // don't let an empty failed state shadow a good one
	}
	return nil, err
}

func (c *Client) searchStateFor(key string, maxAge time.Duration) (st, old *searchState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur := c.searches[key]; cur != nil && c.now().Sub(cur.created) <= maxAge {
		return cur, nil
	} else {
		old = cur
	}
	st = &searchState{created: c.now(), ids: make(map[int64]struct{})}
	c.searches[key] = st
	for len(c.searches) > maxSearches {
		var oldestK string
		var oldestT time.Time
		for k, s := range c.searches {
			if k != key && (oldestK == "" || s.created.Before(oldestT)) {
				oldestK, oldestT = k, s.created
			}
		}
		delete(c.searches, oldestK)
	}
	return st, old
}

func (c *Client) restoreSearch(key string, failed, old *searchState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.searches[key] != failed {
		return
	}
	if old != nil {
		c.searches[key] = old
	} else {
		delete(c.searches, key)
	}
}

// fill fetches pages until the cached list can satisfy p, then slices it.
// It always returns a (possibly partial) result alongside any error.
func (c *Client) fill(ctx context.Context, s *searchState, p SearchParams) (*SearchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	need := p.Offset + p.Limit
	var err error
	for !s.exhausted && len(s.ads) < need {
		if err = c.fetchPage(ctx, s, p); err != nil {
			break
		}
	}
	return s.slice(p), err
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
	var pg searchPage
	if err := json.Unmarshal(body, &pg); err != nil {
		return fmt.Errorf("decoding search page: %w", err)
	}
	promoted := make(map[int]bool, len(pg.Metadata.Source.Promoted))
	for _, i := range pg.Metadata.Source.Promoted {
		promoted[i] = true
	}
	organic, newOrganic := 0, 0
	for i, raw := range pg.Data {
		isPromo := promoted[i]
		if !isPromo {
			organic++
		}
		ad, err := parseOffer(raw)
		if err != nil { // one malformed offer must not sink the page
			continue
		}
		ad.Promoted = isPromo
		if _, dup := s.ids[ad.ID]; dup {
			// OLX may return one ad twice: in a promoted slot AND at its real
			// organic rank. The organic copy must win, otherwise a genuine match
			// is filtered out together with the promotion and "appears" later.
			if isPromo || !s.dropPromotedCopy(ad.ID) {
				continue
			}
		}
		s.ids[ad.ID] = struct{}{}
		s.ads = append(s.ads, ad)
		if !isPromo {
			newOrganic++
		}
	}
	if pg.Metadata.VisibleTotalCount > 0 {
		s.total = pg.Metadata.VisibleTotalCount
	}
	s.nextOffset += organic
	// A short organic page is NOT the last one (OLX hoists some organic ads into
	// promoted slots). Stop on an empty page, a page with nothing new (it would
	// loop forever) or once everything reported by OLX has been consumed.
	if len(pg.Data) == 0 || newOrganic == 0 || s.nextOffset >= MaxResults ||
		(s.total > 0 && s.nextOffset >= s.total) {
		s.exhausted = true
	}
	return nil
}
