package introspection

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/auth/authtest"
)

// endpoint is a fake introspection endpoint. Its client is "yap rs" with the
// secret "s3cret&co", which need form-encoding.
type endpoint struct {
	srv     *httptest.Server
	down    atomic.Bool
	answers map[string]any // token -> the answer, or a string sent as it is
}

func newEndpoint(t *testing.T) *endpoint {
	e := &endpoint{answers: map[string]any{
		"good": map[string]any{"active": true, "sub": "u-1", "username": "Alice", "name": "Alice Doe",
			"groups": []string{"Dev"}, "aud": []string{"yap", "billing"}, "exp": time.Now().Add(time.Hour).Unix()},
		"revoked": map[string]any{"active": false},
		// Each of these is right but for one thing, so that only that can
		// refuse it.
		"old":       map[string]any{"active": true, "sub": "u-1", "username": "alice", "aud": "yap", "exp": time.Now().Add(-time.Minute).Unix()},
		"billing":   map[string]any{"active": true, "sub": "u-1", "username": "alice", "aud": "billing"},
		"nouser":    map[string]any{"active": true, "sub": "u-1", "aud": "yap"},
		"inactive":  map[string]any{"active": false, "sub": "u-1", "username": "alice", "aud": "yap"},
		"activestr": map[string]any{"active": "true", "sub": "u-1", "username": "alice", "aud": "yap"},
		"garbage":   "<html>",
	}}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e.down.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		id, secret, ok := r.BasicAuth()
		if !ok || id != "yap+rs" || secret != "s3cret%26co" || r.Method != http.MethodPost {
			http.Error(w, "who are you", http.StatusUnauthorized)
			return
		}
		if r.PostFormValue("token_type_hint") != "access_token" {
			http.Error(w, "hint", http.StatusBadRequest)
			return
		}
		a, ok := e.answers[r.PostFormValue("token")]
		if !ok {
			a = map[string]any{"active": false}
		}
		if s, raw := a.(string); raw {
			w.Write([]byte(s))
			return
		}
		json.NewEncoder(w).Encode(a)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *endpoint) stop() func() {
	e.down.Store(true)
	return func() { e.down.Store(false) }
}

func (e *endpoint) provider(t *testing.T, cfg Config) *Provider {
	t.Helper()
	cfg.URL = e.srv.URL
	if cfg.ClientID == "" {
		cfg.ClientID, cfg.ClientSecret = "yap rs", "s3cret&co"
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func bearer(tok string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }
}

func authn(p *Provider, tok string) (auth.Identity, error) {
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	bearer(tok)(r)
	return p.Authenticate(context.Background(), r)
}

func TestConformance(t *testing.T) {
	e := newEndpoint(t)
	authtest.Run(t, authtest.Harness{
		New:     func(t *testing.T) auth.Provider { return e.provider(t, Config{Audience: "yap"}) },
		Valid:   bearer("good"),
		Invalid: bearer("revoked"),
		Expired: bearer("old"),
		Down:    e.stop,
	})
}

func TestIdentity(t *testing.T) {
	e := newEndpoint(t)
	id, err := authn(e.provider(t, Config{}), "good")
	if err != nil {
		t.Fatal(err)
	}
	if id.ID != "u-1" || id.User != "alice" || id.Name != "Alice Doe" || !id.Person ||
		strings.Join(id.Groups, ",") != "dev" || id.Expires.Before(time.Now().Add(50*time.Minute)) {
		t.Errorf("identity %+v", id)
	}
}

func TestAnswers(t *testing.T) {
	e := newEndpoint(t)
	p := e.provider(t, Config{Audience: "yap"})
	for tok, want := range map[string]error{
		"billing":   auth.ErrUnauthenticated, // for another audience
		"nouser":    auth.ErrUnauthenticated,
		"inactive":  auth.ErrUnauthenticated, // names a person, but is not active
		"activestr": auth.ErrUnauthenticated, // active must be the JSON true
		"old":       auth.ErrUnauthenticated, // expired, though the endpoint says active
		"unknown":   auth.ErrUnauthenticated,
		"garbage":   auth.ErrUnavailable,
	} {
		if _, err := authn(p, tok); !errors.Is(err, want) {
			t.Errorf("%s: %v; want %v", tok, err, want)
		}
	}
	// Without an audience set, the billing token is accepted: the control.
	if _, err := authn(e.provider(t, Config{}), "billing"); err != nil {
		t.Errorf("billing without an audience: %v", err)
	}
	// Yap's own credentials are wrong: the endpoint's 401 is not the
	// person's fault.
	wrong := e.provider(t, Config{ClientID: "yap rs", ClientSecret: "guess"})
	if _, err := authn(wrong, "good"); !errors.Is(err, auth.ErrUnavailable) {
		t.Errorf("wrong client secret: %v; want ErrUnavailable", err)
	}
}

func TestNew(t *testing.T) {
	for _, tc := range []struct {
		cfg  Config
		want string
	}{
		{Config{}, "set YAP_INTROSPECTION_URL"},
		{Config{URL: "idp.example/introspect"}, "not a URL"},
		{Config{URL: "http://idp.example/introspect"}, "must be https"},
		{Config{URL: "https://idp.example/introspect", ClientID: "yap"}, "both"},
	} {
		if _, err := New(tc.cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("New(%+v): %v; want %q", tc.cfg, err, tc.want)
		}
	}
	if _, err := New(Config{URL: "http://127.0.0.1:8081/introspect"}); err != nil {
		t.Errorf("loopback: %v", err)
	}
}

func TestTokenLogin(t *testing.T) {
	e := newEndpoint(t)
	off := e.provider(t, Config{})
	if off.LoginHandler() != nil {
		t.Fatal("login enabled by default")
	}
	p := e.provider(t, Config{TokenLogin: true})
	post := func(token string, status int) *http.Response {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "https://yap.example/login/", strings.NewReader("token="+token+"&next=%2Fr%2Fbuild"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		p.LoginHandler().ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("got %d, want %d", w.Code, status)
		}
		return w.Result()
	}
	post("old", 401)
	res := post("good", 303)
	c := res.Cookies()[0]
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.MaxAge > 3600 || c.MaxAge < 3500 || res.Header.Get("Location") != "/r/build" {
		t.Fatal("login cookie or redirect")
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(c)
	if _, err := off.Authenticate(t.Context(), r); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatal("disabled provider read cookie")
	}
	if id, err := p.Authenticate(t.Context(), r); err != nil || id.User != "alice" {
		t.Fatal(id, err)
	}
	r.Header.Set("Authorization", "Bearer revoked")
	if _, err := p.Authenticate(t.Context(), r); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatal("credential fallback")
	}
	defer e.stop()()
	post("good", 503)
}
