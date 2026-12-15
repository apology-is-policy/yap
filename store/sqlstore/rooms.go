package sqlstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"sort"
	"strings"
	"time"

	"github.com/apology-is-policy/yap/store"
)

const convCols = "id, kind, name, dkey, topic, private, standing, members, quiet, archived, created_by, created_at, last_seq"

func scanConv(sc interface{ Scan(...any) error }) (store.Conversation, error) {
	var c store.Conversation
	var name, dkey sql.NullString
	var private, standing, quiet, archived int
	var members string
	var created int64
	err := sc.Scan(&c.ID, &c.Kind, &name, &dkey, &c.Topic, &private, &standing, &members, &quiet, &archived,
		&c.CreatedBy, &created, &c.LastSeq)
	c.Name = name.String
	c.Private, c.Standing, c.Quiet, c.Archived = private != 0, standing != 0, quiet != 0, archived != 0
	c.Members = strings.Fields(members)
	c.CreatedAt = fromMS(created)
	return c, err
}

func (s *Store) convs(ctx context.Context, q querier, query string, args ...any) ([]store.Conversation, error) {
	rows, err := q.QueryContext(ctx, s.q(query), args...)
	if err != nil {
		return nil, err
	}
	var out []store.Conversation
	for rows.Next() {
		c, err := scanConv(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Kind == store.Direct {
			if out[i].Participants, err = s.participants(ctx, q, out[i].ID); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func (s *Store) participants(ctx context.Context, q querier, conv int64) ([]store.Participant, error) {
	rows, err := q.QueryContext(ctx, s.q("SELECT name, person FROM participants WHERE conv = ? ORDER BY name"), conv)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Participant
	for rows.Next() {
		var p store.Participant
		if err := rows.Scan(&p.Name, &p.Person); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) conv(ctx context.Context, q querier, query string, args ...any) (store.Conversation, error) {
	cs, err := s.convs(ctx, q, query, args...)
	if err != nil {
		return store.Conversation{}, err
	}
	if len(cs) == 0 {
		return store.Conversation{}, store.ErrNotFound
	}
	return cs[0], nil
}

// SyncStandingRooms implements store.Store.
func (s *Store) SyncStandingRooms(ctx context.Context, rooms []store.Conversation, at time.Time) error {
	return s.tx(ctx, func(t *txn) error {
		names := make([]any, 0, len(rooms))
		for _, r := range rooms {
			names = append(names, r.Name)
			if _, err := t.exec(ctx, `INSERT INTO conversations
				(kind, name, dkey, topic, private, standing, members, quiet, archived, created_by, created_at, last_seq)
				VALUES (?, ?, NULL, ?, ?, 1, ?, ?, 0, '', ?, 0)
				ON CONFLICT (name) DO UPDATE SET topic = excluded.topic, private = excluded.private, standing = 1,
					members = excluded.members, quiet = excluded.quiet, archived = 0`,
				store.Room, r.Name, r.Topic, b2i(r.Private), strings.Join(r.Members, " "), b2i(r.Quiet), ms(at)); err != nil {
				return err
			}
		}
		q := "UPDATE conversations SET standing = 0, archived = 1 WHERE kind = ? AND standing = 1"
		args := []any{store.Room}
		if len(names) > 0 {
			q += " AND name NOT IN (" + placeholders(len(names)) + ")"
			args = append(args, names...)
		}
		_, err := t.exec(ctx, q, args...)
		return err
	})
}

// CreateRoom implements store.Store.
func (s *Store) CreateRoom(ctx context.Context, c store.Conversation) (store.Conversation, error) {
	var out store.Conversation
	err := s.tx(ctx, func(t *txn) error {
		res, err := t.exec(ctx, `INSERT INTO conversations
			(kind, name, dkey, topic, private, standing, members, quiet, archived, created_by, created_at, last_seq)
			VALUES (?, ?, NULL, ?, ?, 0, '', ?, 0, ?, ?, 0) ON CONFLICT (name) DO NOTHING`,
			store.Room, c.Name, c.Topic, b2i(c.Private), b2i(c.Quiet), c.CreatedBy, ms(c.CreatedAt))
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return store.ErrExists
		}
		out, err = s.conv(ctx, t.tx, "SELECT "+convCols+" FROM conversations WHERE name = ?", c.Name)
		return err
	})
	return out, err
}

// RoomByName implements store.Store.
func (s *Store) RoomByName(ctx context.Context, name string) (store.Conversation, error) {
	return s.conv(ctx, s.db, "SELECT "+convCols+" FROM conversations WHERE kind = ? AND name = ?", store.Room, name)
}

// Conversation implements store.Store.
func (s *Store) Conversation(ctx context.Context, id int64) (store.Conversation, error) {
	return s.conv(ctx, s.db, "SELECT "+convCols+" FROM conversations WHERE id = ?", id)
}

// Rooms implements store.Store.
func (s *Store) Rooms(ctx context.Context) ([]store.Conversation, error) {
	return s.convs(ctx, s.db, "SELECT "+convCols+" FROM conversations WHERE kind = ? ORDER BY name", store.Room)
}

func directKey(ps []store.Participant) string {
	h := sha256.New()
	for _, p := range ps {
		h.Write([]byte(p.Name))
		h.Write([]byte{0})
		h.Write([]byte(p.Person))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// DirectConversation implements store.Store.
func (s *Store) DirectConversation(ctx context.Context, parts []store.Participant, create bool, at time.Time) (store.Conversation, error) {
	ps := append([]store.Participant(nil), parts...)
	sort.Slice(ps, func(i, j int) bool { return ps[i].Name < ps[j].Name })
	key := directKey(ps)
	c, err := s.conv(ctx, s.db, "SELECT "+convCols+" FROM conversations WHERE dkey = ?", key)
	if err == nil || err != store.ErrNotFound || !create {
		return c, err
	}
	err = s.tx(ctx, func(t *txn) error {
		if _, err := t.exec(ctx, `INSERT INTO conversations
			(kind, name, dkey, topic, private, standing, members, quiet, archived, created_by, created_at, last_seq)
			VALUES (?, NULL, ?, '', 1, 0, '', 0, 0, '', ?, 0) ON CONFLICT (dkey) DO NOTHING`,
			store.Direct, key, ms(at)); err != nil {
			return err
		}
		var id int64
		if err := t.row(ctx, "SELECT id FROM conversations WHERE dkey = ?", key).Scan(&id); err != nil {
			return err
		}
		for _, p := range ps {
			if _, err := t.exec(ctx, "INSERT INTO participants (conv, name, person) VALUES (?, ?, ?) ON CONFLICT (conv, name) DO NOTHING",
				id, p.Name, p.Person); err != nil {
				return err
			}
			if _, err := t.exec(ctx, "INSERT INTO follows (name, conv, read_seq) VALUES (?, ?, 0) ON CONFLICT (name, conv) DO NOTHING",
				p.Name, id); err != nil {
				return err
			}
		}
		c, err = s.conv(ctx, t.tx, "SELECT "+convCols+" FROM conversations WHERE id = ?", id)
		return err
	})
	return c, err
}

// DirectConversationsOf implements store.Store.
func (s *Store) DirectConversationsOf(ctx context.Context, person string) ([]store.Conversation, error) {
	return s.convs(ctx, s.db, "SELECT "+convCols+
		" FROM conversations WHERE id IN (SELECT conv FROM participants WHERE person = ?) ORDER BY id", person)
}

func (s *Store) setFlag(ctx context.Context, col string, conv int64, v bool) error {
	res, err := s.exec(ctx, "UPDATE conversations SET "+col+" = ? WHERE id = ?", b2i(v), conv)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// SetArchived implements store.Store.
func (s *Store) SetArchived(ctx context.Context, conv int64, archived bool) error {
	return s.setFlag(ctx, "archived", conv, archived)
}

// SetQuiet implements store.Store.
func (s *Store) SetQuiet(ctx context.Context, conv int64, quiet bool) error {
	return s.setFlag(ctx, "quiet", conv, quiet)
}

// AddMember implements store.Store.
func (s *Store) AddMember(ctx context.Context, conv int64, person, by string, at time.Time) error {
	_, err := s.exec(ctx, `INSERT INTO members (conv, person, added_by, added_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (conv, person) DO NOTHING`, conv, person, by, ms(at))
	return err
}

// IsMember implements store.Store.
func (s *Store) IsMember(ctx context.Context, conv int64, person string) (bool, error) {
	var one int
	err := s.row(ctx, "SELECT 1 FROM members WHERE conv = ? AND person = ?", conv, person).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// Members implements store.Store.
func (s *Store) Members(ctx context.Context, conv int64) ([]string, error) {
	rows, err := s.query(ctx, "SELECT person FROM members WHERE conv = ? ORDER BY added_at, person", conv)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Follow implements store.Store.
func (s *Store) Follow(ctx context.Context, name string, conv int64) error {
	_, err := s.exec(ctx, `INSERT INTO follows (name, conv, read_seq)
		SELECT ?, id, last_seq FROM conversations WHERE id = ?
		ON CONFLICT (name, conv) DO NOTHING`, name, conv)
	return err
}

// Unfollow implements store.Store.
func (s *Store) Unfollow(ctx context.Context, name string, conv int64) error {
	_, err := s.exec(ctx, "DELETE FROM follows WHERE name = ? AND conv = ?", name, conv)
	return err
}

// Follows implements store.Store.
func (s *Store) Follows(ctx context.Context, name string) ([]store.Follow, error) {
	rows, err := s.query(ctx, `SELECT f.conv, f.read_seq, c.last_seq FROM follows f
		JOIN conversations c ON c.id = f.conv WHERE f.name = ? ORDER BY f.conv`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Follow
	for rows.Next() {
		var f store.Follow
		if err := rows.Scan(&f.Conv, &f.ReadSeq, &f.LastSeq); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
