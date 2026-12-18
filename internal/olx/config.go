package olx

import (
	"os"
	"strconv"
	"time"
)

// Config tunes the client. Every field can be overridden from the environment
// (see ConfigFromEnv); OLX rotates internal API details, so nothing is baked in.
type Config struct {
	BaseURL    string
	UserAgent  string
	APIVersion string // "Version" header sent by the OLX mobile app; "" omits it
	Sitecode   string // "X-Sitecode" header
	Language   string // Accept-Language

	Timeout time.Duration

	// RateInterval is the minimum spacing between ANY two requests, shared by
	// every tool. Jitter is added on top of it.
	RateInterval time.Duration
	Jitter       time.Duration

	// Cooldown is how long the circuit stays open after HTTP 403/401.
	Cooldown time.Duration

	CacheTTL time.Duration // fresh window for search/ad results
	MaxStale time.Duration // how long an expired entry may still be served on failure

	Retries429 int           // retries on HTTP 429 before opening the circuit
	RetryBase  time.Duration // first backoff step (doubles each attempt)
	// MaxRetryWait is the longest Retry-After a call will wait out and retry. A
	// longer one ends the call and opens the circuit until that deadline.
	MaxRetryWait time.Duration
}

// Version is stamped by the linker (-ldflags "-X olx-mcp/internal/olx.Version=...").
var Version = "dev"

func DefaultConfig() Config {
	return Config{
		BaseURL:      "https://www.olx.ua",
		UserAgent:    "olx-mcp/" + Version,
		APIVersion:   "v1.21",
		Sitecode:     "olxua",
		Language:     "uk",
		Timeout:      20 * time.Second,
		RateInterval: 1200 * time.Millisecond,
		Jitter:       300 * time.Millisecond,
		Cooldown:     10 * time.Minute,
		CacheTTL:     10 * time.Minute,
		MaxStale:     6 * time.Hour,
		Retries429:   3,
		RetryBase:    2 * time.Second,
		MaxRetryWait: 30 * time.Second,
	}
}

// ConfigFromEnv applies OLX_* environment overrides on top of DefaultConfig.
//
//	OLX_BASE_URL  OLX_USER_AGENT  OLX_API_VERSION  OLX_SITECODE  OLX_LANG
//	OLX_RATE_INTERVAL  OLX_COOLDOWN  OLX_CACHE_TTL   (Go durations: 1500ms, 10m)
func ConfigFromEnv() Config {
	c := DefaultConfig()
	str := func(dst *string, key string) {
		if v, ok := os.LookupEnv(key); ok {
			*dst = v
		}
	}
	dur := func(dst *time.Duration, key string) {
		if v := os.Getenv(key); v != "" {
			if d, err := time.ParseDuration(v); err == nil && d >= 0 {
				*dst = d
			} else if n, err := strconv.ParseFloat(v, 64); err == nil && n >= 0 {
				*dst = time.Duration(n * float64(time.Second))
			}
		}
	}
	str(&c.BaseURL, "OLX_BASE_URL")
	str(&c.UserAgent, "OLX_USER_AGENT")
	str(&c.APIVersion, "OLX_API_VERSION")
	str(&c.Sitecode, "OLX_SITECODE")
	str(&c.Language, "OLX_LANG")
	dur(&c.RateInterval, "OLX_RATE_INTERVAL")
	dur(&c.Cooldown, "OLX_COOLDOWN")
	dur(&c.CacheTTL, "OLX_CACHE_TTL")
	return c
}
