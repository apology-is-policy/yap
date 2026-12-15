// Package claims reads an identity from the claims of a token, as the oidc
// and introspection providers receive them.
package claims

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/apology-is-policy/yap/auth"
)

// Set is a token's claims, decoded with numbers kept as json.Number.
type Set map[string]any

// Parse decodes a JSON object of claims.
func Parse(b []byte) (Set, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var s Set
	if err := d.Decode(&s); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, fmt.Errorf("not a JSON object")
	}
	if d.More() {
		return nil, fmt.Errorf("data after the JSON object")
	}
	return s, nil
}

// Lookup finds a claim by its name, or else by a dotted path into nested
// objects, such as "realm_access.roles". A name with dots, such as
// "https://example.org/groups", is found as it stands first.
func (s Set) Lookup(name string) (any, bool) {
	if v, ok := s[name]; ok {
		return v, true
	}
	var cur any = map[string]any(s)
	for part := range strings.SplitSeq(name, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// String returns a claim that is a string, trimmed.
func (s Set) String(name string) string {
	v, _ := s.Lookup(name)
	str, _ := v.(string)
	return strings.TrimSpace(str)
}

// Strings returns a claim that is a list of strings, or one string.
func (s Set) Strings(name string) []string {
	v, _ := s.Lookup(name)
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, e := range v {
			if str, ok := e.(string); ok {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}

// Time returns a NumericDate claim: seconds since 1970, possibly with a
// fraction. ok is false when the claim is absent; an error means it is
// there but not a number.
func (s Set) Time(name string) (t time.Time, ok bool, err error) {
	v, there := s[name]
	if !there {
		return time.Time{}, false, nil
	}
	n, isNum := v.(json.Number)
	if !isNum {
		return time.Time{}, true, fmt.Errorf("the %s claim is not a number", name)
	}
	f, err := n.Float64()
	if err != nil || f < 0 || f > 1e11 {
		return time.Time{}, true, fmt.Errorf("the %s claim is not a time", name)
	}
	sec := int64(f)
	return time.Unix(sec, int64((f-float64(sec))*1e9)), true, nil
}

// HasAudience reports whether the aud claim, a string or a list, holds aud.
func (s Set) HasAudience(aud string) bool {
	return slices.Contains(s.Strings("aud"), aud)
}

// Names says which claims give an identity.
type Names struct {
	ID, User, Name, Groups string
}

// Identity builds an identity from the claims. The username is lowercased.
// A missing ID or username is an error wrapping auth.ErrUnauthenticated.
func (s Set) Identity(n Names) (auth.Identity, error) {
	id := auth.Identity{
		ID:     s.String(n.ID),
		User:   strings.ToLower(s.String(n.User)),
		Name:   s.String(n.Name),
		Person: true,
	}
	if id.ID == "" {
		return auth.Identity{}, fmt.Errorf("%w: the token has no %s claim", auth.ErrUnauthenticated, n.ID)
	}
	if id.User == "" {
		return auth.Identity{}, fmt.Errorf("%w: the token has no username in its %s claim", auth.ErrUnauthenticated, n.User)
	}
	for _, g := range s.Strings(n.Groups) {
		if g = strings.ToLower(strings.TrimSpace(g)); g != "" {
			id.Groups = append(id.Groups, g)
		}
	}
	return id, nil
}
