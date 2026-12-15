package authtest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apology-is-policy/yap/auth"
)

// service stands for an identity service that can be down.
type service struct{ down atomic.Bool }

func (s *service) stop() func() {
	s.down.Store(true)
	return func() { s.down.Store(false) }
}

// fake is a provider that keeps the contract, unless fault names a way to
// break it. "Bearer good" is alice, "Bearer bad" is invalid and "Bearer old"
// has expired; the provider refuses the last two without the service.
type fake struct {
	svc      *service
	fault    string
	instance string
	calls    atomic.Int64
	busy     sync.Mutex
}

var instances atomic.Int64

func (f *fake) Authenticate(ctx context.Context, r *http.Request) (auth.Identity, error) {
	n := f.calls.Add(1)
	if f.fault == "serial" {
		if !f.busy.TryLock() {
			return auth.Identity{}, errors.New("called while busy")
		}
		defer f.busy.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	if ctx.Err() != nil {
		if f.fault == "cancel-unauth" {
			return auth.Identity{}, fmt.Errorf("%w: %v", auth.ErrUnauthenticated, ctx.Err())
		}
		return auth.Identity{}, fmt.Errorf("%w: %v", auth.ErrUnavailable, ctx.Err())
	}
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	down := f.svc.down.Load()
	switch tok {
	case "":
		if f.fault == "missing-ok" {
			return auth.Identity{ID: "guest", User: "guest"}, nil
		}
		return auth.Identity{}, auth.ErrUnauthenticated
	case "bad", "old":
		if f.fault == "online-check" && down {
			return auth.Identity{}, auth.ErrUnavailable
		}
		switch {
		case tok == "bad" && f.fault == "invalid-ok", tok == "old" && f.fault == "expired-ok":
			return auth.Identity{ID: "u1", User: "alice", Expires: time.Now().Add(time.Hour)}, nil
		case tok == "bad" && f.fault == "invalid-unavailable":
			return auth.Identity{}, auth.ErrUnavailable
		case tok == "old" && f.fault == "expired-identity":
			return auth.Identity{ID: "u1", User: "alice", Expires: time.Now().Add(-time.Minute)}, nil
		}
		return auth.Identity{}, auth.ErrUnauthenticated
	case "good":
	default:
		return auth.Identity{}, auth.ErrUnauthenticated
	}
	if down && f.fault != "ignores-down" {
		if f.fault == "down-unauth" {
			return auth.Identity{}, auth.ErrUnauthenticated
		}
		return auth.Identity{}, auth.ErrUnavailable
	}
	id := auth.Identity{ID: "u1", User: "alice", Person: true, Groups: []string{"dev"}, Expires: time.Now().Add(time.Hour)}
	switch f.fault {
	case "upper":
		id.User = "Alice"
	case "padded":
		id.User = "alice "
	case "group-upper":
		id.Groups = []string{"Dev"}
	case "no-id":
		id.ID = ""
	case "long-id":
		id.ID = strings.Repeat("x", 201)
	case "expired-valid":
		id.Expires = time.Now().Add(-time.Second)
	case "id-per-call":
		id.ID = fmt.Sprintf("u%d", n)
	case "id-per-provider":
		id.ID = "u-" + f.instance
	}
	return id, nil
}

func harness(fault string) Harness {
	svc := &service{}
	bearer := func(tok string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }
	}
	return Harness{
		New: func(t *testing.T) auth.Provider {
			return &fake{svc: svc, fault: fault, instance: fmt.Sprint(instances.Add(1))}
		},
		Valid:   bearer("good"),
		Invalid: bearer("bad"),
		Expired: bearer("old"),
		Down:    svc.stop,
		Offline: true,
	}
}

// TestRun runs the suite on a provider that keeps the contract.
func TestRun(t *testing.T) {
	Run(t, harness(""))
}

// TestChecksFail proves that each check finds the break it is for.
func TestChecksFail(t *testing.T) {
	for _, tc := range []struct{ fault, check string }{
		{"missing-ok", "Missing"},
		{"upper", "Valid"},
		{"padded", "Valid"},
		{"group-upper", "Valid"},
		{"no-id", "Valid"},
		{"long-id", "Valid"},
		{"expired-valid", "Valid"},
		{"id-per-call", "Stable"},
		{"id-per-provider", "Stable"},
		{"serial", "Concurrent"},
		{"cancel-unauth", "Cancelled"},
		{"invalid-ok", "Invalid"},
		{"invalid-unavailable", "Invalid"},
		{"expired-ok", "Expired"},
		{"down-unauth", "Unavailable"},
		{"ignores-down", "Unavailable"},
		{"online-check", "Offline"},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			h := harness(tc.fault)
			found := false
			for _, c := range checks {
				err := c.run(t, h)
				if c.name == tc.check {
					found = true
					if err == nil {
						t.Errorf("%s passed a provider with the fault %q", c.name, tc.fault)
					} else {
						t.Logf("%s: %v", c.name, err)
					}
				}
			}
			if !found {
				t.Fatalf("no check named %s", tc.check)
			}
		})
	}
}

// TestExpiredIdentity: an expired credential may also come back as an
// identity that has expired, since Yap refuses it.
func TestExpiredIdentity(t *testing.T) {
	if err := expired(t, harness("expired-identity")); err != nil {
		t.Error(err)
	}
}
