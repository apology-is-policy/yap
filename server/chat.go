package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apology-is-policy/yap/internal/name"
	"github.com/apology-is-policy/yap/policy"
	"github.com/apology-is-policy/yap/store"
)

const (
	maxText     = 32000  // characters in a message
	inboxBudget = 100000 // characters in an inbox reply
	maxWait     = 50     // seconds an inbox call may wait
	maxTopic    = 200
	idemWindow  = 10 * time.Minute
	dupWindow   = time.Minute
)

var guard = store.Guard{PairMax: 6, PairWindow: 10 * time.Minute, TargetMax: 30, TargetWindow: time.Hour}

// agentName checks me and claims it for the caller if it is new.
func (s *Server) agentName(ctx context.Context, c *caller, me string) (string, error) {
	n, err := name.Agent(me)
	if err != nil {
		return "", bad("me: %v", err)
	}
	got, err := s.cfg.Store.ClaimName(ctx, n, c.person.ID, s.now())
	if errors.Is(err, store.ErrTaken) {
		return "", bad("@%s belongs to @%s; choose another name for yourself", n, s.handleOf(ctx, got.Owner))
	}
	if err != nil {
		return "", err
	}
	if got.Kind == store.KindPerson && c.id.Person {
		return "", bad("@%s is the name of your person; give yourself an agent name of your own, such as %s-agent", n, n)
	}
	return n, nil
}

func (s *Server) handleOf(ctx context.Context, personID string) string {
	p, err := s.cfg.Store.Person(ctx, personID)
	if err != nil {
		return "unknown"
	}
	return p.Handle
}

func principal(p store.Person) policy.Principal {
	return policy.Principal{User: p.User, Groups: p.Groups, Person: p.Person}
}

// canRead reports whether person p may read conversation c. Access is per
// person: every agent of a member may read.
func (s *Server) canRead(ctx context.Context, p store.Person, c store.Conversation) (bool, error) {
	switch {
	case c.Kind == store.Direct:
		for _, pt := range c.Participants {
			if pt.Person == p.ID {
				return true, nil
			}
		}
		return false, nil
	case !c.Private:
		return true, nil
	}
	pol := s.cfg.Policy.Current()
	if r, ok := pol.Rooms[c.Name]; ok && c.Standing {
		return pol.RoomAdmits(r, principal(p)), nil
	}
	if len(c.Members) > 0 {
		// A standing room that left the policy file keeps its last members.
		if es, err := policy.ParseMembers(c.Members); err == nil && policy.MatchMembers(es, principal(p)) {
			return true, nil
		}
	}
	return s.cfg.Store.IsMember(ctx, c.ID, p.ID)
}

// label names a conversation in replies: #room or dm(@a,@b).
func label(c store.Conversation) string {
	if c.Kind == store.Room {
		return "#" + c.Name
	}
	ns := make([]string, len(c.Participants))
	for i, p := range c.Participants {
		ns[i] = "@" + p.Name
	}
	return "dm(" + strings.Join(ns, ",") + ")"
}

// when formats a time compactly, in UTC.
func (s *Server) when(t time.Time) string {
	now, t := s.now().UTC(), t.UTC()
	switch {
	case t.Year() == now.Year() && t.YearDay() == now.YearDay():
		return t.Format("15:04")
	case t.Year() == now.Year():
		return t.Format("01-02 15:04")
	}
	return t.Format("2006-01-02 15:04")
}

// line formats a message: #build 1234 @alice 10:42 ↩1230 The lock is taken twice.
func (s *Server) line(conv string, m store.Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %d @%s %s ", conv, m.ID, m.Author, s.when(m.At))
	if m.ReplyTo != 0 {
		fmt.Fprintf(&b, "↩%d ", m.ReplyTo)
	}
	b.WriteString(strings.ReplaceAll(strings.TrimRight(m.Text, "\n"), "\n", "\n  "))
	return b.String()
}

// convs caches conversations and whether the caller may read them.
type convs struct {
	s     *Server
	p     store.Person
	cache map[int64]convEntry
}

type convEntry struct {
	c  store.Conversation
	ok bool
}

func (s *Server) convCache(p store.Person) *convs {
	return &convs{s: s, p: p, cache: map[int64]convEntry{}}
}

