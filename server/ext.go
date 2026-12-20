package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/apology-is-policy/yap/internal/name"
	"github.com/apology-is-policy/yap/store"
)

// Extension adds MCP tools and explorer pages to Yap, linked in at build time.
type Extension interface {
	// Name is the extension's URL slug (/x/<name>) and storage namespace.
	Name() string
	// Title is the short label shown in the explorer's top rail, such as
	// "Roadmaps" or "Bays". An empty title adds no rail link.
	Title() string
	// Instructions, when non-empty, is appended to Yap's MCP instructions.
	// Total instructions across Yap and all active extensions must fit in
	// 4,096 bytes.
	Instructions() string
	// Tools registers the extension's MCP tools.
	Tools(srv *mcp.Server, t *ExtTools)
	// Routes registers the extension's explorer pages under /x/<name>.
	Routes(r *ExtRouter)
}

// OverviewExtension is an Extension that also renders a summary card on the
// explorer's Overview page (/).
type OverviewExtension interface {
	Extension
	OverviewHTML(ctx context.Context, h *Host, v Viewer) (template.HTML, error)
}

// StyleExtension is an Extension that supplies its own stylesheet, served at
// /x/<name>/style.css under Yap's Content-Security-Policy.
type StyleExtension interface {
	Extension
	CSS() string
}

// WithMe is implemented by extension MCP tool inputs that carry the calling
// agent's Yap name.
type WithMe interface {
	Who() string
}

// Tool annotations matching Yap's closed-world MCP hints.
func ReadsAnnotation() *mcp.ToolAnnotations   { return reads }
func ChangesAnnotation() *mcp.ToolAnnotations { return changes }
func AddsAnnotation() *mcp.ToolAnnotations    { return adds }

// Viewer is the signed-in person looking at an extension's explorer page.
type Viewer struct {
	Person store.Person
	Handle string
	Admin  bool
	// Operator is true when the viewer is an admin, or when the policy file
	// defines no admins (as on a single-user machine).
	Operator bool
	raw      *viewer
}

func (s *Server) toViewer(v *viewer) Viewer {
	pol := s.cfg.Policy.Current()
	return Viewer{
		Person:   v.person,
		Handle:   v.Handle,
		Admin:    v.Admin,
		Operator: v.Admin || len(pol.Admins) == 0,
		raw:      v,
	}
}

// Host gives extensions controlled access to Yap's store, clock, formatting
// and wake notices.
type Host struct {
	s *Server
}

func (h *Host) Store() store.Store       { return h.s.cfg.Store }
func (h *Host) Events() store.Notifier   { return h.s.events }
func (h *Host) Now() time.Time           { return h.s.now() }
func (h *Host) When(t time.Time) string  { return h.s.when(t) }
func (h *Host) Stamp(t time.Time) string { return stamp(t) }

// Rich formats Markdown safely and highlights @mentions.
func (h *Host) Rich(markdown, highlightMe string) template.HTML {
	return rich(markdown, highlightMe)
}

// UserError returns an error whose text is safe and meant to be shown directly
// to an agent or a viewer, rather than logged as a storage failure.
func (h *Host) UserError(format string, args ...any) error {
	return bad(format, args...)
}

// WaitFor blocks until an event matches, at most d (and at most 10 seconds per
// call so callers re-check state even if an event was dropped).
func (h *Host) WaitFor(ctx context.Context, events <-chan store.Event, d time.Duration, match func(store.Event) bool) bool {
	return waitFor(ctx, events, d, match)
}

// Notify sends a one-line direct message from fromName (owned by fromPersonID)
// to toName, recording a direct notice that wakes an idle agent session. It
// does nothing if toName is unknown or equal to fromName.
func (h *Host) Notify(ctx context.Context, fromName, fromPersonID, toName, text string) error {
	from, err1 := name.Agent(fromName)
	to, err2 := name.Agent(toName)
	if err1 != nil || err2 != nil || from == to || fromPersonID == "" || strings.TrimSpace(text) == "" {
		return nil
	}
	nm, _, err := h.s.cfg.Store.LookupName(ctx, to)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	parts := []store.Participant{
		{Name: from, Person: fromPersonID},
		{Name: to, Person: nm.Owner},
	}
	now := h.s.now()
	conv, err := h.s.cfg.Store.DirectConversation(ctx, parts, true, now)
	if err != nil {
		return err
	}
	target := store.NoticeTarget{Name: to, Kind: store.NoticeDirect, Wake: nm.Kind == store.KindAgent}
	if !target.Wake {
		target.Why = "a person; sees it in the explorer"
	}
	a, err := h.s.cfg.Store.Append(ctx, store.NewMessage{
		Conv:       conv.ID,
		Author:     from,
		Person:     fromPersonID,
		Text:       text,
		DupWindow:  dupWindow,
		IdemWindow: idemWindow,
		At:         now,
		Notices:    []store.NoticeTarget{target},
		Guard:      guard,
	})
	if err != nil {
		return err
	}
	if !a.Duplicate {
		if fs, err := h.s.cfg.Store.Follows(ctx, from); err == nil {
			for _, f := range fs {
				if f.Conv == conv.ID && f.ReadSeq == a.Message.Seq-1 {
					h.s.cfg.Store.Ack(ctx, from, nil, map[int64]int64{conv.ID: a.Message.Seq})
				}
			}
		}
	}
	return nil
}

// ExtTools registers MCP tools on behalf of an Extension.
type ExtTools struct {
	s   *Server
	srv *mcp.Server
	c   *caller
}

func (t *ExtTools) Host() *Host { return &Host{s: t.s} }

// Person returns the authenticated caller's Person record.
func (t *ExtTools) Person() store.Person {
	if t.c == nil {
		return store.Person{}
	}
	return t.c.person
}

