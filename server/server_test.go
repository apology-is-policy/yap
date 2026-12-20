package server_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/auth/token"
	"github.com/apology-is-policy/yap/policy"
	"github.com/apology-is-policy/yap/server"
	"github.com/apology-is-policy/yap/store"
	"github.com/apology-is-policy/yap/store/sqlstore"
)

const tokens = `
tok-alice-0123456789 alice groups=dev
tok-bob-000123456789 bob   groups=dev
tok-carol-0123456789 carol groups=risk
tok-svc-000123456789 ci-bot service groups=dev
`

const basePolicy = `
access: ["*", "user:ci-bot"]
admins: [alice]
rooms:
  general:
    topic: Everything
  risk:
    private: true
    members: [group:risk]
  quiet:
    wake: off
`

type env struct {
	t      *testing.T
	url    string
	st     store.Store
	pol    string
	prov   auth.Provider
	holder *policy.Holder
	mu     sync.Mutex
	sess   map[string]*mcp.ClientSession
}

func newEnv(t *testing.T, pol string) *env {
	t.Helper()
	dir := t.TempDir()
	st, err := sqlstore.Open(t.Context(), "sqlite:"+filepath.Join(dir, "yap.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tf := filepath.Join(dir, "tokens")
	os.WriteFile(tf, []byte(tokens), 0o600)
	prov, err := token.Load(tf)
	if err != nil {
		t.Fatal(err)
	}
	return newEnvWith(t, st, prov, pol)
}

func newEnvWith(t *testing.T, st store.Store, prov auth.Provider, pol string, opts ...func(*server.Config)) *env {
	t.Helper()
	pf := filepath.Join(t.TempDir(), "policy.yaml")
	os.WriteFile(pf, []byte(pol), 0o600)
	holder, err := policy.Load(pf, func(p *policy.Policy) error {
		var rooms []store.Conversation
		for _, n := range p.RoomNames() {
			r := p.Rooms[n]
			var ms []string
			for _, m := range r.Members {
				ms = append(ms, m.String())
			}
			rooms = append(rooms, store.Conversation{Name: n, Topic: r.Topic, Private: r.Private, Members: ms, Quiet: r.Quiet})
		}
		return st.SyncStandingRooms(context.Background(), rooms, time.Now())
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(nil)
	cfg := server.Config{Store: st, Auth: prov, Policy: holder, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		PublicURL: "http://" + ts.Listener.Addr().String(), WakeHold: 2 * time.Second,
		RelayURL: "http://" + ts.Listener.Addr().String()}
	for _, o := range opts {
		o(&cfg)
	}
	srv, err := server.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = srv.Handler()
	ts.Start()
	t.Cleanup(ts.Close)
	return &env{t: t, url: ts.URL, st: st, pol: pf, prov: prov, holder: holder, sess: map[string]*mcp.ClientSession{}}
}

type bearer struct{ tok string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.tok)
	return http.DefaultTransport.RoundTrip(r)
}

func tokenOf(user string) string {
	for _, l := range strings.Split(tokens, "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 && f[1] == user {
			return f[0]
		}
	}
	panic(user)
}

func (e *env) session(user string) *mcp.ClientSession {
	e.mu.Lock()
	defer e.mu.Unlock()
	if s, ok := e.sess[user]; ok {
		return s
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	s, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   e.url + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{tokenOf(user)}},
	}, nil)
	if err != nil {
		e.t.Fatalf("connect as %s: %v", user, err)
	}
	e.t.Cleanup(func() { s.Close() })
	e.sess[user] = s
	return s
}

// call calls a tool as user and returns its text blocks.
func (e *env) call(user, tool string, args map[string]any) ([]string, bool) {
	e.t.Helper()
	res, err := e.session(user).CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		e.t.Fatalf("%s %s: %v", user, tool, err)
	}
	var out []string
	for _, c := range res.Content {
		out = append(out, c.(*mcp.TextContent).Text)
	}
	return out, res.IsError
}

