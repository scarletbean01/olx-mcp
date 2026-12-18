package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func f(v float64) *float64 { return &v }

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "sub", "state.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestWatchCRUD(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	if err := s.AddWatch(ctx, "laptops", `{"query":"laptop"}`, 50); err != nil {
		t.Fatal(err)
	}
	w, err := s.GetWatch(ctx, "laptops")
	if err != nil || w.FiltersJSON != `{"query":"laptop"}` || w.MaxAds != 50 || !w.LastCheck.IsZero() {
		t.Fatalf("%+v %v", w, err)
	}
	list, _ := s.ListWatches(ctx)
	if len(list) != 1 {
		t.Fatalf("list=%v", list)
	}
	if err := s.RemoveWatch(ctx, "laptops"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetWatch(ctx, "laptops"); !errors.Is(err, ErrNoSuchWatch) {
		t.Fatalf("err=%v", err)
	}
	if err := s.RemoveWatch(ctx, "laptops"); !errors.Is(err, ErrNoSuchWatch) {
		t.Fatalf("removing twice: err=%v", err)
	}
}

func TestObserveReportsNewOnlyOnce(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	_ = s.AddWatch(ctx, "w", `{}`, 50)

	d, err := s.Observe(ctx, "w", []Observed{{1, f(100)}, {2, f(200)}})
	if err != nil || !d.FirstRun || !reflect.DeepEqual(d.New, []int64{1, 2}) {
		t.Fatalf("first run: %+v %v", d, err)
	}
	d, _ = s.Observe(ctx, "w", []Observed{{3, nil}, {2, f(200)}, {1, f(100)}})
	if d.FirstRun || !reflect.DeepEqual(d.New, []int64{3}) || len(d.Drops) != 0 {
		t.Fatalf("second run: %+v", d)
	}
	d, _ = s.Observe(ctx, "w", []Observed{{3, nil}, {2, f(200)}})
	if len(d.New) != 0 {
		t.Fatalf("nothing new expected: %+v", d)
	}
}

func TestObservePriceDropReportedOnce(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	_ = s.AddWatch(ctx, "w", `{}`, 50)
	_, _ = s.Observe(ctx, "w", []Observed{{1, f(1000)}, {2, f(500)}, {3, nil}})

	d, _ := s.Observe(ctx, "w", []Observed{{1, f(800)}, {2, f(600)}, {3, f(10)}})
	if !reflect.DeepEqual(d.Drops, []PriceDrop{{ID: 1, Old: 1000, New: 800}}) {
		t.Fatalf("drops=%+v (increases and nil->price are not drops)", d.Drops)
	}
	d, _ = s.Observe(ctx, "w", []Observed{{1, f(800)}})
	if len(d.Drops) != 0 {
		t.Fatalf("a drop must be reported once, got %+v", d.Drops)
	}
}

func TestSeenStateIsPerWatch(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	_ = s.AddWatch(ctx, "a", `{}`, 50)
	_ = s.AddWatch(ctx, "b", `{}`, 50)
	_, _ = s.Observe(ctx, "a", []Observed{{1, nil}})
	d, _ := s.Observe(ctx, "b", []Observed{{1, nil}})
	if !reflect.DeepEqual(d.New, []int64{1}) {
		t.Fatalf("watch b must see ad 1 as new: %+v", d)
	}
}

func TestReaddingWatchResetsBaseline(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	_ = s.AddWatch(ctx, "w", `{"query":"a"}`, 50)
	_, _ = s.Observe(ctx, "w", []Observed{{1, nil}})
	_ = s.AddWatch(ctx, "w", `{"query":"b"}`, 50)
	d, _ := s.Observe(ctx, "w", []Observed{{1, nil}})
	if !d.FirstRun || len(d.New) != 1 {
		t.Fatalf("changed filters must start a new baseline: %+v", d)
	}
}

func TestObserveUnknownWatchAndPruning(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	if _, err := s.Observe(ctx, "ghost", nil); !errors.Is(err, ErrNoSuchWatch) {
		t.Fatalf("err=%v", err)
	}
	_ = s.AddWatch(ctx, "w", `{}`, 50)
	_, _ = s.Observe(ctx, "w", []Observed{{1, nil}})
	// 100 days later the old ad is forgotten, so it counts as new again
	s.now = func() time.Time { return time.Now().Add(100 * 24 * time.Hour) }
	_, _ = s.Observe(ctx, "w", []Observed{{2, nil}}) // prunes ad 1
	d, _ := s.Observe(ctx, "w", []Observed{{1, nil}, {2, nil}})
	if len(d.New) != 1 || d.New[0] != 1 {
		t.Fatalf("pruned ad should be new again: %+v", d)
	}
}

func TestPersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.sqlite3")
	s, _ := Open(path)
	_ = s.AddWatch(ctx, "w", `{}`, 50)
	_, _ = s.Observe(ctx, "w", []Observed{{1, nil}})
	s.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d, _ := s.Observe(ctx, "w", []Observed{{1, nil}})
	if d.FirstRun || len(d.New) != 0 {
		t.Fatalf("state lost across reopen: %+v", d)
	}
}
