package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/apology-is-policy/yap/store"
)

// errLost stands for a database's "this transaction lost a conflict".
var errLost = errors.New("lost a conflict")

func TestAppendQueueCancellation(t *testing.T) {
	s := retrying(t)
	s.appendTurn <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Append(ctx, store.NewMessage{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting append: %v", err)
	}
	<-s.appendTurn
	if _, err := s.Append(t.Context(), store.NewMessage{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("next append: %v", err)
	}
}

func retrying(t *testing.T) *Store {
	t.Helper()
	db, err := OpenSQLite(filepath.Join(t.TempDir(), "yap.db"))
	if err != nil {
		t.Fatal(err)
	}
	d := SQLite()
	d.Retryable = func(err error) bool { return errors.Is(err, errLost) }
	s, err := New(t.Context(), db, d, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestRetry(t *testing.T) {
	s := retrying(t)
	ch, cancel := s.Events().Subscribe()
	defer cancel()
	ctx := context.Background()

	// A transaction that loses twice runs a third time, from the start, and
	// only its last run's writes and events count.
	runs := 0
	err := s.tx(ctx, func(t *txn) error {
		runs++
		if _, err := t.exec(ctx, "INSERT INTO meta (k, v) VALUES (?, ?)", "retry", runs); err != nil {
			return err
		}
		t.emit(store.Event{Kind: store.EvNotice, Name: "run"})
		if runs < 3 {
			return errLost
		}
		return nil
	})
	if err != nil || runs != 3 {
		t.Fatalf("runs %d, err %v", runs, err)
	}
	var v string
	if err := s.row(ctx, "SELECT v FROM meta WHERE k = 'retry'").Scan(&v); err != nil || v != "3" {
		t.Fatalf("kept %q (%v), want the third run's row", v, err)
	}
	if n := len(ch); n != 1 {
		t.Fatalf("%d events, want only the committed run's", n)
	}

	// The loser may also learn it at COMMIT, or from a statement whose
	// error the code returns wrapped.
	runs = 0
	err = s.tx(ctx, func(t *txn) error {
		runs++
		if runs == 1 {
			return errors.Join(errors.New("insert"), errLost)
		}
		return nil
	})
	if err != nil || runs != 2 {
		t.Fatalf("wrapped: runs %d, err %v", runs, err)
	}

	// Other errors, and Yap's own answers, end the transaction at once.
	for _, want := range []error{errors.New("syntax"), store.ErrExists, errDuplicate} {
		runs = 0
		err := s.tx(ctx, func(t *txn) error { runs++; return want })
		if !errors.Is(err, want) || runs != 1 {
			t.Errorf("%v: runs %d, err %v", want, runs, err)
		}
	}

	// A transaction that keeps losing gives up.
	runs = 0
	if err := s.tx(ctx, func(t *txn) error { runs++; return errLost }); !errors.Is(err, errLost) || runs != maxAttempts {
		t.Fatalf("endless: runs %d, err %v", runs, err)
	}
	// So does one whose context ends.
	cctx, stop := context.WithCancel(ctx)
	runs = 0
	err = s.tx(cctx, func(t *txn) error { runs++; stop(); return errLost })
	if !errors.Is(err, errLost) || runs != 1 {
		t.Fatalf("cancelled: runs %d, err %v", runs, err)
	}
}

// Ack runs again after a conflict with the same notices: the retry must not
// find them used up.
func TestAckRetry(t *testing.T) {
	s := retrying(t)
	ctx := context.Background()
	r, err := s.CreateRoom(ctx, store.Conversation{Name: "build"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.Append(ctx, store.NewMessage{Conv: r.ID, Author: "alice", Person: "p", Text: "@bob",
		Notices: []store.NoticeTarget{{Name: "bob", Kind: store.NoticeMention}}})
	if err != nil {
		t.Fatal(err)
	}
	// The first run of Ack loses at COMMIT.
	lose := true
	s.testHook = func(t *txn) error {
		if lose {
			lose = false
			return errLost
		}
		return nil
	}
	defer func() { s.testHook = nil }()
	if err := s.Ack(ctx, "bob", []int64{a.Message.ID}, nil); err != nil {
		t.Fatal(err)
	}
	if lose {
		t.Fatal("the hook never ran")
	}
	if pn, err := s.PendingNotices(ctx, "bob", 10); err != nil || len(pn) != 0 {
		t.Fatalf("after a retried Ack, pending %+v (%v)", pn, err)
	}
}

// Two waiters that read the same pending notice both try to claim it; only
// the first gets it.
func TestClaimOnce(t *testing.T) {
	s := retrying(t)
	ctx := context.Background()
	r, err := s.CreateRoom(ctx, store.Conversation{Name: "build"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.Append(ctx, store.NewMessage{Conv: r.ID, Author: "alice", Person: "p", Text: "@bob",
		Notices: []store.NoticeTarget{{Name: "bob", Kind: store.NoticeMention, Wake: true}}})
	if err != nil {
		t.Fatal(err)
	}
	var at time.Time
	if won, err := s.claim(ctx, "bob", "s1", a.Message.ID, at); err != nil || !won {
		t.Fatalf("first claim: %v %v", won, err)
	}
	if won, err := s.claim(ctx, "bob", "s2", a.Message.ID, at); err != nil || won {
		t.Fatalf("second claim: %v %v", won, err)
	}
}

func TestRetryableErrors(t *testing.T) {
	// A real SQLITE_BUSY: another connection holds the write lock, and this
	// one does not wait.
	path := filepath.Join(t.TempDir(), "busy.db")
	holder, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	tx, err := holder.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("CREATE TABLE x (a INTEGER)"); err != nil {
		t.Fatal(err)
	}
	impatient, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer impatient.Close()
	_, busy := impatient.BeginTx(context.Background(), nil)
	if busy == nil {
		t.Fatal("no SQLITE_BUSY")
	}
	lite := SQLite().Retryable
	if !lite(busy) || !lite(fmt.Errorf("begin: %w", busy)) || lite(errors.New("database is locked")) {
		t.Fatalf("SQLite: %v", busy)
	}
	// A real violated key, primary and unique, is retryable; other failed
	// constraints are not.
	keys, err := OpenSQLite(filepath.Join(t.TempDir(), "keys.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Close()
	if _, err := keys.Exec("CREATE TABLE k (a TEXT PRIMARY KEY, b TEXT UNIQUE, c TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := keys.Exec("INSERT INTO k (a, b, c) VALUES ('1', '1', '1')"); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]bool{
		"INSERT INTO k (a, b, c) VALUES ('1', '2', '1')":  true,
		"INSERT INTO k (a, b, c) VALUES ('2', '1', '1')":  true,
		"INSERT INTO k (a, b, c) VALUES ('3', '3', NULL)": false,
		"INSERT INTO nowhere (a) VALUES (1)":              false,
	} {
		_, err := keys.Exec(q)
		if err == nil || lite(err) != want {
			t.Errorf("SQLite %s: %v", q, err)
		}
	}
	pg := Postgres("postgres://x").Retryable
	for code, want := range map[string]bool{"40001": true, "40P01": true, "23505": true, "23502": false, "42P01": false} {
		if got := pg(fmt.Errorf("commit: %w", &pgconn.PgError{Code: code})); got != want {
			t.Errorf("Postgres %s: %v", code, got)
		}
	}
}

func TestThreadBackfillResume(t *testing.T) {
	s := retrying(t)
	ctx := t.Context()
	room, err := s.CreateRoom(ctx, store.Conversation{Name: "build"})
	if err != nil {
		t.Fatal(err)
	}
	var parent int64
	appendMessage := func() {
		t.Helper()
		m, err := s.Append(ctx, store.NewMessage{Conv: room.ID, ReplyTo: parent, Author: "bob", Person: "bob", Text: "step"})
		if err != nil {
			t.Fatal(err)
		}
		parent = m.Message.ID
	}
	for range threadBatch + 5 {
		appendMessage()
	}
	if _, err := s.db.ExecContext(ctx, "DELETE FROM message_threads"); err != nil {
		t.Fatal(err)
	}
	lock, err := s.lockSchema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stop after first batch")
	batches := 0
	s.testHook = func(*txn) error {
		batches++
		if batches == 2 {
			return stop
		}
		return nil
	}
	err = s.backfillThreads(ctx, lock)
	s.testHook = nil
	lock.release()
	if !errors.Is(err, stop) {
		t.Fatalf("interrupted backfill: %v", err)
	}
	var n int
	if err := s.row(ctx, "SELECT count(*) FROM message_threads").Scan(&n); err != nil || n != threadBatch {
		t.Fatalf("committed mappings: %d %v", n, err)
	}
	if err := s.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if th, err := s.Thread(ctx, room.ID, parent); err != nil || len(th) != threadBatch+5 {
		t.Fatalf("resumed thread length: %d, %v", len(th), err)
	}

	// A late old writer missed a mapping. The next reply then picked
	// that message as its root. Reconcile both on the next startup.
	appendMessage()
	if _, err := s.db.ExecContext(ctx, "DELETE FROM message_threads WHERE msg = ?", parent); err != nil {
		t.Fatal(err)
	}
	appendMessage()
	if err := s.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if th, err := s.Thread(ctx, room.ID, parent); err != nil || len(th) != threadBatch+7 {
		t.Fatalf("reconciled thread length: %d, %v", len(th), err)
	}
}
