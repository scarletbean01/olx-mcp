package olx

// Regression tests for the code review (CODE_REVIEW.md). Each one scripts OLX at
// the transport seam and asserts exact request offsets and emitted ad ids.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"olx-mcp/internal/olx/olxtest"
)

// ---- scripting helpers -------------------------------------------------------

// scripted serves fixed pages keyed by the requested offset and records every
// offset asked for. Unknown offsets get an empty (but valid) page.
type scripted struct {
	mu    sync.Mutex
	pages map[int]string
	asked []int
}

func (s *scripted) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	s.mu.Lock()
	s.asked = append(s.asked, off)
	body, ok := s.pages[off]
	s.mu.Unlock()
	if !ok {
		body = `{"data":[],"metadata":{"visible_total_count":0}}`
	}
	fmt.Fprint(w, body)
}

func (s *scripted) offsets() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.asked...)
}

type offer struct{ id, price int }

// page builds a search response: promoted extras first, then organic ads.
func page(total int, promoted []offer, organic ...offer) string {
	var items []string
	for _, o := range promoted {
		items = append(items, fakeOffer(o.id, o.price))
	}
	for _, o := range organic {
		items = append(items, fakeOffer(o.id, o.price))
	}
	idx := make([]string, len(promoted))
	for i := range promoted {
		idx[i] = strconv.Itoa(i)
	}
	return fmt.Sprintf(`{"data":[%s],"metadata":{"visible_total_count":%d,"source":{"promoted":[%s]}}}`,
		strings.Join(items, ","), total, strings.Join(idx, ","))
}

func run(from, to int) []offer { // organic ads from..to inclusive, price = id*100
	var out []offer
	for id := from; id <= to; id++ {
		out = append(out, offer{id, id * 100})
	}
	return out
}

func idsOf(ads []Ad) string { return fmt.Sprint(ids(ads)) }

type fakeClock struct {
	mu    sync.Mutex
	t     time.Time
	slept []time.Duration
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Now()} }
func (f *fakeClock) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}
func (f *fakeClock) advance(d time.Duration) {
	f.mu.Lock()
	f.t = f.t.Add(d)
	f.mu.Unlock()
}
func (f *fakeClock) sleep(ctx context.Context, d time.Duration) error {
	f.mu.Lock()
	f.slept = append(f.slept, d)
	f.t = f.t.Add(d)
	f.mu.Unlock()
	return ctx.Err()
}
func (f *fakeClock) longestSleep() (m time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.slept {
		m = max(m, d)
	}
	return m
}

// ---- P1: the network boundary ----------------------------------------------------

func TestAdURLsOutsideOLXAreRejectedWithoutAnyRequest(t *testing.T) {
	c := New(testConfig(), WithTransport(olxtest.Transport(olxtest.Forbidden(t.Errorf))))
	for _, bad := range []string{
		"https://127.0.0.1/d/x-ID1abc.html",
		"https://localhost/d/x-ID1abc.html",
		"https://[::1]/d/x-ID1abc.html",
		"http://127.0.0.1/d/x-ID1abc.html", // http is upgraded, then the host is still refused
		"https://localhost:8443/x",
		"https://www.olx.ua:8080/d/x-ID1abc.html", // OLX host, wrong port
		"https://olx.ua.evil.example/x",
		"https://evilolx.ua/x",
		"https://evil.example/?u=https://www.olx.ua/x",
		"https://user:pass@www.olx.ua/d/x.html",
		"ftp://www.olx.ua/x",
		"file:///etc/passwd",
	} {
		if _, err := c.ResolveAdID(context.Background(), bad); !errors.Is(err, errBadInput) {
			t.Errorf("%q: err=%v, want bad input and no request", bad, err)
		}
	}
}

