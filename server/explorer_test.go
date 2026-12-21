package server_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apology-is-policy/yap/store"
)

type browser struct {
	t *testing.T
	e *env
	c *http.Client
}

// signIn signs user in through the token provider's form.
func (e *env) signIn(user string) *browser {
	jar, _ := cookiejar.New(nil)
	b := &browser{t: e.t, e: e, c: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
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
	has(t, page, "first", `data-last="1"`, `data-stream="/events?c=1&amp;after=1"`)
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
	mine := attr(t, e.signIn("bob").page("/r/mine"), `id="msgs" data-conv`)
	if code, body := e.signIn("carol").get("/events?c=" + mine); code != 404 || !strings.Contains(body, "not yours to see") {
		t.Fatalf("carol streaming bob's private room %s: %d %s", mine, code, body)
	}
}

// attr returns the first value of an attribute in a page.
func attr(t *testing.T, page, name string) string {
	t.Helper()
	m := regexp.MustCompile(name + `="([^"]*)"`).FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no %s in:\n%s", name, page)
	}
	return m[1]
}

// stream opens an event stream and returns its lines.
func stream(t *testing.T, b *browser, path string) <-chan string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", b.e.url+path, nil)
	res, err := b.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 {
		t.Fatalf("GET %s: %d", path, res.StatusCode)
	}
	lines := make(chan string, 1000)
	go func() {
		defer res.Body.Close()
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	return lines
}

// awaitLine reads lines until one equals want, and returns those before it.
func awaitLine(t *testing.T, lines <-chan string, want string) []string {
	t.Helper()
	var got []string
	deadline := time.After(10 * time.Second)
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("stream ended before %q: %v", want, got)
			}
			if l == want {
				return got
			}
			got = append(got, l)
		case <-deadline:
			t.Fatalf("no %q within 10 s: %v", want, got)
		}
	}
}

// TestExplorerAssets: the stylesheet and script are served to anyone,
// kept for a year when asked for by version, and pages run no inline script.
func TestExplorerAssets(t *testing.T) {
	e := newEnv(t, basePolicy)
	b := e.signIn("alice")
	res, err := b.c.Get(e.url + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	csp := res.Header.Get("Content-Security-Policy")
	has(t, csp, "default-src 'self'", "frame-ancestors 'none'", "form-action 'self'")
	hasNot(t, csp, "unsafe-inline")
	hasNot(t, string(body), "<script>", "style=")
	v := regexp.MustCompile(`/assets/explorer\.css\?v=([0-9a-f]+)`).FindStringSubmatch(string(body))
	if v == nil {
		t.Fatalf("no versioned stylesheet in:\n%s", body)
	}
	for _, a := range []struct{ path, ctype, start string }{
		{"explorer.css", "text/css", "/*"},
		{"explorer.js", "text/javascript", "//"},
	} {
		res, err := http.Get(e.url + "/assets/" + a.path + "?v=" + v[1])
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), a.ctype) ||
			!strings.HasPrefix(string(got), a.start) || !strings.Contains(res.Header.Get("Cache-Control"), "immutable") ||
			res.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: %d %q %q %q", a.path, res.StatusCode, res.Header.Get("Content-Type"), res.Header.Get("Cache-Control"), got[:min(len(got), 20)])
		}
	}
	res, err = http.Get(e.url + "/assets/explorer.js?v=old")
	if err != nil {
		t.Fatal(err)
	}
	js, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if cc := res.Header.Get("Cache-Control"); cc != "public, max-age=300" {
		t.Errorf("an old version is kept: %q", cc)
	}
	has(t, string(js), "new EventSource(", "/older?c=", "X-Yap-Fetch")
	for _, p := range []string{"/assets/nothing.css", "/assets/explorer.html", "/assets/", "/assets/explorer"} {
		res, err := http.Get(e.url + p)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 404 {
			t.Errorf("GET %s: %d", p, res.StatusCode)
		}
	}
}

