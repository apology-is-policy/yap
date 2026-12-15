package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/apology-is-policy/yap/auth/token"
	"github.com/apology-is-policy/yap/server"
	"github.com/apology-is-policy/yap/store"
	"github.com/apology-is-policy/yap/store/sqlstore"
)

type wakeResult struct {
	code int
	body string
	err  error
}

// wake asks /wake as user and returns the answer.
func (e *env) wake(user, me, session, waiter string) wakeResult {
	req, _ := http.NewRequest("GET", e.url+"/wake?me="+me+"&session="+session+"&waiter="+waiter, nil)
	req.Header.Set("Authorization", "Bearer "+tokenOf(user))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return wakeResult{err: err}
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return wakeResult{code: res.StatusCode, body: string(b)}
}

func (e *env) wakeAsync(user, me, session, waiter string) <-chan wakeResult {
	ch := make(chan wakeResult, 1)
	go func() { ch <- e.wake(user, me, session, waiter) }()
	return ch
}

func await(t *testing.T, ch <-chan wakeResult, within time.Duration) wakeResult {
	t.Helper()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatal(r.err)
		}
		return r
	case <-time.After(within):
		t.Fatalf("no answer from /wake within %v", within)
	}
	return wakeResult{}
}

func TestWakeEndpoint(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	// Nothing happens: 204 after the hold (2 s in tests).
	if r := e.wake("bob", "bot", "s1", "1000-aa"); r.code != 204 {
		t.Fatalf("idle wake: %d %q", r.code, r.body)
	}
	w := e.wakeAsync("bob", "bot", "s1", "1001-aa")
	time.Sleep(300 * time.Millisecond)
	got := e.ok("alice", "post", map[string]any{"me": "rev", "room": "general", "text": "@bot the secret word is plinth"})
	has(t, got, "Waking: @bot")
	r := await(t, w, 5*time.Second)
	if r.code != 200 {
		t.Fatalf("wake: %d %q", r.code, r.body)
	}
	has(t, r.body, "Yap: @rev mentioned you in #general. Call the yap inbox tool with me bot.")
	hasNot(t, r.body, "plinth")
	// At most once: the next waiter gets nothing, but the inbox still has it.
	if r := e.wake("bob", "bot", "s1", "1002-aa"); r.code != 204 {
		t.Fatalf("second waiter: %d %q", r.code, r.body)
	}
	has(t, e.ok("bob", "inbox", map[string]any{"me": "bot"}), "[mention]", "plinth")

	// A newer waiter for the same session takes over at once.
	old := e.wakeAsync("bob", "bot", "s1", "2000-aa")
	time.Sleep(300 * time.Millisecond)
	newer := e.wakeAsync("bob", "bot", "s1", "3000-aa")
	if r := await(t, old, 1500*time.Millisecond); r.code != 409 {
		t.Fatalf("older waiter: %d %q", r.code, r.body)
	}
	if r := await(t, newer, 5*time.Second); r.code != 204 {
		t.Fatalf("newer waiter: %d", r.code)
	}
	// The older waiter coming back is turned away.
	if r := e.wake("bob", "bot", "s1", "2000-aa"); r.code != 409 {
		t.Fatalf("older waiter again: %d", r.code)
	}
	// Several notices make one wake, naming the latest.
	e.ok("alice", "post", map[string]any{"me": "rev", "room": "general", "text": "@bot one"})
	e.ok("carol", "dm", map[string]any{"me": "c1", "to": []string{"bot"}, "text": "two"})
	r = e.wake("bob", "bot", "s2", "100-bb")
	has(t, r.body, "2 notices for you; the latest: @c1 wrote to you in dm(@bot,@c1)")
	// Another person cannot wait for bob's agent.
	if r := e.wake("alice", "bot", "s3", "1-cc"); r.code != 400 || !strings.Contains(r.body, "belongs to @bob") {
		t.Fatalf("alice waiting as bot: %d %q", r.code, r.body)
	}
}

// silent hides its store's notifier, as a store without one would.
type silent struct{ store.Store }

func (silent) Events() store.Notifier { return nil }

// Without a notifier, waiting requests look again every second.
func TestWakeWithoutNotifier(t *testing.T) {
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
	e := newEnvWith(t, silent{st}, prov, basePolicy, func(c *server.Config) { c.WakeHold = 20 * time.Second })
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	w := e.wakeAsync("bob", "bot", "s1", "1001-aa")
	time.Sleep(300 * time.Millisecond)
	e.ok("alice", "post", map[string]any{"me": "rev", "room": "general", "text": "@bot hello"})
	start := time.Now()
	if r := await(t, w, 5*time.Second); r.code != 200 {
		t.Fatalf("wake: %d %q", r.code, r.body)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("the wake took %v", d)
	}
}