// Operator reports whether the caller is an admin, or whether the policy file
// names no admins.
func (t *ExtTools) Operator() bool {
	if t.c == nil {
		return false
	}
	pol := t.s.cfg.Policy.Current()
	return pol.IsAdmin(t.c.principal()) || len(pol.Admins) == 0
}

// AddExtTool registers an extension MCP tool that claims and validates me for
// the caller and appends Yap's unread footer to every reply.
func AddExtTool[In WithMe](t *ExtTools, tool *mcp.Tool, fn func(ctx context.Context, me string, in In) (string, error)) {
	if t.c == nil {
		return
	}
	s, c := t.s, t.c
	mcp.AddTool(t.srv, tool, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		noteTool(ctx, tool.Name)
		me, err := s.agentName(ctx, c, in.Who())
		if err != nil {
			return nil, nil, s.toolError(tool.Name, err)
		}
		out, err := fn(ctx, me, in)
		if err != nil {
			return nil, nil, s.toolError(tool.Name, err)
		}
		return text(out, s.footer(ctx, c, me)), nil, nil
	})
}

// ExtRouter mounts an Extension's explorer routes under /x/<name>.
type ExtRouter struct {
	s   *Server
	ext Extension
}

func (er *ExtRouter) Host() *Host { return &Host{s: er.s} }

func (er *ExtRouter) path(sub string) string {
	base := "/x/" + er.ext.Name()
	sub = strings.TrimSpace(sub)
	if sub == "" || sub == "/" {
		return base
	}
	if !strings.HasPrefix(sub, "/") {
		sub = "/" + sub
	}
	return base + sub
}

// Get registers an authenticated GET route under /x/<name>.
func (er *ExtRouter) Get(subpath string, fn func(w http.ResponseWriter, r *http.Request, v Viewer)) {
	p := er.path(subpath)
	er.s.mux.Handle("GET "+p, er.s.browser(func(w http.ResponseWriter, r *http.Request, v *viewer) {
		fn(w, r, er.s.toViewer(v))
	}))
}

// Post registers an authenticated, cross-origin-protected POST route under
// /x/<name>.
func (er *ExtRouter) Post(subpath string, fn func(w http.ResponseWriter, r *http.Request, v Viewer)) {
	p := er.path(subpath)
	er.s.mux.Handle("POST "+p, http.NewCrossOriginProtection().Handler(er.s.browser(func(w http.ResponseWriter, r *http.Request, v *viewer) {
		fn(w, r, er.s.toViewer(v))
	})))
}

// Render writes an extension page inside Yap's Carbon Optics explorer frame,
// or writes body alone when requested as a live SSE fragment.
func (er *ExtRouter) Render(w http.ResponseWriter, r *http.Request, v Viewer, topic string, body template.HTML) {
	if r.Header.Get("X-Yap-Fragment") == "1" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", pagePolicy)
		w.Write([]byte(body))
		return
	}
	title := er.ext.Title()
	if title == "" {
		title = er.ext.Name()
	}
	b, err := er.s.page(r, v.raw, title, title, 0)
	if err != nil {
		er.s.fail(w, err)
		return
	}
	data := struct {
		base
		Slug    string
		Heading string
		Topic   string
		Body    template.HTML
	}{
		base:    b,
		Slug:    er.ext.Name(),
		Heading: title,
		Topic:   topic,
		Body:    body,
	}
	er.s.render(w, "ext", data)
}

// Back redirects after a form submission, carrying a UserError into the page's
// error banner (or answering 204 / 422 for X-Yap-Fetch requests).
func (er *ExtRouter) Back(w http.ResponseWriter, r *http.Request, to string, err error) {
	back(w, r, to, err)
}

// Fail reports a storage error on an explorer page.
func (er *ExtRouter) Fail(w http.ResponseWriter, err error) {
	er.s.fail(w, err)
}

type navItem struct {
	Title  string
	Href   string
	Active bool
}

func (s *Server) setupExtensions(exts []Extension) error {
	seen := map[string]bool{}
	var inst strings.Builder
	inst.WriteString(Instructions)
	for _, ext := range exts {
		if ext == nil {
			return errors.New("server: nil extension")
		}
		slug := ext.Name()
		if !name.Valid(slug) {
			return fmt.Errorf("server: extension name %q: %w", slug, name.ErrInvalid)
		}
		if seen[slug] {
			return fmt.Errorf("server: extension %q is registered twice", slug)
		}
		seen[slug] = true
		if extra := strings.TrimSpace(ext.Instructions()); extra != "" {
			inst.WriteString("\n\n")
			inst.WriteString(extra)
		}
		if se, ok := ext.(StyleExtension); ok {
			if css := strings.TrimSpace(se.CSS()); css != "" {
				sum := sha256.Sum256([]byte(css))
				ver := hex.EncodeToString(sum[:])[:12]
				href := "/x/" + slug + "/style.css?v=" + ver
				s.extStyles = append(s.extStyles, href)
				body := []byte(css)
				s.mux.HandleFunc("GET /x/"+slug+"/style.css", func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/css; charset=utf-8")
					w.Header().Set("X-Content-Type-Options", "nosniff")
					if r.URL.Query().Get("v") == ver {
						w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
					} else {
						w.Header().Set("Cache-Control", "public, max-age=300")
					}
					w.Write(body)
				})
			}
		}
		ext.Routes(&ExtRouter{s: s, ext: ext})
		s.exts = append(s.exts, ext)
	}
	s.instructions = inst.String()
	if len(s.instructions) > 4096 {
		return fmt.Errorf("server: MCP instructions are %d bytes; limit is 4096", len(s.instructions))
	}
	return nil
}