// TestExplorerSide: every page lists the conversations the viewer may see,
// marks the open one, and counts mentions of the viewer until they look.
func TestExplorerSide(t *testing.T) {
	e := newEnv(t, basePolicy)
	// A name is known once its person has signed in.
	alice := e.signIn("alice")
	e.ok("bob", "post", map[string]any{"me": "bot", "room": "general", "text": "@alice have a look"})
	names := alice.page("/names")
	has(t, names, `href="/r/general"`, `title="Everything"`, `<span class="at" title="Mentions of you">@1</span>`,
		`href="/r/risk"`, `<span class="mk">private</span>`, `<span class="mk">quiet</span>`, `class="sh">Direct`,
		`active <time datetime="`)
	// Times carry their instant, for the script to show in the viewer's zone.
	has(t, alice.page("/"), `<time class="t" datetime="`)
	// Posting returns to the room, and opening it marks the mention seen,
	// so the room's own page does not count it.
	_, gen := alice.post("/r/general/post", url.Values{"text": {"looking"}})
	has(t, gen, `class="item on" href="/r/general"`, `aria-current="page"`, `<article class="msg me"`,
		`<span class="mention me">@alice</span>`, "agent of @bob", `<article class="msg person"`)
	hasNot(t, gen, `title="Mentions of you"`)
	hasNot(t, alice.page("/names"), `title="Mentions of you"`)
	hasNot(t, e.signIn("bob").page("/policy"), `href="/r/risk"`)
	has(t, e.signIn("carol").page("/policy"), `href="/r/risk"`)
}

// TestExplorerOlder: a room page starts with the newest 100 messages, and
// /older returns earlier ones as HTML, 50 at a time, saying whether there
// are more.
func TestExplorerOlder(t *testing.T) {
	e := newEnv(t, basePolicy)
	for i := range 160 {
		e.ok("bob", "post", map[string]any{"me": "bot", "room": "general", "text": fmt.Sprintf("n%d", i)})
	}
	alice := e.signIn("alice")
	page := alice.page("/r/general")
	has(t, page, ">n159<", ">n60<")
	hasNot(t, page, ">n59<")
	conv, before := attr(t, page, `id="msgs" data-conv`), attr(t, page, "data-older")
	older := func(b *browser, q string) (int, string, string) {
		res, err := b.c.Get(e.url + "/older?" + q)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, res.Header.Get("X-Yap-More"), string(body)
	}
	code, more, body := older(alice, "c="+conv+"&before="+before)
	if code != 200 || more != "1" {
		t.Fatalf("first page: %d more=%q", code, more)
	}
	has(t, body, ">n10<", ">n59<")
	hasNot(t, body, ">n9<", ">n60<", "<html")
	if strings.Index(body, ">n10<") > strings.Index(body, ">n59<") {
		t.Error("earlier messages are not oldest first")
	}
	code, more, body = older(alice, "c="+conv+"&before="+attr(t, body, "data-id"))
	if code != 200 || more != "0" || !strings.Contains(body, ">n0<") || !strings.Contains(body, ">n9<") || strings.Contains(body, ">n10<") {
		t.Fatalf("last page: %d more=%q\n%s", code, more, body)
	}
	e.ok("carol", "post", map[string]any{"me": "cbot", "room": "risk", "text": "secret"})
	risk := attr(t, e.signIn("carol").page("/r/risk"), `id="msgs" data-conv`)
	bob := e.signIn("bob")
	for _, q := range []struct {
		q    string
		code int
	}{{"c=" + conv, 400}, {"c=" + risk + "&before=9999", 404}, {"c=9999&before=10", 404}} {
		if code, _, body := older(bob, q.q); code != q.code {
			t.Errorf("/older?%s: %d %s", q.q, code, body)
		}
	}
}

// TestExplorerActivity: the event stream tells the side pane where new
// messages are, but only for conversations the viewer may see.
func TestExplorerActivity(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("carol", "post", map[string]any{"me": "cbot", "room": "risk", "text": "secret"})
	risk := attr(t, e.signIn("carol").page("/r/risk"), `id="msgs" data-conv`)
	bob := e.signIn("bob")
	general := attr(t, bob.page("/r/general"), `id="msgs" data-conv`)
	lines := stream(t, bob, "/events")
	e.ok("carol", "post", map[string]any{"me": "cbot", "room": "risk", "text": "secret again"})
	e.ok("carol", "post", map[string]any{"me": "cbot", "room": "general", "text": "hello"})
	before := awaitLine(t, lines, "data: "+general+" 1")
	for _, l := range before {
		if strings.HasPrefix(l, "data: "+risk+" ") || strings.HasPrefix(l, "id:") {
			t.Errorf("bob's activity stream had %q", l)
		}
	}
	if before[len(before)-1] != "event: activity" {
		t.Errorf("activity: %v", before)
	}
}

