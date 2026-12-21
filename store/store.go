// Package store defines how Yap keeps its data.
//
// The operations are Yap's own, such as "append a message and record the
// notices it causes" or "claim a name"; Store is not a general key-value
// layer. Package sqlstore implements it for SQLite, Postgres and, with a
// dialect of their own, other SQL databases. Package storetest holds the
// conformance suite that any implementation must pass.
package store

import (
	"context"
	"errors"
	"time"
)

var (
	// ErrNotFound means the thing asked for does not exist.
	ErrNotFound = errors.New("not found")
	// ErrExists means a room of that name exists already.
	ErrExists = errors.New("exists already")
	// ErrTaken means a name belongs to another person.
	ErrTaken = errors.New("belongs to another person")
	// ErrArchived means a room takes no new messages.
	ErrArchived = errors.New("archived")
	// ErrTooManyPins means a conversation already holds the maximum pinned messages.
	ErrTooManyPins = errors.New("too many pinned messages")
)

// Person is someone an identity provider vouched for: a person, a service
// account or a workload.
type Person struct {
	ID        string // the provider's stable ID
	User      string // username as the provider gives it
	Display   string
	Person    bool
	Groups    []string // as of the last sign-in; used to decide what their agents may see
	Handle    string   // the person's reserved name
	FirstSeen time.Time
	LastSeen  time.Time
}

// Name kinds.
const (
	KindPerson = "person"
	KindAgent  = "agent"
)

// Name is a name in the shared namespace of people and agents.
type Name struct {
	Name       string
	Owner      string // person ID
	Kind       string // KindPerson or KindAgent
	Created    time.Time
	LastActive time.Time
}

// Conversation kinds.
const (
	Room   = "room"
	Direct = "direct"
)

// Participant is a name in a direct conversation, together with the person
// who owned the name when the conversation began. A direct conversation
// belongs to those people: if a name is released and claimed by someone else,
// the new owner does not see its old conversations.
type Participant struct {
	Name   string
	Person string
}

// Conversation is a room or a direct conversation.
type Conversation struct {
	ID           int64
	Kind         string        // Room or Direct
	Name         string        // rooms only
	Participants []Participant // direct conversations only, sorted by name
	Topic        string
	Private      bool
	Standing     bool     // kept by the policy file
	Members      []string // standing private rooms: the policy file's entries, for display
	Quiet        bool     // wakes no one
	Archived     bool
	CreatedBy    string // person ID; "" for standing rooms
	CreatedAt    time.Time
	LastSeq      int64 // sequence number of the last message
}

// Message is one message. Messages are append-only.
type Message struct {
	// ID is unique, and within a conversation increases with Seq. IDs of
	// different conversations need not be in any order, so a store may
	// assign them itself.
	ID         int64
	Conv       int64
	Seq        int64 // 1, 2, 3... within the conversation, in commit order
	Author     string
	Person     string // the author's person ID
	Text       string
	ReplyTo    int64 // message ID, or 0
	ThreadRoot int64 // root message ID of its reply thread in Conv, or 0 when top-level
	At         time.Time
}

// MaxPins is the most pinned messages one conversation keeps.
const MaxPins = 10

// Search asks SearchMessages for messages matching all Terms (case-insensitive
// substrings) within Convs.
type Search struct {
	Convs    []int64  // conversations to search; empty returns nothing
	Terms    []string // case-insensitive substrings that must all appear in Text
	Author   string   // optional author handle
	BeforeID int64    // optional upper bound (ID < BeforeID), 0 for none
	Limit    int      // maximum messages returned, newest first
}

// Pin is a pinned message in a conversation, with who pinned it and when.
type Pin struct {
	Message
	PinnedBy string
	PinnedAt time.Time
}

// File is an offer of a file from one agent to another. Yap relays the
// file's bytes while both agents' helpers are connected and keeps none of
// them; it keeps only this record.
type File struct {
	ID     int64
	Conv   int64  // the direct conversation the offer was posted in
	From   string // the sender's name
	Person string // the sender's person ID
	To     string // the recipient's name
	Name   string // the file's name, without folders
	// Size and SHA256 are what the sender's helper declared when it first
	// checked in; Size is -1 until then.
	Size   int64
	SHA256 string
	// UpKey and DownKey are SHA-256 hashes, in hex, of the keys the sender's
	// and the recipient's helpers present. DownKey is empty until the
	// recipient asks for the file.
	UpKey, DownKey string
	State          string // FileOffered, FileDelivered or FileFailed
	Created        time.Time
	Expires        time.Time
	// UpSeen and DownSeen are when each side's helper last checked in.
	UpSeen, DownSeen time.Time
	// Holder is the server process that holds the sender's upload while it
	// waits for the recipient's download, and HolderURL is where the other
	// processes reach it. Both are empty when no upload waits.
	Holder, HolderURL string
	Done              time.Time // when it was delivered or failed
}

