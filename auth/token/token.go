// Package token is an identity provider that reads static bearer tokens from a
// file. It is meant for trials and tests.
//
// Each line of the file holds a token, a username and optional fields:
//
//	# token                  username  fields
//	3f9c1d0e5a7b...          alice     groups=dev,ops
//	8b2e44a19c0d...          ci-bot    service
//
// "groups=" lists groups, comma-separated. "service" marks a service account,
// which the policy file admits only when it names it or one of its groups.
// Blank lines and lines starting with # are ignored. Tokens must be at least
// 16 characters long.
package token

import (
	"bufio"
	"context"
	"crypto/sha256"
	"fmt"
	"html/template"
	"net/http"
	"os"
	"strings"

	"github.com/apology-is-policy/yap/auth"
)

// EnvFile names the environment variable that holds the token file's path.
const EnvFile = "YAP_TOKEN_FILE"

// Provider checks bearer tokens against a fixed table.
type Provider struct {
	byHash map[[32]byte]auth.Identity
}

// FromEnv reads the file named by YAP_TOKEN_FILE.
func FromEnv() (*Provider, error) {
	path := os.Getenv(EnvFile)
	if path == "" {
		return nil, fmt.Errorf("token provider: set %s to the token file", EnvFile)
	}
	return Load(path)
}

// Load reads a token file.
func Load(path string) (*Provider, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("token provider: %w", err)
	}
	defer f.Close()
	p := &Provider{byHash: map[[32]byte]auth.Identity{}}
	users := map[string]bool{}
	sc := bufio.NewScanner(f)
	line := 0
	for sc.Scan() {
		line++
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		if len(fields) < 2 {
			return nil, fmt.Errorf("token provider: %s:%d: want a token and a username", path, line)
		}
		tok, user := fields[0], strings.ToLower(fields[1])
		if len(tok) < 16 {
			return nil, fmt.Errorf("token provider: %s:%d: the token is shorter than 16 characters", path, line)
		}
		if users[user] {
			return nil, fmt.Errorf("token provider: %s:%d: %s has a second token", path, line, user)
		}
		users[user] = true
		id := auth.Identity{ID: "token:" + user, User: user, Name: user, Person: true}
		for _, f := range fields[2:] {
			switch {
			case f == "service":
				id.Person = false
			case strings.HasPrefix(f, "groups="):
				for _, g := range strings.Split(strings.TrimPrefix(f, "groups="), ",") {
					if g = strings.ToLower(strings.TrimSpace(g)); g != "" {
						id.Groups = append(id.Groups, g)
					}
				}
			default:
				return nil, fmt.Errorf("token provider: %s:%d: unknown field %q", path, line, f)
			}
		}
		h := sha256.Sum256([]byte(tok))
		if _, dup := p.byHash[h]; dup {
			return nil, fmt.Errorf("token provider: %s:%d: a token is used twice", path, line)
		}
		p.byHash[h] = id
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("token provider: %w", err)
	}
	if len(p.byHash) == 0 {
		return nil, fmt.Errorf("token provider: %s holds no tokens", path)
	}
	return p, nil
}

// CookieName is the cookie that carries a token in the browser.
const CookieName = "yap_token"

// Authenticate implements auth.Provider. It takes a bearer token, or the
// cookie set by the sign-in form.
func (p *Provider) Authenticate(_ context.Context, r *http.Request) (auth.Identity, error) {
	tok, ok := Bearer(r)
	if !ok {
		if c, err := r.Cookie(CookieName); err == nil && c.Value != "" {
			tok, ok = c.Value, true
		}
	}
	if !ok {
		return auth.Identity{}, auth.ErrUnauthenticated
	}
	// The map is keyed by a hash, so the lookup takes no time that depends on
	// how much of a guessed token is right.
	id, ok := p.byHash[sha256.Sum256([]byte(tok))]
	if !ok {
		return auth.Identity{}, auth.ErrUnauthenticated
	}
	id.Groups = append([]string(nil), id.Groups...)
	return id, nil
}

// Bearer returns the bearer token of a request's Authorization header.
func Bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	scheme, tok, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	tok = strings.TrimSpace(tok)
	return tok, tok != ""
}

var loginPage = template.Must(template.New("login").Parse(`<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>Sign in to Yap</title>
<style>body{font:16px system-ui,sans-serif;max-width:28em;margin:4em auto;padding:0 1em}
input{font:inherit;width:100%;box-sizing:border-box;margin:.5em 0;padding:.4em}
.err{color:#b00}</style></head><body>
<h1>Sign in to Yap</h1>
{{if .Err}}<p class="err">{{.Err}}</p>{{end}}
<form method="post" action="/login/">
<label>Your token <input type="password" name="token" autocomplete="current-password" autofocus required></label>
<input type="hidden" name="next" value="{{.Next}}">
<button type="submit">Sign in</button>
</form>
<p>The token is the one in this Yap's token file. It is kept in a cookie in this browser.</p>
</body></html>`))

// safeNext returns a local path to go to after signing in.
func safeNext(s string) string {
	if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.HasPrefix(s, "/\\") {
		return "/"
	}
	return s
}

// LoginHandler implements auth.Login: a form to paste a token into, which
// keeps it in a cookie.
func (p *Provider) LoginHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		loginPage.Execute(w, map[string]string{"Next": safeNext(r.URL.Query().Get("next"))})
	})
	mux.HandleFunc("POST /login/", func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimSpace(r.PostFormValue("token"))
		next := safeNext(r.PostFormValue("next"))
		if _, ok := p.byHash[sha256.Sum256([]byte(tok))]; !ok {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			loginPage.Execute(w, map[string]string{"Next": next, "Err": "That token is not in the token file."})
			return
		}
		http.SetCookie(w, &http.Cookie{Name: CookieName, Value: tok, Path: "/", HttpOnly: true,
			SameSite: http.SameSiteLaxMode, Secure: secure(r), MaxAge: 30 * 24 * 3600})
		http.Redirect(w, r, next, http.StatusSeeOther)
	})
	mux.HandleFunc("POST /login/out", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: CookieName, Value: "", Path: "/", HttpOnly: true,
			SameSite: http.SameSiteLaxMode, Secure: secure(r), MaxAge: -1})
		http.Redirect(w, r, "/login/", http.StatusSeeOther)
	})
	return mux
}

func secure(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}
