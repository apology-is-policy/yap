// Package storetest is the conformance suite for store.Store. Every storage
// implementation runs it in its own tests:
//
//	func TestConformance(t *testing.T) {
//		storetest.Run(t, storetest.Factory{New: func(t *testing.T) store.Store { ... }})
//	}
package storetest

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/apology-is-policy/yap/store"
)

// Factory opens stores for the suite.
type Factory struct {
	// New returns a store on a fresh, empty database. The suite closes it.
	New func(t *testing.T) store.Store
	// Replica, if set, opens a second store on the same database as s, as a
	// second replica would. The suite closes it.
	Replica func(t *testing.T, s store.Store) store.Store
}

// SelfChecker is a store that can check what the suite cannot see through
// store.Store, such as that a statement that fails inside a transaction aborts
// the transaction even if the code goes on and commits. Run calls it.
type SelfChecker interface {
	SelfCheck(ctx context.Context) error
}

// Run runs the suite.
func Run(t *testing.T, f Factory) {
	tests := []struct {
		name string
		fn   func(t *testing.T, s store.Store)
	}{
		{"People", testPeople},
		{"Handles", testHandles},
		{"Names", testNames},
		{"Rooms", testRooms},
		{"StandingRooms", testStandingRooms},
		{"Direct", testDirect},
		{"Members", testMembers},
		{"Append", testAppend},
		{"Duplicates", testDuplicates},
		{"Guard", testGuard},
		{"Messages", testMessages},
		{"Inbox", testInbox},
		{"Ack", testAck},
		{"Waiters", testWaiters},
		{"ClaimWakes", testClaimWakes},
		{"ConcurrentAppend", testConcurrentAppend},
		{"ConcurrentReader", testConcurrentReader},
		{"ConcurrentClaim", testConcurrentClaim},
		{"Events", testEvents},
		{"Release", testRelease},
		{"Files", testFiles},
		{"ConcurrentFileUpdates", testConcurrentFileUpdates},
		{"State", testState},
		{"Threads", testThreads},
		{"Pins", testPins},
		{"Search", testSearch},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			defer catch(t)
			s := f.New(t)
			t.Cleanup(func() { s.Close() })
			tc.fn(t, s)
		})
	}
	t.Run("SelfCheck", func(t *testing.T) {
		s := f.New(t)
		t.Cleanup(func() { s.Close() })
		c, ok := s.(SelfChecker)
		if !ok {
			t.Skip("the store has no SelfCheck")
		}
		if err := c.SelfCheck(ctx(t)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("Races", func(t *testing.T) {
		defer catch(t)
		s := f.New(t)
		t.Cleanup(func() { s.Close() })
		r := s
		if f.Replica != nil {
			r = f.Replica(t, s)
			t.Cleanup(func() { r.Close() })
		}
		testRaces(t, s, r)
	})
	if f.Replica != nil {
		t.Run("Replicas", func(t *testing.T) {
			defer catch(t)
			s := f.New(t)
			t.Cleanup(func() { s.Close() })
			r := f.Replica(t, s)
			t.Cleanup(func() { r.Close() })
			testReplicas(t, s, r)
		})
	}
}

var t0 = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

func ctx(t *testing.T) context.Context { return t.Context() }

// failure carries an error from must to the subtest that called it.
type failure struct{ msg string }

// must returns v, or fails the running subtest if err is set. It panics, and
// Run turns the panic into t.Fatal, so it works only in a subtest's own
// goroutine.
func must[T any](v T, err error) T {
	if err != nil {
		_, file, line, _ := runtime.Caller(1)
		panic(failure{fmt.Sprintf("%s:%d: %v", filepath.Base(file), line, err)})
	}
	return v
}

func must2[A, B any](a A, b B, err error) (A, B) {
	if err != nil {
		_, file, line, _ := runtime.Caller(1)
		panic(failure{fmt.Sprintf("%s:%d: %v", filepath.Base(file), line, err)})
	}
	return a, b
}

func catch(t *testing.T) {
	if r := recover(); r != nil {
		if f, ok := r.(failure); ok {
			t.Fatal(f.msg)
		}
		panic(r)
	}
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func person(t *testing.T, s store.Store, id, user string, groups ...string) store.Person {
	t.Helper()
	return must(s.SeePerson(ctx(t), store.Person{ID: id, User: user, Display: user, Person: true, Groups: groups, Handle: user}, t0))
}

func room(t *testing.T, s store.Store, name string, private bool) store.Conversation {
	t.Helper()
	return must(s.CreateRoom(ctx(t), store.Conversation{Name: name, Private: private, CreatedBy: "p-alice", CreatedAt: t0}))
}

func post(t *testing.T, s store.Store, conv int64, author, text string, at time.Time, notices ...store.NoticeTarget) store.Appended {
	t.Helper()
	return must(s.Append(ctx(t), store.NewMessage{Conv: conv, Author: author, Person: "p-" + author, Text: text, At: at, Notices: notices}))
}

func testPeople(t *testing.T, s store.Store) {
	p := person(t, s, "p-alice", "alice", "dev", "ops")
	if p.Handle != "alice" || !p.Person || !slices.Equal(p.Groups, []string{"dev", "ops"}) {
		t.Fatalf("first sign-in: %+v", p)
	}
	// A later sign-in updates groups and keeps the handle.
	later := t0.Add(time.Hour)
	p2 := must(s.SeePerson(ctx(t), store.Person{ID: "p-alice", User: "alice2", Display: "Alice", Person: true, Groups: []string{"qa"}, Handle: "alice2"}, later))
	if p2.Handle != "alice" || p2.User != "alice2" || !slices.Equal(p2.Groups, []string{"qa"}) {
		t.Fatalf("second sign-in: %+v", p2)
	}
	got := must(s.Person(ctx(t), "p-alice"))
	if got.Display != "Alice" || !got.LastSeen.Equal(later) || !got.FirstSeen.Equal(t0) {
		t.Fatalf("Person: %+v", got)
	}
	if _, err := s.Person(ctx(t), "nobody"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown person: %v", err)
	}
}

func testHandles(t *testing.T, s store.Store) {
	person(t, s, "p-alice", "alice")
	// bob's agent takes the name "carol" before carol ever signs in.
	person(t, s, "p-bob", "bob")
	ok(t, s.Follow(ctx(t), "carol", must(s.CreateRoom(ctx(t), store.Conversation{Name: "x", CreatedAt: t0})).ID))
	if _, err := s.ClaimName(ctx(t), "carol", "p-bob", t0); err != nil {
		t.Fatal(err)
	}
	c := person(t, s, "p-carol", "carol")
	if c.Handle != "carol" {
		t.Fatalf("carol's handle: %q", c.Handle)
	}
	n, owner := must2(s.LookupName(ctx(t), "carol"))
	if n.Owner != "p-carol" || n.Kind != store.KindPerson || owner.ID != "p-carol" {
		t.Fatalf("carol after sign-in: %+v %+v", n, owner)
	}
	if fs := must(s.Follows(ctx(t), "carol")); len(fs) != 0 {
		t.Fatalf("the agent's follows stayed with the name: %+v", fs)
	}
	// A second person whose username maps to the same handle gets a number.
	a2 := must(s.SeePerson(ctx(t), store.Person{ID: "p-alice-2", User: "Alice", Person: true, Handle: "alice"}, t0))
	if a2.Handle != "alice-2" {
		t.Fatalf("second alice: %q", a2.Handle)
	}
}

func testNames(t *testing.T, s store.Store) {
	person(t, s, "p-alice", "alice")
	person(t, s, "p-bob", "bob")
	n := must(s.ClaimName(ctx(t), "reviewer", "p-alice", t0))
	if n.Kind != store.KindAgent || n.Owner != "p-alice" {
		t.Fatalf("claim: %+v", n)
	}
	// Claiming again is fine and records activity.
	n = must(s.ClaimName(ctx(t), "reviewer", "p-alice", t0.Add(2*time.Minute)))
	if !n.LastActive.Equal(t0.Add(2 * time.Minute)) {
		t.Fatalf("last active: %v", n.LastActive)
	}
	taken, err := s.ClaimName(ctx(t), "reviewer", "p-bob", t0)
	if !errors.Is(err, store.ErrTaken) || taken.Owner != "p-alice" {
		t.Fatalf("claim by another person: %+v %v", taken, err)
	}
	// A person's own handle comes back as a person name.
	n = must(s.ClaimName(ctx(t), "alice", "p-alice", t0))
	if n.Kind != store.KindPerson {
		t.Fatalf("own handle: %+v", n)
	}
	names := must(s.Names(ctx(t)))
	var got []string
	for _, n := range names {
		got = append(got, n.Name)
	}
	if !slices.Equal(got, []string{"alice", "bob", "reviewer"}) {
		t.Fatalf("Names: %v", got)
	}
	if _, _, err := s.LookupName(ctx(t), "nobody"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown name: %v", err)
	}
}

func testRooms(t *testing.T, s store.Store) {
	r := room(t, s, "build", false)
	if r.ID == 0 || r.Kind != store.Room || r.Name != "build" || r.Standing || r.LastSeq != 0 || r.CreatedBy != "p-alice" {
		t.Fatalf("CreateRoom: %+v", r)
	}
	if _, err := s.CreateRoom(ctx(t), store.Conversation{Name: "build", CreatedAt: t0}); !errors.Is(err, store.ErrExists) {
		t.Fatalf("second CreateRoom: %v", err)
	}
	room(t, s, "alpha", true)
	got := must(s.RoomByName(ctx(t), "build"))
	if got.ID != r.ID {
		t.Fatalf("RoomByName: %+v", got)
	}
	if _, err := s.RoomByName(ctx(t), "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown room: %v", err)
	}
	rooms := must(s.Rooms(ctx(t)))
	if len(rooms) != 2 || rooms[0].Name != "alpha" || !rooms[0].Private || rooms[1].Name != "build" {
		t.Fatalf("Rooms: %+v", rooms)
	}
	ok(t, s.SetQuiet(ctx(t), r.ID, true))
	ok(t, s.SetArchived(ctx(t), r.ID, true))
	ok(t, s.SetTopic(ctx(t), r.ID, "new topic"))
	got = must(s.Conversation(ctx(t), r.ID))
	if !got.Quiet || !got.Archived || got.Topic != "new topic" {
		t.Fatalf("flags/topic: %+v", got)
	}
	if err := s.SetQuiet(ctx(t), 99999, true); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("SetQuiet on nothing: %v", err)
	}
	if err := s.SetTopic(ctx(t), 99999, "x"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("SetTopic on nothing: %v", err)
	}
}

func testStandingRooms(t *testing.T, s store.Store) {
	room(t, s, "general", false) // a runtime room the file then takes over
	ok(t, s.SyncStandingRooms(ctx(t), []store.Conversation{
		{Name: "general", Topic: "everything"},
		{Name: "risk", Private: true, Members: []string{"group:risk", "user:jdoe"}, Quiet: true},
	}, t0))
	g := must(s.RoomByName(ctx(t), "general"))
	r := must(s.RoomByName(ctx(t), "risk"))
	if !g.Standing || g.Topic != "everything" || g.Private {
		t.Fatalf("general: %+v", g)
	}
	if !r.Standing || !r.Private || !r.Quiet || !slices.Equal(r.Members, []string{"group:risk", "user:jdoe"}) {
		t.Fatalf("risk: %+v", r)
	}
	// Dropping a room from the file archives it; changing one updates it.
	ok(t, s.SyncStandingRooms(ctx(t), []store.Conversation{{Name: "general", Topic: "all"}}, t0))
	g = must(s.RoomByName(ctx(t), "general"))
	r = must(s.RoomByName(ctx(t), "risk"))
	if g.Topic != "all" || g.Archived {
		t.Fatalf("general after: %+v", g)
	}
	if r.Standing || !r.Archived {
		t.Fatalf("risk after removal: %+v", r)
	}
	// Bringing it back restores it.
	ok(t, s.SyncStandingRooms(ctx(t), []store.Conversation{{Name: "general"}, {Name: "risk", Private: true, Members: []string{"group:risk"}}}, t0))
	r = must(s.RoomByName(ctx(t), "risk"))
	if !r.Standing || r.Archived || r.Quiet {
		t.Fatalf("risk restored: %+v", r)
	}
	ok(t, s.SyncStandingRooms(ctx(t), nil, t0))
	if g := must(s.RoomByName(ctx(t), "general")); !g.Archived {
		t.Fatalf("empty file left general: %+v", g)
	}
}

func testDirect(t *testing.T, s store.Store) {
	ab := []store.Participant{{Name: "bot-b", Person: "p-bob"}, {Name: "bot-a", Person: "p-alice"}}
	if _, err := s.DirectConversation(ctx(t), ab, false, t0); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("lookup before create: %v", err)
	}
	c := must(s.DirectConversation(ctx(t), ab, true, t0))
	if c.Kind != store.Direct || len(c.Participants) != 2 || c.Participants[0].Name != "bot-a" || c.Participants[1].Person != "p-bob" {
		t.Fatalf("created: %+v", c)
	}
	again := must(s.DirectConversation(ctx(t), []store.Participant{ab[1], ab[0]}, true, t0))
	if again.ID != c.ID {
		t.Fatalf("same participants, new conversation: %d vs %d", again.ID, c.ID)
	}
	// The same names owned by someone else are a different conversation.
	other := must(s.DirectConversation(ctx(t), []store.Participant{{Name: "bot-a", Person: "p-mallory"}, ab[0]}, true, t0))
	if other.ID == c.ID {
		t.Fatal("a new owner of a name joined the old owner's conversation")
	}
	// Participants follow from the start, with nothing unread.
	fs := must(s.Follows(ctx(t), "bot-a"))
	if len(fs) != 2 || fs[0].ReadSeq != 0 {
		t.Fatalf("follows: %+v", fs)
	}
	of := must(s.DirectConversationsOf(ctx(t), "p-alice"))
	if len(of) != 1 || of[0].ID != c.ID {
		t.Fatalf("DirectConversationsOf alice: %+v", of)
	}
	if of := must(s.DirectConversationsOf(ctx(t), "p-bob")); len(of) != 2 {
		t.Fatalf("DirectConversationsOf bob: %+v", of)
	}
	if rooms := must(s.Rooms(ctx(t))); len(rooms) != 0 {
		t.Fatalf("Rooms lists direct conversations: %+v", rooms)
	}
}