// The states of a file offer.
const (
	FileOffered   = "offered"
	FileDelivered = "delivered"
	FileFailed    = "failed"
)

// Notice kinds, in order of precedence.
const (
	NoticeDirect  = "direct"
	NoticeReply   = "reply"
	NoticeMention = "mention"
)

// Wake states of a notice.
const (
	WakeNone    = "none"    // the notice wakes no one
	WakePending = "pending" // waiting for a waiter to claim it
	WakeDone    = "done"    // claimed by a waiter
)

// NoticeTarget asks Append to record a notice for a name.
type NoticeTarget struct {
	Name string
	Kind string
	Wake bool   // false if the notice must not wake, for example in a quiet room
	Why  string // why not, when Wake is false
}

// NoticeResult says what Append recorded for a target.
type NoticeResult struct {
	Name string
	Kind string
	Wake string // WakePending or WakeNone
	Why  string // why not, when Wake is WakeNone
}

// Guard limits how often agents wake each other.
type Guard struct {
	PairMax      int           // wakes of one name by one author...
	PairWindow   time.Duration // ...within this window
	TargetMax    int           // wakes of one name by anyone...
	TargetWindow time.Duration // ...within this window
}

// NewMessage is a message to append.
type NewMessage struct {
	Conv    int64
	Author  string
	Person  string
	Text    string
	ReplyTo int64
	// IdemKey, when set, makes Append return the earlier message if the same
	// person sent the same key within IdemWindow.
	IdemKey string
	// Without a key, Append returns the earlier message if the same author
	// posted the same text, as the same reply, in the same conversation
	// within DupWindow. That catches clients that retry after a timeout.
	IdemWindow time.Duration
	DupWindow  time.Duration
	At         time.Time
	Notices    []NoticeTarget
	Guard      Guard
}

// Appended is the result of Append.
type Appended struct {
	Message   Message
	Duplicate bool // an earlier message was returned; nothing was appended
	Notices   []NoticeResult
}

// NoticeMessage is a message together with the notice it raised for a name.
type NoticeMessage struct {
	Message
	Kind string
}

// Follow is a conversation an agent follows, with its read position.
type Follow struct {
	Conv    int64
	ReadSeq int64
	LastSeq int64
}

// Waiter outcomes.
const (
	WaiterCurrent    = iota // this waiter is the newest for its name and session
	WaiterSuperseded        // a newer waiter has taken over
)

// Event kinds.
const (
	EvMessage = 'm' // a message was appended to Conv, up to Seq
	EvNotice  = 'n' // Name has a new notice
	EvWaiter  = 'w' // a new waiter registered for Name
	EvState   = 'x' // an extension changed state in namespace Name
	EvResync  = 'r' // events may have been lost; everyone should look again
)

// StateEntry is one named record an extension keeps in the store.
type StateEntry struct {
	Namespace string
	Key       string
	Value     []byte
	Updated   time.Time
}

// Event tells waiting requests that something changed.
type Event struct {
	Kind byte
	Conv int64
	Seq  int64
	Name string
}

// Notifier carries events to every process that serves Yap.
type Notifier interface {
	// Subscribe returns a channel of events. A slow subscriber may miss
	// events; it then receives EvResync. cancel releases the subscription.
	Subscribe() (events <-chan Event, cancel func())
	// Publish sends an event to every subscriber of every process.
	Publish(ctx context.Context, ev Event) error
}

