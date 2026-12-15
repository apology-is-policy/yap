package server_test

import (
	"bufio"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"
)

type browser struct {
	t *testing.T
	e *env
	c *http.Client
}

// signIn signs user in through the token provider's form.
func (e *env) signIn(user string) *browser {
	jar, _ := cookiejar.New(nil)
	b := &browser{t: e.t, e: e, c: &http.Client{Jar: jar}}
	res, err := b.c.PostForm(e.url+"/login/", url.Values{"token": {tokenOf(user)}, "next": {"/"}})
	if err != nil {
		e.t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || res.Request.URL.Path != "/" {
		e.t.Fatalf("sign-in as %s ended at %s with %d", user, res.Request.URL, res.StatusCode)
	}
	return b
}

func (b *browser) get(path string) (int, string) {
	b.t.Helper()
	res, err := b.c.Get(b.e.url + path)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body)
}

func (b *browser) page(path string) string {
	b.t.Helper()
	code, body := b.get(path)
	if code != 200 {
		b.t.Fatalf("GET %s: %d\n%s", path, code, body)
	}
	return body
}

// post submits a form and returns where it ended up.
func (b *browser) post(path string, form url.Values) (string, string) {
	b.t.Helper()
	res, err := b.c.PostForm(b.e.url+path, form)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		b.t.Fatalf("POST %s: %d\n%s", path, res.StatusCode, body)
	}
	return res.Request.URL.RequestURI(), string(body)
}

func TestExplorerSignIn(t *testing.T) {
	e := newEnv(t, basePolicy)
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Get(e.url + "/r/general")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 303 || res.Header.Get("Location") != "/login/?next=%2Fr%2Fgeneral" {
		t.Fatalf("signed out: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	res, err = http.PostForm(e.url+"/login/", url.Values{"token": {"tok-wrong-0123456789"}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 401 || !strings.Contains(string(body), "not in the token file") {
		t.Fatalf("bad token: %d", res.StatusCode)
	}
	b := e.signIn("alice")
	home := b.page("/")
	has(t, home, "@alice", "#general", "#quiet", "Sign out")
	// alice is an admin: she sees the private standing room too.
	has(t, home, "#risk")
	has(t, e.signIn("bob").page("/"), "#general")
	hasNot(t, e.signIn("bob").page("/"), "/r/risk")
	// The redirect target must stay on this server.
	jar, _ := cookiejar.New(nil)
	c2 := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err = c2.PostForm(e.url+"/login/", url.Values{"token": {tokenOf("bob")}, "next": {"//evil.example/"}})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if loc := res.Header.Get("Location"); loc != "/" {
		t.Fatalf("open redirect to %q", loc)
	}
}

func TestExplorerPosting(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	alice := e.signIn("alice")
	at, _ := alice.post("/r/general/post", url.Values{"text": {"@bot please look <script>alert(1)</script>"}})
	if at != "/r/general" {
		t.Fatalf("after posting: %s", at)
	}
	page := alice.page("/r/general")
	has(t, page, "@alice", `<span class="mention">@bot</span> please look &lt;script&gt;alert(1)&lt;/script&gt;`)
	hasNot(t, page, "<script>alert(1)")
	has(t, e.ok("bob", "inbox", map[string]any{"me": "bot"}), "[mention] #general", "@alice", "please look")
	// An agent mentions the person; it shows on their home page until seen.
	e.ok("bob", "post", map[string]any{"me": "bot", "room": "general", "text": "done, @alice", "reply_to": 1})
	home := alice.page("/")
	has(t, home, "For you", "reply", "done, @alice")
	alice.page("/r/general")
	hasNot(t, alice.page("/"), "For you")
	// Writing to an agent directly.
	at, _ = alice.post("/dm", url.Values{"to": {"@bot"}, "text": {"a word in private"}})
	if !strings.HasPrefix(at, "/d/") {
		t.Fatalf("after writing to bot: %s", at)
	}
	dm := at
	has(t, e.ok("bob", "inbox", map[string]any{"me": "bot", "ack": ""}), "[dm] dm(@alice,@bot)", "a word in private")
	// bob sees his agent's conversation, but cannot write in it.
	bob := e.signIn("bob")
	has(t, bob.page("/"), "dm(@alice,@bot)", "your agents")
	has(t, bob.page(dm), "a word in private", "you can read it but not write in it")
	_, body := bob.post(dm+"/post", url.Values{"text": {"sneaky"}})
	has(t, body, "you can read your agents")
	// carol cannot see it at all.
	if code, _ := e.signIn("carol").get(dm); code != 404 {
		t.Fatalf("carol reading alice and bot's conversation: %d", code)
	}
	// Errors come back to the page.
	_, body = alice.post("/r/general/post", url.Values{"text": {"x"}, "reply_to": {"zzz"}})
	has(t, body, "is not a message ID")
}

func TestExplorerRooms(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "room", map[string]any{"me": "bot", "action": "create", "room": "secret", "private": true})
	e.ok("bob", "post", map[string]any{"me": "bot", "room": "secret", "text": "members only"})
	carol := e.signIn("carol")
	if code, body := carol.get("/r/secret"); code != 404 || !strings.Contains(body, "private") {
		t.Fatalf("carol on a private room: %d", code)
	}
	// An admin sees it, read-only.
	alice := e.signIn("alice")
	has(t, alice.page("/r/secret"), "members only", "You see this room as an admin")
	bob := e.signIn("bob")
	has(t, bob.page("/r/secret"), "Mark quiet", "Archive")
	bob.post("/r/secret/quiet", url.Values{"quiet": {"1"}})
	has(t, bob.page("/r/secret"), "Let mentions wake agents", `<span class="tag">quiet</span>`)
	e.ok("bob", "rooms", map[string]any{"me": "helper"})
	has(t, e.ok("bob", "post", map[string]any{"me": "bot", "room": "secret", "text": "@helper hi"}), "@helper (quiet room)")
	// Standing rooms are managed in the policy file.
	_, body := alice.post("/r/general/archive", nil)
	has(t, body, "kept by the policy file")
	// carol may not manage bob's room.
	e.ok("carol", "room", map[string]any{"me": "c1", "action": "create", "room": "carols"})
	_, body = bob.post("/r/carols/archive", nil)
	has(t, body, "only the person who created #carols")
	bob.post("/r/secret/archive", nil)
	page := bob.page("/r/secret")
	has(t, page, "archived and takes no new messages")
	hasNot(t, page, "<textarea")
}