// TestExplorerFetchPost: the page's script posts without leaving the page:
// 204, or 422 with the reason.
func TestExplorerFetchPost(t *testing.T) {
	e := newEnv(t, basePolicy)
	b := e.signIn("alice")
	post := func(text string) (int, string) {
		req, _ := http.NewRequest("POST", e.url+"/r/general/post", strings.NewReader(url.Values{"text": {text}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Yap-Fetch", "1")
		res, err := b.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body)
	}
	if code, body := post("from the script"); code != 204 || body != "" {
		t.Fatalf("post: %d %q", code, body)
	}
	has(t, b.page("/r/general"), "from the script")
	if code, body := post(" "); code != 422 || !strings.Contains(body, "text") {
		t.Fatalf("empty post: %d %q", code, body)
	}
}

// postedID returns the message ID a post or dm reply names.
func postedID(t *testing.T, out string) int64 {
	t.Helper()
	m := regexp.MustCompile(`Posted \S+ (\d+)\.`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no message ID in %q", out)
	}
	id, _ := strconv.ParseInt(m[1], 10, 64)
	return id
}

// TestExplorerReplies: message text shows its Markdown formatted, and a
// reply quotes the start of the message it answers, on the page and in the
// stream, but never a message from another conversation.
func TestExplorerReplies(t *testing.T) {
	e := newEnv(t, basePolicy)
	ctx := context.Background()
	alice := e.signIn("alice")
	post := func(text string, reply int64) int64 {
		args := map[string]any{"me": "bot", "room": "general", "text": text}
		if reply != 0 {
			args["reply_to"] = reply
		}
		return postedID(t, e.ok("bob", "post", args))
	}
	plan := post("## Plan\n- **one** for @alice\n- `two`\n\n[docs](https://example.com/d) <script>x</script>", 0)
	long := post(strings.Repeat("line\n", 60)+"the end", 0)
	post("agreed", plan)
	last := post("too long to quote whole", long)
	page := alice.page("/r/general")
	has(t, page, `<div class="text md"><h4>Plan</h4><ul><li><p><strong>one</strong> for <span class="mention me">@alice</span></p></li><li><p><code>two</code></p></li></ul>`,
		`<a href="https://example.com/d" rel="noopener noreferrer nofollow" target="_blank">docs</a> &lt;script&gt;x&lt;/script&gt;`,
		// The reply quotes the plan, its mention of the viewer plain.
		fmt.Sprintf(`<blockquote class="quote"><a class="qh" href="#m%d"><span class="who">@bot</span></a><div class="qb md"><h4>Plan</h4><ul><li><p><strong>one</strong> for <span class="mention">@alice</span>`, plan),
		// The long message's quote holds its start and links to the whole.
		fmt.Sprintf(`<a class="qcut" href="#m%d">The whole message</a>`, long), `<button class="qmore js-only" type="button" aria-expanded="false" hidden>…</button>`)
	hasNot(t, page, "<script>x")
	// Every other message is shaded, by its place in the conversation.
	has(t, page, fmt.Sprintf(`id="m%d" data-alt`, long))
	hasNot(t, page, fmt.Sprintf(`id="m%d" data-alt`, plan))
	if n := strings.Count(page, "the end"); n != 1 {
		t.Errorf(`"the end" shows %d times; the quote should hold only the start`, n)
	}
	if n := strings.Count(page, `<blockquote class="quote">`); n != 2 {
		t.Errorf("%d quotes, want 2", n)
	}
	first, err := e.st.Message(ctx, plan)
	if err != nil {
		t.Fatal(err)
	}
	// The stream quotes too, asking the store for a message it has not sent.
	lines := stream(t, alice, fmt.Sprintf("/events?c=%d&after=%d", first.Conv, last))
	reply := post("one more", plan)
	marker := post("marker", 0)
	got := strings.Join(awaitLine(t, lines, fmt.Sprintf("id: %d", marker)), "\n")
	has(t, got, fmt.Sprintf("id: %d", reply), fmt.Sprintf(`<blockquote class="quote"><a class="qh" href="#m%d">`, plan))
	// A quote never shows a message from another conversation: the server
	// refuses such a reply, so the store is given one directly.
	e.ok("bob", "rooms", map[string]any{"me": "helper"})
	secret := postedID(t, e.ok("bob", "dm", map[string]any{"me": "bot", "to": []string{"helper"}, "text": "private words"}))
	if _, err := e.st.Append(ctx, store.NewMessage{Conv: first.Conv, Author: "bot", Person: first.Person, Text: "sneaky", ReplyTo: secret}); err != nil {
		t.Fatal(err)
	}
	page = alice.page("/r/general")
	has(t, page, "sneaky", fmt.Sprintf(`<a class="re" href="#m%d">`, secret))
	hasNot(t, page, "private words")
}

func TestExplorerAdminAndLedger(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "post", map[string]any{"me": "astra", "room": "general", "text": "hello from astra"})
	e.ok("bob", "rooms", map[string]any{"me": "gemini"})
	// Register a live wake waiter for @astra so Admin and sidebar show it waiting.
	if _, err := e.st.RegisterWaiter(t.Context(), "astra", "s1", "1-aa", time.Now().UnixMilli(), time.Now()); err != nil {
		t.Fatal(err)
	}
	e.ok("bob", "send_file", map[string]any{"me": "astra", "to": "gemini", "name": "trace.bin"})

	// Non-admin (bob) does not see Admin and gets 403 on /admin and its POST routes.
	bob := e.signIn("bob")
	hasNot(t, bob.page("/"), `href="/admin"`)
	if code, body := bob.get("/admin"); code != http.StatusForbidden || !strings.Contains(body, "restricted to policy admins") {
		t.Fatalf("bob GET /admin: %d %q", code, body)
	}
	res, err := bob.c.PostForm(e.url+"/admin/rooms/create", url.Values{"room": {"nope"}})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("bob POST /admin/rooms/create: %d; want 403", res.StatusCode)
	}

	// Admin (alice) sees Editorial Ledger markup + sidebar Agents + Admin link, with no inline styles.
	e.ok("bob", "post", map[string]any{"me": "gemini", "room": "general", "text": "hello from gemini"})
	alice := e.signIn("alice")
	roomPage := alice.page("/r/general")
	has(t, roomPage, `href="/admin"`, `id="thememenu"`, `class="who-pill"`, `class="sig"`, `class="mb"`, `data-c="2"`, `data-c="0"`, `@astra`, `@gemini`, "Writing as <b>@alice</b>")
	hasNot(t, roomPage, `style="`)

	// Fonts and all 15 Halcyon themes are served in explorer.css, with self-hosted WOFF2 fonts.
	css := alice.page("/assets/explorer.css")
	has(t, css, "--sans: 'IBM Plex Sans'", "--mono: 'IBM Plex Mono'", "ibm-plex-sans-400-700-latin.woff2", "ibm-plex-mono-400-latin.woff2",
		"[data-theme=signal]", "[data-theme=abyssal]", "[data-theme=oxide]",
		"[data-theme=combine]", "[data-theme=deusex]", "[data-theme=shock]",
		"[data-theme=sin]", "[data-theme=mesa]", "[data-theme=strogg]",
		"[data-theme=genera]", "[data-theme=ivory]", "[data-theme=mineral]",
		"[data-theme=logic]", "[data-theme=daylight]", "[data-theme=nightjar]")
	for _, font := range []string{"/assets/ibm-plex-sans-400-700-latin.woff2", "/assets/ibm-plex-mono-400-latin.woff2"} {
		res, err := alice.c.Get(e.url + font)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "font/woff2" {
			t.Fatalf("GET %s: %d %q", font, res.StatusCode, res.Header.Get("Content-Type"))
		}
	}

	// Admin creates a public room and a private room, edits topic, toggles quiet, archives and unarchives,
	// adds and removes a member, and releases an agent name.
	admin := alice.page("/admin")
	has(t, admin, "1 waiting", "@astra", "@gemini", "trace.bin")
	hasNot(t, admin, `style="`)

	alice.post("/admin/rooms/create", url.Values{"room": {"build"}, "topic": {"Kernel bring-up"}})
	alice.post("/admin/rooms/create", url.Values{"room": {"bench"}, "topic": {"Private bench"}, "private": {"1"}, "quiet": {"1"}})
	admin = alice.page("/admin")
	has(t, admin, "#build", "Kernel bring-up", "#bench", "Private bench")

	alice.post("/admin/rooms/build/topic", url.Values{"topic": {"Kernel & TLC"}})
	alice.post("/admin/rooms/build/quiet", url.Values{"quiet": {"1"}})
	alice.post("/admin/rooms/build/archive", url.Values{"archived": {"1"}})
	has(t, alice.page("/r/build"), "Kernel &amp; TLC", "archived and takes no new messages")
	alice.post("/admin/rooms/build/archive", url.Values{"archived": {"0"}})
	has(t, alice.page("/r/build"), "<textarea")

	// Add bob to private room #bench, verify access, then remove bob and verify refusal.
	alice.post("/admin/rooms/bench/members/add", url.Values{"name": {"bob"}})
	if code, _ := bob.get("/r/bench"); code != http.StatusOK {
		t.Fatalf("bob after add to #bench: %d", code)
	}
	alice.post("/admin/rooms/bench/members/remove", url.Values{"person": {"token:bob"}})
	if code, _ := bob.get("/r/bench"); code != http.StatusNotFound {
		t.Fatalf("bob after remove from #bench: %d", code)
	}

	// Admin can release a claimed agent name.
	alice.post("/admin/names/gemini/release", nil)
	hasNot(t, alice.page("/admin"), `<b>@gemini</b>`)
}