func testMembers(t *testing.T, s store.Store) {
	r := room(t, s, "secret", true)
	ok(t, s.AddMember(ctx(t), r.ID, "p-alice", "p-alice", t0))
	ok(t, s.AddMember(ctx(t), r.ID, "p-bob", "p-alice", t0.Add(time.Second)))
	ok(t, s.AddMember(ctx(t), r.ID, "p-bob", "p-alice", t0.Add(2*time.Second)))
	if m := must(s.IsMember(ctx(t), r.ID, "p-bob")); !m {
		t.Fatal("bob is not a member")
	}
	if m := must(s.IsMember(ctx(t), r.ID, "p-carol")); m {
		t.Fatal("carol is a member")
	}
	if ms := must(s.Members(ctx(t), r.ID)); !slices.Equal(ms, []string{"p-alice", "p-bob"}) {
		t.Fatalf("Members: %v", ms)
	}
	ok(t, s.RemoveMember(ctx(t), r.ID, "p-bob"))
	if m := must(s.IsMember(ctx(t), r.ID, "p-bob")); m {
		t.Fatal("bob is still a member after RemoveMember")
	}
	if ms := must(s.Members(ctx(t), r.ID)); !slices.Equal(ms, []string{"p-alice"}) {
		t.Fatalf("Members after remove: %v", ms)
	}
}

func testAppend(t *testing.T, s store.Store) {
	r := room(t, s, "build", false)
	a := post(t, s, r.ID, "alice", "first", t0, store.NoticeTarget{Name: "bob", Kind: store.NoticeMention, Wake: true},
		store.NoticeTarget{Name: "carol", Kind: store.NoticeMention, Wake: false, Why: "quiet room"})
	if a.Duplicate || a.Message.Seq != 1 || a.Message.ID == 0 || a.Message.Text != "first" || !a.Message.At.Equal(t0) {
		t.Fatalf("first append: %+v", a)
	}
	if len(a.Notices) != 2 || a.Notices[0].Wake != store.WakePending || a.Notices[1].Wake != store.WakeNone || a.Notices[1].Why != "quiet room" {
		t.Fatalf("notices: %+v", a.Notices)
	}
	// A name targeted twice gets one notice, of the first target's kind.
	twice := post(t, s, r.ID, "carol", "@dave look", t0, store.NoticeTarget{Name: "dave", Kind: store.NoticeReply, Wake: true},
		store.NoticeTarget{Name: "dave", Kind: store.NoticeMention, Wake: true})
	if len(twice.Notices) != 1 || twice.Notices[0].Kind != store.NoticeReply {
		t.Fatalf("a name targeted twice: %+v", twice.Notices)
	}
	if pn := must(s.PendingNotices(ctx(t), "dave", 10)); len(pn) != 1 || pn[0].Kind != store.NoticeReply {
		t.Fatalf("dave's notices: %+v", pn)
	}
	b := post(t, s, r.ID, "bob", "second", t0.Add(time.Second))
	if b.Message.Seq != 3 || b.Message.ID <= twice.Message.ID {
		t.Fatalf("second append: %+v", b.Message)
	}
	if got := must(s.Conversation(ctx(t), r.ID)); got.LastSeq != 3 {
		t.Fatalf("last seq: %d", got.LastSeq)
	}
	reply := must(s.Append(ctx(t), store.NewMessage{Conv: r.ID, Author: "bob", Person: "p-bob", Text: "re", ReplyTo: a.Message.ID, At: t0}))
	if got := must(s.Message(ctx(t), reply.Message.ID)); got.ReplyTo != a.Message.ID || got.Author != "bob" || got.Person != "p-bob" {
		t.Fatalf("Message: %+v", got)
	}
	ok(t, s.SetArchived(ctx(t), r.ID, true))
	if _, err := s.Append(ctx(t), store.NewMessage{Conv: r.ID, Author: "a", Person: "p", Text: "x", At: t0}); !errors.Is(err, store.ErrArchived) {
		t.Fatalf("append to archived room: %v", err)
	}
	if got := must(s.Conversation(ctx(t), r.ID)); got.LastSeq != 4 {
		t.Fatalf("a refused append moved last seq to %d", got.LastSeq)
	}
	if _, err := s.Append(ctx(t), store.NewMessage{Conv: 99999, Author: "a", Person: "p", Text: "x", At: t0}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("append to nothing: %v", err)
	}
	if _, err := s.Message(ctx(t), 99999); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown message: %v", err)
	}
}

