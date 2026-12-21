package oidc

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apology-is-policy/yap/auth"
)

func TestBrowserLogin(t *testing.T) {
	for _, secret := range []string{"", "client secret&"} {
		name := "public"
		if secret != "" {
			name = "confidential"
		}
		t.Run(name, func(t *testing.T) { testBrowserLogin(t, secret) })
	}
}

func testBrowserLogin(t *testing.T, secret string) {
	k := newSigner("login", "ES256")
	now := time.Now().UTC().Truncate(time.Second)
	exp := now.Add(time.Hour)
	var challenge, nonce atomic.Value
	var exchanges atomic.Int32
	mux := http.NewServeMux()
	issuer := httptest.NewServer(mux)
	defer issuer.Close()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"issuer": issuer.URL, "jwks_uri": issuer.URL + "/keys",
			"authorization_endpoint": issuer.URL + "/authorize", "token_endpoint": issuer.URL + "/token",
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"keys": []any{k.jwk}})
	})
	const origin = "https://yap.example"
	const callback = origin + "/login/callback"
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		exchanges.Add(1)
		client, pass, basic := r.BasicAuth()
		if secret == "" {
			if basic || r.PostFormValue("client_id") != "web" {
				t.Error("public client identification")
			}
		} else if !basic || client != "web" || pass != url.QueryEscape(secret) {
			t.Error("confidential client authentication")
		}
		v := r.PostFormValue("code_verifier")
		hash := sha256.Sum256([]byte(v))
		if len(v) != 43 || b64.EncodeToString(hash[:]) != challenge.Load() ||
			r.PostFormValue("redirect_uri") != callback || r.PostFormValue("grant_type") != "authorization_code" {
			t.Error("incorrect PKCE or code exchange")
		}
		cl := map[string]any{"iss": issuer.URL, "iat": now.Unix(), "exp": exp.Unix(), "aud": "web", "nonce": nonce.Load(), "sub": "user1", "preferred_username": "Alice"}
		switch r.PostFormValue("code") {
		case "nonce":
			cl["nonce"] = "different"
		case "aud":
			cl["aud"] = "api"
		case "azp":
			cl["azp"] = "other"
		case "expired":
			cl["exp"] = now.Unix()
		case "subject":
			delete(cl, "sub")
		case "down":
			w.WriteHeader(503)
			return
		case "valid":
		default:
			t.Error("wrong code")
		}
		json.NewEncoder(w).Encode(map[string]string{"id_token": k.sign(cl, nil)})
	})
	cfg := Config{Issuer: issuer.URL, Audience: "api", ClientID: "web", ClientSecret: secret,
		Scopes: []string{"profile", "groups"}, CookieSecret: randomValue(), PublicURL: origin}
	resolved := 0
	if secret != "" {
		cfg.Resolve = func(_ context.Context, raw string, cl map[string]any) (auth.Identity, error) {
			resolved++
			if raw == "" || cl["sub"] != "user1" {
				t.Error("resolver input")
			}
			return auth.Identity{ID: "directory1", User: "alice", Groups: []string{"dev"}, Person: true, Expires: exp.Add(time.Hour)}, nil
		}
	}
	replica := func() *Provider {
		p, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		p.now = func() time.Time { return now }
		return p
	}
	a, b := replica(), replica()
	start := httptest.NewRecorder()
	a.LoginHandler().ServeHTTP(start, httptest.NewRequest("GET", origin+"/login/?next=%2Fr%2Fbuild%3Fa%3Db", nil))
	loc, err := start.Result().Location()
	if err != nil {
		t.Fatal(err)
	}
	q := loc.Query()
	if loc.Path != "/authorize" || q.Get("client_id") != "web" || q.Get("scope") != "openid profile groups" ||
		q.Get("redirect_uri") != callback || q.Get("code_challenge_method") != "S256" || q.Get("response_type") != "code" ||
		q.Get("state") == "" || q.Get("nonce") == "" {
		t.Fatal("bad authorization request")
	}
	challenge.Store(q.Get("code_challenge"))
	nonce.Store(q.Get("nonce"))
	state := start.Result().Cookies()[0]
	if !state.Secure || !state.HttpOnly || state.SameSite != http.SameSiteLaxMode || state.MaxAge != 600 {
		t.Fatal("state cookie flags")
	}
	finish := func(code, value string, want int) *http.Response {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", callback+"?state="+value+"&code="+code, nil)
		r.AddCookie(state)
		b.LoginHandler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: %d %s, want %d", code, w.Code, w.Body, want)
		}
		return w.Result()
	}
	stateID := q.Get("state")
	finish("valid", "different", 400)
	b.now = func() time.Time { return now.Add(stateTTL) }
	finish("valid", stateID, 400)
	b.now = a.now
	if exchanges.Load() != 0 {
		t.Fatal("exchanged a code without valid state")
	}
	for _, code := range []string{"nonce", "aud", "azp", "expired", "subject"} {
		finish(code, stateID, 401)
	}
	finish("down", stateID, 503)
	res := finish("valid", stateID, 303)
	if res.Header.Get("Location") != "/r/build?a=b" || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("callback headers")
	}
	cookies := res.Cookies()
	if len(cookies) != 2 || cookies[0].MaxAge >= 0 || cookies[1].Name != sessionCookie || !cookies[1].Secure ||
		!cookies[1].HttpOnly || cookies[1].MaxAge != 3600 {
		t.Fatal("session cookie flags or expiry")
	}
	session := cookies[1]
	request := func(p *Provider, path string, c *http.Cookie, valid bool) auth.Identity {
		t.Helper()
		r := httptest.NewRequest("GET", origin+path, nil)
		r.AddCookie(c)
		id, err := p.Authenticate(t.Context(), r)
		if valid && (err != nil || id.User != "alice" || !id.Expires.Equal(exp)) || !valid && !errors.Is(err, auth.ErrUnauthenticated) {
			t.Fatalf("%s: %+v, %v", path, id, err)
		}
		return id
	}
	for _, p := range []*Provider{a, b} {
		id := request(p, "/", session, true)
		if secret != "" && (resolved != 1 || id.ID != "directory1" || len(id.Groups) != 1) {
			t.Fatal("directory lookup")
		}
	}
	request(a, "/mcp", session, false)
	request(a, "/wake", session, false)
	changed := *session
	changed.Value += "A"
	request(a, "/", &changed, false)
	cfg.CookieSecret = randomValue()
	request(replica(), "/", session, false)
	b.now = func() time.Time { return exp }
	request(b, "/", session, false)
	logout := httptest.NewRecorder()
	a.LoginHandler().ServeHTTP(logout, httptest.NewRequest("POST", origin+"/login/out", nil))
	if c := logout.Result().Cookies()[0]; c.Name != sessionCookie || c.MaxAge >= 0 {
		t.Fatal("logout")
	}
}

