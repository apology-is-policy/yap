package myauth_test

import (
	"net/http"
	"testing"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/auth/authtest"

	"example.org/custom-provider/myauth"
)

// TestConformance checks the provider against the contract of package auth.
// A provider that asks an identity service also sets Down, with a fake
// service such as an httptest.Server that it can stop.
func TestConformance(t *testing.T) {
	t.Setenv("MYAUTH_KEY", "proxy-key")
	headers := func(key, user string) func(*http.Request) {
		return func(r *http.Request) {
			r.Header.Set("X-Example-Key", key)
			r.Header.Set("X-Example-User", user)
		}
	}
	authtest.Run(t, authtest.Harness{
		New: func(t *testing.T) auth.Provider {
			p, err := myauth.New()
			if err != nil {
				t.Fatal(err)
			}
			return p
		},
		Valid:   headers("proxy-key", "Alice"),
		Invalid: headers("guessed", "alice"),
	})
}
