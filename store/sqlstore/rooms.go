package sqlstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/apology-is-policy/yap/store"
)

const convCols = "id, kind, name, topic, private, standing, members, quiet, archived, created_by, created_at, last_seq"

// roomKey and directKey give the unique key of a conversation.
func roomKey(name string) string { return "r:" + name }

func directKey(ps []store.Participant) string {
	h := sha256.New()
	for _, p := range ps {
		h.Write([]byte(p.Name))
		h.Write([]byte{0})
		h.Write([]byte(p.Person))
		h.Write([]byte{'\n'})
	}
	return "d:" + hex.EncodeToString(h.Sum(nil))
}

func scanConv(sc interface{ Scan(...any) error }) (store.Conversation, error) {
	var c store.Conversation
	var private, standing, quiet, archived int
	var members string
	var created int64
	err := sc.Scan(&c.ID, &c.Kind, &c.Name, &c.Topic, &private, &standing, &members, &quiet, &archived,
		&c.CreatedBy, &created, &c.LastSeq)
	c.Private, c.Standing, c.Quiet, c.Archived = private != 0, standing != 0, quiet != 0, archived != 0
	c.Members = strings.Fields(members)
	c.CreatedAt = fromMS(created)
	return c, err
}

func (s *Store) convs(ctx context.Context, q querier, query string, args ...any) ([]store.Conversation, error) {
	rows, err := q.query(ctx, query, args...)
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
	rows, err := q.query(ctx, "SELECT name, person FROM participants WHERE conv = ? ORDER BY name", conv)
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
			members := strings.Join(r.Members, " ")
			var id int64
			err := t.row(ctx, "SELECT id FROM conversations WHERE ukey = ?", roomKey(r.Name)).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				if id, err = t.nextID(ctx, "conv"); err != nil {
					return err
				}
				// If another replica creates the room first, the INSERT
				// violates the key, and this transaction runs again.
				if _, err := t.exec(ctx, `INSERT INTO conversations
					(id, ukey, kind, name, topic, private, standing, members, quiet, archived, created_by, created_at, last_seq)
					VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?, 0, '', ?, 0)`,
					id, roomKey(r.Name), store.Room, r.Name, r.Topic, b2i(r.Private), members, b2i(r.Quiet), ms(at)); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			if _, err := t.exec(ctx, `UPDATE conversations SET topic = ?, private = ?, standing = 1, members = ?, quiet = ?,
				archived = 0 WHERE id = ?`, r.Topic, b2i(r.Private), members, b2i(r.Quiet), id); err != nil {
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
		var one int
		err := t.row(ctx, "SELECT 1 FROM conversations WHERE ukey = ?", roomKey(c.Name)).Scan(&one)
		if err == nil {
			return store.ErrExists
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		id, err := t.nextID(ctx, "conv")
		if err != nil {
			return err
		}
		// If another transaction creates the room first, the INSERT violates
		// the key, and this one runs again and finds the room.
		if _, err := t.exec(ctx, `INSERT INTO conversations
			(id, ukey, kind, name, topic, private, standing, members, quiet, archived, created_by, created_at, last_seq)
			VALUES (?, ?, ?, ?, ?, ?, 0, '', ?, 0, ?, ?, 0)`,
			id, roomKey(c.Name), store.Room, c.Name, c.Topic, b2i(c.Private), b2i(c.Quiet), c.CreatedBy, ms(c.CreatedAt)); err != nil {
			return err
		}
		out, err = s.conv(ctx, t, "SELECT "+convCols+" FROM conversations WHERE id = ?", id)
		return err
	})
	return out, err
}

// RoomByName implements store.Store.
func (s *Store) RoomByName(ctx context.Context, name string) (store.Conversation, error) {
	return s.conv(ctx, s, "SELECT "+convCols+" FROM conversations WHERE ukey = ?", roomKey(name))
}

// Conversation implements store.Store.
func (s *Store) Conversation(ctx context.Context, id int64) (store.Conversation, error) {
	return s.conv(ctx, s, "SELECT "+convCols+" FROM conversations WHERE id = ?", id)
}

// Rooms implements store.Store.
func (s *Store) Rooms(ctx context.Context) ([]store.Conversation, error) {
	return s.convs(ctx, s, "SELECT "+convCols+" FROM conversations WHERE kind = ? ORDER BY name", store.Room)
}