func TestPastedHTTPOLXLinkIsUpgradedToHTTPS(t *testing.T) {
	var scheme atomic.Value
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme.Store(r.URL.Scheme)
		fmt.Fprint(w, `<div data-cy="ad-footer-bar-section">ID: 4242</div>`)
	}))
	id, err := c.ResolveAdID(context.Background(), "http://www.olx.ua/d/uk/obyavlenie/x-ID1abc.html")
	if err != nil || id != 4242 || scheme.Load() != "https" {
		t.Fatalf("id=%d err=%v scheme=%v", id, err, scheme.Load())
	}
}

func TestRedirectsToForeignOrLocalOriginsAreNotFollowed(t *testing.T) {
	for name, target := range map[string]string{
		"loopback":   "https://127.0.0.1/secret",
		"other port": "https://www.olx.ua:8443/secret",
		"foreign":    "https://evil.example/secret",
		"downgrade":  "http://www.olx.ua/secret",
	} {
		var secret atomic.Int32
		c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/secret" {
				secret.Add(1)
			}
			http.Redirect(w, r, target, http.StatusFound)
		}))
		if _, err := c.ResolveAdID(context.Background(), "https://www.olx.ua/d/uk/obyavlenie/x-ID1abc.html"); err == nil {
			t.Errorf("%s: redirect to %s was followed", name, target)
		}
		if secret.Load() != 0 {
			t.Errorf("%s: the redirect target was requested", name)
		}
	}
}

func TestConfiguredBaseURLMustBeAnOLXOrigin(t *testing.T) {
	cfg := testConfig()
	cfg.BaseURL = "https://example.com"
	c := New(cfg, WithTransport(olxtest.Transport(olxtest.Forbidden(t.Errorf))))
	if _, err := c.Search(context.Background(), SearchParams{Query: "x"}); !errors.Is(err, errBadInput) {
		t.Fatalf("err=%v, want the origin policy to refuse a non-OLX base URL", err)
	}
}

// ---- P2: pacing policy ----------------------------------------------------------

func TestRedirectHopsAreRateLimitedToo(t *testing.T) {
	var mu sync.Mutex
	var stamps []time.Time
	cfg := testConfig()
	cfg.RateInterval = 80 * time.Millisecond
	c := New(cfg, WithTransport(olxtest.Transport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		stamps = append(stamps, time.Now())
		mu.Unlock()
		if r.URL.Path == "/a" {
			http.Redirect(w, r, "/b", http.StatusFound)
			return
		}
		fmt.Fprint(w, `<div data-cy="ad-footer-bar-section">ID: 9</div>`)
	}))))
	if id, err := c.ResolveAdID(context.Background(), "https://www.olx.ua/a"); err != nil || id != 9 {
		t.Fatalf("id=%d err=%v", id, err)
	}
	if len(stamps) != 2 {
		t.Fatalf("requests=%d, want 2 (original + redirect hop)", len(stamps))
	}
	if gap := stamps[1].Sub(stamps[0]); gap < 70*time.Millisecond {
		t.Fatalf("redirect hop sent %v after the first request; every outbound attempt must pass the limiter", gap)
	}
}

type failingBody struct{ read *atomic.Bool }

func (b failingBody) Read([]byte) (int, error) {
	b.read.Store(true)
	return 0, errors.New("body must not be read")
}
func (failingBody) Close() error { return nil }

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestForbiddenOpensCircuitBeforeTheBodyIsRead(t *testing.T) {
	var read atomic.Bool
	c := New(testConfig(), WithTransport(rtFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 403, Header: http.Header{}, Body: failingBody{&read}, Request: r}, nil
	})))
	_, err := c.getJSON(context.Background(), "/api/v1/offers/1", nil)
	var be *BlockedError
	if !errors.As(err, &be) || be.Status != 403 {
		t.Fatalf("err=%v, want BlockedError 403 (not a body-read error)", err)
	}
	if read.Load() {
		t.Fatal("the body of a 403 was read before the circuit opened")
	}
	if c.breaker.Allow() == nil {
		t.Fatal("circuit should be open")
	}
}

