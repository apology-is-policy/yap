package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apology-is-policy/yap/auth"
	"github.com/apology-is-policy/yap/internal/md"
	"github.com/apology-is-policy/yap/internal/name"
	"github.com/apology-is-policy/yap/store"
)

//go:embed explorer.html
var explorerFS embed.FS

var pages = template.Must(template.New("").ParseFS(explorerFS, "explorer.html"))

// The explorer's stylesheet and script.
//
//go:embed assets
var assetFS embed.FS

// assetVersion changes whenever an asset does. Pages ask for assets with it,
// so browsers may keep them for a year.
var assetVersion = func() string {
	h := sha256.New()
	fs.WalkDir(assetFS, "assets", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := assetFS.ReadFile(p)
			fmt.Fprintf(h, "%s %d\n", p, len(b))
			h.Write(b)
		}
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:12]
}()

var assetTypes = map[string]string{
	".css":   "text/css; charset=utf-8",
	".js":    "text/javascript; charset=utf-8",
	".woff2": "font/woff2",
}

// serveAsset serves the explorer's assets to anyone: they hold nothing
// private.
func serveAsset(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	ct, ok := assetTypes[path.Ext(name)]
	b, err := assetFS.ReadFile("assets/" + name)
	if !ok || err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.Query().Get("v") == assetVersion || path.Ext(name) == ".woff2" {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=300")
	}
	w.Write(b)
}

// pagePolicy lets pages load only the explorer's own assets: no inline
// script or style, no framing by other sites, and forms only to Yap.
const pagePolicy = "default-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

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
	s.mux.HandleFunc("GET /assets/{file}", serveAsset)
	get("/{$}", s.xHome)
	get("/r/{room}", s.xRoom)
	get("/r/{room}/t/{msg}", s.xRoomThread)
	get("/d/{id}", s.xDirect)
	get("/d/{id}/t/{msg}", s.xDirectThread)
	get("/search", s.xSearch)
	get("/names", s.xNames)
	get("/policy", s.xPolicy)
	get("/events", s.xEvents)
	get("/older", s.xOlder)
	post("/r/{room}/post", s.xPostRoom)
	post("/r/{room}/pin", s.xPinRoom)
	post("/r/{room}/quiet", s.xQuiet)
	post("/r/{room}/archive", s.xArchive)
	post("/d/{id}/post", s.xPostDirect)
	post("/d/{id}/pin", s.xPinDirect)
	post("/dm", s.xNewDirect)
	post("/names/{name}/release", s.xRelease)
	s.routeAdmin()
}

// viewer is the person looking at the explorer.
type viewer struct {
	*caller
	Handle   string
	Admin    bool
	Operator bool
}

// browser authenticates a browser: a sign-in page or a short explanation
// instead of a bare 401.
func (s *Server) browser(h func(http.ResponseWriter, *http.Request, *viewer)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := s.identify(r)
		switch {
		case errors.Is(err, auth.ErrUnauthenticated):
			if s.hasLogin && auth.BrowserRequest(r) {
				// A redirect here would replace a live fragment with the
				// login form or start OIDC in a background request.
				if r.Method == http.MethodGet && r.URL.Path != "/events" && r.URL.Path != "/older" &&
					r.Header.Get("X-Yap-Fragment") == "" && r.Header.Get("X-Yap-Fetch") == "" {
					http.Redirect(w, r, "/login/?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
				} else {
					w.Header().Set("WWW-Authenticate", `Bearer realm="yap"`)
					http.Error(w, "Session expired. Sign in again in another tab, then retry.", http.StatusUnauthorized)
				}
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
		adm := pol.IsAdmin(c.principal())
		h(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, c)), &viewer{
			caller:   c,
			Handle:   c.person.Handle,
			Admin:    adm,
			Operator: adm || len(pol.Admins) == 0,
		})
	})
}

func (s *Server) problem(w http.ResponseWriter, code int, text string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", pagePolicy)
	w.WriteHeader(code)
	pages.ExecuteTemplate(w, "problem", map[string]string{"Text": text, "MCP": strings.TrimRight(s.cfg.PublicURL, "/") + "/mcp", "V": assetVersion})
}

// base is what every page's frame needs: the rail, the side pane and the
// status bar.
type base struct {
	Title      string
	Context    string // what the rail shows after the name
	Me         *viewer
	CanSignOut bool
	Err        string
	Side       []sideGroup
	Agents     []sideAgent
	Nav        []navItem
	Styles     []string
	Stream     string // the page's event stream
	Version, V string // Yap's version, and the assets'
}

