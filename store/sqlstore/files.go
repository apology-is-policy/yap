package sqlstore

import (
	"context"
	"time"

	"github.com/apology-is-policy/yap/store"
)

const fileCols = "id, conv, sender, person, recipient, fname, nbytes, sha, up_key, down_key, fstate, created, expires, up_seen, down_seen, holder, holder_url, done_at"

func scanFile(sc interface{ Scan(...any) error }) (store.File, error) {
	var f store.File
	var created, expires, up, down, done int64
	err := sc.Scan(&f.ID, &f.Conv, &f.From, &f.Person, &f.To, &f.Name, &f.Size, &f.SHA256, &f.UpKey, &f.DownKey,
		&f.State, &created, &expires, &up, &down, &f.Holder, &f.HolderURL, &done)
	f.Created, f.Expires, f.UpSeen, f.DownSeen, f.Done = fromMS(created), fromMS(expires), fromMS(up), fromMS(down), fromMS(done)
	return f, notFound(err)
}

// OfferFile implements store.Store.
func (s *Store) OfferFile(ctx context.Context, f store.File) (store.File, error) {
	if f.State == "" {
		f.State = store.FileOffered
	}
	err := s.tx(ctx, func(t *txn) error {
		id, err := t.nextID(ctx, "file")
		if err != nil {
			return err
		}
		f.ID = id
		_, err = t.exec(ctx, "INSERT INTO files ("+fileCols+") VALUES ("+placeholders(18)+")",
			f.ID, f.Conv, f.From, f.Person, f.To, f.Name, f.Size, f.SHA256, f.UpKey, f.DownKey,
			f.State, ms(f.Created), ms(f.Expires), ms(f.UpSeen), ms(f.DownSeen), f.Holder, f.HolderURL, ms(f.Done))
		return err
	})
	return f, err
}

// File implements store.Store.
func (s *Store) File(ctx context.Context, id int64) (store.File, error) {
	return scanFile(s.row(ctx, "SELECT "+fileCols+" FROM files WHERE id = ?", id))
}

// FilesTo implements store.Store.
func (s *Store) FilesTo(ctx context.Context, name string, now time.Time) ([]store.File, error) {
	rows, err := s.query(ctx, "SELECT "+fileCols+" FROM files WHERE recipient = ? AND fstate = ? AND expires > ? ORDER BY id",
		name, store.FileOffered, ms(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.File
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// RecentFiles implements store.Store.
func (s *Store) RecentFiles(ctx context.Context, limit int) ([]store.File, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.query(ctx, "SELECT "+fileCols+" FROM files ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.File
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// UpdateFile implements store.Store.
func (s *Store) UpdateFile(ctx context.Context, id int64, fn func(f *store.File) error) (store.File, error) {
	var out store.File
	err := s.tx(ctx, func(t *txn) error {
		// Hold the row while fn decides: the sender's and the recipient's
		// sides change it at the same moment, and neither may lose the
		// other's change.
		if _, err := t.exec(ctx, "UPDATE files SET fstate = fstate WHERE id = ?", id); err != nil {
			return err
		}
		f, err := scanFile(t.row(ctx, "SELECT "+fileCols+" FROM files WHERE id = ?", id))
		if err != nil {
			return err
		}
		g := f
		if err := fn(&g); err != nil {
			return err
		}
		g.ID, g.Conv, g.From, g.Person, g.To, g.Name, g.Created = f.ID, f.Conv, f.From, f.Person, f.To, f.Name, f.Created
		_, err = t.exec(ctx, `UPDATE files SET nbytes = ?, sha = ?, up_key = ?, down_key = ?, fstate = ?, expires = ?,
  up_seen = ?, down_seen = ?, holder = ?, holder_url = ?, done_at = ? WHERE id = ?`,
			g.Size, g.SHA256, g.UpKey, g.DownKey, g.State, ms(g.Expires), ms(g.UpSeen), ms(g.DownSeen),
			g.Holder, g.HolderURL, ms(g.Done), id)
		out = g
		return err
	})
	return out, err
}
