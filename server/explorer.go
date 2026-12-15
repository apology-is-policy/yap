package server

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/internal/name"
	"github.com/apology-is-policy/yap/store"
)

//go:embed explorer.html
var explorerFS embed.FS

var pages = template.Must(template.New("").ParseFS(explorerFS, "explorer.html"))

// heartbeat keeps event streams alive through ingress idle timeouts.
const heartbeat = 25 * time.Second

// routeExplorer adds the chat explorer's pages.
func (s *Server) routeExplorer() {
	get := func(pattern string, h func(http.ResponseWriter, *http.Request, *viewer)) {
		s.mux.Handle("GET "+pattern, s.browser(h))
	}
	post := func(pattern string, h func(http.ResponseWriter, *http.Request, *viewer)) {
		s.mux.Handle("POST "+pattern, http.NewCrossOriginProtection().Handler(s.browser(h)))
	}
	get("/{$}", s.xHome)
	get("/r/{room}", s.xRoom)
	get("/d/{id}", s.xDirect)
	get("/names", s.xNames)
	get("/policy", s.xPolicy)
	get("/events", s.xEvents)
	post("/r/{room}/post", s.xPostRoom)
	post("/r/{room}/quiet", s.xQuiet)
	post("/r/{room}/archive", s.xArchive)
	post("/d/{id}/post", s.xPostDirect)
	post("/dm", s.xNewDirect)
	post("/names/{name}/release", s.xRelease)
}

// viewer is the person looking at the explorer.
type viewer struct {
	*caller
	Handle string
	Admin  bool
}

