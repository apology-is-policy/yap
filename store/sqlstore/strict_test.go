package sqlstore_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/apology-is-policy/yap/store"
	"github.com/apology-is-policy/yap/store/sqlstore"
	"github.com/apology-is-policy/yap/store/storetest"
)

// A strict connection allows less than any database that sqlstore supports,
// so that the suite fails if sqlstore comes to depend on more:
//
//   - RowsAffected fails. Some databases count the rows of a whole
//     transaction, not of one statement.
//   - Statements with ALTER TABLE, ON CONFLICT, RETURNING, FOR UPDATE and similar
//     extensions fail. Some databases lack them, or drop an ON CONFLICT DO
//     NOTHING at COMMIT.
//   - Prepared statements fail: sqlstore runs none, so every statement
//     passes through the checks above.
//
// With an isolation level, every transaction runs at that level.
var unsupported = regexp.MustCompile(`(?i)\bALTER\s+TABLE\b|\bON\s+CONFLICT\b|\bRETURNING\b|\bFOR\s+(UPDATE|SHARE|NO\s+KEY|KEY)\b|` +
	`\bINSERT\s+OR\b|\bREPLACE\s+INTO\b|\bON\s+DUPLICATE\b|\bMERGE\b|\bUPSERT\b|_advisory_|\bchanges\s*\(|\blast_insert_rowid\b|\blastval\b`)

var errNoCounts = errors.New("strict: row counts are not available")

// strictDB opens dsn with the driver registered as driverName, through strict
// connections.
func strictDB(driverName, dsn string, isolation sql.IsolationLevel) (*sql.DB, error) {
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	drv := db.Driver()
	db.Close()
	return sql.OpenDB(strictConnector{drv, dsn, isolation}), nil
}

type strictConnector struct {
	drv       driver.Driver
	dsn       string
	isolation sql.IsolationLevel
}

func (c strictConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &strictConn{base: conn, isolation: c.isolation}, nil
}

func (c strictConnector) Driver() driver.Driver { return c.drv }

type strictConn struct {
	base      driver.Conn
	isolation sql.IsolationLevel
}

func check(query string) error {
	if m := unsupported.FindString(query); m != "" {
		return fmt.Errorf("strict: %q is not available: %s", m, strings.Join(strings.Fields(query), " "))
	}
	return nil
}

func (c *strictConn) Prepare(query string) (driver.Stmt, error) {
	return nil, fmt.Errorf("strict: a prepared statement: %s", query)
}

func (c *strictConn) Close() error { return c.base.Close() }

func (c *strictConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *strictConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.isolation != sql.LevelDefault && opts.Isolation == driver.IsolationLevel(sql.LevelDefault) {
		opts.Isolation = driver.IsolationLevel(c.isolation)
	}
	b, ok := c.base.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("strict: the driver has no BeginTx")
	}
	return b.BeginTx(ctx, opts)
}

func (c *strictConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := check(query); err != nil {
		return nil, err
	}
	e, ok := c.base.(driver.ExecerContext)
	if !ok {
		return nil, errors.New("strict: the driver has no ExecContext")
	}
	if _, err := e.ExecContext(ctx, query, args); err != nil {
		return nil, err
	}
	return noCounts{}, nil
}

func (c *strictConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := check(query); err != nil {
		return nil, err
	}
	q, ok := c.base.(driver.QueryerContext)
	if !ok {
		return nil, errors.New("strict: the driver has no QueryContext")
	}
	return q.QueryContext(ctx, query, args)
}

func (c *strictConn) Ping(ctx context.Context) error {
	if p, ok := c.base.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *strictConn) ResetSession(ctx context.Context) error {
	if r, ok := c.base.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *strictConn) IsValid() bool {
	if v, ok := c.base.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *strictConn) CheckNamedValue(nv *driver.NamedValue) error {
	if ch, ok := c.base.(driver.NamedValueChecker); ok {
		return ch.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

type noCounts struct{}

func (noCounts) LastInsertId() (int64, error) { return 0, errNoCounts }
func (noCounts) RowsAffected() (int64, error) { return 0, errNoCounts }

// The strict connection refuses what it should, and runs the rest.
func TestStrictConn(t *testing.T) {
	db, err := strictDB("sqlite", sqlstore.SQLiteDSN(filepath.Join(t.TempDir(), "x.db")), sql.LevelDefault)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, "CREATE TABLE t (k TEXT PRIMARY KEY, v INTEGER)"); err != nil {
		t.Fatal(err)
	}
	r, err := db.ExecContext(ctx, "INSERT INTO t (k, v) VALUES ('a', 1)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.RowsAffected(); !errors.Is(err, errNoCounts) {
		t.Fatalf("RowsAffected: %v", err)
	}
	for _, q := range []string{
		"INSERT INTO t (k, v) VALUES ('a', 2) ON CONFLICT (k) DO NOTHING",
		"INSERT INTO t (k, v) VALUES ('b', 2)\n\t\ton conflict (k) do nothing",
		"UPDATE t SET v = 3 WHERE k = 'a' RETURNING v",
		"SELECT v FROM t WHERE k = 'a' FOR UPDATE",
		"INSERT OR IGNORE INTO t (k, v) VALUES ('a', 4)",
		"SELECT changes()",
	} {
		if _, err := db.ExecContext(ctx, q); err == nil || !strings.HasPrefix(err.Error(), "strict: ") {
			t.Errorf("%s: %v", q, err)
		}
	}
	if _, err := db.PrepareContext(ctx, "SELECT 1"); err == nil {
		t.Error("a prepared statement ran")
	}
	var v int
	if err := db.QueryRowContext(ctx, "SELECT v FROM t WHERE k = 'a'").Scan(&v); err != nil || v != 1 {
		t.Fatalf("the refused statements changed the row: %d %v", v, err)
	}
}

func openStrict(t *testing.T, path string) store.Store {
	db, err := strictDB("sqlite", sqlstore.SQLiteDSN(path), sql.LevelDefault)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(4)
	s, err := sqlstore.New(t.Context(), db, shared(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// The suite on SQLite through strict connections, with replicas.
func TestSQLiteStrict(t *testing.T) {
	var mu sync.Mutex
	paths := map[store.Store]string{}
	storetest.Run(t, storetest.Factory{
		New: func(t *testing.T) store.Store {
			path := filepath.Join(t.TempDir(), "yap.db")
			s := openStrict(t, path)
			mu.Lock()
			paths[s] = path
			mu.Unlock()
			return s
		},
		Replica: func(t *testing.T, s store.Store) store.Store {
			mu.Lock()
			path := paths[s]
			mu.Unlock()
			return openStrict(t, path)
		},
	})
}