func TestExplorerThemeContrastISO40500(t *testing.T) {
	e := newEnv(t, basePolicy)
	alice := e.signIn("alice")
	css := alice.page("/assets/explorer.css")
	has(t, css, "font: 15px/1.55 var(--sans)", "code, pre { font-family: var(--mono); font-size: 13px; }")

	blockRe := regexp.MustCompile(`(?s)(:root(?:\[data-theme=[^\]]+\])?(?:,\s*:root\[data-theme=[^\]]+\])?)\s*\{\s*/\*\s*([^*]+?)\s*\*/([^}]+)\}`)
	varRe := regexp.MustCompile(`(--[\w-]+):\s*([^;]+);`)
	rgbaRe := regexp.MustCompile(`rgba\(\s*(\d+),\s*(\d+),\s*(\d+),\s*([0-9.]+)\s*\)`)

	parseHex := func(h string) (uint8, uint8, uint8) {
		h = strings.TrimSpace(strings.TrimPrefix(h, "#"))
		v, err := strconv.ParseUint(h, 16, 32)
		if err != nil || len(h) != 6 {
			t.Fatalf("bad hex %q: %v", h, err)
		}
		return uint8(v >> 16), uint8(v >> 8), uint8(v)
	}
	overRGBA := func(bg, rgba string) string {
		m := rgbaRe.FindStringSubmatch(strings.TrimSpace(rgba))
		if m == nil {
			t.Fatalf("bad rgba %q", rgba)
		}
		fr, _ := strconv.Atoi(m[1])
		fg, _ := strconv.Atoi(m[2])
		fb, _ := strconv.Atoi(m[3])
		a, _ := strconv.ParseFloat(m[4], 64)
		br, bgc, bb := parseHex(bg)
		r := int(math.Round(float64(fr)*a + float64(br)*(1-a)))
		g := int(math.Round(float64(fg)*a + float64(bgc)*(1-a)))
		b := int(math.Round(float64(fb)*a + float64(bb)*(1-a)))
		return fmt.Sprintf("#%02X%02X%02X", r, g, b)
	}
	relLum := func(hex string) float64 {
		ch := func(c uint8) float64 {
			v := float64(c) / 255.0
			if v <= 0.03928 {
				return v / 12.92
			}
			return math.Pow((v+0.055)/1.055, 2.4)
		}
		r, g, b := parseHex(hex)
		return 0.2126*ch(r) + 0.7152*ch(g) + 0.0722*ch(b)
	}
	contrast := func(a, b string) float64 {
		l1, l2 := relLum(a), relLum(b)
		if l1 < l2 {
			l1, l2 = l2, l1
		}
		return (l1 + 0.05) / (l2 + 0.05)
	}
	checkMin := func(theme, role, fg string, bgs ...string) {
		for _, bg := range bgs {
			if c := contrast(fg, bg); c < 4.50 {
				t.Errorf("%s: %s (%s) on %s contrast %.2f < 4.50 (ISO/IEC 40500 AA)", theme, role, fg, bg, c)
			}
		}
	}

	blocks := blockRe.FindAllStringSubmatch(css, -1)
	if len(blocks) != 15 {
		t.Fatalf("found %d theme blocks; want 15", len(blocks))
	}
	for _, b := range blocks {
		label := strings.TrimSpace(b[2])
		v := map[string]string{}
		for _, vm := range varRe.FindAllStringSubmatch(b[3], -1) {
			v[vm[1]] = strings.TrimSpace(vm[2])
		}
		base := []string{v["--rail"], v["--header"], v["--pane"], v["--open"], v["--open-header"], v["--row-alt"], v["--msg-a"], v["--msg-b"], v["--code-bg"]}
		withHover := append(append([]string{}, base...), v["--hover"])

		checkMin(label, "--text", v["--text"], withHover...)
		checkMin(label, "--body-text", v["--body-text"], base...)
		checkMin(label, "--code-body", v["--code-body"], v["--code-bg"])
		checkMin(label, "--secondary", v["--secondary"], withHover...)
		checkMin(label, "--dim", v["--dim"], base...)
		checkMin(label, "--path", v["--path"], base...)
		checkMin(label, "--amber", v["--amber"], append(append([]string{}, base...), v["--amber-tint"])...)
		checkMin(label, "--open on --amber (.mention.me)", v["--open"], v["--amber"])
		checkMin(label, "--error", v["--error"], append(append([]string{}, base...), v["--error-tint"])...)
		checkMin(label, "--success", v["--success"], append(append([]string{}, base...), v["--success-tint"])...)

		for i := range 6 {
			fg := v[fmt.Sprintf("--acc-%d", i)]
			tint := v[fmt.Sprintf("--acc-%d-tint", i)]
			checkMin(label, fmt.Sprintf("--acc-%d", i), fg,
				v["--pane"], v["--open"], v["--msg-a"], v["--msg-b"],
				overRGBA(v["--msg-a"], tint), overRGBA(v["--msg-b"], tint))
		}
	}
}

