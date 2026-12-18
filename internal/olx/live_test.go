package olx

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestLive talks to the real olx.ua (about 7 requests, spaced by the limiter).
// It is skipped unless OLX_LIVE=1:  devenv shell -- smoke
func TestLive(t *testing.T) {
	if os.Getenv("OLX_LIVE") != "1" {
		t.Skip("set OLX_LIVE=1 to run against olx.ua")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	c := New(ConfigFromEnv())

	var first Ad
	t.Run("paging uses organic offsets and max page size", func(t *testing.T) {
		res, err := c.Search(ctx, SearchParams{Query: "iphone", Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Ads) != 100 {
			t.Fatalf("got %d ads, want 100", len(res.Ads))
		}
		seen, promoted := map[int64]bool{}, 0
		for _, a := range res.Ads {
			if seen[a.ID] {
				t.Fatalf("duplicate ad %d (offset semantics changed?)", a.ID)
			}
			seen[a.ID] = true
			if a.Promoted {
				promoted++
			}
		}
		if res.Total < 100 || !res.More || promoted == 0 {
			t.Errorf("total=%d more=%v promoted=%d", res.Total, res.More, promoted)
		}
		first = res.Ads[0]
		t.Logf("total=%d promoted=%d first=%d %q", res.Total, promoted, first.ID, first.Title)
	})
	if first.ID == 0 {
		t.FailNow()
	}

	t.Run("ad detail", func(t *testing.T) {
		r, err := c.Ad(ctx, first.ID)
		if err != nil {
			t.Fatal(err)
		}
		if r.Ad.ID != first.ID || r.Ad.Title == "" || r.Ad.URL == "" {
			t.Fatalf("%+v", r.Ad)
		}
	})

	t.Run("url resolves to the same numeric id", func(t *testing.T) {
		id, err := c.ResolveAdID(ctx, first.URL)
		if err != nil || id != first.ID {
			t.Fatalf("id=%d want %d err=%v", id, first.ID, err)
		}
	})

	t.Run("sort newest orders by refresh time", func(t *testing.T) {
		res, err := c.Search(ctx, SearchParams{Query: "iphone", Sort: SortNewest, Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		for i := 1; i < len(res.Ads); i++ {
			if res.Ads[i].Refreshed.After(res.Ads[i-1].Refreshed) {
				t.Fatalf("ad %d refreshed after ad %d", i, i-1)
			}
		}
	})

	t.Run("sort price_desc", func(t *testing.T) {
		res, err := c.Search(ctx, SearchParams{Query: "iphone 13", Sort: SortPriceDesc, Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		last := -1.0
		for _, a := range res.Ads {
			if a.Price.Value == nil {
				continue
			}
			if last >= 0 && *a.Price.Value > last {
				t.Fatalf("price %v after %v", *a.Price.Value, last)
			}
			last = *a.Price.Value
		}
	})

	t.Run("live categories match the snapshot shape", func(t *testing.T) {
		res, err := c.Categories(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		if res.Source != "live" || len(res.Categories) < 10 || res.Warning != "" {
			t.Fatalf("source=%s n=%d warning=%q", res.Source, len(res.Categories), res.Warning)
		}
	})
}
