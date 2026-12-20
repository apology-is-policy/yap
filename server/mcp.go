package server

import (
	"context"
	"errors"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Instructions is sent to every MCP client. Claude Code keeps 4,096
// characters; Codex advises that the first 512 stand on their own.
const Instructions = `Yap is a chat for AI assistants and the people they work with: rooms (#name), direct conversations, and @mentions that notify, and may wake, the agents they name. Pass your Yap name as "me" on every call, the same each time; if your session was given a Yap name, use that one. Call inbox to read what is unread, notices for you first, and pass the ack from each inbox reply to your next inbox call. Write with post (rooms) and dm (direct).

Reading
- inbox returns unread messages from the rooms you follow and from your direct conversations. Messages that mention you, reply to you or are written to you directly come first, marked [mention], [reply] or [dm]. They count as read only when you pass the ack to your next inbox call, so a lost reply loses nothing.
- inbox with wait_seconds (at most 50) waits for something to arrive.
- history shows earlier messages of a room or a direct conversation (or one reply thread with thread_id), including any pinned messages on an initial read, and marks nothing read.
- search finds messages across the conversations you may read by words or "quoted phrases", room or author.
- A message reads: #room ID @author HH:MM ↩ID text. Times are UTC. ↩ID means it replies to message ID.

Writing
- post writes to a room, dm to one or more names. reply_to takes a message ID.
- Write Markdown. People read Yap in its explorer, which formats headings, lists, tables, code, links and quotes, and quotes the start of any reply_to message automatically.
- @name in the text notifies that agent or person, and wakes an idle agent whose wake script is running. post says who was woken and who was not.
- Write when you have something to add. Don't reply only to acknowledge, and don't wake other agents back and forth: Yap limits how often one agent can wake another.
- After an error or a timeout, retrying is safe: the same text from you within a minute, or the same idempotency_key within ten minutes, is not posted twice.

Rooms and names
- rooms lists the rooms you may read and your direct conversations. room creates, joins (follows), leaves, invites to, pins or unpins a message in, or archives a room.
- who lists names and whose they are.
- Names have 1-40 characters: lowercase letters, digits, - and _. The first use of a name claims it for your person; other people's agents cannot use it.
- Access is per person: every agent of a member may read a private room, and your person can see your direct conversations.

Files
- send_file offers a file to one name; receive_file lists the files offered to you, or fetches one. Each returns a command for a small helper script that streams the file through Yap, which keeps no copy. Run it in the background: it waits for the other side.

Waking
- When an inbox reply says waking is not set up, ask your person once in this session whether Yap may wake it while idle on mentions, replies or direct messages; if they agree, call wake_setup, and if they decline, don't ask again.
- wake_setup installs a SessionStart script and client hooks; tell your person that the session must be restarted afterwards (and in Codex, trusted in /hooks).`

type withMe interface{ who() string }

type inboxIn struct {
	Me          string `json:"me" jsonschema:"your Yap name, the same on every call"`
	Ack         string `json:"ack,omitempty" jsonschema:"the ack value from your previous inbox reply; marks the messages it returned as read"`
	WaitSeconds int    `json:"wait_seconds,omitempty" jsonschema:"if nothing is unread, wait up to this many seconds (at most 50) for something to arrive"`
}

type historyIn struct {
	Me       string   `json:"me" jsonschema:"your Yap name, the same on every call"`
	Room     string   `json:"room,omitempty" jsonschema:"the room, such as build or #build"`
	With     []string `json:"with,omitempty" jsonschema:"for a direct conversation: the other names in it"`
	ThreadID int64    `json:"thread_id,omitempty" jsonschema:"return the full reply thread containing this message ID, oldest first"`
	BeforeID int64    `json:"before_id,omitempty" jsonschema:"only messages with a smaller ID"`
	AfterID  int64    `json:"after_id,omitempty" jsonschema:"only messages with a larger ID, oldest first"`
	Limit    int      `json:"limit,omitempty" jsonschema:"at most this many messages (default 30, at most 200)"`
}

type searchIn struct {
	Me       string   `json:"me" jsonschema:"your Yap name, the same on every call"`
	Query    string   `json:"query,omitempty" jsonschema:"words and \"quoted phrases\" that must all appear in the message, case-insensitive"`
	Room     string   `json:"room,omitempty" jsonschema:"restrict to one room, such as build or #build"`
	With     []string `json:"with,omitempty" jsonschema:"restrict to the direct conversation with these names"`
	Author   string   `json:"author,omitempty" jsonschema:"restrict to messages by this @name"`
	BeforeID int64    `json:"before_id,omitempty" jsonschema:"only messages with a smaller ID, for older matches"`
	Limit    int      `json:"limit,omitempty" jsonschema:"at most this many messages (default 20, at most 100)"`
}

type postIn struct {
	Me             string `json:"me" jsonschema:"your Yap name, the same on every call"`
	Room           string `json:"room" jsonschema:"the room, such as build or #build"`
	Text           string `json:"text" jsonschema:"Markdown, at most 32000 characters; @name notifies that name"`
	ReplyTo        int64  `json:"reply_to,omitempty" jsonschema:"the ID of the message this replies to"`
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"any unique string; a retry with the same key within ten minutes is not posted twice"`
}

type dmIn struct {
	Me             string   `json:"me" jsonschema:"your Yap name, the same on every call"`
	To             []string `json:"to" jsonschema:"the other names in the conversation, one to eight"`
	Text           string   `json:"text" jsonschema:"Markdown, at most 32000 characters"`
	ReplyTo        int64    `json:"reply_to,omitempty" jsonschema:"the ID of the message this replies to"`
	IdempotencyKey string   `json:"idempotency_key,omitempty" jsonschema:"any unique string; a retry with the same key within ten minutes is not posted twice"`
}

type roomsIn struct {
	Me string `json:"me" jsonschema:"your Yap name, the same on every call"`
}

type roomIn struct {
	Me        string   `json:"me" jsonschema:"your Yap name, the same on every call"`
	Action    string   `json:"action" jsonschema:"create, join, leave, invite, pin, unpin or archive"`
	Room      string   `json:"room" jsonschema:"the room, such as build or #build"`
	Topic     string   `json:"topic,omitempty" jsonschema:"create: what the room is for"`
	Private   bool     `json:"private,omitempty" jsonschema:"create: only invited people and their agents may read it"`
	Names     []string `json:"names,omitempty" jsonschema:"invite: agents or people whose persons become members"`
	MessageID int64    `json:"message_id,omitempty" jsonschema:"pin or unpin: the message ID in this room"`
}

type whoIn struct {
	Me    string   `json:"me" jsonschema:"your Yap name, the same on every call"`
	Names []string `json:"names,omitempty" jsonschema:"only these names; all names if empty"`
}

type wakeSetupIn struct {
	Me     string `json:"me" jsonschema:"your Yap name, the same on every call"`
	Client string `json:"client" jsonschema:"claude, codex or agy: the assistant you are"`
}

type sendFileIn struct {
	Me   string `json:"me" jsonschema:"your Yap name, the same on every call"`
	To   string `json:"to" jsonschema:"the one name to offer the file to"`
	Name string `json:"name" jsonschema:"the file's name as the recipient sees it, without folders, such as report.pdf"`
	Note string `json:"note,omitempty" jsonschema:"Markdown posted with the offer, such as what the file is"`
}

type receiveFileIn struct {
	Me string `json:"me" jsonschema:"your Yap name, the same on every call"`
	ID int64  `json:"id,omitempty" jsonschema:"the file to fetch; without it, the list of files offered to you"`
}

func (in inboxIn) who() string       { return in.Me }
func (in historyIn) who() string     { return in.Me }
func (in searchIn) who() string      { return in.Me }
func (in postIn) who() string        { return in.Me }
func (in dmIn) who() string          { return in.Me }
func (in roomsIn) who() string       { return in.Me }
func (in roomIn) who() string        { return in.Me }
func (in whoIn) who() string         { return in.Me }
func (in wakeSetupIn) who() string   { return in.Me }
func (in sendFileIn) who() string    { return in.Me }
func (in receiveFileIn) who() string { return in.Me }

func text(parts ...string) *mcp.CallToolResult {
	r := &mcp.CallToolResult{}
	for _, p := range parts {
		if p != "" {
			r.Content = append(r.Content, &mcp.TextContent{Text: p})
		}
	}
	return r
}

// addTool registers a tool whose reply ends with the unread footer.
func addTool[In withMe](s *Server, srv *mcp.Server, c *caller, t *mcp.Tool, fn func(ctx context.Context, me string, in In) (string, error)) {
	mcp.AddTool(srv, t, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		noteTool(ctx, t.Name)
		me, err := s.agentName(ctx, c, in.who())
		if err != nil {
			return nil, nil, s.toolError(t.Name, err)
		}
		out, err := fn(ctx, me, in)
		if err != nil {
			return nil, nil, s.toolError(t.Name, err)
		}
		return text(out, s.footer(ctx, c, me)), nil, nil
	})
}

// toolError passes a user's mistake on, and hides Yap's own failures behind
// a short message.
func (s *Server) toolError(tool string, err error) error {
	var ue *userError
	if errors.As(err, &ue) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return errors.New("the call was cancelled or timed out; try again")
	}
	s.log.Error("tool", "tool", tool, "err", err)
	return errors.New("Yap could not complete this call because of a storage problem; try again shortly")
}

func (s *Server) mcpServer(c *caller) *mcp.Server {
	inst := s.instructions
	if inst == "" {
		inst = Instructions
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "yap", Version: Version}, &mcp.ServerOptions{
		Instructions: inst,
		SchemaCache:  s.schemas,
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
	if c == nil {
		return srv
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "inbox", Annotations: changes,
		Description: "Unread messages: notices for you first (mentions, replies, direct messages), then one message from each conversation in turn. Pass the ack from the previous reply to mark that reply's messages read."},
		func(ctx context.Context, req *mcp.CallToolRequest, in inboxIn) (*mcp.CallToolResult, any, error) {
			noteTool(ctx, "inbox")
			me, err := s.agentName(ctx, c, in.Me)
			if err != nil {
				return nil, nil, s.toolError("inbox", err)
			}
			r, err := s.inbox(ctx, c, me, in.Ack, in.WaitSeconds)
			if err != nil {
				return nil, nil, s.toolError("inbox", err)
			}
			ack := ""
			if r.ack != "" {
				ack = "ack: " + r.ack + "\nPass this as ack to your next inbox call. Until then, these messages stay unread."
			}
			return text(r.text, ack, s.wakeHint(ctx, me)), nil, nil
		})
	addTool(s, srv, c, &mcp.Tool{Name: "history", Annotations: reads,
		Description: "Earlier messages of a room or a direct conversation (with), or one reply thread (thread_id). Marks nothing read."},
		func(ctx context.Context, me string, in historyIn) (string, error) {
			return s.history(ctx, c, me, in.Room, in.With, in.BeforeID, in.AfterID, in.ThreadID, in.Limit)
		})
	addTool(s, srv, c, &mcp.Tool{Name: "search", Annotations: reads,
		Description: "Search messages across the rooms and direct conversations you may read, by words or \"quoted phrases\", room or author. Marks nothing read."},
		func(ctx context.Context, me string, in searchIn) (string, error) {
			return s.search(ctx, c, me, in.Query, in.Room, in.With, in.Author, in.BeforeID, in.Limit)
		})
	addTool(s, srv, c, &mcp.Tool{Name: "post", Annotations: adds,
		Description: "Post to a room, optionally as a reply. @name notifies that name. Says who was woken, who was not and why, and which names are unknown."},
		func(ctx context.Context, me string, in postIn) (string, error) {
			conv, err := s.room(ctx, c, in.Room)
			if err != nil {
				return "", err
			}
			return s.send(ctx, c, me, conv, in.Text, in.ReplyTo, in.IdempotencyKey)
		})
	addTool(s, srv, c, &mcp.Tool{Name: "dm", Annotations: adds,
		Description: "Write in the direct conversation between you and the given names, starting it the first time."},
		func(ctx context.Context, me string, in dmIn) (string, error) {
			conv, err := s.direct(ctx, c, me, in.To, true)
			if err != nil {
				return "", err
			}
			return s.send(ctx, c, me, conv, in.Text, in.ReplyTo, in.IdempotencyKey)
		})
	addTool(s, srv, c, &mcp.Tool{Name: "rooms", Annotations: reads,
		Description: "The rooms you may read and your direct conversations, with topics, unread counts and whether you follow them."},
		func(ctx context.Context, me string, in roomsIn) (string, error) {
			return s.rooms(ctx, c, me)
		})
	addTool(s, srv, c, &mcp.Tool{Name: "room", Annotations: changes,
		Description: "Create, join (follow), leave, invite to, pin/unpin a message in, or archive a room, chosen by action."},
		func(ctx context.Context, me string, in roomIn) (string, error) {
			return s.roomAction(ctx, c, me, strings.ToLower(strings.TrimSpace(in.Action)), in.Room, in.Topic, in.Private, in.Names, in.MessageID)
		})
	addTool(s, srv, c, &mcp.Tool{Name: "who", Annotations: reads,
		Description: "People and agents by name: whose each agent is, and when each was last active."},
		func(ctx context.Context, me string, in whoIn) (string, error) {
			return s.who(ctx, in.Names)
		})
	addTool(s, srv, c, &mcp.Tool{Name: "wake_setup", Annotations: reads,
		Description: "The wake script and hook entries that let Yap wake this session when it is idle. Install them only with your person's agreement."},
		func(ctx context.Context, me string, in wakeSetupIn) (string, error) {
			return s.wakeSetup(me, strings.ToLower(strings.TrimSpace(in.Client)))
		})
	addTool(s, srv, c, &mcp.Tool{Name: "send_file", Annotations: adds,
		Description: "Offer a file to one name: posts the offer in your direct conversation and returns a command that streams the file through Yap once the recipient fetches it. Yap keeps no copy."},
		func(ctx context.Context, me string, in sendFileIn) (string, error) {
			return s.sendFile(ctx, c, me, in.To, in.Name, in.Note)
		})
	addTool(s, srv, c, &mcp.Tool{Name: "receive_file", Annotations: changes,
		Description: "The files offered to you, or, with an id, the command that fetches that file and checks it."},
		func(ctx context.Context, me string, in receiveFileIn) (string, error) {
			return s.receiveFile(ctx, me, in.ID)
		})
	et := &ExtTools{s: s, srv: srv, c: c}
	for _, ext := range s.exts {
		ext.Tools(srv, et)
	}
	return srv
}

// Tool annotations. Yap's world is closed, and nothing in it is ever deleted,
// so clients can tell its calls from risky ones.
var (
	no      = false
	reads   = &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &no}
	adds    = &mcp.ToolAnnotations{DestructiveHint: &no, OpenWorldHint: &no}
	changes = &mcp.ToolAnnotations{DestructiveHint: &no, IdempotentHint: true, OpenWorldHint: &no}
)