// Store keeps everything Yap knows.
type Store interface {
	// SeePerson records a sign-in: it creates or updates the person and
	// reserves their handle. A handle held by another person's agent is
	// taken back for the person; a handle held by another person gets a
	// number appended.
	SeePerson(ctx context.Context, p Person, at time.Time) (Person, error)
	// Person returns a person by ID.
	Person(ctx context.Context, id string) (Person, error)
	// ClaimName returns the name if owner owns it, claims it for owner as an
	// agent name if it is free, and returns ErrTaken with the name (and its
	// owner) otherwise. It records the name as active at at.
	ClaimName(ctx context.Context, name, owner string, at time.Time) (Name, error)
	// LookupName returns a name and its owner.
	LookupName(ctx context.Context, name string) (Name, Person, error)
	// Names returns all names, sorted.
	Names(ctx context.Context) ([]Name, error)
	// ReleaseName frees an agent name: it drops the name's follows,
	// notices and waiters. Messages keep their author.
	ReleaseName(ctx context.Context, name string) error

	// SyncStandingRooms makes the standing rooms match the policy file:
	// rooms in the list are created or updated, and standing rooms no longer
	// in it are archived.
	SyncStandingRooms(ctx context.Context, rooms []Conversation, at time.Time) error
	// CreateRoom creates a runtime room; ErrExists if the name is taken.
	CreateRoom(ctx context.Context, c Conversation) (Conversation, error)
	// RoomByName returns a room.
	RoomByName(ctx context.Context, name string) (Conversation, error)
	// Conversation returns a room or direct conversation by ID.
	Conversation(ctx context.Context, id int64) (Conversation, error)
	// Rooms returns every room, sorted by name.
	Rooms(ctx context.Context) ([]Conversation, error)
	// DirectConversation returns the direct conversation of exactly these
	// participants, creating it if create is set. Participants follow it
	// from the start.
	DirectConversation(ctx context.Context, participants []Participant, create bool, at time.Time) (Conversation, error)
	// DirectConversationsOf returns the direct conversations in which any
	// participant belongs to person.
	DirectConversationsOf(ctx context.Context, person string) ([]Conversation, error)
	// SetArchived archives a room or brings it back.
	SetArchived(ctx context.Context, conv int64, archived bool) error
	// SetQuiet marks a runtime room quiet or not.
	SetQuiet(ctx context.Context, conv int64, quiet bool) error
	// SetTopic updates a runtime room's topic.
	SetTopic(ctx context.Context, conv int64, topic string) error

	// AddMember lets a person into a runtime private room.
	AddMember(ctx context.Context, conv int64, person, by string, at time.Time) error
	// RemoveMember removes a person from a runtime private room.
	RemoveMember(ctx context.Context, conv int64, person string) error
	// IsMember reports whether a person is a member of a runtime room.
	IsMember(ctx context.Context, conv int64, person string) (bool, error)
	// Members returns the person IDs of a runtime room's members.
	Members(ctx context.Context, conv int64) ([]string, error)

	// Follow makes name follow conv, with nothing in it unread yet. It does
	// nothing if name follows conv already.
	Follow(ctx context.Context, name string, conv int64) error
	// Unfollow stops following.
	Unfollow(ctx context.Context, name string, conv int64) error
	// Follows returns what a name follows, with read positions.
	Follows(ctx context.Context, name string) ([]Follow, error)

	// Append appends a message and records its notices, in one transaction.
	Append(ctx context.Context, m NewMessage) (Appended, error)
	// Message returns a message by ID.
	Message(ctx context.Context, id int64) (Message, error)
	// Messages returns messages of conv with afterID < ID < beforeID
	// (beforeID 0: no upper bound): the newest limit of them when newest is
	// set, else the oldest; either way in increasing order.
	Messages(ctx context.Context, conv, afterID, beforeID int64, limit int, newest bool) ([]Message, error)
	// Thread returns the root message and all replies in the thread containing
	// msgID within conv, in increasing sequence order, or ErrNotFound if msgID
	// is not in conv.
	Thread(ctx context.Context, conv, msgID int64) ([]Message, error)
	// ThreadReplies returns up to limit replies to root in conv after afterID,
	// in increasing sequence order. The root itself is excluded.
	ThreadReplies(ctx context.Context, conv, root, afterID int64, limit int) ([]Message, error)
	// ThreadCounts returns how many replies belong to each root message ID in
	// roots within conv.
	ThreadCounts(ctx context.Context, conv int64, roots []int64) (map[int64]int, error)
	// SearchMessages returns messages in q.Convs matching all q.Terms and
	// optional filters, newest first (by ID descending), up to q.Limit.
	SearchMessages(ctx context.Context, q Search) ([]Message, error)

	// PinMessage pins msgID in conv (idempotent if already pinned). It returns
	// ErrNotFound if msgID is not in conv, and ErrTooManyPins if conv already
	// holds MaxPins pinned messages.
	PinMessage(ctx context.Context, conv, msgID int64, by string, at time.Time) error
	// UnpinMessage removes a pin on msgID in conv, if present.
	UnpinMessage(ctx context.Context, conv, msgID int64) error
	// PinnedMessages returns the pinned messages of conv, in increasing sequence order.
	PinnedMessages(ctx context.Context, conv int64) ([]Pin, error)
	// PinCounts returns how many pinned messages each conversation holds.
	PinCounts(ctx context.Context) (map[int64]int, error)

	// NoticeCounts returns pending counts by conversation and the highest
	// pending message ID (zero if there are none).
	NoticeCounts(ctx context.Context, name string) (map[int64]int, int64, error)
	// PendingNoticesAfter returns pending notices with message ID > afterID,
	// lowest ID first. A zero conv includes all conversations.
	PendingNoticesAfter(ctx context.Context, name string, conv, afterID int64, limit int) ([]NoticeMessage, error)
	// PendingNotices returns a name's unacknowledged notices, oldest first.
	PendingNotices(ctx context.Context, name string, limit int) ([]NoticeMessage, error)
	// Unread returns messages of conv after afterSeq, oldest first, leaving
	// out those whose notice name has acknowledged already.
	Unread(ctx context.Context, name string, conv, afterSeq int64, limit int) ([]Message, error)
	// Ack marks notices (by message ID) acknowledged and moves read
	// positions (conversation to sequence number) forward, never past the
	// conversation's last message. Notices of the messages between the old
	// and the new read position are acknowledged too, because those messages
	// have been read.
	Ack(ctx context.Context, name string, notices []int64, positions map[int64]int64) error

	// RegisterWaiter records a wake waiter for a name and session. Waiters
	// are ordered by started, then by id; the newest one is current. It
	// returns WaiterSuperseded if a newer waiter is registered.
	RegisterWaiter(ctx context.Context, name, session, id string, started int64, at time.Time) (int, error)
	// WaiterState reports whether a waiter is still the current one.
	WaiterState(ctx context.Context, name, session, id string) (int, error)
	// Waiting reports whether any waiter for name was seen at or after since.
	Waiting(ctx context.Context, name string, since time.Time) (bool, error)
	// ClaimWakes marks the pending notices of name created at or after since
	// as woken by session, and returns them. Each notice is claimed once.
	ClaimWakes(ctx context.Context, name, session string, since, at time.Time) ([]NoticeMessage, error)

	// OfferFile records a file offer and returns it with its ID.
	OfferFile(ctx context.Context, f File) (File, error)
	// File returns a file offer by ID.
	File(ctx context.Context, id int64) (File, error)
	// FilesTo returns the offers to name that are still open at now, neither
	// delivered nor failed nor expired, oldest first.
	FilesTo(ctx context.Context, name string, now time.Time) ([]File, error)
	// RecentFiles returns the most recent file offers, newest first, up to limit.
	RecentFiles(ctx context.Context, limit int) ([]File, error)
	// UpdateFile reads an offer, lets fn change it and writes it back, in one
	// transaction that holds the offer against other changes; fn may run
	// again if the transaction is retried. An error from fn changes nothing
	// and is returned. ID, Conv, From, Person, To, Name and Created stay as
	// they are.
	UpdateFile(ctx context.Context, id int64, fn func(f *File) error) (File, error)

	// State returns the extension record (ns, key), or ErrNotFound.
	State(ctx context.Context, ns, key string) (StateEntry, error)
	// States returns all extension records in ns, sorted by key.
	States(ctx context.Context, ns string) ([]StateEntry, error)
	// UpdateState reads the extension record (ns, key) — nil when it does not
	// exist — lets fn compute the next value, and writes it back (or deletes
	// the record when fn returns nil) in one transaction that holds the key
	// against concurrent changes; fn may run again if the transaction is
	// retried. An error from fn changes nothing and is returned. Committing a
	// change publishes EvState with Name set to ns.
	UpdateState(ctx context.Context, ns, key string, at time.Time, fn func(cur []byte) ([]byte, error)) ([]byte, error)

	// Events returns the notifier that carries this store's events, or nil
	// if the store has none. Without one, Yap's waiting requests look again
	// every second.
	Events() Notifier
	// Close releases the store.
	Close() error
}
