// Package header is an identity provider for Yap behind an authenticating
// reverse proxy. It trusts the username and groups in headers that the proxy
// sets, but only on connections from the proxy's own addresses. Anyone who can
// reach Yap from one of those addresses can claim any identity, so list only
// the proxy, and make sure the proxy removes these headers from what its
// clients send.
//
// Settings, from the environment:
//
//	YAP_HEADER_TRUSTED  the proxy's addresses, comma-separated: 10.0.0.7 or
//	                    10.0.0.0/24; required
//	YAP_HEADER_USER     the header with the username: X-Forwarded-User
//	YAP_HEADER_GROUPS   the header with the groups, comma-separated:
//	                    X-Forwarded-Groups
//
// The username is also the person's ID, so a renamed person is a new person.
// Every identity counts as a person.
package header

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"

	"github.com/apology-is-policy/yap/auth"
)

// Config holds the provider's settings.
type Config struct {
	// Trusted are the proxy's addresses.
	Trusted []netip.Prefix
	// UserHeader holds the username, X-Forwarded-User by default.
	UserHeader string
	// GroupsHeader holds the groups, comma-separated, X-Forwarded-Groups by
	// default.
	GroupsHeader string
}

// Provider trusts identity headers from a proxy.
type Provider struct{ cfg Config }

// FromEnv reads the settings from YAP_HEADER_* environment variables.
func FromEnv() (*Provider, error) {
	trusted, err := ParsePrefixes(os.Getenv("YAP_HEADER_TRUSTED"))
	if err != nil {
		return nil, err
	}
	return New(Config{
		Trusted:      trusted,
		UserHeader:   os.Getenv("YAP_HEADER_USER"),
		GroupsHeader: os.Getenv("YAP_HEADER_GROUPS"),
	})
}

// ParsePrefixes parses comma-separated addresses and prefixes. An address
// stands for itself alone.
func ParsePrefixes(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for f := range strings.SplitSeq(s, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		if strings.Contains(f, "/") {
			p, err := netip.ParsePrefix(f)
			if err != nil {
				return nil, fmt.Errorf("header provider: %q is not an address or a prefix", f)
			}
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(f)
		if err != nil {
			return nil, fmt.Errorf("header provider: %q is not an address or a prefix", f)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

// New returns a provider.
func New(cfg Config) (*Provider, error) {
	if len(cfg.Trusted) == 0 {
		return nil, errors.New("header provider: set YAP_HEADER_TRUSTED to the proxy's addresses")
	}
	for _, p := range cfg.Trusted {
		if p.Bits() == 0 {
			return nil, fmt.Errorf("header provider: %s trusts every address", p)
		}
	}
	if cfg.UserHeader == "" {
		cfg.UserHeader = "X-Forwarded-User"
	}
	if cfg.GroupsHeader == "" {
		cfg.GroupsHeader = "X-Forwarded-Groups"
	}
	return &Provider{cfg: cfg}, nil
}

// Uncacheable implements auth.Uncacheable: the identity is not in the
// Authorization header, so Yap must not cache it under that header.
func (p *Provider) Uncacheable() {}

// trusted reports whether the connection comes from the proxy.
func (p *Provider) trusted(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	a = a.Unmap().WithZone("")
	for _, pre := range p.cfg.Trusted {
		if pre.Contains(a) {
			return true
		}
	}
	return false
}

// Authenticate implements auth.Provider.
func (p *Provider) Authenticate(_ context.Context, r *http.Request) (auth.Identity, error) {
	if !p.trusted(r.RemoteAddr) {
		return auth.Identity{}, fmt.Errorf("%w: the connection does not come from the proxy", auth.ErrUnauthenticated)
	}
	users := r.Header.Values(p.cfg.UserHeader)
	if len(users) != 1 {
		// None, or several, which could be a client's added to the proxy's.
		return auth.Identity{}, fmt.Errorf("%w: want one %s header, got %d", auth.ErrUnauthenticated, p.cfg.UserHeader, len(users))
	}
	user := strings.ToLower(strings.TrimSpace(users[0]))
	if user == "" {
		return auth.Identity{}, fmt.Errorf("%w: the %s header is empty", auth.ErrUnauthenticated, p.cfg.UserHeader)
	}
	id := auth.Identity{ID: "header:" + user, User: user, Name: user, Person: true}
	for _, v := range r.Header.Values(p.cfg.GroupsHeader) {
		for g := range strings.SplitSeq(v, ",") {
			if g = strings.ToLower(strings.TrimSpace(g)); g != "" {
				id.Groups = append(id.Groups, g)
			}
		}
	}
	return id, nil
}