func TestForbiddenRedirectHopOpensCircuit(t *testing.T) {
	var hits atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/a" {
			http.Redirect(w, r, "/b", http.StatusFound)
			return
		}
		w.WriteHeader(403)
	}))
	_, err := c.ResolveAdID(context.Background(), "https://www.olx.ua/a")
	var be *BlockedError
	if !errors.As(err, &be) {
		t.Fatalf("err=%v, want BlockedError from the redirect hop", err)
	}
	if _, err := c.ResolveAdID(context.Background(), "https://www.olx.ua/c"); !errors.As(err, &be) || hits.Load() != 2 {
		t.Fatalf("circuit must stay open: hits=%d err=%v", hits.Load(), err)
	}
}

func TestLongRetryAfterIsHonouredNotShortened(t *testing.T) {
	var hits atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "7200") // 2 h: far beyond MaxRetryWait
		w.WriteHeader(429)
	}))
	_, err := c.Search(context.Background(), SearchParams{Query: "a"})
	var be *BlockedError
	if !errors.As(err, &be) || be.Status != 429 {
		t.Fatalf("err=%v, want BlockedError 429", err)
	}
	if left := time.Until(be.Until); left < 110*time.Minute {
		t.Fatalf("blocked for only %v; a valid Retry-After of 2h must not be shortened", left)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits=%d: a long deadline must end the call, not be retried", hits.Load())
	}
	_, _ = c.Search(context.Background(), SearchParams{Query: "b"})
	if hits.Load() != 1 {
		t.Fatal("no request may leave before the deadline")
	}
}

func TestShortRetryAfterIsASharedDeadline(t *testing.T) {
	fc := newFakeClock()
	var hits atomic.Int32
	f := &fakeOLX{organic: 3}
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "20")
			w.WriteHeader(429)
			return
		}
		f.ServeHTTP(w, r)
	}))
	c.now, c.sleep = fc.now, fc.sleep

	if _, err := c.Search(context.Background(), SearchParams{}); err != nil {
		t.Fatal(err)
	}
	if got := fc.longestSleep(); got < 20*time.Second {
		t.Fatalf("waited %v before retrying, want the full Retry-After of 20s", got)
	}

	// The deadline belongs to the client, not to the call that saw the 429:
	// a different caller arriving now must wait for it as well.
	fc.slept = nil
	c.holdUntil(fc.now().Add(15 * time.Second))
	done := make(chan error, 1)
	go func() { done <- c.wait(context.Background()) }()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := fc.longestSleep(); got < 15*time.Second {
		t.Fatalf("a second caller slept %v, want it to honour the shared 15s deadline", got)
	}
}

// ---- P1: response validation and completeness -------------------------------------