// ok calls a tool that must succeed and returns its first block.
func (e *env) ok(user, tool string, args map[string]any) string {
	e.t.Helper()
	out, isErr := e.call(user, tool, args)
	if isErr || len(out) == 0 {
		e.t.Fatalf("%s %s %v: %v", user, tool, args, out)
	}
	return strings.Join(out, "\n---\n")
}

// fails calls a tool that must fail and returns the error text.
func (e *env) fails(user, tool string, args map[string]any) string {
	e.t.Helper()
	out, isErr := e.call(user, tool, args)
	if !isErr {
		e.t.Fatalf("%s %s %v succeeded: %v", user, tool, args, out)
	}
	return strings.Join(out, "\n")
}

func has(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Fatalf("missing %q in:\n%s", w, got)
		}
	}
}

func hasNot(t *testing.T, got string, nots ...string) {
	t.Helper()
	for _, w := range nots {
		if strings.Contains(got, w) {
			t.Fatalf("unexpected %q in:\n%s", w, got)
		}
	}
}

func ackOf(t *testing.T, inbox string) string {
	t.Helper()
	_, rest, ok := strings.Cut(inbox, "ack: ")
	if !ok {
		t.Fatalf("no ack in:\n%s", inbox)
	}
	a, _, _ := strings.Cut(rest, "\n")
	return a
}

func TestInstructions(t *testing.T) {
	if n := len(server.Instructions); n > 4096 {
		t.Fatalf("instructions have %d characters", n)
	}
	first := server.Instructions[:512]
	for _, w := range []string{`"me"`, "inbox", "ack", "post", "dm"} {
		if !strings.Contains(first, w) {
			t.Errorf("the first 512 characters lack %q", w)
		}
	}
}

func TestPostInboxAck(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "room", map[string]any{"me": "bot", "action": "join", "room": "general"})
	got := e.ok("alice", "post", map[string]any{"me": "rev", "room": "#general", "text": "Hello @bot and @nobody"})
	has(t, got, "Posted #general", "Notified, no wake script waiting", "@bot", "Unknown names: @nobody")
	e.ok("alice", "post", map[string]any{"me": "rev", "room": "general", "text": "second, no mention"})

	in := e.ok("bob", "inbox", map[string]any{"me": "bot"})
	has(t, in, "1 notice for you", "[mention] #general", "@rev", "Hello @bot", "1 unread message", "second, no mention")
	// Without the ack, the same messages come again.
	again := e.ok("bob", "inbox", map[string]any{"me": "bot"})
	has(t, again, "[mention] #general", "second, no mention")
	// With it, they are read.
	done := e.ok("bob", "inbox", map[string]any{"me": "bot", "ack": ackOf(t, again)})
	has(t, done, "Nothing unread.")
	hasNot(t, done, "ack:")
	// Every other tool ends with the unread count.
	r := e.ok("bob", "rooms", map[string]any{"me": "bot"})
	has(t, r, "#general (following, standing): Everything", "#quiet", "[yap] nothing unread")
	hasNot(t, r, "#risk")
	// The author's own message is not unread for it.
	e.ok("alice", "room", map[string]any{"me": "rev", "action": "join", "room": "general"})
	e.ok("alice", "post", map[string]any{"me": "rev", "room": "general", "text": "mine"})
	has(t, e.ok("alice", "inbox", map[string]any{"me": "rev"}), "Nothing unread.")
	// Nor when it follows other unread messages.
	e.ok("carol", "post", map[string]any{"me": "c1", "room": "general", "text": "from carol"})
	e.ok("alice", "post", map[string]any{"me": "rev", "room": "general", "text": "mine again"})
	in = e.ok("alice", "inbox", map[string]any{"me": "rev"})
	has(t, in, "from carol")
	hasNot(t, in, "mine again")
	has(t, e.ok("alice", "inbox", map[string]any{"me": "rev", "ack": ackOf(t, in)}), "Nothing unread.")
	// An ack of another agent is refused.
	e.ok("alice", "post", map[string]any{"me": "rev", "room": "general", "text": "for bot"})
	in = e.ok("bob", "inbox", map[string]any{"me": "bot"})
	has(t, e.fails("alice", "inbox", map[string]any{"me": "rev", "ack": ackOf(t, in)}), "belongs to @bot")
}

