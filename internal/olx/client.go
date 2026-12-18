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
	maxBody     = 8 << 20
	maxSearches = 64
)

// Client talks to OLX. All requests - search, ad, categories - go through one
// rate limiter and one circuit breaker, so no tool can cause a burst.
type Client struct {
	cfg     Config
	http    *http.Client
	lim     *rate.Limiter
	breaker *policy.Breaker
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error

	blockStatus atomic.Int32 // HTTP status that last opened the breaker

	mu       sync.Mutex
	searches map[string]*searchState

	ads    *policy.Cache[int64, Ad]
	urlIDs *policy.Cache[string, int64]
	cats   *policy.Cache[string, []Category]
	sf     singleflight.Group
}

func New(cfg Config) *Client {
	now := time.Now
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 2
	c := &Client{
		cfg: cfg,
		http: &http.Client{
			Timeout:   cfg.Timeout,
			Transport: tr,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				if !isOLXHost(req.URL.Hostname()) {
					return fmt.Errorf("refusing redirect to %s", req.URL.Hostname())
				}
				return nil
			},
		},
		lim:      rate.NewLimiter(rate.Every(max(cfg.RateInterval, time.Nanosecond)), 1),
		breaker:  policy.NewBreaker(now),
		now:      now,
		sleep:    sleepCtx,
		searches: make(map[string]*searchState),
		ads:      policy.NewCache[int64, Ad](cfg.CacheTTL, cfg.MaxStale, 512, now),
		urlIDs:   policy.NewCache[string, int64](24*time.Hour, 30*24*time.Hour, 512, now),
		cats:     policy.NewCache[string, []Category](24*time.Hour, 30*24*time.Hour, 1, now),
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

func isOLXHost(h string) bool {
	h = strings.ToLower(h)
	return h == "olx.ua" || strings.HasSuffix(h, ".olx.ua") || isLoopback(h)
}

// isLoopback keeps httptest servers usable; real traffic never targets them.
func isLoopback(h string) bool { return h == "127.0.0.1" || h == "localhost" || h == "::1" }

// wait takes one slot from the shared limiter, plus a little jitter.
func (c *Client) wait(ctx context.Context) error {
	if err := c.lim.Wait(ctx); err != nil {
		return err
	}
	if c.cfg.Jitter > 0 {
		return c.sleep(ctx, time.Duration(rand.Int64N(int64(c.cfg.Jitter))))
	}
	return nil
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

// get performs one polite GET: limiter -> breaker -> request, with bounded
// retry for 429 (honouring Retry-After) and 5xx. 403 is never retried:
// it means an IP ban and retrying only extends it.
func (c *Client) get(ctx context.Context, rawURL, accept string) ([]byte, error) {
	if c.breaker.Allow() != nil {
		return nil, c.blocked()
	}
	for attempt := 0; ; attempt++ {
		if err := c.wait(ctx); err != nil {
			return nil, err
		}
		// the breaker may have opened while we queued behind the limiter
		if c.breaker.Allow() != nil {
			return nil, c.blocked()
		}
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
			return nil, fmt.Errorf("request failed: %w", err)
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		resp.Body.Close()
		if rerr != nil {
			return nil, fmt.Errorf("reading response: %w", rerr)
		}

		switch st := resp.StatusCode; {
		case st == http.StatusOK:
			return body, nil
		case st == http.StatusNotFound:
			return nil, ErrNotFound
		case st == http.StatusUnauthorized || st == http.StatusForbidden:
			c.trip(st, c.cfg.Cooldown)
			return nil, c.blocked()
		case st == http.StatusTooManyRequests:
			d := retryAfter(resp.Header, c.cfg.RetryBase<<attempt)
			if attempt >= c.cfg.Retries429 {
				c.trip(st, max(d, time.Minute))
				return nil, c.blocked()
			}
			if err := c.sleep(ctx, d); err != nil {
				return nil, err
			}
		case st >= 500:
			if attempt >= 2 {
				return nil, &APIError{Status: st, Detail: apiDetail(body)}
			}
			if err := c.sleep(ctx, c.cfg.RetryBase<<attempt); err != nil {
				return nil, err
			}
		default:
			return nil, &APIError{Status: st, Detail: apiDetail(body)}
		}
	}
}

func retryAfter(h http.Header, fallback time.Duration) time.Duration {
	if v := h.Get("Retry-After"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return min(time.Duration(n)*time.Second, 5*time.Minute)
		}
		if t, err := http.ParseTime(v); err == nil {
			return min(max(time.Until(t), 0), 5*time.Minute)
		}
	}
	return min(fallback, 30*time.Second)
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
