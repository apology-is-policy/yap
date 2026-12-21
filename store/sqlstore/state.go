package sqlstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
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
	// At READ COMMITTED, an UPDATE that finds no row takes no lock. A
	// subsequent SELECT could see a concurrent insert and update it from
	// an unlocked value. Reserve the key before reading, even if absent.
	// Hash the pair to fit one metadata key. The reservation is inserted
	// and removed in the same transaction, so it cannot survive a crash.
	lock := fmt.Sprintf("state-%x", sha256.Sum256([]byte(ns+"\x00"+key)))
	err := s.tx(ctx, func(t *txn) error {
		out = nil
		if _, err := t.exec(ctx, "INSERT INTO meta (k, v) VALUES (?, 'state')", lock); err != nil {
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
		switch {
		case next == nil && !exists:
			// A missing key stays missing without notifying subscribers.
		case next == nil:
			_, err = t.exec(ctx, "DELETE FROM ext_state WHERE ns = ? AND k = ?", ns, key)
		case !exists:
			_, err = t.exec(ctx, "INSERT INTO ext_state (ns, k, val, updated) VALUES (?, ?, ?, ?)",
				ns, key, string(next), ms(at))
		default:
			_, err = t.exec(ctx, "UPDATE ext_state SET val = ?, updated = ? WHERE ns = ? AND k = ?",
				string(next), ms(at), ns, key)
		}
		if err != nil {
			return err
		}
		if _, err := t.exec(ctx, "DELETE FROM meta WHERE k = ?", lock); err != nil {
			return err
		}
		if exists || next != nil {
			t.emit(store.Event{Kind: store.EvState, Name: ns})
		}
		out = slices.Clone(next)
		return nil
	})
	return out, err
}
