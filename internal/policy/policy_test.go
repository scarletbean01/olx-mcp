package policy

import (
	"errors"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func TestBreakerOpensAndCloses(t *testing.T) {
	clk := &clock{t: time.Unix(1_000_000, 0)}
	b := NewBreaker(clk.now)
	if err := b.Allow(); err != nil {
		t.Fatal(err)
	}
	b.Trip(10*time.Minute, "HTTP 403")
	var oe *OpenError
	if err := b.Allow(); !errors.As(err, &oe) || oe.Reason != "HTTP 403" {
		t.Fatalf("err=%v", err)
	}
	clk.advance(9 * time.Minute)
	if b.Allow() == nil {
		t.Fatal("still inside cooldown")
	}
	clk.advance(2 * time.Minute)
	if err := b.Allow(); err != nil {
		t.Fatalf("cooldown over: %v", err)
	}
}

func TestBreakerShorterTripNeverShortensLongerOne(t *testing.T) {
	clk := &clock{t: time.Unix(1_000_000, 0)}
	b := NewBreaker(clk.now)
	b.Trip(10*time.Minute, "long")
	b.Trip(time.Minute, "short")
	clk.advance(5 * time.Minute)
	if b.Allow() == nil {
		t.Fatal("short trip shortened the ban")
	}
	b.Reset()
	if b.Allow() != nil {
		t.Fatal("reset should close the circuit")
	}
}

func TestCacheFreshStaleExpired(t *testing.T) {
	clk := &clock{t: time.Unix(1_000_000, 0)}
	c := NewCache[string, int](time.Minute, time.Hour, 10, clk.now)
	if _, ok := c.Get("a"); ok {
		t.Fatal("empty cache hit")
	}
	c.Set("a", 1)
	if h, ok := c.Get("a"); !ok || !h.Fresh || h.Value != 1 {
		t.Fatalf("%+v %v", h, ok)
	}
	clk.advance(2 * time.Minute)
	if h, ok := c.Get("a"); !ok || h.Fresh || h.Age != 2*time.Minute {
		t.Fatalf("want stale hit, got %+v %v", h, ok)
	}
	clk.advance(2 * time.Hour)
	if _, ok := c.Get("a"); ok {
		t.Fatal("entry past maxStale must be gone")
	}
}

func TestCacheEvictsOldestWhenFull(t *testing.T) {
	clk := &clock{t: time.Unix(1_000_000, 0)}
	c := NewCache[int, int](time.Hour, time.Hour, 3, clk.now)
	for i := 1; i <= 4; i++ {
		c.Set(i, i)
		clk.advance(time.Second)
	}
	if _, ok := c.Get(1); ok {
		t.Fatal("oldest entry should have been evicted")
	}
	for i := 2; i <= 4; i++ {
		if _, ok := c.Get(i); !ok {
			t.Fatalf("entry %d evicted", i)
		}
	}
}
