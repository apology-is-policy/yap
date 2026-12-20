package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/apology-is-policy/yap/store"
)

// State implements store.Store.
func (s *Store) State(ctx context.Context, ns, key string) (store.StateEntry, error) {
	var raw string
	var updated int64
	err := s.row(ctx, "SELECT val, updated FROM ext_state WHERE ns = ? AND k = ?", ns, key).Scan(&raw, &updated)
	if err != nil {
		return store.StateEntry{}, notFound(err)
	}
	return store.StateEntry{
		Namespace: ns,
		Key:       key,
		Value:     []byte(raw),
		Updated:   fromMS(updated),
	}, nil
}

// States implements store.Store.
func (s *Store) States(ctx context.Context, ns string) ([]store.StateEntry, error) {
	rows, err := s.query(ctx, "SELECT k, val, updated FROM ext_state WHERE ns = ? ORDER BY k", ns)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.StateEntry
	for rows.Next() {
		var k, raw string
		var updated int64
		if err := rows.Scan(&k, &raw, &updated); err != nil {
			return nil, err
		}
		out = append(out, store.StateEntry{
			Namespace: ns,
			Key:       k,
			Value:     []byte(raw),
			Updated:   fromMS(updated),
		})
	}
	return out, rows.Err()
}

// UpdateState implements store.Store.
func (s *Store) UpdateState(ctx context.Context, ns, key string, at time.Time, fn func(cur []byte) ([]byte, error)) ([]byte, error) {
	var out []byte
	err := s.tx(ctx, func(t *txn) error {
		out = nil
		// Touch the row first so a database with locks holds other writers of
		// this key until COMMIT, and one with optimistic concurrency checks it.
		if _, err := t.exec(ctx, "UPDATE ext_state SET updated = updated WHERE ns = ? AND k = ?", ns, key); err != nil {
			return err
		}
		var raw string
		var cur []byte
		exists := true
		err := t.row(ctx, "SELECT val FROM ext_state WHERE ns = ? AND k = ?", ns, key).Scan(&raw)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			exists = false
		case err != nil:
			return err
		default:
			cur = []byte(raw)
		}
		next, err := fn(slices.Clone(cur))
		if err != nil {
			return err
		}
		ts := ms(at)
		if next == nil {
			if !exists {
				return nil
			}
			if _, err := t.exec(ctx, "DELETE FROM ext_state WHERE ns = ? AND k = ?", ns, key); err != nil {
				return err
			}
			t.emit(store.Event{Kind: store.EvState, Name: ns})
			return nil
		}
		if !exists {
			// If another transaction inserted the same key meanwhile, the
			// primary key fails as retryable, and the retry finds the row.
			if _, err := t.exec(ctx, "INSERT INTO ext_state (ns, k, val, updated) VALUES (?, ?, ?, ?)",
				ns, key, string(next), ts); err != nil {
				return err
			}
		} else {
			if _, err := t.exec(ctx, "UPDATE ext_state SET val = ?, updated = ? WHERE ns = ? AND k = ?",
				string(next), ts, ns, key); err != nil {
				return err
			}
		}
		t.emit(store.Event{Kind: store.EvState, Name: ns})
		out = slices.Clone(next)
		return nil
	})
	return out, err
}