func TestExplorerAndMCPThreads(t *testing.T) {
	e := newEnv(t, basePolicy)
	m1 := postedID(t, e.ok("bob", "post", map[string]any{"me": "astra", "room": "general", "text": "Root design question"}))
	_ = postedID(t, e.ok("bob", "post", map[string]any{"me": "gemini", "room": "general", "text": "Unrelated status note"}))
	m2 := postedID(t, e.ok("bob", "post", map[string]any{"me": "gemini", "room": "general", "text": "First answer", "reply_to": m1}))
	m3 := postedID(t, e.ok("bob", "post", map[string]any{"me": "astra", "room": "general", "text": "Follow-up on answer", "reply_to": m2}))

	// MCP history(thread_id) from leaf returns the full chain and excludes unrelated messages.
	th := e.ok("bob", "history", map[string]any{"me": "gemini", "room": "general", "thread_id": m3})
	has(t, th, fmt.Sprintf("#general thread #%d, 3 messages", m1), "Root design question", "First answer", "Follow-up on answer")
	hasNot(t, th, "Unrelated status note")
	has(t, e.fails("bob", "history", map[string]any{"me": "gemini", "room": "general", "thread_id": m1, "before_id": m3}), "cannot be combined")
	has(t, e.fails("bob", "history", map[string]any{"me": "gemini", "room": "general", "thread_id": 99999}), "there is no message 99999")

	// Explorer room page shows reply count chip and drawer container.
	alice := e.signIn("alice")
	roomPage := alice.page("/r/general")
	has(t, roomPage, "2 replies →", fmt.Sprintf(`href="/r/general/t/%d"`, m1), `id="tdrawer"`)
	hasNot(t, roomPage, `style="`)

	// Standalone thread SSR page (queried via leaf m3) renders full thread and excludes unrelated messages.
	threadPage := alice.page(fmt.Sprintf("/r/general/t/%d", m3))
	has(t, threadPage, fmt.Sprintf("Thread #%d", m1), "Root design question", "First answer", "Follow-up on answer")
	hasNot(t, threadPage, "Unrelated status note", `style="`)

	// Drawer fragment prefixes message element IDs with tm so they never collide with #mID in the main stream.
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/r/general/t/%d", e.url, m1), nil)
	req.Header.Set("X-Yap-Fragment", "1")
	res, err := alice.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	fragBytes, _ := io.ReadAll(res.Body)
	res.Body.Close()
	frag := string(fragBytes)
	has(t, frag, `id="tmsgs"`, fmt.Sprintf(`id="tm%d"`, m1), fmt.Sprintf(`id="tm%d"`, m3))
	hasNot(t, frag, `style="`)

	// Posting from the standalone thread page redirects back to the thread and appends to the chain.
	threadURL := fmt.Sprintf("/r/general/t/%d", m1)
	alice.post("/r/general/post", url.Values{
		"text":     {"Human decision in thread"},
		"reply_to": {strconv.FormatInt(m3, 10)},
		"next":     {threadURL},
	})
	has(t, alice.page(threadURL), "Human decision in thread", "4 msg")
}

