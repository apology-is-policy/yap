// Package sqlstore implements store.Store on SQL databases, with one set of
// statements and a small [Dialect] for what differs between them.
//
// SQLite is the default: one process and one file, with nothing else to set
// up. Postgres lets several identical replicas share one database. A database
// of another kind needs a Dialect of its own, and [New].
//
// The statements are plain SQL: transactions; INSERT, and UPDATE and DELETE
// of rows named by their keys; joins, NOT EXISTS and LIMIT. They need no ON
// CONFLICT, RETURNING, SELECT ... FOR UPDATE, advisory locks or LastInsertId,
// never use the number of rows a statement changed, and need no LISTEN and
// NOTIFY: IDs come from counter rows, and events can travel through a table
// that every process polls.
//
// A transaction that decides what to write from what it reads works the same
// way on every database:
//
//   - First it writes back, unchanged, a row that it will decide from and
//     might not otherwise write. A database with locks then holds other
//     writers of that row until this transaction ends; one with optimistic
//     concurrency checks at COMMIT that no other transaction changed it.
//   - It reads, and decides in Go.
//   - It inserts a row that it found absent with a plain INSERT. If another
//     transaction inserted the same key first, the INSERT or the COMMIT
//     fails with a violated unique key, which the dialect reports as
//     retryable; running again, the transaction finds the row.
//   - It updates and deletes rows by their keys.
//
// Decisions from rows that a transaction only reads, such as the limits on
// wakes, can be off when transactions run at the same moment; the methods
// that make them say by how much.
package sqlstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	mrand "math/rand/v2"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers "pgx"
	_ "modernc.org/sqlite"             // registers "sqlite"

	"github.com/apology-is-policy/yap/store"
)

// Dialect describes a database to sqlstore.
type Dialect struct {
	// Name names the database in messages.
	Name string
	// Placeholder returns the placeholder of the n-th parameter, counting
	// from 1, such as "$1". Without it, parameters are "?".
	Placeholder func(n int) string
	// Key, Text and Int are the column types of the schema. Key is text in
	// keys and indexes, never longer than 200 bytes; an index holds at most
	// two Key columns and one Int. Text is text of any length, never
	// indexed; Int is a 64-bit integer.
	Key, Text, Int string
	// DDLInTransaction says that a schema statement may share a transaction
	// with other statements. Without it, each schema statement runs on its
	// own, and sqlstore records its progress after it.
	DDLInTransaction bool
	// AlreadyExists optionally recognizes the driver's duplicate table or
	// index error. For nontransactional DDL this allows a restart after a
	// CREATE succeeded but its progress record was interrupted. Only use
	// with a schema managed exclusively by sqlstore.
	AlreadyExists func(error) bool
	// Retryable reports whether an error means that the transaction lost a
	// conflict with another one and should run again from the start. Such
	// errors may come from any statement or from COMMIT. A violated unique
	// key must count: sqlstore inserts rows that it found absent, and another
	// transaction may have inserted the same key first. A database with
	// optimistic concurrency also reports conflicting writes this way.
	Retryable func(error) bool

	// Events reach the other processes that serve Yap in one of three ways.
	//
	// With SingleProcess, only one process uses the database, and events
	// stay in that process.
	SingleProcess bool
	// With Notify and Listen, the database carries them. Every transaction
	// runs Notify once for each of its events, with the encoded event as
	// its one parameter. Listen connects, calls ready once it receives,
	// passes every payload it receives to deliver, and returns when the
	// connection ends; sqlstore connects again.
	Notify string
	Listen func(ctx context.Context, ready func(), deliver func(payload string)) error
	// Otherwise, every transaction writes its events to a table, and every
	// process reads the new ones every PollInterval: 200 ms if zero.
	PollInterval time.Duration
}

// SQLite is the dialect of SQLite, used by one process.
func SQLite() Dialect {
	return Dialect{
		Name: "sqlite", Key: "TEXT", Text: "TEXT", Int: "INTEGER",
		DDLInTransaction: true, SingleProcess: true,
		Retryable: func(err error) bool {
			// SQLITE_BUSY and SQLITE_LOCKED, when the busy timeout runs
			// out, and SQLITE_CONSTRAINT_PRIMARYKEY and _UNIQUE.
			var e interface{ Code() int }
			if !errors.As(err, &e) {
				return false
			}
			c := e.Code()
			return c&0xff == 5 || c&0xff == 6 || c == 1555 || c == 2067
		},
	}
}