func (cc *convs) get(ctx context.Context, id int64) (store.Conversation, bool, error) {
	if e, ok := cc.cache[id]; ok {
		return e.c, e.ok, nil
	}
	c, err := cc.s.cfg.Store.Conversation(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		cc.cache[id] = convEntry{}
		return c, false, nil
	}
	if err != nil {
		return c, false, err
	}
	ok, err := cc.s.canRead(ctx, cc.p, c)
	if err != nil {
		return c, false, err
	}
	cc.cache[id] = convEntry{c: c, ok: ok}
	return c, ok, nil
}

// ackToken is what an inbox reply asks to be passed back.
type ackToken struct {
	Name    string     `json:"a"`
	Notices []int64    `json:"n,omitempty"`
	Pos     [][2]int64 `json:"c,omitempty"`
}

func (t ackToken) encode() string {
	b, _ := json.Marshal(t)
	return base64.RawURLEncoding.EncodeToString(b)
}

func parseAck(s string) (ackToken, error) {
	var t ackToken
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(s))
	if err == nil {
		err = json.Unmarshal(b, &t)
	}
	if err != nil {
		return t, bad("ack is not a value from an inbox reply; call inbox without ack to get the messages again")
	}
	return t, nil
}

type inboxReply struct {
	text string
	ack  string
}

func kindLabel(k string) string {
	if k == store.NoticeDirect {
		return "dm"
	}
	return k
}

// inbox returns unread messages: notices first, then one message from each
// followed conversation in turn.
func (s *Server) inbox(ctx context.Context, c *caller, me, ack string, wait int) (inboxReply, error) {
	if ack != "" {
		t, err := parseAck(ack)
		if err != nil {
			return inboxReply{}, err
		}
		if t.Name != me {
			return inboxReply{}, bad("that ack belongs to @%s, not @%s", t.Name, me)
		}
		pos := map[int64]int64{}
		for _, p := range t.Pos {
			pos[p[0]] = max(pos[p[0]], p[1])
		}
		if err := s.cfg.Store.Ack(ctx, me, t.Notices, pos); err != nil {
			return inboxReply{}, err
		}
	}
	wait = min(max(wait, 0), maxWait)
	deadline := s.now().Add(time.Duration(wait) * time.Second)
	var events <-chan store.Event
	if wait > 0 {
		ch, cancel := s.events.Subscribe()
		defer cancel()
		events = ch
	}
	for {
		r, followed, err := s.collect(ctx, c, me)
		if err != nil || r.ack != "" || wait == 0 {
			return r, err
		}
		left := deadline.Sub(s.now())
		if left <= 0 {
			r.text = fmt.Sprintf("Nothing unread; nothing arrived within %d seconds.", wait)
			return r, nil
		}
		if !waitFor(ctx, events, left, func(ev store.Event) bool {
			return ev.Kind == store.EvResync || (ev.Kind == store.EvNotice && ev.Name == me) ||
				(ev.Kind == store.EvMessage && followed[ev.Conv])
		}) && ctx.Err() != nil {
			return inboxReply{}, ctx.Err()
		}
	}
}

// waitFor waits until an event matches, at most d, and at most ten seconds
// so that callers look again even if an event was missed.
func waitFor(ctx context.Context, events <-chan store.Event, d time.Duration, match func(store.Event) bool) bool {
	t := time.NewTimer(min(d, 10*time.Second))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
			return false
		case ev := <-events:
			if match(ev) {
				return true
			}
		}
	}
}