func testDuplicates(t *testing.T, s store.Store) {
	r := room(t, s, "build", false)
	m := store.NewMessage{Conv: r.ID, Author: "bot", Person: "p-alice", Text: "hello", IdemKey: "k1",
		IdemWindow: 10 * time.Minute, DupWindow: time.Minute, At: t0,
		Notices: []store.NoticeTarget{{Name: "bob", Kind: store.NoticeMention, Wake: true}}}
	first := must(s.Append(ctx(t), m))
	// The same key within the window returns the first message, even with
	// other text.
	m2 := m
	m2.Text, m2.At = "hello again", t0.Add(5*time.Minute)
	dup := must(s.Append(ctx(t), m2))
	if !dup.Duplicate || dup.Message.ID != first.Message.ID || len(dup.Notices) != 0 {
		t.Fatalf("same key: %+v", dup)
	}
	// After the window, the key is free.
	m2.At = t0.Add(11 * time.Minute)
	if late := must(s.Append(ctx(t), m2)); late.Duplicate {
		t.Fatal("key reused after the window counted as a duplicate")
	}
	// Without a key: the same text from the same author within DupWindow.
	n := store.NewMessage{Conv: r.ID, Author: "bot", Person: "p-alice", Text: "status: green", DupWindow: time.Minute, At: t0.Add(20 * time.Minute)}
	a := must(s.Append(ctx(t), n))
	n.At = n.At.Add(30 * time.Second)
	if b := must(s.Append(ctx(t), n)); !b.Duplicate || b.Message.ID != a.Message.ID {
		t.Fatalf("retry without key: %+v", b)
	}
	n.At = n.At.Add(2 * time.Minute)
	if c := must(s.Append(ctx(t), n)); c.Duplicate {
		t.Fatal("the same text two minutes later counted as a duplicate")
	}
	// Seq numbers have no gaps from refused duplicates.
	msgs := must(s.Messages(ctx(t), r.ID, 0, 0, 100, false))
	for i, m := range msgs {
		if m.Seq != int64(i+1) {
			t.Fatalf("seq gap: %+v", msgs)
		}
	}
	if len(msgs) != 4 {
		t.Fatalf("want 4 messages, got %d", len(msgs))
	}
}

func testGuard(t *testing.T, s store.Store) {
	r := room(t, s, "build", false)
	g := store.Guard{PairMax: 2, PairWindow: 10 * time.Minute, TargetMax: 3, TargetWindow: time.Hour}
	wake := func(author, target string, at time.Time) store.NoticeResult {
		a := must(s.Append(ctx(t), store.NewMessage{Conv: r.ID, Author: author, Person: "p-" + author,
			Text: fmt.Sprintf("@%s %v", target, at), At: at, Guard: g,
			Notices: []store.NoticeTarget{{Name: target, Kind: store.NoticeMention, Wake: true}}}))
		return a.Notices[0]
	}
	at := t0
	for i := 0; i < 2; i++ {
		if res := wake("a", "bob", at); res.Wake != store.WakePending {
			t.Fatalf("wake %d: %+v", i, res)
		}
		at = at.Add(time.Minute)
	}
	res := wake("a", "bob", at)
	if res.Wake != store.WakeNone || res.Why == "" {
		t.Fatalf("third wake by the same author: %+v", res)
	}
	// Another author may still wake bob, until bob's hourly limit.
	if res := wake("c", "bob", at); res.Wake != store.WakePending {
		t.Fatalf("other author: %+v", res)
	}
	if res := wake("d", "bob", at); res.Wake != store.WakeNone {
		t.Fatalf("fourth wake within the hour: %+v", res)
	}
	// After the pair window, a may wake carol (whose limit is untouched),
	// and after the hour bob can be woken again.
	if res := wake("a", "carol", at.Add(11*time.Minute)); res.Wake != store.WakePending {
		t.Fatalf("carol: %+v", res)
	}
	if res := wake("a", "bob", at.Add(61*time.Minute)); res.Wake != store.WakePending {
		t.Fatalf("bob after the hour: %+v", res)
	}
}

func testMessages(t *testing.T, s store.Store) {
	r := room(t, s, "build", false)
	other := room(t, s, "other", false)
	var ids []int64
	for i := 0; i < 10; i++ {
		ids = append(ids, post(t, s, r.ID, "alice", fmt.Sprint(i), t0).Message.ID)
		post(t, s, other.ID, "alice", "noise", t0)
	}
	texts := func(ms []store.Message) (out []string) {
		for _, m := range ms {
			out = append(out, m.Text)
		}
		return
	}
	if got := texts(must(s.Messages(ctx(t), r.ID, 0, 0, 3, true))); !slices.Equal(got, []string{"7", "8", "9"}) {
		t.Fatalf("newest 3: %v", got)
	}
	if got := texts(must(s.Messages(ctx(t), r.ID, 0, 0, 3, false))); !slices.Equal(got, []string{"0", "1", "2"}) {
		t.Fatalf("oldest 3: %v", got)
	}
	if got := texts(must(s.Messages(ctx(t), r.ID, ids[2], ids[6], 100, false))); !slices.Equal(got, []string{"3", "4", "5"}) {
		t.Fatalf("range: %v", got)
	}
	if got := texts(must(s.Messages(ctx(t), r.ID, 0, ids[5], 2, true))); !slices.Equal(got, []string{"3", "4"}) {
		t.Fatalf("newest 2 before: %v", got)
	}
}

func testInbox(t *testing.T, s store.Store) {
	r := room(t, s, "build", false)
	post(t, s, r.ID, "alice", "before bob followed", t0)
	ok(t, s.Follow(ctx(t), "bob", r.ID))
	ok(t, s.Follow(ctx(t), "bob", r.ID)) // twice is fine
	fs := must(s.Follows(ctx(t), "bob"))
	if len(fs) != 1 || fs[0].ReadSeq != 1 || fs[0].LastSeq != 1 {
		t.Fatalf("follow starts at the end: %+v", fs)
	}
	post(t, s, r.ID, "alice", "one", t0)
	m2 := post(t, s, r.ID, "alice", "@bob two", t0, store.NoticeTarget{Name: "bob", Kind: store.NoticeMention, Wake: true})
	post(t, s, r.ID, "alice", "three", t0)
	un := must(s.Unread(ctx(t), "bob", r.ID, 1, 10))
	if len(un) != 3 || un[0].Text != "one" {
		t.Fatalf("unread: %+v", un)
	}
	pn := must(s.PendingNotices(ctx(t), "bob", 10))
	if len(pn) != 1 || pn[0].ID != m2.Message.ID || pn[0].Kind != store.NoticeMention {
		t.Fatalf("pending notices: %+v", pn)
	}
	// Acknowledging the notice alone leaves the room unread, but the
	// acknowledged message is no longer returned with it.
	ok(t, s.Ack(ctx(t), "bob", []int64{m2.Message.ID}, nil))
	if pn := must(s.PendingNotices(ctx(t), "bob", 10)); len(pn) != 0 {
		t.Fatalf("notice still pending: %+v", pn)
	}
	un = must(s.Unread(ctx(t), "bob", r.ID, 1, 10))
	if len(un) != 2 || un[0].Text != "one" || un[1].Text != "three" {
		t.Fatalf("unread after notice ack: %+v", un)
	}
	ok(t, s.Unfollow(ctx(t), "bob", r.ID))
	if fs := must(s.Follows(ctx(t), "bob")); len(fs) != 0 {
		t.Fatalf("unfollow: %+v", fs)
	}
}

