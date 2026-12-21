package sqlstore_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apology-is-policy/yap/store"
	"github.com/apology-is-policy/yap/store/sqlstore"
	"github.com/apology-is-policy/yap/store/storetest"
)

func TestSQLite(t *testing.T) {
	storetest.Run(t, storetest.Factory{
		New: func(t *testing.T) store.Store {
			s, err := sqlstore.Open(t.Context(), "sqlite:"+filepath.Join(t.TempDir(), "yap.db"), nil)
			if err != nil {
				t.Fatal(err)
			}
			return s
		},
	})
}

// shared is SQLite as a database of the third kind would use it: several
// processes, events through the events table, and schema statements outside
// transactions.
func shared() sqlstore.Dialect {
	d := sqlstore.SQLite()
	d.SingleProcess = false
	d.DDLInTransaction = false
	d.PollInterval = 20 * time.Millisecond
	return d
}

func openShared(t *testing.T, path string) store.Store {
	db, err := sqlstore.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := sqlstore.New(t.Context(), db, shared(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSQLiteShared(t *testing.T) {
	paths := map[store.Store]string{}
	storetest.Run(t, storetest.Factory{
		New: func(t *testing.T) store.Store {
			path := filepath.Join(t.TempDir(), "yap.db")
			s := openShared(t, path)
			paths[s] = path
			return s
		},
		Replica: func(t *testing.T, s store.Store) store.Store { return openShared(t, paths[s]) },
	})
}

// Processes that start together on a new database take turns creating the
// schema, also through strict connections.
func TestConcurrentStart(t *testing.T) {
	for _, strict := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "yap.db")
		var wg sync.WaitGroup
		errs := make(chan error, 6)
		for range 6 {
			wg.Go(func() {
				open := sqlstore.OpenSQLite
				if strict {
					open = func(path string) (*sql.DB, error) {
						return strictDB("sqlite", sqlstore.SQLiteDSN(path), sql.LevelDefault)
					}
				}
				db, err := open(path)
				if err != nil {
					errs <- err
					return
				}
				s, err := sqlstore.New(context.Background(), db, shared(), nil)
				if err != nil {
					errs <- err
					return
				}
				s.Close()
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Errorf("strict %v: %v", strict, err)
		}
	}
}

func TestDialectChecks(t *testing.T) {
	for name, d := range map[string]sqlstore.Dialect{
		"no types":  {Name: "x"},
		"half push": func() sqlstore.Dialect { d := sqlstore.SQLite(); d.Notify = "SELECT 1"; return d }(),
	} {
		db, err := sqlstore.OpenSQLite(filepath.Join(t.TempDir(), "yap.db"))
		if err != nil {
			t.Fatal(err)
		}
		if s, err := sqlstore.New(t.Context(), db, d, nil); err == nil {
			s.Close()
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSQLiteReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "yap.db")
	s, err := sqlstore.Open(t.Context(), "sqlite:"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.CreateRoom(t.Context(), store.Conversation{Name: "kept"})
	if err != nil {
		t.Fatal(err)
	}
	m1, err := s.Append(t.Context(), store.NewMessage{Conv: r.ID, Author: "alice", Person: "p1", Text: "root"})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := s.Append(t.Context(), store.NewMessage{Conv: r.ID, Author: "bob", Person: "p2", Text: "reply1", ReplyTo: m1.Message.ID})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Append(t.Context(), store.NewMessage{Conv: r.ID, Author: "alice", Person: "p1", Text: "reply2", ReplyTo: m2.Message.ID})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Simulate the preview schema with its old backfill marker.
	rawDB, err := sqlstore.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(t.Context(), `DROP TABLE message_threads;
		DELETE FROM meta WHERE k = 'message_threads';
		UPDATE meta SET v = '31' WHERE k = 'schema';
		INSERT INTO meta (k, v) VALUES ('thread_backfill', '1')`); err != nil {
		t.Fatal(err)
	}
	rawDB.Close()

	s, err = sqlstore.Open(t.Context(), "sqlite:"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.RoomByName(t.Context(), "kept"); err != nil {
		t.Fatalf("after reopening: %v", err)
	}
	th, err := s.Thread(t.Context(), r.ID, m1.Message.ID)
	if err != nil || len(th) != 3 {
		t.Fatalf("backfilled Thread = %+v, %v", th, err)
	}
}

func TestTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "yap.db")
	s, err := sqlstore.Open(t.Context(), "sqlite:"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	db, err := sqlstore.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var want []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		want = append(want, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	got := sqlstore.Tables()
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("Tables = %v, want %v", got, want)
	}
}

func TestBadDSN(t *testing.T) {
	for _, dsn := range []string{"", "mysql://x", "sqlite:", "sqlite:x.db?mode=ro"} {
		if s, err := sqlstore.Open(t.Context(), dsn, nil); err == nil {
			s.Close()
			t.Errorf("Open(%q) succeeded", dsn)
		}
	}
}

// TestPostgres runs the suite against the server named by YAP_TEST_POSTGRES,
// for example postgres://postgres:yap@localhost:5432/postgres. Every test
// gets a database of its own, which needs the CREATEDB privilege.
func TestPostgres(t *testing.T) {
	base := os.Getenv("YAP_TEST_POSTGRES")
	if base == "" {
		t.Skip("YAP_TEST_POSTGRES is not set")
	}
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	fresh := func(t *testing.T) string {
		b := make([]byte, 6)
		rand.Read(b)
		name := "yap_test_" + hex.EncodeToString(b)
		if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			admin.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		})
		u, err := url.Parse(base)
		if err != nil {
			t.Fatal(err)
		}
		u.Path = "/" + name
		return u.String()
	}
	dsns := map[store.Store]string{}
	open := func(t *testing.T, dsn string) store.Store {
		s, err := sqlstore.Open(t.Context(), dsn, nil)
		if err != nil {
			t.Fatal(err)
		}
		dsns[s] = dsn
		return s
	}
	storetest.Run(t, storetest.Factory{
		New:     func(t *testing.T) store.Store { return open(t, fresh(t)) },
		Replica: func(t *testing.T, s store.Store) store.Store { return open(t, dsns[s]) },
	})
	t.Run("StateCreation", func(t *testing.T) {
		dsn := fresh(t)
		a, b := open(t, dsn), open(t, dsn)
		defer a.Close()
		defer b.Close()
		// At READ COMMITTED even an absent key must stay reserved until
		// the first callback's decision commits. A different key is free.
		write := func([]byte) ([]byte, error) { return []byte("second"), nil }
		_, err := a.UpdateState(t.Context(), "test", "new", time.Now(), func(cur []byte) ([]byte, error) {
			if cur != nil {
				return nil, fmt.Errorf("unexpected existing value %q", cur)
			}
			if _, err := b.UpdateState(t.Context(), "test", "other", time.Now(), write); err != nil {
				return nil, err
			}
			ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
			defer cancel()
			_, err := b.UpdateState(ctx, "test", "new", time.Now(), write)
			if err == nil || ctx.Err() == nil {
				return nil, fmt.Errorf("second writer should wait for the first, got %v", err)
			}
			return []byte("first"), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.UpdateState(t.Context(), "test", "new", time.Now(), func(cur []byte) ([]byte, error) {
			if string(cur) != "first" {
				return nil, fmt.Errorf("second writer got %q", cur)
			}
			return write(cur)
		}); err != nil {
			t.Fatal(err)
		}
	})
	// Postgres without NOTIFY: events through the events table, schema
	// statements outside transactions.
	t.Run("Polling", func(t *testing.T) {
		polling := func(t *testing.T, dsn string) store.Store {
			db, err := sql.Open("pgx", dsn)
			if err != nil {
				t.Fatal(err)
			}
			d := sqlstore.Postgres(dsn)
			d.Notify, d.Listen = "", nil
			d.DDLInTransaction = false
			d.PollInterval = 20 * time.Millisecond
			s, err := sqlstore.New(t.Context(), db, d, nil)
			if err != nil {
				t.Fatal(err)
			}
			dsns[s] = dsn
			return s
		}
		storetest.Run(t, storetest.Factory{
			New:     func(t *testing.T) store.Store { return polling(t, fresh(t)) },
			Replica: func(t *testing.T, s store.Store) store.Store { return polling(t, dsns[s]) },
		})
	})
	// Postgres as a database with optimistic concurrency behaves: every
	// transaction reads one snapshot, and fails when another transaction
	// changed a row that it writes, or inserted a key that it inserts. On
	// strict connections, with events through the events table and schema
	// statements outside transactions.
	optimistic := func(t *testing.T, dsn string) (store.Store, error) {
		db, err := strictDB("pgx", dsn, sql.LevelRepeatableRead)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(20)
		d := sqlstore.Postgres(dsn)
		d.Notify, d.Listen = "", nil
		d.DDLInTransaction = false
		d.PollInterval = 20 * time.Millisecond
		return sqlstore.New(t.Context(), db, d, nil)
	}
	t.Run("Optimistic", func(t *testing.T) {
		open := func(t *testing.T, dsn string) store.Store {
			s, err := optimistic(t, dsn)
			if err != nil {
				t.Fatal(err)
			}
			dsns[s] = dsn
			return s
		}
		storetest.Run(t, storetest.Factory{
			New:     func(t *testing.T) store.Store { return open(t, fresh(t)) },
			Replica: func(t *testing.T, s store.Store) store.Store { return open(t, dsns[s]) },
		})
	})
	// Replicas that start together on a new database take turns creating
	// the schema.
	t.Run("OptimisticStart", func(t *testing.T) {
		dsn := fresh(t)
		var wg sync.WaitGroup
		errs := make(chan error, 6)
		for range 6 {
			wg.Go(func() {
				s, err := optimistic(t, dsn)
				if err != nil {
					errs <- err
					return
				}
				s.Close()
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
	})
}

func TestNontransactionalDDLResume(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "yap.db")
	openShared(t, path).Close()
	db, err := sqlstore.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a crash after the table CREATE but before its progress
	// update. Reopening must finish the missing index as well.
	if _, err := db.ExecContext(ctx, `DROP INDEX message_threads_root;
		UPDATE meta SET v = '31' WHERE k = 'schema'`); err != nil {
		t.Fatal(err)
	}
	d := shared()
	d.AlreadyExists = func(err error) bool { return strings.Contains(err.Error(), "table message_threads already exists") }
	s, err := sqlstore.New(ctx, db, d, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var n int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name='message_threads_root'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("index count: %d, %v", n, err)
	}
}
