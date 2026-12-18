package olx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"

	"olx-mcp/internal/policy"
)

const (
	maxBody       = 8 << 20
	maxSearches   = 64
	maxRetryAfter = 24 * time.Hour // only guards against absurd values; a valid deadline is honoured
)

// Option customises a Client.
type Option func(*Client)

// WithTransport replaces the network transport. Tests inject an in-process one
// (see package olxtest). The origin policy, rate limiter and circuit breaker
// still wrap it, so production rules are exercised rather than bypassed.
func WithTransport(rt http.RoundTripper) Option { return func(c *Client) { c.base = rt } }

// Client talks to OLX. Every outbound HTTP attempt - search, ad, categories,
// retries and redirect hops alike - passes one gate (see gate.RoundTrip): origin
// check, circuit breaker, shared Retry-After deadline, then the rate limiter.
// The policy is per process; several server processes do not coordinate.
type Client struct {
	cfg     Config
	http    *http.Client
	base    http.RoundTripper
	lim     *rate.Limiter
	breaker *policy.Breaker
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error

	blockStatus atomic.Int32 // HTTP status that last opened the breaker
	notBefore   atomic.Int64 // unix nanos: no request may be sent before this (Retry-After)

	mu       sync.Mutex
	searches map[string]*searchEntry

	ads    *policy.Cache[int64, Ad]
	urlIDs *policy.Cache[string, int64]
	cats   *policy.Cache[string, []Category]
	sf     singleflight.Group
}

func New(cfg Config, opts ...Option) *Client {
	now := time.Now
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 2
	c := &Client{
		cfg:      cfg,
		base:     tr,
		lim:      rate.NewLimiter(rate.Every(max(cfg.RateInterval, time.Nanosecond)), 1),
		breaker:  policy.NewBreaker(now),
		now:      now,
		sleep:    sleepCtx,
		searches: make(map[string]*searchEntry),
		ads:      policy.NewCache[int64, Ad](cfg.CacheTTL, cfg.MaxStale, 512, now),
		urlIDs:   policy.NewCache[string, int64](24*time.Hour, 30*24*time.Hour, 512, now),
		cats:     policy.NewCache[string, []Category](24*time.Hour, 30*24*time.Hour, 1, now),
	}
	for _, o := range opts {
		o(c)
	}
	c.http = &http.Client{
		Timeout:   cfg.Timeout,
		Transport: gate{c},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if err := originAllowed(req.URL); err != nil {
				return fmt.Errorf("refusing redirect to %s: %w", req.URL.Redacted(), err)
			}
			return nil
		},
	}
	return c
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// originAllowed is the only definition of "where this client may connect":
// https on an olx.ua host, default port, no credentials. It applies to the
// configured base URL, to user-supplied ad URLs and to every redirect hop.
func originAllowed(u *url.URL) error {
	if u.Scheme != "https" {
		return fmt.Errorf("scheme %q is not allowed, only https", u.Scheme)
	}
	if u.User != nil {
		return errors.New("credentials in the URL are not allowed")
	}
	h := strings.ToLower(u.Hostname())
	if h != "olx.ua" && !strings.HasSuffix(h, ".olx.ua") {
		return fmt.Errorf("host %q is not an olx.ua host", h)
	}
	if p := u.Port(); p != "" && p != "443" {
		return fmt.Errorf("port %s is not allowed", p)
	}
	return nil
}

// gate is the http.RoundTripper every request goes through.
type gate struct{ c *Client }

func (g gate) RoundTrip(req *http.Request) (*http.Response, error) {
	c := g.c
	if err := originAllowed(req.URL); err != nil {
		return nil, fmt.Errorf("%w: %v", errBadInput, err)
	}
	if c.breaker.Allow() != nil {
		return nil, c.blocked()
	}
	if err := c.wait(req.Context()); err != nil {
		return nil, err
	}
	if c.breaker.Allow() != nil { // may have opened while this call queued
		return nil, c.blocked()
	}
	resp, err := c.base.RoundTrip(req)
	if err == nil && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized) {
		// Trip on the status line, before any body is read, and for redirect hops too.
		c.trip(resp.StatusCode, c.cfg.Cooldown)
	}
	return resp, err
}

// wait blocks until a request may be sent. Jitter comes first and the limiter
// last, so jitter can only widen the spacing the limiter guarantees, never shrink it.
func (c *Client) wait(ctx context.Context) error {
	if j := c.cfg.Jitter; j > 0 {
		if err := c.sleep(ctx, time.Duration(rand.Int64N(int64(j)))); err != nil {
			return err
		}
	}
	for { // the shared Retry-After deadline applies to every caller, not just the one that saw the 429
		d := time.Unix(0, c.notBefore.Load()).Sub(c.now())
		if d <= 0 {
			break
		}
		if err := c.sleep(ctx, d); err != nil {
			return err
		}
	}
	return c.lim.Wait(ctx)
}

func (c *Client) holdUntil(t time.Time) {
	for {
		cur := c.notBefore.Load()
		if t.UnixNano() <= cur || c.notBefore.CompareAndSwap(cur, t.UnixNano()) {
			return
		}
	}
}

func (c *Client) blocked() error {
	var oe *policy.OpenError
	until := c.now()
	if errors.As(c.breaker.Allow(), &oe) {
		until = oe.Until
	}
	return &BlockedError{Status: int(c.blockStatus.Load()), Until: until, now: c.now}
}

func (c *Client) trip(status int, d time.Duration) {
	c.blockStatus.Store(int32(status))
	c.breaker.Trip(d, "HTTP "+strconv.Itoa(status))
}

