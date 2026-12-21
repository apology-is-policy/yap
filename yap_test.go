package yap

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/auth/token"
	"github.com/apology-is-policy/yap/server"
)

func run(t *testing.T, np NewProvider, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := Run(t.Context(), args, &out, &errb, np)
	return code, out.String(), errb.String()
}

func TestProviderBuiltOnlyToServe(t *testing.T) {
	called := false
	np := func() (auth.Provider, error) {
		called = true
		return nil, errors.New("myauth: set MYAUTH_KEY")
	}
	if code, out, _ := run(t, np, "version"); code != 0 || !strings.HasPrefix(out, "yap ") {
		t.Fatalf("version: %d %q", code, out)
	}
	if code, out, _ := run(t, np, "help"); code != 0 || !strings.Contains(out, "yap serve") {
		t.Fatalf("help: %d %q", code, out)
	}
	if called {
		t.Fatal("version or help built the provider")
	}
	store := "sqlite:" + filepath.Join(t.TempDir(), "y.db")
	code, _, errs := run(t, np, "serve", "--listen", "127.0.0.1:0", "--store", store)
	if code != 1 || !strings.Contains(errs, "identity provider: myauth: set MYAUTH_KEY") {
		t.Fatalf("serve with a failing provider: %d %q", code, errs)
	}
	nothing := func() (auth.Provider, error) { return nil, nil }
	if code, _, errs := run(t, nothing, "serve", "--store", store); code != 1 || !strings.Contains(errs, "no provider") {
		t.Fatalf("serve with no provider: %d %q", code, errs)
	}
	if code, _, errs := run(t, nil, "serve", "--store", store, "--auth", ""); code != 1 || !strings.Contains(errs, "--auth") {
		t.Fatalf("serve without --auth: %d %q", code, errs)
	}
	if code, _, errs := run(t, nil, "serve", "--store", store, "--auth", "ldap"); code != 1 || !strings.Contains(errs, "token") {
		t.Fatalf("serve with an unknown --auth: %d %q", code, errs)
	}
	if code, _, errs := run(t, nil, "serve", "--auth", "token", "--wake-token-cmd", "a\nb"); code != 1 || !strings.Contains(errs, "one line") {
		t.Fatalf("a token command of two lines: %d %q", code, errs)
	}
}

// TestBuiltinProviders: each built-in provider says which setting it misses,
// and is built when it has them.
func TestBuiltinProviders(t *testing.T) {
	for _, k := range []string{"YAP_OIDC_ISSUER", "YAP_INTROSPECTION_URL", "YAP_HEADER_TRUSTED", "YAP_TOKEN_FILE"} {
		t.Setenv(k, "")
	}
	for name, want := range map[string]string{
		"oidc": "YAP_OIDC_ISSUER", "introspection": "YAP_INTROSPECTION_URL",
		"header": "YAP_HEADER_TRUSTED", "token": "YAP_TOKEN_FILE",
		"ldap": "the built-in ones are oidc, introspection, header, token and loopback",
	} {
		p, err := builtinProvider(name, "https://yap.example")
		if p != nil || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s without settings: %v, %v; want an error naming %s", name, p, err, want)
		}
	}
	// loopback defaults to the OS user when YAP_LOOPBACK_USER is unset.
	t.Setenv("YAP_LOOPBACK_USER", "")
	if p, err := builtinProvider("loopback", "http://localhost"); p == nil || err != nil {
		t.Errorf("loopback with default user: %v, %v", p, err)
	}
	tf := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(tf, []byte("a1b2c3d4e5f60718293a4b5c6d7e8f90 alice\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YAP_OIDC_ISSUER", "https://login.example")
	t.Setenv("YAP_INTROSPECTION_URL", "https://login.example/introspect")
	t.Setenv("YAP_HEADER_TRUSTED", "10.0.0.7")
	t.Setenv("YAP_TOKEN_FILE", tf)
	t.Setenv("YAP_LOOPBACK_USER", "alice")
	for _, name := range []string{"oidc", "introspection", "header", "token", "loopback"} {
		if p, err := builtinProvider(name, "https://yap.example"); p == nil || err != nil {
			t.Errorf("%s with its settings: %v, %v", name, p, err)
		}
	}
}

