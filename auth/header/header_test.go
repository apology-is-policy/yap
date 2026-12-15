package header

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/auth/authtest"
)

func provider(t *testing.T, trusted string) *Provider {
	t.Helper()
	pre, err := ParsePrefixes(trusted)
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(Config{Trusted: pre})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func from(addr string, headers ...string) func(*http.Request) {
	return func(r *http.Request) {
		r.RemoteAddr = addr
		for i := 0; i+1 < len(headers); i += 2 {
			r.Header.Add(headers[i], headers[i+1])
		}
	}
}

func TestConformance(t *testing.T) {
	authtest.Run(t, authtest.Harness{
		New:   func(t *testing.T) auth.Provider { return provider(t, "10.0.0.0/24, 127.0.0.1") },
		Valid: from("10.0.0.7:41000", "X-Forwarded-User", "Alice", "X-Forwarded-Groups", "Dev, ops"),
		// The same headers, sent straight to Yap instead of through the proxy.
		Invalid: from("203.0.113.9:41000", "X-Forwarded-User", "alice"),
	})
}

func TestAuthenticate(t *testing.T) {
	p := provider(t, "10.0.0.0/24, 127.0.0.1, fd00::/8")
	var _ auth.Uncacheable = p
	try := func(add func(*http.Request)) (auth.Identity, error) {
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		add(r)
		return p.Authenticate(context.Background(), r)
	}
	id, err := try(from("10.0.0.7:1", "X-Forwarded-User", " Alice ", "X-Forwarded-Groups", "Dev,eng:platform", "X-Forwarded-Groups", "ops"))
	if err != nil || id.ID != "header:alice" || id.User != "alice" || strings.Join(id.Groups, ",") != "dev,eng:platform,ops" {
		t.Errorf("identity %+v, %v", id, err)
	}
	for name, addr := range map[string]string{
		"loopback": "127.0.0.1:5", "IPv4-mapped IPv6": "[::ffff:10.0.0.9]:5", "IPv6 with a zone": "[fd00::1%eth0]:5",
	} {
		if _, err := try(from(addr, "X-Forwarded-User", "alice")); err != nil {
			t.Errorf("%s (%s): %v", name, addr, err)
		}
	}
	for name, add := range map[string]func(*http.Request){
		"outside the prefix":   from("10.0.1.7:1", "X-Forwarded-User", "alice"),
		"another loopback":     from("127.0.0.2:1", "X-Forwarded-User", "alice"),
		"no user header":       from("10.0.0.7:1"),
		"an empty user header": from("10.0.0.7:1", "X-Forwarded-User", " "),
		"two user headers":     from("10.0.0.7:1", "X-Forwarded-User", "alice", "X-Forwarded-User", "root"),
		"no address":           from("", "X-Forwarded-User", "alice"),
	} {
		if _, err := try(add); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("%s: %v; want ErrUnauthenticated", name, err)
		}
	}
}

func TestConfig(t *testing.T) {
	if _, err := ParsePrefixes("10.0.0.0/33"); err == nil {
		t.Error("10.0.0.0/33 parsed")
	}
	if _, err := ParsePrefixes("proxy.internal"); err == nil {
		t.Error("a host name parsed")
	}
	for _, s := range []string{"", "0.0.0.0/0", "::/0"} {
		pre, err := ParsePrefixes(s)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := New(Config{Trusted: pre}); err == nil {
			t.Errorf("New with trusted %q: no error", s)
		}
	}
	p := provider(t, "10.0.0.9/24")
	if got := p.cfg.Trusted[0].String(); got != "10.0.0.0/24" {
		t.Errorf("prefix %s; want 10.0.0.0/24", got)
	}
}