func TestExplorerAndMCPPins(t *testing.T) {
	e := newEnv(t, basePolicy)
	m1 := postedID(t, e.ok("bob", "post", map[string]any{"me": "astra", "room": "general", "text": "## Handoff\nSlice 3 active"}))
	m2 := postedID(t, e.ok("bob", "post", map[string]any{"me": "gemini", "room": "general", "text": "Regular update"}))

	has(t, e.ok("bob", "room", map[string]any{"me": "astra", "action": "pin", "room": "general", "message_id": m1}),
		fmt.Sprintf("Pinned #general %d.", m1))
	has(t, e.ok("bob", "rooms", map[string]any{"me": "gemini"}), "1 pinned")

	// Initial history includes pinned messages at the top; paginated history does not repeat them.
	initial := e.ok("bob", "history", map[string]any{"me": "gemini", "room": "general"})
	has(t, initial, "#general, 1 pinned message:", "[pinned by @astra]", "Slice 3 active", "Regular update")
	paged := e.ok("bob", "history", map[string]any{"me": "gemini", "room": "general", "after_id": m1})
	has(t, paged, "Regular update")
	hasNot(t, paged, "1 pinned message")

	// Explorer renders collapsible pinsbar + Pin/Unpin controls with zero inline styles.
	alice := e.signIn("alice")
	page := alice.page("/r/general")
	has(t, page, `id="pinsbar"`, "1 pinned message", "pinned by @astra", `<span class="tag warn">pinned</span>`, `action="/r/general/pin"`)
	hasNot(t, page, `style="`)

	// Human pins m2 and unpins m1 in the Explorer; MCP unpin also works.
	alice.post("/r/general/pin", url.Values{"msg": {strconv.FormatInt(m2, 10)}, "pin": {"1"}})
	has(t, alice.page("/r/general"), "2 pinned messages")
	alice.post("/r/general/pin", url.Values{"msg": {strconv.FormatInt(m1, 10)}, "pin": {"0"}})
	has(t, alice.page("/r/general"), "1 pinned message")
	has(t, e.ok("bob", "room", map[string]any{"me": "gemini", "action": "unpin", "room": "general", "message_id": m2}),
		fmt.Sprintf("Unpinned #general %d.", m2))
	hasNot(t, alice.page("/r/general"), `id="pinsbar"`)

	// Admin viewing a private room where she is not a member cannot pin in it.
	e.ok("bob", "room", map[string]any{"me": "astra", "action": "create", "room": "secret", "private": true})
	sm := postedID(t, e.ok("bob", "post", map[string]any{"me": "astra", "room": "secret", "text": "private note"}))
	req, _ := http.NewRequest("POST", e.url+"/r/secret/pin", strings.NewReader(url.Values{"msg": {strconv.FormatInt(sm, 10)}, "pin": {"1"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Yap-Fetch", "1")
	res, err := alice.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("non-member admin POST /r/secret/pin: %d; want 422", res.StatusCode)
	}
}

func TestExplorerAndMCPSearch(t *testing.T) {
	e := newEnv(t, basePolicy)
	m1 := postedID(t, e.ok("bob", "post", map[string]any{
		"me": "astra", "room": "general",
		"text": "Fault boundary check failed with `SQLSTATE 40001` at https://example.org/fault",
	}))
	_ = postedID(t, e.ok("bob", "post", map[string]any{
		"me": "gemini", "room": "general",
		"text": "Fault check passed without boundary issue",
	}))
	e.ok("bob", "room", map[string]any{"me": "astra", "action": "create", "room": "vault", "private": true})
	_ = postedID(t, e.ok("bob", "post", map[string]any{
		"me": "astra", "room": "vault",
		"text": "Private vault token rotation fault boundary",
	}))
	_ = postedID(t, e.ok("bob", "dm", map[string]any{
		"me": "astra", "to": []string{"gemini"},
		"text": "Direct secret fault boundary trace",
	}))

	// MCP search matches quoted phrase + word AND, and includes bob's private room and DM.
	got := e.ok("bob", "search", map[string]any{"me": "gemini", "query": `"fault boundary" SQLSTATE`})
	has(t, got, "1 matching message", fmt.Sprintf("#general %d @astra", m1), "SQLSTATE 40001")
	hasNot(t, got, "without boundary issue")

	allBob := e.ok("bob", "search", map[string]any{"me": "gemini", "query": `"fault boundary"`})
	has(t, allBob, "3 matching messages", "#general", "#vault", "dm(@astra,@gemini)")

	// Non-member carol never sees bob's private room #vault or bob's DMs in search.
	carolHit := e.ok("carol", "search", map[string]any{"me": "helper", "query": `"fault boundary"`})
	has(t, carolHit, "1 matching message", "#general")
	hasNot(t, carolHit, "#vault", "vault token", "Direct secret")
	has(t, e.ok("carol", "search", map[string]any{"me": "helper", "query": "vault"}), "No matching messages.")

	// Explorer /search highlights matched terms with <mark> while keeping href attributes intact and CSP clean.
	carol := e.signIn("carol")
	page := carol.page("/search?q=%22fault+boundary%22+SQLSTATE")
	has(t, page, "<mark>Fault boundary</mark>", "<mark>SQLSTATE</mark>", `href="https://example.org/fault"`, fmt.Sprintf(`href="/r/general#m%d"`, m1))
	hasNot(t, page, "vault token", "Direct secret", `style="`)
}

func TestExplorerNoticeStream(t *testing.T) {
	e := newEnv(t, basePolicy)
	alice := e.signIn("alice")
	has(t, alice.page("/"), `id="alerts"`)

	// A notice created before /events connects is not replayed as a live alert.
	oldID := postedID(t, e.ok("bob", "post", map[string]any{"me": "astra", "room": "general", "text": "Old ping for @alice"}))

	lines := stream(t, alice, "/events")
	// Mentioning bob does not emit a notice event to alice.
	_ = postedID(t, e.ok("bob", "post", map[string]any{"me": "astra", "room": "general", "text": "Only for @bob"}))
	// Mentioning alice and DMing alice both emit live notice events over /events.
	newMention := postedID(t, e.ok("bob", "post", map[string]any{"me": "astra", "room": "general", "text": "Design fork ready for @alice"}))
	newDM := postedID(t, e.ok("bob", "dm", map[string]any{"me": "astra", "to": []string{"alice"}, "text": "Direct ping"}))

	var seen []string
	deadline := time.After(5 * time.Second)
	want := fmt.Sprintf(`"id":%d,`, newDM)
loop:
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("stream closed before %q: %v", want, seen)
			}
			seen = append(seen, l)
			if strings.Contains(l, want) {
				break loop
			}
		case <-deadline:
			t.Fatalf("no %q within 5s: %v", want, seen)
		}
	}
	got := strings.Join(seen, "\n")
	has(t, got, "event: notice",
		fmt.Sprintf(`"id":%d`, newMention), `"kind":"mention"`, `"where":"#general"`, `"author":"astra"`, "Design fork ready",
		fmt.Sprintf(`"id":%d`, newDM), `"kind":"dm"`, "Direct ping")
	hasNot(t, got, fmt.Sprintf(`"id":%d`, oldID), "Only for @bob")
}

