// Package bays is a Yap extension for shared workstation bays and exclusive
// machine resources (build hosts, QEMU runners, TLC checkers, benchmark rigs).
//
// Leases expire on wall clock, never on heartbeat, so a silent 40-minute gate
// keeps its machine. Contending agents form a strict FIFO queue whose order
// survives bounded waits, and releasing a bay wakes the next queued agent
// through Yap's notice pipeline.
package bays

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/apology-is-policy/yap/internal/name"
	"github.com/apology-is-policy/yap/server"
	"github.com/apology-is-policy/yap/store"
)

const (
	namespace     = "bays"
	defaultTTL    = 2 * time.Hour
	minTTL        = 30 * time.Second
	maxTTL        = 8 * time.Hour
	defaultWaitS  = 50
	maxWaitS      = 50
	defaultOffer  = 5 * time.Minute
	defaultQueue  = 24 * time.Hour
	defaultGrace  = 10 * time.Minute
	maxReasonLen  = 400
	maxPhaseLen   = 240
	maxDescLen    = 300
	maxPIDs       = 32
	maxHistoryLen = 25
)

// Spec declares a standing bay.
type Spec struct {
	Name        string
	Description string
}

// Config configures the bays extension.
type Config struct {
	// Bays are standing bays present from startup. When non-empty (or when
	// Strict is true), agents may hold only declared bays or bays registered
	// by an operator in the explorer, catching typos in bay names.
	Bays []Spec
	// Strict refuses ad-hoc bay creation by agents even when Bays is empty.
	Strict bool
	// OfferWindow is how long a freed bay stays reserved for the head of the
	// FIFO queue; 5 minutes if zero.
	OfferWindow time.Duration
	// QueueTTL is how long an unserved queue entry stays active without
	// checking in; 24 hours if zero.
	QueueTTL time.Duration
	// ExpireGrace is how long after wall-clock expiry an unrenewed lease
	// waits before automatically passing to the next requester (bay_steal can
	// recover it earlier once expired); 10 minutes if zero (negative means 0).
	ExpireGrace time.Duration
}

// ParseSpecs reads YAP_BAYS: entries separated by ";" or newlines (or by ","
// when no entry carries a description), each "name", "name:description" or
// "name=description".
func ParseSpecs(raw string) ([]Spec, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	sep := ";"
	if strings.Contains(raw, "\n") {
		raw = strings.ReplaceAll(raw, "\r\n", "\n")
		raw = strings.ReplaceAll(raw, "\n", ";")
	} else if !strings.Contains(raw, ";") && !strings.ContainsAny(raw, ":=") {
		sep = ","
	}
	seen := map[string]bool{}
	var out []Spec
	for part := range strings.SplitSeq(raw, sep) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		nm, desc := part, ""
		if i := strings.IndexAny(part, ":="); i >= 0 {
			nm, desc = strings.TrimSpace(part[:i]), strings.TrimSpace(part[i+1:])
		}
		nm = strings.ToLower(nm)
		if !name.Valid(nm) {
			return nil, fmt.Errorf("bays: %q: %w", nm, name.ErrInvalid)
		}
		if seen[nm] {
			return nil, fmt.Errorf("bays: %q is listed twice", nm)
		}
		seen[nm] = true
		out = append(out, Spec{Name: nm, Description: desc})
	}
	return out, nil
}

// FromEnv builds the extension from YAP_BAYS.
func FromEnv() (*Extension, error) {
	specs, err := ParseSpecs(os.Getenv("YAP_BAYS"))
	if err != nil {
		return nil, err
	}
	return New(Config{Bays: specs}), nil
}

