// Package sqlstore implements store.Store on SQLite and Postgres with one set
// of SQL statements and a small dialect layer.
//
// SQLite is the default: one process and one file, with nothing else to set
// up. Postgres lets several identical replicas share one database; LISTEN and
// NOTIFY carry events between them.
package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers "pgx"
	_ "modernc.org/sqlite"             // registers "sqlite"

	"github.com/apology-is-policy/yap/store"
)

// Store is a store.Store backed by SQL.
type Store struct {
	db       *sql.DB
	postgres bool
	events   *notifier
	log      *slog.Logger
}

var _ store.Store = (*Store)(nil)

// Open opens the storage named by dsn: "sqlite:PATH" or a Postgres URL
// ("postgres://..." or "postgresql://..."). It creates or upgrades the schema.
func Open(ctx context.Context, dsn string, log *slog.Logger) (*Store, error) {
	if log == nil {
		log = slog.Default()
	}
	var s *Store
	switch {
	case strings.HasPrefix(dsn, "sqlite:"):
		path := strings.TrimPrefix(dsn, "sqlite:")
		if path == "" || strings.Contains(path, "?") {
			return nil, fmt.Errorf("storage: want sqlite:PATH, got %q", dsn)
		}
		// BEGIN IMMEDIATE makes writers queue for the lock instead of failing
		// when a read transaction tries to become a write transaction.
		db, err := sql.Open("sqlite", "file:"+path+
			"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate")
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(4)
		s = &Store{db: db, log: log}
		s.events = newNotifier(nil)
	case strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(20)
		s = &Store{db: db, postgres: true, log: log}
		s.events = newNotifier(&pgListener{dsn: dsn, db: db, log: log})
	default:
		return nil, fmt.Errorf("storage: want sqlite:PATH or a postgres:// URL")
	}
	if err := s.db.PingContext(ctx); err != nil {
		s.db.Close()
		return nil, fmt.Errorf("storage: %w", err)
	}
	if err := s.migrate(ctx); err != nil {
		s.db.Close()
		return nil, fmt.Errorf("storage: %w", err)
	}
	s.events.start()
	return s, nil
}

// Close implements store.Store.
func (s *Store) Close() error {
	s.events.stop()
	return s.db.Close()
}

// Events implements store.Store.
func (s *Store) Events() store.Notifier { return s.events }

// q rewrites ? placeholders for Postgres. The statements in this package
// never contain ? inside string literals.
func (s *Store) q(query string) string {
	if !s.postgres {
		return query
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteByte(query[i])
	}
	return b.String()
}

// querier is what *sql.DB and *sql.Tx have in common.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// tx runs fn in a transaction. Events queued with emit are sent when the
// transaction commits.
func (s *Store) tx(ctx context.Context, fn func(t *txn) error) error {
	sqlTx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	t := &txn{s: s, tx: sqlTx}
	if err := fn(t); err != nil {
		sqlTx.Rollback()
		return err
	}
	if s.postgres {
		// NOTIFY inside the transaction is delivered when it commits.
		for _, ev := range t.events {
			if _, err := sqlTx.ExecContext(ctx, "SELECT pg_notify('yap', $1)", encodeEvent(ev)); err != nil {
				sqlTx.Rollback()
				return err
			}
		}
	}
	if err := sqlTx.Commit(); err != nil {
		return err
	}
	if !s.postgres {
		for _, ev := range t.events {
			s.events.local(ev)
		}
	}
	return nil
}

type txn struct {
	s      *Store
	tx     *sql.Tx
	events []store.Event
}

func (t *txn) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(ctx, t.s.q(query), args...)
}

func (t *txn) query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return t.tx.QueryContext(ctx, t.s.q(query), args...)
}

func (t *txn) row(ctx context.Context, query string, args ...any) *sql.Row {
	return t.tx.QueryRowContext(ctx, t.s.q(query), args...)
}

func (t *txn) emit(ev store.Event) { t.events = append(t.events, ev) }

func (s *Store) query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return s.db.QueryContext(ctx, s.q(query), args...)
}

func (s *Store) row(ctx context.Context, query string, args ...any) *sql.Row {
	return s.db.QueryRowContext(ctx, s.q(query), args...)
}

func (s *Store) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return s.db.ExecContext(ctx, s.q(query), args...)
}

func ms(t time.Time) int64 { return t.UnixMilli() }

func fromMS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v).UTC()
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrNotFound
	}
	return err
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
