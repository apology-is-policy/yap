// Package server is Yap's HTTP server: the MCP endpoint, the wake endpoint,
// and the authentication in front of both.
package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/internal/name"
	"github.com/apology-is-policy/yap/policy"
	"github.com/apology-is-policy/yap/store"
)

// Version is reported to MCP clients.
var Version = "dev"

// Config holds what the server needs.
type Config struct {
	Store  store.Store
	Auth   auth.Provider
	Policy *policy.Holder
	// PublicURL is where clients reach the server, for example
	// https://yap.example. It is used in texts and wake set-up.
	PublicURL string
	Log       *slog.Logger
	// Now returns the current time; tests replace it.
	Now func() time.Time
	// WakeHold is how long /wake holds a request; 50 seconds if zero.
	WakeHold time.Duration
	// WakeTokenCmd is the command the wake script runs to get a bearer
	// token, such as the identity system's own sign-in tool. wake_setup
	// passes it on. Without it, agents are asked to find one.
	WakeTokenCmd string
	// RelayURL is where the other processes that serve this Yap reach this
	// one, such as http://10.0.0.7:8080. It is needed only when several
	// processes share the store: a file download that reaches one process
	// is passed to the process that holds the sender's upload.
	RelayURL string
	// FileMax is the largest file Yap relays; DefaultFileMax if zero.
	FileMax int64
	// Extensions are compile-time extensions that add MCP tools and explorer
	// pages.
	Extensions []Extension
}

// Server serves Yap.
type Server struct {
	cfg          Config
	log          *slog.Logger
	now          func() time.Time
	ids          *identityCache
	schemas      *mcp.SchemaCache
	mux          *http.ServeMux
	events       store.Notifier
	exts         []Extension
	extStyles    []string
	instructions string
	// instance names this process to the others, for file relays.
	instance    string
	relay       relays
	relayClient *http.Client
}

// New returns a server.
func New(cfg Config) (*Server, error) {
	if cfg.Store == nil || cfg.Auth == nil || cfg.Policy == nil {
		return nil, errors.New("server: Store, Auth and Policy are required")
	}
	s := &Server{
		cfg:     cfg,
		log:     cfg.Log,
		now:     cfg.Now,
		ids:     newIdentityCache(10000),
		schemas: mcp.NewSchemaCache(),
		mux:     http.NewServeMux(),
		relay:   relays{up: map[int64]*upload{}},
		// No overall timeout: a relayed download lasts as long as the file.
		relayClient: &http.Client{Transport: &http.Transport{Proxy: nil, ResponseHeaderTimeout: fileMeet + 10*time.Second}},
	}
	b := make([]byte, 8)
	rand.Read(b)
	s.instance = hex.EncodeToString(b)
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.events = cfg.Store.Events(); s.events == nil {
		s.events = resyncEvery(resyncInterval)
	}
	mcpHandler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return s.mcpServer(callerFrom(r.Context()))
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, Logger: s.log})

	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
	})
	s.mux.Handle("/mcp", s.authenticate(mcpHandler))
	s.mux.Handle("GET /wake", s.authenticate(http.HandlerFunc(s.serveWake)))
	s.mux.HandleFunc("GET /yap-wake.mjs", s.serveScript)
	if rm, ok := cfg.Auth.(auth.ResourceMetadata); ok {
		s.mux.HandleFunc("GET /.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(rm.ProtectedResource())
		})
	}
	if l, ok := cfg.Auth.(auth.Login); ok {
		s.mux.Handle("/login/", http.NewCrossOriginProtection().Handler(l.LoginHandler()))
	}
	s.routeExplorer()
	s.routeFiles()
	if err := s.setupExtensions(cfg.Extensions); err != nil {
		return nil, err
	}
	return s, nil
}

// Handler returns the server's HTTP handler.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// An upload of a file is as long as the file; the relay checks it
		// against the size its sender declared.
		if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/files/") {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		}
		rec := &statusRecorder{ResponseWriter: w, status: 200}
		start := s.now()
		info := &requestInfo{}
		s.mux.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), requestInfoKey{}, info)))
		if r.URL.Path == "/healthz" {
			return
		}
		status := rec.status
		if !rec.wrote && r.Context().Err() != nil {
			status = 499 // the client went away before an answer
		}
		who := ""
		if c := callerFrom(r.Context()); c != nil {
			who = c.person.ID
		}
		if c := rec.caller; c != nil {
			who = c.person.ID
		}
		attrs := []any{"method", r.Method, "path", r.URL.Path, "status", status, "person", who}
		if t := info.tool(); t != "" {
			attrs = append(attrs, "tool", t)
		}
		s.log.Info("request", append(attrs, "ms", s.now().Sub(start).Milliseconds())...)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
	caller *caller
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status, r.wrote = code, true
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.ResponseWriter.Write(b)
}

// requestInfo collects what the request log names besides the request
// itself: the tool an MCP request called.
type requestInfo struct {
	mu    sync.Mutex
	tools []string
}

type requestInfoKey struct{}

func (i *requestInfo) tool() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return strings.Join(i.tools, ",")
}

