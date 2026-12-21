// Package oidc supports browser sign-in and bearer JWTs from an OpenID
// Connect issuer. It checks each token against the
// issuer's published keys (JWKS), offline once it has them, and then its
// issuer, expiry and, when one is set, its audience. It uses only the
// standard library.
//
// Settings, from the environment:
//
//	YAP_OIDC_ISSUER        the issuer, exactly as in the tokens' iss claim; required
//	YAP_OIDC_AUDIENCE      a value the tokens' aud claim must hold; recommended
//	YAP_OIDC_JWKS_URL      where the keys are; by default found at the issuer's
//	                       /.well-known/openid-configuration
//	YAP_OIDC_ID_CLAIM      the claim with a stable, never reused key: sub
//	YAP_OIDC_USER_CLAIM    the claim with the username: preferred_username
//	YAP_OIDC_GROUPS_CLAIM  the claim with the groups: groups
//
//	YAP_OIDC_CLIENT_ID     enable browser sign-in with this client
//	YAP_OIDC_CLIENT_SECRET optional secret for client_secret_basic
//	YAP_OIDC_SCOPES        space-separated scopes (default openid profile)
//	YAP_OIDC_COOKIE_SECRET shared secret for browser cookies, at least 32 bytes
//	YAP_URL                public origin for the registered callback
//
// A claim can also be a dotted path into nested objects, such as
// realm_access.roles. Every identity counts as a person.
package oidc

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	_ "crypto/sha256" // the hashes of the RS, PS and ES algorithms
	_ "crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/internal/claims"
)

// Config holds the provider's settings.
type Config struct {
	// Issuer is the issuer's URL, exactly as in the tokens' iss claim.
	Issuer string
	// Audience, if set, must be in the tokens' aud claim. Set it where the
	// issuer can give tokens for Yap alone.
	Audience string
	// JWKSURL is where the issuer publishes its keys. By default it is found
	// in the issuer's /.well-known/openid-configuration.
	JWKSURL string
	// The claims that give the identity, by default sub, preferred_username,
	// name and groups.
	IDClaim, UserClaim, NameClaim, GroupsClaim string
	// ClientID enables browser sign-in. PublicURL is Yap's external origin.
	// Use a different Audience for API tokens. Leave ClientSecret empty
	// for a public client. CookieSecret must contain at least 32 random bytes.
	ClientID, ClientSecret, PublicURL, CookieSecret string
	Scopes                                          []string
	// Resolve optionally maps a verified ID token and its claims to a
	// directory identity once at sign-in. It does not handle API tokens.
	Resolve func(ctx context.Context, rawToken string, claims map[string]any) (auth.Identity, error)
	// Client contacts the issuer. By default it times out after 10 seconds.
	Client *http.Client
}

const (
	// maxKeyAge is how long fetched keys are used before they are fetched
	// again, so that a key the issuer withdraws stops working.
	maxKeyAge = time.Hour
	// refetchEvery is how often the keys may be fetched at most, also when a
	// token names a key that is not known.
	refetchEvery = 10 * time.Second
	// leeway allows for clocks that differ, for the nbf claim.
	leeway = time.Minute
	// maxToken is the longest token accepted.
	maxToken = 64 << 10
)

// Provider checks bearer JWTs and optional browser sessions.
type Provider struct {
	cfg         Config
	now         func() time.Time
	login       *browserLogin
	discovering sync.Mutex
	doc         *discovery

	fetching sync.Mutex // held while the keys are fetched
	mu       sync.Mutex // guards the fields below
	keys     []key      // the keys last fetched
	fetched  time.Time  // when the keys were last fetched
	tried    time.Time  // when they were last asked for
	err      error      // what went wrong then
}

// FromEnv reads the settings from YAP_OIDC_* environment variables.
func FromEnv() (*Provider, error) {
	return FromEnvAt(os.Getenv("YAP_URL"))
}

