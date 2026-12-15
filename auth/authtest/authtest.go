// Package authtest checks that an identity provider keeps the contract of
// package auth. A provider's own tests run it:
//
//	func TestConformance(t *testing.T) {
//		authtest.Run(t, authtest.Harness{
//			New:     func(t *testing.T) auth.Provider { return myauth.NewWith(fake.URL) },
//			Valid:   func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+good) },
//			Invalid: func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tampered) },
//			Down:    fake.Stop,
//		})
//	}
//
// It needs no network and no database. A provider that asks an identity
// service is tested against a fake one, such as an [httptest.Server].
package authtest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apology-is-policy/yap/auth"
)

// Harness describes the provider under test.
type Harness struct {
	// New returns the provider. Run calls it for each check, so that no check
	// sees what another left in the provider's caches. Required.
	New func(t *testing.T) auth.Provider
	// Valid adds a valid credential for a person to a request. Required.
	Valid func(r *http.Request)
	// Invalid adds a credential the provider must refuse, such as a token
	// with a bad signature or one it does not know.
	Invalid func(r *http.Request)
	// Expired adds a credential that has expired.
	Expired func(r *http.Request)
	// Down makes the identity service unreachable until the function it
	// returns is called.
	Down func() (restore func())
	// Offline says that the provider refuses the Invalid and Expired
	// credentials without the identity service, once it has accepted a valid
	// one. Needs Down.
	Offline bool
}

// Run runs every check that the harness has what it needs for.
func Run(t *testing.T, h Harness) {
	t.Helper()
	if h.New == nil || h.Valid == nil {
		t.Fatal("authtest: the harness needs New and Valid")
	}
	if h.Offline && (h.Down == nil || (h.Invalid == nil && h.Expired == nil)) {
		t.Fatal("authtest: Offline needs Down, and Invalid or Expired")
	}
	for _, c := range checks {
		if !c.needs(h) {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			if err := c.run(t, h); err != nil {
				t.Error(err)
			}
		})
	}
}

type check struct {
	name  string
	needs func(Harness) bool
	run   func(*testing.T, Harness) error
}

func always(Harness) bool { return true }

var checks = []check{
	{"Missing", always, missing},
	{"Valid", always, valid},
	{"Stable", always, stable},
	{"Concurrent", always, concurrent},
	{"Cancelled", always, cancelled},
	{"Invalid", func(h Harness) bool { return h.Invalid != nil }, invalid},
	{"Expired", func(h Harness) bool { return h.Expired != nil }, expired},
	{"Unavailable", func(h Harness) bool { return h.Down != nil }, unavailable},
	{"Offline", func(h Harness) bool { return h.Offline }, offline},
}

// request returns a request as Yap passes it to a provider, with add
// applied.
func request(ctx context.Context, add func(*http.Request)) *http.Request {
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "https://yap.test/mcp", strings.NewReader("{}"))
	r.Header.Set("Content-Type", "application/json")
	if add != nil {
		add(r)
	}
	return r
}

func authenticate(t *testing.T, p auth.Provider, add func(*http.Request)) (auth.Identity, error) {
	return p.Authenticate(t.Context(), request(t.Context(), add))
}

// refused checks that a credential was refused as unauthenticated. An
// identity that has already expired counts, since Yap refuses it too.
func refused(what string, id auth.Identity, err error) error {
	switch {
	case errors.Is(err, auth.ErrUnauthenticated):
		return nil
	case err == nil && !id.Expires.IsZero() && !id.Expires.After(time.Now()):
		return nil
	case err == nil:
		return fmt.Errorf("%s: accepted as %q; want an error wrapping auth.ErrUnauthenticated", what, id.User)
	case errors.Is(err, auth.ErrUnavailable):
		return fmt.Errorf("%s: %v; want auth.ErrUnauthenticated, since the credential is bad, not the service", what, err)
	}
	return fmt.Errorf("%s: %v; want an error wrapping auth.ErrUnauthenticated", what, err)
}

func missing(t *testing.T, h Harness) error {
	id, err := authenticate(t, h.New(t), nil)
	return refused("a request without a credential", id, err)
}

func valid(t *testing.T, h Harness) error {
	id, err := authenticate(t, h.New(t), h.Valid)
	if err != nil {
		return fmt.Errorf("a valid credential: %v", err)
	}
	return wellFormed(id)
}

