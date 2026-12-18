// Package olx is a client for OLX.ua's internal REST API
// (GET /api/v1/offers). Behaviours encoded here were verified live on 2026-12-18:
//
//   - limit is capped at 50 (>50 is HTTP 400); offset+limit is capped at 1000
//   - promoted (paid-boost) ads are injected ON TOP of limit; metadata.source.promoted
//     lists their indexes in data[]. They are REAL matches (they satisfy the query
//     and filters) and differ from request to request: an ad may be present only
//     as a promoted extra on one call and in its organic slot on the next, and the
//     same ad can even appear twice on one page. Dropping them loses results.
//   - offset counts organic ads only; organic windows compose exactly
//     ((0,40) == (0,20)+(20,20)); a page can hold fewer than limit organic ads
//     without being the last one
//   - sort_by=created_at:desc orders by last refresh, not creation time;
//     "created_time:desc" is silently ignored
//   - sort_by=filter_float_price:asc|desc works; ascending starts with price 0
//   - /api/v1/categories is deprecated ("access denied")
package olx

import (
	"fmt"
	"time"
)

// Price is an ad price. Value is nil for "negotiable" / "free" / "exchange".
type Price struct {
	Value      *float64
	Currency   string
	Label      string // as displayed on OLX, e.g. "12 000 грн."
	Negotiable bool
}

// Param is one ad attribute ("Стан: Вживане").
type Param struct {
	Key   string
	Name  string
	Label string
}

// Ad is one OLX offer. Seller identity and contact data are deliberately not
// modelled: phone numbers are never fetched and the seller name is never shown.
type Ad struct {
	ID        int64
	Title     string
	URL       string
	Price     Price
	City      string
	District  string
	Region    string
	Created   time.Time
	Refreshed time.Time
	State     string // "Нове" / "Вживане" when the category has it
	Delivery  bool
	Business  bool
	Promoted  bool

	// Detail-only fields (also populated by search, trimmed by the formatter).
	Description string
	Params      []Param
	Photos      []string
}

// Category is a top-level OLX category.
type Category struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Slug string `json:"slug,omitempty"`
}

// Sort selects result ordering.
type Sort string

const (
	SortRelevance Sort = "relevance"
	SortNewest    Sort = "newest" // by last refresh/bump, see package doc
	SortPriceAsc  Sort = "price_asc"
	SortPriceDesc Sort = "price_desc"
)

func (s Sort) apiValue() (string, error) {
	switch s {
	case "", SortRelevance:
		return "", nil
	case SortNewest:
		return "created_at:desc", nil
	case SortPriceAsc:
		return "filter_float_price:asc", nil
	case SortPriceDesc:
		return "filter_float_price:desc", nil
	}
	return "", fmt.Errorf("unknown sort %q (want relevance, newest, price_asc or price_desc)", string(s))
}

// SearchParams describes one search. Zero values mean "unset".
type SearchParams struct {
	Query      string
	CategoryID int
	CityID     int
	PriceFrom  float64
	PriceTo    float64
	Sort       Sort

	Limit  int // 1..MaxLimit, default DefaultLimit
	Offset int // skip this many results (paging)

	// MaxAge bounds how old a cached result may be. Zero means Config.CacheTTL;
	// a negative value always refetches (the old result stays as the stale fallback).
	MaxAge time.Duration
}

const (
	DefaultLimit = 20
	MaxLimit     = 100
	// MaxResults is OLX's hard cap on offset+limit for a single query.
	MaxResults = 1000
	pageSize   = 50
)

// SearchResult is the outcome of Search.
type SearchResult struct {
	Ads    []Ad
	Total  int // OLX's visible_total_count: how many ads match overall
	Offset int
	More   bool // more results exist past Offset+len(Ads)

	// Stale: OLX refused the request and an older cached snapshot was served
	// (Age says how old). Partial: a later page failed, so the list is fresh but
	// incomplete. In both cases Cause is the typed error (e.g. *BlockedError) and
	// Warning its text. Callers that must act only on complete, current data
	// (saved watches) have to reject both; interactive search can show them.
	Stale   bool
	Partial bool
	Age     time.Duration
	Warning string
	Cause   error
}

// Complete reports whether the result is both current and not truncated by a failure.
func (r *SearchResult) Complete() bool { return !r.Stale && !r.Partial }