// FromEnvAt is FromEnv with the server's resolved public URL.
func FromEnvAt(publicURL string) (*Provider, error) {
	return New(Config{
		PublicURL:    publicURL,
		ClientID:     os.Getenv("YAP_OIDC_CLIENT_ID"),
		ClientSecret: os.Getenv("YAP_OIDC_CLIENT_SECRET"),
		CookieSecret: os.Getenv("YAP_OIDC_COOKIE_SECRET"),
		Scopes:       strings.Fields(os.Getenv("YAP_OIDC_SCOPES")),
		Issuer:       os.Getenv("YAP_OIDC_ISSUER"),
		Audience:     os.Getenv("YAP_OIDC_AUDIENCE"),
		JWKSURL:      os.Getenv("YAP_OIDC_JWKS_URL"),
		IDClaim:      os.Getenv("YAP_OIDC_ID_CLAIM"),
		UserClaim:    os.Getenv("YAP_OIDC_USER_CLAIM"),
		GroupsClaim:  os.Getenv("YAP_OIDC_GROUPS_CLAIM"),
	})
}

// New returns a provider. It fetches nothing until the first token arrives,
// so the server starts while the issuer is down.
func New(cfg Config) (*Provider, error) {
	if cfg.Issuer == "" {
		return nil, errors.New("oidc provider: set YAP_OIDC_ISSUER to the issuer's URL")
	}
	if err := checkURL("issuer", cfg.Issuer); err != nil {
		return nil, err
	}
	if cfg.JWKSURL != "" {
		if err := checkURL("JWKS URL", cfg.JWKSURL); err != nil {
			return nil, err
		}
	}
	def := func(s *string, v string) {
		if *s == "" {
			*s = v
		}
	}
	def(&cfg.IDClaim, "sub")
	def(&cfg.UserClaim, "preferred_username")
	def(&cfg.NameClaim, "name")
	def(&cfg.GroupsClaim, "groups")
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 10 * time.Second}
	}
	p := &Provider{cfg: cfg, now: time.Now}
	if cfg.ClientID != "" {
		login, err := newBrowserLogin(cfg)
		if err != nil {
			return nil, err
		}
		p.login = login
	}
	return p, nil
}

// checkURL wants https, or http on loopback.
func checkURL(what, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("oidc provider: the %s %q is not a URL", what, raw)
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" {
		if ip := net.ParseIP(u.Hostname()); u.Hostname() == "localhost" || ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return fmt.Errorf("oidc provider: the %s %s must be https", what, raw)
}

func unauthenticated(format string, a ...any) error {
	return fmt.Errorf("%w: %s", auth.ErrUnauthenticated, fmt.Sprintf(format, a...))
}

// Authenticate implements auth.Provider.
func (p *Provider) Authenticate(ctx context.Context, r *http.Request) (auth.Identity, error) {
	if p.useSession(r) {
		var id auth.Identity
		if !p.login.read(r, sessionCookie, &id) || !id.Expires.After(p.now()) {
			return auth.Identity{}, auth.ErrUnauthenticated
		}
		return id, nil
	}
	tok, ok := auth.Bearer(r)
	if !ok {
		return auth.Identity{}, auth.ErrUnauthenticated
	}
	cl, err := p.Verify(ctx, tok)
	if err != nil {
		return auth.Identity{}, err
	}
	if p.login != nil && cl.HasAudience(p.cfg.ClientID) {
		return auth.Identity{}, unauthenticated("browser tokens cannot be used as API credentials")
	}
	id, err := p.identity(cl)
	if err != nil {
		return auth.Identity{}, err
	}
	id.Expires, _, _ = cl.Time("exp")
	return id, nil
}

func (p *Provider) identity(cl claims.Set) (auth.Identity, error) {
	return cl.Identity(claims.Names{ID: p.cfg.IDClaim, User: p.cfg.UserClaim, Name: p.cfg.NameClaim, Groups: p.cfg.GroupsClaim})
}

type header struct {
	Alg  string   `json:"alg"`
	Kid  string   `json:"kid"`
	Crit []string `json:"crit"`
}

