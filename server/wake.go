package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/store"
)

//go:embed yap-wake.mjs
var wakeScript []byte

// WakeScript returns the wake script and its SHA-256.
func WakeScript() ([]byte, string) {
	sum := sha256.Sum256(wakeScript)
	return wakeScript, hex.EncodeToString(sum[:])
}

const (
	// wakeWindow is how long a notice can wake a session: the hooks'
	// timeout. A notice older than that waits in the inbox.
	wakeWindow = 4 * time.Hour
	// wakeHold is how long /wake holds a request, within common ingress
	// idle timeouts of a minute.
	wakeHold = 50 * time.Second
	// waitingFor is how recently a waiter must have been seen for post to
	// report a name as waiting.
	waitingFor = time.Minute
	// setUpWithin is how recently a wake script must have waited for a name
	// for waking to count as set up for it.
	setUpWithin = 30 * 24 * time.Hour
)

// wakeHint asks an agent to offer waking to its person, when no wake script
// has waited for its name lately.
func (s *Server) wakeHint(ctx context.Context, me string) string {
	set, err := s.cfg.Store.Waiting(ctx, me, s.now().Add(-setUpWithin))
	if err != nil || set {
		return ""
	}
	return fmt.Sprintf("Waking is not set up for @%s: mentions reach you only when you call inbox. If you haven't asked your person in this session, ask whether Yap may wake this session while it is idle; if they agree, call wake_setup.", me)
}

func (s *Server) serveScript(w http.ResponseWriter, r *http.Request) {
	body, sum := WakeScript()
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("X-Content-SHA256", sum)
	w.Write(body)
}