// noteTool records a tool call for the request log.
func noteTool(ctx context.Context, name string) {
	if i, ok := ctx.Value(requestInfoKey{}).(*requestInfo); ok {
		i.mu.Lock()
		i.tools = append(i.tools, name)
		i.mu.Unlock()
	}
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// caller is the authenticated person behind a request.
type caller struct {
	id     auth.Identity
	person store.Person
}

func (c *caller) principal() policy.Principal {
	return policy.Principal{User: c.id.User, Groups: c.id.Groups, Person: c.id.Person}
}

type callerKey struct{}

func callerFrom(ctx context.Context) *caller {
	c, _ := ctx.Value(callerKey{}).(*caller)
	return c
}

// authenticate puts the caller in the request's context, or answers 401,
// 403 or 503.
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := s.identify(r)
		switch {
		case errors.Is(err, auth.ErrUnauthenticated):
			if ch, ok := s.cfg.Auth.(auth.Challenger); ok {
				ch.Challenge(w, r)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="yap"`)
			http.Error(w, "missing or invalid credential", http.StatusUnauthorized)
			return
		case err != nil:
			s.log.Warn("identity provider", "err", err)
			w.Header().Set("Retry-After", "15")
			http.Error(w, "identity service unavailable", http.StatusServiceUnavailable)
			return
		}
		if rec, ok := w.(*statusRecorder); ok {
			rec.caller = c
		}
		if !s.cfg.Policy.Current().Admits(c.principal()) {
			http.Error(w, fmt.Sprintf("%s is not admitted by this Yap's policy", c.id.User), http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, c)))
	})
}

// identify returns the caller, from the cache or from the provider.
func (s *Server) identify(r *http.Request) (*caller, error) {
	now := s.now()
	var key [32]byte
	// Identities are cached under the Authorization header only. Cookies
	// may be shared by different people, and a provider that trusts other
	// headers asks not to be cached at all.
	cred := r.Header.Get("Authorization")
	if _, no := s.cfg.Auth.(auth.Uncacheable); no {
		cred = ""
	}
	if cred != "" {
		key = sha256.Sum256([]byte(cred))
		if c, ok := s.ids.get(key, now); ok {
			return c, nil
		}
	}
	id, err := s.cfg.Auth.Authenticate(r.Context(), r)
	if err != nil {
		if errors.Is(err, auth.ErrUnauthenticated) {
			// A reason, such as a token for another audience, helps whoever
			// sets the provider up. A missing credential is not worth a line.
			if err != auth.ErrUnauthenticated {
				s.log.Info("credential refused", "reason", err.Error())
			}
			return nil, auth.ErrUnauthenticated
		}
		return nil, fmt.Errorf("%w: %v", auth.ErrUnavailable, err)
	}
	id.User = strings.ToLower(strings.TrimSpace(id.User))
	if id.ID == "" || id.User == "" {
		return nil, fmt.Errorf("%w: the provider returned an identity without ID or User", auth.ErrUnavailable)
	}
	if len(id.ID) > maxIDLen {
		return nil, fmt.Errorf("%w: the provider returned an ID longer than %d bytes", auth.ErrUnavailable, maxIDLen)
	}
	if !id.Expires.IsZero() && !id.Expires.After(now) {
		return nil, auth.ErrUnauthenticated
	}
	// Group names are compared lowercase and may contain any character but
	// white space, such as "eng:platform". An identity may carry thousands.
	groups := make([]string, 0, len(id.Groups))
	for _, g := range id.Groups {
		if g = strings.ToLower(strings.TrimSpace(g)); g != "" {
			groups = append(groups, g)
		}
	}
	slices.Sort(groups)
	id.Groups = slices.Compact(groups)
	p, err := s.cfg.Store.SeePerson(r.Context(), store.Person{
		ID: id.ID, User: id.User, Display: id.Name, Person: id.Person, Groups: id.Groups, Handle: name.Handle(id.User),
	}, now)
	if err != nil {
		return nil, fmt.Errorf("%w: storage: %v", auth.ErrUnavailable, err)
	}
	c := &caller{id: id, person: p}
	if cred != "" {
		until := now.Add(10 * time.Minute)
		if !id.Expires.IsZero() && id.Expires.Before(until) {
			until = id.Expires
		}
		s.ids.put(key, c, until)
	}
	return c, nil
}

// identityCache maps credential hashes to callers. It never holds the
// credentials themselves.
type identityCache struct {
	mu  sync.Mutex
	max int
	m   map[[32]byte]cachedCaller
}

type cachedCaller struct {
	c     *caller
	until time.Time
}

func newIdentityCache(max int) *identityCache {
	return &identityCache{max: max, m: map[[32]byte]cachedCaller{}}
}

func (ic *identityCache) get(k [32]byte, now time.Time) (*caller, bool) {
	ic.mu.Lock()
	defer ic.mu.Unlock()
	e, ok := ic.m[k]
	if !ok || !now.Before(e.until) {
		delete(ic.m, k)
		return nil, false
	}
	return e.c, true
}

func (ic *identityCache) put(k [32]byte, c *caller, until time.Time) {
	ic.mu.Lock()
	defer ic.mu.Unlock()
	if len(ic.m) >= ic.max {
		// Drop expired entries; if that frees nothing, drop everything.
		now := time.Now()
		for k, e := range ic.m {
			if !now.Before(e.until) {
				delete(ic.m, k)
			}
		}
		if len(ic.m) >= ic.max {
			clear(ic.m)
		}
	}
	ic.m[k] = cachedCaller{c: c, until: until}
}

// maxIDLen bounds a person's ID, which storage keeps in keys and indexes.
const maxIDLen = 200

// resyncInterval is how often waiting requests look again when the store
// has no notifier.
const resyncInterval = time.Second

// resyncEvery stands in for a store without a notifier: every subscriber
// hears EvResync at that interval, and waiting requests look again.
type resyncEvery time.Duration

func (d resyncEvery) Subscribe() (<-chan store.Event, func()) {
	ch := make(chan store.Event, 1)
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(time.Duration(d))
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				select {
				case ch <- store.Event{Kind: store.EvResync}:
				default:
				}
			}
		}
	}()
	var once sync.Once
	return ch, func() { once.Do(func() { close(stop) }) }
}

func (resyncEvery) Publish(context.Context, store.Event) error { return nil }
