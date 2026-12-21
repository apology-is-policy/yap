// Package auth defines how Yap learns who is calling.
//
// An identity provider is any value that implements [Provider]. Yap calls it at
// the front of every request to /mcp, /wake and the chat explorer. Providers are
// linked into the binary at build time; see the package yap documentation.
package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
)

// Identity is what a provider knows about the caller.
type Identity struct {
	// ID is a stable key, for example a directory UUID. It is never shown and
	// never reused for another person. Yap refers to people by ID, so a
	// username can change without losing anything.
	ID string
	// User is the username, lowercase. It is the person's reserved name and
	// handle in Yap.
	User string
	// Name is the display name, optional.
	Name string
	// Person is false for service accounts and workloads.
	Person bool
	// Groups are lowercase. They are matched against group: entries of the
	// policy file.
	Groups []string
	// Expires is when the credential ends. Yap caches an identity until then
	// at the latest. The zero time means the provider gives no expiry.
	Expires time.Time
}

var (
	// ErrUnauthenticated means the credential is missing or invalid. Yap
	// answers HTTP 401.
	ErrUnauthenticated = errors.New("missing or invalid credential")
	// ErrUnavailable means the identity service could not be reached or
	// failed. Yap answers HTTP 503, so clients don't ask their people to sign
	// in again.
	ErrUnavailable = errors.New("identity service unavailable")
)

// Provider authenticates every request: MCP, wake and explorer.
//
// Authenticate returns an error that wraps ErrUnauthenticated or
// ErrUnavailable. Any other error is treated as ErrUnavailable.
type Provider interface {
	Authenticate(ctx context.Context, r *http.Request) (Identity, error)
}

// The interfaces below are optional. Yap checks for them with type assertions.

// Challenger writes the response to a missing or invalid credential: a
// WWW-Authenticate header for MCP clients, a redirect for browsers. Without
// it, Yap answers 401 with a plain Bearer challenge.
type Challenger interface {
	Challenge(w http.ResponseWriter, r *http.Request)
}

// ResourceMetadata is served at /.well-known/oauth-protected-resource (RFC
// 9728), so MCP clients can find the authorization server.
type ResourceMetadata interface {
	ProtectedResource() map[string]any
}

// Login serves /login/ for browser sign-in, such as an SSO redirect and its
// callback. LoginHandler returns nil when browser sign-in is disabled.
type Login interface {
	LoginHandler() http.Handler
}

// Uncacheable marks a provider whose identities do not come from the
// Authorization header alone, such as one that trusts headers set by a proxy.
// Yap then calls Authenticate on every request instead of caching the
// identity under a hash of that header.
type Uncacheable interface {
	Uncacheable()
}

// Tokenless marks a provider that uses no bearer token, such as one that
// trusts connections on loopback. wake_setup then omits the token step when no
// wake token command is configured.
type Tokenless interface {
	Tokenless()
}

// Bearer returns the bearer token of a request's Authorization header.
func Bearer(r *http.Request) (string, bool) {
	scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	tok = strings.TrimSpace(tok)
	return tok, tok != ""
}
