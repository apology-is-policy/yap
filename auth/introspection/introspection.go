// Package introspection is an identity provider for opaque bearer tokens. It
// asks the issuer's OAuth 2.0 token introspection endpoint (RFC 7662) about
// each token, and Yap caches the answer for at most 10 minutes or until the
// token expires: a token revoked at the issuer can work that much longer.
//
// Settings, from the environment:
//
//	YAP_INTROSPECTION_URL            the introspection endpoint; required
//	YAP_INTROSPECTION_CLIENT_ID      Yap's client ID at the issuer, for HTTP basic
//	YAP_INTROSPECTION_CLIENT_SECRET  authentication of its requests
//	YAP_INTROSPECTION_AUDIENCE       a value the token's aud must hold; recommended
//	YAP_INTROSPECTION_ID_CLAIM       the member with a stable, never reused key: sub
//	YAP_INTROSPECTION_USER_CLAIM     the member with the username: username
//	YAP_INTROSPECTION_GROUPS_CLAIM   the member with the groups: groups
//	YAP_INTROSPECTION_TOKEN_LOGIN    enable the browser token form (true or false)
//
// A member can also be a dotted path into nested objects. Every identity
// counts as a person.
package introspection

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/internal/claims"
)

// Config holds the provider's settings.
type Config struct {
	// URL is the introspection endpoint.
	URL string
	// ClientID and ClientSecret authenticate Yap at the endpoint with HTTP
	// basic authentication. Leave both empty if it needs none.
	ClientID, ClientSecret string
	// Audience, if set, must be in the token's aud.
	Audience string
	// The members of the answer that give the identity, by default sub,
	// username, name and groups.
	IDClaim, UserClaim, NameClaim, GroupsClaim string
	// TokenLogin enables the browser token form.
	TokenLogin bool
	// Client asks the endpoint. By default it times out after 10 seconds.
	Client *http.Client
}

// Provider checks bearer tokens at an introspection endpoint.
type Provider struct {
	cfg Config
	now func() time.Time
}

// FromEnv reads the settings from YAP_INTROSPECTION_* environment variables.
func FromEnv() (*Provider, error) {
	login := false
	if v := os.Getenv("YAP_INTROSPECTION_TOKEN_LOGIN"); v != "" {
		var err error
		if login, err = strconv.ParseBool(v); err != nil {
			return nil, errors.New("YAP_INTROSPECTION_TOKEN_LOGIN must be true or false")
		}
	}
	return New(Config{
		TokenLogin:   login,
		URL:          os.Getenv("YAP_INTROSPECTION_URL"),
		ClientID:     os.Getenv("YAP_INTROSPECTION_CLIENT_ID"),
		ClientSecret: os.Getenv("YAP_INTROSPECTION_CLIENT_SECRET"),
		Audience:     os.Getenv("YAP_INTROSPECTION_AUDIENCE"),
		IDClaim:      os.Getenv("YAP_INTROSPECTION_ID_CLAIM"),
		UserClaim:    os.Getenv("YAP_INTROSPECTION_USER_CLAIM"),
		GroupsClaim:  os.Getenv("YAP_INTROSPECTION_GROUPS_CLAIM"),
	})
}

// New returns a provider.
func New(cfg Config) (*Provider, error) {
	if cfg.URL == "" {
		return nil, errors.New("introspection provider: set YAP_INTROSPECTION_URL to the introspection endpoint")
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("introspection provider: %q is not a URL", cfg.URL)
	}
	if ip := net.ParseIP(u.Hostname()); u.Scheme != "https" &&
		!(u.Scheme == "http" && (u.Hostname() == "localhost" || ip != nil && ip.IsLoopback())) {
		return nil, fmt.Errorf("introspection provider: %s must be https, since it receives people's tokens", cfg.URL)
	}
	if (cfg.ClientID == "") != (cfg.ClientSecret == "") {
		return nil, errors.New("introspection provider: set both the client ID and the client secret, or neither")
	}
	def := func(s *string, v string) {
		if *s == "" {
			*s = v
		}
	}
	def(&cfg.IDClaim, "sub")
	def(&cfg.UserClaim, "username")
	def(&cfg.NameClaim, "name")
	def(&cfg.GroupsClaim, "groups")
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 10 * time.Second}
	}
	return &Provider{cfg: cfg, now: time.Now}, nil
}

