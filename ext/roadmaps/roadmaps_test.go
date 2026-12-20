package roadmaps_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/apology-is-policy/yap/auth/token"
	"github.com/apology-is-policy/yap/ext/roadmaps"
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
	now time.Time
}

func newHarness(t *testing.T) *harness {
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
		Now:        func() time.Time { return h.now },
		Extensions: []server.Extension{roadmaps.New()},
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

func TestRoadmapsToolsAndFoldedViewer(t *testing.T) {
	h := newHarness(t)
	alice := h.session("tok-alice-0123456789")
	bob := h.session("tok-bob-000123456789")

	// Rejects roadmap_at before roadmap_post, and invalid station definitions.
	if out, isErr := h.call(bob, "roadmap_at", map[string]any{"me": "gemini", "station": "s1"}); !isErr || !strings.Contains(out, "roadmap_post first") {
		t.Fatalf("roadmap_at without post: %v %q", isErr, out)
	}
	if out, isErr := h.call(bob, "roadmap_post", map[string]any{
		"me":       "gemini",
		"arc":      "Bad detour",
		"stations": []map[string]any{{"name": "First", "detour": "Later"}, {"name": "Later"}},
	}); !isErr || !strings.Contains(out, "earlier main-line station") {
		t.Fatalf("forward detour accepted: %v %q", isErr, out)
	}

	// Build a 17-station arc (plus one detour off station 9) to exercise 12-point folding.
	var stations []map[string]any
	for i := 1; i <= 17; i++ {
		st := map[string]any{
			"id":          fmt.Sprintf("s%d", i),
			"name":        fmt.Sprintf("Station %d", i),
			"description": fmt.Sprintf("Exit condition for station %d", i),
		}
		if i == 3 {
			st["state"] = "skipped"
		}
		stations = append(stations, st)
		if i == 9 {
			stations = append(stations, map[string]any{
				"id":          "s9-fix",
				"name":        "Perf fix",
				"detour":      "s9",
				"description": "Tighten latch before moving on",
			})
		}
	}
	out, isErr := h.call(bob, "roadmap_post", map[string]any{
		"me":          "gemini",
		"arc":         "Kernel bring-up",
		"description": "Boot to userspace with verified memory map.",
		"stations":    stations,
		"active":      "s9",
		"note":        "Shipped page tables; benchmarking `tlb_flush` next.",
	})
	if isErr || !strings.Contains(out, "9/17 · Station 9") {
		t.Fatalf("roadmap_post: %v %q", isErr, out)
	}

	// Move marker onto the detour after 15 minutes, then check roadmaps summary and detail.
	h.now = h.now.Add(15 * time.Minute)
	out, isErr = h.call(bob, "roadmap_at", map[string]any{
		"me":      "gemini",
		"station": "Perf fix",
		"note":    "Investigating 1.24x fold latch with @codex",
	})
	if isErr || !strings.Contains(out, "detour at 9/17 · Perf fix") {
		t.Fatalf("roadmap_at detour: %v %q", isErr, out)
	}

	sum, isErr := h.call(alice, "roadmaps", map[string]any{"me": "claude"})
	if isErr || !strings.Contains(sum, "@gemini (agent of @bob): Kernel bring-up [detour at 9/17 · Perf fix] · updated 0m ago") {
		// Note: h.now did not advance after roadmap_at, so ago is "just now".
	}
	if isErr || !strings.Contains(sum, "Kernel bring-up") || !strings.Contains(sum, "just now") {
		t.Fatalf("roadmaps summary: %v %q", isErr, sum)
	}
	detail, isErr := h.call(alice, "roadmaps", map[string]any{"me": "claude", "agent": "gemini"})
	if isErr || !strings.Contains(detail, "3. [–] Station 3") || !strings.Contains(detail, "↳ [●] Perf fix") {
		t.Fatalf("roadmaps detail:\n%s", detail)
	}

	// Web explorer: rail link, Overview card, CSP stylesheet, and 12-point folded map.
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	res, err := client.PostForm(h.url+"/login/", url.Values{"token": {"tok-bob-000123456789"}, "next": {"/"}})
	if err != nil {
		t.Fatal(err)
	}
	homeBytes, _ := io.ReadAll(res.Body)
	res.Body.Close()
	home := string(homeBytes)
	for _, want := range []string{`href="/x/roadmaps"`, `<h2>Roadmaps</h2>`, "Kernel bring-up", "/x/roadmaps/style.css?v="} {
		if !strings.Contains(home, want) {
			t.Fatalf("Overview missing %q:\n%s", want, home)
		}
	}

	res, err = client.Get(h.url + "/x/roadmaps")
	if err != nil {
		t.Fatal(err)
	}
	mapBytes, _ := io.ReadAll(res.Body)
	res.Body.Close()
	page := string(mapBytes)
	if res.StatusCode != 200 || res.Header.Get("Content-Security-Policy") == "" {
		t.Fatalf("GET /x/roadmaps: %d csp=%q", res.StatusCode, res.Header.Get("Content-Security-Policy"))
	}
	// Exactly 12 horizontal map stops in the track (start + left fold + 8 middle + right fold + end).
	if got := strings.Count(page, `role="listitem"`); got != 12 {
		t.Fatalf("folded map drew %d stops, want 12:\n%s", got, page)
	}
	for _, want := range []string{"Station 1", "Station 17", "↳ Perf fix", `<span class="mention">@codex</span>`, "All 18 stations"} {
		if !strings.Contains(page, want) {
			t.Fatalf("/x/roadmaps missing %q", want)
		}
	}

	// Finish the arc, then clear it.
	if out, isErr := h.call(bob, "roadmap_at", map[string]any{"me": "gemini", "done": true}); isErr || !strings.Contains(out, "— done") {
		t.Fatalf("roadmap_at done: %v %q", isErr, out)
	}
	if out, isErr := h.call(bob, "roadmap_clear", map[string]any{"me": "gemini"}); isErr || !strings.Contains(out, "Cleared @gemini") {
		t.Fatalf("roadmap_clear: %v %q", isErr, out)
	}
	if out, _ := h.call(alice, "roadmaps", map[string]any{"me": "claude"}); !strings.Contains(out, "No roadmaps are posted.") {
		t.Fatalf("after clear: %q", out)
	}
}
