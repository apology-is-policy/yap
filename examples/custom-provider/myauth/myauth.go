// Package myauth is an example identity provider. It trusts the username in
// the X-Example-User header when the request also carries a shared key in
// X-Example-Key, as an authenticating proxy in front of Yap might send them.
// A real provider checks a token against an identity service instead.
package myauth

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/apology-is-policy/yap/auth"
)

// Provider implements auth.Provider.
type Provider struct{ key string }

// New reads its settings from the environment, with its own prefix.
func New() *Provider { return &Provider{key: os.Getenv("MYAUTH_KEY")} }

// Authenticate implements auth.Provider.
func (p *Provider) Authenticate(ctx context.Context, r *http.Request) (auth.Identity, error) {
	if p.key == "" {
		// Our own failure, not the caller's: Yap answers 503.
		return auth.Identity{}, fmt.Errorf("%w: MYAUTH_KEY is not set", auth.ErrUnavailable)
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Example-Key")), []byte(p.key)) != 1 {
		return auth.Identity{}, auth.ErrUnauthenticated
	}
	user := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Example-User")))
	if user == "" {
		return auth.Identity{}, auth.ErrUnauthenticated
	}
	return auth.Identity{
		ID:      "example:" + user,
		User:    user,
		Name:    user,
		Person:  true,
		Expires: time.Now().Add(time.Hour),
	}, nil
}

// Challenge implements auth.Challenger.
func (p *Provider) Challenge(w http.ResponseWriter, r *http.Request) {
	http.Error(w, "sign in through the proxy", http.StatusUnauthorized)
}