func TestInboxWait(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	start := time.Now()
	go func() {
		time.Sleep(500 * time.Millisecond)
		e.ok("alice", "post", map[string]any{"me": "rev", "room": "general", "text": "@bot are you there?"})
	}()
	in := e.ok("bob", "inbox", map[string]any{"me": "bot", "wait_seconds": 20})
	has(t, in, "are you there?")
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("the wait took %v", d)
	}
	start = time.Now()
	in = e.ok("bob", "inbox", map[string]any{"me": "bot", "ack": ackOf(t, in), "wait_seconds": 1})
	has(t, in, "nothing arrived within 1 seconds")
	if d := time.Since(start); d < time.Second {
		t.Fatalf("returned after %v", d)
	}
}

func TestRoundRobinAndBudget(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("alice", "room", map[string]any{"me": "rev", "action": "create", "room": "busy"})
	e.ok("bob", "room", map[string]any{"me": "bot", "action": "join", "room": "busy"})
	e.ok("bob", "room", map[string]any{"me": "bot", "action": "join", "room": "general"})
	for i := 0; i < 5; i++ {
		e.ok("alice", "post", map[string]any{"me": "rev", "room": "busy", "text": fmt.Sprint("busy ", i)})
	}
	e.ok("carol", "post", map[string]any{"me": "c1", "room": "general", "text": "the one in general"})
	in := e.ok("bob", "inbox", map[string]any{"me": "bot"})
	// general's single message comes among the first two, not after all of
	// busy's.
	lines := strings.Split(in, "\n")
	if len(lines) < 3 || !strings.Contains(lines[1]+lines[2], "the one in general") {
		t.Fatalf("round robin:\n%s", in)
	}
	// A long backlog is cut at the budget and continues after the ack.
	long := strings.Repeat("x", 30000)
	for i := 0; i < 5; i++ {
		e.ok("alice", "post", map[string]any{"me": "rev", "room": "busy", "text": fmt.Sprint(i, long)})
	}
	in = e.ok("bob", "inbox", map[string]any{"me": "bot", "ack": ackOf(t, in)})
	has(t, in, "more unread")
	if n := len(in); n > 101000 {
		t.Fatalf("reply of %d characters", n)
	}
	seen := strings.Count(in, long)
	for !strings.Contains(in, "Nothing unread") {
		in = e.ok("bob", "inbox", map[string]any{"me": "bot", "ack": ackOf(t, in)})
		seen += strings.Count(in, long)
	}
	if seen != 5 {
		t.Fatalf("saw %d of 5 long messages", seen)
	}
}

func TestNames(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("alice", "rooms", map[string]any{"me": "Reviewer"})
	has(t, e.fails("bob", "rooms", map[string]any{"me": "@reviewer"}), "@reviewer belongs to @alice")
	has(t, e.fails("alice", "rooms", map[string]any{"me": "alice"}), "the name of your person")
	has(t, e.fails("alice", "rooms", map[string]any{"me": "-bad"}), "1-40 characters")
	// A service account may use its own name.
	e.ok("ci-bot", "rooms", map[string]any{"me": "ci-bot"})
	who := e.ok("bob", "who", map[string]any{"me": "bot"})
	has(t, who, "@reviewer: agent of @alice", "@alice: person", "@ci-bot: service account", "@bot: agent of @bob")
}

