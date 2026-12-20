package sqlstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// schema lists the statements that build the schema, in order. The meta
// table records how many have run. Statements are only ever added at the end.
// {{KEY}}, {{TEXT}} and {{INT}} are the dialect's types.
var schema = []string{
	`CREATE TABLE counters (
  k {{KEY}} PRIMARY KEY,
  n {{INT}} NOT NULL
)`,
	`INSERT INTO counters (k, n) VALUES ('conv', 0)`,
	`INSERT INTO counters (k, n) VALUES ('msg', 0)`,
	`INSERT INTO counters (k, n) VALUES ('event', 0)`,
	`CREATE TABLE people (
  id         {{KEY}} PRIMARY KEY,
  username   {{TEXT}} NOT NULL,
  display    {{TEXT}} NOT NULL,
  person     {{INT}} NOT NULL,
  grps       {{TEXT}} NOT NULL,
  handle     {{KEY}} NOT NULL,
  first_seen {{INT}} NOT NULL,
  last_seen  {{INT}} NOT NULL
)`,
	`CREATE TABLE names (
  name        {{KEY}} PRIMARY KEY,
  owner       {{KEY}} NOT NULL,
  kind        {{KEY}} NOT NULL,
  created     {{INT}} NOT NULL,
  last_active {{INT}} NOT NULL
)`,
	`CREATE INDEX names_owner ON names (owner)`,
	// ukey is "r:NAME" for a room and "d:HASH" for a direct conversation,
	// so that no unique column holds NULL.
	`CREATE TABLE conversations (
  id         {{INT}} PRIMARY KEY,
  ukey       {{KEY}} NOT NULL UNIQUE,
  kind       {{KEY}} NOT NULL,
  name       {{KEY}} NOT NULL,
  topic      {{TEXT}} NOT NULL,
  private    {{INT}} NOT NULL,
  standing   {{INT}} NOT NULL,
  members    {{TEXT}} NOT NULL,
  quiet      {{INT}} NOT NULL,
  archived   {{INT}} NOT NULL,
  created_by {{KEY}} NOT NULL,
  created_at {{INT}} NOT NULL,
  last_seq   {{INT}} NOT NULL
)`,
	`CREATE INDEX conversations_kind ON conversations (kind, name)`,
	`CREATE TABLE participants (
  conv   {{INT}} NOT NULL,
  name   {{KEY}} NOT NULL,
  person {{KEY}} NOT NULL,
  PRIMARY KEY (conv, name)
)`,
	`CREATE INDEX participants_person ON participants (person)`,
	`CREATE TABLE members (
  conv     {{INT}} NOT NULL,
  person   {{KEY}} NOT NULL,
  added_by {{KEY}} NOT NULL,
  added_at {{INT}} NOT NULL,
  PRIMARY KEY (conv, person)
)`,
	`CREATE TABLE follows (
  name     {{KEY}} NOT NULL,
  conv     {{INT}} NOT NULL,
  read_seq {{INT}} NOT NULL,
  PRIMARY KEY (name, conv)
)`,
	`CREATE INDEX follows_conv ON follows (conv)`,
	`CREATE TABLE messages (
  id       {{INT}} PRIMARY KEY,
  conv     {{INT}} NOT NULL,
  seq      {{INT}} NOT NULL,
  author   {{KEY}} NOT NULL,
  person   {{KEY}} NOT NULL,
  body     {{TEXT}} NOT NULL,
  reply_to {{INT}} NOT NULL,
  idem     {{KEY}} NOT NULL,
  posted   {{INT}} NOT NULL,
  UNIQUE (conv, seq)
)`,
	`CREATE INDEX messages_idem ON messages (person, idem)`,
	`CREATE INDEX messages_author ON messages (author, posted)`,
	`CREATE TABLE notices (
  name          {{KEY}} NOT NULL,
  msg           {{INT}} NOT NULL,
  conv          {{INT}} NOT NULL,
  seq           {{INT}} NOT NULL,
  author        {{KEY}} NOT NULL,
  kind          {{KEY}} NOT NULL,
  wake          {{KEY}} NOT NULL,
  why           {{TEXT}} NOT NULL,
  acked         {{INT}} NOT NULL,
  created       {{INT}} NOT NULL,
  woken_at      {{INT}} NOT NULL,
  woken_session {{KEY}} NOT NULL,
  PRIMARY KEY (name, msg)
)`,
	`CREATE INDEX notices_open ON notices (name, acked, msg)`,
	`CREATE INDEX notices_wake ON notices (name, wake, created)`,
	`CREATE INDEX notices_pair ON notices (name, author, created)`,
	`CREATE TABLE waiters (
  name    {{KEY}} NOT NULL,
  sess    {{KEY}} NOT NULL,
  waiter  {{KEY}} NOT NULL,
  started {{INT}} NOT NULL,
  seen    {{INT}} NOT NULL,
  PRIMARY KEY (name, sess)
)`,
	// Events, for dialects that neither keep them in one process nor have
	// the database carry them.
	`CREATE TABLE events (
  id      {{INT}} PRIMARY KEY,
  payload {{TEXT}} NOT NULL,
  at      {{INT}} NOT NULL
)`,
	`INSERT INTO counters (k, n) VALUES ('file', 0)`,
	// File offers. The files themselves are never stored.
	`CREATE TABLE files (
  id         {{INT}} PRIMARY KEY,
  conv       {{INT}} NOT NULL,
  sender     {{KEY}} NOT NULL,
  person     {{KEY}} NOT NULL,
  recipient  {{KEY}} NOT NULL,
  fname      {{TEXT}} NOT NULL,
  nbytes     {{INT}} NOT NULL,
  sha        {{TEXT}} NOT NULL,
  up_key     {{TEXT}} NOT NULL,
  down_key   {{TEXT}} NOT NULL,
  fstate     {{KEY}} NOT NULL,
  created    {{INT}} NOT NULL,
  expires    {{INT}} NOT NULL,
  up_seen    {{INT}} NOT NULL,
  down_seen  {{INT}} NOT NULL,
  holder     {{TEXT}} NOT NULL,
  holder_url {{TEXT}} NOT NULL,
  done_at    {{INT}} NOT NULL
)`,
	`CREATE INDEX files_recipient ON files (recipient, fstate)`,
	// Named records kept by compile-time extensions.
	`CREATE TABLE ext_state (
  ns      {{KEY}} NOT NULL,
  k       {{KEY}} NOT NULL,
  val     {{TEXT}} NOT NULL,
  updated {{INT}} NOT NULL,
  PRIMARY KEY (ns, k)
)`,
	`ALTER TABLE messages ADD COLUMN thread_root {{INT}} NOT NULL DEFAULT 0`,
	`CREATE INDEX messages_thread ON messages (conv, thread_root, seq)`,
	`CREATE TABLE pins (
  conv      {{INT}} NOT NULL,
  msg       {{INT}} NOT NULL,
  pinned_by {{KEY}} NOT NULL,
  pinned_at {{INT}} NOT NULL,
  PRIMARY KEY (conv, msg)
)`,
	`CREATE INDEX pins_conv ON pins (conv, pinned_at)`,
}