func testAck(t *testing.T, s store.Store) {
	r := room(t, s, "build", false)
	early := post(t, s, r.ID, "alice", "@bob early", t0, store.NoticeTarget{Name: "bob", Kind: store.NoticeMention, Wake: true})
	ok(t, s.Follow(ctx(t), "bob", r.ID)) // read position 1
	var mid store.Appended
	for i := 2; i <= 6; i++ {
		var ns []store.NoticeTarget
		if i == 4 {
			ns = []store.NoticeTarget{{Name: "bob", Kind: store.NoticeMention, Wake: true}}
		}
		a := post(t, s, r.ID, "alice", fmt.Sprint(i), t0, ns...)
		if i == 4 {
			mid = a
		}
	}
	// Reading the room up to 5 acknowledges the notice at 4, which was read
	// with it, but not the early notice from before bob followed.
	ok(t, s.Ack(ctx(t), "bob", nil, map[int64]int64{r.ID: 5}))
	pn := must(s.PendingNotices(ctx(t), "bob", 10))
	if len(pn) != 1 || pn[0].ID != early.Message.ID {
		t.Fatalf("pending after reading to 5: %+v (mid %d)", pn, mid.Message.ID)
	}
	// Positions never move back and never pass the last message.
	ok(t, s.Ack(ctx(t), "bob", nil, map[int64]int64{r.ID: 3}))
	if fs := must(s.Follows(ctx(t), "bob")); fs[0].ReadSeq != 5 {
		t.Fatalf("moved back: %+v", fs)
	}
	ok(t, s.Ack(ctx(t), "bob", nil, map[int64]int64{r.ID: 1000}))
	if fs := must(s.Follows(ctx(t), "bob")); fs[0].ReadSeq != 6 {
		t.Fatalf("past the end: %+v", fs)
	}
	post(t, s, r.ID, "alice", "7", t0)
	if un := must(s.Unread(ctx(t), "bob", r.ID, 6, 10)); len(un) != 1 || un[0].Text != "7" {
		t.Fatalf("message after a capped ack: %+v", un)
	}
	// Positions in conversations not followed are ignored.
	other := room(t, s, "other", false)
	ok(t, s.Ack(ctx(t), "bob", nil, map[int64]int64{other.ID: 3}))
	if fs := must(s.Follows(ctx(t), "bob")); len(fs) != 1 {
		t.Fatalf("ack created a follow: %+v", fs)
	}
	// Notices of another name are untouched.
	carol := post(t, s, r.ID, "alice", "@carol", t0, store.NoticeTarget{Name: "carol", Kind: store.NoticeMention, Wake: true})
	ok(t, s.Ack(ctx(t), "bob", []int64{carol.Message.ID}, nil))
	if pn := must(s.PendingNotices(ctx(t), "carol", 10)); len(pn) != 1 {
		t.Fatalf("bob acknowledged carol's notice: %+v", pn)
	}
}

func testWaiters(t *testing.T, s store.Store) {
	st := must(s.RegisterWaiter(ctx(t), "bob", "s1", "w-old", 100, t0))
	if st != store.WaiterCurrent {
		t.Fatal("first waiter not current")
	}
	if st := must(s.RegisterWaiter(ctx(t), "bob", "s1", "w-new", 200, t0)); st != store.WaiterCurrent {
		t.Fatal("newer waiter not current")
	}
	if st := must(s.WaiterState(ctx(t), "bob", "s1", "w-old")); st != store.WaiterSuperseded {
		t.Fatal("older waiter still current")
	}
	// The older waiter polling again does not take over.
	if st := must(s.RegisterWaiter(ctx(t), "bob", "s1", "w-old", 100, t0)); st != store.WaiterSuperseded {
		t.Fatal("older waiter took over")
	}
	if st := must(s.WaiterState(ctx(t), "bob", "s1", "w-new")); st != store.WaiterCurrent {
		t.Fatal("newer waiter lost its place")
	}
	// Of two that started in the same millisecond, the larger ID wins.
	must(s.RegisterWaiter(ctx(t), "bob", "s3", "200-b", 200, t0))
	if st := must(s.RegisterWaiter(ctx(t), "bob", "s3", "200-a", 200, t0)); st != store.WaiterSuperseded {
		t.Fatal("the smaller ID took over")
	}
	if st := must(s.RegisterWaiter(ctx(t), "bob", "s3", "200-c", 200, t0)); st != store.WaiterCurrent {
		t.Fatal("the larger ID did not take over")
	}
	// Another session is separate.
	if st := must(s.RegisterWaiter(ctx(t), "bob", "s2", "w-x", 1, t0)); st != store.WaiterCurrent {
		t.Fatal("second session")
	}
	if w := must(s.Waiting(ctx(t), "bob", t0)); !w {
		t.Fatal("bob not waiting")
	}
	if w := must(s.Waiting(ctx(t), "bob", t0.Add(time.Second))); w {
		t.Fatal("bob waiting after his last poll")
	}
	if w := must(s.Waiting(ctx(t), "carol", time.Time{})); w {
		t.Fatal("carol waiting")
	}
}

func testClaimWakes(t *testing.T, s store.Store) {
	r := room(t, s, "build", false)
	old := post(t, s, r.ID, "alice", "@bob old", t0, store.NoticeTarget{Name: "bob", Kind: store.NoticeMention, Wake: true})
	quiet := post(t, s, r.ID, "alice", "@bob quiet", t0.Add(time.Hour), store.NoticeTarget{Name: "bob", Kind: store.NoticeMention, Wake: false, Why: "quiet"})
	read := post(t, s, r.ID, "alice", "@bob read", t0.Add(time.Hour), store.NoticeTarget{Name: "bob", Kind: store.NoticeMention, Wake: true})
	fresh := post(t, s, r.ID, "alice", "@bob fresh", t0.Add(time.Hour), store.NoticeTarget{Name: "bob", Kind: store.NoticeReply, Wake: true})
	ok(t, s.Ack(ctx(t), "bob", []int64{read.Message.ID}, nil))
	_ = quiet
	got := must(s.ClaimWakes(ctx(t), "bob", "s1", t0.Add(30*time.Minute), t0.Add(time.Hour)))
	if len(got) != 1 || got[0].ID != fresh.Message.ID || got[0].Kind != store.NoticeReply || got[0].Text != "@bob fresh" {
		t.Fatalf("claim: %+v (old %d)", got, old.Message.ID)
	}
	if again := must(s.ClaimWakes(ctx(t), "bob", "s2", time.Time{}, t0.Add(time.Hour))); len(again) != 1 || again[0].ID != old.Message.ID {
		t.Fatalf("second claim with an earlier since: %+v", again)
	}
	if none := must(s.ClaimWakes(ctx(t), "bob", "s1", time.Time{}, t0.Add(time.Hour))); len(none) != 0 {
		t.Fatalf("claimed twice: %+v", none)
	}
	// Claimed notices are still unacknowledged: the inbox returns them.
	if pn := must(s.PendingNotices(ctx(t), "bob", 10)); len(pn) != 3 {
		t.Fatalf("pending after claims: %+v", pn)
	}
}

func testConcurrentAppend(t *testing.T, s store.Store) {
	r := room(t, s, "busy", false)
	const writers, each = 8, 25
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if _, err := s.Append(context.Background(), store.NewMessage{Conv: r.ID, Author: fmt.Sprint("w", w),
					Person: "p", Text: fmt.Sprint(w, "/", i), At: t0,
					Notices: []store.NoticeTarget{{Name: "bob", Kind: store.NoticeMention, Wake: true}}}); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	msgs := must(s.Messages(ctx(t), r.ID, 0, 0, writers*each+10, false))
	if len(msgs) != writers*each {
		t.Fatalf("want %d messages, got %d", writers*each, len(msgs))
	}
	for i, m := range msgs {
		if m.Seq != int64(i+1) {
			t.Fatalf("message %d has seq %d: IDs and sequence numbers disagree", i, m.Seq)
		}
	}
	if c := must(s.Conversation(ctx(t), r.ID)); c.LastSeq != writers*each {
		t.Fatalf("last seq %d", c.LastSeq)
	}
}

// readInOrder reads conv while others append to it, the way the explorer
// follows a conversation: by message ID, and by sequence number. It reports
// an error if it ever sees a message before one with a lower sequence number:
// a gap that a reader could skip for good. It ends when it has seen total
// messages or stop is closed.
func readInOrder(r store.Store, conv int64, total int64, stop <-chan struct{}) <-chan error {
	done := make(chan error, 1)
	go func() {
		var byID, bySeq, lastID int64
		for {
			msgs, err := r.Messages(context.Background(), conv, lastID, 0, 50, false)
			if err != nil {
				done <- err
				return
			}
			for _, m := range msgs {
				if m.Seq != byID+1 {
					done <- fmt.Errorf("reading by ID, seq %d came after seq %d", m.Seq, byID)
					return
				}
				byID, lastID = m.Seq, m.ID
			}
			un, err := r.Unread(context.Background(), "reader", conv, bySeq, 50)
			if err != nil {
				done <- err
				return
			}
			for _, m := range un {
				if m.Seq != bySeq+1 {
					done <- fmt.Errorf("reading by seq, seq %d came after seq %d", m.Seq, bySeq)
					return
				}
				bySeq = m.Seq
			}
			if byID == total && bySeq == total {
				done <- nil
				return
			}
			select {
			case <-stop:
				done <- fmt.Errorf("the reader saw %d and %d of %d messages", byID, bySeq, total)
				return
			default:
			}
		}
	}()
	return done
}

// appendMany appends each messages from each of the stores, in parallel.
func appendMany(t *testing.T, conv int64, each int, writers ...store.Store) {
	var wg sync.WaitGroup
	for w, s := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				if _, err := s.Append(context.Background(), store.NewMessage{Conv: conv, Author: fmt.Sprint("w", w),
					Person: "p", Text: fmt.Sprint(w, "/", i), At: t0}); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func awaitReader(t *testing.T, done <-chan error, stop chan struct{}) {
	t.Helper()
	select {
	case err := <-done:
		ok(t, err)
	case <-time.After(10 * time.Second):
		close(stop)
		ok(t, <-done)
	}
}

func testConcurrentReader(t *testing.T, s store.Store) {
	r := room(t, s, "busy", false)
	const writers, each = 6, 20
	stop := make(chan struct{})
	done := readInOrder(s, r.ID, writers*each, stop)
	appendMany(t, r.ID, each, slices.Repeat([]store.Store{s}, writers)...)
	awaitReader(t, done, stop)
}

func testConcurrentClaim(t *testing.T, s store.Store) {
	r := room(t, s, "build", false)
	const notices = 40
	for i := 0; i < notices; i++ {
		post(t, s, r.ID, "alice", fmt.Sprint("@bob ", i), t0, store.NoticeTarget{Name: "bob", Kind: store.NoticeMention, Wake: true})
	}
	var mu sync.Mutex
	seen := map[int64]int{}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for i := 0; i < 5; i++ {
				got, err := s.ClaimWakes(context.Background(), "bob", fmt.Sprint("s", w), time.Time{}, t0)
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				for _, m := range got {
					seen[m.ID]++
				}
				mu.Unlock()
			}
		}(w)
	}
	close(start)
	wg.Wait()
	if len(seen) != notices {
		t.Fatalf("claimed %d of %d notices", len(seen), notices)
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("notice %d claimed %d times", id, n)
		}
	}
}

