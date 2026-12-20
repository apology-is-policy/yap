package loopback_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/auth/authtest"
	"github.com/apology-is-policy/yap/auth/loopback"
)

func provider(t *testing.T) *loopback.Provider {
	t.Helper()
	p, err := loopback.New(loopback.Config{User: "Alice", Name: "Alice", Groups: []string{"Dev", "ops", "dev"}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func from(remote, host string, headers ...string) func(*http.Request) {
	return func(r *http.Request) {
		r.RemoteAddr = remote
		r.Host = host
		for i := 0; i+1 < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
	}
}

func TestConformance(t *testing.T) {
	authtest.Run(t, authtest.Harness{
		New:     func(t *testing.T) auth.Provider { return provider(t) },
		Valid:   from("127.0.0.1:41000", "127.0.0.1:8080"),
		Invalid: from("203.0.113.9:41000", "127.0.0.1:8080"),
	})
}

func TestAuthenticate(t *testing.T) {
	p := provider(t)
	var _ auth.Uncacheable = p
	var _ auth.Tokenless = p

	try := func(add func(*http.Request)) (auth.Identity, error) {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp", nil)
		add(r)
		return p.Authenticate(context.Background(), r)
	}

	id, err := try(from("127.0.0.1:50000", "127.0.0.1:8080"))
	if err != nil || id.ID != "loopback:alice" || id.User != "alice" || id.Name != "Alice" ||
		!id.Person || strings.Join(id.Groups, ",") != "dev,ops" {
		t.Fatalf("identity %+v, %v", id, err)
	}
	// Mutating the returned Groups slice does not change future identities.
	id.Groups[0] = "tampered"
	if again, err := try(from("127.0.0.1:50000", "127.0.0.1:8080")); err != nil || again.Groups[0] != "dev" {
		t.Fatalf("groups mutated: %+v, %v", again, err)
	}

	for name, add := range map[string]func(*http.Request){
		"IPv4 loopback":          from("127.0.0.2:9", "127.0.0.1:8080"),
		"IPv6 loopback":          from("[::1]:9", "[::1]:8080"),
		"IPv6 loopback with lo0": from("[::1%lo0]:9", "localhost:8080"),
		"IPv4-mapped IPv6":       from("[::ffff:127.0.0.1]:9", "localhost"),
		"same-origin browser":    from("127.0.0.1:9", "127.0.0.1:8080", "Sec-Fetch-Site", "same-origin", "Origin", "http://127.0.0.1:8080"),
		"direct browser nav":     from("127.0.0.1:9", "localhost:8080", "Sec-Fetch-Site", "none"),
	} {
		if _, err := try(add); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	for name, add := range map[string]func(*http.Request){
		"LAN peer":               from("10.0.0.7:9", "127.0.0.1:8080"),
		"empty remote":           from("", "127.0.0.1:8080"),
		"hostname in remote":     from("localhost:9", "127.0.0.1:8080"),
		"DNS rebinding Host":     from("127.0.0.1:9", "evil.example:8080"),
		"nip.io Host":            from("127.0.0.1:9", "127.0.0.1.nip.io:8080"),
		"empty Host":             from("127.0.0.1:9", ""),
		"unspecified Host":       from("127.0.0.1:9", "0.0.0.0:8080"),
		"cross-site Sec-Fetch":   from("127.0.0.1:9", "127.0.0.1:8080", "Sec-Fetch-Site", "cross-site"),
		"same-site other port":   from("127.0.0.1:9", "localhost:8080", "Sec-Fetch-Site", "same-site"),
		"foreign Origin":         from("127.0.0.1:9", "127.0.0.1:8080", "Origin", "https://evil.example"),
		"other localhost Origin": from("127.0.0.1:9", "localhost:8080", "Origin", "http://localhost:3000"),
		"null Origin":            from("127.0.0.1:9", "127.0.0.1:8080", "Origin", "null"),
	} {
		if _, err := try(add); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("%s: %v; want ErrUnauthenticated", name, err)
		}
	}
}

func TestConfigAndFromEnv(t *testing.T) {
	if _, err := loopback.New(loopback.Config{User: "   "}); err == nil {
		t.Error("empty user accepted")
	}
	if _, err := loopback.New(loopback.Config{User: strings.Repeat("a", 195)}); err == nil {
		t.Error("overlong user accepted")
	}
	t.Setenv("YAP_LOOPBACK_USER", " Alice ")
	t.Setenv("YAP_LOOPBACK_NAME", "Alice Example")
	t.Setenv("YAP_LOOPBACK_GROUPS", "eng:core, Tools ")
	p, err := loopback.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	id, err := p.Authenticate(context.Background(), r)
	if err != nil || id.User != "alice" || id.Name != "Alice Example" || strings.Join(id.Groups, ",") != "eng:core,tools" {
		t.Fatalf("FromEnv identity: %+v, %v", id, err)
	}
	// Without YAP_LOOPBACK_USER, FromEnv falls back to the OS account.
	t.Setenv("YAP_LOOPBACK_USER", "")
	t.Setenv("YAP_LOOPBACK_NAME", "")
	t.Setenv("YAP_LOOPBACK_GROUPS", "")
	if p, err := loopback.FromEnv(); err != nil || p == nil {
		t.Fatalf("FromEnv default OS user: %v, %v", p, err)
	}
}

func TestIsHost(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1:8080":   true,
		"127.0.0.1":        true,
		"[::1]:8080":       true,
		"[::1]":            true,
		"localhost:8080":   true,
		"LOCALHOST":        true,
		"":                 false,
		":8080":            false,
		"0.0.0.0:8080":     false,
		"[::]:8080":        false,
		"10.0.0.7:8080":    false,
		"yap.example:8080": false,
		"127.0.0.1.nip.io": false,
	} {
		if got := loopback.IsHost(host); got != want {
			t.Errorf("IsHost(%q) = %v; want %v", host, got, want)
		}
	}
}
