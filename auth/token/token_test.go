package token_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/auth/authtest"
	"github.com/apology-is-policy/yap/auth/token"
)

const alice = "a1b2c3d4e5f60718293a4b5c6d7e8f90"

func write(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConformance(t *testing.T) {
	path := write(t, "# tokens\n"+alice+" Alice groups=Dev,ops\n")
	bearer := func(tok string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }
	}
	authtest.Run(t, authtest.Harness{
		New: func(t *testing.T) auth.Provider {
			p, err := token.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			return p
		},
		Valid:   bearer(alice),
		Invalid: bearer(strings.Repeat("0", 32)),
	})
}

func TestLoadErrors(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"", "holds no tokens"},
		{alice + "\n", "want a token and a username"},
		{"short alice\n", "shorter than 16"},
		{alice + " alice\n" + strings.Repeat("1", 32) + " Alice\n", "alice has a second token"},
		{alice + " alice\n" + alice + " bob\n", "a token is used twice"},
		{alice + " alice admin\n", `unknown field "admin"`},
	} {
		_, err := token.Load(write(t, tc.body))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Load(%q): %v; want %q", tc.body, err, tc.want)
		}
	}
}