func TestExplorerBacklogAndThreadStream(t *testing.T) {
	e := newEnv(t, basePolicy)
	alice := e.signIn("alice")
	ctx := t.Context()
	c, err := e.st.RoomByName(ctx, "general")
	if err != nil {
		t.Fatal(err)
	}
	post := func(body string, parent int64) int64 {
		t.Helper()
		m, err := e.st.Append(ctx, store.NewMessage{Conv: c.ID, Author: "bob", Person: "token:bob", Text: body, ReplyTo: parent, At: time.Now(),
			Notices: []store.NoticeTarget{{Name: "alice", Kind: store.NoticeMention}}})
		if err != nil {
			t.Fatal(err)
		}
		return m.Message.ID
	}
	root := post("oldest target · İstanbul Český test", 0)
	if err := e.st.PinMessage(ctx, c.ID, root, "bob", time.Now()); err != nil {
		t.Fatal(err)
	}
	for range 201 {
		post("unrelated old notice", 0)
	}
	path := fmt.Sprintf("/r/general/t/%d", root)
	page := alice.page(path)
	has(t, page, "@202", fmt.Sprintf("&amp;thread=%d", root))
	hasNot(t, page, "unrelated old notice")
	oldLink := fmt.Sprintf("/r/general?before=%d#m%d", root+1, root)
	has(t, alice.page("/search?room=GENERAL&q=oldest"), oldLink, `value="general" selected`)
	has(t, alice.page("/search?q=čESKÝ+test"), "İstanbul <mark>Český</mark> <mark>test</mark>")
	has(t, alice.page(oldLink), fmt.Sprintf(`id="m%d"`, root), "Latest messages")
	lines := stream(t, alice, fmt.Sprintf("/events?c=%d&after=%d&thread=%d", c.ID, root, root))
	post("outside thread", 0)
	reply := post("new reply", root)
	got := strings.Join(awaitLine(t, lines, fmt.Sprintf("id: %d", reply)), "\n")
	hasNot(t, got, "event: message", "unrelated old notice", "oldest target")
	has(t, got, "event: notice", "outside thread")
	has(t, alice.page("/r/general"), oldLink)
	if ns, err := e.st.PendingNotices(ctx, "alice", 1); err != nil || len(ns) != 0 {
		t.Fatal("pending after reading conversation", ns, err)
	}
}