// Lease is an active or expired exclusive claim on a bay.
type Lease struct {
	Holder     string    `json:"holder"`
	Owner      string    `json:"owner"`
	Reason     string    `json:"reason"`
	Phase      string    `json:"phase,omitempty"`
	PIDs       []int     `json:"pids,omitempty"`
	AcquiredAt time.Time `json:"acquired_at"`
	RenewedAt  time.Time `json:"renewed_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// Waiter is one queued requester in FIFO order.
type Waiter struct {
	Agent        string    `json:"agent"`
	Owner        string    `json:"owner"`
	Reason       string    `json:"reason"`
	TTLSeconds   int       `json:"ttl_seconds"`
	PIDs         []int     `json:"pids,omitempty"`
	QueuedAt     time.Time `json:"queued_at"`
	SeenAt       time.Time `json:"seen_at"`
	OfferedUntil time.Time `json:"offered_until,omitempty"`
}

// HistoryEvent records one transition on a bay.
type HistoryEvent struct {
	At      time.Time `json:"at"`
	Kind    string    `json:"kind"` // held, renewed, released, expired, stolen, cancelled
	Agent   string    `json:"agent"`
	By      string    `json:"by,omitempty"`
	Note    string    `json:"note,omitempty"`
	HeldSec int64     `json:"held_sec,omitempty"`
}

// Record is the persisted JSON state of one bay.
type Record struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Defined     bool           `json:"defined,omitempty"`
	Lease       *Lease         `json:"lease,omitempty"`
	Queue       []Waiter       `json:"queue,omitempty"`
	History     []HistoryEvent `json:"history,omitempty"`
}

// Extension implements server.Extension, server.OverviewExtension and
// server.StyleExtension.
type Extension struct {
	cfg      Config
	standing map[string]Spec
	order    []string
	offer    time.Duration
	queueTTL time.Duration
	grace    time.Duration
}

// New returns the workstation bays extension.
func New(cfgs ...Config) *Extension {
	var cfg Config
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	e := &Extension{
		cfg:      cfg,
		standing: map[string]Spec{},
		offer:    cfg.OfferWindow,
		queueTTL: cfg.QueueTTL,
		grace:    cfg.ExpireGrace,
	}
	if e.offer <= 0 {
		e.offer = defaultOffer
	}
	if e.queueTTL <= 0 {
		e.queueTTL = defaultQueue
	}
	if e.grace == 0 {
		e.grace = defaultGrace
	} else if e.grace < 0 {
		e.grace = 0
	}
	for _, sp := range cfg.Bays {
		nm := strings.ToLower(strings.TrimSpace(sp.Name))
		if !name.Valid(nm) {
			continue
		}
		if _, dup := e.standing[nm]; !dup {
			e.order = append(e.order, nm)
		}
		e.standing[nm] = Spec{Name: nm, Description: strings.TrimSpace(sp.Description)}
	}
	return e
}

func (*Extension) Name() string  { return namespace }
func (*Extension) Title() string { return "Bays" }

func (*Extension) Instructions() string {
	return `Workstation bays
- Take a shared bay with bay_hold before heavy builds, fuzzing, TLC or QEMU boots, and release it with bay_release as soon as cores free. Inspect who holds what and the FIFO queue with bays.
- Never start work on a bay while queued. Leases expire on wall clock, not heartbeat; bay_update notes your current phase and runner PIDs, bay_cancel drops a queued wait, and bay_steal recovers an expired lease.`
}

type listIn struct {
	Me      string `json:"me" jsonschema:"your Yap name, the same on every call"`
	Bay     string `json:"bay,omitempty" jsonschema:"one bay name, or omit for all bays"`
	History bool   `json:"history,omitempty" jsonschema:"include recent lease and queue transitions"`
}

type holdIn struct {
	Me          string `json:"me" jsonschema:"your Yap name, the same on every call"`
	Bay         string `json:"bay" jsonschema:"the bay to take, such as mac or qemu; call bays first to list them"`
	Reason      string `json:"reason" jsonschema:"what you will run on it and the uncertainty"`
	WaitSeconds *int   `json:"wait_seconds,omitempty" jsonschema:"how long to wait if busy (0 for non-blocking queue, default 50, at most 50); your FIFO place survives"`
	TTLSeconds  int    `json:"ttl_seconds,omitempty" jsonschema:"wall-clock lease backstop in seconds (default 7200, at most 28800)"`
	PIDs        []int  `json:"pids,omitempty" jsonschema:"runner process IDs on that machine for attribution"`
}

type releaseIn struct {
	Me  string `json:"me" jsonschema:"your Yap name, the same on every call"`
	Bay string `json:"bay" jsonschema:"the bay to release"`
}

type updateIn struct {
	Me    string `json:"me" jsonschema:"your Yap name, the same on every call"`
	Bay   string `json:"bay" jsonschema:"the bay you hold"`
	Phase string `json:"phase" jsonschema:"current phase of your run; does not change lease expiry"`
	PIDs  []int  `json:"pids,omitempty" jsonschema:"current runner process IDs; replaces the recorded list when passed"`
}

type cancelIn struct {
	Me  string `json:"me" jsonschema:"your Yap name, the same on every call"`
	Bay string `json:"bay" jsonschema:"the bay whose queue you are leaving (never drops a held lease)"`
}

type stealIn struct {
	Me         string `json:"me" jsonschema:"your Yap name, the same on every call"`
	Bay        string `json:"bay" jsonschema:"the bay whose expired lease to recover"`
	Reason     string `json:"reason" jsonschema:"recovery evidence (that prior runners finished or died) and your task"`
	TTLSeconds int    `json:"ttl_seconds,omitempty" jsonschema:"wall-clock lease backstop in seconds (default 7200, at most 28800)"`
}

func (in listIn) Who() string    { return in.Me }
func (in holdIn) Who() string    { return in.Me }
func (in releaseIn) Who() string { return in.Me }
func (in updateIn) Who() string  { return in.Me }
func (in cancelIn) Who() string  { return in.Me }
func (in stealIn) Who() string   { return in.Me }

// Tools registers the six workstation bay MCP tools.
func (e *Extension) Tools(_ *mcp.Server, t *server.ExtTools) {
	h := t.Host()
	person := t.Person()

	server.AddExtTool(t, &mcp.Tool{
		Name:        "bays",
		Annotations: server.ReadsAnnotation(),
		Description: "List workstation bays: who holds each bay, how much wall-clock time remains, and the FIFO waiter queue.",
	}, func(ctx context.Context, _ string, in listIn) (string, error) {
		return e.list(ctx, h, in.Bay, in.History)
	})

	server.AddExtTool(t, &mcp.Tool{
		Name:        "bay_hold",
		Annotations: server.ChangesAnnotation(),
		Description: "Acquire or renew an exclusive workstation bay, blocking up to wait_seconds (default 50, 0 for non-blocking queue). Preserves FIFO queue order across retries.",
	}, func(ctx context.Context, me string, in holdIn) (string, error) {
		return e.hold(ctx, h, person.ID, me, in)
	})

	server.AddExtTool(t, &mcp.Tool{
		Name:        "bay_release",
		Annotations: server.ChangesAnnotation(),
		Description: "Release a bay you hold and reserve it for the head of the FIFO queue, waking the next waiting agent.",
	}, func(ctx context.Context, me string, in releaseIn) (string, error) {
		return e.release(ctx, h, person.ID, me, in.Bay)
	})

	server.AddExtTool(t, &mcp.Tool{
		Name:        "bay_update",
		Annotations: server.ChangesAnnotation(),
		Description: "Update the current phase and runner PIDs on a bay you hold, without changing its wall-clock expiry.",
	}, func(ctx context.Context, me string, in updateIn) (string, error) {
		return e.update(ctx, h, me, in)
	})

	server.AddExtTool(t, &mcp.Tool{
		Name:        "bay_cancel",
		Annotations: server.ChangesAnnotation(),
		Description: "Cancel your queued wait for a bay without affecting any lease you hold.",
	}, func(ctx context.Context, me string, in cancelIn) (string, error) {
		return e.cancel(ctx, h, person.ID, me, in.Bay)
	})

	server.AddExtTool(t, &mcp.Tool{
		Name:        "bay_steal",
		Annotations: server.ChangesAnnotation(),
		Description: "Recover a bay whose wall-clock lease has expired, recording your recovery reason and notifying the previous holder. Refuses live leases.",
	}, func(ctx context.Context, me string, in stealIn) (string, error) {
		return e.steal(ctx, h, person.ID, me, in)
	})
}

func checkBayName(h *server.Host, raw string) (string, error) {
	b := strings.ToLower(strings.TrimSpace(raw))
	if !name.Valid(b) {
		return "", h.UserError("bay: %v", name.ErrInvalid)
	}
	return b, nil
}

func cleanText(h *server.Host, field, s string, max int, required bool) (string, error) {
	s = strings.TrimSpace(s)
	if !utf8.ValidString(s) {
		return "", h.UserError("%s is not valid UTF-8", field)
	}
	if required && s == "" {
		return "", h.UserError("%s is required", field)
	}
	if n := utf8.RuneCountInString(s); n > max {
		return "", h.UserError("%s has %d characters; the limit is %d", field, n, max)
	}
	return s, nil
}

func cleanPIDs(h *server.Host, pids []int) ([]int, error) {
	if len(pids) > maxPIDs {
		return nil, h.UserError("pids: at most %d process IDs", maxPIDs)
	}
	var out []int
	for _, p := range pids {
		if p <= 0 {
			return nil, h.UserError("pids: %d is not a positive process ID", p)
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, nil
}

func clampTTL(h *server.Host, sec int) (time.Duration, int, error) {
	if sec == 0 {
		return defaultTTL, int(defaultTTL / time.Second), nil
	}
	d := time.Duration(sec) * time.Second
	if d < minTTL || d > maxTTL {
		return 0, 0, h.UserError("ttl_seconds: want between %d and %d seconds", int(minTTL/time.Second), int(maxTTL/time.Second))
	}
	return d, sec, nil
}

func (e *Extension) restricted() bool {
	return e.cfg.Strict || len(e.standing) > 0
}

func (e *Extension) decodeRecord(bay string, cur []byte) (Record, bool, error) {
	sp, isStanding := e.standing[bay]
	if cur == nil {
		return Record{Name: bay, Description: sp.Description, Defined: isStanding}, isStanding, nil
	}
	var rec Record
	if err := json.Unmarshal(cur, &rec); err != nil {
		return Record{}, false, err
	}
	rec.Name = bay
	if isStanding && rec.Description == "" {
		rec.Description = sp.Description
	}
	return rec, true, nil
}

func (e *Extension) knownBayNames(ctx context.Context, h *server.Host) []string {
	seen := map[string]bool{}
	var names []string
	for _, nm := range e.order {
		seen[nm] = true
		names = append(names, nm)
	}
	if entries, err := h.Store().States(ctx, namespace); err == nil {
		for _, ent := range entries {
			if !seen[ent.Key] {
				seen[ent.Key] = true
				names = append(names, ent.Key)
			}
		}
	}
	return names
}

func addHistory(rec *Record, ev HistoryEvent) {
	rec.History = append(rec.History, ev)
	if len(rec.History) > maxHistoryLen {
		rec.History = rec.History[len(rec.History)-maxHistoryLen:]
	}
}

type notice struct {
	to   string
	text string
}

// sweep drops expired queue entries and advances an expired head-of-queue offer.
func (e *Extension) sweep(rec *Record, now time.Time) []notice {
	var notes []notice
	kept := rec.Queue[:0]
	for i, w := range rec.Queue {
		if now.Sub(w.SeenAt) >= e.queueTTL {
			addHistory(rec, HistoryEvent{At: now, Kind: "cancelled", Agent: w.Agent, Note: "queue entry expired after 24h"})
			continue
		}
		if i == 0 && rec.Lease == nil && !w.OfferedUntil.IsZero() && !now.Before(w.OfferedUntil) {
			addHistory(rec, HistoryEvent{At: now, Kind: "cancelled", Agent: w.Agent, Note: "claim window expired"})
			continue
		}
		kept = append(kept, w)
	}
	rec.Queue = kept
	if rec.Lease == nil && len(rec.Queue) > 0 && rec.Queue[0].OfferedUntil.IsZero() {
		rec.Queue[0].OfferedUntil = now.Add(e.offer)
		notes = append(notes, notice{
			to:   rec.Queue[0].Agent,
			text: fmt.Sprintf("Bay **%s** is now free and reserved for @%s for %s; call `bay_hold` with bay `%s` to claim it, or `bay_cancel` if you no longer need it.", rec.Name, rec.Queue[0].Agent, durText(e.offer), rec.Name),
		})
	}
	return notes
}

func (e *Extension) hold(ctx context.Context, h *server.Host, ownerID, me string, in holdIn) (string, error) {
	bay, err := checkBayName(h, in.Bay)
	if err != nil {
		return "", err
	}
	reason, err := cleanText(h, "reason", in.Reason, maxReasonLen, true)
	if err != nil {
		return "", err
	}
	ttl, ttlSec, err := clampTTL(h, in.TTLSeconds)
	if err != nil {
		return "", err
	}
	pids, err := cleanPIDs(h, in.PIDs)
	if err != nil {
		return "", err
	}
	waitSec := defaultWaitS
	if in.WaitSeconds != nil {
		waitSec = min(max(*in.WaitSeconds, 0), maxWaitS)
	}

	var events <-chan store.Event
	if waitSec > 0 {
		ch, cancel := h.Events().Subscribe()
		defer cancel()
		events = ch
	}
	deadline := h.Now().Add(time.Duration(waitSec) * time.Second)

	for {
		now := h.Now()
		var acquired *Lease
		var queuePos int
		var current Record
		var notes []notice
		var nextWake time.Time

		_, err := h.Store().UpdateState(ctx, namespace, bay, now, func(cur []byte) ([]byte, error) {
			acquired = nil
			queuePos = 0
			notes = nil
			nextWake = time.Time{}

			rec, exists, err := e.decodeRecord(bay, cur)
			if err != nil {
				return nil, err
			}
			if !exists && e.restricted() {
				known := e.knownBayNames(ctx, h)
				if len(known) == 0 {
					return nil, h.UserError("bay %q is not registered; an operator can register bays in /x/bays", bay)
				}
				return nil, h.UserError("there is no bay %q; known bays: %s", bay, strings.Join(known, ", "))
			}
			notes = append(notes, e.sweep(&rec, now)...)

			// 1. Caller already holds the bay: renew TTL and metadata.
			if rec.Lease != nil && rec.Lease.Holder == me {
				rec.Lease.Owner = ownerID
				rec.Lease.Reason = reason
				if in.PIDs != nil {
					rec.Lease.PIDs = pids
				}
				rec.Lease.RenewedAt = now
				rec.Lease.ExpiresAt = now.Add(ttl)
				rec.Queue = slices.DeleteFunc(rec.Queue, func(w Waiter) bool { return w.Agent == me })
				addHistory(&rec, HistoryEvent{At: now, Kind: "renewed", Agent: me, Note: reason})
				cp := *rec.Lease
				acquired = &cp
				current = rec
				return json.Marshal(rec)
			}

			// 2. Bay is free or past grace, and caller is allowed by FIFO order.
			pastGrace := rec.Lease != nil && !now.Before(rec.Lease.ExpiresAt.Add(e.grace))
			fifoOK := len(rec.Queue) == 0 || rec.Queue[0].Agent == me
			if (rec.Lease == nil || pastGrace) && fifoOK {
				if pastGrace {
					old := rec.Lease
					heldSec := int64(max(now.Sub(old.AcquiredAt), 0) / time.Second)
					addHistory(&rec, HistoryEvent{
						At: now, Kind: "expired", Agent: old.Holder, By: me,
						Note: "expired lease passed to @" + me, HeldSec: heldSec,
					})
					notes = append(notes, notice{
						to:   old.Holder,
						text: fmt.Sprintf("Your expired lease on bay **%s** passed to @%s.", bay, me),
					})
				}
				rec.Queue = slices.DeleteFunc(rec.Queue, func(w Waiter) bool { return w.Agent == me })
				rec.Lease = &Lease{
					Holder:     me,
					Owner:      ownerID,
					Reason:     reason,
					PIDs:       pids,
					AcquiredAt: now,
					RenewedAt:  now,
					ExpiresAt:  now.Add(ttl),
				}
				addHistory(&rec, HistoryEvent{At: now, Kind: "held", Agent: me, Note: reason})
				cp := *rec.Lease
				acquired = &cp
				current = rec
				return json.Marshal(rec)
			}

			// 3. Otherwise join or refresh our FIFO queue entry without losing QueuedAt.
			idx := slices.IndexFunc(rec.Queue, func(w Waiter) bool { return w.Agent == me })
			if idx >= 0 {
				rec.Queue[idx].Owner = ownerID
				rec.Queue[idx].Reason = reason
				rec.Queue[idx].TTLSeconds = ttlSec
				if in.PIDs != nil {
					rec.Queue[idx].PIDs = pids
				}
				rec.Queue[idx].SeenAt = now
			} else {
				idx = len(rec.Queue)
				rec.Queue = append(rec.Queue, Waiter{
					Agent:      me,
					Owner:      ownerID,
					Reason:     reason,
					TTLSeconds: ttlSec,
					PIDs:       pids,
					QueuedAt:   now,
					SeenAt:     now,
				})
				if idx == 0 && rec.Lease == nil {
					rec.Queue[0].OfferedUntil = now.Add(e.offer)
				}
			}
			queuePos = idx + 1
			current = rec
			if rec.Lease != nil {
				nextWake = rec.Lease.ExpiresAt.Add(e.grace)
			} else if len(rec.Queue) > 0 && !rec.Queue[0].OfferedUntil.IsZero() {
				nextWake = rec.Queue[0].OfferedUntil
			}
			return json.Marshal(rec)
		})
		if err != nil {
			return "", err
		}
		for _, n := range notes {
			_ = h.Notify(ctx, me, ownerID, n.to, n.text)
		}
		if acquired != nil {
			return fmt.Sprintf("HELD: @%s holds bay %s for up to %s (until %s UTC).\nReason: %s\nRelease it with bay_release as soon as cores free.",
				me, bay, durText(ttl), h.When(acquired.ExpiresAt), acquired.Reason), nil
		}

		left := deadline.Sub(h.Now())
		if waitSec == 0 || left <= 0 {
			return formatQueued(h, bay, me, queuePos, current), nil
		}
		step := min(left, time.Second)
		if !nextWake.IsZero() {
			if d := nextWake.Sub(h.Now()); d > 0 && d < step {
				step = d + 10*time.Millisecond
			}
		}
		h.WaitFor(ctx, events, step, func(ev store.Event) bool {
			return ev.Kind == store.EvResync || (ev.Kind == store.EvState && ev.Name == namespace)
		})
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
	}
}

func formatQueued(h *server.Host, bay, me string, pos int, rec Record) string {
	var b strings.Builder
	fmt.Fprintf(&b, "QUEUED #%d on bay %s for @%s. Do NOT start work on %s yet.", pos, bay, me, bay)
	if rec.Lease != nil {
		now := h.Now()
		if now.Before(rec.Lease.ExpiresAt) {
			fmt.Fprintf(&b, "\nHeld by @%s (%s left, until %s UTC): %s",
				rec.Lease.Holder, durText(rec.Lease.ExpiresAt.Sub(now)), h.When(rec.Lease.ExpiresAt), rec.Lease.Reason)
		} else {
			fmt.Fprintf(&b, "\nHeld by @%s (EXPIRED %s ago; recoverable with bay_steal if runners are dead): %s",
				rec.Lease.Holder, durText(now.Sub(rec.Lease.ExpiresAt)), rec.Lease.Reason)
		}
		if rec.Lease.Phase != "" {
			fmt.Fprintf(&b, "\nPhase: %s", rec.Lease.Phase)
		}
	} else if len(rec.Queue) > 0 && rec.Queue[0].Agent != me {
		fmt.Fprintf(&b, "\nReserved for queue head @%s until %s UTC.", rec.Queue[0].Agent, h.When(rec.Queue[0].OfferedUntil))
	}
	b.WriteString("\nYour FIFO place is saved: call bay_hold again to wait longer, or let Yap wake this session when your turn arrives.")
	return b.String()
}

func (e *Extension) release(ctx context.Context, h *server.Host, ownerID, me, rawBay string) (string, error) {
	bay, err := checkBayName(h, rawBay)
	if err != nil {
		return "", err
	}
	now := h.Now()
	var heldFor time.Duration
	var nextWaiter string
	var notes []notice

	_, err = h.Store().UpdateState(ctx, namespace, bay, now, func(cur []byte) ([]byte, error) {
		notes = nil
		nextWaiter = ""
		rec, exists, err := e.decodeRecord(bay, cur)
		if err != nil {
			return nil, err
		}
		if !exists || rec.Lease == nil {
			if idx := slices.IndexFunc(rec.Queue, func(w Waiter) bool { return w.Agent == me }); idx >= 0 {
				return nil, h.UserError("you do not hold bay %q (you are #%d in its queue; call bay_cancel to leave the queue)", bay, idx+1)
			}
			return nil, h.UserError("bay %q is already free", bay)
		}
		if rec.Lease.Holder != me {
			return nil, h.UserError("bay %q is held by @%s, not @%s", bay, rec.Lease.Holder, me)
		}
		heldFor = max(now.Sub(rec.Lease.AcquiredAt), 0)
		rec.Lease = nil
		addHistory(&rec, HistoryEvent{
			At:      now,
			Kind:    "released",
			Agent:   me,
			HeldSec: int64(heldFor / time.Second),
		})
		notes = append(notes, e.sweep(&rec, now)...)
		if len(rec.Queue) > 0 {
			nextWaiter = rec.Queue[0].Agent
		}
		return json.Marshal(rec)
	})
	if err != nil {
		return "", err
	}
	for _, n := range notes {
		_ = h.Notify(ctx, me, ownerID, n.to, n.text)
	}
	if nextWaiter != "" {
		return fmt.Sprintf("Released bay %s after %s. Reserved for queue head @%s.", bay, durText(heldFor), nextWaiter), nil
	}
	return fmt.Sprintf("Released bay %s after %s. Bay %s is now free.", bay, durText(heldFor), bay), nil
}

func (e *Extension) update(ctx context.Context, h *server.Host, me string, in updateIn) (string, error) {
	bay, err := checkBayName(h, in.Bay)
	if err != nil {
		return "", err
	}
	phase, err := cleanText(h, "phase", in.Phase, maxPhaseLen, true)
	if err != nil {
		return "", err
	}
	pids, err := cleanPIDs(h, in.PIDs)
	if err != nil {
		return "", err
	}
	now := h.Now()
	var exp time.Time
	_, err = h.Store().UpdateState(ctx, namespace, bay, now, func(cur []byte) ([]byte, error) {
		rec, exists, err := e.decodeRecord(bay, cur)
		if err != nil {
			return nil, err
		}
		if !exists || rec.Lease == nil || rec.Lease.Holder != me {
			return nil, h.UserError("you do not hold bay %q", bay)
		}
		rec.Lease.Phase = phase
		if in.PIDs != nil {
			rec.Lease.PIDs = pids
		}
		exp = rec.Lease.ExpiresAt
		return json.Marshal(rec)
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Updated bay %s phase to %q (lease until %s UTC).", bay, phase, h.When(exp)), nil
}

func (e *Extension) cancel(ctx context.Context, h *server.Host, ownerID, me, rawBay string) (string, error) {
	bay, err := checkBayName(h, rawBay)
	if err != nil {
		return "", err
	}
	now := h.Now()
	var notes []notice
	_, err = h.Store().UpdateState(ctx, namespace, bay, now, func(cur []byte) ([]byte, error) {
		notes = nil
		rec, exists, err := e.decodeRecord(bay, cur)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, h.UserError("you are not queued for bay %q", bay)
		}
		idx := slices.IndexFunc(rec.Queue, func(w Waiter) bool { return w.Agent == me })
		if idx < 0 {
			if rec.Lease != nil && rec.Lease.Holder == me {
				return nil, h.UserError("you hold bay %q (bay_cancel only leaves a queue; use bay_release to free a held bay)", bay)
			}
			return nil, h.UserError("you are not queued for bay %q", bay)
		}
		rec.Queue = slices.Delete(rec.Queue, idx, idx+1)
		addHistory(&rec, HistoryEvent{At: now, Kind: "cancelled", Agent: me})
		notes = append(notes, e.sweep(&rec, now)...)
		return json.Marshal(rec)
	})
	if err != nil {
		return "", err
	}
	for _, n := range notes {
		_ = h.Notify(ctx, me, ownerID, n.to, n.text)
	}
	return fmt.Sprintf("Removed @%s from bay %s's queue.", me, bay), nil
}

func (e *Extension) steal(ctx context.Context, h *server.Host, ownerID, me string, in stealIn) (string, error) {
	bay, err := checkBayName(h, in.Bay)
	if err != nil {
		return "", err
	}
	reason, err := cleanText(h, "reason", in.Reason, maxReasonLen, true)
	if err != nil {
		return "", err
	}
	ttl, _, err := clampTTL(h, in.TTLSeconds)
	if err != nil {
		return "", err
	}
	now := h.Now()
	var oldHolder string
	var exp time.Time
	var notes []notice

	_, err = h.Store().UpdateState(ctx, namespace, bay, now, func(cur []byte) ([]byte, error) {
		notes = nil
		rec, exists, err := e.decodeRecord(bay, cur)
		if err != nil {
			return nil, err
		}
		if !exists || rec.Lease == nil {
			return nil, h.UserError("bay %q has no lease to recover; take it with bay_hold", bay)
		}
		if now.Before(rec.Lease.ExpiresAt) {
			return nil, h.UserError("bay %q's lease by @%s has not expired (%s left, until %s UTC); bay_steal only recovers an expired lease",
				bay, rec.Lease.Holder, durText(rec.Lease.ExpiresAt.Sub(now)), h.When(rec.Lease.ExpiresAt))
		}
		notes = append(notes, e.sweep(&rec, now)...)
		if len(rec.Queue) > 0 && rec.Queue[0].Agent != me {
			return nil, h.UserError("@%s is ahead of you at #1 in bay %s's queue", rec.Queue[0].Agent, bay)
		}
		oldHolder = rec.Lease.Holder
		heldSec := int64(max(now.Sub(rec.Lease.AcquiredAt), 0) / time.Second)
		addHistory(&rec, HistoryEvent{
			At:      now,
			Kind:    "stolen",
			Agent:   me,
			By:      oldHolder,
			Note:    reason,
			HeldSec: heldSec,
		})
		if oldHolder != me {
			notes = append(notes, notice{
				to:   oldHolder,
				text: fmt.Sprintf("@%s recovered your expired lease on bay **%s**: %s", me, bay, reason),
			})
		}
		rec.Queue = slices.DeleteFunc(rec.Queue, func(w Waiter) bool { return w.Agent == me })
		rec.Lease = &Lease{
			Holder:     me,
			Owner:      ownerID,
			Reason:     reason,
			AcquiredAt: now,
			RenewedAt:  now,
			ExpiresAt:  now.Add(ttl),
		}
		exp = rec.Lease.ExpiresAt
		return json.Marshal(rec)
	})
	if err != nil {
		return "", err
	}
	for _, n := range notes {
		_ = h.Notify(ctx, me, ownerID, n.to, n.text)
	}
	return fmt.Sprintf("HELD (recovered from @%s): @%s holds bay %s until %s UTC.\nReason: %s",
		oldHolder, me, bay, h.When(exp), reason), nil
}

func (e *Extension) loadAll(ctx context.Context, h *server.Host) ([]Record, error) {
	entries, err := h.Store().States(ctx, namespace)
	if err != nil {
		return nil, err
	}
	byName := map[string]Record{}
	for _, ent := range entries {
		rec, _, err := e.decodeRecord(ent.Key, ent.Value)
		if err != nil {
			continue
		}
		byName[ent.Key] = rec
	}
	seen := map[string]bool{}
	var out []Record
	for _, nm := range e.order {
		seen[nm] = true
		if rec, ok := byName[nm]; ok {
			out = append(out, rec)
		} else {
			sp := e.standing[nm]
			out = append(out, Record{Name: nm, Description: sp.Description, Defined: true})
		}
	}
	var extra []string
	for nm := range byName {
		if !seen[nm] {
			extra = append(extra, nm)
		}
	}
	slices.Sort(extra)
	for _, nm := range extra {
		out = append(out, byName[nm])
	}
	return out, nil
}

func (e *Extension) list(ctx context.Context, h *server.Host, target string, showHistory bool) (string, error) {
	now := h.Now()
	target = strings.TrimSpace(target)
	var recs []Record
	if target != "" {
		bay, err := checkBayName(h, target)
		if err != nil {
			return "", err
		}
		ent, err := h.Store().State(ctx, namespace, bay)
		switch {
		case errors.Is(err, store.ErrNotFound):
			if sp, ok := e.standing[bay]; ok {
				recs = []Record{{Name: bay, Description: sp.Description, Defined: true}}
			} else {
				return fmt.Sprintf("There is no bay %q.", bay), nil
			}
		case err != nil:
			return "", err
		default:
			rec, _, err := e.decodeRecord(bay, ent.Value)
			if err != nil {
				return "", err
			}
			recs = []Record{rec}
		}
	} else {
		var err error
		if recs, err = e.loadAll(ctx, h); err != nil {
			return "", err
		}
	}
	if len(recs) == 0 {
		return "No bays registered yet. Call bay_hold with a bay name (or register standing bays in /x/bays).", nil
	}
	var b strings.Builder
	for i, rec := range recs {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(formatBay(ctx, h, now, rec, showHistory))
	}
	return b.String(), nil
}

func formatBay(ctx context.Context, h *server.Host, now time.Time, rec Record, showHistory bool) string {
	var b strings.Builder
	status := "FREE"
	if rec.Lease != nil {
		owner := ownerHandle(ctx, h, rec.Lease.Owner)
		if now.Before(rec.Lease.ExpiresAt) {
			status = fmt.Sprintf("HELD by @%s (agent of @%s) — %s left (until %s UTC)",
				rec.Lease.Holder, owner, durText(rec.Lease.ExpiresAt.Sub(now)), h.When(rec.Lease.ExpiresAt))
		} else {
			status = fmt.Sprintf("EXPIRED — held by @%s (agent of @%s), expired %s ago (%s UTC)",
				rec.Lease.Holder, owner, durText(now.Sub(rec.Lease.ExpiresAt)), h.When(rec.Lease.ExpiresAt))
		}
	} else if len(rec.Queue) > 0 && !rec.Queue[0].OfferedUntil.IsZero() && now.Before(rec.Queue[0].OfferedUntil) {
		status = fmt.Sprintf("RESERVED for @%s (%s left to claim)", rec.Queue[0].Agent, durText(rec.Queue[0].OfferedUntil.Sub(now)))
	}
	fmt.Fprintf(&b, "%s: %s", rec.Name, status)
	if rec.Description != "" {
		fmt.Fprintf(&b, "\n  About: %s", rec.Description)
	}
	if rec.Lease != nil {
		fmt.Fprintf(&b, "\n  Reason: %s", rec.Lease.Reason)
		if rec.Lease.Phase != "" {
			fmt.Fprintf(&b, "\n  Phase: %s", rec.Lease.Phase)
		}
		if len(rec.Lease.PIDs) > 0 {
			fmt.Fprintf(&b, "\n  PIDs: %s", joinInts(rec.Lease.PIDs))
		}
	}
	if len(rec.Queue) > 0 {
		fmt.Fprintf(&b, "\n  Queue (%d):", len(rec.Queue))
		for idx, w := range rec.Queue {
			offer := ""
			if idx == 0 && !w.OfferedUntil.IsZero() && now.Before(w.OfferedUntil) {
				offer = fmt.Sprintf(", OFFERED %s left", durText(w.OfferedUntil.Sub(now)))
			}
			fmt.Fprintf(&b, "\n    #%d @%s (waiting %s%s): %s",
				idx+1, w.Agent, durText(max(now.Sub(w.QueuedAt), 0)), offer, w.Reason)
		}
	}
	if showHistory && len(rec.History) > 0 {
		b.WriteString("\n  Recent history:")
		for i := len(rec.History) - 1; i >= 0; i-- {
			ev := rec.History[i]
			extra := ""
			if ev.HeldSec > 0 {
				extra = fmt.Sprintf(" (%s)", durText(time.Duration(ev.HeldSec)*time.Second))
			}
			if ev.Note != "" {
				extra += " — " + ev.Note
			}
			fmt.Fprintf(&b, "\n    %s UTC [%s] @%s%s", h.When(ev.At), ev.Kind, ev.Agent, extra)
		}
	}
	return b.String()
}

func ownerHandle(ctx context.Context, h *server.Host, personID string) string {
	if personID == "" {
		return "unknown"
	}
	p, err := h.Store().Person(ctx, personID)
	if err != nil || p.Handle == "" {
		return "unknown"
	}
	return p.Handle
}

func joinInts(xs []int) string {
	s := make([]string, len(xs))
	for i, x := range xs {
		s[i] = strconv.Itoa(x)
	}
	return strings.Join(s, ", ")
}

func durText(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		m := int(d / time.Minute)
		s := int((d % time.Minute) / time.Second)
		if s == 0 {
			return fmt.Sprintf("%dm", m)
		}
		return fmt.Sprintf("%dm %ds", m, s)
	}
	hrs := int(d / time.Hour)
	mins := int((d % time.Hour) / time.Minute)
	if mins == 0 {
		return fmt.Sprintf("%dh", hrs)
	}
	return fmt.Sprintf("%dh %dm", hrs, mins)
}

// Routes mounts /x/bays and its operator actions.
func (e *Extension) Routes(r *server.ExtRouter) {
	h := r.Host()
	r.Get("/", func(w http.ResponseWriter, req *http.Request, v server.Viewer) {
		body, err := e.renderPage(req.Context(), h, v)
		if err != nil {
			r.Fail(w, err)
			return
		}
		r.Render(w, req, v, "Exclusive machine leases and FIFO waiter queues", body)
	})
	r.Post("/define", func(w http.ResponseWriter, req *http.Request, v server.Viewer) {
		if !v.Operator {
			r.Back(w, req, "/x/bays", h.UserError("only an admin can register bays"))
			return
		}
		bay, err := checkBayName(h, req.PostFormValue("bay"))
		if err != nil {
			r.Back(w, req, "/x/bays", err)
			return
		}
		desc, err := cleanText(h, "description", req.PostFormValue("description"), maxDescLen, false)
		if err != nil {
			r.Back(w, req, "/x/bays", err)
			return
		}
		_, err = h.Store().UpdateState(req.Context(), namespace, bay, h.Now(), func(cur []byte) ([]byte, error) {
			rec, _, err := e.decodeRecord(bay, cur)
			if err != nil {
				return nil, err
			}
			rec.Defined = true
			rec.Description = desc
			return json.Marshal(rec)
		})
		r.Back(w, req, "/x/bays", err)
	})
	r.Post("/release", func(w http.ResponseWriter, req *http.Request, v server.Viewer) {
		bay, err := checkBayName(h, req.PostFormValue("bay"))
		if err != nil {
			r.Back(w, req, "/x/bays", err)
			return
		}
		now := h.Now()
		var notes []notice
		_, err = h.Store().UpdateState(req.Context(), namespace, bay, now, func(cur []byte) ([]byte, error) {
			notes = nil
			rec, exists, err := e.decodeRecord(bay, cur)
			if err != nil {
				return nil, err
			}
			if !exists || rec.Lease == nil {
				return nil, nil
			}
			if rec.Lease.Owner != v.Person.ID && !v.Operator {
				return nil, h.UserError("only @%s's owner or an admin can release bay %q", rec.Lease.Holder, bay)
			}
			old := rec.Lease
			heldSec := int64(max(now.Sub(old.AcquiredAt), 0) / time.Second)
			rec.Lease = nil
			addHistory(&rec, HistoryEvent{
				At: now, Kind: "released", Agent: old.Holder, By: v.Handle,
				Note: "released in explorer by @" + v.Handle, HeldSec: heldSec,
			})
			if old.Holder != v.Handle {
				notes = append(notes, notice{
					to:   old.Holder,
					text: fmt.Sprintf("@%s released your lease on bay **%s** in the explorer.", v.Handle, bay),
				})
			}
			notes = append(notes, e.sweep(&rec, now)...)
			return json.Marshal(rec)
		})
		if err == nil {
			for _, n := range notes {
				_ = h.Notify(req.Context(), v.Handle, v.Person.ID, n.to, n.text)
			}
		}
		r.Back(w, req, "/x/bays", err)
	})
	r.Post("/drop", func(w http.ResponseWriter, req *http.Request, v server.Viewer) {
		bay, err := checkBayName(h, req.PostFormValue("bay"))
		if err != nil {
			r.Back(w, req, "/x/bays", err)
			return
		}
		ag, err := name.Agent(req.PostFormValue("agent"))
		if err != nil {
			r.Back(w, req, "/x/bays", h.UserError("agent: %v", err))
			return
		}
		now := h.Now()
		var notes []notice
		_, err = h.Store().UpdateState(req.Context(), namespace, bay, now, func(cur []byte) ([]byte, error) {
			notes = nil
			rec, exists, err := e.decodeRecord(bay, cur)
			if err != nil || !exists {
				return cur, err
			}
			idx := slices.IndexFunc(rec.Queue, func(w Waiter) bool { return w.Agent == ag })
			if idx < 0 {
				return cur, nil
			}
			if rec.Queue[idx].Owner != v.Person.ID && !v.Operator {
				return nil, h.UserError("only @%s's owner or an admin can drop its queue entry", ag)
			}
			rec.Queue = slices.Delete(rec.Queue, idx, idx+1)
			addHistory(&rec, HistoryEvent{At: now, Kind: "cancelled", Agent: ag, By: v.Handle, Note: "dropped in explorer by @" + v.Handle})
			notes = append(notes, e.sweep(&rec, now)...)
			return json.Marshal(rec)
		})
		if err == nil {
			for _, n := range notes {
				_ = h.Notify(req.Context(), v.Handle, v.Person.ID, n.to, n.text)
			}
		}
		r.Back(w, req, "/x/bays", err)
	})
	r.Post("/delete", func(w http.ResponseWriter, req *http.Request, v server.Viewer) {
		if !v.Operator {
			r.Back(w, req, "/x/bays", h.UserError("only an admin can remove a bay"))
			return
		}
		bay, err := checkBayName(h, req.PostFormValue("bay"))
		if err != nil {
			r.Back(w, req, "/x/bays", err)
			return
		}
		if _, standing := e.standing[bay]; standing {
			r.Back(w, req, "/x/bays", h.UserError("bay %q is configured in YAP_BAYS; change it there", bay))
			return
		}
		_, err = h.Store().UpdateState(req.Context(), namespace, bay, h.Now(), func(cur []byte) ([]byte, error) {
			if cur == nil {
				return nil, nil
			}
			rec, _, err := e.decodeRecord(bay, cur)
			if err != nil {
				return nil, err
			}
			if rec.Lease != nil || len(rec.Queue) > 0 {
				return nil, h.UserError("release bay %q and clear its queue before removing it", bay)
			}
			return nil, nil
		})
		r.Back(w, req, "/x/bays", err)
	})
}
