package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/apology-is-policy/yap/store"
)

const msgCols = "m.id, m.conv, m.seq, m.author, m.person, m.body, m.reply_to, m.posted"

func scanMsg(sc interface{ Scan(...any) error }, extra ...any) (store.Message, error) {
	var m store.Message
	var posted int64
	dest := append([]any{&m.ID, &m.Conv, &m.Seq, &m.Author, &m.Person, &m.Text, &m.ReplyTo, &posted}, extra...)
	err := sc.Scan(dest...)
	m.At = fromMS(posted)
	return m, err
}

func (s *Store) msgs(ctx context.Context, q querier, query string, args ...any) ([]store.Message, error) {
	rows, err := q.QueryContext(ctx, s.q(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Message
	for rows.Next() {
		m, err := scanMsg(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// errDuplicate ends an Append transaction that found an earlier copy.
var errDuplicate = errors.New("duplicate")

// Append implements store.Store.
func (s *Store) Append(ctx context.Context, m store.NewMessage) (store.Appended, error) {
	var out store.Appended
	err := s.tx(ctx, func(t *txn) error {
		// Taking the next sequence number locks the conversation's row until
		// commit, so appends to one conversation queue here and their
		// sequence numbers become visible in order.
		var seq int64
		err := t.row(ctx, "UPDATE conversations SET last_seq = last_seq + 1 WHERE id = ? AND archived = 0 RETURNING last_seq",
			m.Conv).Scan(&seq)
		if errors.Is(err, sql.ErrNoRows) {
			var archived int
			if err := t.row(ctx, "SELECT archived FROM conversations WHERE id = ?", m.Conv).Scan(&archived); err != nil {
				return notFound(err)
			}
			return store.ErrArchived
		}
		if err != nil {
			return err
		}
		if dup, ok, err := t.duplicate(ctx, m); err != nil {
			return err
		} else if ok {
			out = store.Appended{Message: dup, Duplicate: true}
			return errDuplicate
		}
		at := ms(m.At)
		var id int64
		if err := t.row(ctx, `INSERT INTO messages (conv, seq, author, person, body, reply_to, idem, posted)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
			m.Conv, seq, m.Author, m.Person, m.Text, m.ReplyTo, m.IdemKey, at).Scan(&id); err != nil {
			return err
		}
		out.Message = store.Message{ID: id, Conv: m.Conv, Seq: seq, Author: m.Author, Person: m.Person,
			Text: m.Text, ReplyTo: m.ReplyTo, At: fromMS(at)}
		for _, nt := range m.Notices {
			res := store.NoticeResult{Name: nt.Name, Kind: nt.Kind, Wake: store.WakeNone, Why: nt.Why}
			if nt.Wake {
				res.Wake, res.Why = store.WakePending, ""
				why, err := t.guard(ctx, m, nt.Name)
				if err != nil {
					return err
				}
				if why != "" {
					res.Wake, res.Why = store.WakeNone, why
				}
			}
			r, err := t.exec(ctx, `INSERT INTO notices
				(name, msg, conv, seq, author, kind, wake, why, acked, created, woken_at, woken_session)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, 0, '') ON CONFLICT (name, msg) DO NOTHING`,
				nt.Name, id, m.Conv, seq, m.Author, nt.Kind, res.Wake, res.Why, at)
			if err != nil {
				return err
			}
			if n, _ := r.RowsAffected(); n == 0 {
				continue // the same name twice
			}
			out.Notices = append(out.Notices, res)
			t.emit(store.Event{Kind: store.EvNotice, Name: nt.Name})
		}
		t.emit(store.Event{Kind: store.EvMessage, Conv: m.Conv, Seq: seq})
		return nil
	})
	if errors.Is(err, errDuplicate) {
		err = nil
	}
	return out, err
}

// duplicate looks for an earlier copy of m.
func (t *txn) duplicate(ctx context.Context, m store.NewMessage) (store.Message, bool, error) {
	var rows []store.Message
	var err error
	switch {
	case m.IdemKey != "":
		rows, err = t.s.msgs(ctx, t.tx, "SELECT "+msgCols+` FROM messages m
			WHERE m.person = ? AND m.idem = ? AND m.posted >= ? ORDER BY m.id DESC LIMIT 1`,
			m.Person, m.IdemKey, ms(m.At.Add(-m.IdemWindow)))
	case m.DupWindow > 0:
		rows, err = t.s.msgs(ctx, t.tx, "SELECT "+msgCols+` FROM messages m
			WHERE m.author = ? AND m.posted >= ? AND m.conv = ? AND m.reply_to = ? AND m.body = ?
			ORDER BY m.id DESC LIMIT 1`,
			m.Author, ms(m.At.Add(-m.DupWindow)), m.Conv, m.ReplyTo, m.Text)
	}
	if err != nil || len(rows) == 0 {
		return store.Message{}, false, err
	}
	return rows[0], true, nil
}

// guard says why a wake of name by m's author would exceed the limits, or ""
// if it would not.
func (t *txn) guard(ctx context.Context, m store.NewMessage, name string) (string, error) {
	g := m.Guard
	if g.PairMax > 0 {
		var n int
		if err := t.row(ctx, `SELECT count(*) FROM notices WHERE name = ? AND author = ? AND wake <> ? AND created >= ?`,
			name, m.Author, store.WakeNone, ms(m.At.Add(-g.PairWindow))).Scan(&n); err != nil {
			return "", err
		}
		if n >= g.PairMax {
			return fmt.Sprintf("@%s has woken @%s %d times in %s", m.Author, name, n, short(g.PairWindow)), nil
		}
	}
	if g.TargetMax > 0 {
		var n int
		if err := t.row(ctx, `SELECT count(*) FROM notices WHERE name = ? AND wake <> ? AND created >= ?`,
			name, store.WakeNone, ms(m.At.Add(-g.TargetWindow))).Scan(&n); err != nil {
			return "", err
		}
		if n >= g.TargetMax {
			return fmt.Sprintf("@%s has been woken %d times in %s", name, n, short(g.TargetWindow)), nil
		}
	}
	return "", nil
}

func short(d time.Duration) string {
	switch {
	case d%time.Hour == 0:
		if d == time.Hour {
			return "an hour"
		}
		return fmt.Sprintf("%d hours", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%d minutes", d/time.Minute)
	}
	return d.String()
}

// Message implements store.Store.
func (s *Store) Message(ctx context.Context, id int64) (store.Message, error) {
	m, err := scanMsg(s.row(ctx, "SELECT "+msgCols+" FROM messages m WHERE m.id = ?", id))
	return m, notFound(err)
}

// Messages implements store.Store.
func (s *Store) Messages(ctx context.Context, conv, afterID, beforeID int64, limit int, newest bool) ([]store.Message, error) {
	q := "SELECT " + msgCols + " FROM messages m WHERE m.conv = ? AND m.id > ?"
	args := []any{conv, afterID}
	if beforeID > 0 {
		q += " AND m.id < ?"
		args = append(args, beforeID)
	}
	if newest {
		q += " ORDER BY m.id DESC LIMIT ?"
	} else {
		q += " ORDER BY m.id LIMIT ?"
	}
	out, err := s.msgs(ctx, s.db, q, append(args, limit)...)
	if newest {
		slices.Reverse(out)
	}
	return out, err
}

// PendingNotices implements store.Store.
func (s *Store) PendingNotices(ctx context.Context, name string, limit int) ([]store.NoticeMessage, error) {
	rows, err := s.query(ctx, "SELECT "+msgCols+`, n.kind FROM notices n JOIN messages m ON m.id = n.msg
		WHERE n.name = ? AND n.acked = 0 ORDER BY n.msg LIMIT ?`, name, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.NoticeMessage
	for rows.Next() {
		var nm store.NoticeMessage
		if nm.Message, err = scanMsg(rows, &nm.Kind); err != nil {
			return nil, err
		}
		out = append(out, nm)
	}
	return out, rows.Err()
}

// Unread implements store.Store.
func (s *Store) Unread(ctx context.Context, name string, conv, afterSeq int64, limit int) ([]store.Message, error) {
	return s.msgs(ctx, s.db, "SELECT "+msgCols+` FROM messages m
		WHERE m.conv = ? AND m.seq > ?
		AND NOT EXISTS (SELECT 1 FROM notices n WHERE n.name = ? AND n.msg = m.id AND n.acked = 1)
		ORDER BY m.seq LIMIT ?`, conv, afterSeq, name, limit)
}

// Ack implements store.Store.
func (s *Store) Ack(ctx context.Context, name string, notices []int64, positions map[int64]int64) error {
	convs := make([]int64, 0, len(positions))
	for c := range positions {
		convs = append(convs, c)
	}
	slices.Sort(convs) // a fixed lock order
	return s.tx(ctx, func(t *txn) error {
		for len(notices) > 0 {
			chunk := notices[:min(len(notices), 200)]
			notices = notices[len(chunk):]
			args := []any{name}
			for _, id := range chunk {
				args = append(args, id)
			}
			if _, err := t.exec(ctx, "UPDATE notices SET acked = 1 WHERE name = ? AND msg IN ("+placeholders(len(chunk))+")",
				args...); err != nil {
				return err
			}
		}
		for _, c := range convs {
			var read, last int64
			err := t.row(ctx, `SELECT f.read_seq, c.last_seq FROM follows f JOIN conversations c ON c.id = f.conv
				WHERE f.name = ? AND f.conv = ?`, name, c).Scan(&read, &last)
			if errors.Is(err, sql.ErrNoRows) {
				continue // no longer followed
			}
			if err != nil {
				return err
			}
			to := min(positions[c], last)
			if to <= read {
				continue
			}
			if _, err := t.exec(ctx, "UPDATE follows SET read_seq = ? WHERE name = ? AND conv = ? AND read_seq < ?",
				to, name, c, to); err != nil {
				return err
			}
			if _, err := t.exec(ctx, `UPDATE notices SET acked = 1
				WHERE name = ? AND conv = ? AND seq > ? AND seq <= ? AND acked = 0`, name, c, read, to); err != nil {
				return err
			}
		}
		return nil
	})
}