func (s *Store) types(stmt string) string {
	return strings.NewReplacer("{{KEY}}", s.d.Key, "{{TEXT}}", s.d.Text, "{{INT}}", s.d.Int).Replace(stmt)
}

// migrate creates or upgrades the schema. Processes that start together
// take turns through a row in meta. It can run again after an error.
func (s *Store) migrate(ctx context.Context) error {
	if err := s.metaTable(ctx); err != nil {
		return fmt.Errorf("meta table: %w", err)
	}
	unlock, err := s.lockSchema(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	done := 0
	var v string
	switch err := s.row(ctx, "SELECT v FROM meta WHERE k = 'schema'").Scan(&v); {
	case err == nil:
		if done, err = strconv.Atoi(v); err != nil {
			return fmt.Errorf("schema version %q: %w", v, err)
		}
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("schema version: %w", err)
	}
	if done > len(schema) {
		return fmt.Errorf("the database has schema version %d, newer than this Yap (%d)", done, len(schema))
	}
	for i := done; i < len(schema); i++ {
		stmt := s.types(schema[i])
		if !s.d.DDLInTransaction {
			if _, err := s.db.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("schema statement %d: %w", i+1, err)
			}
		}
		err := s.tx(ctx, func(t *txn) error {
			if s.d.DDLInTransaction {
				if _, err := t.exec(ctx, stmt); err != nil {
					return fmt.Errorf("schema statement %d: %w", i+1, err)
				}
			}
			if i == 0 {
				_, err := t.exec(ctx, "INSERT INTO meta (k, v) VALUES ('schema', ?)", "1")
				return err
			}
			_, err := t.exec(ctx, "UPDATE meta SET v = ? WHERE k = 'schema'", strconv.Itoa(i+1))
			return err
		})
		if err != nil {
			return fmt.Errorf("schema progress %d: %w", i+1, err)
		}
	}
	return s.backfillThreads(ctx)
}

