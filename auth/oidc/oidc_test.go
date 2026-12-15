package oidc

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/auth/authtest"
)

var b64 = base64.RawURLEncoding

// signer is one of the issuer's keys.
type signer struct {
	kid, alg string
	priv     crypto.Signer
	jwk      map[string]string
}

var (
	rsaOnce sync.Once
	rsaKeys []*rsa.PrivateKey
)

// rsaKey returns one of a few RSA keys, made once for all tests.
func rsaKey(i int) *rsa.PrivateKey {
	rsaOnce.Do(func() {
		for range 3 {
			k, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				panic(err)
			}
			rsaKeys = append(rsaKeys, k)
		}
	})
	return rsaKeys[i]
}

func newSigner(kid, alg string) *signer {
	s := &signer{kid: kid, alg: alg}
	switch alg[:2] {
	case "RS", "PS":
		k := rsaKey(0)
		if kid == "other" {
			k = rsaKey(1)
		}
		s.priv = k
		s.jwk = map[string]string{"kty": "RSA", "n": b64.EncodeToString(k.N.Bytes()), "e": b64.EncodeToString(big.NewInt(int64(k.E)).Bytes())}
	case "ES":
		c := map[string]elliptic.Curve{"ES256": elliptic.P256(), "ES384": elliptic.P384(), "ES512": elliptic.P521()}[alg]
		k, err := ecdsa.GenerateKey(c, rand.Reader)
		if err != nil {
			panic(err)
		}
		s.priv = k
		raw, _ := k.PublicKey.Bytes()
		size := (len(raw) - 1) / 2
		s.jwk = map[string]string{"kty": "EC", "crv": c.Params().Name, "x": b64.EncodeToString(raw[1 : 1+size]), "y": b64.EncodeToString(raw[1+size:])}
	default:
		pub, priv, _ := ed25519.GenerateKey(rand.Reader)
		s.priv = priv
		s.jwk = map[string]string{"kty": "OKP", "crv": "Ed25519", "x": b64.EncodeToString(pub)}
	}
	s.jwk["kid"] = kid
	s.jwk["use"] = "sig"
	return s
}

// sign makes a JWT with header fields hdr (alg and kid by default).
func (s *signer) sign(cl map[string]any, hdr map[string]any) string {
	h := map[string]any{"alg": s.alg, "kid": s.kid, "typ": "JWT"}
	for k, v := range hdr {
		if v == nil {
			delete(h, k)
		} else {
			h[k] = v
		}
	}
	hb, _ := json.Marshal(h)
	pb, _ := json.Marshal(cl)
	in := b64.EncodeToString(hb) + "." + b64.EncodeToString(pb)
	return in + "." + b64.EncodeToString(s.signature(s.alg, []byte(in)))
}

func (s *signer) signature(alg string, in []byte) []byte {
	if k, ok := s.priv.(ed25519.PrivateKey); ok {
		return ed25519.Sign(k, in)
	}
	hash := algs[alg]
	hh := hash.New()
	hh.Write(in)
	d := hh.Sum(nil)
	switch k := s.priv.(type) {
	case *rsa.PrivateKey:
		var sig []byte
		var err error
		if alg[0] == 'P' {
			sig, err = rsa.SignPSS(rand.Reader, k, hash, d, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
		} else {
			sig, err = rsa.SignPKCS1v15(rand.Reader, k, hash, d)
		}
		if err != nil {
			panic(err)
		}
		return sig
	case *ecdsa.PrivateKey:
		r, sv, err := ecdsa.Sign(rand.Reader, k, d)
		if err != nil {
			panic(err)
		}
		size := (k.Curve.Params().BitSize + 7) / 8
		out := make([]byte, 2*size)
		r.FillBytes(out[:size])
		sv.FillBytes(out[size:])
		return out
	}
	panic("unknown key")
}

// issuer is a fake OpenID Connect issuer.
type issuer struct {
	srv       *httptest.Server
	mu        sync.Mutex
	published []map[string]string
	down      atomic.Bool
	requests  atomic.Int64 // every request, also while down
	fetches   atomic.Int64
	discovery atomic.Int64
	claimIss  string // the issuer the configuration names, if not the URL
}

func newIssuer(t *testing.T, keys ...*signer) *issuer {
	is := &issuer{}
	is.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		is.requests.Add(1)
		if is.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			is.discovery.Add(1)
			iss := is.srv.URL
			if is.claimIss != "" {
				iss = is.claimIss
			}
			json.NewEncoder(w).Encode(map[string]string{"issuer": iss, "jwks_uri": is.srv.URL + "/keys"})
		case "/keys":
			is.fetches.Add(1)
			is.mu.Lock()
			defer is.mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"keys": is.published})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(is.srv.Close)
	is.publish(keys...)
	return is
}

