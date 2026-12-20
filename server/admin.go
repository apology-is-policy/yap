package server

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/apology-is-policy/yap/internal/name"
	"github.com/apology-is-policy/yap/store"
)

func (s *Server) routeAdmin() {
	get := func(pattern string, h func(http.ResponseWriter, *http.Request, *viewer)) {
		s.mux.Handle("GET "+pattern, s.browser(s.requireOperator(h)))
	}
	post := func(pattern string, h func(http.ResponseWriter, *http.Request, *viewer)) {
		s.mux.Handle("POST "+pattern, http.NewCrossOriginProtection().Handler(s.browser(s.requireOperator(h))))
	}
	get("/admin", s.xAdmin)
	post("/admin/rooms/create", s.xAdminCreateRoom)
	post("/admin/rooms/{room}/topic", s.xAdminRoomTopic)
	post("/admin/rooms/{room}/quiet", s.xAdminRoomQuiet)
	post("/admin/rooms/{room}/archive", s.xAdminRoomArchive)
	post("/admin/rooms/{room}/members/add", s.xAdminMemberAdd)
	post("/admin/rooms/{room}/members/remove", s.xAdminMemberRemove)
	post("/admin/names/{name}/release", s.xAdminReleaseName)
}

func (s *Server) requireOperator(h func(http.ResponseWriter, *http.Request, *viewer)) func(http.ResponseWriter, *http.Request, *viewer) {
	return func(w http.ResponseWriter, r *http.Request, v *viewer) {
		if !v.Operator {
			s.problem(w, http.StatusForbidden, "Admin access is restricted to policy admins.")
			return
		}
		h(w, r, v)
	}
}

