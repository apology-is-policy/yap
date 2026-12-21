// Package yap is the Yap chat server for AI coding assistants and the people
// who work with them.
//
// The standard binary is cmd/yap. To build Yap with an identity provider of
// your own, write a Go package that implements auth.Provider and a main
// package of three lines:
//
//	package main
//
//	import (
//		"github.com/apology-is-policy/yap"
//		"example.org/myauth"
//	)
//
//	func main() { yap.MainFunc(myauth.New) }
//
// [MainFunc] builds the provider when the server starts, after the flags are
// read, and stops with the provider's error if it cannot be built. [Main] takes
// a provider that exists already. A storage of your own is added with
// [WithStorage].
package yap

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/auth/header"
	"github.com/apology-is-policy/yap/auth/introspection"
	"github.com/apology-is-policy/yap/auth/loopback"
	"github.com/apology-is-policy/yap/auth/oidc"
	"github.com/apology-is-policy/yap/auth/token"
	"github.com/apology-is-policy/yap/ext/bays"
	"github.com/apology-is-policy/yap/ext/roadmaps"
	"github.com/apology-is-policy/yap/policy"
	"github.com/apology-is-policy/yap/server"
	"github.com/apology-is-policy/yap/store"
	"github.com/apology-is-policy/yap/store/sqlstore"
)

// OpenStore opens a storage from the part of --store after its scheme.
type OpenStore func(ctx context.Context, dsn string, log *slog.Logger) (store.Store, error)

// Option changes how Main runs.
type Option func(*options)

type options struct {
	stores map[string]OpenStore
	exts   []server.Extension
}

// WithStorage adds a storage: --store SCHEME:REST calls open with the whole
// value of --store.
func WithStorage(scheme string, open OpenStore) Option {
	return func(o *options) { o.stores[scheme] = open }
}

// WithExtension adds compile-time extensions to Yap: each registers its own
// MCP tools and explorer pages.
func WithExtension(exts ...server.Extension) Option {
	return func(o *options) { o.exts = append(o.exts, exts...) }
}

// NewProvider builds an identity provider, typically from its own environment
// variables. An error stops the server with that error.
type NewProvider func() (auth.Provider, error)

// Main runs the yap command with the identity provider p and exits. With a nil
// provider, the --auth flag chooses a built-in one.
func Main(p auth.Provider, opts ...Option) {
	var np NewProvider
	if p != nil {
		np = func() (auth.Provider, error) { return p, nil }
	}
	MainFunc(np, opts...)
}

// MainFunc runs the yap command and exits. It calls newProvider when the
// server starts, after the flags are read, so that "yap version" and
// "yap help" need none of the provider's settings. With a nil newProvider,
// the --auth flag chooses a built-in provider.
func MainFunc(newProvider NewProvider, opts ...Option) {
	os.Exit(Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr, newProvider, opts...))
}

const usage = `Yap is a chat server for AI coding assistants and the people who work with them.

Usage:
  yap serve [flags]    run the server
  yap version          print the version

Flags of serve (each also as an environment variable):
`