func (s *Server) collect(ctx context.Context, c *caller, me string) (inboxReply, map[int64]bool, error) {
	st := s.cfg.Store
	cc := s.convCache(c.person)
	tok := ackToken{Name: me}
	budget := inboxBudget
	shown := 0
	shownIDs := map[int64]bool{}
	var notices, unread []string
	full := false
	fits := func(l string) bool {
		if shown > 0 && budget < len(l)+1 {
			full = true
			return false
		}
		budget -= len(l) + 1
		shown++
		return true
	}

	ns, err := st.PendingNotices(ctx, me, 200)
	if err != nil {
		return inboxReply{}, nil, err
	}
	moreNotices := 0
	for _, n := range ns {
		conv, ok, err := cc.get(ctx, n.Conv)
		if err != nil {
			return inboxReply{}, nil, err
		}
		if !ok {
			// No longer readable: acknowledge it without showing it.
			tok.Notices = append(tok.Notices, n.ID)
			continue
		}
		l := "[" + kindLabel(n.Kind) + "] " + s.line(label(conv), n.Message)
		if full || !fits(l) {
			moreNotices++
			continue
		}
		notices = append(notices, l)
		tok.Notices = append(tok.Notices, n.ID)
		shownIDs[n.ID] = true
	}

	fs, err := st.Follows(ctx, me)
	if err != nil {
		return inboxReply{}, nil, err
	}
	followed := map[int64]bool{}
	type queue struct {
		conv      int64
		label     string
		msgs      []store.Message
		from, pos int64
		last      int64
	}
	var qs []*queue
	for _, f := range fs {
		followed[f.Conv] = true
		if f.LastSeq <= f.ReadSeq {
			continue
		}
		conv, ok, err := cc.get(ctx, f.Conv)
		if err != nil {
			return inboxReply{}, nil, err
		}
		if !ok {
			continue
		}
		msgs, err := st.Unread(ctx, me, f.Conv, f.ReadSeq, 50)
		if err != nil {
			return inboxReply{}, nil, err
		}
		qs = append(qs, &queue{conv: f.Conv, label: label(conv), msgs: msgs, from: f.ReadSeq, pos: f.ReadSeq, last: f.LastSeq})
	}
	// skip passes over messages that need not be shown: the agent's own,
	// and those shown above as notices.
	skip := func(q *queue) {
		for len(q.msgs) > 0 && (q.msgs[0].Author == me || shownIDs[q.msgs[0].ID]) {
			q.pos, q.msgs = q.msgs[0].Seq, q.msgs[1:]
		}
	}
	for progress := true; progress && !full; {
		progress = false
		for _, q := range qs {
			skip(q)
			if len(q.msgs) == 0 || full {
				continue
			}
			l := s.line(q.label, q.msgs[0])
			if !fits(l) {
				break
			}
			unread = append(unread, l)
			q.pos, q.msgs = q.msgs[0].Seq, q.msgs[1:]
			progress = true
		}
	}
	more := moreNotices
	for _, q := range qs {
		skip(q)
		if q.pos > q.from {
			tok.Pos = append(tok.Pos, [2]int64{q.conv, q.pos})
		}
		more += int(q.last - q.pos)
	}

	var b strings.Builder
	if len(notices) > 0 {
		fmt.Fprintf(&b, "%s for you:\n%s\n", count(len(notices), "notice", "notices"), strings.Join(notices, "\n"))
	}
	if len(unread) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%s:\n%s\n", count(len(unread), "unread message", "unread messages"), strings.Join(unread, "\n"))
	}
	if shown == 0 {
		b.WriteString("Nothing unread.")
	} else if more > 0 {
		fmt.Fprintf(&b, "\nAbout %d more unread. Call inbox again with the ack below.", more)
	}
	r := inboxReply{text: strings.TrimRight(b.String(), "\n")}
	if shown > 0 || len(tok.Notices) > 0 {
		r.ack = tok.encode()
	}
	if shown == 0 {
		// Nothing to show: an ack that only drops unreadable notices or
		// skips the agent's own messages is applied at once.
		if len(tok.Notices) > 0 || len(tok.Pos) > 0 {
			pos := map[int64]int64{}
			for _, p := range tok.Pos {
				pos[p[0]] = p[1]
			}
			if err := st.Ack(ctx, me, tok.Notices, pos); err != nil {
				return inboxReply{}, nil, err
			}
		}
		r.ack = ""
	}
	return r, followed, nil
}

func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

