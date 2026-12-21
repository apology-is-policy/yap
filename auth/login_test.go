package auth_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/apology-is-policy/yap/auth"
)

func TestSafeNext(t *testing.T) {
	for _, raw := range []string{"", "https://example.org/", "//example.org", `/\example.org`, "/%2fexample.org", "/%5cexample.org", "/%0a/example.org"} {
		if got := auth.SafeNext(raw); got != "/" {
			t.Errorf("SafeNext(%q) = %q", raw, got)
		}
	}
	const local = "/search?q=a%2Fb&before=11"
	if got := auth.SafeNext(local); got != local {
		t.Errorf("local destination = %q", got)
	}
}

type provider struct{ auth.TokenLogin }

func (p provider) Authenticate(_ context.Context, r *http.Request) (auth.Identity, error) {
	if value, ok := p.Token(r); ok {
		return auth.Identity{ID: value, User: value}, nil
	}
	return auth.Identity{}, auth.ErrUnauthenticated
}

type alwaysCheck struct{ provider }

func (alwaysCheck) Uncacheable() {}

func TestSplitCacheKeys(t *testing.T) {
	r := httptest.NewRequest("GET", "/names", nil)
	r.AddCookie(&http.Cookie{Name: "yap_token", Value: "same"})
	p := auth.Split(provider{}, provider{})
	browser := auth.CredentialKey(p, r)
	if browser == "" || auth.CredentialKey(auth.Split(provider{}, alwaysCheck{}), r) != "" {
		t.Fatal("browser cache policy")
	}
	r.Header.Set("Authorization", "Bearer same")
	api := auth.CredentialKey(p, r)
	if api == "" || api == browser || auth.CredentialKey(auth.Split(alwaysCheck{}, provider{}), r) != "" {
		t.Fatal("API cache policy")
	}
	r.Header.Set("Authorization", "Basic other")
	if auth.CredentialKey(p, r) != "" {
		t.Fatal("unexpected cookie fallback")
	}
}
