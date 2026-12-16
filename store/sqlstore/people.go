package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/apology-is-policy/yap/store"
)

const personCols = "id, username, display, person, grps, handle, first_seen, last_seen"

func scanPerson(sc interface{ Scan(...any) error }) (store.Person, error) {
	var p store.Person
	var person int
	var grps string
	var first, last int64
	if err := sc.Scan(&p.ID, &p.User, &p.Display, &person, &grps, &p.Handle, &first, &last); err != nil {
		return p, err
	}
	p.Person = person != 0
	p.Groups = strings.Fields(grps)
	p.FirstSeen, p.LastSeen = fromMS(first), fromMS(last)
	return p, nil
}

// SeePerson implements store.Store.
func (s *Store) SeePerson(ctx context.Context, p store.Person, at time.Time) (store.Person, error) {
	var out store.Person
	err := s.tx(ctx, func(t *txn) error {
		grps := strings.Join(p.Groups, " ")
		// A person seen before is updated.
		if _, err := t.exec(ctx, `UPDATE people SET username = ?, display = ?, person = ?, grps = ?, last_seen = ?
			WHERE id = ?`, p.User, p.Display, b2i(p.Person), grps, ms(at), p.ID); err != nil {
			return err
		}
		var err error
		out, err = scanPerson(t.row(ctx, "SELECT "+personCols+" FROM people WHERE id = ?", p.ID))
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// A new person gets a handle. If another transaction adds them
		// first, the INSERT violates the key, and this one runs again.
		handle, err := t.reserveHandle(ctx, p.Handle, p.ID, at)
		if err != nil {
			return err
		}
		if _, err := t.exec(ctx, `INSERT INTO people (`+personCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			p.ID, p.User, p.Display, b2i(p.Person), grps, handle, ms(at), ms(at)); err != nil {
			return err
		}
		out = p
		out.Handle, out.FirstSeen, out.LastSeen = handle, fromMS(ms(at)), fromMS(ms(at))
		return nil
	})
	return out, err
}

// reserveHandle gives a new person a name: base if it is free or held by
// another person's agent, else base-2, base-3 and so on.
func (t *txn) reserveHandle(ctx context.Context, base, person string, at time.Time) (string, error) {
	if base == "" {
		return "", fmt.Errorf("a person needs a handle")
	}
	for i := 1; i <= 100; i++ {
		cand := base
		if i > 1 {
			suffix := "-" + strconv.Itoa(i)
			if len(base)+len(suffix) > 40 {
				cand = strings.TrimRight(base[:40-len(suffix)], "-_") + suffix
			} else {
				cand = base + suffix
			}
		}
		// Hold the name while deciding: its agent may be releasing it.
		if _, err := t.exec(ctx, "UPDATE names SET last_active = last_active WHERE name = ?", cand); err != nil {
			return "", err
		}
		var kind string
		err := t.row(ctx, "SELECT kind FROM names WHERE name = ?", cand).Scan(&kind)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// If another transaction takes the name first, the INSERT
			// violates the key, and this one runs again.
			if _, err := t.exec(ctx, `INSERT INTO names (`+nameCols+`) VALUES (?, ?, ?, ?, ?)`,
				cand, person, store.KindPerson, ms(at), ms(at)); err != nil {
				return "", err
			}
			return cand, nil
		case err != nil:
			return "", err
		case kind == store.KindAgent:
			// A person's username is reserved for them: the agent gives it up.
			if err := t.dropNameState(ctx, cand); err != nil {
				return "", err
			}
			if _, err := t.exec(ctx, `UPDATE names SET owner = ?, kind = ?, created = ?, last_active = ? WHERE name = ?`,
				person, store.KindPerson, ms(at), ms(at), cand); err != nil {
				return "", err
			}
			return cand, nil
		}
	}
	return "", fmt.Errorf("no free handle for %q", base)
}