func TestCheckPublicURL(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://yap.example":     true,
		"http://127.0.0.1:8080":   true,
		"http://[::1]:8080":       true,
		"http://localhost:8080":   true,
		"http://yap.example":      false,
		"ftp://yap.example":       false,
		"yap.example":             false,
		"http://127.0.0.1.nip.io": false,
	} {
		if err := checkPublicURL(raw); (err == nil) != ok {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func TestFileFlags(t *testing.T) {
	for in, want := range map[string]int64{"1G": 1 << 30, "500m": 500 << 20, " 64K ": 64 << 10, "1000": 1000,
		"0": 0, "-1": 0, "1T": 0, "G": 0, "1.5G": 0, "": 0, "99999999999G": 0} {
		got, err := parseSize(in)
		if got != want || (err == nil) != (want > 0) {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for raw, ok := range map[string]bool{
		"": true, "http://10.0.0.7:8080": true, "https://yap-1.example:8443/": true,
		"10.0.0.7:8080": false, "ftp://x": false, "http://x/path": false, "http://x?q=1": false, "http://u:p@x": false,
	} {
		if err := checkRelayURL(raw); (err == nil) != ok {
			t.Errorf("checkRelayURL(%q): %v", raw, err)
		}
	}
	if code, _, errb := run(t, nil, "serve", "--file-max", "lots"); code != 2 || !strings.Contains(errb, "--file-max") {
		t.Fatalf("bad --file-max: %d %s", code, errb)
	}
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

// TestServe runs the command as an operator would, with a provider built by
// MainFunc's function and a token command for wake set-up.
func TestServe(t *testing.T) {
	dir := t.TempDir()
	tf := filepath.Join(dir, "tokens")
	os.WriteFile(tf, []byte("tok-alice-0123456789 alice\n"), 0o600)
	np := func() (auth.Provider, error) { return token.Load(tf) }
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	var errb bytes.Buffer
	go func() {
		done <- Run(ctx, []string{"serve", "--listen", addr, "--store", "sqlite:" + filepath.Join(dir, "y.db"),
			"--wake-token-cmd", "idtool token"}, &bytes.Buffer{}, &errb, np)
	}()
	defer func() {
		cancel()
		select {
		case code := <-done:
			if code != 0 {
				t.Errorf("exit %d", code)
			}
		case <-time.After(10 * time.Second):
			t.Error("serve did not stop")
		}
	}()
	url := "http://" + addr
	for i := 0; ; i++ {
		res, err := http.Get(url + "/healthz")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				break
			}
		}
		if i == 100 {
			t.Fatalf("not serving: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	s, err := c.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   url + "/mcp",
		HTTPClient: &http.Client{Transport: bearer("tok-alice-0123456789")},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "wake_setup", Arguments: map[string]any{"me": "rev", "client": "claude"}})
	if err != nil || res.IsError {
		t.Fatalf("wake_setup: %v %v", err, res)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, `"YAP_TOKEN_CMD": "idtool token"`) || !strings.Contains(text, url+"/yap-wake.mjs") {
		t.Fatalf("wake_setup:\n%s", text)
	}
}

func TestServeLoopback(t *testing.T) {
	dir := t.TempDir()
	store := "sqlite:" + filepath.Join(dir, "y.db")
	t.Setenv("YAP_LOOPBACK_USER", "alice")
	for _, badListen := range []string{"0.0.0.0:8080", ":8080", "10.0.0.7:8080"} {
		code, _, errs := run(t, nil, "serve", "--auth", "loopback", "--listen", badListen, "--url", "http://127.0.0.1:8080", "--store", store)
		if code != 1 || !strings.Contains(errs, "must be a loopback address") {
			t.Fatalf("loopback on %s: %d %q", badListen, code, errs)
		}
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{"serve", "--auth", "loopback", "--listen", addr, "--store", store},
			&bytes.Buffer{}, &bytes.Buffer{}, nil)
	}()
	defer func() {
		cancel()
		select {
		case code := <-done:
			if code != 0 {
				t.Errorf("exit %d", code)
			}
		case <-time.After(10 * time.Second):
			t.Error("serve did not stop")
		}
	}()
	url := "http://" + addr
	for i := 0; ; i++ {
		res, err := http.Get(url + "/healthz")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				break
			}
		}
		if i == 100 {
			t.Fatalf("not serving: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Explorer works without any token or sign-in cookie.
	res, err := http.Get(url + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("explorer GET /: %d", res.StatusCode)
	}
	// Cross-origin browser request is refused with 401.
	req, _ := http.NewRequest("GET", url+"/wake?me=gemini&session=s1&waiter=1-aa", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	crossRes, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	crossRes.Body.Close()
	if crossRes.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cross-site /wake: %d; want 401", crossRes.StatusCode)
	}
	// MCP connects without an Authorization header.
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	s, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: url + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	out, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "who", Arguments: map[string]any{"me": "gemini"}})
	if err != nil || out.IsError {
		t.Fatalf("who: %v %v", err, out)
	}
	if got := out.Content[0].(*mcp.TextContent).Text; !strings.Contains(got, "@alice") || !strings.Contains(got, "@gemini") {
		t.Fatalf("who:\n%s", got)
	}
}

type customExt struct{}

func (customExt) Name() string         { return "tickets" }
func (customExt) Title() string        { return "Tickets" }
func (customExt) Instructions() string { return "Tickets\n- ticket_ping checks the internal queue." }

type pingIn struct {
	Me string `json:"me"`
}

func (p pingIn) Who() string { return p.Me }

func (customExt) Tools(_ *mcp.Server, t *server.ExtTools) {
	server.AddExtTool(t, &mcp.Tool{Name: "ticket_ping", Annotations: server.ReadsAnnotation(), Description: "Ping internal tickets"},
		func(_ context.Context, me string, _ pingIn) (string, error) {
			return "pong for @" + me, nil
		})
}

func (customExt) Routes(r *server.ExtRouter) {
	r.Get("/", func(w http.ResponseWriter, req *http.Request, v server.Viewer) {
		r.Render(w, req, v, "Internal workflow", `<section class="card"><p>Internal tickets active.</p></section>`)
	})
}

func TestServeExtensions(t *testing.T) {
	if code, _, errb := run(t, nil, "serve", "--ext", "unknown"); code != 2 || !strings.Contains(errb, "roadmaps and bays") {
		t.Fatalf("bad --ext: %d %q", code, errb)
	}

	dir := t.TempDir()
	store := "sqlite:" + filepath.Join(dir, "y.db")
	t.Setenv("YAP_LOOPBACK_USER", "alice")
	t.Setenv("YAP_BAYS", "mac:Apple M2 8 GiB;tlc:TLC checker")

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{"serve", "--auth", "loopback", "--listen", addr, "--store", store, "--ext", "roadmaps,bays"},
			&bytes.Buffer{}, &bytes.Buffer{}, nil, WithExtension(customExt{}))
	}()
	defer func() {
		cancel()
		select {
		case code := <-done:
			if code != 0 {
				t.Errorf("exit %d", code)
			}
		case <-time.After(10 * time.Second):
			t.Error("serve did not stop")
		}
	}()
	url := "http://" + addr
	for i := 0; ; i++ {
		res, err := http.Get(url + "/healthz")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				break
			}
		}
		if i == 100 {
			t.Fatalf("not serving: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	s, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: url + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// All three extensions' tools and instructions are active and under 4,096 bytes.
	inst := s.InitializeResult().Instructions
	if len(inst) > 4096 || !strings.Contains(inst, "Roadmaps") || !strings.Contains(inst, "Workstation bays") || !strings.Contains(inst, "Tickets") {
		t.Fatalf("instructions (%d bytes):\n%s", len(inst), inst)
	}
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "ticket_ping", Arguments: map[string]any{"me": "gemini"}})
	if err != nil || res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "pong for @gemini") {
		t.Fatalf("ticket_ping: %v %v", err, res)
	}
	res, err = s.CallTool(ctx, &mcp.CallToolParams{Name: "bays", Arguments: map[string]any{"me": "gemini"}})
	if err != nil || res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "Apple M2 8 GiB") {
		t.Fatalf("bays: %v %v", err, res)
	}

	// All three rail pages render in the explorer.
	for path, want := range map[string]string{
		"/x/roadmaps": "No roadmaps posted yet",
		"/x/bays":     "TLC checker",
		"/x/tickets":  "Internal tickets active.",
	} {
		resp, err := http.Get(url + path)
		if err != nil {
			t.Fatal(err)
		}
		b := new(bytes.Buffer)
		b.ReadFrom(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(b.String(), want) || !strings.Contains(b.String(), `href="/x/tickets"`) {
			t.Fatalf("GET %s: %d\n%s", path, resp.StatusCode, b.String())
		}
	}
}