type sideAgent struct {
	Name    string
	Color   int
	Waiting bool
}

type sideGroup struct {
	Title string
	Items []sideItem
}

// sideItem is a conversation in the side pane, and on the overview.
type sideItem struct {
	Href, Label, Topic string
	Conv, Seq          int64
	Tags               []string
	Mark               string // the one tag the side pane shows
	Mentions           int    // notices for the viewer not yet seen
	Active, Dim        bool
}

// page returns the frame of a page about the conversation active, or of no
// conversation if active is 0.
func (s *Server) page(r *http.Request, v *viewer, title, where string, active int64) (base, error) {
	ctx := r.Context()
	st := s.cfg.Store
	b := base{Title: title, Context: where, Me: v, CanSignOut: s.hasLogin, Err: r.URL.Query().Get("err"),
		Styles: s.extStyles, Stream: "/events", Version: Version, V: assetVersion}
	for _, ext := range s.exts {
		if t := ext.Title(); t != "" {
			b.Nav = append(b.Nav, navItem{Title: t, Href: "/x/" + ext.Name(), Active: title == t})
		}
	}
	mentions, _, err := st.NoticeCounts(ctx, v.Handle)
	if err != nil {
		return b, err
	}
	item := func(c store.Conversation, t []string) sideItem {
		it := sideItem{Href: convHref(c), Label: label(c), Topic: c.Topic, Conv: c.ID, Seq: c.LastSeq, Tags: t,
			Mentions: mentions[c.ID], Active: c.ID == active, Dim: c.Archived}
		for _, m := range []string{"archived", "private", "quiet", "your agents"} {
			if slices.Contains(t, m) {
				it.Mark = m
				break
			}
		}
		return it
	}
	rooms, err := st.Rooms(ctx)
	if err != nil {
		return b, err
	}
	g := sideGroup{Title: "Rooms"}
	for _, c := range rooms {
		ok, err := s.canSee(ctx, v, c)
		if err != nil {
			return b, err
		}
		if ok {
			g.Items = append(g.Items, item(c, tags(c)))
		}
	}
	// Archived rooms go last.
	slices.SortStableFunc(g.Items, func(a, b sideItem) int {
		switch {
		case a.Dim == b.Dim:
			return 0
		case a.Dim:
			return 1
		}
		return -1
	})
	b.Side = append(b.Side, g)
	ds, err := st.DirectConversationsOf(ctx, v.person.ID)
	if err != nil {
		return b, err
	}
	g = sideGroup{Title: "Direct"}
	for _, d := range ds {
		var t []string
		if !participant(d, v.Handle, v.person.ID) {
			t = append(t, "your agents")
		}
		g.Items = append(g.Items, item(d, t))
	}
	b.Side = append(b.Side, g)
	if allNames, err := st.Names(ctx); err == nil {
		since := s.now().Add(-waitingFor)
		for _, n := range allNames {
			if n.Kind != store.KindAgent {
				continue
			}
			w, _ := st.Waiting(ctx, n.Name, since)
			b.Agents = append(b.Agents, sideAgent{Name: n.Name, Color: authorColor(n.Name), Waiting: w})
		}
		slices.SortStableFunc(b.Agents, func(a, b sideAgent) int {
			if a.Waiting != b.Waiting {
				if a.Waiting {
					return -1
				}
				return 1
			}
			return strings.Compare(a.Name, b.Name)
		})
	}
	return b, nil
}

