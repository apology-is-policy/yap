// Package myauth is an example identity provider. It trusts the username in
// the X-Example-User header when the request also carries a shared key in
// X-Example-Key, as an authenticating proxy in front of Yap might send them.
// A real provider checks a token against an identity service instead.
package myauth

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/apology-is-policy/yap/auth"
)

// Provider implements auth.Provider.
type Provider struct{ key string }

// New reads its settings from the environment, with its own prefix. Yap calls
// it when the server starts; an error stops the server.
func New() (auth.Provider, error) {
	key := os.Getenv("MYAUTH_KEY")
	if key == "" {
		return nil, errors.New("myauth: set MYAUTH_KEY")
	}
	return &Provider{key: key}, nil
}

// Authenticate implements auth.Provider. A provider that asks an identity
// service returns an error wrapping auth.ErrUnavailable when the service
// cannot be reached, and Yap answers 503.
func (p *Provider) Authenticate(ctx context.Context, r *http.Request) (auth.Identity, error) {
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