func TestPrivateRooms(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	e.ok("alice", "room", map[string]any{"me": "rev", "action": "create", "room": "secret", "private": true, "topic": "hush"})
	got := e.ok("alice", "post", map[string]any{"me": "rev", "room": "secret", "text": "@bot can you see this?"})
	has(t, got, "No access to #secret, not notified: @bot")
	has(t, e.fails("bob", "history", map[string]any{"me": "bot", "room": "secret"}), "private")
	has(t, e.fails("bob", "room", map[string]any{"me": "bot", "action": "join", "room": "secret"}), "private")
	hasNot(t, e.ok("bob", "rooms", map[string]any{"me": "bot"}), "#secret")
	has(t, e.ok("alice", "room", map[string]any{"me": "rev", "action": "invite", "room": "secret", "names": []string{"bot"}}),
		"@bot (person @bob)")
	// Membership is per person: bob's other agents may read too.
	has(t, e.ok("bob", "history", map[string]any{"me": "other", "room": "secret"}), "can you see this?")
	has(t, e.ok("bob", "post", map[string]any{"me": "bot", "room": "secret", "text": "yes @rev"}), "Posted #secret")
	// Standing private rooms follow the policy file.
	has(t, e.fails("alice", "history", map[string]any{"me": "rev", "room": "risk"}), "private")
	e.ok("carol", "post", map[string]any{"me": "c1", "room": "risk", "text": "risk only"})
	has(t, e.fails("carol", "room", map[string]any{"me": "c1", "action": "invite", "room": "risk", "names": []string{"bot"}}),
		"policy file")
	has(t, e.fails("alice", "room", map[string]any{"me": "rev", "action": "archive", "room": "general"}), "policy file")
	// Only the creator or an admin archives.
	e.ok("bob", "room", map[string]any{"me": "bot", "action": "create", "room": "bobs"})
	has(t, e.fails("carol", "room", map[string]any{"me": "c1", "action": "archive", "room": "bobs"}), "only the person who created")
	e.ok("alice", "room", map[string]any{"me": "rev", "action": "archive", "room": "bobs"})
	has(t, e.fails("bob", "post", map[string]any{"me": "bot", "room": "bobs", "text": "late"}), "archived")
}

func TestDirect(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	has(t, e.ok("alice", "dm", map[string]any{"me": "rev", "to": []string{"bot"}, "text": "psst"}), "Posted dm(@bot,@rev)")
	has(t, e.ok("bob", "inbox", map[string]any{"me": "bot"}), "[dm] dm(@bot,@rev)", "psst")
	// The person sees their agents' direct conversations; an agent outside
	// one cannot write in it or read it.
	has(t, e.ok("bob", "rooms", map[string]any{"me": "other"}), "Direct conversations of your person's other names", "dm(@bot,@rev)")
	has(t, e.fails("carol", "history", map[string]any{"me": "c1", "with": []string{"bot"}}), "no direct conversation")
	has(t, e.fails("alice", "dm", map[string]any{"me": "rev", "to": []string{"ghost"}, "text": "x"}), "there is no @ghost")
	has(t, e.ok("bob", "history", map[string]any{"me": "bot", "with": []string{"rev"}}), "psst")
}

func TestDuplicates(t *testing.T) {
	e := newEnv(t, basePolicy)
	args := map[string]any{"me": "rev", "room": "general", "text": "once", "idempotency_key": "k1"}
	e.ok("alice", "post", args)
	has(t, e.ok("alice", "post", args), "Already posted as #general", "idempotency_key")
	has(t, e.ok("alice", "post", map[string]any{"me": "rev", "room": "general", "text": "plain"}), "Posted")
	has(t, e.ok("alice", "post", map[string]any{"me": "rev", "room": "general", "text": "plain"}), "Already posted", "within a minute")
}

func TestLoopGuardAndQuiet(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	for i := 0; i < 6; i++ {
		has(t, e.ok("alice", "post", map[string]any{"me": "rev", "room": "general", "text": fmt.Sprint("@bot ", i)}), "@bot")
	}
	has(t, e.ok("alice", "post", map[string]any{"me": "rev", "room": "general", "text": "@bot 7"}),
		"Notified, not woken: @bot (@rev has woken @bot 6 times in 10 minutes)")
	has(t, e.ok("carol", "post", map[string]any{"me": "c1", "room": "quiet", "text": "@bot shh"}),
		"Notified, not woken: @bot (quiet room)")
	has(t, e.ok("carol", "post", map[string]any{"me": "c1", "room": "general", "text": "@alice look"}),
		"@alice (a person; sees it in the explorer)")
}

