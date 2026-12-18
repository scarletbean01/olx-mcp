package olx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"olx-mcp/internal/olx/olxtest"
)

// fakeOffer is the smallest offer the parser accepts, in OLX's JSON shape.
func fakeOffer(id int, price int) string {
	return fmt.Sprintf(`{"id":%d,"title":"Ad %d","url":"https://www.olx.ua/d/uk/obyavlenie/ad-%d.html",
"created_time":"2026-12-01T10:00:00+02:00","last_refresh_time":"2026-12-18T10:00:00+02:00",
"params":[{"key":"price","name":"Ціна","value":{"value":%d,"currency":"UAH","label":"%d грн.","negotiable":false}},
{"key":"state","name":"Стан","value":{"key":"used","label":"Вживане"}}],
"location":{"city":{"name":"Київ"},"region":{"name":"Київська область"}},
"photos":[{"link":"https://img/x;s={width}x{height}"}]}`, id, id, id, price, price)
}

// fakeOLX serves `organic` organic ads (ids 1..organic) and always injects
// 3 promoted ads (ids 9000001..3) at the front of every page, like the real API.
type fakeOLX struct {
	organic int
	hits    atomic.Int32
	lastURL atomic.Value // url.Values of the latest request
}

func (f *fakeOLX) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.hits.Add(1)
	q := r.URL.Query()
	f.lastURL.Store(q)
	offset, _ := strconv.Atoi(q.Get("offset"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit > 50 || limit < 1 {
		w.WriteHeader(400)
		fmt.Fprint(w, `{"detail":"Data validation error occurred","validation":[{"field":"limit","detail":"This value should be between 0 and 50."}]}`)
		return
	}
	var items []string
	for i := 1; i <= 3; i++ {
		items = append(items, fakeOffer(9000000+i, 1))
	}
	n := 0
	for id := offset + 1; id <= f.organic && n < limit; id++ {
		items = append(items, fakeOffer(id, id*100))
		n++
	}
	fmt.Fprintf(w, `{"data":[%s],"metadata":{"visible_total_count":%d,"source":{"promoted":[0,1,2]}}}`,
		strings.Join(items, ","), f.organic)
}

func testConfig() Config {
	cfg := DefaultConfig()
	cfg.RateInterval = time.Millisecond
	cfg.Jitter = 0
	cfg.RetryBase = time.Millisecond
	cfg.Cooldown = time.Minute
	return cfg
}

// newTestClient serves h in-process under the real olx.ua origin: no sockets, so
// tests cannot reach the network, and the production origin policy stays active.
func newTestClient(t *testing.T, h http.Handler) *Client {
	t.Helper()
	return New(testConfig(), WithTransport(olxtest.Transport(h)))
}

func ids(ads []Ad) []int64 {
	out := make([]int64, len(ads))
	for i, a := range ads {
		out[i] = a.ID
	}
	return out
}

func TestSearchKeepsPromotedFlaggedAndUsesMaxPage(t *testing.T) {
	f := &fakeOLX{organic: 120}
	c := newTestClient(t, f)

	res, err := c.Search(context.Background(), SearchParams{Query: "  iphone   13 ", Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	// server order: 3 promoted extras first, then organic ranks 1..17
	if len(res.Ads) != 20 || res.Ads[0].ID != 9000001 || res.Ads[3].ID != 1 || res.Ads[19].ID != 17 {
		t.Fatalf("ads=%v", ids(res.Ads))
	}
	for i, a := range res.Ads {
		if a.Promoted != (i < 3) {
			t.Fatalf("ad %d promoted=%v, want %v (promoted ads are real matches and must be kept, but flagged)", a.ID, a.Promoted, i < 3)
		}
	}
	if res.Total != 120 || !res.More {
		t.Fatalf("total=%d more=%v", res.Total, res.More)
	}
	q := f.lastURL.Load().(url.Values)
	if q.Get("limit") != "50" || q.Get("query") != "iphone 13" || q.Get("offset") != "0" {
		t.Fatalf("request params = %v (want limit=50, normalised query)", q)
	}
	if f.hits.Load() != 1 {
		t.Fatalf("hits=%d, want 1 request for 20 ads", f.hits.Load())
	}

	// the next page is served from the same cached list: no request
	res2, _ := c.Search(context.Background(), SearchParams{Query: "iphone 13", Limit: 20, Offset: 20})
	if res2.Ads[0].ID != 18 || f.hits.Load() != 1 {
		t.Fatalf("page 2 first=%d hits=%d", res2.Ads[0].ID, f.hits.Load())
	}
}

func TestSearchPagesUntilExhausted(t *testing.T) {
	f := &fakeOLX{organic: 120}
	c := newTestClient(t, f)
	ctx := context.Background()

	res, err := c.Search(ctx, SearchParams{Limit: 100})
	if err != nil || len(res.Ads) != 100 || f.hits.Load() != 2 || !res.More {
		t.Fatalf("len=%d hits=%d more=%v err=%v", len(res.Ads), f.hits.Load(), res.More, err)
	}
	// 3 promoted (repeated on every page, deduped) + 120 organic = 123 distinct ads in total
	res, err = c.Search(ctx, SearchParams{Limit: 100, Offset: 100})
	if err != nil || len(res.Ads) != 23 || res.More || f.hits.Load() != 3 {
		t.Fatalf("len=%d hits=%d more=%v err=%v", len(res.Ads), f.hits.Load(), res.More, err)
	}
	seen := map[int64]bool{}
	for _, a := range res.Ads {
		if seen[a.ID] {
			t.Fatalf("duplicate id %d", a.ID)
		}
		seen[a.ID] = true
	}
}

func TestSearchMapsFilters(t *testing.T) {
	f := &fakeOLX{organic: 5}
	c := newTestClient(t, f)
	_, err := c.Search(context.Background(), SearchParams{
		Query: "x", CategoryID: 1532, CityID: 268, PriceFrom: 100, PriceTo: 2500.5, Sort: SortNewest,
	})
	if err != nil {
		t.Fatal(err)
	}
	q := f.lastURL.Load().(url.Values)
	want := map[string]string{
		"category_id": "1532", "city_id": "268", "filter_float_price:from": "100",
		"filter_float_price:to": "2500.5", "sort_by": "created_at:desc", "currency": "UAH",
	}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("%s = %q, want %q (all: %v)", k, q.Get(k), v, q)
		}
	}
	for k := range q {
		if strings.HasPrefix(k, "search[") {
			t.Errorf("param %q is wrapped in search[...]; OLX silently ignores that form", k)
		}
	}
}

func TestSearchValidation(t *testing.T) {
	c := New(testConfig(), WithTransport(olxtest.Transport(olxtest.Forbidden(t.Errorf)))) // must never be contacted
	ctx := context.Background()
	for name, p := range map[string]SearchParams{
		"offset cap":  {Offset: 1000},
		"neg offset":  {Offset: -1},
		"neg limit":   {Limit: -1},
		"bad sort":    {Sort: "created_time:desc"},
		"price order": {PriceFrom: 10, PriceTo: 5},
		"negative $":  {PriceTo: -1},
	} {
		if _, err := c.Search(ctx, p); !errors.Is(err, errBadInput) {
			t.Errorf("%s: err=%v, want bad input", name, err)
		}
	}
	// limit is clamped, not rejected, and never exceeds the 1000-result cap
	p, err := SearchParams{Limit: 5000, Offset: 950}.normalize()
	if err != nil || p.Limit != 50 {
		t.Fatalf("clamp: %+v err=%v", p, err)
	}
}

func TestForbiddenOpensCircuitAndStopsTraffic(t *testing.T) {
	var hits atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(403)
	}))
	ctx := context.Background()
	_, err := c.Search(ctx, SearchParams{Query: "a"})
	var be *BlockedError
	if !errors.As(err, &be) || be.Status != 403 {
		t.Fatalf("err=%v, want BlockedError 403", err)
	}
	// every tool is now blocked locally, with zero further requests
	_, err2 := c.Search(ctx, SearchParams{Query: "b"})
	_, err3 := c.Ad(ctx, 5)
	_, err4 := c.Categories(ctx, true)
	if !errors.As(err2, &be) || !errors.As(err3, &be) {
		t.Fatalf("err2=%v err3=%v", err2, err3)
	}
	if err4 != nil {
		t.Fatalf("categories must degrade to the snapshot, got %v", err4)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits=%d, want exactly 1 (403 must never be retried)", hits.Load())
	}
	if !strings.Contains(be.Error(), "No requests will be sent") {
		t.Fatalf("message not actionable: %v", be)
	}
}

