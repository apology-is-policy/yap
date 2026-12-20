package sqlstore

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apology-is-policy/yap/store"
)

// notifier fans events out to the subscribers of this process, and carries
// them to the other processes the way the dialect says: not at all, through
// the database's own notifications, or through the events table.
type notifier struct {
	s      *Store
	mu     sync.Mutex
	subs   map[*subscriber]struct{}
	cancel context.CancelFunc
	done   chan struct{}
}

type subscriber struct {
	ch   chan store.Event
	lost bool
}

func newNotifier(s *Store) *notifier {
	return &notifier{s: s, subs: map[*subscriber]struct{}{}}
}

func (n *notifier) polling() bool { return !n.s.d.SingleProcess && n.s.d.Notify == "" }

// start begins receiving events from other processes.
func (n *notifier) start(ctx context.Context) error {
	d := n.s.d
	if d.SingleProcess {
		return nil
	}
	var last int64
	if n.polling() {
		// Start after the newest event; what came before is history.
		if err := n.s.row(ctx, "SELECT n FROM counters WHERE k = 'event'").Scan(&last); err != nil {
			return fmt.Errorf("events: %w", err)
		}
	}
	bg, cancel := context.WithCancel(context.Background())
	n.cancel, n.done = cancel, make(chan struct{})
	ready := make(chan struct{})
	go func() {
		defer close(n.done)
		if n.polling() {
			close(ready)
			n.poll(bg, last)
		} else {
			n.listen(bg, ready)
		}
	}()
	// Wait briefly until it receives, so that events published right after
	// New are not missed.
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
	}
	return nil
}

func (n *notifier) stop() {
	if n.cancel != nil {
		n.cancel()
		<-n.done
	}
}

// write sends a transaction's events through the database, inside the
// transaction, so that they go out if and when it commits.
func (n *notifier) write(ctx context.Context, t *txn) error {
	switch {
	case n.s.d.SingleProcess || len(t.events) == 0:
		return nil
	case n.s.d.Notify != "":
		for _, ev := range t.events {
			if _, err := t.exec(ctx, n.s.d.Notify, encodeEvent(ev)); err != nil {
				return err
			}
		}
		return nil
	}
	for _, ev := range t.events {
		id, err := t.nextID(ctx, "event")
		if err != nil {
			return err
		}
		if _, err := t.exec(ctx, "INSERT INTO events (id, payload, at) VALUES (?, ?, ?)",
			id, encodeEvent(ev), time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	return nil
}

// committed delivers a committed transaction's events in this process, when
// they travel no other way.
func (n *notifier) committed(evs []store.Event) {
	if n.s.d.SingleProcess {
		for _, ev := range evs {
			n.local(ev)
		}
	}
}

// Subscribe implements store.Notifier.
func (n *notifier) Subscribe() (<-chan store.Event, func()) {
	s := &subscriber{ch: make(chan store.Event, 64)}
	n.mu.Lock()
	n.subs[s] = struct{}{}
	n.mu.Unlock()
	return s.ch, func() {
		n.mu.Lock()
		delete(n.subs, s)
		n.mu.Unlock()
	}
}

// Publish implements store.Notifier.
func (n *notifier) Publish(ctx context.Context, ev store.Event) error {
	switch {
	case n.s.d.SingleProcess:
		n.local(ev)
		return nil
	case n.s.d.Notify != "":
		_, err := n.s.db.ExecContext(ctx, n.s.q(n.s.d.Notify), encodeEvent(ev))
		return err
	}
	return n.s.tx(ctx, func(t *txn) error {
		t.events = []store.Event{ev}
		return nil
	})
}

// local delivers an event to this process's subscribers without blocking.
// A subscriber whose buffer is full misses events and gets EvResync as soon
// as there is room.
func (n *notifier) local(ev store.Event) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for s := range n.subs {
		if s.lost {
			select {
			case s.ch <- store.Event{Kind: store.EvResync}:
				s.lost = false
			default:
				continue
			}
		}
		select {
		case s.ch <- ev:
		default:
			s.lost = true
		}
	}
}

// listen receives through the dialect's Listen, and connects again when the
// connection ends. After every connection it delivers EvResync, because
// events may have been sent while it was away.
func (n *notifier) listen(ctx context.Context, ready chan struct{}) {
	backoff := time.Second
	first := true
	for ctx.Err() == nil {
		err := n.s.d.Listen(ctx, func() {
			backoff = time.Second
			if first {
				close(ready)
				first = false
			}
			n.local(store.Event{Kind: store.EvResync})
		}, func(payload string) {
			if ev, ok := decodeEvent(payload); ok {
				n.local(ev)
			}
		})
		if ctx.Err() != nil {
			return
		}
		n.s.log.Warn("event listener", "err", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// keepEvents is how long the events table keeps an event.
const keepEvents = 10 * time.Minute

// poll reads the events table. Event IDs are taken in commit order, so every
// event that a later poll can see has a higher ID than the ones before.
func (n *notifier) poll(ctx context.Context, last int64) {
	failing := false
	pruned := time.Now()
	for {
		more, err := n.pollOnce(ctx, &last)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			if !failing {
				n.s.log.Warn("reading events", "err", err)
			}
			failing = true
		case failing:
			// Events may have been missed while reading failed.
			failing = false
			n.local(store.Event{Kind: store.EvResync})
		}
		if time.Since(pruned) > time.Minute {
			pruned = time.Now()
			n.s.tx(ctx, func(t *txn) error {
				_, err := t.exec(ctx, "DELETE FROM events WHERE at < ?", time.Now().Add(-keepEvents).UnixMilli())
				return err
			})
		}
		if more {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(n.s.d.PollInterval):
		}
	}
}

func (n *notifier) pollOnce(ctx context.Context, last *int64) (more bool, err error) {
	const batch = 500
	rows, err := n.s.query(ctx, "SELECT id, payload FROM events WHERE id > ? ORDER BY id LIMIT ?", *last, batch)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	got := 0
	for rows.Next() {
		var id int64
		var payload string
		if err := rows.Scan(&id, &payload); err != nil {
			return false, err
		}
		got++
		*last = id
		if ev, ok := decodeEvent(payload); ok {
			n.local(ev)
		}
	}
	return got == batch, rows.Err()
}

func encodeEvent(ev store.Event) string {
	switch ev.Kind {
	case store.EvMessage:
		return fmt.Sprintf("m %d %d", ev.Conv, ev.Seq)
	case store.EvNotice, store.EvWaiter, store.EvState:
		return string(ev.Kind) + " " + ev.Name
	default:
		return "r"
	}
}

func decodeEvent(s string) (store.Event, bool) {
	f := strings.Fields(s)
	if len(f) == 0 {
		return store.Event{}, false
	}
	switch {
	case f[0] == "m" && len(f) == 3:
		c, err1 := strconv.ParseInt(f[1], 10, 64)
		q, err2 := strconv.ParseInt(f[2], 10, 64)
		if err1 != nil || err2 != nil {
			return store.Event{}, false
		}
		return store.Event{Kind: store.EvMessage, Conv: c, Seq: q}, true
	case (f[0] == "n" || f[0] == "w" || f[0] == "x") && len(f) == 2:
		return store.Event{Kind: f[0][0], Name: f[1]}, true
	case f[0] == "r":
		return store.Event{Kind: store.EvResync}, true
	}
	return store.Event{}, false
}
