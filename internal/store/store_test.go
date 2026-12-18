package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func f(v float64) *float64 { return &v }

// add creates or replaces a watch, failing the test on error.
func add(t *testing.T, s *Store, ctx context.Context, name, filters string, maxAds int) {
	t.Helper()
	if _, err := s.AddWatch(ctx, name, filters, maxAds); err != nil {
		t.Fatal(err)
	}
}

// observe reads the watch's current revision and commits in one step. Single-connection
// tests have no race to guard against; the concurrent ones below pass revisions explicitly.
func observe(ctx context.Context, s *Store, name string, obs []Observed) (Diff, error) {
	w, err := s.GetWatch(ctx, name)
	if err != nil {
		return Diff{}, err
	}
	return s.Observe(ctx, name, w.Rev, obs)
}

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
	if _, err := s.AddWatch(ctx, "laptops", `{"query":"laptop"}`, 50); err != nil {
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
	add(t, s, ctx, "w", `{}`, 50)

	d, err := observe(ctx, s, "w", []Observed{{1, f(100)}, {2, f(200)}})
	if err != nil || !d.FirstRun || !reflect.DeepEqual(d.New, []int64{1, 2}) {
		t.Fatalf("first run: %+v %v", d, err)
	}
	d, _ = observe(ctx, s, "w", []Observed{{3, nil}, {2, f(200)}, {1, f(100)}})
	if d.FirstRun || !reflect.DeepEqual(d.New, []int64{3}) || len(d.Drops) != 0 {
		t.Fatalf("second run: %+v", d)
	}
	d, _ = observe(ctx, s, "w", []Observed{{3, nil}, {2, f(200)}})
	if len(d.New) != 0 {
		t.Fatalf("nothing new expected: %+v", d)
	}
}

func TestObservePriceDropReportedOnce(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	add(t, s, ctx, "w", `{}`, 50)
	_, _ = observe(ctx, s, "w", []Observed{{1, f(1000)}, {2, f(500)}, {3, nil}})

	d, _ := observe(ctx, s, "w", []Observed{{1, f(800)}, {2, f(600)}, {3, f(10)}})
	if !reflect.DeepEqual(d.Drops, []PriceDrop{{ID: 1, Old: 1000, New: 800}}) {
		t.Fatalf("drops=%+v (increases and nil->price are not drops)", d.Drops)
	}
	d, _ = observe(ctx, s, "w", []Observed{{1, f(800)}})
	if len(d.Drops) != 0 {
		t.Fatalf("a drop must be reported once, got %+v", d.Drops)
	}
}

func TestSeenStateIsPerWatch(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	add(t, s, ctx, "a", `{}`, 50)
	add(t, s, ctx, "b", `{}`, 50)
	_, _ = observe(ctx, s, "a", []Observed{{1, nil}})
	d, _ := observe(ctx, s, "b", []Observed{{1, nil}})
	if !reflect.DeepEqual(d.New, []int64{1}) {
		t.Fatalf("watch b must see ad 1 as new: %+v", d)
	}
}

func TestReaddingWatchResetsBaseline(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	add(t, s, ctx, "w", `{"query":"a"}`, 50)
	_, _ = observe(ctx, s, "w", []Observed{{1, nil}})
	add(t, s, ctx, "w", `{"query":"b"}`, 50)
	d, _ := observe(ctx, s, "w", []Observed{{1, nil}})
	if !d.FirstRun || len(d.New) != 1 {
		t.Fatalf("changed filters must start a new baseline: %+v", d)
	}
}

func TestObserveUnknownWatchAndPruning(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	if _, err := observe(ctx, s, "ghost", nil); !errors.Is(err, ErrNoSuchWatch) {
		t.Fatalf("err=%v", err)
	}
	add(t, s, ctx, "w", `{}`, 50)
	_, _ = observe(ctx, s, "w", []Observed{{1, nil}})
	// 100 days later the old ad is forgotten, so it counts as new again
	s.now = func() time.Time { return time.Now().Add(100 * 24 * time.Hour) }
	_, _ = observe(ctx, s, "w", []Observed{{2, nil}}) // prunes ad 1
	d, _ := observe(ctx, s, "w", []Observed{{1, nil}, {2, nil}})
	if len(d.New) != 1 || d.New[0] != 1 {
		t.Fatalf("pruned ad should be new again: %+v", d)
	}
}

func TestPersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.sqlite3")
	s, _ := Open(path)
	add(t, s, ctx, "w", `{}`, 50)
	_, _ = observe(ctx, s, "w", []Observed{{1, nil}})
	s.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d, _ := observe(ctx, s, "w", []Observed{{1, nil}})
	if d.FirstRun || len(d.New) != 0 {
		t.Fatalf("state lost across reopen: %+v", d)
	}
}

// ---- review regressions: concurrent replacement, revisions, migration, URI ----------

func openAt(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// Two connections to one file, as with two MCP server processes.
func twoStores(t *testing.T) (*Store, *Store) {
	path := filepath.Join(t.TempDir(), "state.sqlite3")
	return openAt(t, path), openAt(t, path)
}

func TestReplacingAWatchInvalidatesAnInFlightCheck(t *testing.T) {
	ctx := context.Background()
	s1, s2 := twoStores(t)
	if _, err := s1.AddWatch(ctx, "w", `{"query":"old"}`, 50); err != nil {
		t.Fatal(err)
	}
	inFlight, _ := s1.GetWatch(ctx, "w") // a check samples OLX using the OLD filters...

	changed, err := s2.AddWatch(ctx, "w", `{"query":"new"}`, 50) // ...while the watch is replaced
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if _, err := s1.Observe(ctx, "w", inFlight.Rev, []Observed{{1, nil}}); !errors.Is(err, ErrWatchChanged) {
		t.Fatalf("err=%v: results of the old filters must not be committed to the replacement", err)
	}
	// the replacement is untouched: it still has no baseline
	fresh, _ := s2.GetWatch(ctx, "w")
	d, err := s2.Observe(ctx, "w", fresh.Rev, []Observed{{2, nil}})
	if err != nil || !d.FirstRun || len(d.New) != 1 || d.New[0] != 2 {
		t.Fatalf("diff=%+v err=%v: the stale commit leaked into the new baseline", d, err)
	}
}

func TestDeleteAndRecreateWithSameFiltersStillInvalidatesTheCheck(t *testing.T) {
	ctx := context.Background()
	s1, s2 := twoStores(t)
	_, _ = s1.AddWatch(ctx, "w", `{"query":"q"}`, 50)
	inFlight, _ := s1.GetWatch(ctx, "w")
	if err := s2.RemoveWatch(ctx, "w"); err != nil {
		t.Fatal(err)
	}
	_, _ = s2.AddWatch(ctx, "w", `{"query":"q"}`, 50) // identical definition, but a different watch
	if _, err := s1.Observe(ctx, "w", inFlight.Rev, nil); !errors.Is(err, ErrWatchChanged) {
		t.Fatalf("err=%v: a recreated watch must not accept the old watch's revision", err)
	}
}

func TestOverlappingChecksCannotBothCommit(t *testing.T) {
	ctx := context.Background()
	s1, s2 := twoStores(t)
	_, _ = s1.AddWatch(ctx, "w", `{}`, 50)
	a, _ := s1.GetWatch(ctx, "w")
	b, _ := s2.GetWatch(ctx, "w") // both sampled OLX at the same revision
	if _, err := s1.Observe(ctx, "w", a.Rev, []Observed{{1, nil}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Observe(ctx, "w", b.Rev, []Observed{{2, nil}}); !errors.Is(err, ErrWatchChanged) {
		t.Fatalf("err=%v: the second overlapping check sampled before the first committed", err)
	}
}

func TestExactlyOneOfManyRacingChecksWins(t *testing.T) {
	ctx := context.Background()
	s1, s2 := twoStores(t)
	_, _ = s1.AddWatch(ctx, "w", `{}`, 50)
	w, _ := s1.GetWatch(ctx, "w")
	var wins, changed, other atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := s1
			if i%2 == 1 {
				s = s2
			}
			_, err := s.Observe(ctx, "w", w.Rev, []Observed{{int64(i), nil}})
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, ErrWatchChanged):
				changed.Add(1)
			default:
				other.Add(1)
				t.Errorf("unexpected error (lock contention must be absorbed, not surfaced): %v", err)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 || changed.Load() != 7 {
		t.Fatalf("wins=%d changed=%d other=%d, want exactly one winner", wins.Load(), changed.Load(), other.Load())
	}
}

func TestReaddingAnIdenticalWatchKeepsItsBaseline(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	_, _ = s.AddWatch(ctx, "w", `{"query":"q"}`, 50)
	w, _ := s.GetWatch(ctx, "w")
	_, _ = s.Observe(ctx, "w", w.Rev, []Observed{{1, f(100)}})

	changed, err := s.AddWatch(ctx, "w", `{"query":"q"}`, 50)
	if err != nil || changed {
		t.Fatalf("changed=%v err=%v: an identical definition is a no-op", changed, err)
	}
	w, _ = s.GetWatch(ctx, "w")
	d, _ := s.Observe(ctx, "w", w.Rev, []Observed{{1, f(100)}})
	if d.FirstRun || len(d.New) != 0 {
		t.Fatalf("baseline lost by an identical re-add: %+v", d)
	}
	if changed, _ = s.AddWatch(ctx, "w", `{"query":"q"}`, 20); !changed { // max_ads is part of the definition
		t.Fatal("a different window size is a different watch")
	}
}

func TestSuccessfulObservationChangesTheRevision(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	_, _ = s.AddWatch(ctx, "w", `{}`, 50)
	a, _ := s.GetWatch(ctx, "w")
	_, _ = s.Observe(ctx, "w", a.Rev, nil)
	b, _ := s.GetWatch(ctx, "w")
	if a.Rev == "" || b.Rev == "" || a.Rev == b.Rev {
		t.Fatalf("revisions %q -> %q must be non-empty and change on every commit", a.Rev, b.Rev)
	}
}

// A database created by the first release has no rev column; it must open and keep working.
func TestOpenMigratesADatabaseWithoutRevisions(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.sqlite3")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(`
		CREATE TABLE watches (name TEXT PRIMARY KEY, filters_json TEXT NOT NULL, max_ads INTEGER NOT NULL DEFAULT 50,
			created INTEGER NOT NULL, last_check INTEGER);
		CREATE TABLE seen (watch TEXT NOT NULL, ad_id INTEGER NOT NULL, price REAL, first_seen INTEGER NOT NULL,
			last_seen INTEGER NOT NULL, PRIMARY KEY (watch, ad_id)) WITHOUT ROWID;
		INSERT INTO watches(name, filters_json, max_ads, created, last_check) VALUES('legacy', '{"query":"x"}', 50, 1, 2);
		INSERT INTO seen VALUES('legacy', 7, 10.0, 1, 2);`)
	if err != nil {
		t.Fatal(err)
	}
	old.Close()

	s := openAt(t, path)
	w, err := s.GetWatch(ctx, "legacy")
	if err != nil || w.FiltersJSON != `{"query":"x"}` || w.LastCheck.IsZero() {
		t.Fatalf("watch=%+v err=%v", w, err)
	}
	d, err := s.Observe(ctx, "legacy", w.Rev, []Observed{{7, f(8)}, {8, nil}})
	if err != nil || d.FirstRun || len(d.New) != 1 || len(d.Drops) != 1 {
		t.Fatalf("legacy baseline must survive migration: %+v err=%v", d, err)
	}
	openAt(t, path) // opening twice must be harmless
}

func TestOpenEscapesReservedCharactersInThePath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a b?c#d%e&f=g")
	path := filepath.Join(dir, "state.sqlite3")
	s := openAt(t, path)
	if _, err := s.AddWatch(context.Background(), "w", `{}`, 50); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the database must live exactly at %q: %v", path, err)
	}
	entries, _ := os.ReadDir(filepath.Dir(dir))
	if len(entries) != 1 {
		t.Fatalf("reserved characters split the path and created stray entries: %v", entries)
	}
}