func TestRateLimitRetriesWithBackoff(t *testing.T) {
	var hits atomic.Int32
	f := &fakeOLX{organic: 3}
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) <= 2 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			return
		}
		f.ServeHTTP(w, r)
	}))
	res, err := c.Search(context.Background(), SearchParams{})
	if err != nil || len(res.Ads) != 6 || hits.Load() != 3 { // 3 promoted + 3 organic
		t.Fatalf("ads=%d hits=%d err=%v", len(res.Ads), hits.Load(), err)
	}
}

func TestRateLimitExhaustedOpensCircuit(t *testing.T) {
	var hits atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(429)
	}))
	_, err := c.Search(context.Background(), SearchParams{})
	var be *BlockedError
	if !errors.As(err, &be) || be.Status != 429 {
		t.Fatalf("err=%v", err)
	}
	if got := hits.Load(); got != int32(c.cfg.Retries429+1) {
		t.Fatalf("hits=%d, want %d", got, c.cfg.Retries429+1)
	}
	before := hits.Load()
	_, _ = c.Search(context.Background(), SearchParams{Query: "other"})
	if hits.Load() != before {
		t.Fatal("circuit should be open after exhausting retries")
	}
}

func TestStaleResultServedWhenBlocked(t *testing.T) {
	f := &fakeOLX{organic: 30}
	var block atomic.Bool
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if block.Load() {
			w.WriteHeader(403)
			return
		}
		f.ServeHTTP(w, r)
	}))
	ctx := context.Background()
	if _, err := c.Search(ctx, SearchParams{Query: "q", Limit: 10}); err != nil {
		t.Fatal(err)
	}
	// time passes beyond the TTL, then OLX bans us
	base := time.Now()
	c.now = func() time.Time { return base.Add(c.cfg.CacheTTL + time.Minute) }
	block.Store(true)

	res, err := c.Search(ctx, SearchParams{Query: "q", Limit: 10})
	if err != nil {
		t.Fatalf("stale fallback expected, got %v", err)
	}
	if !res.Stale || len(res.Ads) != 10 || res.Age < c.cfg.CacheTTL || !strings.Contains(res.Warning, "refusing") {
		t.Fatalf("stale=%v ads=%d age=%v warning=%q", res.Stale, len(res.Ads), res.Age, res.Warning)
	}
	// a never-seen query has nothing to fall back to
	if _, err := c.Search(ctx, SearchParams{Query: "never seen"}); err == nil {
		t.Fatal("expected error for uncached query while blocked")
	}
}