// Store is a store.Store backed by SQL.
type Store struct {
	db         *sql.DB
	d          Dialect
	events     *notifier
	log        *slog.Logger
	appendTurn chan struct{}
	// testHook, if set, runs before every COMMIT; its error stands for
	// what COMMIT returns.
	testHook func(t *txn) error
}

var _ store.Store = (*Store)(nil)

// Open opens the storage named by dsn: "sqlite:PATH" or a Postgres URL
// ("postgres://..." or "postgresql://..."). It creates or upgrades the schema.
func Open(ctx context.Context, dsn string, log *slog.Logger) (*Store, error) {
	switch {
	case strings.HasPrefix(dsn, "sqlite:"):
		path := strings.TrimPrefix(dsn, "sqlite:")
		if path == "" || strings.Contains(path, "?") {
			return nil, fmt.Errorf("storage: want sqlite:PATH, got %q", dsn)
		}
		db, err := OpenSQLite(path)
		if err != nil {
			return nil, err
		}
		return New(ctx, db, SQLite(), log)
	case strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(20)
		return New(ctx, db, Postgres(dsn), log)
	}
	return nil, fmt.Errorf("storage: want sqlite:PATH or a postgres:// URL")
}

// OpenSQLite opens a SQLite database file the way Open does.
func OpenSQLite(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	return db, nil
}

func sqliteDSN(path string) string {
	// BEGIN IMMEDIATE makes writers queue for the lock instead of failing
	// when a read transaction tries to become a write transaction.
	return "file:" + path +
		"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate"
}

// New returns a store on db, which it then owns, and creates or upgrades the
// schema. Settings that every connection needs belong in db, for example
// through a driver.Connector.
func New(ctx context.Context, db *sql.DB, d Dialect, log *slog.Logger) (*Store, error) {
	if log == nil {
		log = slog.Default()
	}
	switch {
	case d.Key == "" || d.Text == "" || d.Int == "":
		db.Close()
		return nil, errors.New("storage: the dialect needs the types Key, Text and Int")
	case (d.Notify == "") != (d.Listen == nil):
		db.Close()
		return nil, errors.New("storage: the dialect needs both Notify and Listen, or neither")
	}
	if d.PollInterval <= 0 {
		d.PollInterval = 200 * time.Millisecond
	}
	s := &Store{db: db, d: d, log: log, appendTurn: make(chan struct{}, 1)}
	s.events = newNotifier(s)
	// Processes that start together on a new database get in each other's
	// way, even before the first transaction: while SQLite switches the file
	// to WAL, for example. What a transaction would retry, start retries too.
	if err := s.retry(ctx, func() error { return db.PingContext(ctx) }); err != nil {
		db.Close()
		return nil, fmt.Errorf("storage: connect: %w", err)
	}
	if err := s.retry(ctx, func() error { return s.migrate(ctx) }); err != nil {
		db.Close()
		return nil, fmt.Errorf("storage: %w", err)
	}
	if err := s.events.start(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("storage: %w", err)
	}
	return s, nil
}

// Close implements store.Store.
func (s *Store) Close() error {
	s.events.stop()
	return s.db.Close()
}

// Events implements store.Store.
func (s *Store) Events() store.Notifier { return s.events }

// q rewrites ? placeholders for the dialect. The statements in this package
// never contain ? inside string literals.
func (s *Store) q(query string) string {
	if s.d.Placeholder == nil {
		return query
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			n++
			b.WriteString(s.d.Placeholder(n))
			continue
		}
		b.WriteByte(query[i])
	}
	return b.String()
}

