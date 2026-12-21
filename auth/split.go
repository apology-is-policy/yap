package auth

import (
	"context"
	"net/http"
)

// CacheKey selects the credential that fully determines Authenticate's
// answer. Return "" to bypass the cache. Yap hashes the result and stores
// only the hash. Uncacheable always takes precedence.
type CacheKey interface {
	CacheKey(*http.Request) string
}

// CredentialKey applies a provider's cache policy. The default is to cache
// only requests with an Authorization header.
func CredentialKey(p Provider, r *http.Request) string {
	if _, no := p.(Uncacheable); no {
		return ""
	}
	if k, ok := p.(CacheKey); ok {
		return k.CacheKey(r)
	}
	return r.Header.Get("Authorization")
}

// Split uses api for MCP, wake and requests with Authorization. It uses
// browser for sign-in and other requests. Both providers must map a person
// to the same stable ID. A failed credential never falls back to the other.
func Split(api, browser Provider) Provider {
	return &split{api, browser}
}

type split struct {
	api, browser Provider
}

// APIProvider returns the provider responsible for API metadata and wake.
func APIProvider(p Provider) Provider {
	if s, ok := p.(*split); ok {
		return s.api
	}
	return p
}

// BrowserRequest reports whether a provider may use a browser cookie.
// API endpoints and requests with Authorization always use API credentials.
func BrowserRequest(r *http.Request) bool {
	return r.URL.Path != "/mcp" && r.URL.Path != "/wake" && len(r.Header.Values("Authorization")) == 0
}

func (s *split) route(r *http.Request) (Provider, string) {
	if !BrowserRequest(r) {
		return s.api, "api:"
	}
	return s.browser, "browser:"
}

func (s *split) Authenticate(ctx context.Context, r *http.Request) (Identity, error) {
	p, _ := s.route(r)
	return p.Authenticate(ctx, r)
}

func (s *split) CacheKey(r *http.Request) string {
	p, prefix := s.route(r)
	if k := CredentialKey(p, r); k != "" {
		return prefix + k
	}
	return ""
}

func (s *split) LoginHandler() http.Handler {
	if l, ok := s.browser.(Login); ok {
		return l.LoginHandler()
	}
	return nil
}

func (s *split) Challenge(w http.ResponseWriter, r *http.Request) {
	p, _ := s.route(r)
	if ch, ok := p.(Challenger); ok {
		ch.Challenge(w, r)
		return
	}
	w.Header().Set("WWW-Authenticate", `Bearer realm="yap"`)
	http.Error(w, "missing or invalid credential", http.StatusUnauthorized)
}
