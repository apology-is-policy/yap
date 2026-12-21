package auth

import (
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SafeNext returns a local destination after sign-in, defaulting to home.
func SafeNext(next string) string {
	u, err := url.ParseRequestURI(next)
	if err != nil || u.IsAbs() || u.Host != "" || !strings.HasPrefix(u.Path, "/") ||
		strings.HasPrefix(u.Path, "//") || strings.ContainsAny(u.Path, "\\\r\n\t") {
		return "/"
	}
	return next
}

// TokenLogin lets a bearer provider offer a token form in the explorer.
// Embed it to implement CacheKey and use Token in Authenticate. A zero
// value uses the yap_token cookie and a generic error message.
type TokenLogin struct {
	CookieName, InvalidMessage string
	// Secure always sets Secure, including behind a TLS-terminating proxy.
	Secure bool
}

func (l TokenLogin) name() string {
	if l.CookieName != "" {
		return l.CookieName
	}
	return "yap_token"
}

// Token reads a bearer credential or, for browser requests without an
// Authorization header, the cookie set by Handler.
func (l TokenLogin) Token(r *http.Request) (string, bool) {
	if !BrowserRequest(r) {
		return Bearer(r)
	}
	if c, err := r.Cookie(l.name()); err == nil && c.Value != "" {
		return c.Value, true
	}
	return "", false
}

// CacheKey uses exactly the credential selected by Token.
func (l TokenLogin) CacheKey(r *http.Request) string {
	tok, _ := l.Token(r)
	return tok
}

var loginPage = template.Must(template.New("login").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Sign in to Yap</title><link rel="stylesheet" href="/assets/explorer.css"></head>
<body class="signin"><main>
<div class="brand">Yap</div>
<h1>Sign in to Yap</h1>
<p>Paste your access token. This browser will keep it in a cookie until you sign out or the cookie expires.</p>
{{if .Err}}<p role="alert">{{.Err}}</p>{{end}}
<form method="post" action="/login/">
<label for="token">Access token</label>
<input id="token" type="password" name="token" autocomplete="current-password" autofocus required>
<input type="hidden" name="next" value="{{.Next}}">
<button type="submit">Sign in</button>
</form></main></body></html>`))

// Handler validates the submitted token with p as a bearer credential.
// It never sends an existing session cookie along with the new token.
func (l TokenLogin) Handler(p Provider) http.Handler {
	mux := http.NewServeMux()
	page := func(w http.ResponseWriter, next, message string, status int) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		loginPage.Execute(w, map[string]string{"Next": SafeNext(next), "Err": message})
	}
	cookie := func(r *http.Request, token string, age int) *http.Cookie {
		return &http.Cookie{Name: l.name(), Value: token, Path: "/", HttpOnly: true,
			SameSite: http.SameSiteLaxMode, MaxAge: age,
			Secure: l.Secure || r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")}
	}
	mux.HandleFunc("GET /login/{$}", func(w http.ResponseWriter, r *http.Request) {
		page(w, r.URL.Query().Get("next"), "", http.StatusOK)
	})
	mux.HandleFunc("POST /login/{$}", func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimSpace(r.PostFormValue("token"))
		next := SafeNext(r.PostFormValue("next"))
		c := cookie(r, token, 30*24*3600)
		var id Identity
		err := ErrUnauthenticated
		if token != "" && c.Valid() == nil && len(c.String()) <= 4096 {
			req := r.Clone(r.Context())
			req.Header.Del("Cookie")
			req.Header.Set("Authorization", "Bearer "+token)
			id, err = p.Authenticate(req.Context(), req)
		}
		if err != nil && !errors.Is(err, ErrUnauthenticated) {
			page(w, next, "The identity service is unavailable. Try again shortly.", http.StatusServiceUnavailable)
			return
		}
		if !id.Expires.IsZero() {
			c.Expires = id.Expires
			c.MaxAge = min(c.MaxAge, int(time.Until(id.Expires)/time.Second))
		}
		if err != nil || c.MaxAge <= 0 || len(c.String()) > 4096 {
			message := l.InvalidMessage
			if message == "" {
				message = "That token is invalid or expired."
			}
			page(w, next, message, http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, c)
		http.Redirect(w, r, next, http.StatusSeeOther)
	})
	mux.HandleFunc("POST /login/out", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, cookie(r, "", -1))
		http.Redirect(w, r, "/login/", http.StatusSeeOther)
	})
	return LoginHeaders(mux)
}

// LoginHeaders keeps sign-in pages and callback parameters out of caches
// and referrers. Yap also applies cross-origin protection to /login/.
func LoginHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}
