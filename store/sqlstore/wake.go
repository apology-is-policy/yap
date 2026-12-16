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
	var state int
	err := s.tx(ctx, func(t *txn) error {
		state = store.WaiterSuperseded
		// Hold the row while deciding: another waiter of this session may
		// be registering at the same moment.
		if _, err := t.exec(ctx, "UPDATE waiters SET seen = seen WHERE name = ? AND sess = ?", name, session); err != nil {
			return err
		}
		var prev string
		var prevStarted int64
		err := t.row(ctx, "SELECT waiter, started FROM waiters WHERE name = ? AND sess = ?", name, session).Scan(&prev, &prevStarted)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// If another waiter registers first, the INSERT violates the
			// key, and this one runs again.
			if _, err := t.exec(ctx, "INSERT INTO waiters (name, sess, waiter, started, seen) VALUES (?, ?, ?, ?, ?)",
				name, session, id, started, ms(at)); err != nil {
				return err
			}
			state = store.WaiterCurrent
			return nil
		case err != nil:
			return err
		case prevStarted > started || (prevStarted == started && prev > id):
			return nil // the newer waiter wins: later start, then the larger ID
		}
		if _, err := t.exec(ctx, "UPDATE waiters SET waiter = ?, started = ?, seen = ? WHERE name = ? AND sess = ?",
			id, started, ms(at), name, session); err != nil {
			return err
		}
		state = store.WaiterCurrent
		if prev != id {
			t.emit(store.Event{Kind: store.EvWaiter, Name: name})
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
	rows, err := s.query(ctx, `SELECT msg, kind FROM notices WHERE name = ? AND wake = ? AND acked = 0 AND created >= ?
		ORDER BY msg`, name, store.WakePending, ms(since))
	if err != nil {
		return nil, err
	}
	type pending struct {
		msg  int64
		kind string
	}
	var ps []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.msg, &p.kind); err != nil {
			rows.Close()
			return nil, err
		}
		ps = append(ps, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []store.NoticeMessage
	for _, p := range ps {
		won, err := s.claim(ctx, name, session, p.msg, at)
		if err == nil && won {
			var m store.Message
			if m, err = s.Message(ctx, p.msg); err == nil {
				out = append(out, store.NoticeMessage{Message: m, Kind: p.kind})
			}
		}
		if err != nil {
			if len(out) > 0 {
				return out, nil // deliver what was claimed; the error comes back next time
			}
			return nil, err
		}
	}
	return out, nil
}

// claim marks one pending notice as woken by session. Of waiters claiming
// at once, exactly one finds it pending and gets true.
func (s *Store) claim(ctx context.Context, name, session string, msg int64, at time.Time) (bool, error) {
	var won bool
	err := s.tx(ctx, func(t *txn) error {
		won = false
		// Hold the notice while deciding: other waiters may claim it at the
		// same moment.
		if _, err := t.exec(ctx, "UPDATE notices SET wake = wake WHERE name = ? AND msg = ?", name, msg); err != nil {
			return err
		}
		var wake string
		var acked int
		err := t.row(ctx, "SELECT wake, acked FROM notices WHERE name = ? AND msg = ?", name, msg).Scan(&wake, &acked)
		switch {
		case errors.Is(err, sql.ErrNoRows) || err == nil && (wake != store.WakePending || acked != 0):
			return nil // gone, claimed or read
		case err != nil:
			return err
		}
		if _, err := t.exec(ctx, "UPDATE notices SET wake = ?, woken_at = ?, woken_session = ? WHERE name = ? AND msg = ?",
			store.WakeDone, ms(at), session, name, msg); err != nil {
			return err
		}
		won = true
		return nil
	})
	return won, err
}