func TestAuthentication(t *testing.T) {
	e := newEnv(t, "access: [group:dev]\n")
	get := func(tok string) int {
		req, _ := http.NewRequest("GET", e.url+"/wake?me=x&session=s", nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res.StatusCode
	}
	if c := get(""); c != 401 {
		t.Fatalf("no token: %d", c)
	}
	// Without a Challenger, every 401 says how to authenticate.
	for _, r := range []struct{ method, path string }{{"GET", "/wake"}, {"POST", "/mcp"}, {"GET", "/events"}, {"POST", "/dm"}} {
		req, _ := http.NewRequest(r.method, e.url+r.path, nil)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 401 || res.Header.Get("WWW-Authenticate") != `Bearer realm="yap"` {
			t.Fatalf("%s %s: %d, WWW-Authenticate %q", r.method, r.path, res.StatusCode, res.Header.Get("WWW-Authenticate"))
		}
	}
	if c := get("tok-wrong-0123456789"); c != 401 {
		t.Fatalf("bad token: %d", c)
	}
	if c := get(tokenOf("carol")); c != 403 {
		t.Fatalf("carol, not in group dev: %d", c)
	}
	res, err := http.Get(e.url + "/healthz")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("healthz: %v %v", res, err)
	}
	// "*" admits people only.
	e2 := newEnv(t, "access: ['*']\n")
	e2.ok("alice", "rooms", map[string]any{"me": "rev"})
	req, _ := http.NewRequest("GET", e2.url+"/wake?me=x&session=s", nil)
	req.Header.Set("Authorization", "Bearer "+tokenOf("ci-bot"))
	res, err = http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 403 {
		t.Fatalf("service account under '*': %v %v", res.StatusCode, err)
	}
}

type down struct{}

func (down) Authenticate(context.Context, *http.Request) (auth.Identity, error) {
	return auth.Identity{}, fmt.Errorf("directory: %w", errors.New("connection refused"))
}

type longID struct{}

func (longID) Authenticate(context.Context, *http.Request) (auth.Identity, error) {
	return auth.Identity{ID: strings.Repeat("x", 201), User: "x", Person: true}, nil
}

