package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apology-is-policy/yap/store"
)

const msgCols = "m.id, m.conv, m.seq, m.author, m.person, m.body, m.reply_to, COALESCE(mt.root, 0), m.posted"
const threadJoin = " LEFT JOIN message_threads mt ON mt.msg = m.id AND mt.conv = m.conv"
const selectMessages = "SELECT " + msgCols + " FROM messages m" + threadJoin

func scanMsg(sc interface{ Scan(...any) error }, extra ...any) (store.Message, error) {
	var m store.Message
	var posted int64
	dest := append([]any{&m.ID, &m.Conv, &m.Seq, &m.Author, &m.Person, &m.Text, &m.ReplyTo, &m.ThreadRoot, &posted}, extra...)
	err := sc.Scan(dest...)
	m.At = fromMS(posted)
	return m, err
}

func (s *Store) msgs(ctx context.Context, q querier, query string, args ...any) ([]store.Message, error) {
	rows, err := q.query(ctx, query, args...)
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
	// Every append writes the same message ID counter. Queue local writers
	// before they take a database snapshot, so a busy writer cannot exhaust
	// another's retries. Transactions still order writes across replicas.
	select {
	case s.appendTurn <- struct{}{}:
		defer func() { <-s.appendTurn }()
	case <-ctx.Done():
		return store.Appended{}, ctx.Err()
	}
	// One notice per name: the first target wins.
	var targets []store.NoticeTarget
	seen := map[string]bool{}
	for _, nt := range m.Notices {
		if !seen[nt.Name] {
			seen[nt.Name] = true
			targets = append(targets, nt)
		}
	}
	var out store.Appended
	err := s.tx(ctx, func(t *txn) error {
		out = store.Appended{}
		// Taking the next sequence number writes the conversation's row, so
		// appends to one conversation wait for each other, or conflict and
		// run again, and their sequence numbers become visible in order. An
		// append to an archived conversation ends here, and takes nothing.
		if _, err := t.exec(ctx, "UPDATE conversations SET last_seq = last_seq + 1 WHERE id = ?", m.Conv); err != nil {
			return err
		}
		var seq int64
		var archived int
		if err := t.row(ctx, "SELECT last_seq, archived FROM conversations WHERE id = ?", m.Conv).Scan(&seq, &archived); err != nil {
			return notFound(err)
		}
		if archived != 0 {
			return store.ErrArchived
		}
		if dup, ok, err := t.duplicate(ctx, m); err != nil {
			return err
		} else if ok {
			out = store.Appended{Message: dup, Duplicate: true}
			return errDuplicate
		}
		var threadRoot int64
		if m.ReplyTo != 0 {
			err := t.row(ctx, "SELECT COALESCE(mt.root, m.id) FROM messages m"+threadJoin+
				" WHERE m.id = ? AND m.conv = ?", m.ReplyTo, m.Conv).Scan(&threadRoot)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		id, err := t.nextID(ctx, "msg")
		if err != nil {
			return err
		}
		at := ms(m.At)
		if _, err := t.exec(ctx, `INSERT INTO messages (id, conv, seq, author, person, body, reply_to, idem, posted)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, m.Conv, seq, m.Author, m.Person, m.Text, m.ReplyTo, m.IdemKey, at); err != nil {
			return err
		}
		if threadRoot != 0 {
			if _, err := t.exec(ctx, insertThread, m.Conv, id, threadRoot); err != nil {
				return err
			}
		}
		out.Message = store.Message{ID: id, Conv: m.Conv, Seq: seq, Author: m.Author, Person: m.Person,
			Text: m.Text, ReplyTo: m.ReplyTo, ThreadRoot: threadRoot, At: fromMS(at)}
		for _, nt := range targets {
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
			if _, err := t.exec(ctx, `INSERT INTO notices
				(name, msg, conv, seq, author, kind, wake, why, acked, created, woken_at, woken_session)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, 0, '')`,
				nt.Name, id, m.Conv, seq, m.Author, nt.Kind, res.Wake, res.Why, at); err != nil {
				return err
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
		rows, err = t.s.msgs(ctx, t, selectMessages+`
			WHERE m.person = ? AND m.idem = ? AND m.posted >= ? ORDER BY m.id DESC LIMIT 1`,
			m.Person, m.IdemKey, ms(m.At.Add(-m.IdemWindow)))
	case m.DupWindow > 0:
		rows, err = t.s.msgs(ctx, t, selectMessages+`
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
//
// It counts rows that it only reads. Appends to one conversation take turns
// through its row, but appends to different conversations at the same moment
// may each count the same notices: name then gets one wake more than the
// limit for each such append. That is the worst case, and the limits are
// there against storms of wakes, which it does not let through.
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
	m, err := scanMsg(s.row(ctx, selectMessages+" WHERE m.id = ?", id))
	return m, notFound(err)
}

// Messages implements store.Store.
func (s *Store) Messages(ctx context.Context, conv, afterID, beforeID int64, limit int, newest bool) ([]store.Message, error) {
	q := selectMessages + " WHERE m.conv = ? AND m.id > ?"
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
	out, err := s.msgs(ctx, s, q, append(args, limit)...)
	if newest {
		slices.Reverse(out)
	}
	return out, err
}

// Thread implements store.Store.
func (s *Store) Thread(ctx context.Context, conv, msgID int64) ([]store.Message, error) {
	// Fetch the root first, then use the (conv, root, msg) index to
	// enumerate only the replies, even in a very large conversation.
	root, err := scanMsg(s.row(ctx, selectMessages+`
		WHERE m.conv = ? AND m.id = COALESCE(
			(SELECT root FROM message_threads WHERE conv = ? AND msg = ?), ?)`,
		conv, conv, msgID, msgID))
	if err != nil {
		return nil, notFound(err)
	}
	replies, err := s.msgs(ctx, s, selectReplies+" ORDER BY mt.msg", conv, root.ID)
	if err != nil {
		return nil, err
	}
	return append([]store.Message{root}, replies...), nil
}

const selectReplies = "SELECT " + msgCols + ` FROM message_threads mt
	JOIN messages m ON m.id = mt.msg AND m.conv = mt.conv
	WHERE mt.conv = ? AND mt.root = ?`

// ThreadReplies implements store.Store.
func (s *Store) ThreadReplies(ctx context.Context, conv, root, afterID int64, limit int) ([]store.Message, error) {
	return s.msgs(ctx, s, selectReplies+" AND mt.msg > ? ORDER BY mt.msg LIMIT ?", conv, root, afterID, limit)
}

// ThreadCounts implements store.Store.
func (s *Store) ThreadCounts(ctx context.Context, conv int64, roots []int64) (map[int64]int, error) {
	if len(roots) == 0 {
		return nil, nil
	}
	counts := map[int64]int{}
	for rest := roots; len(rest) > 0; {
		chunk := rest[:min(len(rest), 200)]
		rest = rest[len(chunk):]
		args := make([]any, 0, 1+len(chunk))
		args = append(args, conv)
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := s.query(ctx, "SELECT root, count(*) FROM message_threads WHERE conv = ? AND root IN ("+
			placeholders(len(chunk))+") GROUP BY root", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var root int64
			var n int
			if err := rows.Scan(&root, &n); err != nil {
				rows.Close()
				return nil, err
			}
			counts[root] = n
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return counts, nil
}

var likeEscaper = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

// SearchMessages implements store.Store.
func (s *Store) SearchMessages(ctx context.Context, sq store.Search) ([]store.Message, error) {
	if len(sq.Convs) == 0 || sq.Limit <= 0 {
		return nil, nil
	}
	// SQLite's LOWER only handles ASCII. Keep the SQL prefilter for
	// ordinary words and symbols, and compare Unicode terms in Go.
	var ascii, unicode []string
	for _, term := range sq.Terms {
		if term == "" {
			continue
		}
		if utf8.RuneCountInString(term) == len(term) {
			ascii = append(ascii, "%"+likeEscaper.Replace(strings.ToLower(term))+"%")
		} else {
			unicode = append(unicode, strings.ToLower(term))
		}
	}
	var all []store.Message
	for rest := sq.Convs; len(rest) > 0; {
		chunk := rest[:min(len(rest), 200)]
		rest = rest[len(chunk):]

		var b strings.Builder
		args := make([]any, 0, len(chunk)+len(sq.Terms)+3)
		b.WriteString(selectMessages + " WHERE m.conv IN (" + placeholders(len(chunk)) + ")")
		for _, cid := range chunk {
			args = append(args, cid)
		}
		if sq.Author != "" {
			b.WriteString(" AND m.author = ?")
			args = append(args, sq.Author)
		}
		for _, pattern := range ascii {
			b.WriteString(" AND LOWER(m.body) LIKE ? ESCAPE '!'")
			args = append(args, pattern)
		}
		// Apply the requested limit to matches, never to the first
		// batch of candidates. Cursor pages bound memory for long bodies.
		before, remaining := sq.BeforeID, sq.Limit
		for remaining > 0 {
			query, params := b.String(), args
			if before > 0 {
				query += " AND m.id < ?"
				params = append(params, before)
			}
			batch := remaining
			if len(unicode) != 0 {
				batch = 100
			}
			got, err := s.msgs(ctx, s, query+" ORDER BY m.id DESC LIMIT ?", append(params, batch)...)
			if err != nil {
				return nil, err
			}
		next:
			for _, m := range got {
				if len(unicode) > 0 {
					text := strings.ToLower(m.Text)
					for _, term := range unicode {
						if !strings.Contains(text, term) {
							continue next
						}
					}
				}
				all = append(all, m)
				remaining--
				if remaining == 0 {
					break
				}
			}
			if len(got) < batch {
				break
			}
			before = got[len(got)-1].ID
		}
	}
	if len(sq.Convs) > 200 && len(all) > 1 {
		slices.SortFunc(all, func(a, b store.Message) int {
			if a.ID > b.ID {
				return -1
			}
			if a.ID < b.ID {
				return 1
			}
			return 0
		})
		if len(all) > sq.Limit {
			all = all[:sq.Limit]
		}
	}
	return all, nil
}

// PinMessage implements store.Store.
func (s *Store) PinMessage(ctx context.Context, conv, msgID int64, by string, at time.Time) error {
	return s.tx(ctx, func(t *txn) error {
		// Touch the conversation row so concurrent pins on one conversation serialize
		// and never exceed store.MaxPins.
		if _, err := t.exec(ctx, "UPDATE conversations SET last_seq = last_seq WHERE id = ?", conv); err != nil {
			return err
		}
		var mConv int64
		if err := t.row(ctx, "SELECT conv FROM messages WHERE id = ?", msgID).Scan(&mConv); err != nil {
			return notFound(err)
		}
		if mConv != conv {
			return store.ErrNotFound
		}
		var existing int64
		err := t.row(ctx, "SELECT msg FROM pins WHERE conv = ? AND msg = ?", conv, msgID).Scan(&existing)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var n int
		if err := t.row(ctx, "SELECT count(*) FROM pins WHERE conv = ?", conv).Scan(&n); err != nil {
			return err
		}
		if n >= store.MaxPins {
			return store.ErrTooManyPins
		}
		_, err = t.exec(ctx, "INSERT INTO pins (conv, msg, pinned_by, pinned_at) VALUES (?, ?, ?, ?)",
			conv, msgID, by, ms(at))
		return err
	})
}

// UnpinMessage implements store.Store.
func (s *Store) UnpinMessage(ctx context.Context, conv, msgID int64) error {
	return s.tx(ctx, func(t *txn) error {
		_, err := t.exec(ctx, "DELETE FROM pins WHERE conv = ? AND msg = ?", conv, msgID)
		return err
	})
}

// PinnedMessages implements store.Store.
func (s *Store) PinnedMessages(ctx context.Context, conv int64) ([]store.Pin, error) {
	rows, err := s.query(ctx, "SELECT "+msgCols+`, p.pinned_by, p.pinned_at
		FROM pins p JOIN messages m ON m.id = p.msg`+threadJoin+`
		WHERE p.conv = ? ORDER BY m.seq ASC`, conv)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Pin
	for rows.Next() {
		var p store.Pin
		var pinnedAt int64
		if p.Message, err = scanMsg(rows, &p.PinnedBy, &pinnedAt); err != nil {
			return nil, err
		}
		p.PinnedAt = fromMS(pinnedAt)
		out = append(out, p)
	}
	return out, rows.Err()
}

// PinCounts implements store.Store.
func (s *Store) PinCounts(ctx context.Context) (map[int64]int, error) {
	rows, err := s.query(ctx, "SELECT conv, count(*) FROM pins GROUP BY conv")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[int64]int{}
	for rows.Next() {
		var conv int64
		var n int
		if err := rows.Scan(&conv, &n); err != nil {
			return nil, err
		}
		counts[conv] = n
	}
	return counts, rows.Err()
}

// NoticeCounts implements store.Store. No message bodies are loaded.
func (s *Store) NoticeCounts(ctx context.Context, name string) (map[int64]int, int64, error) {
	rows, err := s.query(ctx, "SELECT conv, count(*), max(msg) FROM notices WHERE name = ? AND acked = 0 GROUP BY conv", name)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	counts := make(map[int64]int)
	var last int64
	for rows.Next() {
		var conv, id int64
		var n int
		if err := rows.Scan(&conv, &n, &id); err != nil {
			return nil, 0, err
		}
		counts[conv] = n
		last = max(last, id)
	}
	return counts, last, rows.Err()
}

// PendingNotices implements store.Store.
func (s *Store) PendingNotices(ctx context.Context, name string, limit int) ([]store.NoticeMessage, error) {
	return s.PendingNoticesAfter(ctx, name, 0, 0, limit)
}

// PendingNoticesAfter implements store.Store.
func (s *Store) PendingNoticesAfter(ctx context.Context, name string, conv, afterID int64, limit int) ([]store.NoticeMessage, error) {
	q := "SELECT " + msgCols + `, n.kind FROM notices n JOIN messages m ON m.id = n.msg` + threadJoin + `
		WHERE n.name = ? AND n.acked = 0 AND n.msg > ?`
	args := []any{name, afterID}
	if conv != 0 {
		q += " AND n.conv = ?"
		args = append(args, conv)
	}
	rows, err := s.query(ctx, q+" ORDER BY n.msg LIMIT ?", append(args, limit)...)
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
	return s.msgs(ctx, s, selectMessages+`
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
		for rest := notices; len(rest) > 0; {
			chunk := rest[:min(len(rest), 200)]
			rest = rest[len(chunk):]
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