func TestMissingNullOrMalformedDataIsAnErrorNotAnEmptyPage(t *testing.T) {
	for name, body := range map[string]string{
		"missing": `{"metadata":{"visible_total_count":5}}`,
		"null":    `{"data":null,"metadata":{}}`,
		"object":  `{"data":{},"metadata":{}}`,
		"string":  `{"data":"x"}`,
	} {
		c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
		res, err := c.Search(context.Background(), SearchParams{Query: "q"})
		if err == nil || !strings.Contains(err.Error(), "malformed") {
			t.Errorf("%s: res=%v err=%v, want a malformed-response error", name, res, err)
		}
	}
	// ...while a genuine empty array is a valid, empty result.
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[],"metadata":{"visible_total_count":0}}`)
	}))
	if res, err := c.Search(context.Background(), SearchParams{Query: "q"}); err != nil || len(res.Ads) != 0 || !res.Complete() {
		t.Fatalf("empty array: res=%+v err=%v", res, err)
	}
}

func TestPartialResultCarriesATypedCauseAndIsNotComplete(t *testing.T) {
	f := &fakeOLX{organic: 130}
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") != "0" {
			w.WriteHeader(403) // the second page is refused
			return
		}
		f.ServeHTTP(w, r)
	}))
	res, err := c.Search(context.Background(), SearchParams{Limit: 80})
	if err != nil {
		t.Fatalf("a partial result is returned, not failed: %v", err)
	}
	var be *BlockedError
	if !res.Partial || res.Complete() || len(res.Ads) == 0 || !errors.As(res.Cause, &be) {
		t.Fatalf("partial=%v complete=%v ads=%d cause=%v: want a marked, typed partial result", res.Partial, res.Complete(), len(res.Ads), res.Cause)
	}
}

func TestKnownGoodEmptyResultSurvivesAFailedRefresh(t *testing.T) {
	var fail atomic.Bool
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(500)
			return
		}
		fmt.Fprint(w, `{"data":[],"metadata":{"visible_total_count":0}}`)
	}))
	fc := newFakeClock()
	c.now, c.sleep = fc.now, fc.sleep
	if _, err := c.Search(context.Background(), SearchParams{Query: "nothing"}); err != nil {
		t.Fatal(err)
	}
	fc.advance(c.cfg.CacheTTL + time.Minute)
	fail.Store(true)
	res, err := c.Search(context.Background(), SearchParams{Query: "nothing"})
	if err != nil || !res.Stale || len(res.Ads) != 0 || res.Cause == nil {
		t.Fatalf("res=%+v err=%v: a known-good empty snapshot covers the request and should be served as stale", res, err)
	}
}

func TestStaleFallbackIsBoundedByMaxStale(t *testing.T) {
	var fail atomic.Bool
	f := &fakeOLX{organic: 10}
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(500)
			return
		}
		f.ServeHTTP(w, r)
	}))
	fc := newFakeClock()
	c.now, c.sleep = fc.now, fc.sleep
	ctx := context.Background()
	if _, err := c.Search(ctx, SearchParams{Query: "q", Limit: 5}); err != nil {
		t.Fatal(err)
	}
	fail.Store(true)
	fc.advance(c.cfg.CacheTTL + time.Minute)
	if res, err := c.Search(ctx, SearchParams{Query: "q", Limit: 5}); err != nil || !res.Stale {
		t.Fatalf("within MaxStale a stale answer is fine: res=%+v err=%v", res, err)
	}
	// still failing, and the last good snapshot is still there for the next call
	if res, err := c.Search(ctx, SearchParams{Query: "q", Limit: 5}); err != nil || !res.Stale {
		t.Fatalf("a failed refresh must not discard the last good snapshot: res=%+v err=%v", res, err)
	}
	fc.advance(c.cfg.MaxStale + time.Hour)
	if res, err := c.Search(ctx, SearchParams{Query: "q", Limit: 5}); err == nil {
		t.Fatalf("past MaxStale the snapshot must not be served, got %d ads (stale=%v)", len(res.Ads), res.Stale)
	}
}

func TestWaitingCallerHonoursItsOwnContext(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f := &fakeOLX{organic: 5}
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		<-release
		f.ServeHTTP(w, r)
	}))
	first := make(chan error, 1)
	go func() { _, err := c.Search(context.Background(), SearchParams{Query: "slow"}); first <- err }()
	<-entered // the first caller is now inside the upstream request, holding the state

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	second := make(chan error, 1)
	go func() { _, err := c.Search(ctx, SearchParams{Query: "slow"}); second <- err }()
	select {
	case err := <-second:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err=%v, want the caller's own deadline", err)
		}
	case <-time.After(3 * time.Second):
		close(release) // do not leak the blocked goroutines
		t.Fatal("a waiting caller stayed blocked after its own context ended")
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("the first caller must still succeed: %v", err)
	}
}

// ---- P1: offsets must be stable and complete ---------------------------------------

// The review's scenario: an ad first seen promoted later shows up at its organic
// rank. Offsets already returned must not shift (no repeat, no omission).
func TestOffsetsDoNotShiftWhenAPromotedAdLaterAppearsOrganic(t *testing.T) {
	const x = 9001
	s := &scripted{pages: map[int]string{
		0:  page(120, []offer{{x, 1}}, run(1, 50)...),
		50: page(120, []offer{{9002, 1}}, append([]offer{{x, 1}}, run(51, 99)...)...),
	}}
	c := newTestClient(t, s)
	ctx := context.Background()

	a, err := c.Search(ctx, SearchParams{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	first := idsOf(a.Ads)
	b, err := c.Search(ctx, SearchParams{Limit: 50, Offset: 50})
	if err != nil {
		t.Fatal(err)
	}
	if b.Ads[0].ID != 50 {
		t.Fatalf("page 2 starts at ad %d, want 50: ads shifted between pages (an ad was skipped)", b.Ads[0].ID)
	}
	seen := map[int64]int{}
	for _, ad := range append(append([]Ad(nil), a.Ads...), b.Ads...) {
		if seen[ad.ID]++; seen[ad.ID] > 1 {
			t.Fatalf("ad %d appears on both pages", ad.ID)
		}
	}
	again, _ := c.Search(ctx, SearchParams{Limit: 50})
	if idsOf(again.Ads) != first {
		t.Fatalf("page 1 changed after page 2 was fetched:\n before %s\n after  %s", first, idsOf(again.Ads))
	}
	if again.Ads[0].ID != x || again.Ads[0].Promoted {
		t.Fatalf("ad %d keeps its first position and, being also organic, loses the promoted flag: %+v", x, again.Ads[0])
	}
	if got := s.offsets(); fmt.Sprint(got) != "[0 50]" {
		t.Fatalf("upstream offsets = %v, want [0 50]", got)
	}
}

// A later page's promoted extra may be cheaper than everything already returned.
// It must be appended, not slotted into the prefix the caller already holds.
func TestSortedPrefixIsStableWhenALaterPageBringsAnOutOfOrderPromotion(t *testing.T) {
	s := &scripted{pages: map[int]string{
		0:  page(100, nil, run(1, 50)...),
		50: page(100, []offer{{9100, 5}}, run(51, 100)...), // price 5 < every earlier price
	}}
	c := newTestClient(t, s)
	ctx := context.Background()
	p := SearchParams{Sort: SortPriceAsc, Limit: 50}
	a, _ := c.Search(ctx, p)
	before := idsOf(a.Ads)
	p.Offset = 50
	b, err := c.Search(ctx, p)
	if err != nil || b.Ads[0].ID != 9100 {
		t.Fatalf("err=%v ads=%v: the promoted extra is sorted within its own page", err, idsOf(b.Ads))
	}
	p.Offset = 0
	again, _ := c.Search(ctx, p)
	if idsOf(again.Ads) != before {
		t.Fatalf("prefix reordered by a later page:\n before %s\n after  %s", before, idsOf(again.Ads))
	}
}

func TestSortedFirstPageMergesPromotedExtrasIntoPlace(t *testing.T) {
	s := &scripted{pages: map[int]string{0: page(3, []offer{{9100, 250}}, offer{1, 100}, offer{2, 300}, offer{3, 400})}}
	c := newTestClient(t, s)
	res, _ := c.Search(context.Background(), SearchParams{Sort: SortPriceAsc})
	if got := idsOf(res.Ads); got != "[1 9100 2 3]" {
		t.Fatalf("got %s, want the promoted extra merged by price", got)
	}
}

// The cursor must advance by what OLX consumed even when every ad on the page was
// already known; only a page without organic ads (or the total) ends paging.
func TestCursorAdvancesPastAPageOfAlreadySeenAds(t *testing.T) {
	s := &scripted{pages: map[int]string{
		0:   page(120, nil, run(1, 50)...),
		50:  page(120, nil, run(1, 50)...), // every ad already seen
		100: page(120, nil, run(101, 120)...),
	}}
	c := newTestClient(t, s)
	res, err := c.Search(context.Background(), SearchParams{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.offsets(); fmt.Sprint(got) != "[0 50 100]" {
		t.Fatalf("upstream offsets = %v, want [0 50 100]: a page of known ads must not end paging", got)
	}
	if len(res.Ads) != 70 || res.Ads[69].ID != 120 {
		t.Fatalf("got %d ads, want 70 ending at 120", len(res.Ads))
	}
}

func TestNextOffsetIsNeverAdvertisedBeyondTheCap(t *testing.T) {
	f := &fakeOLX{organic: 2000}
	c := newTestClient(t, f)
	res, err := c.Search(context.Background(), SearchParams{Offset: 950, Limit: 50})
	if err != nil || len(res.Ads) != 50 {
		t.Fatalf("ads=%d err=%v", len(res.Ads), err)
	}
	if res.More {
		t.Fatalf("More=true would advertise offset %d, which Search rejects", res.Offset+len(res.Ads))
	}
}

func TestEmptyPageBeyondTheEndDoesNotInflateTotal(t *testing.T) {
	c := newTestClient(t, &fakeOLX{organic: 30})
	res, err := c.Search(context.Background(), SearchParams{Offset: 200, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Ads) != 0 || res.Total != 30 || res.More {
		t.Fatalf("ads=%d total=%d more=%v, want 0 ads, total 30 (as OLX reported), no more", len(res.Ads), res.Total, res.More)
	}
}

// ---- P2/P3: validation and contracts -------------------------------------------------

func TestFilterValidationIsSharedAndRejectsNegativeIDs(t *testing.T) {
	for name, p := range map[string]SearchParams{
		"inverted prices":   {PriceFrom: 10, PriceTo: 5},
		"negative category": {CategoryID: -1},
		"negative city":     {CityID: -5},
		"negative price":    {PriceFrom: -1},
		"bad sort":          {Sort: "created_time:desc"},
	} {
		if err := p.Validate(); !errors.Is(err, errBadInput) {
			t.Errorf("%s: err=%v, want bad input", name, err)
		}
	}
	if err := (SearchParams{Query: "x", CategoryID: 5, PriceFrom: 1, PriceTo: 2}).Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestCategoryRefreshAlwaysFetchesAndPlainCallsNeverDo(t *testing.T) {
	var hits atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, homeSnippet)
	}))
	ctx := context.Background()
	if res, _ := c.Categories(ctx, false); res.Source != "snapshot" || hits.Load() != 0 {
		t.Fatalf("plain call before any refresh: source=%s hits=%d", res.Source, hits.Load())
	}
	for i := 1; i <= 2; i++ {
		res, err := c.Categories(ctx, true)
		if err != nil || res.Source != "live" || hits.Load() != int32(i) {
			t.Fatalf("refresh #%d: source=%s hits=%d err=%v; refresh=true must fetch even with a warm cache", i, res.Source, hits.Load(), err)
		}
	}
	if res, _ := c.Categories(ctx, false); res.Source != "live" || hits.Load() != 2 {
		t.Fatalf("plain call after a refresh uses the live copy without a request: source=%s hits=%d", res.Source, hits.Load())
	}
}

func TestConcurrentRefreshAndReadsAreRaceFree(t *testing.T) {
	var n atomic.Int32
	f := &fakeOLX{organic: 200}
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1)%3 == 0 {
			w.WriteHeader(500)
			return
		}
		f.ServeHTTP(w, r)
	}))
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				p := SearchParams{Query: "same", Limit: 10 * (1 + i%5), Offset: 10 * (j % 3)}
				if i%4 == 0 {
					p.MaxAge = -1
				}
				if res, err := c.Search(context.Background(), p); err == nil {
					_ = idsOf(res.Ads) // read the returned slice while others mutate the state
				}
			}
		}()
	}
	wg.Wait()
}