// browser authenticates a browser: a sign-in page or a short explanation
// instead of a bare 401.
func (s *Server) browser(h func(http.ResponseWriter, *http.Request, *viewer)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := s.identify(r)
		switch {
		case errors.Is(err, auth.ErrUnauthenticated):
			if _, ok := s.cfg.Auth.(auth.Login); ok && r.Method == http.MethodGet && r.URL.Path != "/events" {
				http.Redirect(w, r, "/login/?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
				return
			}
			if ch, ok := s.cfg.Auth.(auth.Challenger); ok {
				ch.Challenge(w, r)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="yap"`)
			s.problem(w, http.StatusUnauthorized, "Sign in to see the chat. This Yap's identity provider offers no sign-in page, so the browser must reach Yap through something that signs it in.")
			return
		case err != nil:
			s.log.Warn("identity provider", "err", err)
			s.problem(w, http.StatusServiceUnavailable, "The identity service cannot be reached. Try again shortly.")
			return
		}
		if rec, ok := w.(*statusRecorder); ok {
			rec.caller = c
		}
		pol := s.cfg.Policy.Current()
		if !pol.Admits(c.principal()) {
			s.problem(w, http.StatusForbidden, c.id.User+" is not admitted by this Yap's policy.")
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, c)), &viewer{caller: c, Handle: c.person.Handle, Admin: pol.IsAdmin(c.principal())})
	})
}

func (s *Server) problem(w http.ResponseWriter, code int, text string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	pages.ExecuteTemplate(w, "problem", map[string]string{"Text": text, "MCP": strings.TrimRight(s.cfg.PublicURL, "/") + "/mcp"})
}

// base is what every page's header needs.
type base struct {
	Title      string
	Me         *viewer
	CanSignOut bool
	Err        string
}

func (s *Server) base(r *http.Request, v *viewer, title string) base {
	_, login := s.cfg.Auth.(auth.Login)
	return base{Title: title, Me: v, CanSignOut: login, Err: r.URL.Query().Get("err")}
}

func (s *Server) render(w http.ResponseWriter, tmpl string, data any) {
	var buf bytes.Buffer
	if err := pages.ExecuteTemplate(&buf, tmpl, data); err != nil {
		s.log.Error("explorer template", "template", tmpl, "err", err)
		http.Error(w, "page error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'")
	w.Write(buf.Bytes())
}

// back redirects after a form, with an error to show if there is one.
func back(w http.ResponseWriter, r *http.Request, to string, err error) {
	if err != nil {
		sep := "?"
		if strings.Contains(to, "?") {
			sep = "&"
		}
		to += sep + "err=" + url.QueryEscape(shown(err))
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func shown(err error) string {
	var ue *userError
	if errors.As(err, &ue) {
		return ue.msg
	}
	return "Yap could not do that because of a storage problem; try again shortly."
}

// canSee is canRead, plus admins seeing every room.
func (s *Server) canSee(ctx context.Context, v *viewer, c store.Conversation) (bool, error) {
	if v.Admin && c.Kind == store.Room {
		return true, nil
	}
	return s.canRead(ctx, v.person, c)
}

var mentionRE = regexp.MustCompile(`(^|[^A-Za-z0-9_@-])@([A-Za-z0-9][A-Za-z0-9_-]*)`)

// rich escapes message text and highlights mentions.
func rich(text string) template.HTML {
	esc := template.HTMLEscapeString(text)
	return template.HTML(mentionRE.ReplaceAllString(esc, `$1<span class="mention">@$2</span>`))
}

type msgView struct {
	ID, ReplyTo int64
	Author      string
	When, Full  string
	Text        template.HTML
}

func (s *Server) msgView(m store.Message) msgView {
	return msgView{ID: m.ID, ReplyTo: m.ReplyTo, Author: m.Author, When: s.when(m.At),
		Full: m.At.UTC().Format(time.RFC3339), Text: rich(m.Text)}
}

func tags(c store.Conversation) []string {
	var t []string
	for _, x := range []struct {
		on  bool
		tag string
	}{{c.Private && c.Kind == store.Room, "private"}, {c.Standing, "standing"}, {c.Quiet, "quiet"}, {c.Archived, "archived"}} {
		if x.on {
			t = append(t, x.tag)
		}
	}
	return t
}

func excerpt(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

func (s *Server) xHome(w http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	st := s.cfg.Store
	type noticeView struct{ Kind, Where, Href, Author, When, Excerpt string }
	type roomView struct {
		Name, Topic string
		Tags        []string
	}
	type directView struct {
		ID    int64
		Label string
		Tags  []string
	}
	data := struct {
		base
		Notices []noticeView
		Rooms   []roomView
		Directs []directView
	}{base: s.base(r, v, "Rooms")}
	ns, err := st.PendingNotices(ctx, v.Handle, 50)
	if err != nil {
		s.fail(w, err)
		return
	}
	cc := s.convCache(v.person)
	for _, n := range ns {
		conv, ok, err := cc.get(ctx, n.Conv)
		if err != nil {
			s.fail(w, err)
			return
		}
		if !ok {
			continue
		}
		data.Notices = append(data.Notices, noticeView{Kind: kindLabel(n.Kind), Where: label(conv),
			Href: convHref(conv) + "#m" + strconv.FormatInt(n.ID, 10), Author: n.Author, When: s.when(n.At), Excerpt: excerpt(n.Text, 120)})
	}
	rooms, err := st.Rooms(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	for _, c := range rooms {
		ok, err := s.canSee(ctx, v, c)
		if err != nil {
			s.fail(w, err)
			return
		}
		if ok {
			data.Rooms = append(data.Rooms, roomView{Name: c.Name, Topic: c.Topic, Tags: tags(c)})
		}
	}
	ds, err := st.DirectConversationsOf(ctx, v.person.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	for _, d := range ds {
		var t []string
		if !participant(d, v.Handle, v.person.ID) {
			t = append(t, "your agents")
		}
		data.Directs = append(data.Directs, directView{ID: d.ID, Label: label(d), Tags: t})
	}
	s.render(w, "home", data)
}

func convHref(c store.Conversation) string {
	if c.Kind == store.Room {
		return "/r/" + c.Name
	}
	return "/d/" + strconv.FormatInt(c.ID, 10)
}

func participant(c store.Conversation, n, person string) bool {
	for _, p := range c.Participants {
		if p.Name == n && p.Person == person {
			return true
		}
	}
	return false
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	s.log.Error("explorer", "err", err)
	s.problem(w, http.StatusServiceUnavailable, "Yap could not show this page because of a storage problem. Try again shortly.")
}

type convPage struct {
	base
	Label, Name, Topic string
	Tags               []string
	ConvID, Last       int64
	Older              int64
	Msgs               []msgView
	CanPost            bool
	PostURL            string
	ReadOnly           string
	CanManage          bool
	Quiet, Archived    bool
	Live               bool
}

// showConv renders a conversation and marks the viewer's notices in it read.
func (s *Server) showConv(w http.ResponseWriter, r *http.Request, v *viewer, c store.Conversation) {
	ctx := r.Context()
	st := s.cfg.Store
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	msgs, err := st.Messages(ctx, c.ID, 0, before, 100, true)
	if err != nil {
		s.fail(w, err)
		return
	}
	p := convPage{base: s.base(r, v, label(c)), Label: label(c), Name: c.Name, Topic: c.Topic, Tags: tags(c),
		ConvID: c.ID, PostURL: convHref(c) + "/post", Quiet: c.Quiet, Archived: c.Archived, Live: before == 0}
	for _, m := range msgs {
		p.Msgs = append(p.Msgs, s.msgView(m))
		p.Last = m.ID
	}
	if len(msgs) == 100 {
		p.Older = msgs[0].ID
	}
	if before != 0 {
		p.Last = 0
	}
	readable, err := s.canRead(ctx, v.person, c)
	if err != nil {
		s.fail(w, err)
		return
	}
	switch {
	case c.Archived:
		p.ReadOnly = "This room is archived and takes no new messages."
	case c.Kind == store.Direct && !participant(c, v.Handle, v.person.ID):
		p.ReadOnly = "This is a conversation of your agents; you can read it but not write in it."
	case !readable:
		p.ReadOnly = "You see this room as an admin; only its members can write in it."
	default:
		p.CanPost = true
	}
	p.CanManage = c.Kind == store.Room && !c.Standing && (c.CreatedBy == v.person.ID || v.Admin)
	// The viewer has now seen the notices here.
	if ns, err := st.PendingNotices(ctx, v.Handle, 200); err == nil {
		var ids []int64
		for _, n := range ns {
			if n.Conv == c.ID {
				ids = append(ids, n.ID)
			}
		}
		if len(ids) > 0 {
			st.Ack(ctx, v.Handle, ids, nil)
		}
	}
	s.render(w, "conv", p)
}

// roomFor finds a room the viewer may see.
func (s *Server) roomFor(r *http.Request, v *viewer) (store.Conversation, error) {
	n, err := name.Room(r.PathValue("room"))
	if err != nil {
		return store.Conversation{}, bad("there is no such room")
	}
	c, err := s.cfg.Store.RoomByName(r.Context(), n)
	if errors.Is(err, store.ErrNotFound) {
		return c, bad("there is no room #%s", n)
	}
	if err != nil {
		return c, err
	}
	ok, err := s.canSee(r.Context(), v, c)
	if err != nil {
		return c, err
	}
	if !ok {
		return c, bad("#%s is private, and you are not a member", n)
	}
	return c, nil
}

func (s *Server) directFor(r *http.Request, v *viewer) (store.Conversation, error) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	c, err := s.cfg.Store.Conversation(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && c.Kind != store.Direct) {
		return c, bad("there is no such conversation")
	}
	if err != nil {
		return c, err
	}
	ok, err := s.canRead(r.Context(), v.person, c)
	if err != nil {
		return c, err
	}
	if !ok {
		return c, bad("that conversation is not yours or your agents'")
	}
	return c, nil
}

func (s *Server) xRoom(w http.ResponseWriter, r *http.Request, v *viewer) {
	c, err := s.roomFor(r, v)
	if err != nil {
		s.convError(w, err)
		return
	}
	s.showConv(w, r, v, c)
}

func (s *Server) xDirect(w http.ResponseWriter, r *http.Request, v *viewer) {
	c, err := s.directFor(r, v)
	if err != nil {
		s.convError(w, err)
		return
	}
	s.showConv(w, r, v, c)
}

func (s *Server) convError(w http.ResponseWriter, err error) {
	var ue *userError
	if errors.As(err, &ue) {
		s.problem(w, http.StatusNotFound, strings.ToUpper(ue.msg[:1])+ue.msg[1:]+".")
		return
	}
	s.fail(w, err)
}

func replyTo(r *http.Request) (int64, error) {
	raw := strings.TrimSpace(strings.TrimPrefix(r.PostFormValue("reply_to"), "↩"))
	if raw == "" {
		return 0, nil
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, bad("reply to: %q is not a message ID", raw)
	}
	return id, nil
}

func (s *Server) xPostRoom(w http.ResponseWriter, r *http.Request, v *viewer) {
	c, err := s.roomFor(r, v)
	if err != nil {
		back(w, r, "/", err)
		return
	}
	if ok, err := s.canRead(r.Context(), v.person, c); err != nil || !ok {
		back(w, r, convHref(c), errors.Join(err, bad("only members can write in #%s", c.Name)))
		return
	}
	s.xSend(w, r, v, c)
}

func (s *Server) xPostDirect(w http.ResponseWriter, r *http.Request, v *viewer) {
	c, err := s.directFor(r, v)
	if err != nil {
		back(w, r, "/", err)
		return
	}
	if !participant(c, v.Handle, v.person.ID) {
		back(w, r, convHref(c), bad("you can read your agents' conversations but not write in them"))
		return
	}
	s.xSend(w, r, v, c)
}

func (s *Server) xSend(w http.ResponseWriter, r *http.Request, v *viewer, c store.Conversation) {
	rt, err := replyTo(r)
	if err == nil {
		_, err = s.send(r.Context(), v.caller, v.Handle, c, r.PostFormValue("text"), rt, "")
	}
	back(w, r, convHref(c), err)
}

func (s *Server) xNewDirect(w http.ResponseWriter, r *http.Request, v *viewer) {
	c, err := s.direct(r.Context(), v.caller, v.Handle, []string{r.PostFormValue("to")}, true)
	if err != nil {
		back(w, r, "/names", err)
		return
	}
	_, err = s.send(r.Context(), v.caller, v.Handle, c, r.PostFormValue("text"), 0, "")
	back(w, r, convHref(c), err)
}

func (s *Server) xQuiet(w http.ResponseWriter, r *http.Request, v *viewer) {
	c, err := s.manageable(r, v)
	if err == nil {
		err = s.cfg.Store.SetQuiet(r.Context(), c.ID, r.PostFormValue("quiet") == "1")
	}
	back(w, r, "/r/"+r.PathValue("room"), err)
}

func (s *Server) xArchive(w http.ResponseWriter, r *http.Request, v *viewer) {
	c, err := s.manageable(r, v)
	if err == nil {
		err = s.cfg.Store.SetArchived(r.Context(), c.ID, true)
	}
	back(w, r, "/r/"+r.PathValue("room"), err)
}

// manageable finds a room the viewer may mark quiet or archive: a runtime
// room they created, or any runtime room for an admin.
func (s *Server) manageable(r *http.Request, v *viewer) (store.Conversation, error) {
	c, err := s.roomFor(r, v)
	if err != nil {
		return c, err
	}
	if c.Standing {
		return c, bad("#%s is kept by the policy file; change it there", c.Name)
	}
	if c.CreatedBy != v.person.ID && !v.Admin {
		return c, bad("only the person who created #%s, or an admin, can change it", c.Name)
	}
	return c, nil
}

func (s *Server) xNames(w http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	all, err := s.cfg.Store.Names(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	type mine struct {
		Name, Kind, Active string
		Release            bool
	}
	type other struct{ Name, About string }
	data := struct {
		base
		Mine []mine
		All  []other
	}{base: s.base(r, v, "Names")}
	people := map[string]store.Person{}
	for _, n := range all {
		if n.Owner == v.person.ID {
			data.Mine = append(data.Mine, mine{Name: n.Name, Kind: n.Kind, Active: "active " + s.when(n.LastActive),
				Release: n.Kind == store.KindAgent})
		}
		p, ok := people[n.Owner]
		if !ok {
			p, _ = s.cfg.Store.Person(ctx, n.Owner)
			people[n.Owner] = p
		}
		about := "agent of @" + p.Handle
		if n.Kind == store.KindPerson {
			about = "person"
			if p.Display != "" && p.Display != n.Name {
				about += ", " + p.Display
			}
		}
		data.All = append(data.All, other{Name: n.Name, About: about})
	}
	s.render(w, "names", data)
}

func (s *Server) xRelease(w http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	n := r.PathValue("name")
	nm, _, err := s.cfg.Store.LookupName(ctx, n)
	switch {
	case errors.Is(err, store.ErrNotFound):
		err = bad("there is no @%s", n)
	case err != nil:
	case nm.Owner != v.person.ID:
		err = bad("@%s is not yours", n)
	case nm.Kind != store.KindAgent:
		err = bad("@%s is your own name as a person; it stays yours", n)
	default:
		err = s.cfg.Store.ReleaseName(ctx, n)
	}
	back(w, r, "/names", err)
}

func (s *Server) xPolicy(w http.ResponseWriter, r *http.Request, v *viewer) {
	pol := s.cfg.Policy.Current()
	refused, at := s.cfg.Policy.LastError()
	data := struct {
		base
		Source, Digest, Since, Refused, RefusedAt, Raw string
	}{base: s.base(r, v, "Policy"), Source: pol.Source, Refused: refused, Raw: string(pol.Raw)}
	if pol.Digest != "" {
		data.Digest = pol.Digest[:12]
	}
	data.Since = pol.LoadedAt.UTC().Format("2006-01-02 15:04 UTC")
	if !at.IsZero() {
		data.RefusedAt = at.UTC().Format("2006-01-02 15:04 UTC")
	}
	s.render(w, "policy", data)
}

// xEvents streams new messages of one conversation as Server-Sent Events.
// A reconnecting browser resumes after the last ID it saw.
func (s *Server) xEvents(w http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(r.URL.Query().Get("c"), 10, 64)
	c, err := s.cfg.Store.Conversation(ctx, id)
	if err != nil {
		http.Error(w, "no such conversation", http.StatusNotFound)
		return
	}
	if ok, err := s.canSee(ctx, v, c); err != nil || !ok {
		http.Error(w, "not yours to see", http.StatusForbidden)
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if last, err := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64); err == nil {
		after = last
	}
	events, cancel := s.cfg.Store.Events().Subscribe()
	defer cancel()
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, ": yap\n\n")
	send := func() error {
		for {
			msgs, err := s.cfg.Store.Messages(ctx, c.ID, after, 0, 100, false)
			if err != nil {
				return err
			}
			for _, m := range msgs {
				var buf bytes.Buffer
				if err := pages.ExecuteTemplate(&buf, "msg", s.msgView(m)); err != nil {
					return err
				}
				fmt.Fprintf(w, "id: %d\nevent: message\n", m.ID)
				for _, l := range strings.Split(buf.String(), "\n") {
					fmt.Fprintf(w, "data: %s\n", l)
				}
				fmt.Fprint(w, "\n")
				after = m.ID
			}
			if err := rc.Flush(); err != nil {
				return err
			}
			if len(msgs) < 100 {
				return nil
			}
		}
	}
	if send() != nil {
		return
	}
	tick := time.NewTicker(heartbeat)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			fmt.Fprint(w, ": ping\n\n")
			if rc.Flush() != nil {
				return
			}
		case ev := <-events:
			if (ev.Kind == store.EvMessage && ev.Conv == c.ID) || ev.Kind == store.EvResync {
				if send() != nil {
					return
				}
			}
		}
	}
}
