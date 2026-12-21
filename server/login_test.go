package server_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/auth/oidc"
	"github.com/apology-is-policy/yap/server"
)

type cookieProvider struct {
	auth.TokenLogin
	calls  atomic.Int32
	expiry time.Time
}

func (p *cookieProvider) Authenticate(_ context.Context, r *http.Request) (auth.Identity, error) {
	p.calls.Add(1)
	if tok, ok := p.Token(r); ok && tok == "test" {
		return auth.Identity{ID: "token:alice", User: "alice", Person: true, Expires: p.expiry}, nil
	}
	return auth.Identity{}, auth.ErrUnauthenticated
}

func TestBrowserCache(t *testing.T) {
	base := newEnv(t, basePolicy)
	start := time.Now()
	var seconds atomic.Int64
	browser := &cookieProvider{expiry: start.Add(15 * time.Minute)}
	e := newEnvWith(t, base.st, auth.Split(base.prov, browser), basePolicy, func(c *server.Config) {
		c.Now = func() time.Time { return start.Add(time.Duration(seconds.Load()) * time.Second) }
	})
	get := func(path, header string, want int) string {
		t.Helper()
		req, _ := http.NewRequest("GET", e.url+path, nil)
		req.AddCookie(&http.Cookie{Name: "yap_token", Value: "test"})
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("%s: got %d, want %d", path, res.StatusCode, want)
		}
		body, _ := io.ReadAll(res.Body)
		return string(body)
	}
	has(t, get("/names", "", 200), `class="whoami">@alice`)
	seconds.Store(599)
	get("/", "", 200)
	if browser.calls.Load() != 1 {
		t.Fatal("session was not cached")
	}
	has(t, get("/names", "Bearer "+tokenOf("bob"), 200), `class="whoami">@bob`)
	get("/names", "Bearer invalid", 401)
	get("/wake", "", 401)
	seconds.Store(600)
	get("/", "", 200)
	if browser.calls.Load() != 2 {
		t.Fatal("cache did not expire after ten minutes")
	}
	seconds.Store(900)
	get("/", "", 401)
	if browser.calls.Load() != 3 {
		t.Fatal("cache outlived credential")
	}
}

func TestLoginRoutes(t *testing.T) {
	base := newEnv(t, basePolicy)
	res, err := http.Get(base.url + "/login/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(res.Header.Get("Content-Security-Policy"), "form-action 'self'") || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("sign-in headers")
	}
	has(t, string(body), "/assets/explorer.css", `type="password"`)
	hasNot(t, string(body), "<style", "<script")
	p, err := oidc.New(oidc.Config{Issuer: "https://id.example"})
	if err != nil {
		t.Fatal(err)
	}
	e := newEnvWith(t, base.st, p, basePolicy)
	for path, status := range map[string]int{"/": 401, "/login/": 404} {
		res, err := http.Get(e.url + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != status {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
}

func TestSignInOnlyOnNavigation(t *testing.T) {
	e := newEnv(t, basePolicy)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, tc := range []struct{ method, path, header, value string }{
		{"GET", "/events", "", ""}, {"GET", "/older", "", ""},
		{"GET", "/r/general/t/1", "X-Yap-Fragment", "1"},
		{"GET", "/", "X-Yap-Fragment", "1"},
		{"POST", "/r/general/post", "X-Yap-Fetch", "1"},
		{"GET", "/", "Authorization", "Bearer invalid"},
	} {
		req, err := http.NewRequest(tc.method, e.url+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.header != "" {
			req.Header.Set(tc.header, tc.value)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 401 || res.Header.Get("Location") != "" {
			t.Errorf("%s %s: %s", tc.method, tc.path, res.Status)
		}
		if tc.header == "X-Yap-Fetch" && !strings.HasPrefix(res.Header.Get("Content-Type"), "text/plain") {
			t.Error("composer received HTML")
		}
	}
}

func TestStreamExpiry(t *testing.T) {
	base := newEnv(t, basePolicy)
	start := time.Now()
	prov := &cookieProvider{expiry: start.Add(100 * time.Millisecond)}
	e := newEnvWith(t, base.st, prov, basePolicy, func(c *server.Config) { c.Now = func() time.Time { return start } })
	client := &http.Client{Transport: bearer{"test"}, Timeout: 3 * time.Second}
	lines := stream(t, &browser{t: t, e: e, c: client}, "/events")
	awaitLine(t, lines, "event: expired")
}