// Run runs the yap command with args and returns the exit code. newProvider is
// as for [MainFunc].
func Run(ctx context.Context, args []string, stdout, stderr io.Writer, newProvider NewProvider, opts ...Option) int {
	o := &options{stores: map[string]OpenStore{}}
	for _, opt := range opts {
		opt(o)
	}
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "version":
		fmt.Fprintln(stdout, "yap", version())
		return 0
	case "serve":
	case "help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "yap: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
	fs := flag.NewFlagSet("yap serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	listen := fs.String("listen", env("YAP_LISTEN", "127.0.0.1:8080"), "address to listen on (YAP_LISTEN)")
	public := fs.String("url", env("YAP_URL", ""), "public URL clients use, https unless on loopback (YAP_URL)")
	storeDSN := fs.String("store", env("YAP_STORE", "sqlite:yap.db"), "storage: sqlite:PATH or a postgres:// URL (YAP_STORE)")
	policyPath := fs.String("policy", env("YAP_POLICY", ""), "policy file; without one, every person may connect (YAP_POLICY)")
	wakeTokenCmd := fs.String("wake-token-cmd", env("YAP_WAKE_TOKEN_CMD", ""),
		"command the wake script runs to get a token, given to agents in wake_setup (YAP_WAKE_TOKEN_CMD)")
	relayURL := fs.String("relay-url", env("YAP_RELAY_URL", ""),
		"where the other processes that share the store reach this one, such as http://10.0.0.7:8080;\n"+
			"needed with replicas, so that a file download can reach the process holding the upload (YAP_RELAY_URL)")
	fileMax := fs.String("file-max", env("YAP_FILE_MAX", "1G"), "largest file Yap relays, in bytes or with K, M or G (YAP_FILE_MAX)")
	extNames := fs.String("ext", env("YAP_EXT", ""), "built-in extensions, comma-separated: roadmaps, bays (YAP_EXT)")
	authName := "built in"
	if newProvider == nil {
		authName = env("YAP_AUTH", "")
		fs.StringVar(&authName, "auth", authName, "identity provider: "+builtins+"; each reads its settings from YAP_<NAME>_* (YAP_AUTH)")
	}
	fs.Usage = func() { fmt.Fprint(stderr, usage); fs.PrintDefaults() }
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	max, err := parseSize(*fileMax)
	if err != nil {
		fmt.Fprintf(stderr, "yap: --file-max: %v\n", err)
		return 2
	}
	builtExts, err := builtinExtensions(*extNames, o.exts)
	if err != nil {
		fmt.Fprintf(stderr, "yap: --ext: %v\n", err)
		return 2
	}
	o.exts = append(builtExts, o.exts...)
	cfg := config{listen: *listen, public: *public, dsn: *storeDSN, policy: *policyPath,
		auth: authName, newProvider: newProvider, wakeTokenCmd: *wakeTokenCmd, relayURL: *relayURL, fileMax: max}
	if err := serve(ctx, log, cfg, o); err != nil {
		log.Error("yap", "err", err)
		return 1
	}
	return 0
}

func version() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, d := range append([]*debug.Module{&bi.Main}, bi.Deps...) {
			if d.Path == "github.com/apology-is-policy/yap" && d.Version != "" && d.Version != "(devel)" {
				return d.Version
			}
		}
	}
	return "dev"
}

// builtins names the built-in identity providers.
const builtins = "oidc, introspection, header, token and loopback"

func builtinExtensions(list string, existing []server.Extension) ([]server.Extension, error) {
	if strings.TrimSpace(list) == "" {
		return nil, nil
	}
	have := map[string]bool{}
	for _, e := range existing {
		if e != nil {
			have[e.Name()] = true
		}
	}
	var out []server.Extension
	for raw := range strings.SplitSeq(list, ",") {
		nm := strings.ToLower(strings.TrimSpace(raw))
		if nm == "" {
			continue
		}
		if have[nm] {
			continue
		}
		have[nm] = true
		switch nm {
		case "roadmaps":
			out = append(out, roadmaps.New())
		case "bays":
			b, err := bays.FromEnv()
			if err != nil {
				return nil, err
			}
			out = append(out, b)
		default:
			return nil, fmt.Errorf("unknown extension %q; the built-in ones are roadmaps and bays", nm)
		}
	}
	return out, nil
}

func builtinProvider(name, public string) (auth.Provider, error) {
	switch name {
	case "oidc":
		return provider(oidc.FromEnvAt(public))
	case "introspection":
		return provider(introspection.FromEnv())
	case "header":
		return provider(header.FromEnv())
	case "token":
		return provider(token.FromEnv())
	case "loopback":
		return provider(loopback.FromEnv())
	case "":
		return nil, errors.New("choose one with --auth or YAP_AUTH")
	}
	return nil, fmt.Errorf("%q is not a built-in one; the built-in ones are %s", name, builtins)
}

// provider returns p as an auth.Provider, or nil with the error.
func provider[P auth.Provider](p P, err error) (auth.Provider, error) {
	if err != nil {
		return nil, err
	}
	return p, nil
}