func next(t *testing.T, ch <-chan store.Event, want func(store.Event) bool) store.Event {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev := <-ch:
			if want(ev) {
				return ev
			}
		case <-timeout:
			t.Fatal("no matching event within 10 seconds")
		}
	}
}

// all waits until every predicate has matched an event, in any order.
func all(t *testing.T, ch <-chan store.Event, preds ...func(store.Event) bool) {
	t.Helper()
	left := slices.Clone(preds)
	timeout := time.After(10 * time.Second)
	for len(left) > 0 {
		select {
		case ev := <-ch:
			for i, p := range left {
				if p(ev) {
					left = slices.Delete(left, i, i+1)
					break
				}
			}
		case <-timeout:
			t.Fatalf("%d expected events missing after 10 seconds", len(left))
		}
	}
}

func testEvents(t *testing.T, s store.Store) {
	ch, cancel := s.Events().Subscribe()
	defer cancel()
	r := room(t, s, "build", false)
	post(t, s, r.ID, "alice", "@bob hi", t0, store.NoticeTarget{Name: "bob", Kind: store.NoticeMention, Wake: true})
	// The two events may come in either order.
	all(t, ch,
		func(ev store.Event) bool { return ev.Kind == store.EvMessage && ev.Conv == r.ID && ev.Seq == 1 },
		func(ev store.Event) bool { return ev.Kind == store.EvNotice && ev.Name == "bob" })
	// A newer waiter for the same session tells the older one.
	must(s.RegisterWaiter(ctx(t), "bob", "s1", "w1", 1, t0))
	must(s.RegisterWaiter(ctx(t), "bob", "s1", "w2", 2, t0))
	next(t, ch, func(ev store.Event) bool { return ev.Kind == store.EvWaiter && ev.Name == "bob" })
	ok(t, s.Events().Publish(ctx(t), store.Event{Kind: store.EvNotice, Name: "carol"}))
	next(t, ch, func(ev store.Event) bool { return ev.Kind == store.EvNotice && ev.Name == "carol" })
	// A subscriber that falls behind gets EvResync instead of blocking anyone.
	slow, cancelSlow := s.Events().Subscribe()
	defer cancelSlow()
	probe, cancelProbe := s.Events().Subscribe()
	defer cancelProbe()
	for range 2*cap(slow) + 10 {
		ok(t, s.Events().Publish(ctx(t), store.Event{Kind: store.EvNotice, Name: "flood"}))
	}
	// Where events arrive later and in parts, as by polling or through
	// Postgres, slow could keep up if it were drained while they arrive. So
	// it is drained only once the probe has seen a marker published after the
	// flood: by then every flood event has been offered to slow, more than
	// its buffer holds, and it has fallen behind.
	awaitMarker(t, s, probe)
	// By the time "after" arrives, slow must have been told with EvResync.
	// Where events arrive later, EvResync may come while slow is still
	// draining the flood; else it comes with "after".
	resynced := false
	for quiet := false; !quiet; {
		select {
		case ev := <-slow:
			resynced = resynced || ev.Kind == store.EvResync
		case <-time.After(500 * time.Millisecond):
			quiet = true
		}
	}
	ok(t, s.Events().Publish(ctx(t), store.Event{Kind: store.EvNotice, Name: "after"}))
	deadline := time.After(10 * time.Second)
	for done := false; !done; {
		select {
		case ev := <-slow:
			switch {
			case ev.Kind == store.EvResync:
				resynced = true
			case ev.Kind == store.EvNotice && ev.Name == "after":
				done = true
			}
		case <-deadline:
			t.Fatal("the event after the flood never arrived")
		}
	}
	if !resynced {
		t.Fatal("a subscriber that fell behind got no EvResync")
	}
}

// awaitMarker publishes a marker and waits until ch has delivered one, which
// means that every event published before it has been offered to every
// subscriber. If ch itself was full and lost the marker, another follows.
func awaitMarker(t *testing.T, s store.Store, ch <-chan store.Event) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		ok(t, s.Events().Publish(ctx(t), store.Event{Kind: store.EvNotice, Name: "marker"}))
		for wait := time.After(time.Second); ; {
			select {
			case ev := <-ch:
				if ev.Kind == store.EvNotice && ev.Name == "marker" {
					return
				}
				continue
			case <-wait:
			case <-deadline:
				t.Fatal("no marker arrived")
			}
			break
		}
	}
}

func testRelease(t *testing.T, s store.Store) {
	person(t, s, "p-alice", "alice")
	r := room(t, s, "build", false)
	must(s.ClaimName(ctx(t), "helper", "p-alice", t0))
	ok(t, s.Follow(ctx(t), "helper", r.ID))
	post(t, s, r.ID, "bob", "@helper", t0, store.NoticeTarget{Name: "helper", Kind: store.NoticeMention, Wake: true})
	must(s.RegisterWaiter(ctx(t), "helper", "s", "w", 1, t0))
	ok(t, s.ReleaseName(ctx(t), "helper"))
	if fs := must(s.Follows(ctx(t), "helper")); len(fs) != 0 {
		t.Fatalf("follows survived: %+v", fs)
	}
	if pn := must(s.PendingNotices(ctx(t), "helper", 10)); len(pn) != 0 {
		t.Fatalf("notices survived: %+v", pn)
	}
	if w := must(s.Waiting(ctx(t), "helper", time.Time{})); w {
		t.Fatal("waiter survived")
	}
	if _, _, err := s.LookupName(ctx(t), "helper"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("name survived: %v", err)
	}
	if err := s.ReleaseName(ctx(t), "alice"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("released a person's handle: %v", err)
	}
	// Someone else may now claim it.
	if _, err := s.ClaimName(ctx(t), "helper", "p-bob", t0); err != nil {
		t.Fatal(err)
	}
}

// race runs fa and fb at the same moment and returns their errors.
func race(fa, fb func() error) (ea, eb error) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() { <-start; ea = fa() })
	wg.Go(func() { <-start; eb = fb() })
	close(start)
	wg.Wait()
	return ea, eb
}

// oneWins reports whether exactly one of ea and eb is nil and the other is
// lost.
func oneWins(ea, eb, lost error) bool {
	return ea == nil && errors.Is(eb, lost) || eb == nil && errors.Is(ea, lost)
}

