// Package loopback is an identity provider for running Yap on one person's
// machine without tokens. It accepts only connections on a loopback address,
// with a loopback Host header and without cross-origin browser headers, and
// signs every request in as the configured user.
//
// Anyone who can reach Yap's port on the machine is that user, so do not use
// it on a shared machine or expose the port beyond loopback.
//
// Settings, from the environment:
//
//	YAP_LOOPBACK_USER    the username; the operating-system user by default
//	YAP_LOOPBACK_NAME    the display name; the username by default
//	YAP_LOOPBACK_GROUPS  the groups, comma-separated, optional
//
// The username is also the person's ID, so a renamed person is a new person.
package loopback

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/user"
	"slices"
	"strings"

	"github.com/apology-is-policy/yap/auth"
)

// Config holds the provider's settings.
type Config struct {
	// User is the username. Required.
	User string
	// Name is the display name; User by default.
	Name string
	// Groups are the person's groups.
	Groups []string
}

// Provider trusts loopback connections as a single local person.
type Provider struct{ id auth.Identity }

// FromEnv reads the settings from YAP_LOOPBACK_* environment variables,
// falling back to the operating-system user when YAP_LOOPBACK_USER is unset.
func FromEnv() (*Provider, error) {
	u := strings.TrimSpace(os.Getenv("YAP_LOOPBACK_USER"))
	if u == "" {
		u = osUser()
	}
	var groups []string
	for g := range strings.SplitSeq(os.Getenv("YAP_LOOPBACK_GROUPS"), ",") {
		if g = strings.TrimSpace(g); g != "" {
			groups = append(groups, g)
		}
	}
	return New(Config{
		User:   u,
		Name:   os.Getenv("YAP_LOOPBACK_NAME"),
		Groups: groups,
	})
}

func osUser() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		s := u.Username
		if i := strings.LastIndexAny(s, `\/`); i >= 0 {
			s = s[i+1:]
		}
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	for _, k := range []string{"USER", "USERNAME"} {
		if s := strings.TrimSpace(os.Getenv(k)); s != "" {
			return s
		}
	}
	return ""
}

// New returns a provider.
func New(cfg Config) (*Provider, error) {
	u := strings.ToLower(strings.TrimSpace(cfg.User))
	if u == "" {
		return nil, errors.New("loopback provider: set YAP_LOOPBACK_USER")
	}
	id := "loopback:" + u
	if len(id) > 200 {
		return nil, errors.New("loopback provider: the username is too long")
	}
	display := strings.TrimSpace(cfg.Name)
	if display == "" {
		display = u
	}
	var groups []string
	for _, g := range cfg.Groups {
		if g = strings.ToLower(strings.TrimSpace(g)); g != "" {
			groups = append(groups, g)
		}
	}
	slices.Sort(groups)
	groups = slices.Compact(groups)
	return &Provider{id: auth.Identity{
		ID:     id,
		User:   u,
		Name:   display,
		Person: true,
		Groups: groups,
	}}, nil
}

// Uncacheable implements auth.Uncacheable: the identity does not come from the
// Authorization header.
func (p *Provider) Uncacheable() {}

// Tokenless implements auth.Tokenless: wake scripts need no bearer token.
func (p *Provider) Tokenless() {}

// IsHost reports whether hostport (with or without a port) names localhost or
// a loopback IP address.
func IsHost(hostport string) bool {
	if hostport == "" {
		return false
	}
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		if strings.HasPrefix(hostport, "[") && strings.HasSuffix(hostport, "]") {
			host = hostport[1 : len(hostport)-1]
		} else {
			host = hostport
		}
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return a.Unmap().WithZone("").IsLoopback()
}

func isLoopbackAddr(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return a.Unmap().WithZone("").IsLoopback()
}

// Authenticate implements auth.Provider.
func (p *Provider) Authenticate(_ context.Context, r *http.Request) (auth.Identity, error) {
	if !isLoopbackAddr(r.RemoteAddr) {
		return auth.Identity{}, fmt.Errorf("%w: the connection is not on loopback", auth.ErrUnauthenticated)
	}
	if !IsHost(r.Host) {
		return auth.Identity{}, fmt.Errorf("%w: Host %q is not loopback", auth.ErrUnauthenticated, r.Host)
	}
	if sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); sfs != "" &&
		!strings.EqualFold(sfs, "same-origin") && !strings.EqualFold(sfs, "none") {
		return auth.Identity{}, fmt.Errorf("%w: cross-origin browser request (%s)", auth.ErrUnauthenticated, sfs)
	}
	if orig := strings.TrimSpace(r.Header.Get("Origin")); orig != "" {
		u, err := url.Parse(orig)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !strings.EqualFold(u.Host, r.Host) {
			return auth.Identity{}, fmt.Errorf("%w: cross-origin request from %q", auth.ErrUnauthenticated, orig)
		}
	}
	id := p.id
	id.Groups = append([]string(nil), p.id.Groups...)
	return id, nil
}