// querier runs a query in a transaction or outside one.
type querier interface {
	query(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// maxAttempts bounds how often a transaction runs again after conflicts.
const maxAttempts = 50

// tx runs fn in a transaction, and runs it again from the start while it
// loses conflicts with other transactions. fn must therefore set its results
// afresh on every run. Events queued with emit are sent when the transaction
// commits.
func (s *Store) tx(ctx context.Context, fn func(t *txn) error) error {
	return s.retry(ctx, func() error { return s.try(ctx, fn) })
}

// retry runs op again, with jittered backoff, while it fails with errors
// that mean it lost a conflict.
func (s *Store) retry(ctx context.Context, op func() error) error {
	for attempt := 1; ; attempt++ {
		err := op()
		if err == nil || attempt == maxAttempts || !s.retryable(err) {
			return err
		}
		wait := time.Duration(mrand.Int64N(int64(min(time.Millisecond<<min(attempt, 7), 50*time.Millisecond)))) + time.Millisecond
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
}

func (s *Store) retryable(err error) bool {
	for _, mine := range []error{errDuplicate, store.ErrNotFound, store.ErrExists, store.ErrTaken, store.ErrArchived,
		context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, mine) {
			return false
		}
	}
	return s.d.Retryable != nil && s.d.Retryable(err)
}

// try runs fn in one transaction. A statement that failed aborts the
// transaction even if fn went on: some databases report a successful COMMIT
// after a failed statement and write nothing.
func (s *Store) try(ctx context.Context, fn func(t *txn) error) error {
	sqlTx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	t := &txn{s: s, tx: sqlTx}
	err = fn(t)
	if err == nil {
		err = t.failed
	}
	if err == nil {
		err = s.events.write(ctx, t)
	}
	if err == nil && s.testHook != nil {
		err = s.testHook(t)
	}
	if err != nil {
		sqlTx.Rollback()
		return err
	}
	if err := sqlTx.Commit(); err != nil {
		return err
	}
	s.events.committed(t.events)
	return nil
}

type txn struct {
	s      *Store
	tx     *sql.Tx
	events []store.Event
	failed error // the first statement that failed
}

func (t *txn) fail(err error) {
	if err != nil && t.failed == nil && !errors.Is(err, sql.ErrNoRows) {
		t.failed = err
	}
}

func (t *txn) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	r, err := t.tx.ExecContext(ctx, t.s.q(query), args...)
	t.fail(err)
	return r, err
}

func (t *txn) query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	rows, err := t.tx.QueryContext(ctx, t.s.q(query), args...)
	t.fail(err)
	return rows, err
}

// row is a *sql.Row whose error, other than sql.ErrNoRows, fails the
// transaction.
type row struct {
	t *txn
	r *sql.Row
}

func (r row) Scan(dest ...any) error {
	err := r.r.Scan(dest...)
	r.t.fail(err)
	return err
}

func (t *txn) row(ctx context.Context, query string, args ...any) row {
	return row{t, t.tx.QueryRowContext(ctx, t.s.q(query), args...)}
}

func (t *txn) emit(ev store.Event) { t.events = append(t.events, ev) }

// nextID takes the next number of a counter: "conv", "msg" or "event".
// Numbers are taken in commit order, because transactions that take one wait
// for each other or conflict.
func (t *txn) nextID(ctx context.Context, counter string) (int64, error) {
	if _, err := t.exec(ctx, "UPDATE counters SET n = n + 1 WHERE k = ?", counter); err != nil {
		return 0, err
	}
	var id int64
	err := t.row(ctx, "SELECT n FROM counters WHERE k = ?", counter).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = fmt.Errorf("counter %q is missing", counter)
		t.fail(err)
	}
	return id, err
}

func (s *Store) query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return s.db.QueryContext(ctx, s.q(query), args...)
}

func (s *Store) row(ctx context.Context, query string, args ...any) *sql.Row {
	return s.db.QueryRowContext(ctx, s.q(query), args...)
}

// SelfCheck checks what the conformance suite cannot see through
// store.Store: that a statement that fails inside a transaction aborts the
// transaction, even if the code goes on and commits. storetest runs it.
func (s *Store) SelfCheck(ctx context.Context) error {
	b := make([]byte, 6)
	rand.Read(b)
	probe := func(fail bool) (string, error) {
		k := "selfcheck-" + hex.EncodeToString(b) + strconv.FormatBool(fail)
		var inserted error = errors.New("not run")
		err := s.try(ctx, func(t *txn) error {
			_, inserted = t.exec(ctx, "INSERT INTO meta (k, v) VALUES (?, 'x')", k)
			if fail {
				// The error is ignored on purpose, as a mistake would.
				t.exec(ctx, "UPDATE no_such_table SET v = 1")
			}
			return nil
		})
		if inserted != nil {
			return k, fmt.Errorf("self check: %w", inserted)
		}
		return k, err
	}
	written := func(k string) (bool, error) {
		var v string
		err := s.row(ctx, "SELECT v FROM meta WHERE k = ?", k).Scan(&v)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	}
	// The probe itself works: without a failure, the row is written.
	k, err := probe(false)
	if err != nil {
		return err
	}
	if ok, err := written(k); err != nil || !ok {
		return fmt.Errorf("self check: a plain transaction wrote nothing (%v)", err)
	}
	s.tx(ctx, func(t *txn) error { _, err := t.exec(ctx, "DELETE FROM meta WHERE k = ?", k); return err })
	// With a failed statement, the transaction reports an error and writes
	// nothing.
	k, err = probe(true)
	if err == nil {
		return errors.New("self check: a transaction with a failed statement reported success")
	}
	if ok, err := written(k); err != nil || ok {
		return fmt.Errorf("self check: a transaction with a failed statement wrote its other changes (%v)", err)
	}
	return nil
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