func TestWakeSetup(t *testing.T) {
	e := newEnv(t, basePolicy)
	c := e.ok("bob", "wake_setup", map[string]any{"me": "bot", "client": "claude"})
	has(t, c, `"YAP_ME": "bot"`, `"asyncRewake": true`, `"timeout": 14400`, "exec node ~/.yap/yap-wake.mjs claude "+e.url, "SHA-256",
		`"permissions": { "allow": ["mcp__yap"] }`)
	x := e.ok("bob", "wake_setup", map[string]any{"me": "bot", "client": "codex"})
	has(t, x, "[[hooks.Stop.hooks]]", "async = true", "node ~/.yap/yap-wake.mjs codex "+e.url,
		"[mcp_servers.yap]", `default_tools_approval_mode = "approve"`, "/hooks")
	has(t, e.fails("bob", "wake_setup", map[string]any{"me": "bot", "client": "vim"}), "claude or codex")
	has(t, c, "Set YAP_TOKEN_CMD to a command")
	res, err := http.Get(e.url + "/yap-wake.mjs")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	src, _ := os.ReadFile("yap-wake.mjs")
	if !bytes.Equal(body, src) || res.Header.Get("X-Content-SHA256") == "" {
		t.Fatal("served script differs from yap-wake.mjs")
	}
}

// The operator can name the command that prints a token; wake_setup passes
// it on, quoted for JSON and for the shell.
func TestWakeSetupTokenCommand(t *testing.T) {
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
	const cmd = `idtool token --for 'yap "main"' && true`
	e := newEnvWith(t, st, prov, basePolicy, func(c *server.Config) { c.WakeTokenCmd = cmd })

	c := e.ok("bob", "wake_setup", map[string]any{"me": "bot", "client": "claude"})
	has(t, c, "running `"+cmd+"`")
	hasNot(t, c, "Set YAP_TOKEN_CMD to a command")
	start := strings.Index(c, "\n{\n")
	end := strings.Index(c, "\n}\n")
	if start < 0 || end < start {
		t.Fatalf("no settings block in:\n%s", c)
	}
	var settings struct{ Env map[string]string }
	if err := json.Unmarshal([]byte(c[start:end+2]), &settings); err != nil {
		t.Fatalf("settings block: %v\n%s", err, c[start:end+2])
	}
	if settings.Env["YAP_TOKEN_CMD"] != cmd || settings.Env["YAP_ME"] != "bot" {
		t.Fatalf("env %q", settings.Env)
	}

	x := e.ok("bob", "wake_setup", map[string]any{"me": "bot", "client": "codex"})
	_, quoted, ok := strings.Cut(x, "YAP_TOKEN_CMD=")
	if !ok {
		t.Fatalf("no YAP_TOKEN_CMD in:\n%s", x)
	}
	quoted, _, _ = strings.Cut(quoted, " in the environment")
	if runtime.GOOS != "windows" {
		out, err := exec.Command("sh", "-c", "printf %s "+quoted).Output()
		if err != nil || string(out) != cmd {
			t.Fatalf("the shell reads %s as %q (%v)", quoted, out, err)
		}
	}
}

func node(t *testing.T) string {
	n, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	return n
}