// dropNameState drops what a name follows, its notices and its waiters.
func (t *txn) dropNameState(ctx context.Context, name string) error {
	for _, q := range []string{
		"DELETE FROM follows WHERE name = ?",
		"DELETE FROM notices WHERE name = ?",
		"DELETE FROM waiters WHERE name = ?",
	} {
		if _, err := t.exec(ctx, q, name); err != nil {
			return err
		}
	}
	return nil
}

// Person implements store.Store.
func (s *Store) Person(ctx context.Context, id string) (store.Person, error) {
	p, err := scanPerson(s.row(ctx, "SELECT "+personCols+" FROM people WHERE id = ?", id))
	return p, notFound(err)
}

const nameCols = "name, owner, kind, created, last_active"

func scanName(sc interface{ Scan(...any) error }) (store.Name, error) {
	var n store.Name
	var created, active int64
	err := sc.Scan(&n.Name, &n.Owner, &n.Kind, &created, &active)
	n.Created, n.LastActive = fromMS(created), fromMS(active)
	return n, err
}

// ClaimName implements store.Store.
func (s *Store) ClaimName(ctx context.Context, name, owner string, at time.Time) (store.Name, error) {
	var n store.Name
	err := s.tx(ctx, func(t *txn) error {
		// No row is held: an answer from a row that changes meanwhile is the
		// answer of a claim made just before the change.
		var err error
		n, err = scanName(t.row(ctx, "SELECT "+nameCols+" FROM names WHERE name = ?", name))
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// If another transaction claims the name first, the INSERT
			// violates the key, and this one runs again.
			if _, err := t.exec(ctx, `INSERT INTO names (`+nameCols+`) VALUES (?, ?, ?, ?, ?)`,
				name, owner, store.KindAgent, ms(at), ms(at)); err != nil {
				return err
			}
			n = store.Name{Name: name, Owner: owner, Kind: store.KindAgent, Created: fromMS(ms(at)), LastActive: fromMS(ms(at))}
			return nil
		case err != nil:
			return err
		case n.Owner != owner:
			return store.ErrTaken
		}
		// Record activity at most once a minute.
		if at.Sub(n.LastActive) >= time.Minute {
			if _, err := t.exec(ctx, "UPDATE names SET last_active = ? WHERE name = ?", ms(at), name); err != nil {
				return err
			}
			n.LastActive = at.UTC().Truncate(time.Millisecond)
		}
		return nil
	})
	return n, err
}

// LookupName implements store.Store.
func (s *Store) LookupName(ctx context.Context, name string) (store.Name, store.Person, error) {
	n, err := scanName(s.row(ctx, "SELECT "+nameCols+" FROM names WHERE name = ?", name))
	if err != nil {
		return n, store.Person{}, notFound(err)
	}
	p, err := s.Person(ctx, n.Owner)
	return n, p, err
}

// Names implements store.Store.
func (s *Store) Names(ctx context.Context) ([]store.Name, error) {
	rows, err := s.query(ctx, "SELECT "+nameCols+" FROM names ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Name
	for rows.Next() {
		n, err := scanName(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ReleaseName implements store.Store.
func (s *Store) ReleaseName(ctx context.Context, name string) error {
	return s.tx(ctx, func(t *txn) error {
		// Hold the name while deciding: a person may be taking it over.
		if _, err := t.exec(ctx, "UPDATE names SET last_active = last_active WHERE name = ?", name); err != nil {
			return err
		}
		var kind string
		err := t.row(ctx, "SELECT kind FROM names WHERE name = ?", name).Scan(&kind)
		switch {
		case errors.Is(err, sql.ErrNoRows) || err == nil && kind != store.KindAgent:
			return store.ErrNotFound
		case err != nil:
			return err
		}
		if _, err := t.exec(ctx, "DELETE FROM names WHERE name = ?", name); err != nil {
			return err
		}
		return t.dropNameState(ctx, name)
	})
}