func (is *issuer) publish(keys ...*signer) {
	is.mu.Lock()
	defer is.mu.Unlock()
	is.published = nil
	for _, k := range keys {
		is.published = append(is.published, k.jwk)
	}
}

func (is *issuer) stop() func() {
	is.down.Store(true)
	return func() { is.down.Store(false) }
}

func (is *issuer) provider(t *testing.T, cfg Config) *Provider {
	t.Helper()
	cfg.Issuer = is.srv.URL
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// claimsFor returns valid claims for alice from the issuer.
func (is *issuer) claimsFor(more map[string]any) map[string]any {
	cl := map[string]any{
		"iss": is.srv.URL, "sub": "0f6c-alice", "aud": "yap", "preferred_username": "Alice",
		"name": "Alice Doe", "groups": []string{"Dev", "eng:platform"},
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	for k, v := range more {
		if v == nil {
			delete(cl, k)
		} else {
			cl[k] = v
		}
	}
	return cl
}

func bearer(tok string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }
}

func authn(p *Provider, tok string) (auth.Identity, error) {
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	bearer(tok)(r)
	return p.Authenticate(context.Background(), r)
}

func TestConformance(t *testing.T) {
	k := newSigner("k1", "RS256")
	is := newIssuer(t, k)
	other := newSigner("other", "RS256")
	other.kid = "k1" // the same key ID, another key: a bad signature
	authtest.Run(t, authtest.Harness{
		New:     func(t *testing.T) auth.Provider { return is.provider(t, Config{Audience: "yap"}) },
		Valid:   bearer(k.sign(is.claimsFor(nil), nil)),
		Invalid: bearer(other.sign(is.claimsFor(nil), nil)),
		Expired: bearer(k.sign(is.claimsFor(map[string]any{"exp": time.Now().Add(-time.Minute).Unix()}), nil)),
		Down:    is.stop,
		Offline: true,
	})
}

func TestIdentity(t *testing.T) {
	k := newSigner("k1", "ES256")
	is := newIssuer(t, k)
	exp := time.Now().Add(30 * time.Minute).Truncate(time.Second)
	id, err := authn(is.provider(t, Config{}), k.sign(is.claimsFor(map[string]any{"exp": exp.Unix()}), nil))
	if err != nil {
		t.Fatal(err)
	}
	want := auth.Identity{ID: "0f6c-alice", User: "alice", Name: "Alice Doe", Person: true,
		Groups: []string{"dev", "eng:platform"}, Expires: exp}
	if id.ID != want.ID || id.User != want.User || id.Name != want.Name || !id.Person ||
		strings.Join(id.Groups, ",") != strings.Join(want.Groups, ",") || !id.Expires.Equal(want.Expires) {
		t.Errorf("identity %+v; want %+v", id, want)
	}
}

// TestClaims: the claims that give the identity can be chosen, also nested
// ones and ones whose names hold dots.
func TestClaims(t *testing.T) {
	k := newSigner("k1", "EdDSA")
	is := newIssuer(t, k)
	p := is.provider(t, Config{IDClaim: "oid", UserClaim: "upn", GroupsClaim: "realm_access.roles"})
	tok := k.sign(is.claimsFor(map[string]any{"oid": "u-42", "upn": "Bob@Example.org",
		"realm_access": map[string]any{"roles": []string{"Ops"}}}), nil)
	id, err := authn(p, tok)
	if err != nil {
		t.Fatal(err)
	}
	if id.ID != "u-42" || id.User != "bob@example.org" || strings.Join(id.Groups, ",") != "ops" {
		t.Errorf("identity %+v", id)
	}

	p = is.provider(t, Config{GroupsClaim: "https://example.org/groups"})
	id, err = authn(p, k.sign(is.claimsFor(map[string]any{"https://example.org/groups": "Admins"}), nil))
	if err != nil || strings.Join(id.Groups, ",") != "admins" {
		t.Errorf("a claim named with dots, holding one string: %+v, %v", id, err)
	}
}

func TestAlgorithms(t *testing.T) {
	for _, alg := range []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512", "EdDSA"} {
		k := newSigner("k-"+alg, alg)
		is := newIssuer(t, k)
		p := is.provider(t, Config{Audience: "yap"})
		if _, err := authn(p, k.sign(is.claimsFor(nil), nil)); err != nil {
			t.Errorf("%s: %v", alg, err)
		}
		// Without a kid, every key that fits is tried.
		if _, err := authn(p, k.sign(is.claimsFor(nil), map[string]any{"kid": nil})); err != nil {
			t.Errorf("%s without kid: %v", alg, err)
		}
	}
}

