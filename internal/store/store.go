// Package store persists saved watches and, per watch, which ads were already
// reported. Seen-state is per watch on purpose: an ad that appeared in a plain
// search must still be "new" the first time a watch sees it.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver: keeps the binary static and cgo-free
)

const schema = `
CREATE TABLE IF NOT EXISTS watches (
	name         TEXT PRIMARY KEY,
	filters_json TEXT NOT NULL,
	max_ads      INTEGER NOT NULL DEFAULT 50,
	created      INTEGER NOT NULL,
	last_check   INTEGER
);
CREATE TABLE IF NOT EXISTS seen (
	watch      TEXT NOT NULL,
	ad_id      INTEGER NOT NULL,
	price      REAL,
	first_seen INTEGER NOT NULL,
	last_seen  INTEGER NOT NULL,
	PRIMARY KEY (watch, ad_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS seen_last_seen ON seen(last_seen);
`

// pruneAfter forgets ads a watch has not seen for this long.
const pruneAfter = 90 * 24 * time.Hour

var ErrNoSuchWatch = errors.New("no such watch")

type Store struct {
	db  *sql.DB
	now func() time.Time
}

// DefaultPath is $OLX_MCP_DB, else $XDG_DATA_HOME/olx-mcp/state.sqlite3.
func DefaultPath() string {
	if p := os.Getenv("OLX_MCP_DB"); p != "" {
		return p
	}
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "olx-mcp.sqlite3"
		}
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(base, "olx-mcp", "state.sqlite3")
}

// Open opens (creating if needed) the database. Several MCP clients may spawn
// several server processes against one file, hence WAL and a busy timeout.
func Open(path string) (*Store, error) {
	dsn := path
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
		dsn = "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; also makes :memory: coherent
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialising schema: %w", err)
	}
	return &Store{db: db, now: time.Now}, nil
}

func (s *Store) Close() error { return s.db.Close() }

type Watch struct {
	Name        string
	FiltersJSON string
	MaxAds      int
	Created     time.Time
	LastCheck   time.Time // zero if never checked
}

func (s *Store) AddWatch(ctx context.Context, name, filtersJSON string, maxAds int) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO watches(name, filters_json, max_ads, created) VALUES(?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET filters_json=excluded.filters_json, max_ads=excluded.max_ads, last_check=NULL`,
		name, filtersJSON, maxAds, s.now().Unix())
	if err != nil {
		return err
	}
	// changed filters mean a different result set: start from a clean baseline
	_, err = s.db.ExecContext(ctx, `DELETE FROM seen WHERE watch=?`, name)
	return err
}

func scanWatch(sc interface{ Scan(...any) error }) (Watch, error) {
	var (
		w       Watch
		created int64
		last    sql.NullInt64
	)
	if err := sc.Scan(&w.Name, &w.FiltersJSON, &w.MaxAds, &created, &last); err != nil {
		return Watch{}, err
	}
	w.Created = time.Unix(created, 0)
	if last.Valid {
		w.LastCheck = time.Unix(last.Int64, 0)
	}
	return w, nil
}

const watchCols = `name, filters_json, max_ads, created, last_check`

func (s *Store) GetWatch(ctx context.Context, name string) (Watch, error) {
	w, err := scanWatch(s.db.QueryRowContext(ctx, `SELECT `+watchCols+` FROM watches WHERE name=?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Watch{}, fmt.Errorf("%w %q", ErrNoSuchWatch, name)
	}
	return w, err
}

func (s *Store) ListWatches(ctx context.Context) ([]Watch, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+watchCols+` FROM watches ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Watch
	for rows.Next() {
		w, err := scanWatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) RemoveWatch(ctx context.Context, name string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM watches WHERE name=?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w %q", ErrNoSuchWatch, name)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM seen WHERE watch=?`, name); err != nil {
		return err
	}
	return tx.Commit()
}

// Observed is one ad from a watch run. Price is nil when it has no numeric price.
type Observed struct {
	ID    int64
	Price *float64
}

type PriceDrop struct {
	ID       int64
	Old, New float64
}

// Diff is what changed since the previous run of a watch.
type Diff struct {
	FirstRun bool
	New      []int64 // ids never reported before, in input order
	Drops    []PriceDrop
}

// Observe records one run of a watch atomically and returns what is new or
// cheaper than last time.
func (s *Store) Observe(ctx context.Context, watch string, obs []Observed) (Diff, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Diff{}, err
	}
	defer tx.Rollback()

	var last sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT last_check FROM watches WHERE name=?`, watch).Scan(&last); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Diff{}, fmt.Errorf("%w %q", ErrNoSuchWatch, watch)
		}
		return Diff{}, err
	}
	now := s.now().Unix()
	diff := Diff{FirstRun: !last.Valid}

	for _, o := range obs {
		var oldPrice sql.NullFloat64
		err := tx.QueryRowContext(ctx, `SELECT price FROM seen WHERE watch=? AND ad_id=?`, watch, o.ID).Scan(&oldPrice)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO seen(watch, ad_id, price, first_seen, last_seen) VALUES(?,?,?,?,?)`,
				watch, o.ID, nullPrice(o.Price), now, now); err != nil {
				return Diff{}, err
			}
			diff.New = append(diff.New, o.ID)
		case err != nil:
			return Diff{}, err
		default:
			if oldPrice.Valid && o.Price != nil && *o.Price < oldPrice.Float64 {
				diff.Drops = append(diff.Drops, PriceDrop{ID: o.ID, Old: oldPrice.Float64, New: *o.Price})
			}
			if _, err := tx.ExecContext(ctx, `UPDATE seen SET price=?, last_seen=? WHERE watch=? AND ad_id=?`,
				nullPrice(o.Price), now, watch, o.ID); err != nil {
				return Diff{}, err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE watches SET last_check=? WHERE name=?`, now, watch); err != nil {
		return Diff{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM seen WHERE watch=? AND last_seen<?`,
		watch, s.now().Add(-pruneAfter).Unix()); err != nil {
		return Diff{}, err
	}
	return diff, tx.Commit()
}

func nullPrice(p *float64) sql.NullFloat64 {
	if p == nil {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{Float64: *p, Valid: true}
}
