package oidc

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/apology-is-policy/yap/auth"
)

const (
	statePrefix   = "yap_oidc_state_"
	sessionCookie = "yap_oidc_session"
	stateTTL      = 10 * time.Minute
)

type browserLogin struct {
	aead                     cipher.AEAD
	binding, callback, scope string
	secure                   bool
}

func newBrowserLogin(cfg Config) (*browserLogin, error) {
	if len(cfg.CookieSecret) < 32 {
		return nil, errors.New("oidc provider: set YAP_OIDC_COOKIE_SECRET to at least 32 random bytes")
	}
	if cfg.ClientID == cfg.Audience {
		return nil, errors.New("oidc provider: use a distinct browser client ID and API audience")
	}
	if err := checkURL("public URL", cfg.PublicURL); err != nil {
		return nil, err
	}
	u, _ := url.Parse(cfg.PublicURL)
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery {
		return nil, errors.New("oidc provider: public URL must be an origin")
	}
	scopes := cfg.Scopes
	if len(scopes) == 0 {
		scopes = []string{"openid", "profile"}
	}
	if !slices.Contains(scopes, "openid") {
		scopes = append([]string{"openid"}, scopes...)
	}
	key := sha256.Sum256([]byte(cfg.CookieSecret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	callback := u.Scheme + "://" + u.Host + "/login/callback"
	return &browserLogin{
		aead: aead, secure: u.Scheme == "https", callback: callback,
		binding: cfg.Issuer + "\x00" + cfg.ClientID + "\x00" + callback + "\x00",
		scope:   strings.Join(scopes, " "),
	}, nil
}

func (l *browserLogin) cookie(name string) *http.Cookie {
	path := "/"
	if strings.HasPrefix(name, statePrefix) {
		path = "/login/"
	}
	return &http.Cookie{Name: name, Path: path, HttpOnly: true, Secure: l.secure, SameSite: http.SameSiteLaxMode, MaxAge: -1}
}

// Bind both the cookie's purpose and the relying party to the ciphertext.
// Reject oversize identities rather than losing groups or looping at login.
func (l *browserLogin) write(w http.ResponseWriter, name string, value any, ttl time.Duration) bool {
	b, err := json.Marshal(value)
	if err != nil || ttl < time.Second {
		return false
	}
	c := l.cookie(name)
	c.MaxAge = int(ttl / time.Second)
	c.Value = base64.RawURLEncoding.EncodeToString(l.aead.Seal(nil, nil, b, []byte(l.binding+name)))
	if len(c.String()) > 4096 {
		return false
	}
	http.SetCookie(w, c)
	return true
}

func (l *browserLogin) read(r *http.Request, name string, dst any) bool {
	c, err := r.Cookie(name)
	if err != nil || len(c.Value) > 4096 {
		return false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(c.Value)
	if err != nil {
		return false
	}
	data, err := l.aead.Open(nil, nil, b, []byte(l.binding+name))
	return err == nil && json.Unmarshal(data, dst) == nil
}

func (p *Provider) useSession(r *http.Request) bool {
	return p.login != nil && auth.BrowserRequest(r)
}

// CacheKey keeps browser and API credentials in separate namespaces.
func (p *Provider) CacheKey(r *http.Request) string {
	if p.useSession(r) {
		if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
			return "session:" + c.Value
		}
	} else if tok, ok := auth.Bearer(r); ok {
		return "bearer:" + tok
	}
	return ""
}

// LoginHandler implements auth.Login. Without ClientID the provider remains
// bearer-only and the explorer does not redirect to a sign-in page.
func (p *Provider) LoginHandler() http.Handler {
	if p.login == nil {
		return nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login/{$}", p.startLogin)
	mux.HandleFunc("GET /login/callback", p.callback)
	mux.HandleFunc("POST /login/out", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, p.login.cookie(sessionCookie))
		p.login.trimStates(w, r, 0)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<!doctype html><title>Signed out of Yap</title><p>Signed out of Yap. <a href="/login/">Sign in again</a></p>`)
	})
	return auth.LoginHeaders(mux)
}

type loginState struct {
	State, Nonce, Verifier, Next string
	Expires                      time.Time
}

func randomValue() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// Separate short-lived cookies let several tabs sign in concurrently.
// Limit abandoned sign-ins so they cannot fill the browser's cookie jar.
func (l *browserLogin) trimStates(w http.ResponseWriter, r *http.Request, keep int) {
	cookies := r.Cookies()
	for i := len(cookies) - 1; i >= 0; i-- {
		name := cookies[i].Name
		if !strings.HasPrefix(name, statePrefix) {
			continue
		}
		if keep > 0 {
			keep--
			continue
		}
		http.SetCookie(w, l.cookie(name))
	}
}

func (d *discovery) browserEndpointsOK() bool {
	return checkURL("authorization endpoint", d.Authorization) == nil && checkURL("token endpoint", d.Token) == nil
}

func (p *Provider) startLogin(w http.ResponseWriter, r *http.Request) {
	doc, err := p.discover(r.Context())
	if err != nil || !doc.browserEndpointsOK() {
		http.Error(w, "Sign-in service unavailable.", http.StatusServiceUnavailable)
		return
	}
	st := loginState{State: randomValue(), Nonce: randomValue(), Verifier: randomValue(),
		Next: auth.SafeNext(r.URL.Query().Get("next")), Expires: p.now().Add(stateTTL)}
	p.login.trimStates(w, r, 3)
	if !p.login.write(w, statePrefix+st.State, st, stateTTL) {
		http.Error(w, "Sign-in destination is too long.", http.StatusBadRequest)
		return
	}
	u, _ := url.Parse(doc.Authorization)
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", p.cfg.ClientID)
	q.Set("redirect_uri", p.login.callback)
	q.Set("scope", p.login.scope)
	q.Set("state", st.State)
	q.Set("nonce", st.Nonce)
	q.Set("code_challenge_method", "S256")
	challenge := sha256.Sum256([]byte(st.Verifier))
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

func (p *Provider) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var st loginState
	name := statePrefix + q.Get("state")
	if !p.login.read(r, name, &st) || !p.now().Before(st.Expires) ||
		len(q["state"]) != 1 || q.Get("state") != st.State {
		http.Error(w, "Invalid or expired sign-in. Please start again.", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, p.login.cookie(name))
	if q.Has("error") || len(q["code"]) != 1 || q.Get("code") == "" ||
		(q.Has("iss") && q.Get("iss") != p.cfg.Issuer) {
		http.Error(w, "Sign-in declined.", http.StatusUnauthorized)
		return
	}
	id, err := p.signIn(r.Context(), q.Get("code"), st)
	switch {
	case errors.Is(err, auth.ErrUnauthenticated):
		http.Error(w, "Sign-in declined.", http.StatusUnauthorized)
	case err != nil:
		http.Error(w, "Sign-in service unavailable.", http.StatusServiceUnavailable)
	case !p.login.write(w, sessionCookie, id, id.Expires.Sub(p.now())):
		http.Error(w, "Cannot store this identity in a browser cookie.", http.StatusInternalServerError)
	default:
		http.Redirect(w, r, auth.SafeNext(st.Next), http.StatusSeeOther)
	}
}

func (p *Provider) signIn(ctx context.Context, code string, st loginState) (auth.Identity, error) {
	var id auth.Identity
	raw, err := p.exchange(ctx, code, st.Verifier)
	if err != nil {
		return id, err
	}
	cl, err := p.verifyToken(ctx, raw, p.cfg.ClientID)
	if err != nil {
		return id, err
	}
	iat, ok, err := cl.Time("iat")
	exp, _, _ := cl.Time("exp")
	if !ok || err != nil || iat.After(p.now().Add(leeway)) || !iat.Before(exp) ||
		cl.String("sub") == "" || cl["nonce"] != st.Nonce {
		return id, auth.ErrUnauthenticated
	}
	azp, present := cl["azp"]
	if (present || len(cl.Strings("aud")) > 1) && azp != p.cfg.ClientID {
		return id, auth.ErrUnauthenticated
	}
	if p.cfg.Resolve != nil {
		id, err = p.cfg.Resolve(ctx, raw, cl)
	} else {
		id, err = p.identity(cl)
	}
	if err != nil {
		return auth.Identity{}, err
	}
	if id.Expires.IsZero() || exp.Before(id.Expires) {
		id.Expires = exp
	}
	if !id.Expires.After(p.now()) || id.ID == "" || strings.TrimSpace(id.User) == "" {
		return auth.Identity{}, auth.ErrUnauthenticated
	}
	return id, nil
}

func (p *Provider) exchange(ctx context.Context, code, verifier string) (string, error) {
	doc, err := p.discover(ctx)
	if err != nil || checkURL("token endpoint", doc.Token) != nil {
		return "", auth.ErrUnavailable
	}
	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {p.login.callback}, "code_verifier": {verifier},
	}
	if p.cfg.ClientSecret == "" {
		form.Set("client_id", p.cfg.ClientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, doc.Token, strings.NewReader(form.Encode()))
	if err != nil {
		return "", auth.ErrUnavailable
	}
	if p.cfg.ClientSecret != "" {
		req.SetBasicAuth(url.QueryEscape(p.cfg.ClientID), url.QueryEscape(p.cfg.ClientSecret))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// Never forward the authorization code or client credentials to a redirect.
	client := *p.cfg.Client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		return "", auth.ErrUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusBadRequest {
		return "", auth.ErrUnauthenticated
	}
	if res.StatusCode != http.StatusOK {
		return "", auth.ErrUnavailable
	}
	var result struct {
		IDToken string `json:"id_token"`
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
	if err != nil || len(body) > 1<<20 || json.Unmarshal(body, &result) != nil || result.IDToken == "" {
		return "", auth.ErrUnavailable
	}
	return result.IDToken, nil
}