// TestRefused lists tokens that must give ErrUnauthenticated.
func TestRefused(t *testing.T) {
	rs := newSigner("rs", "RS256")
	es := newSigner("es", "ES256")
	enc := newSigner("enc", "RS256")
	enc.priv, enc.jwk = rsaKey(2), map[string]string{"kty": "RSA", "kid": "enc", "use": "enc",
		"n": b64.EncodeToString(rsaKey(2).N.Bytes()), "e": "AQAB"}
	// A key pinned to RS256, and a token signed with it by PS256.
	pinned := newSigner("pinned", "PS256")
	pinned.jwk["alg"] = "RS256"
	pinnedRS := &signer{kid: "pinned", alg: "RS256", priv: pinned.priv}
	small, _ := rsa.GenerateKey(rand.Reader, 1024)
	weak := &signer{kid: "weak", alg: "RS256", priv: small, jwk: map[string]string{"kty": "RSA", "kid": "weak",
		"n": b64.EncodeToString(small.N.Bytes()), "e": "AQAB"}}
	is := newIssuer(t, rs, es, enc, pinned, weak)
	p := is.provider(t, Config{Audience: "yap"})
	good := is.claimsFor(nil)
	with := func(more map[string]any) map[string]any { return is.claimsFor(more) }

	// The classic confusion: HS256 with the issuer's public key as the secret.
	pubDER, _ := x509.MarshalPKIXPublicKey(&rsaKey(0).PublicKey)
	hsIn := b64.EncodeToString([]byte(`{"alg":"HS256","kid":"rs"}`)) + "." + b64.EncodeToString(mustJSON(good))
	mac := hmac.New(sha256.New, pubDER)
	mac.Write([]byte(hsIn))
	hs := hsIn + "." + b64.EncodeToString(mac.Sum(nil))
	none := b64.EncodeToString([]byte(`{"alg":"none"}`)) + "." + b64.EncodeToString(mustJSON(good)) + "."

	valid := rs.sign(good, nil)
	parts := strings.Split(valid, ".")
	tampered := parts[0] + "." + b64.EncodeToString(mustJSON(with(map[string]any{"preferred_username": "mallory"}))) + "." + parts[2]
	short := es.sign(good, nil)
	short = short[:len(short)-4]

	for _, tc := range []struct{ name, tok string }{
		{"two parts", parts[0] + "." + parts[1]},
		{"bad base64", parts[0] + "." + parts[1] + "!." + parts[2]},
		{"padded base64", parts[0] + "=." + parts[1] + "." + parts[2]},
		{"alg none", none},
		{"HS256 with the public key", hs},
		{"tampered claims", tampered},
		{"ES256 signature cut short", short},
		{"RS256 header on an EC key", es.sign(good, map[string]any{"alg": "RS256"})},
		{"ES384 header on a P-256 key", es.sign(good, map[string]any{"alg": "ES384"})},
		{"a key for encryption", enc.sign(good, nil)},
		{"a key pinned to another alg", pinned.sign(good, nil)},
		{"a 1024-bit RSA key", weak.sign(good, nil)},
		{"critical extension", rs.sign(good, map[string]any{"crit": []string{"exp"}})},
		{"another issuer", rs.sign(with(map[string]any{"iss": "https://elsewhere.example"}), nil)},
		{"another audience", rs.sign(with(map[string]any{"aud": "billing"}), nil)},
		{"no audience", rs.sign(with(map[string]any{"aud": nil}), nil)},
		{"no expiry", rs.sign(with(map[string]any{"exp": nil}), nil)},
		{"expiry not a number", rs.sign(with(map[string]any{"exp": "tomorrow"}), nil)},
		{"expired", rs.sign(with(map[string]any{"exp": time.Now().Add(-time.Second).Unix()}), nil)},
		{"not yet valid", rs.sign(with(map[string]any{"nbf": time.Now().Add(5 * time.Minute).Unix()}), nil)},
		{"no subject", rs.sign(with(map[string]any{"sub": nil}), nil)},
		{"no username", rs.sign(with(map[string]any{"preferred_username": nil}), nil)},
		{"an unknown kid", newSigner("nobody", "RS256").sign(good, nil)},
		{"too long", rs.sign(with(map[string]any{"pad": strings.Repeat("x", maxToken)}), nil)},
	} {
		_, err := authn(p, tc.tok)
		if !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("%s: %v; want ErrUnauthenticated", tc.name, err)
		}
	}
	// The controls: the same keys and claims are accepted when nothing is wrong.
	for _, tok := range []string{valid, es.sign(good, nil), pinnedRS.sign(good, nil),
		rs.sign(with(map[string]any{"aud": []string{"billing", "yap"}}), nil),
		rs.sign(with(map[string]any{"nbf": time.Now().Add(30 * time.Second).Unix()}), nil)} {
		if _, err := authn(p, tok); err != nil {
			t.Errorf("control: %v", err)
		}
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// TestKeyRotation: a token signed with a key the provider has not seen makes
// it fetch the keys again, at most once in refetchEvery.
func TestKeyRotation(t *testing.T) {
	k1, k2 := newSigner("k1", "ES256"), newSigner("k2", "ES256")
	is := newIssuer(t, k1)
	p := is.provider(t, Config{})
	now := time.Now()
	p.now = func() time.Time { return now }
	if _, err := authn(p, k1.sign(is.claimsFor(nil), nil)); err != nil {
		t.Fatal(err)
	}
	if n := is.fetches.Load(); n != 1 {
		t.Fatalf("%d fetches; want 1", n)
	}
	is.publish(k1, k2)
	tok2 := k2.sign(is.claimsFor(nil), nil)
	if _, err := authn(p, tok2); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("a new key, just after a fetch: %v; want ErrUnauthenticated", err)
	}
	if n := is.fetches.Load(); n != 1 {
		t.Errorf("%d fetches within %s; want 1", n, refetchEvery)
	}
	now = now.Add(refetchEvery)
	if _, err := authn(p, tok2); err != nil {
		t.Errorf("a new key, %s later: %v", refetchEvery, err)
	}
	if n, d := is.fetches.Load(), is.discovery.Load(); n != 2 || d != 1 {
		t.Errorf("%d fetches and %d discoveries; want 2 and 1", n, d)
	}

	// Keys are fetched again after maxKeyAge, so a withdrawn key stops
	// working.
	is.publish(k2)
	// Valid for longer than the clock moves, so that only the key can fail.
	tok1 := k1.sign(is.claimsFor(map[string]any{"exp": time.Now().Add(3 * time.Hour).Unix()}), nil)
	if _, err := authn(p, tok1); err != nil {
		t.Errorf("k1 before maxKeyAge: %v", err)
	}
	now = now.Add(maxKeyAge)
	if _, err := authn(p, tok1); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("a withdrawn key after maxKeyAge: %v; want ErrUnauthenticated", err)
	}
}