// checkPublicURL refuses plain HTTP except on loopback.
func checkPublicURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("--url %q is not a URL", raw)
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return fmt.Errorf("--url %s: credentials must not travel over plain HTTP; use https", raw)
	}
	return fmt.Errorf("--url %s: want https://", raw)
}

// parseSize reads a size in bytes, or with the suffix K, M or G (powers of
// 1024).
func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	mult := int64(1)
	for i, suf := range []string{"K", "M", "G"} {
		if strings.HasSuffix(s, suf) {
			s, mult = strings.TrimSuffix(s, suf), int64(1)<<(10*(i+1))
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 1 || n > (1<<50)/mult {
		return 0, fmt.Errorf("want a size such as 1G or 500M")
	}
	return n * mult, nil
}

// checkRelayURL accepts an http or https URL with a host and no path.
func checkRelayURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || strings.Trim(u.Path, "/") != "" ||
		u.RawQuery != "" || u.User != nil {
		return fmt.Errorf("--relay-url %q: want http://HOST:PORT or https://HOST:PORT", raw)
	}
	return nil
}

type config struct {
	listen, public, dsn, policy, auth string
	newProvider                       NewProvider
	wakeTokenCmd                      string
	relayURL                          string
	fileMax                           int64
}

func serve(ctx context.Context, log *slog.Logger, cfg config, o *options) error {
	listen, public, dsn, policyPath := cfg.listen, cfg.public, cfg.dsn, cfg.policy
	if public == "" {
		public = "http://" + listen
	}
	if err := checkPublicURL(public); err != nil {
		return err
	}
	if strings.ContainsAny(cfg.wakeTokenCmd, "\n\r") {
		return errors.New("--wake-token-cmd: one line, please")
	}
	if err := checkRelayURL(cfg.relayURL); err != nil {
		return err
	}
	var p auth.Provider
	var err error
	if cfg.newProvider != nil {
		p, err = cfg.newProvider()
		if err == nil && p == nil {
			err = errors.New("no provider")
		}
	} else {
		p, err = builtinProvider(cfg.auth, public)
	}
	if err != nil {
		return fmt.Errorf("identity provider: %w", err)
	}
	if _, ok := p.(*loopback.Provider); ok && !loopback.IsHost(listen) {
		return fmt.Errorf("loopback provider: --listen %q must be a loopback address, such as 127.0.0.1:8080", listen)
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	var st store.Store
	scheme, _, _ := strings.Cut(dsn, ":")
	if open, ok := o.stores[scheme]; ok {
		st, err = open(ctx, dsn, log)
	} else {
		st, err = sqlstore.Open(ctx, dsn, log)
	}
	if err != nil {
		return err
	}
	defer st.Close()

	apply := func(pol *policy.Policy) error {
		var rooms []store.Conversation
		for _, n := range pol.RoomNames() {
			r := pol.Rooms[n]
			members := make([]string, len(r.Members))
			for i, m := range r.Members {
				members[i] = m.String()
			}
			rooms = append(rooms, store.Conversation{Name: n, Topic: r.Topic, Private: r.Private, Members: members, Quiet: r.Quiet})
		}
		return st.SyncStandingRooms(ctx, rooms, time.Now())
	}
	holder, err := policy.Load(policyPath, apply)
	if err != nil {
		return err
	}
	if policyPath == "" {
		log.Warn("no policy file: every person the identity provider accepts may connect")
	}
	go holder.Watch(ctx, 2*time.Second, log)

	server.Version = version()
	srv, err := server.New(server.Config{Store: st, Auth: p, Policy: holder, PublicURL: public, Log: log,
		WakeTokenCmd: cfg.wakeTokenCmd, RelayURL: strings.TrimRight(cfg.relayURL, "/"), FileMax: cfg.fileMax,
		Extensions: o.exts})
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	hs := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	log.Info("yap serving", "version", version(), "listen", ln.Addr().String(), "url", public)
	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hs.Shutdown(shut)
	return nil
}