// DirectConversation implements store.Store.
func (s *Store) DirectConversation(ctx context.Context, parts []store.Participant, create bool, at time.Time) (store.Conversation, error) {
	ps := append([]store.Participant(nil), parts...)
	sort.Slice(ps, func(i, j int) bool { return ps[i].Name < ps[j].Name })
	key := directKey(ps)
	c, err := s.conv(ctx, s, "SELECT "+convCols+" FROM conversations WHERE ukey = ?", key)
	if err == nil || err != store.ErrNotFound || !create {
		return c, err
	}
	err = s.tx(ctx, func(t *txn) error {
		var err error
		c, err = s.conv(ctx, t, "SELECT "+convCols+" FROM conversations WHERE ukey = ?", key)
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		id, err := t.nextID(ctx, "conv")
		if err != nil {
			return err
		}
		// If another transaction creates the conversation first, the INSERT
		// violates the key, and this one runs again and finds it.
		if _, err := t.exec(ctx, `INSERT INTO conversations
			(id, ukey, kind, name, topic, private, standing, members, quiet, archived, created_by, created_at, last_seq)
			VALUES (?, ?, ?, '', '', 1, 0, '', 0, 0, '', ?, 0)`,
			id, key, store.Direct, ms(at)); err != nil {
			return err
		}
		for i, p := range ps {
			if i > 0 && p.Name == ps[i-1].Name {
				continue
			}
			if _, err := t.exec(ctx, "INSERT INTO participants (conv, name, person) VALUES (?, ?, ?)",
				id, p.Name, p.Person); err != nil {
				return err
			}
			if _, err := t.exec(ctx, "INSERT INTO follows (name, conv, read_seq) VALUES (?, ?, 0)",
				p.Name, id); err != nil {
				return err
			}
		}
		c, err = s.conv(ctx, t, "SELECT "+convCols+" FROM conversations WHERE id = ?", id)
		return err
	})
	return c, err
}

// DirectConversationsOf implements store.Store.
func (s *Store) DirectConversationsOf(ctx context.Context, person string) ([]store.Conversation, error) {
	return s.convs(ctx, s, "SELECT "+convCols+
		" FROM conversations WHERE id IN (SELECT conv FROM participants WHERE person = ?) ORDER BY id", person)
}

func (s *Store) setFlag(ctx context.Context, col string, conv int64, v bool) error {
	return s.tx(ctx, func(t *txn) error {
		var one int
		if err := t.row(ctx, "SELECT 1 FROM conversations WHERE id = ?", conv).Scan(&one); err != nil {
			return notFound(err)
		}
		_, err := t.exec(ctx, "UPDATE conversations SET "+col+" = ? WHERE id = ?", b2i(v), conv)
		return err
	})
}

// SetArchived implements store.Store.
func (s *Store) SetArchived(ctx context.Context, conv int64, archived bool) error {
	return s.setFlag(ctx, "archived", conv, archived)
}

// SetQuiet implements store.Store.
func (s *Store) SetQuiet(ctx context.Context, conv int64, quiet bool) error {
	return s.setFlag(ctx, "quiet", conv, quiet)
}

// SetTopic implements store.Store.
func (s *Store) SetTopic(ctx context.Context, conv int64, topic string) error {
	return s.tx(ctx, func(t *txn) error {
		var one int
		if err := t.row(ctx, "SELECT 1 FROM conversations WHERE id = ?", conv).Scan(&one); err != nil {
			return notFound(err)
		}
		_, err := t.exec(ctx, "UPDATE conversations SET topic = ? WHERE id = ?", topic, conv)
		return err
	})
}

// AddMember implements store.Store.
func (s *Store) AddMember(ctx context.Context, conv int64, person, by string, at time.Time) error {
	return s.tx(ctx, func(t *txn) error {
		var one int
		err := t.row(ctx, "SELECT 1 FROM members WHERE conv = ? AND person = ?", conv, person).Scan(&one)
		if !errors.Is(err, sql.ErrNoRows) {
			return err // a member already, or a failure
		}
		// If another transaction adds them first, the INSERT violates the
		// key, and this one runs again.
		_, err = t.exec(ctx, "INSERT INTO members (conv, person, added_by, added_at) VALUES (?, ?, ?, ?)",
			conv, person, by, ms(at))
		return err
	})
}

// RemoveMember implements store.Store.
func (s *Store) RemoveMember(ctx context.Context, conv int64, person string) error {
	return s.tx(ctx, func(t *txn) error {
		_, err := t.exec(ctx, "DELETE FROM members WHERE conv = ? AND person = ?", conv, person)
		return err
	})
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
	return s.tx(ctx, func(t *txn) error {
		var last int64
		err := t.row(ctx, "SELECT last_seq FROM conversations WHERE id = ?", conv).Scan(&last)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var one int
		err = t.row(ctx, "SELECT 1 FROM follows WHERE name = ? AND conv = ?", name, conv).Scan(&one)
		if !errors.Is(err, sql.ErrNoRows) {
			return err // followed already, or a failure
		}
		// If another transaction follows first, the INSERT violates the key,
		// and this one runs again.
		_, err = t.exec(ctx, "INSERT INTO follows (name, conv, read_seq) VALUES (?, ?, ?)", name, conv, last)
		return err
	})
}

// Unfollow implements store.Store.
func (s *Store) Unfollow(ctx context.Context, name string, conv int64) error {
	return s.tx(ctx, func(t *txn) error {
		_, err := t.exec(ctx, "DELETE FROM follows WHERE name = ? AND conv = ?", name, conv)
		return err
	})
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
