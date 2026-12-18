// Package store persists saved watches and, per watch, which ads were already
// reported. Seen-state is per watch on purpose: an ad that appeared in a plain
// search must still be "new" the first time a watch sees it.
//
// A watch carries a revision token that changes whenever its definition is
// replaced and whenever a check commits. A check reads the token before it
// fetches and must present it to Observe; if anything changed in between (a
// replacement, a delete-and-recreate, another check) the commit is refused.
// That makes "sample OLX, then record" safe against concurrent tool calls and
// against several server processes sharing one database file.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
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
	last_check   INTEGER,
	rev          TEXT NOT NULL DEFAULT ''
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

// schemaVersion is stored in PRAGMA user_version. 1 = first release (no rev column).
const schemaVersion = 2

// pruneAfter forgets ads a watch has not seen for this long.
const pruneAfter = 90 * 24 * time.Hour

var (
	ErrNoSuchWatch = errors.New("no such watch")
	// ErrWatchChanged means the watch was replaced, removed and recreated, or
	// checked by someone else after this check read it; nothing was recorded.
	ErrWatchChanged = errors.New("watch changed while it was being checked; nothing was recorded, run the check again")
)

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

// dsn builds a SQLite file: URI. The path is escaped, so '?', '#' and '%' in a
// directory name stay part of the path instead of starting the query string.
// Transactions are IMMEDIATE so two processes serialise on the write lock (and
// wait on busy_timeout) instead of failing when a read upgrades to a write.
func dsn(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	return u.String() + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate", nil
}

// Open opens (creating and migrating if needed) the database. Several MCP
// clients may spawn several server processes against one file, hence WAL.
func Open(path string) (*Store, error) {
	connStr := path
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
		var err error
		if connStr, err = dsn(path); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", connStr)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; also makes :memory: coherent
	if err := initSchema(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialising schema: %w", err)
	}
	return &Store{db: db, now: time.Now}, nil
}

func initSchema(db *sql.DB) error {
	if _, err := db.Exec(schema); err != nil {
		return err
	}
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v >= schemaVersion {
		return nil
	}
	// v1 databases have a watches table without rev.
	has, err := hasColumn(db, "watches", "rev")
	if err != nil {
		return err
	}
	if !has {
		if _, err := db.Exec(`ALTER TABLE watches ADD COLUMN rev TEXT NOT NULL DEFAULT ''`); err != nil {
			// another process may have migrated between our check and the ALTER
			if again, cerr := hasColumn(db, "watches", "rev"); cerr != nil || !again {
				return err
			}
		}
	}
	_, err = db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion))
	return err
}

func hasColumn(db *sql.DB, table, column string) (bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *Store) Close() error { return s.db.Close() }

// newRev returns a fresh random revision token. Random, not a counter: a counter
// restarts when a watch is deleted and recreated, which would let an old check
// match the new watch.
func newRev() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // the system CSPRNG failing is not recoverable
	}
	return hex.EncodeToString(b[:])
}

type Watch struct {
	Name        string
	FiltersJSON string
	MaxAds      int
	Created     time.Time
	LastCheck   time.Time // zero if never checked
	Rev         string    // pass to Observe
}

// AddWatch creates a watch or replaces its definition, in one transaction.
// Re-adding an identical definition changes nothing and keeps the baseline
// (changed=false). A different definition clears the baseline and the
// remembered ads and gets a new revision (changed=true), which also invalidates
// any check still in flight for the old one.
func (s *Store) AddWatch(ctx context.Context, name, filtersJSON string, maxAds int) (changed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var curFilters string
	var curMax int
	err = tx.QueryRowContext(ctx, `SELECT filters_json, max_ads FROM watches WHERE name=?`, name).Scan(&curFilters, &curMax)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx, `INSERT INTO watches(name, filters_json, max_ads, created, rev) VALUES(?,?,?,?,?)`,
			name, filtersJSON, maxAds, s.now().Unix(), newRev())
	case err != nil:
		return false, err
	case curFilters == filtersJSON && curMax == maxAds:
		return false, tx.Commit()
	default:
		if _, err = tx.ExecContext(ctx, `UPDATE watches SET filters_json=?, max_ads=?, last_check=NULL, rev=? WHERE name=?`,
			filtersJSON, maxAds, newRev(), name); err == nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM seen WHERE watch=?`, name)
		}
	}
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func scanWatch(sc interface{ Scan(...any) error }) (Watch, error) {
	var (
		w       Watch
		created int64
		last    sql.NullInt64
	)
	if err := sc.Scan(&w.Name, &w.FiltersJSON, &w.MaxAds, &created, &last, &w.Rev); err != nil {
		return Watch{}, err
	}
	w.Created = time.Unix(created, 0)
	if last.Valid {
		w.LastCheck = time.Unix(last.Int64, 0)
	}
	return w, nil
}

const watchCols = `name, filters_json, max_ads, created, last_check, rev`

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
// cheaper than last time. rev must be the Rev the caller read BEFORE fetching
// the ads; otherwise nothing is recorded and ErrWatchChanged is returned.
// Callers must only pass complete, current observations.
func (s *Store) Observe(ctx context.Context, watch, rev string, obs []Observed) (Diff, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Diff{}, err
	}
	defer tx.Rollback()

	var (
		last   sql.NullInt64
		curRev string
	)
	if err := tx.QueryRowContext(ctx, `SELECT last_check, rev FROM watches WHERE name=?`, watch).Scan(&last, &curRev); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Diff{}, fmt.Errorf("%w %q", ErrNoSuchWatch, watch)
		}
		return Diff{}, err
	}
	if curRev != rev {
		return Diff{}, ErrWatchChanged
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
	if _, err := tx.ExecContext(ctx, `UPDATE watches SET last_check=?, rev=? WHERE name=?`, now, newRev(), watch); err != nil {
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