func TestMaxAgeForcesRefresh(t *testing.T) {
	f := &fakeOLX{organic: 10}
	c := newTestClient(t, f)
	ctx := context.Background()
	_, _ = c.Search(ctx, SearchParams{Query: "q"})
	_, _ = c.Search(ctx, SearchParams{Query: "q"})
	if f.hits.Load() != 1 {
		t.Fatalf("hits=%d, want 1", f.hits.Load())
	}
	base := time.Now()
	c.now = func() time.Time { return base.Add(2 * time.Minute) }
	_, _ = c.Search(ctx, SearchParams{Query: "q", MaxAge: time.Minute})
	if f.hits.Load() != 2 {
		t.Fatalf("hits=%d, want a refetch for entries older than MaxAge", f.hits.Load())
	}
}

func TestConcurrentIdenticalSearchesShareOneRequest(t *testing.T) {
	f := &fakeOLX{organic: 100}
	c := newTestClient(t, f)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := c.Search(context.Background(), SearchParams{Query: "same", Limit: 30})
			if err != nil || len(res.Ads) != 30 {
				t.Errorf("err=%v ads=%d", err, len(res.Ads))
			}
		}()
	}
	wg.Wait()
	if f.hits.Load() != 1 {
		t.Fatalf("hits=%d, want 1", f.hits.Load())
	}
}

func TestSharedLimiterSpacesAllRequests(t *testing.T) {
	var mu sync.Mutex
	var stamps []time.Time
	f := &fakeOLX{organic: 5}
	cfg := testConfig()
	cfg.RateInterval = 60 * time.Millisecond
	cfg.Jitter = 80 * time.Millisecond // larger than the interval: jitter applied after admission would visibly shrink gaps
	c := New(cfg, WithTransport(olxtest.Transport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		stamps = append(stamps, time.Now())
		mu.Unlock()
		f.ServeHTTP(w, r)
	}))))
	var wg sync.WaitGroup
	const n = 8
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = c.Search(context.Background(), SearchParams{Query: strconv.Itoa(i)}) }()
	}
	wg.Wait()
	if len(stamps) != n {
		t.Fatalf("stamps=%d", len(stamps))
	}
	for i := 1; i < len(stamps); i++ {
		if gap := stamps[i].Sub(stamps[i-1]); gap < 57*time.Millisecond {
			t.Fatalf("requests %d and %d only %v apart; spacing must never be below the interval", i-1, i, gap)
		}
	}
}