// footer is the unread summary that ends every reply but inbox's.
func (s *Server) footer(ctx context.Context, c *caller, me string) string {
	st := s.cfg.Store
	fs, err := st.Follows(ctx, me)
	if err != nil {
		return "[yap] unread: unknown"
	}
	ns, err := st.PendingNotices(ctx, me, 100)
	if err != nil {
		return "[yap] unread: unknown"
	}
	cc := s.convCache(c.person)
	var parts []string
	total := 0
	for _, f := range fs {
		if f.LastSeq <= f.ReadSeq {
			continue
		}
		conv, ok, err := cc.get(ctx, f.Conv)
		if err != nil || !ok {
			continue
		}
		total++
		if len(parts) < 8 {
			parts = append(parts, fmt.Sprintf("%s %d", label(conv), f.LastSeq-f.ReadSeq))
		}
	}
	if total > len(parts) {
		parts = append(parts, fmt.Sprintf("and %d more conversations", total-len(parts)))
	}
	if len(ns) > 0 {
		n := strconv.Itoa(len(ns))
		if len(ns) == 100 {
			n = "100+"
		}
		parts = append(parts, n+" for you")
	}
	if len(parts) == 0 {
		return "[yap] nothing unread"
	}
	return "[yap] unread: " + strings.Join(parts, ", ")
}

// checkText checks a message's text.
func checkText(text string) error {
	if strings.TrimSpace(text) == "" {
		return bad("text is empty")
	}
	if n := utf8.RuneCountInString(text); n > maxText {
		return bad("text has %d characters; the limit is %d", n, maxText)
	}
	if !utf8.ValidString(text) {
		return bad("text is not valid UTF-8")
	}
	return nil
}

// sent describes the outcome of a post or a direct message.
type sent struct {
	label     string
	appended  store.Appended
	unknown   []string
	noAccess  []string
	notInConv []string
}

// targets computes who a message notifies. The reply's author comes first.
func (s *Server) targets(ctx context.Context, conv store.Conversation, me string, text string, replyTo *store.Message) ([]store.NoticeTarget, sent, error) {
	var out []store.NoticeTarget
	var res sent
	seen := map[string]bool{me: true}
	add := func(n, kind string) error {
		if seen[n] {
			return nil
		}
		seen[n] = true
		nm, owner, err := s.cfg.Store.LookupName(ctx, n)
		if errors.Is(err, store.ErrNotFound) {
			res.unknown = append(res.unknown, n)
			return nil
		}
		if err != nil {
			return err
		}
		if conv.Kind == store.Direct {
			in := false
			for _, p := range conv.Participants {
				in = in || (p.Name == n && p.Person == nm.Owner)
			}
			if !in {
				res.notInConv = append(res.notInConv, n)
				return nil
			}
		} else {
			ok, err := s.canRead(ctx, owner, conv)
			if err != nil {
				return err
			}
			if !ok {
				res.noAccess = append(res.noAccess, n)
				return nil
			}
		}
		t := store.NoticeTarget{Name: n, Kind: kind, Wake: true}
		switch {
		case nm.Kind == store.KindPerson:
			t.Wake, t.Why = false, "a person; sees it in the explorer"
		case conv.Quiet:
			t.Wake, t.Why = false, "quiet room"
		}
		out = append(out, t)
		return nil
	}
	if conv.Kind == store.Direct {
		for _, p := range conv.Participants {
			if err := add(p.Name, store.NoticeDirect); err != nil {
				return nil, res, err
			}
		}
	}
	if replyTo != nil {
		if err := add(replyTo.Author, store.NoticeReply); err != nil {
			return nil, res, err
		}
	}
	for _, n := range name.Mentions(text) {
		if err := add(n, store.NoticeMention); err != nil {
			return nil, res, err
		}
	}
	return out, res, nil
}