// script starts yap-wake.mjs with the given arguments, environment and
// stdin.
func script(t *testing.T, env []string, stdin string, args ...string) (*exec.Cmd, *bytes.Buffer, *bytes.Buffer) {
	cmd := exec.Command(node(t), append([]string{"yap-wake.mjs"}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd, &out, &errb
}

func exitCode(t *testing.T, cmd *exec.Cmd, within time.Duration) int {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return 0
	case <-time.After(within):
		t.Fatalf("the script did not exit within %v", within)
	}
	return -1
}

func TestWakeScriptClaude(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	cmd, _, stderr := script(t, []string{"YAP_ME=bot", "YAP_TOKEN=" + tokenOf("bob"), "YAP_TOKEN_CMD="},
		`{"session_id":"claude-session-1"}`, "claude", e.url+"/")
	time.Sleep(time.Second)
	e.ok("alice", "post", map[string]any{"me": "rev", "room": "general", "text": "@bot wake up"})
	if code := exitCode(t, cmd, 10*time.Second); code != 2 {
		t.Fatalf("exit code %d, stderr %q", code, stderr)
	}
	has(t, stderr.String(), "Yap: @rev mentioned you in #general. Call the yap inbox tool with me bot.")
}

func TestWakeScriptCodex(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake codex is a shell script")
	}
	e := newEnv(t, basePolicy)
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	bin := t.TempDir()
	record := filepath.Join(bin, "calls")
	os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done >> "+record+"\necho --- >> "+record+"\n"), 0o755)
	tokcmd := filepath.Join(bin, "print-token")
	// Like the token tools of identity systems, it prints no newline.
	os.WriteFile(tokcmd, []byte("#!/bin/sh\nprintf %s "+tokenOf("bob")+"\n"), 0o755)
	_, _, stderr := script(t, []string{"YAP_ME=bot", "YAP_TOKEN_CMD=" + tokcmd, "PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")},
		`{"session_id":"thread-42","hook_event_name":"Stop"}`, "codex", e.url)
	time.Sleep(time.Second)
	e.ok("alice", "post", map[string]any{"me": "rev", "room": "general", "text": "@bot one"})
	waitFile := func(n int) string {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			b, _ := os.ReadFile(record)
			if strings.Count(string(b), "---") >= n {
				return string(b)
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("codex queue was called fewer than %d times; stderr %q", n, stderr)
		return ""
	}
	got := waitFile(1)
	has(t, got, "queue\n--thread\nthread-42\n--message\nYap: @rev mentioned you in #general. Call the yap inbox tool with me bot.\n---")
	// It keeps waiting after a wake.
	e.ok("carol", "post", map[string]any{"me": "c1", "room": "general", "text": "@bot two"})
	has(t, waitFile(2), "@c1 mentioned you")
}

func TestWakeScriptQuietExits(t *testing.T) {
	node(t)
	// Without YAP_ME it does nothing.
	cmd, _, _ := script(t, []string{"YAP_ME="}, `{"session_id":"x"}`, "claude", "http://127.0.0.1:1")
	if code := exitCode(t, cmd, 5*time.Second); code != 0 {
		t.Fatalf("exit %d", code)
	}
	cmd, out, _ := script(t, []string{"YAP_ME=@Bot"}, "", "name")
	if code := exitCode(t, cmd, 5*time.Second); code != 0 {
		t.Fatalf("exit %d", code)
	}
	has(t, out.String(), "Your Yap name is bot.")
	// A newer waiter for the session makes it stop.
	e := newEnv(t, basePolicy)
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	cmd, _, stderr := script(t, []string{"YAP_ME=bot", "YAP_TOKEN=" + tokenOf("bob"), "YAP_TOKEN_CMD="}, `{"session_id":"s9"}`, "claude", e.url)
	time.Sleep(time.Second)
	newer := e.wakeAsync("bob", "bot", "s9", "99999999999999-ff")
	if code := exitCode(t, cmd, 10*time.Second); code != 0 {
		t.Fatalf("superseded script exited %d; stderr %q", code, stderr)
	}
	await(t, newer, 5*time.Second)
	_ = context.Background
}

// TestWakeHint: an inbox reply asks the agent to offer waking while no wake
// script has waited for its name in the last 30 days, and the instructions
// say to ask the person first.
func TestWakeHint(t *testing.T) {
	e := newEnv(t, basePolicy)
	const hint = "Waking is not set up for @rev"
	if got := e.ok("alice", "inbox", map[string]any{"me": "rev"}); !strings.Contains(got, hint) {
		t.Fatalf("no hint without a wake script:\n%s", got)
	}
	now := time.Now()
	if _, err := e.st.RegisterWaiter(t.Context(), "rev", "old", "1-aa", now.Add(-31*24*time.Hour).UnixMilli(), now.Add(-31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := e.ok("alice", "inbox", map[string]any{"me": "rev"}); !strings.Contains(got, hint) {
		t.Errorf("no hint with a wake script last seen 31 days ago:\n%s", got)
	}
	if _, err := e.st.RegisterWaiter(t.Context(), "rev", "s1", "2-bb", now.Add(-29*24*time.Hour).UnixMilli(), now.Add(-29*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := e.ok("alice", "inbox", map[string]any{"me": "rev"}); strings.Contains(got, "Waking") {
		t.Errorf("a hint with a wake script seen 29 days ago:\n%s", got)
	}
	if got := e.ok("bob", "inbox", map[string]any{"me": "scout"}); !strings.Contains(got, "Waking is not set up for @scout") {
		t.Errorf("no hint for another name:\n%s", got)
	}
	for _, w := range []string{"ask your person once", "call wake_setup", "don't ask again", "/hooks", "restarted"} {
		if !strings.Contains(server.Instructions, w) {
			t.Errorf("the instructions lack %q", w)
		}
	}
}