// testRaces runs operations that decide from what they read on two stores at
// the same moment, for the same keys: on two replicas if the factory opens
// them, else on one store from two goroutines. Where one must win, exactly
// one does, and what it wrote stays.
func testRaces(t *testing.T, a, b store.Store) {
	const rounds = 10
	c := ctx(t)
	person(t, a, "p-a", "pa")
	person(t, a, "p-b", "pb")
	rm := room(t, a, "races", false)
	for i := range rounds {
		// Two owners claim one name.
		name := fmt.Sprint("agent-", i)
		ea, eb := race(
			func() error { _, err := a.ClaimName(c, name, "p-a", t0); return err },
			func() error { _, err := b.ClaimName(c, name, "p-b", t0); return err })
		if !oneWins(ea, eb, store.ErrTaken) {
			t.Fatalf("ClaimName %s: %v and %v, want one nil and one ErrTaken", name, ea, eb)
		}
		winner := map[bool]string{true: "p-a", false: "p-b"}[ea == nil]
		if n, _ := must2(b.LookupName(c, name)); n.Owner != winner || n.Kind != store.KindAgent {
			t.Fatalf("ClaimName %s: won by %s, kept %+v", name, winner, n)
		}

		// Two create one room.
		var ra, rb store.Conversation
		name = fmt.Sprint("room-", i)
		ea, eb = race(
			func() (err error) {
				ra, err = a.CreateRoom(c, store.Conversation{Name: name, CreatedBy: "p-a", CreatedAt: t0})
				return err
			},
			func() (err error) {
				rb, err = b.CreateRoom(c, store.Conversation{Name: name, CreatedBy: "p-b", CreatedAt: t0})
				return err
			})
		if !oneWins(ea, eb, store.ErrExists) {
			t.Fatalf("CreateRoom %s: %v and %v, want one nil and one ErrExists", name, ea, eb)
		}
		won := map[bool]store.Conversation{true: ra, false: rb}[ea == nil]
		if got := must(a.RoomByName(c, name)); got.ID != won.ID || got.CreatedBy != won.CreatedBy {
			t.Fatalf("CreateRoom %s: returned %+v, kept %+v", name, won, got)
		}

		// Two open one direct conversation.
		parts := []store.Participant{{Name: fmt.Sprint("x-", i), Person: "p-a"}, {Name: fmt.Sprint("y-", i), Person: "p-b"}}
		var da, db store.Conversation
		ea, eb = race(
			func() (err error) { da, err = a.DirectConversation(c, parts, true, t0); return err },
			func() (err error) { db, err = b.DirectConversation(c, parts, true, t0); return err })
		ok(t, ea)
		ok(t, eb)
		if da.ID != db.ID || len(da.Participants) != 2 || len(db.Participants) != 2 {
			t.Fatalf("DirectConversation: %+v and %+v", da, db)
		}
		if fs := must(b.Follows(c, parts[1].Name)); len(fs) != 1 || fs[0].Conv != da.ID {
			t.Fatalf("DirectConversation: follows of %s: %+v", parts[1].Name, fs)
		}

		// Two waiters of one session register; the newer is current.
		sess := fmt.Sprint("s-", i)
		var sb int
		ea, eb = race(
			func() error { _, err := a.RegisterWaiter(c, "w", sess, "100-a", 100, t0); return err },
			func() (err error) { sb, err = b.RegisterWaiter(c, "w", sess, "200-b", 200, t0); return err })
		ok(t, ea)
		ok(t, eb)
		if sb != store.WaiterCurrent {
			t.Fatal("RegisterWaiter: the newer waiter is not current")
		}
		if st := must(a.WaiterState(c, "w", sess, "200-b")); st != store.WaiterCurrent {
			t.Fatal("RegisterWaiter: the newer waiter lost its place")
		}
		if st := must(a.WaiterState(c, "w", sess, "100-a")); st != store.WaiterSuperseded {
			t.Fatal("RegisterWaiter: the older waiter took over")
		}

		// One person signs in twice at once: one person, one handle.
		id, h := fmt.Sprint("p-new-", i), fmt.Sprint("new-", i)
		var pa, pb store.Person
		ea, eb = race(
			func() (err error) {
				pa, err = a.SeePerson(c, store.Person{ID: id, User: h, Person: true, Handle: h}, t0)
				return err
			},
			func() (err error) {
				pb, err = b.SeePerson(c, store.Person{ID: id, User: h, Person: true, Handle: h}, t0)
				return err
			})
		ok(t, ea)
		ok(t, eb)
		if pa.Handle != h || pb.Handle != h {
			t.Fatalf("SeePerson twice: handles %q and %q", pa.Handle, pb.Handle)
		}
		if n, p := must2(a.LookupName(c, h)); n.Owner != id || n.Kind != store.KindPerson || p.ID != id {
			t.Fatalf("SeePerson twice: %+v %+v", n, p)
		}
		if _, _, err := a.LookupName(c, h+"-2"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("SeePerson twice took a second handle: %v", err)
		}

		// Two people with one username sign in at once: two handles.
		h = fmt.Sprint("dup-", i)
		ids := []string{"p-" + h + "-a", "p-" + h + "-b"}
		ea, eb = race(
			func() (err error) {
				pa, err = a.SeePerson(c, store.Person{ID: ids[0], User: h, Person: true, Handle: h}, t0)
				return err
			},
			func() (err error) {
				pb, err = b.SeePerson(c, store.Person{ID: ids[1], User: h, Person: true, Handle: h}, t0)
				return err
			})
		ok(t, ea)
		ok(t, eb)
		if got := []string{pa.Handle, pb.Handle}; !slices.Contains(got, h) || !slices.Contains(got, h+"-2") {
			t.Fatalf("one username, two people: handles %v", got)
		}
		for j, p := range []store.Person{pa, pb} {
			if n, _ := must2(b.LookupName(c, p.Handle)); n.Owner != ids[j] {
				t.Fatalf("one username, two people: %s belongs to %s, not %s", p.Handle, n.Owner, ids[j])
			}
		}

		// An agent releases a name while a person with that username signs
		// in: either way, the person gets it, without the agent's follows.
		h = fmt.Sprint("take-", i)
		must(a.ClaimName(c, h, "p-a", t0))
		ok(t, a.Follow(c, h, rm.ID))
		ea, eb = race(
			func() error { return a.ReleaseName(c, h) },
			func() (err error) {
				pb, err = b.SeePerson(c, store.Person{ID: "p-" + h, User: h, Person: true, Handle: h}, t0)
				return err
			})
		if ea != nil && !errors.Is(ea, store.ErrNotFound) {
			t.Fatalf("ReleaseName during a sign-in: %v", ea)
		}
		ok(t, eb)
		if n, _ := must2(a.LookupName(c, h)); pb.Handle != h || n.Owner != "p-"+h || n.Kind != store.KindPerson {
			t.Fatalf("ReleaseName during a sign-in: handle %q, name %+v", pb.Handle, n)
		}
		if fs := must(a.Follows(c, h)); len(fs) != 0 {
			t.Fatalf("ReleaseName during a sign-in: the agent's follows stayed: %+v", fs)
		}

		// Two add one member, and two follow for one name.
		member, follower := fmt.Sprint("p-m-", i), fmt.Sprint("f-", i)
		ea, eb = race(
			func() error { return a.AddMember(c, rm.ID, member, "p-a", t0) },
			func() error { return b.AddMember(c, rm.ID, member, "p-b", t0) })
		ok(t, ea)
		ok(t, eb)
		ea, eb = race(
			func() error { return a.Follow(c, follower, rm.ID) },
			func() error { return b.Follow(c, follower, rm.ID) })
		ok(t, ea)
		ok(t, eb)
		if fs := must(a.Follows(c, follower)); len(fs) != 1 {
			t.Fatalf("Follow twice: %+v", fs)
		}
	}
	if rooms := must(a.Rooms(c)); len(rooms) != rounds+1 {
		t.Fatalf("%d rooms, want %d", len(rooms), rounds+1)
	}
	if ds := must(b.DirectConversationsOf(c, "p-a")); len(ds) != rounds {
		t.Fatalf("%d direct conversations, want %d", len(ds), rounds)
	}
	if ms := must(b.Members(c, rm.ID)); len(ms) != rounds {
		t.Fatalf("%d members, want %d", len(ms), rounds)
	}

	// Two replicas compete for the last available pin slot.
	for i := range store.MaxPins - 1 {
		m := post(t, a, rm.ID, "pa", fmt.Sprint("pin", i), t0)
		ok(t, a.PinMessage(c, rm.ID, m.Message.ID, "pa", t0))
	}
	first := post(t, a, rm.ID, "pa", "first candidate", t0)
	second := post(t, b, rm.ID, "pb", "second candidate", t0)
	left, right := race(
		func() error { return a.PinMessage(c, rm.ID, first.Message.ID, "pa", t0) },
		func() error { return b.PinMessage(c, rm.ID, second.Message.ID, "pb", t0) })
	if !oneWins(left, right, store.ErrTooManyPins) || len(must(b.PinnedMessages(c, rm.ID))) != store.MaxPins {
		t.Fatalf("last pin slot: %v and %v", left, right)
	}

	// Two replicas sync the same standing rooms as they start.
	standing := []store.Conversation{{Name: "std-1"}, {Name: "std-2", Private: true, Members: []string{"group:x"}}}
	ea, eb := race(
		func() error { return a.SyncStandingRooms(c, standing, t0) },
		func() error { return b.SyncStandingRooms(c, standing, t0) })
	ok(t, ea)
	ok(t, eb)
	for _, sr := range standing {
		if got := must(b.RoomByName(c, sr.Name)); !got.Standing || got.Private != sr.Private {
			t.Fatalf("standing room %s: %+v", sr.Name, got)
		}
	}
	if rooms := must(a.Rooms(c)); len(rooms) != rounds+3 {
		t.Fatalf("%d rooms after the standing ones, want %d", len(rooms), rounds+3)
	}

	// Waiters on both claim the same wakes: each once.
	const wakes = 20
	for i := range wakes {
		post(t, a, rm.ID, "alice", fmt.Sprint("@bob ", i), t0, store.NoticeTarget{Name: "bob", Kind: store.NoticeMention, Wake: true})
	}
	claims := func(s store.Store, sess string, out *[]store.NoticeMessage) func() error {
		return func() error {
			for range 3 {
				got, err := s.ClaimWakes(c, "bob", sess, time.Time{}, t0)
				if err != nil {
					return err
				}
				*out = append(*out, got...)
			}
			return nil
		}
	}
	var ga, gb []store.NoticeMessage
	ea, eb = race(claims(a, "sa", &ga), claims(b, "sb", &gb))
	ok(t, ea)
	ok(t, eb)
	seen := map[int64]int{}
	for _, m := range append(ga, gb...) {
		seen[m.ID]++
	}
	if len(seen) != wakes {
		t.Fatalf("claimed %d of %d wakes", len(seen), wakes)
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("wake %d claimed %d times", id, n)
		}
	}
}