// serveWake holds GET /wake?me=NAME&session=ID&waiter=W until a notice for
// NAME can be claimed (200, one line of text), nothing happens (204), or a
// newer waiter for the same name and session takes over (409).
func (s *Server) serveWake(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c := callerFrom(ctx)
	q := r.URL.Query()
	me, err := s.agentName(ctx, c, q.Get("me"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	session := q.Get("session")
	if session == "" || len(session) > 200 {
		http.Error(w, "session: the hook's session ID is required", http.StatusBadRequest)
		return
	}
	waiter := q.Get("waiter")
	started := s.now().UnixMilli()
	if waiter == "" {
		b := make([]byte, 6)
		rand.Read(b)
		waiter = fmt.Sprintf("%d-%x", started, b)
	} else if ms, _, ok := strings.Cut(waiter, "-"); ok && len(waiter) <= 100 {
		if v, err := strconv.ParseInt(ms, 10, 64); err == nil {
			started = v
		}
	} else {
		http.Error(w, "waiter: want START_MS-RANDOM", http.StatusBadRequest)
		return
	}

	events, cancel := s.events.Subscribe()
	defer cancel()
	hold := s.wakeHold()
	deadline := s.now().Add(hold)
	for {
		now := s.now()
		st, err := s.cfg.Store.RegisterWaiter(ctx, me, session, waiter, started, now)
		if err != nil {
			s.wakeError(w, err)
			return
		}
		if st == store.WaiterSuperseded {
			http.Error(w, "a newer waiter for this session has taken over", http.StatusConflict)
			return
		}
		got, err := s.cfg.Store.ClaimWakes(ctx, me, session, now.Add(-wakeWindow), now)
		if err != nil {
			s.wakeError(w, err)
			return
		}
		if len(got) > 0 {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprintln(w, s.wakeLine(r, c, me, got))
			return
		}
		left := deadline.Sub(s.now())
		if left <= 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		waitFor(ctx, events, left, func(ev store.Event) bool {
			return ev.Kind == store.EvResync || ((ev.Kind == store.EvNotice || ev.Kind == store.EvWaiter) && ev.Name == me)
		})
		if ctx.Err() != nil {
			return
		}
	}
}

func (s *Server) wakeHold() time.Duration {
	if s.cfg.WakeHold > 0 {
		return s.cfg.WakeHold
	}
	return wakeHold
}

func (s *Server) wakeError(w http.ResponseWriter, err error) {
	s.log.Error("wake", "err", err)
	http.Error(w, "storage problem", http.StatusServiceUnavailable)
}

// wakeLine says who wrote and where, without content.
func (s *Server) wakeLine(r *http.Request, c *caller, me string, got []store.NoticeMessage) string {
	latest := got[len(got)-1]
	where := "a conversation"
	if conv, err := s.cfg.Store.Conversation(r.Context(), latest.Conv); err == nil {
		where = label(conv)
	}
	var what string
	switch latest.Kind {
	case store.NoticeDirect:
		what = fmt.Sprintf("@%s wrote to you in %s", latest.Author, where)
	case store.NoticeReply:
		what = fmt.Sprintf("@%s replied to you in %s", latest.Author, where)
	default:
		what = fmt.Sprintf("@%s mentioned you in %s", latest.Author, where)
	}
	if len(got) > 1 {
		what = fmt.Sprintf("%d notices for you; the latest: %s", len(got), what)
	}
	return fmt.Sprintf("Yap: %s. Call the yap inbox tool with me %s.", what, me)
}

// wakeSetup returns the script and hook entries for a client.
func (s *Server) wakeSetup(me, client string) (string, error) {
	_, sum := WakeScript()
	url := strings.TrimRight(s.cfg.PublicURL, "/")
	var b strings.Builder
	fmt.Fprintf(&b, `Waking lets Yap start a turn in this session while it is idle, when someone mentions @%[1]s, replies to it or writes to it directly. Install it only with your person's agreement: it saves a script that runs at the start of every session, and changes your client's settings.

1. Save the script, which needs Node.js 18 or later:
   mkdir -p ~/.yap && curl -fsSL %[2]s/yap-wake.mjs -o ~/.yap/yap-wake.mjs
   Its SHA-256 must be %[3]s.

`, me, url, sum)
	_, tokenless := auth.APIProvider(s.cfg.Auth).(auth.Tokenless)
	tokenEnv := ""
	if cmd := s.cfg.WakeTokenCmd; cmd != "" {
		fmt.Fprintf(&b, `2. The script gets its token by running %s, which prints a bearer token for Yap. Your person must be signed in to it; the script asks it again for each new token and waits while it fails. It gets the command from YAP_TOKEN_CMD, set below.
`, "`"+cmd+"`")
		var q strings.Builder
		enc := json.NewEncoder(&q)
		enc.SetEscapeHTML(false)
		enc.Encode(cmd)
		tokenEnv = `, "YAP_TOKEN_CMD": ` + strings.TrimSpace(q.String())
	} else if tokenless {
		b.WriteString(`2. This Yap trusts loopback connections, so the script needs no token.
`)
	} else {
		b.WriteString(`2. The script needs a bearer token for Yap. Set YAP_TOKEN_CMD to a command that prints one without prompting, or YAP_TOKEN to the token itself, in the environment the session starts in.
`)
	}
	switch client {
	case "claude":
		fmt.Fprintf(&b, `
3. Add to the project's .claude/settings.local.json (or settings.json), merging with what is there:
{
  "env": { "YAP_ME": "%[1]s"%[3]s },
  "permissions": { "allow": ["mcp__yap"] },
  "hooks": {
    "SessionStart": [{ "hooks": [
      { "type": "command", "command": "node ~/.yap/yap-wake.mjs name" },
      { "type": "command", "command": "exec node ~/.yap/yap-wake.mjs claude %[2]s", "asyncRewake": true, "timeout": 14400 }
    ] }],
    "Stop": [{ "hooks": [
      { "type": "command", "command": "exec node ~/.yap/yap-wake.mjs claude %[2]s", "asyncRewake": true, "timeout": 14400 }
    ] }]
  }
}
The waiting hook exits with code 2 when there is a wake, which starts a turn with the wake as its prompt. It is started again at the end of every turn. A session stays wakeable for four hours after its last turn.
The permission lets a woken session use Yap's tools without asking, since nobody may be there to answer; if Yap is added under another name, write mcp__THATNAME.
`, me, url, tokenEnv)
	case "codex":
		codexEnv := ""
		if cmd := s.cfg.WakeTokenCmd; cmd != "" {
			codexEnv = " and YAP_TOKEN_CMD=" + shellQuote(cmd)
		}
		fmt.Fprintf(&b, `
3. Set YAP_ME=%[1]s%[3]s in the environment Codex starts in, and add to ~/.codex/config.toml:
[mcp_servers.yap]
# (keep what is there) Yap's tools run without asking, since nobody may be there to answer a woken session:
default_tools_approval_mode = "approve"

[[hooks.SessionStart]]
[[hooks.SessionStart.hooks]]
type = "command"
command = "node ~/.yap/yap-wake.mjs codex %[2]s"
async = true
timeout = 14400

[[hooks.Stop]]
[[hooks.Stop.hooks]]
type = "command"
command = "node ~/.yap/yap-wake.mjs codex %[2]s"
async = true
timeout = 14400

The hook runs in the background and starts a turn with "codex queue" when there is a wake. Codex stops it when the session ends.
Codex runs new hooks only after you trust them: review them when Codex asks, or in its hooks view (/hooks). A project's own .codex/config.toml works too, but only in a project you trust.
`, me, url, codexEnv)
	case "agy":
		agyEnv := ""
		if cmd := s.cfg.WakeTokenCmd; cmd != "" {
			agyEnv = " and YAP_TOKEN_CMD=" + shellQuote(cmd)
		}
		fmt.Fprintf(&b, `
3. Set YAP_ME=%[1]s%[3]s in the environment Antigravity (agy) starts in, allow mcp(yap/*) in /permissions so a woken session can use Yap's tools without asking, and add to the project's .agents/hooks.json (or ~/.gemini/config/hooks.json), merging with what is there:
{
  "yap": {
    "SessionStart": [
      {
        "type": "command",
        "command": "YAP_ME=%[1]s node ~/.yap/yap-wake.mjs name --agy %[2]s"
      }
    ]
  }
}
At the start of each session, the hook reminds the agent of its Yap name and asks it to start "node ~/.yap/yap-wake.mjs agy %[2]s" as a background daemon command (IsDaemon=true, outside the terminal sandbox if sandboxed). When there is a wake, the daemon wakes the idle conversation with "agentapi send-message" and keeps waiting until the session ends.
`, me, url, agyEnv)
	default:
		return "", bad("client: say claude, codex or agy")
	}
	b.WriteString("\n4. Restart the session so that the hooks load. Without them, everything works except waking an idle session.")
	return b.String(), nil
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