// get performs one GET with bounded retry for 429 and 5xx. 403 is never
// retried: it means an IP ban and retrying only extends it.
func (c *Client) get(ctx context.Context, rawURL, accept string) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errBadInput, err)
		}
		req.Header.Set("User-Agent", c.cfg.UserAgent)
		req.Header.Set("Accept", accept)
		req.Header.Set("Accept-Language", c.cfg.Language)
		if c.cfg.Sitecode != "" {
			req.Header.Set("X-Sitecode", c.cfg.Sitecode)
		}
		if c.cfg.APIVersion != "" {
			req.Header.Set("Version", c.cfg.APIVersion)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			var be *BlockedError
			if errors.As(err, &be) {
				return nil, be
			}
			if errors.Is(err, errBadInput) {
				return nil, err
			}
			return nil, fmt.Errorf("request failed: %w", err)
		}

		switch st := resp.StatusCode; {
		case st == http.StatusOK:
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxBody))
			resp.Body.Close()
			if rerr != nil {
				return nil, fmt.Errorf("reading response: %w", rerr)
			}
			return body, nil
		case st == http.StatusNotFound:
			resp.Body.Close()
			return nil, ErrNotFound
		case st == http.StatusUnauthorized || st == http.StatusForbidden:
			resp.Body.Close() // the gate already opened the circuit
			return nil, c.blocked()
		case st == http.StatusTooManyRequests:
			resp.Body.Close()
			d, explicit := retryAfter(resp.Header, c.now(), c.cfg.RetryBase<<attempt)
			if explicit && d > c.cfg.MaxRetryWait {
				// A valid long deadline: do not wait inside this call and do not
				// retry before it. End the call; everyone is blocked until then.
				c.trip(st, d)
				return nil, c.blocked()
			}
			if attempt >= c.cfg.Retries429 {
				c.trip(st, max(d, time.Minute))
				return nil, c.blocked()
			}
			c.holdUntil(c.now().Add(d)) // shared: concurrent callers wait too
		case st >= 500:
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
			resp.Body.Close()
			if attempt >= 2 {
				return nil, &APIError{Status: st, Detail: apiDetail(body)}
			}
			if err := c.sleep(ctx, c.cfg.RetryBase<<attempt); err != nil {
				return nil, err
			}
		default:
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
			resp.Body.Close()
			return nil, &APIError{Status: st, Detail: apiDetail(body)}
		}
	}
}

// retryAfter parses Retry-After (seconds or an HTTP date). explicit reports
// whether the server gave a deadline; a valid one is never shortened. Without it
// the caller's own backoff applies, capped at 30 s.
func retryAfter(h http.Header, now time.Time, fallback time.Duration) (d time.Duration, explicit bool) {
	if v := h.Get("Retry-After"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return min(time.Duration(n)*time.Second, maxRetryAfter), true
		}
		if t, err := http.ParseTime(v); err == nil {
			return min(max(t.Sub(now), 0), maxRetryAfter), true
		}
	}
	return min(fallback, 30*time.Second), false
}

// apiDetail extracts the human message from OLX's error envelope.
func apiDetail(body []byte) string {
	var e struct {
		Detail     string `json:"detail"`
		Title      string `json:"title"`
		Validation []struct {
			Field  string `json:"field"`
			Detail string `json:"detail"`
		} `json:"validation"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	var parts []string
	for _, v := range e.Validation {
		parts = append(parts, v.Field+": "+v.Detail)
	}
	if len(parts) > 0 {
		return strings.Join(parts, "; ")
	}
	return firstNonEmpty(e.Detail, e.Title)
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

func (c *Client) getJSON(ctx context.Context, path string, q url.Values) ([]byte, error) {
	u := c.cfg.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return c.get(ctx, u, "application/json")
}

// ---- single ad -----------------------------------------------------------

// AdResult is the outcome of Client.Ad.
type AdResult struct {
	Ad      Ad
	Age     time.Duration // 0 when freshly fetched
	Stale   bool
	Warning string
}

// Ad returns the full detail of one ad by numeric id.
func (c *Client) Ad(ctx context.Context, id int64) (*AdResult, error) {
	if id <= 0 {
		return nil, badInput("ad id must be positive, got %d", id)
	}
	hit, cached := c.ads.Get(id)
	if cached && hit.Fresh {
		return &AdResult{Ad: hit.Value, Age: hit.Age}, nil
	}
	v, err, _ := c.sf.Do("ad:"+strconv.FormatInt(id, 10), func() (any, error) {
		body, err := c.getJSON(ctx, "/api/v1/offers/"+strconv.FormatInt(id, 10), nil)
		if err != nil {
			return nil, err
		}
		var env struct {
			Data json.RawMessage `json:"data"`
		}
		raw := body
		if json.Unmarshal(body, &env) == nil && len(env.Data) > 0 {
			raw = env.Data
		}
		ad, err := parseOffer(raw)
		if err != nil {
			return nil, fmt.Errorf("parsing ad %d: %w", id, err)
		}
		if ad.ID != id { // never cache (or show) a different ad under this id
			return nil, fmt.Errorf("OLX returned ad %d for request %d", ad.ID, id)
		}
		c.ads.Set(id, ad)
		return ad, nil
	})
	if err != nil {
		if cached && isServeStale(err) {
			return &AdResult{Ad: hit.Value, Age: hit.Age, Stale: true, Warning: err.Error()}, nil
		}
		return nil, err
	}
	return &AdResult{Ad: v.(Ad)}, nil
}