// Verify checks a token and returns its claims. An error wraps
// auth.ErrUnauthenticated for a bad token, and auth.ErrUnavailable when the
// keys cannot be fetched.
func (p *Provider) Verify(ctx context.Context, tok string) (claims.Set, error) {
	return p.verifyToken(ctx, tok, p.cfg.Audience)
}

func (p *Provider) verifyToken(ctx context.Context, tok, audience string) (claims.Set, error) {
	if len(tok) > maxToken {
		return nil, unauthenticated("the token is longer than %d bytes", maxToken)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil, unauthenticated("not a signed JWT")
	}
	var b64 = base64.RawURLEncoding.Strict()
	hb, err1 := b64.DecodeString(parts[0])
	pb, err2 := b64.DecodeString(parts[1])
	sig, err3 := b64.DecodeString(parts[2])
	if err := errors.Join(err1, err2, err3); err != nil {
		return nil, unauthenticated("bad base64 in the token")
	}
	var h header
	if err := json.Unmarshal(hb, &h); err != nil {
		return nil, unauthenticated("bad token header")
	}
	if h.Crit != nil {
		return nil, unauthenticated("the token has critical extensions")
	}
	if _, ok := algs[h.Alg]; !ok {
		return nil, unauthenticated("algorithm %q is not accepted", h.Alg)
	}
	keys, err := p.keysFor(ctx, h.Kid, h.Alg)
	if err != nil {
		return nil, err
	}
	signed := []byte(tok[:len(parts[0])+1+len(parts[1])])
	verified := false
	for _, k := range keys {
		if verify(h.Alg, k.pub, signed, sig) {
			verified = true
			break
		}
	}
	if !verified {
		return nil, unauthenticated("bad signature")
	}
	cl, err := claims.Parse(pb)
	if err != nil {
		return nil, unauthenticated("bad claims: %v", err)
	}
	if err := p.checkClaims(cl, audience); err != nil {
		return nil, err
	}
	return cl, nil
}

func (p *Provider) checkClaims(cl claims.Set, audience string) error {
	now := p.now()
	if iss, _ := cl["iss"].(string); iss != p.cfg.Issuer {
		return unauthenticated("issuer %q is not %q", iss, p.cfg.Issuer)
	}
	exp, ok, err := cl.Time("exp")
	switch {
	case err != nil:
		return unauthenticated("%v", err)
	case !ok:
		return unauthenticated("the token has no expiry")
	case !now.Before(exp):
		return unauthenticated("the token expired at %s", exp.UTC().Format(time.RFC3339))
	}
	nbf, ok, err := cl.Time("nbf")
	switch {
	case err != nil:
		return unauthenticated("%v", err)
	case ok && now.Add(leeway).Before(nbf):
		return unauthenticated("the token is not valid before %s", nbf.UTC().Format(time.RFC3339))
	}
	if a := audience; a != "" && !cl.HasAudience(a) {
		return unauthenticated("the token is not for %q", a)
	}
	return nil
}

// algs maps the accepted algorithms to their hashes. "none" and the HMAC
// algorithms are not accepted: a token must be signed with the issuer's key.
var algs = map[string]crypto.Hash{
	"RS256": crypto.SHA256, "RS384": crypto.SHA384, "RS512": crypto.SHA512,
	"PS256": crypto.SHA256, "PS384": crypto.SHA384, "PS512": crypto.SHA512,
	"ES256": crypto.SHA256, "ES384": crypto.SHA384, "ES512": crypto.SHA512,
	"EdDSA": 0, "Ed25519": 0,
}

// curves maps the ES algorithms to their curves.
var curves = map[string]elliptic.Curve{"ES256": elliptic.P256(), "ES384": elliptic.P384(), "ES512": elliptic.P521()}

// fits reports whether a key can check an algorithm's signatures.
func fits(alg string, pub crypto.PublicKey) bool {
	switch k := pub.(type) {
	case *rsa.PublicKey:
		return alg[0] == 'R' || alg[0] == 'P'
	case *ecdsa.PublicKey:
		return curves[alg] == k.Curve
	case ed25519.PublicKey:
		return alg == "EdDSA" || alg == "Ed25519"
	}
	return false
}

