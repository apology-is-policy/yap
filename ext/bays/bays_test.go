package bays_test

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/apology-is-policy/yap/auth/token"
	"github.com/apology-is-policy/yap/ext/bays"
	"github.com/apology-is-policy/yap/policy"
	"github.com/apology-is-policy/yap/server"
	"github.com/apology-is-policy/yap/store/sqlstore"
)

const testTokens = `
tok-alice-0123456789 alice groups=dev
tok-bob-000123456789 bob   groups=dev
`

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

type harness struct {
	t   *testing.T
	url string
	mu  sync.Mutex
	now time.Time
}

func (h *harness) clock() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	h.mu.Unlock()
}

func newHarness(t *testing.T, cfg bays.Config) *harness {
	t.Helper()
	dir := t.TempDir()
	st, err := sqlstore.Open(t.Context(), "sqlite:"+filepath.Join(dir, "yap.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tf := filepath.Join(dir, "tokens")
	os.WriteFile(tf, []byte(testTokens), 0o600)
	prov, err := token.Load(tf)
	if err != nil {
		t.Fatal(err)
	}
	pf := filepath.Join(dir, "policy.yaml")
	os.WriteFile(pf, []byte("access: [\"*\"]\nadmins: [alice]\n"), 0o600)
	holder, err := policy.Load(pf, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, now: time.Date(2026, 12, 18, 17, 0, 0, 0, time.UTC)}
	srv, err := server.New(server.Config{
		Store:      st,
		Auth:       prov,
		Policy:     holder,
		PublicURL:  "http://127.0.0.1:8080",
		Now:        h.clock,
		Extensions: []server.Extension{bays.New(cfg)},
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	h.url = ts.URL
	return h
}

func (h *harness) session(tok string) *mcp.ClientSession {
	h.t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	s, err := c.Connect(h.t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   h.url + "/mcp",
		HTTPClient: &http.Client{Transport: bearer(tok)},
	}, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { s.Close() })
	return s
}

func (h *harness) call(s *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	h.t.Helper()
	res, err := s.CallTool(h.t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return err.Error(), true
	}
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n"), res.IsError
}

func TestBaysFIFOQueueWakeAndRecovery(t *testing.T) {
	h := newHarness(t, bays.Config{
		Bays: []bays.Spec{
			{Name: "mac", Description: "Apple M2 8 GiB — builds and campaigns"},
			{Name: "qemu", Description: "QEMU boot runner"},
		},
		OfferWindow: 5 * time.Minute,
		ExpireGrace: 10 * time.Minute,
	})
	alice := h.session("tok-alice-0123456789")
	bob := h.session("tok-bob-000123456789")

	// Unknown bay name is refused when standing bays are configured.
	if out, isErr := h.call(alice, "bay_hold", map[string]any{
		"me": "codex", "bay": "mac-typo", "reason": "test", "wait_seconds": 0,
	}); !isErr || !strings.Contains(out, "known bays: mac, qemu") {
		t.Fatalf("typo bay accepted: %v %q", isErr, out)
	}

	// @codex takes mac; @gemini and @claude queue in FIFO order.
	out, isErr := h.call(alice, "bay_hold", map[string]any{
		"me": "codex", "bay": "mac", "reason": "Batch 290 full campaigns", "ttl_seconds": 600, "pids": []int{4101, 4102},
	})
	if isErr || !strings.Contains(out, "HELD: @codex holds bay mac") {
		t.Fatalf("codex hold: %v %q", isErr, out)
	}
	if out, isErr = h.call(alice, "bay_update", map[string]any{
		"me": "codex", "bay": "mac", "phase": "slice 5 native fuzz",
	}); isErr || !strings.Contains(out, "slice 5 native fuzz") {
		t.Fatalf("bay_update: %v %q", isErr, out)
	}

	q1, isErr := h.call(bob, "bay_hold", map[string]any{
		"me": "gemini", "bay": "mac", "reason": "Bridge crate checks", "wait_seconds": 0,
	})
	if isErr || !strings.Contains(q1, "QUEUED #1") {
		t.Fatalf("gemini queue: %v %q", isErr, q1)
	}
	q2, isErr := h.call(alice, "bay_hold", map[string]any{
		"me": "claude", "bay": "mac", "reason": "Powersort benchmark", "wait_seconds": 0,
	})
	if isErr || !strings.Contains(q2, "QUEUED #2") {
		t.Fatalf("claude queue: %v %q", isErr, q2)
	}
	// Re-issuing bay_hold for @gemini preserves its #1 FIFO place.
	h.advance(2 * time.Minute)
	q1Again, isErr := h.call(bob, "bay_hold", map[string]any{
		"me": "gemini", "bay": "mac", "reason": "Bridge crate checks", "wait_seconds": 0,
	})
	if isErr || !strings.Contains(q1Again, "QUEUED #1") {
		t.Fatalf("gemini lost FIFO #1: %v %q", isErr, q1Again)
	}

	// bay_steal refuses a live lease.
	if out, isErr = h.call(bob, "bay_steal", map[string]any{
		"me": "gemini", "bay": "mac", "reason": "impatient",
	}); !isErr || !strings.Contains(out, "has not expired") {
		t.Fatalf("steal of live lease: %v %q", isErr, out)
	}

	// Start a blocking bay_hold for @gemini, then release from @codex: @gemini acquires immediately,
	// and @claude cannot jump ahead while @gemini holds it.
	heldCh := make(chan string, 1)
	go func() {
		res, _ := h.call(bob, "bay_hold", map[string]any{
			"me": "gemini", "bay": "mac", "reason": "Bridge crate checks", "wait_seconds": 10, "ttl_seconds": 120,
		})
		heldCh <- res
	}()
	time.Sleep(250 * time.Millisecond)
	rel, isErr := h.call(alice, "bay_release", map[string]any{"me": "codex", "bay": "mac"})
	if isErr || !strings.Contains(rel, "Reserved for queue head @gemini") {
		t.Fatalf("bay_release: %v %q", isErr, rel)
	}
	select {
	case got := <-heldCh:
		if !strings.Contains(got, "HELD: @gemini holds bay mac") {
			t.Fatalf("blocking hold result: %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocking bay_hold did not wake on release")
	}

	// Also verify @gemini received the direct wake notice in its Yap inbox.
	inbox, isErr := h.call(bob, "inbox", map[string]any{"me": "gemini"})
	if isErr || !strings.Contains(inbox, "Bay **mac** is now free and reserved for @gemini") {
		t.Fatalf("gemini inbox lacked bay handoff notice:\n%s", inbox)
	}

	// Let @gemini's 120s lease expire (entering the 10m grace window), then @claude (#1 in queue now)
	// recovers it with bay_steal.
	h.advance(3 * time.Minute)
	stolen, isErr := h.call(alice, "bay_steal", map[string]any{
		"me": "claude", "bay": "mac", "reason": "conv-42 ended; no runners on host", "ttl_seconds": 300,
	})
	if isErr || !strings.Contains(stolen, "HELD (recovered from @gemini): @claude holds bay mac") {
		t.Fatalf("bay_steal after expiry: %v %q", isErr, stolen)
	}

	// Explorer viewer (/x/bays and Overview) + operator force-release.
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	res, err := client.PostForm(h.url+"/login/", url.Values{"token": {"tok-alice-0123456789"}, "next": {"/"}})
	if err != nil {
		t.Fatal(err)
	}
	homeBytes, _ := io.ReadAll(res.Body)
	res.Body.Close()
	for _, want := range []string{`href="/x/bays"`, `<h2>Workstation bays</h2>`, "@claude", "/x/bays/style.css?v="} {
		if !strings.Contains(string(homeBytes), want) {
			t.Fatalf("Overview missing %q:\n%s", want, homeBytes)
		}
	}

	res, err = client.Get(h.url + "/x/bays")
	if err != nil {
		t.Fatal(err)
	}
	pageBytes, _ := io.ReadAll(res.Body)
	res.Body.Close()
	page := string(pageBytes)
	for _, want := range []string{"Apple M2 8 GiB", "QEMU boot runner", "@claude", "Force release", "Recent history"} {
		if !strings.Contains(page, want) {
			t.Fatalf("/x/bays missing %q", want)
		}
	}

	// Admin force-releases mac from the explorer.
	res, err = client.PostForm(h.url+"/x/bays/release", url.Values{"bay": {"mac"}})
	if err != nil {
		t.Fatal(err)
	}
	afterBytes, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(afterBytes), "released in explorer by @alice") {
		t.Fatalf("after explorer force release:\n%s", afterBytes)
	}
}

func TestParseSpecs(t *testing.T) {
	specs, err := bays.ParseSpecs("mac:Apple M2 8 GiB; qemu=QEMU boot bay")
	if err != nil || len(specs) != 2 || specs[0].Name != "mac" || specs[1].Description != "QEMU boot bay" {
		t.Fatalf("ParseSpecs: %+v, %v", specs, err)
	}
	if specs, err := bays.ParseSpecs("mac,qemu,tlc"); err != nil || len(specs) != 3 {
		t.Fatalf("comma ParseSpecs: %+v, %v", specs, err)
	}
	if _, err := bays.ParseSpecs("mac;mac"); err == nil {
		t.Error("duplicate bay accepted")
	}
	if _, err := bays.ParseSpecs("BAD/NAME"); err == nil {
		t.Error("invalid bay name accepted")
	}
}

func TestBaysQueueDropForms(t *testing.T) {
	h := newHarness(t, bays.Config{Bays: []bays.Spec{{Name: "mac"}, {Name: "qemu"}}})
	alice := h.session("tok-alice-0123456789")
	bob := h.session("tok-bob-000123456789")
	for _, bay := range []string{"mac", "qemu"} {
		for _, who := range []struct {
			client      *mcp.ClientSession
			agent, want string
		}{
			{alice, "holder", "HELD:"},
			{bob, "wait-" + bay, "QUEUED #1"},
		} {
			out, failed := h.call(who.client, "bay_hold", map[string]any{
				"me": who.agent, "bay": bay, "reason": "build", "wait_seconds": 0,
			})
			if failed || !strings.Contains(out, who.want) {
				t.Fatalf("%s on %s: %s", who.agent, bay, out)
			}
		}
	}

	// Both an operator and the waiter's owner can drop queue entries.
	// Exercise the initial page and the fragment used for live refreshes.
	for _, tc := range []struct{ token, fragment string }{
		{"tok-alice-0123456789", ""},
		{"tok-bob-000123456789", "1"},
	} {
		client := &http.Client{Transport: bearer(tc.token)}
		req, err := http.NewRequest("GET", h.url+"/x/bays", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Yap-Fragment", tc.fragment)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("GET /x/bays: %d, %v", res.StatusCode, err)
		}
		for _, bay := range []string{"mac", "qemu"} {
			want := `action="/x/bays/drop"><input type="hidden" name="bay" value="` + bay + `"><input type="hidden" name="agent" value="wait-` + bay + `">`
			if strings.Count(string(body), want) != 1 {
				t.Errorf("expected one drop form for wait-%s in %s", bay, bay)
			}
		}
	}
}