func TestAdFetchCacheAndNotFound(t *testing.T) {
	adJSON, err := os.ReadFile("testdata/ad.json")
	if err != nil {
		t.Fatal(err)
	}
	var env struct{ Data struct{ ID int64 } }
	if err := json.Unmarshal(adJSON, &env); err != nil || env.Data.ID == 0 {
		t.Fatalf("fixture has no ad id: %v", err)
	}
	id := env.Data.ID
	var hits atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if strings.HasSuffix(r.URL.Path, "/404") {
			w.WriteHeader(404)
			return
		}
		w.Write(adJSON)
	}))
	ctx := context.Background()
	r1, err := c.Ad(ctx, id)
	if err != nil || r1.Ad.ID != id || r1.Ad.Title == "" {
		t.Fatalf("ad=%+v err=%v", r1, err)
	}
	if strings.Contains(r1.Ad.Description, "<br") || strings.Contains(r1.Ad.Description, "&nbsp;") {
		t.Fatalf("description not cleaned: %q", r1.Ad.Description)
	}
	if _, err := c.Ad(ctx, id); err != nil || hits.Load() != 1 {
		t.Fatalf("second call must be cached: hits=%d err=%v", hits.Load(), err)
	}
	if _, err := c.Ad(ctx, 404); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err=%v, want ErrNotFound", err)
	}
}

// OLX answering with a different ad (or none) must neither be shown nor cached under the requested id.
func TestAdRejectsMismatchedOrInvalidID(t *testing.T) {
	var hits atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprintf(w, `{"data":%s}`, fakeOffer(777, 1)) // always ad 777
	}))
	ctx := context.Background()
	if _, err := c.Ad(ctx, 5); err == nil || !strings.Contains(err.Error(), "777") {
		t.Fatalf("err=%v, want a mismatch error", err)
	}
	if _, err := c.Ad(ctx, 5); err == nil || hits.Load() != 2 {
		t.Fatalf("a mismatched answer must not be cached: hits=%d err=%v", hits.Load(), err)
	}
	for _, bad := range []int64{0, -3} {
		if _, err := c.Ad(ctx, bad); !errors.Is(err, errBadInput) {
			t.Errorf("id %d: err=%v, want bad input", bad, err)
		}
	}
	if _, err := c.Ad(ctx, 777); err != nil {
		t.Fatalf("a matching answer must work: %v", err)
	}
}

func TestResolveAdID(t *testing.T) {
	var hits atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, `<html><body><div data-cy="ad-footer-bar-section"><span>Опубліковано</span><span>ID: 987654321</span></div></body></html>`)
	}))
	ctx := context.Background()
	if id, err := c.ResolveAdID(ctx, " 42 "); err != nil || id != 42 || hits.Load() != 0 {
		t.Fatalf("numeric: id=%d err=%v hits=%d", id, err, hits.Load())
	}
	u := c.cfg.BaseURL + "/d/uk/obyavlenie/x-ID11nFAj.html?reason=foo"
	for i := 0; i < 2; i++ {
		id, err := c.ResolveAdID(ctx, u)
		if err != nil || id != 987654321 {
			t.Fatalf("url: id=%d err=%v", id, err)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("hits=%d, want 1 (second resolve cached)", hits.Load())
	}
	for _, bad := range []string{"", "abc", "https://evil.example/x-ID1.html", "file:///etc/passwd", "javascript:alert(1)"} {
		if _, err := c.ResolveAdID(ctx, bad); !errors.Is(err, errBadInput) {
			t.Errorf("%q: err=%v, want bad input", bad, err)
		}
	}
}

func TestParseSearchFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/search_page.json")
	if err != nil {
		t.Fatal(err)
	}
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(raw) }))
	res, err := c.Search(context.Background(), SearchParams{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	promoted := 0
	for _, a := range res.Ads {
		if a.Promoted {
			promoted++
		}
	}
	if len(res.Ads) != 8 || promoted != 3 {
		t.Fatalf("ads=%d promoted=%d (fixture has 5 organic + 3 promoted)", len(res.Ads), promoted)
	}
	priced := 0
	for _, a := range res.Ads {
		if a.ID == 0 || a.Title == "" || !strings.HasPrefix(a.URL, "https://") || a.Created.IsZero() || a.City == "" {
			t.Errorf("incomplete ad: %+v", a)
		}
		if a.Price.Value != nil {
			priced++
			if a.Price.Label == "" || a.Price.Currency == "" {
				t.Errorf("price without label/currency: %+v", a.Price)
			}
		}
		for _, p := range a.Photos {
			if strings.Contains(p, "{width}") {
				t.Errorf("photo template not expanded: %s", p)
			}
		}
	}
	if priced == 0 {
		t.Error("no ad had a numeric price")
	}
}

func TestCleanText(t *testing.T) {
	got := cleanText("Привіт<br />світ<BR>&amp; <b>друзі</b>\r\n\n\n\n\nкінець ")
	want := "Привіт\nсвіт\n& друзі\n\nкінець"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestParseOfferToleratesOddShapes(t *testing.T) {
	ad, err := parseOffer([]byte(`{"id":7,"title":" t ","params":[
		{"key":"price","value":{"value":"not-a-number","label":"Договірна","negotiable":true}},
		{"key":"weird","value":[1,2,3]},
		{"key":"year","name":"Рік","value":{"key":"2015","label":"2015"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if ad.Title != "t" || ad.Price.Value != nil || !ad.Price.Negotiable || ad.Price.Label != "Договірна" {
		t.Fatalf("%+v", ad)
	}
	if len(ad.Params) != 1 || ad.Params[0].Label != "2015" {
		t.Fatalf("params=%+v", ad.Params)
	}
	if _, err := parseOffer([]byte(`{"title":"no id"}`)); err == nil {
		t.Fatal("offer without id must be rejected")
	}
}

// OLX can return one ad twice on a page: promoted at the top AND at its organic rank.
// The ad must survive exactly once, keep its first position (offsets already handed
// out must not shift) and lose its promoted flag, since it is also an organic match.
func TestDuplicateAcrossPromotedAndOrganicKeepsFirstPosition(t *testing.T) {
	// data[]: 0=promoted(7) 1=promoted(8) 2=organic(1) 3=organic(7) 4=organic(2) 5=promoted(2)
	body := fmt.Sprintf(`{"data":[%s,%s,%s,%s,%s,%s],"metadata":{"visible_total_count":4,
		"source":{"promoted":[0,1,5],"organic":[2,3,4]}}}`,
		fakeOffer(7, 1), fakeOffer(8, 1), fakeOffer(1, 1), fakeOffer(7, 1), fakeOffer(2, 1), fakeOffer(2, 1))
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))

	res, err := c.Search(context.Background(), SearchParams{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(ids(res.Ads)), "[7 8 1 2]"; got != want {
		t.Fatalf("ads = %s, want %s (each once, first position kept)", got, want)
	}
	for _, a := range res.Ads {
		if a.Promoted != (a.ID == 8) {
			t.Errorf("ad %d promoted=%v: only the promoted-only ad 8 may be flagged", a.ID, a.Promoted)
		}
	}
}

// A page can hold fewer organic ads than limit (OLX hoists some into promoted
// slots) without being the last page. Stopping there silently truncated results.
func TestShortOrganicPageDoesNotEndPaging(t *testing.T) {
	const total = 130
	var hits atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		var items []string
		items = append(items, fakeOffer(8_000_000+offset, 1), fakeOffer(8_000_001+offset, 1)) // 2 distinct promoted per page
		n := 0
		for id := offset + 1; id <= total && n < 48; id++ { // only 48 organic of the 50 asked for
			items = append(items, fakeOffer(id, 1))
			n++
		}
		fmt.Fprintf(w, `{"data":[%s],"metadata":{"visible_total_count":%d,"source":{"promoted":[0,1]}}}`,
			strings.Join(items, ","), total)
	}))
	res, err := c.Search(context.Background(), SearchParams{Limit: 100})
	if err != nil || len(res.Ads) != 100 {
		t.Fatalf("got %d ads err=%v; a 48-organic page wrongly ended paging", len(res.Ads), err)
	}
	if hits.Load() < 2 {
		t.Fatalf("hits=%d", hits.Load())
	}
}

func TestSortedQueriesReorderPromotedExtras(t *testing.T) {
	// promoted extras (index 0) sit out of order in every sorted response
	mk := func(id, price int, refreshed string) string {
		return fmt.Sprintf(`{"id":%d,"title":"t","url":"u","last_refresh_time":%q,
			"params":[{"key":"price","value":{"value":%d,"label":"%d"}}]}`, id, refreshed, price, price)
	}
	body := fmt.Sprintf(`{"data":[%s,%s,%s,%s],"metadata":{"visible_total_count":4,"source":{"promoted":[0]}}}`,
		mk(1, 500, "2026-12-01T00:00:00Z"), // promoted: expensive and stale
		mk(2, 100, "2026-12-18T10:00:00Z"), mk(3, 300, "2026-12-18T12:00:00Z"),
		`{"id":4,"title":"negotiable","url":"u","last_refresh_time":"2026-12-18T11:00:00Z"}`)
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
	for sort, want := range map[Sort]string{
		SortRelevance: "[1 2 3 4]", // server order untouched
		SortPriceAsc:  "[2 3 1 4]", // no price goes last
		SortPriceDesc: "[1 3 2 4]",
		SortNewest:    "[3 4 2 1]",
	} {
		res, err := c.Search(context.Background(), SearchParams{Sort: sort})
		if err != nil || fmt.Sprint(ids(res.Ads)) != want {
			t.Errorf("sort %s: got %v err=%v, want %s", sort, ids(res.Ads), err, want)
		}
	}
}

// A JSON null (or missing) price value is "unknown", never zero: zero would sort
// as free and make a later real price look like a drop. Explicit 0 stays 0.
func TestPriceNullMissingAndZeroAreDistinct(t *testing.T) {
	for name, tc := range map[string]struct {
		value string
		want  *float64
	}{
		"null":     {`{"value":null,"label":"Договірна"}`, nil},
		"missing":  {`{"label":"Договірна"}`, nil},
		"zero":     {`{"value":0,"label":"Безкоштовно"}`, ptr(0.0)},
		"positive": {`{"value":1500,"label":"1 500 грн."}`, ptr(1500.0)},
	} {
		ad, err := parseOffer([]byte(`{"id":1,"params":[{"key":"price","value":` + tc.value + `}]}`))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		switch {
		case tc.want == nil && ad.Price.Value != nil:
			t.Errorf("%s: price = %v, want unknown (nil)", name, *ad.Price.Value)
		case tc.want != nil && (ad.Price.Value == nil || *ad.Price.Value != *tc.want):
			t.Errorf("%s: price = %v, want %v", name, ad.Price.Value, *tc.want)
		}
	}
}

func ptr[T any](v T) *T { return &v }

// Fixtures are real captures; they must not carry seller identity or contact data.
func TestFixturesCarryNoSellerData(t *testing.T) {
	phone := regexp.MustCompile(`(?:\+?38)?[\s(-]*0\d{2}[\s)\-.]*\d{3}[\s\-.]*\d{2}[\s\-.]*\d{2}|"name":\s*"\d{9,}"`)
	for _, f := range []string{"testdata/ad.json", "testdata/search_page.json"} {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		offers := []json.RawMessage{doc.Data}
		if len(doc.Data) > 0 && doc.Data[0] == '[' {
			if err := json.Unmarshal(doc.Data, &offers); err != nil {
				t.Fatal(err)
			}
		}
		for _, o := range offers {
			var m map[string]json.RawMessage
			_ = json.Unmarshal(o, &m)
			var user struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
			}
			_ = json.Unmarshal(m["user"], &user)
			if user.ID != 1 || user.Name != "Seller" {
				t.Errorf("%s: user is not the placeholder: %s", f, m["user"])
			}
			var mp struct{ Lat, Lon float64 }
			_ = json.Unmarshal(m["map"], &mp)
			if mp.Lat != 0 || mp.Lon != 0 {
				t.Errorf("%s: real coordinates present: %s", f, m["map"])
			}
			if string(m["partner"]) != "null" {
				t.Errorf("%s: partner not scrubbed: %s", f, m["partner"])
			}
		}
		for _, bad := range []string{`"search_id"`, `"links"`} {
			if strings.Contains(string(raw), bad) {
				t.Errorf("%s still contains %s", f, bad)
			}
		}
		if m := phone.FindString(string(raw)); m != "" {
			t.Errorf("%s contains a phone-like value: %q", f, m)
		}
	}
}
