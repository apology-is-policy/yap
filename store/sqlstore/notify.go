package sqlstore

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apology-is-policy/yap/store"
)

// notifier fans events out to the subscribers of this process. With
// Postgres, events travel through NOTIFY, and a listener connection brings
// them back, from this process and every other replica.
type notifier struct {
	mu     sync.Mutex
	subs   map[*subscriber]struct{}
	pg     *pgListener
	cancel context.CancelFunc
	done   chan struct{}
}

type subscriber struct {
	ch   chan store.Event
	lost bool
}

func newNotifier(pg *pgListener) *notifier {
	return &notifier{subs: map[*subscriber]struct{}{}, pg: pg}
}

func (n *notifier) start() {
	if n.pg == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	n.cancel, n.done = cancel, make(chan struct{})
	ready := make(chan struct{})
	go func() {
		defer close(n.done)
		n.pg.run(ctx, n.local, ready)
	}()
	// Wait briefly for LISTEN, so that events published right after Open
	// are not missed.
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
	}
}

func (n *notifier) stop() {
	if n.cancel != nil {
		n.cancel()
		<-n.done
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
	if n.pg != nil {
		_, err := n.pg.db.ExecContext(ctx, "SELECT pg_notify('yap', $1)", encodeEvent(ev))
		return err
	}
	n.local(ev)
	return nil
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

func encodeEvent(ev store.Event) string {
	switch ev.Kind {
	case store.EvMessage:
		return fmt.Sprintf("m %d %d", ev.Conv, ev.Seq)
	case store.EvNotice, store.EvWaiter:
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
	case (f[0] == "n" || f[0] == "w") && len(f) == 2:
		return store.Event{Kind: f[0][0], Name: f[1]}, true
	case f[0] == "r":
		return store.Event{Kind: store.EvResync}, true
	}
	return store.Event{}, false
}

// pgListener holds one connection that LISTENs, and reconnects when it
// drops. After every (re)connection it delivers EvResync, because events may
// have been sent while it was away.
type pgListener struct {
	dsn string
	db  *sql.DB
	log *slog.Logger
}

func (l *pgListener) run(ctx context.Context, deliver func(store.Event), ready chan struct{}) {
	backoff := time.Second
	first := true
	for ctx.Err() == nil {
		err := l.listen(ctx, deliver, func() {
			backoff = time.Second
			if first {
				close(ready)
				first = false
			}
		})
		if ctx.Err() != nil {
			return
		}
		l.log.Warn("postgres listener", "err", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func (l *pgListener) listen(ctx context.Context, deliver func(store.Event), connected func()) error {
	conn, err := pgx.Connect(ctx, l.dsn)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN yap"); err != nil {
		return err
	}
	connected()
	deliver(store.Event{Kind: store.EvResync})
	for {
		nf, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		if ev, ok := decodeEvent(nf.Payload); ok {
			deliver(ev)
		}
	}
}