// wellFormed checks an identity against the contract of auth.Identity.
func wellFormed(id auth.Identity) error {
	var bad []string
	if id.ID == "" {
		bad = append(bad, "ID is empty")
	} else if len(id.ID) > 200 {
		bad = append(bad, fmt.Sprintf("ID is %d bytes; Yap refuses more than 200", len(id.ID)))
	}
	if id.User == "" {
		bad = append(bad, "User is empty")
	} else if id.User != strings.ToLower(strings.TrimSpace(id.User)) {
		bad = append(bad, fmt.Sprintf("User %q is not lowercase and trimmed", id.User))
	}
	for _, g := range id.Groups {
		if g == "" || g != strings.ToLower(strings.TrimSpace(g)) {
			bad = append(bad, fmt.Sprintf("group %q is not lowercase and trimmed", g))
		}
	}
	if !id.Expires.IsZero() && !id.Expires.After(time.Now()) {
		bad = append(bad, fmt.Sprintf("a valid credential expired at %s", id.Expires.Format(time.RFC3339)))
	}
	if len(bad) > 0 {
		return fmt.Errorf("a valid credential gave an identity that breaks the contract: %s", strings.Join(bad, "; "))
	}
	return nil
}

// stable checks that a credential gives the same identity each time, also
// from a provider built afresh, as after a restart.
func stable(t *testing.T, h Harness) error {
	p := h.New(t)
	first, err := authenticate(t, p, h.Valid)
	if err != nil {
		return fmt.Errorf("a valid credential: %v", err)
	}
	again, err := authenticate(t, p, h.Valid)
	if err != nil {
		return fmt.Errorf("the same valid credential a second time: %v", err)
	}
	fresh, err := authenticate(t, h.New(t), h.Valid)
	if err != nil {
		return fmt.Errorf("the same valid credential, to a new provider: %v", err)
	}
	for _, o := range []struct {
		what string
		id   auth.Identity
	}{{"a second time", again}, {"to a new provider", fresh}} {
		if o.id.ID != first.ID || o.id.User != first.User {
			return fmt.Errorf("the same credential %s gave ID %q, User %q; first ID %q, User %q. Yap keys people by ID, so it must be stable",
				o.what, o.id.ID, o.id.User, first.ID, first.User)
		}
	}
	return nil
}

// concurrent calls the provider from many goroutines at once, as Yap does.
// Run the tests with -race to make this check thorough.
func concurrent(t *testing.T, h Harness) error {
	p := h.New(t)
	const n = 16
	ids := make([]auth.Identity, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { ids[i], errs[i] = authenticate(t, p, h.Valid) })
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil {
			return fmt.Errorf("a valid credential, %d calls at once: %v", n, errs[i])
		}
		if ids[i].ID != ids[0].ID {
			return fmt.Errorf("a valid credential, %d calls at once: IDs %q and %q", n, ids[0].ID, ids[i].ID)
		}
	}
	return nil
}

// cancelled checks that a request whose client has gone away is not taken
// for a bad credential.
func cancelled(t *testing.T, h Harness) error {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := h.New(t).Authenticate(ctx, request(ctx, h.Valid))
	if errors.Is(err, auth.ErrUnauthenticated) {
		return fmt.Errorf("a valid credential, with the request's context cancelled: %v; a cancelled or timed-out call must not wrap auth.ErrUnauthenticated", err)
	}
	return nil
}

func invalid(t *testing.T, h Harness) error {
	id, err := authenticate(t, h.New(t), h.Invalid)
	return refused("an invalid credential", id, err)
}

func expired(t *testing.T, h Harness) error {
	id, err := authenticate(t, h.New(t), h.Expired)
	return refused("an expired credential", id, err)
}

// unavailable checks that a valid credential is not refused as bad while the
// identity service is down.
func unavailable(t *testing.T, h Harness) error {
	p := h.New(t)
	restore := h.Down()
	defer restore()
	id, err := authenticate(t, p, h.Valid)
	switch {
	case err == nil:
		return fmt.Errorf("a valid credential, with the identity service down: accepted as %q by a new provider; does Down stop what the provider uses?", id.User)
	case errors.Is(err, auth.ErrUnauthenticated):
		return fmt.Errorf("a valid credential, with the identity service down: %v; want auth.ErrUnavailable, so that clients don't ask their people to sign in again", err)
	}
	return nil
}

// offline checks that bad credentials are refused without the identity
// service, once the provider has what it needs to check them.
func offline(t *testing.T, h Harness) error {
	p := h.New(t)
	if _, err := authenticate(t, p, h.Valid); err != nil {
		return fmt.Errorf("a valid credential: %v", err)
	}
	restore := h.Down()
	defer restore()
	for _, c := range []struct {
		what string
		add  func(*http.Request)
	}{{"an invalid credential", h.Invalid}, {"an expired credential", h.Expired}} {
		if c.add == nil {
			continue
		}
		id, err := authenticate(t, p, c.add)
		if err := refused(c.what+", with the identity service down", id, err); err != nil {
			return err
		}
	}
	return nil
}