func TestBrowserSettings(t *testing.T) {
	t.Setenv("YAP_OIDC_ISSUER", "https://id.example")
	t.Setenv("YAP_OIDC_AUDIENCE", "api")
	t.Setenv("YAP_OIDC_CLIENT_ID", "")
	p, err := FromEnv()
	if err != nil || p.LoginHandler() != nil {
		t.Fatal("expected bearer only", err)
	}
	t.Setenv("YAP_OIDC_CLIENT_ID", "web")
	t.Setenv("YAP_OIDC_COOKIE_SECRET", "short")
	if _, err := FromEnvAt("https://yap.example"); err == nil {
		t.Fatal("short cookie secret")
	}
	t.Setenv("YAP_OIDC_COOKIE_SECRET", randomValue())
	t.Setenv("YAP_OIDC_SCOPES", "openid email")
	for _, u := range []string{"http://yap.example", "https://yap.example/path", ""} {
		if _, err := FromEnvAt(u); err == nil {
			t.Errorf("accepted origin %q", u)
		}
	}
	p, err = FromEnvAt("http://localhost:9000")
	if err != nil || p.login.scope != "openid email" || p.login.secure {
		t.Fatal("loopback settings", err)
	}
	if p.login.write(httptest.NewRecorder(), sessionCookie, auth.Identity{Groups: []string{strings.Repeat("x", 5000)}}, time.Hour) {
		t.Fatal("oversized session")
	}
}

func TestDiscoveryRecoveryAndConcurrentTabs(t *testing.T) {
	var calls atomic.Int32
	is := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		iss := "http://" + r.Host
		doc := map[string]string{"issuer": iss, "jwks_uri": iss + "/keys"}
		if calls.Add(1) > 1 {
			doc["authorization_endpoint"] = iss + "/authorize"
			doc["token_endpoint"] = iss + "/token"
		}
		json.NewEncoder(w).Encode(doc)
	}))
	defer is.Close()
	const origin = "https://yap.example"
	p, err := New(Config{Issuer: is.URL, ClientID: "web", CookieSecret: randomValue(), PublicURL: origin})
	if err != nil {
		t.Fatal(err)
	}
	handler := p.LoginHandler()
	jar, _ := cookiejar.New(nil)
	request := func(path string, want int) *http.Response {
		t.Helper()
		r := httptest.NewRequest("GET", origin+path, nil)
		for _, c := range jar.Cookies(r.URL) {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: %d want %d", path, w.Code, want)
		}
		res := w.Result()
		jar.SetCookies(r.URL, res.Cookies())
		return res
	}
	request("/login/", 503)
	var states []string
	for range 2 {
		u, err := request("/login/", 303).Location()
		if err != nil {
			t.Fatal(err)
		}
		states = append(states, u.Query().Get("state"))
	}
	// Finish the second tab first. An issuer refusal (401) must consume
	// only its own state. Missing or already consumed state gives 400.
	for _, state := range []string{states[1], states[0]} {
		path := "/login/callback?error=access_denied&state=" + state
		request(path, 401)
		request(path, 400)
	}
	if calls.Load() != 2 {
		t.Fatalf("discovery requests: %d", calls.Load())
	}
}