// TestIssuerDown: old keys serve while the issuer is down; with no keys at
// all, a token is unavailable, not refused.
func TestIssuerDown(t *testing.T) {
	k := newSigner("k1", "ES256")
	is := newIssuer(t, k)
	p := is.provider(t, Config{})
	now := time.Now()
	p.now = func() time.Time { return now }
	tok := k.sign(is.claimsFor(map[string]any{"exp": time.Now().Add(3 * time.Hour).Unix()}), nil)
	if _, err := authn(p, tok); err != nil {
		t.Fatal(err)
	}
	restore := is.stop()
	now = now.Add(maxKeyAge + time.Minute)
	if _, err := authn(p, tok); err != nil {
		t.Errorf("old keys while the issuer is down: %v", err)
	}
	if _, err := authn(p, newSigner("k9", "ES256").sign(is.claimsFor(nil), nil)); !errors.Is(err, auth.ErrUnavailable) {
		t.Errorf("an unknown key while the issuer is down: %v; want ErrUnavailable", err)
	}
	restore()

	fresh := is.provider(t, Config{})
	fresh.now = p.now
	is.stop()
	if _, err := authn(fresh, tok); !errors.Is(err, auth.ErrUnavailable) {
		t.Errorf("no keys yet, issuer down: %v; want ErrUnavailable", err)
	}
	before := is.requests.Load()
	if _, err := authn(fresh, tok); !errors.Is(err, auth.ErrUnavailable) {
		t.Errorf("again: %v; want ErrUnavailable", err)
	}
	if after := is.requests.Load(); after != before {
		t.Errorf("the issuer was asked again within %s", refetchEvery)
	}
}