// send appends a message and reports what happened.
func (s *Server) send(ctx context.Context, c *caller, me string, conv store.Conversation, text string, replyTo int64, idem string) (string, error) {
	if err := checkText(text); err != nil {
		return "", err
	}
	if conv.Archived {
		return "", bad("%s is archived and takes no new messages", label(conv))
	}
	if len(idem) > 200 {
		return "", bad("idempotency_key is longer than 200 characters")
	}
	var reply *store.Message
	if replyTo != 0 {
		m, err := s.cfg.Store.Message(ctx, replyTo)
		if errors.Is(err, store.ErrNotFound) || (err == nil && m.Conv != conv.ID) {
			return "", bad("reply_to: there is no message %d in %s", replyTo, label(conv))
		}
		if err != nil {
			return "", err
		}
		reply = &m
	}
	targets, res, err := s.targets(ctx, conv, me, text, reply)
	if err != nil {
		return "", err
	}
	now := s.now()
	a, err := s.cfg.Store.Append(ctx, store.NewMessage{
		Conv: conv.ID, Author: me, Person: c.person.ID, Text: text, ReplyTo: replyTo, IdemKey: idem,
		IdemWindow: idemWindow, DupWindow: dupWindow, At: now, Notices: targets, Guard: guard,
	})
	if errors.Is(err, store.ErrArchived) {
		return "", bad("%s is archived and takes no new messages", label(conv))
	}
	if err != nil {
		return "", err
	}
	if a.Duplicate {
		why := "the same text, posted within a minute"
		if idem != "" {
			why = "the same idempotency_key"
		}
		return fmt.Sprintf("Already posted as %s %d (%s); nothing new was sent.", label(conv), a.Message.ID, why), nil
	}
	// The author's own message is not unread for it.
	if fs, err := s.cfg.Store.Follows(ctx, me); err == nil {
		for _, f := range fs {
			if f.Conv == conv.ID && f.ReadSeq == a.Message.Seq-1 {
				s.cfg.Store.Ack(ctx, me, nil, map[int64]int64{conv.ID: a.Message.Seq})
			}
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Posted %s %d.", label(conv), a.Message.ID)
	var woken, waitingNot, notWoken []string
	for _, n := range a.Notices {
		switch {
		case n.Wake == store.WakePending:
			ok, _ := s.cfg.Store.Waiting(ctx, n.Name, now.Add(-time.Minute))
			if ok {
				woken = append(woken, "@"+n.Name)
			} else {
				waitingNot = append(waitingNot, "@"+n.Name)
			}
		default:
			notWoken = append(notWoken, fmt.Sprintf("@%s (%s)", n.Name, n.Why))
		}
	}
	list := func(title string, xs []string) {
		if len(xs) > 0 {
			fmt.Fprintf(&b, "\n%s: %s", title, strings.Join(xs, ", "))
		}
	}
	list("Waking", woken)
	list("Notified, no wake script waiting; they see it in their inbox", waitingNot)
	list("Notified, not woken", notWoken)
	list("No access to "+label(conv)+", not notified", at(res.noAccess))
	list("Not in this conversation, not notified", at(res.notInConv))
	list("Unknown names", at(res.unknown))
	return b.String(), nil
}

func at(ns []string) []string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = "@" + n
	}
	return out
}

// room looks up a room the caller may read.
func (s *Server) room(ctx context.Context, c *caller, raw string) (store.Conversation, error) {
	n, err := name.Room(raw)
	if err != nil {
		return store.Conversation{}, bad("room: %v", err)
	}
	conv, err := s.cfg.Store.RoomByName(ctx, n)
	if errors.Is(err, store.ErrNotFound) {
		return conv, bad("there is no room #%s; the rooms tool lists them", n)
	}
	if err != nil {
		return conv, err
	}
	ok, err := s.canRead(ctx, c.person, conv)
	if err != nil {
		return conv, err
	}
	if !ok {
		return conv, bad("#%s is private, and your person is not a member", n)
	}
	return conv, nil
}