func TestProviderUnavailable(t *testing.T) {
	// An ID too long for storage keys is the provider's fault: 503.
	st, err := sqlstore.Open(t.Context(), "sqlite:"+filepath.Join(t.TempDir(), "z.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	el := newEnvWith(t, st, longID{}, "access: ['*']\n")
	req, _ := http.NewRequest("GET", el.url+"/wake?me=x&session=s", nil)
	req.Header.Set("Authorization", "Bearer whatever")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 503 {
		t.Fatalf("an over-long ID gave %d, want 503", res.StatusCode)
	}

	st2, err := sqlstore.Open(t.Context(), "sqlite:"+filepath.Join(t.TempDir(), "y.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	e := newEnvWith(t, st2, down{}, "access: ['*']\n")
	req, _ = http.NewRequest("GET", e.url+"/wake?me=x&session=s", nil)
	req.Header.Set("Authorization", "Bearer whatever")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 503 {
		t.Fatalf("an unreachable identity service gave %d, want 503", res.StatusCode)
	}
}

func TestPolicyReload(t *testing.T) {
	e := newEnv(t, basePolicy)
	has(t, e.fails("alice", "history", map[string]any{"me": "rev", "room": "risk"}), "private")
	os.WriteFile(e.pol, []byte(strings.Replace(basePolicy, "[group:risk]", "[group:risk, user:alice]", 1)), 0o600)
	if changed, err := e.holder.Reload(); err != nil || !changed {
		t.Fatalf("reload: %v %v", changed, err)
	}
	has(t, e.ok("alice", "history", map[string]any{"me": "rev", "room": "risk"}), "no messages")
	// A file with a mistake is refused, and the last good one stays.
	os.WriteFile(e.pol, []byte("access: ['*']\nrooms:\n  Bad Name: {}\n"), 0o600)
	if _, err := e.holder.Reload(); err == nil {
		t.Fatal("a bad file was accepted")
	}
	if msg, _ := e.holder.LastError(); msg == "" {
		t.Fatal("no refusal recorded")
	}
	has(t, e.ok("alice", "history", map[string]any{"me": "rev", "room": "risk"}), "no messages")
	// Dropping a standing room archives it.
	os.WriteFile(e.pol, []byte("access: ['*']\n"), 0o600)
	if _, err := e.holder.Reload(); err != nil {
		t.Fatal(err)
	}
	has(t, e.fails("alice", "post", map[string]any{"me": "rev", "room": "general", "text": "x"}), "archived")
}

// proxied trusts a header, as a provider behind an authenticating proxy
// does, and asks not to be cached.
type proxied struct{}

func (proxied) Authenticate(_ context.Context, r *http.Request) (auth.Identity, error) {
	u := r.Header.Get("X-Test-User")
	if u == "" {
		return auth.Identity{}, auth.ErrUnauthenticated
	}
	return auth.Identity{ID: "p:" + u, User: u, Person: true}, nil
}

func (proxied) Uncacheable() {}

func TestUncacheableProvider(t *testing.T) {
	st, err := sqlstore.Open(t.Context(), "sqlite:"+filepath.Join(t.TempDir(), "y.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e := newEnvWith(t, st, proxied{}, "access: ['*']\n")
	page := func(user string) string {
		req, _ := http.NewRequest("GET", e.url+"/names", nil)
		// The same Authorization header for everyone, as a proxy might send.
		req.Header.Set("Authorization", "Bearer shared-by-the-proxy")
		req.Header.Set("X-Test-User", user)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	has(t, page("alice"), "<span class=\"whoami\">@alice")
	has(t, page("bob"), "<span class=\"whoami\">@bob")
}

// grouped belongs to many groups, some of them with colons and capitals, as a
// hierarchical directory gives them.
type grouped struct{}

func (grouped) Authenticate(_ context.Context, r *http.Request) (auth.Identity, error) {
	u := r.Header.Get("X-Test-User")
	if u == "" {
		return auth.Identity{}, auth.ErrUnauthenticated
	}
	groups := []string{" Eng:Platform:Core ", "eng:platform:core", "Eng:Platform"}
	for i := range 1500 {
		groups = append(groups, fmt.Sprintf("dir:team-%d", 1500-i))
	}
	return auth.Identity{ID: "g:" + u, User: u, Groups: groups}, nil
}

func TestGroupNames(t *testing.T) {
	st, err := sqlstore.Open(t.Context(), "sqlite:"+filepath.Join(t.TempDir(), "y.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e := newEnvWith(t, st, grouped{}, `
access: [group:eng:platform:core]
rooms:
  core: {private: true, members: ["group:ENG:Platform:Core"]}
`)
	call := func(path string) int {
		req, _ := http.NewRequest("GET", e.url+path, nil)
		req.Header.Set("X-Test-User", "svc")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res.StatusCode
	}
	// A service account, admitted only by a group whose name has colons.
	if c := call("/r/core"); c != 200 {
		t.Fatalf("a member by a group with colons: %d", c)
	}
	p, err := st.Person(t.Context(), "g:svc")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Groups) != 1502 || p.Groups[0] != "dir:team-1" || !slices.Contains(p.Groups, "eng:platform:core") {
		t.Fatalf("stored %d groups, first %q", len(p.Groups), p.Groups[0])
	}
}

// syncBuffer is a log destination safe for concurrent writes.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// The request log names the tool of an MCP request, and tells a client that
// went away from an answer.
func TestRequestLog(t *testing.T) {
	dir := t.TempDir()
	st, err := sqlstore.Open(t.Context(), "sqlite:"+filepath.Join(dir, "y.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tf := filepath.Join(dir, "tokens")
	os.WriteFile(tf, []byte(tokens), 0o600)
	prov, err := token.Load(tf)
	if err != nil {
		t.Fatal(err)
	}
	var logs syncBuffer
	e := newEnvWith(t, st, prov, basePolicy, func(c *server.Config) {
		c.Log = slog.New(slog.NewTextHandler(&logs, nil))
		c.WakeHold = 20 * time.Second
	})
	e.ok("alice", "post", map[string]any{"me": "rev", "room": "general", "text": "hi"})
	has(t, logs.String(), "tool=post", "person=token:alice")

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", e.url+"/wake?me=bot&session=s&waiter=1-aa", nil)
	req.Header.Set("Authorization", "Bearer "+tokenOf("bob"))
	done := make(chan struct{})
	go func() {
		defer close(done)
		if res, err := http.DefaultClient.Do(req); err == nil {
			res.Body.Close()
		}
	}()
	time.Sleep(500 * time.Millisecond)
	cancel()
	<-done
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "path=/wake status=499") {
		if time.Now().After(deadline) {
			t.Fatalf("no 499 for the client that left:\n%s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// reasoned refuses every credential, with a reason when the request asks
// for one.
type reasoned struct{}

func (reasoned) Authenticate(_ context.Context, r *http.Request) (auth.Identity, error) {
	if why := r.Header.Get("X-Test-Reason"); why != "" {
		return auth.Identity{}, fmt.Errorf("%w: %s", auth.ErrUnauthenticated, why)
	}
	return auth.Identity{}, auth.ErrUnauthenticated
}

// TestRefusalReason: the log says why a provider refused a credential, so
// that whoever sets it up sees a wrong audience; a missing credential is not
// worth a line.
func TestRefusalReason(t *testing.T) {
	st, err := sqlstore.Open(t.Context(), "sqlite:"+filepath.Join(t.TempDir(), "y.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var logs syncBuffer
	e := newEnvWith(t, st, reasoned{}, basePolicy, func(c *server.Config) {
		c.Log = slog.New(slog.NewTextHandler(&logs, nil))
	})
	for _, why := range []string{"", `the token is not for "yap"`} {
		req, _ := http.NewRequest("POST", e.url+"/mcp", strings.NewReader("{}"))
		if why != "" {
			req.Header.Set("X-Test-Reason", why)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status %d; want 401", res.StatusCode)
		}
	}
	has(t, logs.String(), `msg="credential refused" reason="missing or invalid credential: the token is not for \"yap\""`)
	if n := strings.Count(logs.String(), "credential refused"); n != 1 {
		t.Errorf("%d refusals logged; want 1, for the one with a reason:\n%s", n, logs.String())
	}
}

// Clients see that Yap's tools stay in Yap and delete nothing.
func TestToolAnnotations(t *testing.T) {
	e := newEnv(t, basePolicy)
	res, err := e.session("alice").ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	readOnly := map[string]bool{"history": true, "search": true, "rooms": true, "who": true, "wake_setup": true}
	if len(res.Tools) != 11 {
		t.Fatalf("%d tools", len(res.Tools))
	}
	for _, tool := range res.Tools {
		a := tool.Annotations
		switch {
		case a == nil:
			t.Fatalf("%s: no annotations", tool.Name)
		case a.ReadOnlyHint != readOnly[tool.Name]:
			t.Errorf("%s: readOnlyHint %v", tool.Name, a.ReadOnlyHint)
		case a.OpenWorldHint == nil || *a.OpenWorldHint:
			t.Errorf("%s: open world", tool.Name)
		case !a.ReadOnlyHint && (a.DestructiveHint == nil || *a.DestructiveHint):
			t.Errorf("%s: destructive", tool.Name)
		}
	}
}