func (s *Server) xAdmin(w http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	st := s.cfg.Store

	b, err := s.page(r, v, "Admin", "Admin", 0)
	if err != nil {
		s.fail(w, err)
		return
	}

	rooms, err := st.Rooms(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	allNames, err := st.Names(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	files, err := st.RecentFiles(ctx, 20)
	if err != nil {
		s.fail(w, err)
		return
	}

	people := map[string]store.Person{}
	handleOf := func(id string) string {
		if id == "" {
			return "unknown"
		}
		if p, ok := people[id]; ok {
			return p.Handle
		}
		p, err := st.Person(ctx, id)
		if err != nil || p.Handle == "" {
			return "unknown"
		}
		people[id] = p
		return p.Handle
	}

	type memberView struct{ ID, Handle string }
	type roomRow struct {
		Name, Topic              string
		Private, Standing, Quiet bool
		Archived                 bool
		LastSeq                  int64
		Members                  []memberView
	}
	var roomRows []roomRow
	var totalMsgs int64
	for _, c := range rooms {
		totalMsgs += c.LastSeq
		rr := roomRow{
			Name:     c.Name,
			Topic:    c.Topic,
			Private:  c.Private,
			Standing: c.Standing,
			Quiet:    c.Quiet,
			Archived: c.Archived,
			LastSeq:  c.LastSeq,
		}
		if c.Private && !c.Standing {
			if ms, err := st.Members(ctx, c.ID); err == nil {
				for _, pid := range ms {
					rr.Members = append(rr.Members, memberView{ID: pid, Handle: handleOf(pid)})
				}
			}
		}
		roomRows = append(roomRows, rr)
	}

	type agentRow struct {
		Name, Owner, When, Full string
		Color                   int
		Waiting                 bool
		Pending                 int
	}
	since := s.now().Add(-waitingFor)
	var agents []agentRow
	waitingCount := 0
	for _, n := range allNames {
		if n.Kind != store.KindAgent {
			continue
		}
		wt, _ := st.Waiting(ctx, n.Name, since)
		if wt {
			waitingCount++
		}
		pending := 0
		if ns, err := st.PendingNotices(ctx, n.Name, 100); err == nil {
			pending = len(ns)
		}
		ar := agentRow{
			Name:    n.Name,
			Owner:   handleOf(n.Owner),
			Color:   authorColor(n.Name),
			Waiting: wt,
			Pending: pending,
		}
		if !n.LastActive.IsZero() {
			ar.When, ar.Full = s.when(n.LastActive), stamp(n.LastActive)
		}
		agents = append(agents, ar)
	}
	slices.SortStableFunc(agents, func(a, b agentRow) int {
		if a.Waiting != b.Waiting {
			if a.Waiting {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})

	type fileRow struct {
		ID                          int64
		Name, From, To, Size, State string
		StateClass, When, Full      string
	}
	var fileRows []fileRow
	for _, f := range files {
		cls := ""
		switch f.State {
		case store.FileDelivered:
			cls = "ok"
		case store.FileOffered:
			cls = "warn"
		case store.FileFailed:
			cls = "err"
		}
		at := f.Created
		if !f.Done.IsZero() {
			at = f.Done
		}
		fileRows = append(fileRows, fileRow{
			ID:         f.ID,
			Name:       f.Name,
			From:       f.From,
			To:         f.To,
			Size:       sizeText(f.Size),
			State:      f.State,
			StateClass: cls,
			When:       s.when(at),
			Full:       stamp(at),
		})
	}

	var extNames []string
	for _, e := range s.exts {
		extNames = append(extNames, e.Name())
	}
	pol := s.cfg.Policy.Current()
	polSum := "no policy file"
	if pol.Source != "" {
		polSum = "policy " + pol.Digest[:min(12, len(pol.Digest))]
	}

	data := struct {
		base
		PublicURL     string
		PolicySummary string
		RoomCount     int
		MsgCount      int64
		WaitingCount  int
		Exts          string
		Rooms         []roomRow
		Agents        []agentRow
		Files         []fileRow
	}{
		base:          b,
		PublicURL:     strings.TrimRight(s.cfg.PublicURL, "/"),
		PolicySummary: polSum,
		RoomCount:     len(roomRows),
		MsgCount:      totalMsgs,
		WaitingCount:  waitingCount,
		Exts:          strings.Join(extNames, ", "),
		Rooms:         roomRows,
		Agents:        agents,
		Files:         fileRows,
	}
	s.render(w, "admin", data)
}

func (s *Server) adminRuntimeRoom(r *http.Request) (store.Conversation, error) {
	rn, err := name.Room(r.PathValue("room"))
	if err != nil {
		return store.Conversation{}, bad("there is no such room")
	}
	c, err := s.cfg.Store.RoomByName(r.Context(), rn)
	if errors.Is(err, store.ErrNotFound) {
		return c, bad("there is no room #%s", rn)
	}
	if err != nil {
		return c, err
	}
	if c.Standing {
		return c, bad("#%s is kept by the policy file; change it there", c.Name)
	}
	return c, nil
}

func (s *Server) xAdminCreateRoom(w http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	rn, err := name.Room(r.PostFormValue("room"))
	if err != nil {
		back(w, r, "/admin", bad("room: %v", err))
		return
	}
	topic := strings.TrimSpace(r.PostFormValue("topic"))
	if !utf8.ValidString(topic) || utf8.RuneCountInString(topic) > maxTopic {
		back(w, r, "/admin", bad("topic: at most %d valid UTF-8 characters", maxTopic))
		return
	}
	priv := r.PostFormValue("private") == "1"
	quiet := r.PostFormValue("quiet") == "1"
	now := s.now()
	c, err := s.cfg.Store.CreateRoom(ctx, store.Conversation{
		Name:      rn,
		Topic:     topic,
		Private:   priv,
		Quiet:     quiet,
		CreatedBy: v.person.ID,
		CreatedAt: now,
	})
	if errors.Is(err, store.ErrExists) {
		back(w, r, "/admin", bad("#%s exists already", rn))
		return
	}
	if err != nil {
		back(w, r, "/admin", err)
		return
	}
	if priv {
		_ = s.cfg.Store.AddMember(ctx, c.ID, v.person.ID, v.person.ID, now)
	}
	back(w, r, "/admin", nil)
}

func (s *Server) xAdminRoomTopic(w http.ResponseWriter, r *http.Request, _ *viewer) {
	c, err := s.adminRuntimeRoom(r)
	if err != nil {
		back(w, r, "/admin", err)
		return
	}
	topic := strings.TrimSpace(r.PostFormValue("topic"))
	if !utf8.ValidString(topic) || utf8.RuneCountInString(topic) > maxTopic {
		back(w, r, "/admin", bad("topic: at most %d valid UTF-8 characters", maxTopic))
		return
	}
	back(w, r, "/admin", s.cfg.Store.SetTopic(r.Context(), c.ID, topic))
}

func (s *Server) xAdminRoomQuiet(w http.ResponseWriter, r *http.Request, _ *viewer) {
	c, err := s.adminRuntimeRoom(r)
	if err != nil {
		back(w, r, "/admin", err)
		return
	}
	back(w, r, "/admin", s.cfg.Store.SetQuiet(r.Context(), c.ID, r.PostFormValue("quiet") == "1"))
}

func (s *Server) xAdminRoomArchive(w http.ResponseWriter, r *http.Request, _ *viewer) {
	c, err := s.adminRuntimeRoom(r)
	if err != nil {
		back(w, r, "/admin", err)
		return
	}
	back(w, r, "/admin", s.cfg.Store.SetArchived(r.Context(), c.ID, r.PostFormValue("archived") == "1"))
}

func (s *Server) xAdminMemberAdd(w http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	c, err := s.adminRuntimeRoom(r)
	if err != nil {
		back(w, r, "/admin", err)
		return
	}
	if !c.Private {
		back(w, r, "/admin", bad("#%s is public; everyone already has access", c.Name))
		return
	}
	n, err := name.Agent(r.PostFormValue("name"))
	if err != nil {
		back(w, r, "/admin", bad("name: %v", err))
		return
	}
	nm, _, err := s.cfg.Store.LookupName(ctx, n)
	if errors.Is(err, store.ErrNotFound) {
		back(w, r, "/admin", bad("there is no @%s", n))
		return
	}
	if err != nil {
		back(w, r, "/admin", err)
		return
	}
	back(w, r, "/admin", s.cfg.Store.AddMember(ctx, c.ID, nm.Owner, v.person.ID, s.now()))
}

func (s *Server) xAdminMemberRemove(w http.ResponseWriter, r *http.Request, _ *viewer) {
	c, err := s.adminRuntimeRoom(r)
	if err != nil {
		back(w, r, "/admin", err)
		return
	}
	pid := strings.TrimSpace(r.PostFormValue("person"))
	if pid == "" {
		back(w, r, "/admin", bad("person is required"))
		return
	}
	back(w, r, "/admin", s.cfg.Store.RemoveMember(r.Context(), c.ID, pid))
}

func (s *Server) xAdminReleaseName(w http.ResponseWriter, r *http.Request, _ *viewer) {
	ctx := r.Context()
	n := r.PathValue("name")
	nm, _, err := s.cfg.Store.LookupName(ctx, n)
	switch {
	case errors.Is(err, store.ErrNotFound):
		err = bad("there is no @%s", n)
	case err != nil:
	case nm.Kind != store.KindAgent:
		err = bad("@%s is a person's own handle and cannot be released", n)
	default:
		err = s.cfg.Store.ReleaseName(ctx, n)
	}
	back(w, r, "/admin", err)
}