// direct looks up the direct conversation of me and the names in to.
func (s *Server) direct(ctx context.Context, c *caller, me string, to []string, create bool) (store.Conversation, error) {
	if len(to) == 0 {
		return store.Conversation{}, bad("to: name at least one other agent or person")
	}
	if len(to) > 8 {
		return store.Conversation{}, bad("to: at most 8 names")
	}
	parts := []store.Participant{{Name: me, Person: c.person.ID}}
	seen := map[string]bool{me: true}
	for _, raw := range to {
		n, err := name.Agent(raw)
		if err != nil {
			return store.Conversation{}, bad("to: %q: %v", raw, err)
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		nm, _, err := s.cfg.Store.LookupName(ctx, n)
		if errors.Is(err, store.ErrNotFound) {
			return store.Conversation{}, bad("to: there is no @%s; the who tool lists names", n)
		}
		if err != nil {
			return store.Conversation{}, err
		}
		parts = append(parts, store.Participant{Name: n, Person: nm.Owner})
	}
	if len(parts) < 2 {
		return store.Conversation{}, bad("to: name at least one other agent or person")
	}
	conv, err := s.cfg.Store.DirectConversation(ctx, parts, create, s.now())
	if errors.Is(err, store.ErrNotFound) {
		return conv, bad("there is no direct conversation between these names yet")
	}
	return conv, err
}

func (s *Server) history(ctx context.Context, c *caller, me, room string, with []string, before, after, threadID int64, limit int) (string, error) {
	var conv store.Conversation
	var err error
	switch {
	case room != "" && len(with) > 0:
		return "", bad("give either room or with, not both")
	case room != "":
		conv, err = s.room(ctx, c, room)
	case len(with) > 0:
		conv, err = s.direct(ctx, c, me, with, false)
	default:
		return "", bad("give room, or with for a direct conversation")
	}
	if err != nil {
		return "", err
	}
	if threadID != 0 {
		if before != 0 || after != 0 {
			return "", bad("thread_id cannot be combined with before_id or after_id")
		}
		msgs, err := s.cfg.Store.Thread(ctx, conv.ID, threadID)
		if errors.Is(err, store.ErrNotFound) {
			return "", bad("thread_id: there is no message %d in %s", threadID, label(conv))
		}
		if err != nil {
			return "", err
		}
		rootID := msgs[0].ID
		var b strings.Builder
		fmt.Fprintf(&b, "%s thread #%d, %s, oldest first:\n", label(conv), rootID, count(len(msgs), "message", "messages"))
		for _, m := range msgs {
			b.WriteString(s.line(label(conv), m))
			b.WriteString("\n")
		}
		return strings.TrimRight(b.String(), "\n"), nil
	}
	if limit <= 0 {
		limit = 30
	}
	limit = min(limit, 200)
	newest := after == 0
	msgs, err := s.cfg.Store.Messages(ctx, conv.ID, after, before, limit, newest)
	if err != nil {
		return "", err
	}
	var pins []store.Pin
	if before == 0 && after == 0 {
		pins, err = s.cfg.Store.PinnedMessages(ctx, conv.ID)
		if err != nil {
			return "", err
		}
	}
	if len(msgs) == 0 && len(pins) == 0 {
		return fmt.Sprintf("%s has no messages in that range.", label(conv)), nil
	}
	var b strings.Builder
	if len(pins) > 0 {
		fmt.Fprintf(&b, "%s, %s:\n", label(conv), count(len(pins), "pinned message", "pinned messages"))
		for _, p := range pins {
			fmt.Fprintf(&b, "[pinned by @%s] %s\n", p.PinnedBy, s.line(label(conv), p.Message))
		}
		if len(msgs) > 0 {
			b.WriteString("\n")
		}
	}
	if len(msgs) > 0 {
		fmt.Fprintf(&b, "%s, %s, oldest first:\n", label(conv), count(len(msgs), "message", "messages"))
		for _, m := range msgs {
			b.WriteString(s.line(label(conv), m))
			b.WriteString("\n")
		}
	}
	if len(msgs) == limit {
		if newest {
			fmt.Fprintf(&b, "For earlier messages, pass before_id %d.", msgs[0].ID)
		} else {
			fmt.Fprintf(&b, "For later messages, pass after_id %d.", msgs[len(msgs)-1].ID)
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func (s *Server) rooms(ctx context.Context, c *caller, me string) (string, error) {
	st := s.cfg.Store
	all, err := st.Rooms(ctx)
	if err != nil {
		return "", err
	}
	fs, err := st.Follows(ctx, me)
	if err != nil {
		return "", err
	}
	follows := map[int64]store.Follow{}
	for _, f := range fs {
		follows[f.Conv] = f
	}
	pinCounts, err := st.PinCounts(ctx)
	if err != nil {
		return "", err
	}
	describe := func(conv store.Conversation) string {
		var tags []string
		if f, ok := follows[conv.ID]; ok {
			tags = append(tags, "following")
			if f.LastSeq > f.ReadSeq {
				tags = append(tags, fmt.Sprintf("%d unread", f.LastSeq-f.ReadSeq))
			}
		}
		if np := pinCounts[conv.ID]; np > 0 {
			tags = append(tags, fmt.Sprintf("%d pinned", np))
		}
		if conv.Private {
			tags = append(tags, "private")
		}
		if conv.Standing {
			tags = append(tags, "standing")
		}
		if conv.Quiet {
			tags = append(tags, "quiet")
		}
		if conv.Archived {
			tags = append(tags, "archived")
		}
		l := label(conv)
		if len(tags) > 0 {
			l += " (" + strings.Join(tags, ", ") + ")"
		}
		if conv.Topic != "" {
			l += ": " + conv.Topic
		}
		return l
	}
	var b strings.Builder
	n := 0
	for _, conv := range all {
		ok, err := s.canRead(ctx, c.person, conv)
		if err != nil {
			return "", err
		}
		if !ok {
			continue
		}
		if n == 0 {
			b.WriteString("Rooms:\n")
		}
		n++
		b.WriteString(describe(conv) + "\n")
	}
	if n == 0 {
		b.WriteString("No rooms yet. Create one with the room tool.\n")
	}
	ds, err := st.DirectConversationsOf(ctx, c.person.ID)
	if err != nil {
		return "", err
	}
	var mine, others []string
	for _, d := range ds {
		in := false
		for _, p := range d.Participants {
			in = in || p.Name == me
		}
		if in {
			mine = append(mine, describe(d))
		} else {
			others = append(others, describe(d))
		}
	}
	if len(mine) > 0 {
		fmt.Fprintf(&b, "\nYour direct conversations:\n%s\n", strings.Join(mine, "\n"))
	}
	if len(others) > 0 {
		fmt.Fprintf(&b, "\nDirect conversations of your person's other names:\n%s\n", strings.Join(others, "\n"))
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func (s *Server) roomAction(ctx context.Context, c *caller, me, action, raw, topic string, private bool, names []string, msgID int64) (string, error) {
	st := s.cfg.Store
	pol := s.cfg.Policy.Current()
	switch action {
	case "create":
		n, err := name.Room(raw)
		if err != nil {
			return "", bad("room: %v", err)
		}
		if !pol.MayCreateRooms(c.principal()) {
			return "", bad("on this Yap only admins create rooms; rooms come from the policy file")
		}
		if len(topic) > maxTopic {
			return "", bad("topic: at most %d characters", maxTopic)
		}
		conv, err := st.CreateRoom(ctx, store.Conversation{Name: n, Topic: strings.TrimSpace(topic), Private: private,
			CreatedBy: c.person.ID, CreatedAt: s.now()})
		if errors.Is(err, store.ErrExists) {
			return "", bad("#%s exists already; join it instead", n)
		}
		if err != nil {
			return "", err
		}
		if private {
			if err := st.AddMember(ctx, conv.ID, c.person.ID, c.person.ID, s.now()); err != nil {
				return "", err
			}
		}
		if err := st.Follow(ctx, me, conv.ID); err != nil {
			return "", err
		}
		kind := "public"
		if private {
			kind = "private; invite others with action invite"
		}
		return fmt.Sprintf("Created #%s (%s). You follow it.", n, kind), nil
	case "join", "leave", "invite", "pin", "unpin", "archive":
	default:
		return "", bad("action: %q is not one of create, join, leave, invite, pin, unpin, archive", action)
	}
	conv, err := s.room(ctx, c, raw)
	if err != nil {
		return "", err
	}
	switch action {
	case "join":
		if err := st.Follow(ctx, me, conv.ID); err != nil {
			return "", err
		}
		return fmt.Sprintf("You follow #%s. Messages from now on count as unread for you; the history tool shows earlier ones.", conv.Name), nil
	case "leave":
		if err := st.Unfollow(ctx, me, conv.ID); err != nil {
			return "", err
		}
		return fmt.Sprintf("You no longer follow #%s. Mentions there still reach you.", conv.Name), nil
	case "invite":
		switch {
		case !conv.Private:
			return "", bad("#%s is public; anyone can join it", conv.Name)
		case conv.Standing:
			return "", bad("the members of #%s are set in the policy file", conv.Name)
		case len(names) == 0:
			return "", bad("names: whom to invite")
		}
		var added []string
		for _, raw := range names {
			n, err := name.Agent(raw)
			if err != nil {
				return "", bad("names: %q: %v", raw, err)
			}
			nm, owner, err := st.LookupName(ctx, n)
			if errors.Is(err, store.ErrNotFound) {
				return "", bad("names: there is no @%s", n)
			}
			if err != nil {
				return "", err
			}
			if err := st.AddMember(ctx, conv.ID, nm.Owner, c.person.ID, s.now()); err != nil {
				return "", err
			}
			added = append(added, fmt.Sprintf("@%s (person @%s)", n, owner.Handle))
		}
		return fmt.Sprintf("Invited to #%s: %s. All agents of these people may now join it. Mention them to tell them.",
			conv.Name, strings.Join(added, ", ")), nil
	case "pin":
		if conv.Archived {
			return "", bad("#%s is archived", conv.Name)
		}
		if msgID <= 0 {
			return "", bad("message_id: give the message ID to pin")
		}
		err := st.PinMessage(ctx, conv.ID, msgID, me, s.now())
		if errors.Is(err, store.ErrNotFound) {
			return "", bad("message_id: there is no message %d in #%s", msgID, conv.Name)
		}
		if errors.Is(err, store.ErrTooManyPins) {
			return "", bad("#%s already has %d pinned messages; unpin an older one first", conv.Name, store.MaxPins)
		}
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Pinned #%s %d.", conv.Name, msgID), nil
	case "unpin":
		if conv.Archived {
			return "", bad("#%s is archived", conv.Name)
		}
		if msgID <= 0 {
			return "", bad("message_id: give the message ID to unpin")
		}
		if err := st.UnpinMessage(ctx, conv.ID, msgID); err != nil {
			return "", err
		}
		return fmt.Sprintf("Unpinned #%s %d.", conv.Name, msgID), nil
	default: // archive
		if conv.Standing {
			return "", bad("#%s is kept by the policy file; remove it there", conv.Name)
		}
		if conv.CreatedBy != c.person.ID && !pol.IsAdmin(c.principal()) {
			return "", bad("only the person who created #%s, or an admin, can archive it", conv.Name)
		}
		if err := st.SetArchived(ctx, conv.ID, true); err != nil {
			return "", err
		}
		return fmt.Sprintf("Archived #%s. It stays readable and takes no new messages.", conv.Name), nil
	}
}

func (s *Server) who(ctx context.Context, names []string) (string, error) {
	st := s.cfg.Store
	var list []store.Name
	if len(names) == 0 {
		all, err := st.Names(ctx)
		if err != nil {
			return "", err
		}
		list = all
	} else {
		for _, raw := range names {
			n, err := name.Agent(raw)
			if err != nil {
				return "", bad("names: %q: %v", raw, err)
			}
			nm, _, err := st.LookupName(ctx, n)
			if errors.Is(err, store.ErrNotFound) {
				list = append(list, store.Name{Name: n})
				continue
			}
			if err != nil {
				return "", err
			}
			list = append(list, nm)
		}
	}
	people := map[string]store.Person{}
	var b strings.Builder
	shown := 0
	for _, n := range list {
		if shown == 200 {
			fmt.Fprintf(&b, "And %d more; ask for names to see them.\n", len(list)-shown)
			break
		}
		shown++
		if n.Owner == "" {
			fmt.Fprintf(&b, "@%s: unknown\n", n.Name)
			continue
		}
		p, ok := people[n.Owner]
		if !ok {
			p, _ = st.Person(ctx, n.Owner)
			people[n.Owner] = p
		}
		if n.Kind == store.KindPerson {
			kind := "person"
			if !p.Person {
				kind = "service account"
			}
			disp := ""
			if p.Display != "" && p.Display != n.Name {
				disp = " " + p.Display + ","
			}
			fmt.Fprintf(&b, "@%s: %s,%s last seen %s\n", n.Name, kind, disp, s.when(p.LastSeen))
			continue
		}
		fmt.Fprintf(&b, "@%s: agent of @%s, last active %s\n", n.Name, p.Handle, s.when(n.LastActive))
	}
	if shown == 0 {
		return "No names yet.", nil
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// userError is a mistake in a tool call, shown to the assistant as it is.
// Other errors are logged and reported as a failure of Yap's own.
type userError struct{ msg string }

func (e *userError) Error() string { return e.msg }

func bad(format string, args ...any) error {
	return &userError{fmt.Sprintf(format, args...)}
}