// TestClientGoesAway: a client that leaves while the keys are fetched does
// not leave the provider without keys for everyone else.
func TestClientGoesAway(t *testing.T) {
	k := newSigner("k1", "ES256")
	is := newIssuer(t, k)
	p := is.provider(t, Config{})
	tok := k.sign(is.claimsFor(nil), nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil)
	bearer(tok)(r)
	p.Authenticate(ctx, r)
	if _, err := authn(p, tok); err != nil {
		t.Errorf("the next client, right after one that left: %v", err)
	}
}

// TestDiscovery: a configuration that names another issuer is not trusted,
// and a JWKS URL that is set skips discovery.
func TestDiscovery(t *testing.T) {
	k := newSigner("k1", "ES256")
	is := newIssuer(t, k)
	is.claimIss = "https://elsewhere.example"
	tok := k.sign(is.claimsFor(nil), nil)
	if _, err := authn(is.provider(t, Config{}), tok); !errors.Is(err, auth.ErrUnavailable) || !strings.Contains(err.Error(), "elsewhere") {
		t.Errorf("a configuration naming another issuer: %v; want ErrUnavailable", err)
	}
	if _, err := authn(is.provider(t, Config{JWKSURL: is.srv.URL + "/keys"}), tok); err != nil {
		t.Errorf("with the JWKS URL set: %v", err)
	}
}

func TestNew(t *testing.T) {
	for _, tc := range []struct {
		cfg  Config
		want string
	}{
		{Config{}, "set YAP_OIDC_ISSUER"},
		{Config{Issuer: "login.example"}, "not a URL"},
		{Config{Issuer: "http://login.example"}, "must be https"},
		{Config{Issuer: "https://login.example", JWKSURL: "http://login.example/keys"}, "must be https"},
	} {
		if _, err := New(tc.cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("New(%+v): %v; want %q", tc.cfg, err, tc.want)
		}
	}
	for _, iss := range []string{"https://login.example", "http://127.0.0.1:9000", "http://localhost/realms/x"} {
		if _, err := New(Config{Issuer: iss}); err != nil {
			t.Errorf("New(%s): %v", iss, err)
		}
	}
}