func unavailable(format string, a ...any) error {
	return fmt.Errorf("%w: introspection: %s", auth.ErrUnavailable, fmt.Sprintf(format, a...))
}

func unauthenticated(format string, a ...any) error {
	return fmt.Errorf("%w: %s", auth.ErrUnauthenticated, fmt.Sprintf(format, a...))
}

var login = auth.TokenLogin{CookieName: "yap_introspection"}

// LoginHandler implements auth.Login.
func (p *Provider) LoginHandler() http.Handler {
	if !p.cfg.TokenLogin {
		return nil
	}
	return login.Handler(p)
}

func (p *Provider) token(r *http.Request) (string, bool) {
	if p.cfg.TokenLogin {
		return login.Token(r)
	}
	return auth.Bearer(r)
}

// CacheKey implements auth.CacheKey.
func (p *Provider) CacheKey(r *http.Request) string {
	tok, _ := p.token(r)
	return tok
}

// Authenticate implements auth.Provider.
func (p *Provider) Authenticate(ctx context.Context, r *http.Request) (auth.Identity, error) {
	tok, ok := p.token(r)
	if !ok {
		return auth.Identity{}, auth.ErrUnauthenticated
	}
	form := url.Values{"token": {tok}, "token_type_hint": {"access_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.URL, strings.NewReader(form.Encode()))
	if err != nil {
		return auth.Identity{}, unavailable("%v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if p.cfg.ClientID != "" {
		// RFC 6749 section 2.3.1: both are form-encoded first.
		req.SetBasicAuth(url.QueryEscape(p.cfg.ClientID), url.QueryEscape(p.cfg.ClientSecret))
	}
	res, err := p.cfg.Client.Do(req)
	if err != nil {
		// The error names the endpoint, never the token, which is in the body.
		return auth.Identity{}, unavailable("%v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		// 401 and 403 here mean Yap's own client credentials are wrong, not
		// the person's token.
		return auth.Identity{}, unavailable("the endpoint answered %s", res.Status)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	if err != nil {
		return auth.Identity{}, unavailable("%v", err)
	}
	if len(body) > 1<<20 {
		return auth.Identity{}, unavailable("the answer is larger than 1 MiB")
	}
	cl, err := claims.Parse(body)
	if err != nil {
		return auth.Identity{}, unavailable("the answer is not JSON: %v", err)
	}
	if active, _ := cl["active"].(bool); !active {
		return auth.Identity{}, unauthenticated("the token is not active")
	}
	now := p.now()
	exp, hasExp, err := cl.Time("exp")
	switch {
	case err != nil:
		return auth.Identity{}, unavailable("%v", err)
	case hasExp && !now.Before(exp):
		return auth.Identity{}, unauthenticated("the token expired at %s", exp.UTC().Format(time.RFC3339))
	}
	if nbf, ok, _ := cl.Time("nbf"); ok && now.Add(time.Minute).Before(nbf) {
		return auth.Identity{}, unauthenticated("the token is not valid before %s", nbf.UTC().Format(time.RFC3339))
	}
	if a := p.cfg.Audience; a != "" && !cl.HasAudience(a) {
		return auth.Identity{}, unauthenticated("the token is not for %q", a)
	}
	id, err := cl.Identity(claims.Names{ID: p.cfg.IDClaim, User: p.cfg.UserClaim, Name: p.cfg.NameClaim, Groups: p.cfg.GroupsClaim})
	if err != nil {
		return auth.Identity{}, err
	}
	id.Expires = exp
	return id, nil
}