// backfillThreads populates thread_root for reply rows written before schema
// statement 28, once per database under the schema lock.
func (s *Store) backfillThreads(ctx context.Context) error {
	var done string
	err := s.row(ctx, "SELECT v FROM meta WHERE k = 'thread_backfill'").Scan(&done)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("thread backfill check: %w", err)
	}
	rows, err := s.query(ctx, "SELECT id, conv, reply_to, thread_root FROM messages ORDER BY id ASC")
	if err != nil {
		return fmt.Errorf("thread backfill read: %w", err)
	}
	type item struct{ id, root int64 }
	convOf := map[int64]int64{}
	rootOf := map[int64]int64{}
	var updates []item
	for rows.Next() {
		var id, conv, replyTo, curRoot int64
		if err := rows.Scan(&id, &conv, &replyTo, &curRoot); err != nil {
			rows.Close()
			return err
		}
		convOf[id] = conv
		root := curRoot
		if root == 0 && replyTo != 0 && convOf[replyTo] == conv {
			if r := rootOf[replyTo]; r != 0 {
				root = r
			} else {
				root = replyTo
			}
			updates = append(updates, item{id: id, root: root})
		}
		rootOf[id] = root
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return s.tx(ctx, func(t *txn) error {
		var v string
		if err := t.row(ctx, "SELECT v FROM meta WHERE k = 'thread_backfill'").Scan(&v); err == nil {
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		for _, u := range updates {
			if _, err := t.exec(ctx, "UPDATE messages SET thread_root = ? WHERE id = ?", u.root, u.id); err != nil {
				return err
			}
		}
		_, err := t.exec(ctx, "INSERT INTO meta (k, v) VALUES ('thread_backfill', '1')")
		return err
	})
}

// metaTable creates the meta table unless it exists.
func (s *Store) metaTable(ctx context.Context) error {
	// nil if the table exists; an error that is no conflict means it does not.
	exists := func() error {
		var v string
		err := s.row(ctx, "SELECT v FROM meta WHERE k = 'schema'").Scan(&v)
		if err == nil || errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	err := exists()
	if err == nil || s.retryable(err) {
		return err
	}
	_, err = s.db.ExecContext(ctx, s.types("CREATE TABLE meta (k {{KEY}} PRIMARY KEY, v {{TEXT}} NOT NULL)"))
	if err != nil && exists() == nil {
		return nil // another process created it
	}
	return err
}

// staleLock is how old a schema lock must be before another process takes
// it over from a process that stopped while it held it.
const staleLock = 2 * time.Minute

// lockSchema takes the schema lock, a row in meta, and returns its release.
func (s *Store) lockSchema(ctx context.Context) (func(), error) {
	b := make([]byte, 6)
	rand.Read(b)
	for {
		token := strconv.FormatInt(time.Now().UnixMilli(), 10) + " " + hex.EncodeToString(b)
		var held string
		err := s.tx(ctx, func(t *txn) error {
			held = ""
			err := t.row(ctx, "SELECT v FROM meta WHERE k = 'lock'").Scan(&held)
			if !errors.Is(err, sql.ErrNoRows) {
				return err // held by another process, or a failure
			}
			// If another process takes the lock first, the INSERT violates
			// the key, and this transaction runs again and finds it held.
			_, err = t.exec(ctx, "INSERT INTO meta (k, v) VALUES ('lock', ?)", token)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("schema lock: %w", err)
		}
		if held == "" {
			return func() {
				s.tx(context.Background(), func(t *txn) error {
					_, err := t.exec(context.Background(), "DELETE FROM meta WHERE k = 'lock' AND v = ?", token)
					return err
				})
			}, nil
		}
		since, _, _ := strings.Cut(held, " ")
		if at, err := strconv.ParseInt(since, 10, 64); err != nil || time.Since(time.UnixMilli(at)) > staleLock {
			s.log.Warn("taking over a stale schema lock", "lock", held)
			if err := s.tx(ctx, func(t *txn) error {
				_, err := t.exec(ctx, "DELETE FROM meta WHERE k = 'lock' AND v = ?", held)
				return err
			}); err != nil {
				return nil, fmt.Errorf("schema lock: %w", err)
			}
			continue
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