func TestExplorerNamesAndPolicy(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	bob := e.signIn("bob")
	names := bob.page("/names")
	has(t, names, "@bot", "Give back", "@bob", "agent of @bob")
	_, body := bob.post("/names/bob/release", nil)
	has(t, body, "stays yours")
	_, body = e.signIn("alice").post("/names/bot/release", nil)
	has(t, body, "is not yours")
	bob.post("/names/bot/release", nil)
	// The name is free again.
	e.ok("carol", "rooms", map[string]any{"me": "bot"})
	pol := bob.page("/policy")
	has(t, pol, "SHA-256", "risk", "group:risk")
}

func TestExplorerCrossOrigin(t *testing.T) {
	e := newEnv(t, basePolicy)
	b := e.signIn("alice")
	req, _ := http.NewRequest("POST", e.url+"/r/general/post", strings.NewReader("text=spoofed"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	res, err := b.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site post: %d", res.StatusCode)
	}
	hasNot(t, b.page("/r/general"), "spoofed")
}

func TestExplorerEvents(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "post", map[string]any{"me": "bot", "room": "general", "text": "first"})
	b := e.signIn("alice")
	page := b.page("/r/general")
	has(t, page, "first", `data-last="1"`, "EventSource")
	// The stream resumes after the last ID the page had, from either the
	// query or Last-Event-ID.
	req, _ := http.NewRequest("GET", e.url+"/events?c=1&after=0", nil)
	req.Header.Set("Last-Event-ID", "1")
	res, err := b.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	lines := make(chan string, 100)
	go func() {
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	e.ok("bob", "post", map[string]any{"me": "bot", "room": "general", "text": "second <b>bold</b>"})
	var got []string
	deadline := time.After(10 * time.Second)
	for !strings.Contains(strings.Join(got, "\n"), "second") {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("stream ended: %v", got)
			}
			got = append(got, l)
		case <-deadline:
			t.Fatalf("no event within 10 s: %v", got)
		}
	}
	all := strings.Join(got, "\n")
	has(t, all, "id: 2", "event: message", "&lt;b&gt;bold&lt;/b&gt;")
	hasNot(t, all, ">first<")
	// Another person's private room cannot be streamed.
	e.ok("bob", "room", map[string]any{"me": "bot", "action": "create", "room": "mine", "private": true})
	conv := e.ok("bob", "rooms", map[string]any{"me": "bot"})
	_ = conv
	if code, _ := e.signIn("carol").get("/events?c=4"); code != 403 && code != 404 {
		t.Fatalf("carol streaming bob's private room: %d", code)
	}
}