func (s *Server) render(w http.ResponseWriter, tmpl string, data any) {
	var buf bytes.Buffer
	if err := pages.ExecuteTemplate(&buf, tmpl, data); err != nil {
		s.log.Error("explorer template", "template", tmpl, "err", err)
		http.Error(w, "page error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", pagePolicy)
	w.Write(buf.Bytes())
}

// back redirects after a form, with an error to show if there is one. The
// page's script, which posts without leaving the page, gets 204, or 422 and
// the error.
func back(w http.ResponseWriter, r *http.Request, to string, err error) {
	if r.Header.Get("X-Yap-Fetch") == "1" {
		if err != nil {
			http.Error(w, shown(err), http.StatusUnprocessableEntity)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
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

// rich shows message text, its Markdown formatted, and highlights the
// mentions of names, those of me most when me is not empty.
func rich(text, me string) template.HTML {
	return template.HTML(md.HTML(text, func(n string) string {
		l := strings.ToLower(n)
		if !name.Valid(l) {
			return ""
		}
		class := "mention"
		if me != "" && l == me {
			class = "mention me"
		}
		return `<span class="` + class + `">@` + template.HTMLEscapeString(n) + `</span>`
	}))
}

type msgView struct {
	ID, ReplyTo, Seq int64
	ThreadRoot       int64
	Replies          int
	ThreadHref       string
	PinURL           string
	Pinned           bool
	Drawer           bool
	Author           string
	Color            int    // deterministic optical accent slot 0..5
	Owner            string // whose agent wrote it; empty when a person did
	When, Full       string
	Text             template.HTML
	ForMe            bool       // it mentions the viewer
	Alt              bool       // every other message, by sequence number, is shaded
	Quote            *quoteView // the start of the message it replies to
}

// authorColor maps an agent name deterministically to one of the six Halcyon
// optical accent slots (0..5).
func authorColor(n string) int {
	sum := sha256.Sum256([]byte(n))
	return int(binary.BigEndian.Uint64(sum[:8]) % 6)
}

type quoteView struct {
	ID     int64
	Author string
	Text   template.HTML
	Cut    bool // the message goes on beyond what the quote holds
}

// A quote holds at most this much of the message replied to. The page
// shows its first ten lines until the viewer opens it.
const (
	quoteLines = 40
	quoteBytes = 4000
)

// clip returns the start of text that a quote holds, and whether it is
// all of it.
func clip(text string) (string, bool) {
	cut := false
	if ls := strings.SplitN(text, "\n", quoteLines+1); len(ls) > quoteLines {
		text, cut = strings.Join(ls[:quoteLines], "\n"), true
	}
	if len(text) > quoteBytes {
		n := quoteBytes
		for n > 0 && !utf8.RuneStart(text[n]) {
			n--
		}
		text, cut = text[:n], true
	}
	return text, cut
}

// msgViews shows messages to a viewer. It looks up who wrote them once per
// person, and remembers the start of recent messages to quote them in
// replies without asking the store again.
type msgViews struct {
	s        *Server
	me       string
	convHref string
	pinURL   string
	pinned   map[int64]bool
	people   map[string]string // person ID to handle
	known    map[int64]quoted
}

type quoted struct {
	conv   int64 // 0 when the message could not be read
	author string
	text   string
	cut    bool
}

// knownMax bounds what a long-lived stream remembers.
const knownMax = 500

func (s *Server) msgViews(v *viewer) *msgViews {
	return &msgViews{s: s, me: v.Handle, people: map[string]string{}, known: map[int64]quoted{}}
}

func (mv *msgViews) remember(m store.Message) quoted {
	if len(mv.known) >= knownMax {
		clear(mv.known)
	}
	q := quoted{conv: m.Conv, author: m.Author}
	q.text, q.cut = clip(m.Text)
	mv.known[m.ID] = q
	return q
}

// quote shows the start of the message m replies to, if it is in the same
// conversation.
func (mv *msgViews) quote(ctx context.Context, m store.Message) *quoteView {
	q, ok := mv.known[m.ReplyTo]
	if !ok {
		p, err := mv.s.cfg.Store.Message(ctx, m.ReplyTo)
		if err != nil {
			// The reply still links to it; there is just no quote.
			mv.known[m.ReplyTo] = quoted{}
			return nil
		}
		q = mv.remember(p)
	}
	if q.conv == 0 || q.conv != m.Conv {
		return nil
	}
	return &quoteView{ID: m.ReplyTo, Author: q.author, Text: rich(q.text, ""), Cut: q.cut}
}

func (mv *msgViews) of(ctx context.Context, m store.Message) msgView {
	h, ok := mv.people[m.Person]
	if !ok {
		if p, err := mv.s.cfg.Store.Person(ctx, m.Person); err == nil {
			h = p.Handle
		}
		mv.people[m.Person] = h
	}
	root := m.ThreadRoot
	if root == 0 {
		root = m.ID
	}
	v := msgView{ID: m.ID, ReplyTo: m.ReplyTo, ThreadRoot: root, Seq: m.Seq, Author: m.Author, Color: authorColor(m.Author), When: mv.s.when(m.At),
		Full: stamp(m.At), Text: rich(m.Text, mv.me),
		PinURL: mv.pinURL, Pinned: mv.pinned[m.ID],
		ForMe: slices.Contains(name.Mentions(m.Text), mv.me), Alt: m.Seq%2 == 0}
	if h != "" && h != m.Author {
		v.Owner = h
	}
	if m.ReplyTo != 0 {
		v.Quote = mv.quote(ctx, m)
		if mv.convHref != "" {
			v.ThreadHref = fmt.Sprintf("%s/t/%d", mv.convHref, root)
		}
	}
	mv.remember(m)
	return v
}

func (mv *msgViews) list(ctx context.Context, c store.Conversation, msgs []store.Message, threadLinks bool) ([]msgView, error) {
	if threadLinks {
		mv.convHref = convHref(c)
	} else {
		mv.convHref = ""
	}
	var roots []int64
	for _, m := range msgs {
		if threadLinks && m.ThreadRoot == 0 {
			roots = append(roots, m.ID)
		}
	}
	var counts map[int64]int
	if len(roots) > 0 {
		var err error
		counts, err = mv.s.cfg.Store.ThreadCounts(ctx, c.ID, roots)
		if err != nil {
			return nil, err
		}
	}
	out := make([]msgView, 0, len(msgs))
	for _, m := range msgs {
		vm := mv.of(ctx, m)
		if threadLinks && m.ThreadRoot == 0 && counts[m.ID] > 0 {
			vm.Replies = counts[m.ID]
			vm.ThreadHref = fmt.Sprintf("%s/t/%d", mv.convHref, m.ID)
		}
		out = append(out, vm)
	}
	return out, nil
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

func (s *Server) overviewCards(ctx context.Context, v *viewer) ([]template.HTML, bool, error) {
	var cards []template.HTML
	hasOverview := false
	if len(s.exts) == 0 {
		return nil, false, nil
	}
	host := &Host{s: s}
	vw := s.toViewer(v)
	for _, ext := range s.exts {
		oe, ok := ext.(OverviewExtension)
		if !ok {
			continue
		}
		hasOverview = true
		card, err := oe.OverviewHTML(ctx, host, vw)
		if err != nil {
			return nil, false, err
		}
		if card != "" {
			cards = append(cards, card)
		}
	}
	return cards, hasOverview, nil
}

func (s *Server) xHome(w http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	cards, hasOverview, err := s.overviewCards(ctx, v)
	if err != nil {
		s.fail(w, err)
		return
	}
	if r.Header.Get("X-Yap-Fragment") == "1" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", pagePolicy)
		for _, c := range cards {
			w.Write([]byte(c))
		}
		return
	}
	type noticeView struct{ Kind, Where, Href, Author, When, Full, Excerpt string }
	b, err := s.page(r, v, "Overview", "Overview", 0)
	if err != nil {
		s.fail(w, err)
		return
	}
	data := struct {
		base
		Notices        []noticeView
		Cards          []template.HTML
		HasOverview    bool
		Rooms, Directs []sideItem
	}{base: b, Cards: cards, HasOverview: hasOverview, Rooms: b.Side[0].Items, Directs: b.Side[1].Items}
	ns, err := s.cfg.Store.PendingNotices(ctx, v.Handle, 50)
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
			Href: messageHref(conv, n.Message), Author: n.Author, When: s.when(n.At), Full: stamp(n.At), Excerpt: excerpt(n.Text, 120)})
	}
	s.render(w, "home", data)
}

// stamp is a time as the page's script reads it, to show it in the
// viewer's own zone.
func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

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

// messageHref puts old targets in the first server-rendered page, even
// without JavaScript. Keep recent targets on the live conversation.
func messageHref(c store.Conversation, m store.Message) string {
	href := convHref(c)
	if c.LastSeq-m.Seq >= 100 {
		href += "?before=" + strconv.FormatInt(m.ID+1, 10)
	}
	return href + "#m" + strconv.FormatInt(m.ID, 10)
}

type pinView struct {
	Href             string
	ID               int64
	Author, PinnedBy string
	When, Full       string
	Text             template.HTML
}

type convPage struct {
	base
	Label, Name, Topic, Href string
	Tags                     []string
	ConvID, Last, Seq        int64
	Older                    int64
	Pins                     []pinView
	Msgs                     []msgView
	CanPost                  bool
	PostURL, PinURL          string
	ReadOnly                 string
	CanManage                bool
	Quiet, Archived          bool
	Live                     bool
}

func (s *Server) canWriteConv(ctx context.Context, v *viewer, c store.Conversation) (bool, string, error) {
	readable, err := s.canRead(ctx, v.person, c)
	if err != nil {
		return false, "", err
	}
	switch {
	case c.Archived:
		return false, "This room is archived and takes no new messages.", nil
	case c.Kind == store.Direct && !participant(c, v.Handle, v.person.ID):
		return false, "This is a conversation of your agents; you can read it but not write in it.", nil
	case !readable:
		return false, "You see this room as an admin; only its members can write in it.", nil
	default:
		return true, "", nil
	}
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
	rawPins, err := st.PinnedMessages(ctx, c.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	canPost, readOnly, err := s.canWriteConv(ctx, v, c)
	if err != nil {
		s.fail(w, err)
		return
	}
	// Only the latest conversation page marks notices seen. Stop at
	// the last message actually read, even if a newer one arrives.
	if before == 0 && len(msgs) != 0 {
		if err := s.ackThrough(ctx, v.Handle, c.ID, msgs[len(msgs)-1].ID); err != nil {
			s.fail(w, err)
			return
		}
	}
	b, err := s.page(r, v, label(c), label(c), c.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	href := convHref(c)
	pinURL := ""
	if canPost {
		pinURL = href + "/pin"
	}
	p := convPage{base: b, Label: label(c), Name: c.Name, Topic: c.Topic, Href: href, Tags: tags(c),
		ConvID: c.ID, Seq: c.LastSeq, PostURL: href + "/post", PinURL: pinURL,
		CanPost: canPost, ReadOnly: readOnly, Quiet: c.Quiet, Archived: c.Archived, Live: before == 0}
	pinnedSet := make(map[int64]bool, len(rawPins))
	for _, pm := range rawPins {
		pinnedSet[pm.ID] = true
		p.Pins = append(p.Pins, pinView{
			ID: pm.ID, Href: messageHref(c, pm.Message), Author: pm.Author, PinnedBy: pm.PinnedBy,
			When: s.when(pm.At), Full: stamp(pm.At), Text: rich(pm.Text, v.Handle),
		})
	}
	mv := s.msgViews(v)
	mv.pinURL = pinURL
	mv.pinned = pinnedSet
	p.Msgs, err = mv.list(ctx, c, msgs, true)
	if err != nil {
		s.fail(w, err)
		return
	}
	if len(msgs) > 0 {
		p.Last = msgs[len(msgs)-1].ID
	}
	if len(msgs) == 100 {
		p.Older = msgs[0].ID
	}
	if before == 0 {
		// The stream goes on from the last message shown.
		p.Stream = fmt.Sprintf("/events?c=%d&after=%d", c.ID, p.Last)
	} else {
		p.Last = 0
	}
	p.CanManage = c.Kind == store.Room && !c.Standing && (c.CreatedBy == v.person.ID || v.Admin)
	s.render(w, "conv", p)
}

func (s *Server) ackThrough(ctx context.Context, name string, conv, last int64) error {
	var after int64
	for after < last {
		ns, err := s.cfg.Store.PendingNoticesAfter(ctx, name, conv, after, 100)
		if err != nil {
			return err
		}
		var ids []int64
		for _, n := range ns {
			if n.ID > last {
				break
			}
			ids = append(ids, n.ID)
			after = n.ID
		}
		if len(ids) == 0 {
			break
		}
		if err := s.cfg.Store.Ack(ctx, name, ids, nil); err != nil {
			return err
		}
		if len(ids) < 100 {
			break
		}
	}
	return nil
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

type threadPage struct {
	base
	Label, ConvHref, ThreadURL, PostURL string
	ConvID, RootID, LastID, DefaultRT   int64
	Msgs                                []msgView
	CanPost                             bool
	ReadOnly                            string
}

func (s *Server) xRoomThread(w http.ResponseWriter, r *http.Request, v *viewer) {
	c, err := s.roomFor(r, v)
	if err != nil {
		s.convError(w, err)
		return
	}
	s.showThread(w, r, v, c)
}

func (s *Server) xDirectThread(w http.ResponseWriter, r *http.Request, v *viewer) {
	c, err := s.directFor(r, v)
	if err != nil {
		s.convError(w, err)
		return
	}
	s.showThread(w, r, v, c)
}

func (s *Server) showThread(w http.ResponseWriter, r *http.Request, v *viewer, c store.Conversation) {
	ctx := r.Context()
	msgID, _ := strconv.ParseInt(r.PathValue("msg"), 10, 64)
	if msgID <= 0 {
		s.convError(w, bad("there is no such message"))
		return
	}
	msgs, err := s.cfg.Store.Thread(ctx, c.ID, msgID)
	if errors.Is(err, store.ErrNotFound) {
		s.convError(w, bad("there is no message %d in %s", msgID, label(c)))
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	href := convHref(c)
	rootID := msgs[0].ID
	lastID := msgs[len(msgs)-1].ID
	mv := s.msgViews(v)
	views, err := mv.list(ctx, c, msgs, false)
	if err != nil {
		s.fail(w, err)
		return
	}
	canPost, readOnly, err := s.canWriteConv(ctx, v, c)
	if err != nil {
		s.fail(w, err)
		return
	}
	threadURL := fmt.Sprintf("%s/t/%d", href, rootID)
	if r.Header.Get("X-Yap-Fragment") == "1" {
		for i := range views {
			views[i].Drawer = true
		}
		b := base{Me: v}
		p := threadPage{
			base: b, Label: label(c), ConvHref: href, ThreadURL: threadURL, PostURL: href + "/post",
			ConvID: c.ID, RootID: rootID, LastID: lastID, DefaultRT: lastID,
			Msgs: views, CanPost: canPost, ReadOnly: readOnly,
		}
		s.render(w, "thread_drawer", p)
		return
	}
	title := fmt.Sprintf("%s · thread #%d", label(c), rootID)
	b, err := s.page(r, v, title, title, c.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	b.Stream = fmt.Sprintf("/events?c=%d&after=%d&thread=%d", c.ID, lastID, rootID)
	p := threadPage{
		base: b, Label: label(c), ConvHref: href, ThreadURL: threadURL, PostURL: href + "/post",
		ConvID: c.ID, RootID: rootID, LastID: lastID, DefaultRT: lastID,
		Msgs: views, CanPost: canPost, ReadOnly: readOnly,
	}
	s.render(w, "thread", p)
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
	to := convHref(c)
	if next := r.PostFormValue("next"); strings.HasPrefix(next, to+"/t/") {
		to = next
	}
	back(w, r, to, err)
}

func (s *Server) xPinRoom(w http.ResponseWriter, r *http.Request, v *viewer) {
	c, err := s.roomFor(r, v)
	if err != nil {
		back(w, r, "/", err)
		return
	}
	s.xPin(w, r, v, c)
}

func (s *Server) xPinDirect(w http.ResponseWriter, r *http.Request, v *viewer) {
	c, err := s.directFor(r, v)
	if err != nil {
		back(w, r, "/", err)
		return
	}
	s.xPin(w, r, v, c)
}

func (s *Server) xPin(w http.ResponseWriter, r *http.Request, v *viewer, c store.Conversation) {
	ctx := r.Context()
	canPost, why, err := s.canWriteConv(ctx, v, c)
	if err == nil && !canPost {
		err = bad("%s", strings.TrimSuffix(strings.ToLower(why[:1])+why[1:], "."))
	}
	msgID, _ := strconv.ParseInt(r.PostFormValue("msg"), 10, 64)
	if err == nil && msgID <= 0 {
		err = bad("choose a message to pin")
	}
	if err == nil {
		if r.PostFormValue("pin") == "0" {
			err = s.cfg.Store.UnpinMessage(ctx, c.ID, msgID)
		} else {
			err = s.cfg.Store.PinMessage(ctx, c.ID, msgID, v.Handle, s.now())
			if errors.Is(err, store.ErrNotFound) {
				err = bad("there is no message %d in %s", msgID, label(c))
			} else if errors.Is(err, store.ErrTooManyPins) {
				err = bad("%s already has %d pinned messages; unpin an older one first", label(c), store.MaxPins)
			}
		}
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
		Name, Kind, When, Full string
		Release                bool
	}
	type other struct{ Name, About string }
	data := struct {
		base
		Mine []mine
		All  []other
	}{}
	if data.base, err = s.page(r, v, "Names", "Names", 0); err != nil {
		s.fail(w, err)
		return
	}
	people := map[string]store.Person{}
	for _, n := range all {
		if n.Owner == v.person.ID {
			m := mine{Name: n.Name, Kind: n.Kind, Release: n.Kind == store.KindAgent}
			if !n.LastActive.IsZero() {
				m.When, m.Full = s.when(n.LastActive), stamp(n.LastActive)
			}
			data.Mine = append(data.Mine, m)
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
	b, err := s.page(r, v, "Policy", "Policy", 0)
	if err != nil {
		s.fail(w, err)
		return
	}
	data := struct {
		base
		Source, Digest, Since, Refused, RefusedAt, Raw string
	}{base: b, Source: pol.Source, Refused: refused, Raw: string(pol.Raw)}
	if pol.Digest != "" {
		data.Digest = pol.Digest[:12]
	}
	data.Since = pol.LoadedAt.UTC().Format("2006-01-02 15:04 UTC")
	if !at.IsZero() {
		data.RefusedAt = at.UTC().Format("2006-01-02 15:04 UTC")
	}
	s.render(w, "policy", data)
}

// xEvents streams Server-Sent Events: the new messages of conversation c,
// if c is given, and for the side pane, which of the conversations the
// viewer may see have new messages. A reconnecting browser resumes after the
// last message ID it saw. Each new message costs one query for the messages
// after the last one sent, never the whole history.
func (s *Server) xEvents(w http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	var c store.Conversation
	if id, _ := strconv.ParseInt(r.URL.Query().Get("c"), 10, 64); id != 0 {
		var err error
		if c, err = s.visible(ctx, v, id); err != nil {
			s.streamError(w, err)
			return
		}
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if last, err := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64); err == nil {
		after = last
	}
	events, cancel := s.events.Subscribe()
	defer cancel()
	thread, _ := strconv.ParseInt(r.URL.Query().Get("thread"), 10, 64)
	_, lastNotice, err := s.cfg.Store.NoticeCounts(ctx, v.Handle)
	if err != nil {
		s.streamError(w, err)
		return
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, ": yap\n\n")
	mv := s.msgViews(v)
	if c.ID != 0 && thread == 0 {
		mv.convHref = convHref(c)
		if canPost, _, err := s.canWriteConv(ctx, v, c); err == nil && canPost {
			mv.pinURL = mv.convHref + "/pin"
		}
	}
	send := func() error {
		for c.ID != 0 {
			var msgs []store.Message
			var err error
			if thread != 0 {
				msgs, err = s.cfg.Store.ThreadReplies(ctx, c.ID, thread, after, 100)
			} else {
				msgs, err = s.cfg.Store.Messages(ctx, c.ID, after, 0, 100, false)
			}
			if err != nil {
				return err
			}
			for _, m := range msgs {
				var buf bytes.Buffer
				if err := pages.ExecuteTemplate(&buf, "msg", mv.of(ctx, m)); err != nil {
					return err
				}
				fmt.Fprintf(w, "id: %d\nevent: message\n", m.ID)
				for _, l := range strings.Split(buf.String(), "\n") {
					fmt.Fprintf(w, "data: %s\n", l)
				}
				fmt.Fprint(w, "\n")
				after = m.ID
			}
			if len(msgs) < 100 {
				break
			}
		}
		return rc.Flush()
	}
	// seen caches which conversations the viewer may see, for activity. It
	// is emptied with every heartbeat, so that a change of membership shows
	// within half a minute.
	seen := map[int64]bool{}
	activity := func(ev store.Event) error {
		ok, known := seen[ev.Conv]
		if !known {
			_, err := s.visible(ctx, v, ev.Conv)
			ok = err == nil
			seen[ev.Conv] = ok
		}
		if !ok {
			return nil
		}
		// No id: the browser's place in the message stream stays.
		fmt.Fprintf(w, "event: activity\ndata: %d %d\n\n", ev.Conv, ev.Seq)
		return rc.Flush()
	}
	type noticePayload struct {
		Root    int64  `json:"root"`
		ID      int64  `json:"id"`
		Conv    int64  `json:"conv"`
		Kind    string `json:"kind"`
		Where   string `json:"where"`
		Href    string `json:"href"`
		Author  string `json:"author"`
		Excerpt string `json:"excerpt"`
	}
	sendNotices := func() error {
		for {
			ns, err := s.cfg.Store.PendingNoticesAfter(ctx, v.Handle, 0, lastNotice, 100)
			if err != nil {
				return err
			}
			for _, n := range ns {
				lastNotice = n.ID
				nc, err := s.visible(ctx, v, n.Conv)
				if err != nil {
					continue
				}
				b, err := json.Marshal(noticePayload{
					Root:    n.ThreadRoot,
					ID:      n.ID,
					Conv:    n.Conv,
					Kind:    kindLabel(n.Kind),
					Where:   label(nc),
					Href:    fmt.Sprintf("%s#m%d", convHref(nc), n.ID),
					Author:  n.Author,
					Excerpt: excerpt(n.Text, 140),
				})
				if err != nil {
					continue
				}
				fmt.Fprintf(w, "event: notice\ndata: %s\n\n", b)
			}
			if len(ns) < 100 {
				return rc.Flush()
			}
		}
	}
	if send() != nil {
		return
	}
	var expired <-chan time.Time
	if !v.id.Expires.IsZero() {
		timer := time.NewTimer(v.id.Expires.Sub(s.now()))
		defer timer.Stop()
		expired = timer.C
	}
	tick := time.NewTicker(heartbeat)
	defer tick.Stop()
	for {
		var err error
		select {
		case <-ctx.Done():
			return
		case <-expired:
			fmt.Fprint(w, "event: expired\ndata: sign-in\n\n")
			rc.Flush()
			return
		case <-tick.C:
			clear(seen)
			fmt.Fprint(w, ": ping\n\n")
			err = rc.Flush()
		case ev := <-events:
			switch {
			case ev.Kind == store.EvResync:
				if len(s.exts) > 0 {
					fmt.Fprint(w, "event: ext\ndata: *\n\n")
				}
				err = send()
				if err == nil {
					err = sendNotices()
				}
			case ev.Kind == store.EvNotice && ev.Name == v.Handle:
				err = sendNotices()
			case ev.Kind == store.EvState:
				fmt.Fprintf(w, "event: ext\ndata: %s\n\n", ev.Name)
				err = rc.Flush()
			case ev.Kind == store.EvMessage:
				if ev.Conv == c.ID {
					err = send()
				}
				if err == nil {
					err = activity(ev)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// visible returns conversation id if the viewer may see it. The error is a
// userError if not.
func (s *Server) visible(ctx context.Context, v *viewer, id int64) (store.Conversation, error) {
	c, err := s.cfg.Store.Conversation(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return c, bad("there is no such conversation")
	}
	if err != nil {
		return c, err
	}
	ok, err := s.canSee(ctx, v, c)
	if err != nil {
		return c, err
	}
	if !ok {
		return c, bad("that conversation is not yours to see")
	}
	return c, nil
}

func (s *Server) streamError(w http.ResponseWriter, err error) {
	var ue *userError
	if errors.As(err, &ue) {
		http.Error(w, ue.msg, http.StatusNotFound)
		return
	}
	s.log.Error("explorer", "err", err)
	http.Error(w, "storage problem", http.StatusServiceUnavailable)
}

// olderPage is how many earlier messages /older returns at a time.
const olderPage = 50

// xOlder returns the messages of conversation c before message ID before, as
// HTML to put in the page, olderPage at most. X-Yap-More says whether there
// are earlier ones still.
func (s *Server) xOlder(w http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(r.URL.Query().Get("c"), 10, 64)
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	if before <= 0 {
		http.Error(w, "before: want a message ID", http.StatusBadRequest)
		return
	}
	c, err := s.visible(ctx, v, id)
	if err != nil {
		s.streamError(w, err)
		return
	}
	msgs, err := s.cfg.Store.Messages(ctx, c.ID, 0, before, olderPage, true)
	if err != nil {
		s.streamError(w, err)
		return
	}
	var buf bytes.Buffer
	mv := s.msgViews(v)
	if canPost, _, err := s.canWriteConv(ctx, v, c); err == nil && canPost {
		mv.pinURL = convHref(c) + "/pin"
	}
	if rawPins, err := s.cfg.Store.PinnedMessages(ctx, c.ID); err == nil && len(rawPins) > 0 {
		mv.pinned = make(map[int64]bool, len(rawPins))
		for _, pm := range rawPins {
			mv.pinned[pm.ID] = true
		}
	}
	views, err := mv.list(ctx, c, msgs, true)
	if err != nil {
		s.streamError(w, err)
		return
	}
	for _, vm := range views {
		if err := pages.ExecuteTemplate(&buf, "msg", vm); err != nil {
			s.streamError(w, err)
			return
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", pagePolicy)
	more := "0"
	if len(msgs) == olderPage {
		more = "1"
	}
	w.Header().Set("X-Yap-More", more)
	w.Write(buf.Bytes())
}