// verify checks a signature with a key that fits the algorithm.
func verify(alg string, pub crypto.PublicKey, signed, sig []byte) bool {
	if !fits(alg, pub) {
		return false
	}
	if k, ok := pub.(ed25519.PublicKey); ok {
		return ed25519.Verify(k, signed, sig)
	}
	hash := algs[alg]
	hh := hash.New()
	hh.Write(signed)
	digest := hh.Sum(nil)
	switch k := pub.(type) {
	case *rsa.PublicKey:
		if alg[0] == 'P' {
			return rsa.VerifyPSS(k, hash, digest, sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash, Hash: hash}) == nil
		}
		return rsa.VerifyPKCS1v15(k, hash, digest, sig) == nil
	case *ecdsa.PublicKey:
		// A JWS ECDSA signature is R and S, each the curve's size.
		size := (k.Curve.Params().BitSize + 7) / 8
		if len(sig) != 2*size {
			return false
		}
		r := new(big.Int).SetBytes(sig[:size])
		s := new(big.Int).SetBytes(sig[size:])
		return ecdsa.Verify(k, digest, r, s)
	}
	return false
}

// key is one key of the issuer's.
type key struct {
	kid, alg, use string
	pub           crypto.PublicKey
}

func (k key) usable(kid, alg string) bool {
	return (kid == "" || k.kid == kid) && (k.alg == "" || k.alg == alg) &&
		(k.use == "" || k.use == "sig") && fits(alg, k.pub)
}

func matching(keys []key, kid, alg string) []key {
	var out []key
	for _, k := range keys {
		if k.usable(kid, alg) {
			out = append(out, k)
		}
	}
	return out
}

// keysFor returns the issuer's keys that can check a token signed with alg by
// the key kid, or by any key if kid is empty.
func (p *Provider) keysFor(ctx context.Context, kid, alg string) ([]key, error) {
	p.mu.Lock()
	keys, fetched := p.keys, p.fetched
	p.mu.Unlock()
	if !fetched.IsZero() && p.now().Sub(fetched) < maxKeyAge {
		if m := matching(keys, kid, alg); len(m) > 0 {
			return m, nil
		}
	}
	keys, err := p.refresh(ctx)
	if m := matching(keys, kid, alg); len(m) > 0 {
		// Keys older than maxKeyAge still serve while the issuer is down.
		return m, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: the issuer's keys: %v", auth.ErrUnavailable, err)
	}
	if kid != "" {
		return nil, unauthenticated("the issuer has no key %q for %s", kid, alg)
	}
	return nil, unauthenticated("the issuer has no key for %s", alg)
}

