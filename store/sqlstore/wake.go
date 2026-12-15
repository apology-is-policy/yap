package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/apology-is-policy/yap/store"
)

// RegisterWaiter implements store.Store.
func (s *Store) RegisterWaiter(ctx context.Context, name, session, id string, started int64, at time.Time) (int, error) {
	state := store.WaiterSuperseded
	err := s.tx(ctx, func(t *txn) error {
		var prev string
		err := t.row(ctx, "SELECT waiter FROM waiters WHERE name = ? AND sess = ?", name, session).Scan(&prev)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// The newer waiter wins: later start, then the larger ID.
		if _, err := t.exec(ctx, `INSERT INTO waiters (name, sess, waiter, started, seen) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (name, sess) DO UPDATE SET waiter = excluded.waiter, started = excluded.started, seen = excluded.seen
			WHERE waiters.started < excluded.started
			   OR (waiters.started = excluded.started AND waiters.waiter <= excluded.waiter)`,
			name, session, id, started, ms(at)); err != nil {
			return err
		}
		var now string
		if err := t.row(ctx, "SELECT waiter FROM waiters WHERE name = ? AND sess = ?", name, session).Scan(&now); err != nil {
			return err
		}
		if now == id {
			state = store.WaiterCurrent
			if prev != "" && prev != id {
				t.emit(store.Event{Kind: store.EvWaiter, Name: name})
			}
		}
		return nil
	})
	return state, err
}

// WaiterState implements store.Store.
func (s *Store) WaiterState(ctx context.Context, name, session, id string) (int, error) {
	var cur string
	err := s.row(ctx, "SELECT waiter FROM waiters WHERE name = ? AND sess = ?", name, session).Scan(&cur)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if cur == id {
		return store.WaiterCurrent, nil
	}
	return store.WaiterSuperseded, nil
}

// Waiting implements store.Store.
func (s *Store) Waiting(ctx context.Context, name string, since time.Time) (bool, error) {
	var one int
	err := s.row(ctx, "SELECT 1 FROM waiters WHERE name = ? AND seen >= ? LIMIT 1", name, ms(since)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ClaimWakes implements store.Store.
func (s *Store) ClaimWakes(ctx context.Context, name, session string, since, at time.Time) ([]store.NoticeMessage, error) {
	var out []store.NoticeMessage
	err := s.tx(ctx, func(t *txn) error {
		// One conditional update: of two waiters claiming at once, each
		// notice goes to exactly one.
		rows, err := t.query(ctx, `UPDATE notices SET wake = ?, woken_at = ?, woken_session = ?
			WHERE name = ? AND wake = ? AND acked = 0 AND created >= ? RETURNING msg, kind`,
			store.WakeDone, ms(at), session, name, store.WakePending, ms(since))
		if err != nil {
			return err
		}
		type claimed struct {
			msg  int64
			kind string
		}
		var cs []claimed
		for rows.Next() {
			var c claimed
			if err := rows.Scan(&c.msg, &c.kind); err != nil {
				rows.Close()
				return err
			}
			cs = append(cs, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, c := range cs {
			m, err := scanMsg(t.row(ctx, "SELECT "+msgCols+" FROM messages m WHERE m.id = ?", c.msg))
			if err != nil {
				return err
			}
			out = append(out, store.NoticeMessage{Message: m, Kind: c.kind})
		}
		return nil
	})
	return out, err
}