func testReplicas(t *testing.T, a, b store.Store) {
	ch, cancel := b.Events().Subscribe()
	defer cancel()
	r := room(t, a, "build", false)
	post(t, a, r.ID, "alice", "@bob from a", t0, store.NoticeTarget{Name: "bob", Kind: store.NoticeMention, Wake: true})
	all(t, ch,
		func(ev store.Event) bool { return ev.Kind == store.EvMessage && ev.Conv == r.ID },
		func(ev store.Event) bool { return ev.Kind == store.EvNotice && ev.Name == "bob" })
	got := must(b.ClaimWakes(ctx(t), "bob", "s", time.Time{}, t0))
	if len(got) != 1 {
		t.Fatalf("replica b claimed %d wakes", len(got))
	}
	if again := must(a.ClaimWakes(ctx(t), "bob", "s", time.Time{}, t0)); len(again) != 0 {
		t.Fatalf("replica a claimed the same wake: %+v", again)
	}
	ok(t, a.Events().Publish(ctx(t), store.Event{Kind: store.EvWaiter, Name: "zed"}))
	next(t, ch, func(ev store.Event) bool { return ev.Kind == store.EvWaiter && ev.Name == "zed" })
	// Extension state updates on one replica notify and serialize with the other.
	must(a.UpdateState(ctx(t), "bays", "mac", t0, func([]byte) ([]byte, error) { return []byte("0"), nil }))
	next(t, ch, func(ev store.Event) bool { return ev.Kind == store.EvState && ev.Name == "bays" })
	incReplica := func(st store.Store) func() error {
		return func() error {
			for range 10 {
				_, err := st.UpdateState(ctx(t), "bays", "mac", t0, func(cur []byte) ([]byte, error) {
					var n int
					fmt.Sscanf(string(cur), "%d", &n)
					return []byte(fmt.Sprint(n + 1)), nil
				})
				if err != nil {
					return err
				}
			}
			return nil
		}
	}
	ea2, eb2 := race(incReplica(a), incReplica(b))
	ok(t, ea2)
	ok(t, eb2)
	if got := must(a.State(ctx(t), "bays", "mac")); string(got.Value) != "20" {
		t.Fatalf("state counter across replicas: %q, want 20", got.Value)
	}
	// Appends from both replicas interleave without gaps, and a reader on
	// either sees them in order.
	stop := make(chan struct{})
	done := readInOrder(b, r.ID, 61, stop)
	appendMany(t, r.ID, 30, a, b)
	awaitReader(t, done, stop)
	msgs := must(a.Messages(ctx(t), r.ID, 0, 0, 100, false))
	seqs := make([]int, len(msgs))
	for i, m := range msgs {
		seqs[i] = int(m.Seq)
	}
	if !sort.IntsAreSorted(seqs) || len(seqs) != 61 || seqs[60] != 61 {
		t.Fatalf("seqs across replicas: %v", seqs)
	}
}

func offer(t *testing.T, s store.Store, to, name string, expires time.Time) store.File {
	t.Helper()
	return must(s.OfferFile(ctx(t), store.File{Conv: 7, From: "sender", Person: "p-alice", To: to, Name: name, Size: -1,
		UpKey: "up-" + name, Created: t0, Expires: expires}))
}

func testFiles(t *testing.T, s store.Store) {
	f := offer(t, s, "helper", "report.pdf", t0.Add(time.Hour))
	g := offer(t, s, "helper", "short.txt", t0.Add(time.Minute))
	offer(t, s, "other", "elsewhere.txt", t0.Add(time.Hour))
	if f.ID == 0 || g.ID <= f.ID || f.State != store.FileOffered {
		t.Fatalf("offers: %+v %+v", f, g)
	}
	if got := must(s.File(ctx(t), f.ID)); got != f {
		t.Fatalf("File = %+v, want %+v", got, f)
	}
	if _, err := s.File(ctx(t), f.ID+100); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing file: %v", err)
	}
	names := func(fs []store.File) (out []string) {
		for _, f := range fs {
			out = append(out, f.Name)
		}
		return out
	}
	if got := names(must(s.FilesTo(ctx(t), "helper", t0))); !slices.Equal(got, []string{"report.pdf", "short.txt"}) {
		t.Fatalf("open offers: %v", got)
	}
	if got := names(must(s.FilesTo(ctx(t), "helper", t0.Add(2*time.Minute)))); !slices.Equal(got, []string{"report.pdf"}) {
		t.Fatalf("open offers after one expired: %v", got)
	}
	// UpdateFile changes what may change and keeps the rest.
	u := must(s.UpdateFile(ctx(t), f.ID, func(x *store.File) error {
		x.Size, x.SHA256, x.DownKey, x.UpSeen, x.DownSeen = 10, "ab", "down", t0.Add(time.Second), t0.Add(2*time.Second)
		x.Holder, x.HolderURL, x.Expires = "p1", "http://p1:8080", t0.Add(2*time.Hour)
		x.Name, x.To, x.From, x.Person, x.Conv, x.Created = "evil", "mallory", "mallory", "p-mallory", 99, t0.Add(time.Hour)
		return nil
	}))
	want := f
	want.Size, want.SHA256, want.DownKey, want.UpSeen, want.DownSeen = 10, "ab", "down", t0.Add(time.Second), t0.Add(2*time.Second)
	want.Holder, want.HolderURL, want.Expires = "p1", "http://p1:8080", t0.Add(2*time.Hour)
	if u != want {
		t.Fatalf("UpdateFile = %+v, want %+v", u, want)
	}
	if got := must(s.File(ctx(t), f.ID)); got != want {
		t.Fatalf("after UpdateFile: %+v, want %+v", got, want)
	}
	// An error from fn changes nothing.
	boom := errors.New("boom")
	if _, err := s.UpdateFile(ctx(t), f.ID, func(x *store.File) error { x.Size = 99; return boom }); !errors.Is(err, boom) {
		t.Fatalf("UpdateFile error: %v", err)
	}
	if got := must(s.File(ctx(t), f.ID)); got.Size != 10 {
		t.Fatalf("a failed update changed the size to %d", got.Size)
	}
	if _, err := s.UpdateFile(ctx(t), f.ID+100, func(*store.File) error { return nil }); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("updating a missing file: %v", err)
	}
	// A delivered offer is no longer open.
	must(s.UpdateFile(ctx(t), f.ID, func(x *store.File) error { x.State, x.Done = store.FileDelivered, t0; return nil }))
	if got := names(must(s.FilesTo(ctx(t), "helper", t0))); !slices.Equal(got, []string{"short.txt"}) {
		t.Fatalf("open offers after a delivery: %v", got)
	}
	if recent := names(must(s.RecentFiles(ctx(t), 2))); !slices.Equal(recent, []string{"elsewhere.txt", "short.txt"}) {
		t.Fatalf("RecentFiles(2): %v", recent)
	}
}

// testConcurrentFileUpdates: updates of one offer at once lose none of each
// other's changes, as the sender's and the recipient's sides check in
// together.
func testConcurrentFileUpdates(t *testing.T, s store.Store) {
	f := offer(t, s, "helper", "f", t0.Add(time.Hour))
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, 2*n)
	for range n {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := s.UpdateFile(ctx(t), f.ID, func(x *store.File) error { x.Size++; return nil })
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, err := s.UpdateFile(ctx(t), f.ID, func(x *store.File) error { x.SHA256 += "x"; return nil })
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		ok(t, err)
	}
	got := must(s.File(ctx(t), f.ID))
	if got.Size != -1+n || len(got.SHA256) != n {
		t.Fatalf("after %d updates of each: size %d, sha %q", n, got.Size, got.SHA256)
	}
}