// refresh fetches the keys, unless they were asked for within refetchEvery,
// and returns the newest keys there are and the last attempt's error.
func (p *Provider) refresh(ctx context.Context) ([]key, error) {
	p.fetching.Lock()
	defer p.fetching.Unlock()
	p.mu.Lock()
	if !p.tried.IsZero() && p.now().Sub(p.tried) < refetchEvery {
		defer p.mu.Unlock()
		return p.keys, p.err
	}
	jwksURL := p.cfg.JWKSURL
	p.mu.Unlock()

	// A client that goes away does not cut the fetch short for everyone
	// else waiting on it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	var keys []key
	var err error
	var doc *discovery
	if jwksURL == "" {
		doc, err = p.discover(ctx)
		if err == nil {
			jwksURL = doc.JWKSURI
		}
	}
	if err == nil {
		keys, err = p.fetchKeys(ctx, jwksURL)
		if err != nil && doc != nil {
			// A stale discovery URL must not survive a failed key fetch.
			p.discovering.Lock()
			if p.doc == doc {
				p.doc = nil
			}
			p.discovering.Unlock()
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.tried, p.err = p.now(), err
	if err == nil {
		p.keys, p.fetched = keys, p.tried
	}
	return p.keys, p.err
}

func (p *Provider) getJSON(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	res, err := p.cfg.Client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", u, res.Status)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	if err != nil {
		return fmt.Errorf("GET %s: %w", u, err)
	}
	if len(body) > 1<<20 {
		return fmt.Errorf("GET %s: the answer is larger than 1 MiB", u)
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("GET %s: %w", u, err)
	}
	return nil
}

type discovery struct {
	Issuer        string `json:"issuer"`
	JWKSURI       string `json:"jwks_uri"`
	Authorization string `json:"authorization_endpoint"`
	Token         string `json:"token_endpoint"`
}

// discover shares the issuer document between browser and bearer requests.
func (p *Provider) discover(ctx context.Context) (*discovery, error) {
	p.discovering.Lock()
	defer p.discovering.Unlock()
	if p.doc != nil {
		return p.doc, nil
	}
	var doc discovery
	u := strings.TrimSuffix(p.cfg.Issuer, "/") + "/.well-known/openid-configuration"
	if err := p.getJSON(ctx, u, &doc); err != nil {
		return nil, err
	}
	if doc.Issuer != p.cfg.Issuer {
		return nil, fmt.Errorf("%s names the issuer %q, not %q", u, doc.Issuer, p.cfg.Issuer)
	}
	if p.cfg.JWKSURL == "" {
		if err := checkURL("jwks_uri", doc.JWKSURI); err != nil {
			return nil, err
		}
	}
	// A partial document may suffice for API tokens. Retry discovery on
	// the next request if browser sign-in needs endpoints we didn't get.
	if p.login == nil || doc.browserEndpointsOK() {
		p.doc = &doc
	}
	return &doc, nil
}

type jwk struct {
	Kty, Kid, Use, Alg, Crv string
	N, E, X, Y              string
}

// fetchKeys fetches a JWKS and keeps the keys it can use.
func (p *Provider) fetchKeys(ctx context.Context, u string) ([]key, error) {
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := p.getJSON(ctx, u, &set); err != nil {
		return nil, err
	}
	var keys []key
	for _, j := range set.Keys {
		// Keys of other kinds, and of kinds this provider does not know,
		// are left out rather than failing the whole set.
		if pub, err := j.public(); err == nil {
			keys = append(keys, key{kid: j.Kid, alg: j.Alg, use: j.Use, pub: pub})
		}
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%s holds no key this provider can use", u)
	}
	return keys, nil
}

func (j jwk) public() (crypto.PublicKey, error) {
	b64 := base64.RawURLEncoding
	switch j.Kty {
	case "RSA":
		n, err1 := b64.DecodeString(j.N)
		e, err2 := b64.DecodeString(j.E)
		if err1 != nil || err2 != nil || len(e) == 0 || len(e) > 4 {
			return nil, errors.New("bad RSA key")
		}
		k := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		if k.N.BitLen() < 2048 || k.E < 3 || k.E%2 == 0 {
			return nil, errors.New("weak RSA key")
		}
		return k, nil
	case "EC":
		var c elliptic.Curve
		switch j.Crv {
		case "P-256":
			c = elliptic.P256()
		case "P-384":
			c = elliptic.P384()
		case "P-521":
			c = elliptic.P521()
		default:
			return nil, errors.New("unknown curve")
		}
		size := (c.Params().BitSize + 7) / 8
		x, err1 := b64.DecodeString(j.X)
		y, err2 := b64.DecodeString(j.Y)
		if err1 != nil || err2 != nil || len(x) != size || len(y) != size {
			return nil, errors.New("bad EC key")
		}
		// ParseUncompressedPublicKey checks that the point is on the curve.
		return ecdsa.ParseUncompressedPublicKey(c, append(append([]byte{4}, x...), y...))
	case "OKP":
		x, err := b64.DecodeString(j.X)
		if j.Crv != "Ed25519" || err != nil || len(x) != ed25519.PublicKeySize {
			return nil, errors.New("bad OKP key")
		}
		return ed25519.PublicKey(x), nil
	}
	return nil, errors.New("unknown key type")
}
