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
		"ldap": "the built-in ones are oidc, introspection, header and token",
	} {
		p, err := builtinProvider(name)
		if p != nil || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s without settings: %v, %v; want an error naming %s", name, p, err, want)
		}
	}
	tf := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(tf, []byte("a1b2c3d4e5f60718293a4b5c6d7e8f90 alice\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YAP_OIDC_ISSUER", "https://login.example")
	t.Setenv("YAP_INTROSPECTION_URL", "https://login.example/introspect")
	t.Setenv("YAP_HEADER_TRUSTED", "10.0.0.7")
	t.Setenv("YAP_TOKEN_FILE", tf)
	for _, name := range []string{"oidc", "introspection", "header", "token"} {
		if p, err := builtinProvider(name); p == nil || err != nil {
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