func testState(t *testing.T, s store.Store) {
	c := ctx(t)
	if _, err := s.State(c, "roadmaps", "gemini"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing state: %v", err)
	}
	ch, cancel := s.Events().Subscribe()
	defer cancel()

	// Deleting a missing key is a quiet no-op.
	if got := must(s.UpdateState(c, "roadmaps", "gemini", t0, func(cur []byte) ([]byte, error) {
		if cur != nil {
			t.Fatalf("want nil cur, got %q", cur)
		}
		return nil, nil
	})); got != nil {
		t.Fatalf("delete missing: %q", got)
	}

	// Insert two keys in one namespace and one in another.
	must(s.UpdateState(c, "roadmaps", "zeta", t0, func([]byte) ([]byte, error) { return []byte(`{"arc":"z"}`), nil }))
	must(s.UpdateState(c, "roadmaps", "alpha", t0.Add(time.Minute), func([]byte) ([]byte, error) { return []byte(`{"arc":"a"}`), nil }))
	must(s.UpdateState(c, "bays", "mac", t0, func([]byte) ([]byte, error) { return []byte(`{"bay":"mac"}`), nil }))
	next(t, ch, func(ev store.Event) bool { return ev.Kind == store.EvState && ev.Name == "roadmaps" })
	next(t, ch, func(ev store.Event) bool { return ev.Kind == store.EvState && ev.Name == "bays" })

	e := must(s.State(c, "roadmaps", "alpha"))
	if string(e.Value) != `{"arc":"a"}` || !e.Updated.Equal(t0.Add(time.Minute)) {
		t.Fatalf("State(alpha) = %+v", e)
	}
	list := must(s.States(c, "roadmaps"))
	if len(list) != 2 || list[0].Key != "alpha" || list[1].Key != "zeta" {
		t.Fatalf("States(roadmaps) = %+v", list)
	}

	// An error from fn changes nothing.
	boom := errors.New("boom")
	if _, err := s.UpdateState(c, "roadmaps", "alpha", t0.Add(2*time.Minute), func([]byte) ([]byte, error) {
		return []byte("bad"), boom
	}); !errors.Is(err, boom) {
		t.Fatalf("UpdateState error: %v", err)
	}
	if got := must(s.State(c, "roadmaps", "alpha")); string(got.Value) != `{"arc":"a"}` {
		t.Fatalf("failed UpdateState wrote %q", got.Value)
	}

	// Concurrent read-modify-write loses no increments, even when starting from an absent key.
	const workers = 20
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Go(func() {
			_, err := s.UpdateState(c, "bays", "counter", t0, func(cur []byte) ([]byte, error) {
				var n int
				if cur != nil {
					fmt.Sscanf(string(cur), "%d", &n)
				}
				return []byte(fmt.Sprint(n + 1)), nil
			})
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		ok(t, err)
	}
	if got := must(s.State(c, "bays", "counter")); string(got.Value) != fmt.Sprint(workers) {
		t.Fatalf("concurrent counter = %q, want %d", got.Value, workers)
	}

	// Returning nil deletes the record.
	if got := must(s.UpdateState(c, "roadmaps", "alpha", t0.Add(3*time.Minute), func([]byte) ([]byte, error) {
		return nil, nil
	})); got != nil {
		t.Fatalf("delete returned %q", got)
	}
	if _, err := s.State(c, "roadmaps", "alpha"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}

func testThreads(t *testing.T, s store.Store) {
	c := ctx(t)
	r1 := room(t, s, "build", false)
	r2 := room(t, s, "other", false)

	root := post(t, s, r1.ID, "alice", "root question", t0).Message
	standalone := post(t, s, r1.ID, "bob", "unrelated note", t0).Message
	rep1 := must(s.Append(c, store.NewMessage{Conv: r1.ID, Author: "bob", Person: "p-bob", Text: "first reply", ReplyTo: root.ID, At: t0})).Message
	rep2 := must(s.Append(c, store.NewMessage{Conv: r1.ID, Author: "alice", Person: "p-alice", Text: "nested reply", ReplyTo: rep1.ID, At: t0})).Message
	rep3 := must(s.Append(c, store.NewMessage{Conv: r1.ID, Author: "carol", Person: "p-carol", Text: "branch reply", ReplyTo: root.ID, At: t0})).Message
	other := post(t, s, r2.ID, "alice", "in r2", t0).Message

	if root.ThreadRoot != 0 || rep1.ThreadRoot != root.ID || rep2.ThreadRoot != root.ID || rep3.ThreadRoot != root.ID {
		t.Fatalf("thread roots: root=%d rep1=%d rep2=%d rep3=%d", root.ThreadRoot, rep1.ThreadRoot, rep2.ThreadRoot, rep3.ThreadRoot)
	}

	// Asking for the thread from the root, an intermediate reply, or a leaf returns the full chain in order.
	for _, ask := range []int64{root.ID, rep1.ID, rep2.ID, rep3.ID} {
		th := must(s.Thread(c, r1.ID, ask))
		if len(th) != 4 || th[0].ID != root.ID || th[1].ID != rep1.ID || th[2].ID != rep2.ID || th[3].ID != rep3.ID {
			t.Fatalf("Thread(%d) = %+v", ask, th)
		}
	}
	if got := must(s.ThreadReplies(c, r1.ID, root.ID, rep1.ID, 1)); len(got) != 1 || got[0].ID != rep2.ID {
		t.Fatalf("reply page: %+v", got)
	}
	single := must(s.Thread(c, r1.ID, standalone.ID))
	if len(single) != 1 || single[0].ID != standalone.ID {
		t.Fatalf("Thread(standalone) = %+v", single)
	}
	if _, err := s.Thread(c, r1.ID, other.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-conv Thread: %v", err)
	}
	if _, err := s.Thread(c, r1.ID, 999999); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing Thread: %v", err)
	}

	counts := must(s.ThreadCounts(c, r1.ID, []int64{root.ID, standalone.ID}))
	if counts[root.ID] != 3 || counts[standalone.ID] != 0 {
		t.Fatalf("ThreadCounts = %v", counts)
	}
}

func testPins(t *testing.T, s store.Store) {
	c := ctx(t)
	r1 := room(t, s, "build", false)
	r2 := room(t, s, "other", false)

	var msgs []store.Message
	for i := range store.MaxPins + 1 {
		msgs = append(msgs, post(t, s, r1.ID, "alice", fmt.Sprintf("msg-%d", i), t0).Message)
	}
	other := post(t, s, r2.ID, "bob", "elsewhere", t0).Message

	// Pinning out of sequence still returns pins in increasing message Seq order; re-pinning is idempotent.
	ok(t, s.PinMessage(c, r1.ID, msgs[2].ID, "astra", t0))
	ok(t, s.PinMessage(c, r1.ID, msgs[0].ID, "gemini", t0.Add(time.Minute)))
	ok(t, s.PinMessage(c, r1.ID, msgs[2].ID, "gemini", t0.Add(2*time.Minute)))

	pins := must(s.PinnedMessages(c, r1.ID))
	if len(pins) != 2 || pins[0].ID != msgs[0].ID || pins[0].PinnedBy != "gemini" || pins[1].ID != msgs[2].ID || pins[1].PinnedBy != "astra" {
		t.Fatalf("PinnedMessages = %+v", pins)
	}
	if err := s.PinMessage(c, r1.ID, other.ID, "astra", t0); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-conv PinMessage: %v", err)
	}
	if err := s.PinMessage(c, r1.ID, 999999, "astra", t0); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing PinMessage: %v", err)
	}

	// Fill up to MaxPins, verify ErrTooManyPins on the 11th, then unpin one and pin the 11th.
	for i := 1; i < store.MaxPins; i++ {
		if i == 2 {
			continue
		}
		ok(t, s.PinMessage(c, r1.ID, msgs[i].ID, "astra", t0))
	}
	if err := s.PinMessage(c, r1.ID, msgs[store.MaxPins].ID, "astra", t0); !errors.Is(err, store.ErrTooManyPins) {
		t.Fatalf("11th pin: %v; want ErrTooManyPins", err)
	}
	counts := must(s.PinCounts(c))
	if counts[r1.ID] != store.MaxPins || counts[r2.ID] != 0 {
		t.Fatalf("PinCounts = %v", counts)
	}
	ok(t, s.UnpinMessage(c, r1.ID, msgs[0].ID))
	ok(t, s.UnpinMessage(c, r1.ID, msgs[0].ID)) // idempotent
	ok(t, s.PinMessage(c, r1.ID, msgs[store.MaxPins].ID, "astra", t0))
}

func testSearch(t *testing.T, s store.Store) {
	c := ctx(t)
	r1 := room(t, s, "build", false)
	r2 := room(t, s, "secret", true)

	m1 := post(t, s, r1.ID, "astra", "Fault boundary check failed with SQLSTATE 40001 in ext_state", t0).Message
	m2 := post(t, s, r1.ID, "gemini", "Fixed fault boundary retry budget (100% green!)", t0.Add(time.Minute)).Message
	m3 := post(t, s, r1.ID, "astra", "Unrelated 100% cpu note", t0.Add(2*time.Minute)).Message
	_ = post(t, s, r2.ID, "astra", "Fault boundary secret in private room", t0.Add(3*time.Minute)).Message

	// Multi-term AND search is case-insensitive and restricted strictly to Convs.
	got := must(s.SearchMessages(c, store.Search{Convs: []int64{r1.ID}, Terms: []string{"FAULT", "boundary"}, Limit: 10}))
	if len(got) != 2 || got[0].ID != m2.ID || got[1].ID != m1.ID {
		t.Fatalf("SearchMessages(fault boundary) = %+v", got)
	}

	// LIKE metacharacters (%, _, !) match literally, not as wildcards.
	pct := must(s.SearchMessages(c, store.Search{Convs: []int64{r1.ID}, Terms: []string{"100%"}, Author: "gemini", Limit: 10}))
	if len(pct) != 1 || pct[0].ID != m2.ID {
		t.Fatalf("SearchMessages(100%% by gemini) = %+v", pct)
	}
	under := must(s.SearchMessages(c, store.Search{Convs: []int64{r1.ID}, Terms: []string{"ext_state"}, Limit: 10}))
	if len(under) != 1 || under[0].ID != m1.ID {
		t.Fatalf("SearchMessages(ext_state) = %+v", under)
	}

	unicodeHit := post(t, s, r1.ID, "astra", "Český přehled", t0).Message
	post(t, s, r1.ID, "astra", "newer text", t0)
	if got := must(s.SearchMessages(c, store.Search{Convs: []int64{r1.ID}, Terms: []string{"čESKÝ", "PŘEHLED"}, Limit: 1})); len(got) != 1 || got[0].ID != unicodeHit.ID {
		t.Fatalf("unicode search = %+v", got)
	}

	// BeforeID cursor pagination and empty Convs guard.
	older := must(s.SearchMessages(c, store.Search{Convs: []int64{r1.ID}, Terms: []string{"100%"}, BeforeID: m3.ID, Limit: 10}))
	if len(older) != 1 || older[0].ID != m2.ID {
		t.Fatalf("SearchMessages(BeforeID) = %+v", older)
	}
	if empty := must(s.SearchMessages(c, store.Search{Terms: []string{"fault"}, Limit: 10})); len(empty) != 0 {
		t.Fatalf("empty Convs returned %+v", empty)
	}
}
