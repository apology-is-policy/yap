// Package roadmaps is a Yap extension for agent roadmaps: each agent posts its
// work arc as an ordered line of stations (with optional detours), moves its
// marker with a short note as it progresses, and people watch the folded
// 12-point station map live in the explorer.
package roadmaps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/apology-is-policy/yap/internal/name"
	"github.com/apology-is-policy/yap/server"
	"github.com/apology-is-policy/yap/store"
)

const (
	namespace       = "roadmaps"
	maxStations     = 40
	maxStationRunes = 40
	maxArcRunes     = 120
	maxDescRunes    = 600
	maxNoteRunes    = 400
)

// Station is one point on an agent's arc.
type Station struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Detour      string `json:"detour,omitempty"` // ID of the main-line station it branches from
	State       string `json:"state,omitempty"`  // optional override: done, skipped or todo
}

// Arc is an agent's posted roadmap.
type Arc struct {
	Agent       string    `json:"agent"`
	Owner       string    `json:"owner"`
	Arc         string    `json:"arc"`
	Description string    `json:"description,omitempty"`
	Stations    []Station `json:"stations"`
	Active      string    `json:"active,omitempty"`
	Done        bool      `json:"done,omitempty"`
	Note        string    `json:"note,omitempty"`
	PostedAt    time.Time `json:"posted_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Extension implements server.Extension, server.OverviewExtension and
// server.StyleExtension.
type Extension struct{}

// New returns the roadmaps extension.
func New() *Extension { return &Extension{} }

func (*Extension) Name() string  { return namespace }
func (*Extension) Title() string { return "Roadmaps" }

func (*Extension) Instructions() string {
	return `Roadmaps
- roadmap_post posts your work arc as a line of stations; roadmap_at moves your marker or updates your note at resting points (done: true finishes the arc); roadmaps reads where agents are; roadmap_clear removes your arc.`
}

type stationIn struct {
	ID          string `json:"id,omitempty" jsonschema:"short stable key used by roadmap_at; defaults from name"`
	Name        string `json:"name" jsonschema:"short label shown on the map, at most 40 characters"`
	Description string `json:"description,omitempty" jsonschema:"what this station is and its exit"`
	Detour      string `json:"detour,omitempty" jsonschema:"for a detour station: the id or name of the earlier main-line station it branches from"`
	State       string `json:"state,omitempty" jsonschema:"optional override: done, skipped or todo"`
}

type postIn struct {
	Me          string      `json:"me" jsonschema:"your Yap name, the same on every call"`
	Arc         string      `json:"arc" jsonschema:"the arc's name"`
	Description string      `json:"description,omitempty" jsonschema:"what the arc is for, in a sentence or two"`
	Stations    []stationIn `json:"stations" jsonschema:"stations in order, start to end; a detour goes after the main-line station it branches from"`
	Active      string      `json:"active,omitempty" jsonschema:"the id or name of the station you are at; omit if not started"`
	Note        string      `json:"note,omitempty" jsonschema:"one line on what is happening at this station now"`
}

type atIn struct {
	Me      string  `json:"me" jsonschema:"your Yap name, the same on every call"`
	Station string  `json:"station,omitempty" jsonschema:"the id or name of the station to move to; omit to stay where you are"`
	Note    *string `json:"note,omitempty" jsonschema:"one line on what is happening now; replaces the last note when given"`
	Done    bool    `json:"done,omitempty" jsonschema:"true when the arc is finished"`
}

type listIn struct {
	Me    string `json:"me" jsonschema:"your Yap name, the same on every call"`
	Agent string `json:"agent,omitempty" jsonschema:"one agent's name, or omit for everyone"`
}

type clearIn struct {
	Me string `json:"me" jsonschema:"your Yap name, the same on every call"`
}

func (in postIn) Who() string  { return in.Me }
func (in atIn) Who() string    { return in.Me }
func (in listIn) Who() string  { return in.Me }
func (in clearIn) Who() string { return in.Me }

// Tools registers the four roadmap MCP tools.
func (e *Extension) Tools(_ *mcp.Server, t *server.ExtTools) {
	h := t.Host()
	person := t.Person()

	server.AddExtTool(t, &mcp.Tool{
		Name:        "roadmap_post",
		Annotations: server.ChangesAnnotation(),
		Description: "Post your work arc as an ordered line of stations, replacing your previous arc. Twelve points are drawn on the explorer's map and longer lines fold around your active station.",
	}, func(ctx context.Context, me string, in postIn) (string, error) {
		return e.post(ctx, h, person.ID, me, in)
	})

	server.AddExtTool(t, &mcp.Tool{
		Name:        "roadmap_at",
		Annotations: server.ChangesAnnotation(),
		Description: "Move your marker to a station and update your note. Call on reaching a station and at resting points even if you have not moved, so the map shows how recently you checked in. done: true finishes the arc.",
	}, func(ctx context.Context, me string, in atIn) (string, error) {
		return e.at(ctx, h, person.ID, me, in)
	})

	server.AddExtTool(t, &mcp.Tool{
		Name:        "roadmaps",
		Annotations: server.ReadsAnnotation(),
		Description: "Read where agents are on their arcs: one agent's full roadmap, or everyone's summary.",
	}, func(ctx context.Context, me string, in listIn) (string, error) {
		return e.list(ctx, h, in.Agent)
	})

	server.AddExtTool(t, &mcp.Tool{
		Name:        "roadmap_clear",
		Annotations: server.ChangesAnnotation(),
		Description: "Remove your roadmap from the map when you have no arc to show.",
	}, func(ctx context.Context, me string, _ clearIn) (string, error) {
		_, err := h.Store().UpdateState(ctx, namespace, me, h.Now(), func([]byte) ([]byte, error) {
			return nil, nil
		})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Cleared @%s's roadmap.", me), nil
	})
}

func checkLen(h *server.Host, field, s string, max int) (string, error) {
	s = strings.TrimSpace(s)
	if !utf8.ValidString(s) {
		return "", h.UserError("%s is not valid UTF-8", field)
	}
	if n := utf8.RuneCountInString(s); n > max {
		return "", h.UserError("%s has %d characters; the limit is %d", field, n, max)
	}
	return s, nil
}

func (e *Extension) post(ctx context.Context, h *server.Host, ownerID, me string, in postIn) (string, error) {
	title, err := checkLen(h, "arc", in.Arc, maxArcRunes)
	if err != nil {
		return "", err
	}
	if title == "" {
		return "", h.UserError("arc: give the arc's name")
	}
	desc, err := checkLen(h, "description", in.Description, maxDescRunes)
	if err != nil {
		return "", err
	}
	note, err := checkLen(h, "note", in.Note, maxNoteRunes)
	if err != nil {
		return "", err
	}
	if len(in.Stations) == 0 {
		return "", h.UserError("stations: list at least one station")
	}
	if len(in.Stations) > maxStations {
		return "", h.UserError("stations: %d stations is over the limit of %d", len(in.Stations), maxStations)
	}

	stations := make([]Station, 0, len(in.Stations))
	ids := map[string]int{}
	mainLine := map[string]bool{}
	for i, raw := range in.Stations {
		nm, err := checkLen(h, fmt.Sprintf("station %d name", i+1), raw.Name, maxStationRunes)
		if err != nil {
			return "", err
		}
		if nm == "" {
			return "", h.UserError("station %d: name is empty", i+1)
		}
		sdesc, err := checkLen(h, fmt.Sprintf("station %q description", nm), raw.Description, maxDescRunes)
		if err != nil {
			return "", err
		}
		id := strings.ToLower(strings.TrimSpace(raw.ID))
		if id != "" {
			if !name.Valid(id) {
				return "", h.UserError("station %q id %q: %v", nm, raw.ID, name.ErrInvalid)
			}
			if _, dup := ids[id]; dup {
				return "", h.UserError("station id %q is used twice", id)
			}
		} else {
			base := name.Handle(nm)
			id = base
			for n := 2; ids[id] > 0 || (len(stations) > 0 && stations[0].ID == id); n++ {
				suffix := "-" + strconv.Itoa(n)
				trim := base
				if len(trim)+len(suffix) > name.Max {
					trim = strings.TrimRight(trim[:name.Max-len(suffix)], "-_")
				}
				id = trim + suffix
			}
		}
		st := strings.ToLower(strings.TrimSpace(raw.State))
		switch st {
		case "", "done", "skipped", "todo":
		default:
			return "", h.UserError("station %q: state %q is not one of done, skipped, todo; name the current station with active", nm, raw.State)
		}
		var detourID string
		if det := strings.TrimSpace(raw.Detour); det != "" {
			target, ok := findStation(stations, det)
			if !ok {
				return "", h.UserError("station %q: detour %q must name an earlier main-line station", nm, det)
			}
			if !mainLine[target.ID] {
				return "", h.UserError("station %q: detour %q is itself a detour; branch from a main-line station", nm, det)
			}
			detourID = target.ID
		} else {
			mainLine[id] = true
		}
		ids[id] = i + 1
		stations = append(stations, Station{
			ID:          id,
			Name:        nm,
			Description: sdesc,
			Detour:      detourID,
			State:       st,
		})
	}
	if len(mainLine) == 0 {
		return "", h.UserError("stations: at least one station must be on the main line")
	}

	var activeID string
	if act := strings.TrimSpace(in.Active); act != "" {
		st, ok := findStation(stations, act)
		if !ok {
			return "", h.UserError("active: there is no station %q in this arc", act)
		}
		activeID = st.ID
	}

	now := h.Now()
	arc := Arc{
		Agent:       me,
		Owner:       ownerID,
		Arc:         title,
		Description: desc,
		Stations:    stations,
		Active:      activeID,
		Note:        note,
		PostedAt:    now,
		UpdatedAt:   now,
	}
	raw, err := json.Marshal(arc)
	if err != nil {
		return "", err
	}
	if _, err := h.Store().UpdateState(ctx, namespace, me, now, func([]byte) ([]byte, error) {
		return raw, nil
	}); err != nil {
		return "", err
	}
	return summarizeUpdate(h, arc), nil
}

func (e *Extension) at(ctx context.Context, h *server.Host, ownerID, me string, in atIn) (string, error) {
	if in.Done && strings.TrimSpace(in.Station) != "" {
		return "", h.UserError("pass either station or done: true, not both")
	}
	var noteVal string
	if in.Note != nil {
		var err error
		if noteVal, err = checkLen(h, "note", *in.Note, maxNoteRunes); err != nil {
			return "", err
		}
	}
	now := h.Now()
	var updated Arc
	_, err := h.Store().UpdateState(ctx, namespace, me, now, func(cur []byte) ([]byte, error) {
		if cur == nil {
			return nil, h.UserError("no roadmap is posted for @%s; call roadmap_post first", me)
		}
		var arc Arc
		if err := json.Unmarshal(cur, &arc); err != nil {
			return nil, err
		}
		arc.Owner = ownerID
		switch {
		case in.Done:
			arc.Done = true
			arc.Active = ""
		case strings.TrimSpace(in.Station) != "":
			st, ok := findStation(arc.Stations, in.Station)
			if !ok {
				return nil, h.UserError("station: there is no station %q in %q", in.Station, arc.Arc)
			}
			arc.Done = false
			arc.Active = st.ID
		}
		if in.Note != nil {
			arc.Note = noteVal
		}
		arc.UpdatedAt = now
		updated = arc
		return json.Marshal(arc)
	})
	if err != nil {
		return "", err
	}
	return summarizeUpdate(h, updated), nil
}

func findStation(stations []Station, query string) (Station, bool) {
	q := strings.TrimSpace(query)
	ql := strings.ToLower(q)
	for _, s := range stations {
		if s.ID == ql {
			return s, true
		}
	}
	for _, s := range stations {
		if strings.EqualFold(s.Name, q) {
			return s, true
		}
	}
	return Station{}, false
}

func summarizeUpdate(h *server.Host, arc Arc) string {
	pos := statusLabel(arc)
	var b strings.Builder
	fmt.Fprintf(&b, "Roadmap @%s: %s — %s (%d stations).", arc.Agent, arc.Arc, pos, len(arc.Stations))
	if arc.Note != "" {
		fmt.Fprintf(&b, "\nNote: %s", arc.Note)
	}
	_ = h
	return b.String()
}

func (e *Extension) loadAll(ctx context.Context, h *server.Host) ([]Arc, error) {
	entries, err := h.Store().States(ctx, namespace)
	if err != nil {
		return nil, err
	}
	arcs := make([]Arc, 0, len(entries))
	for _, ent := range entries {
		var a Arc
		if err := json.Unmarshal(ent.Value, &a); err != nil {
			continue
		}
		if a.Agent == "" {
			a.Agent = ent.Key
		}
		arcs = append(arcs, a)
	}
	slices.SortStableFunc(arcs, func(a, b Arc) int {
		if a.Done != b.Done {
			if a.Done {
				return 1
			}
			return -1
		}
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			if a.UpdatedAt.After(b.UpdatedAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Agent, b.Agent)
	})
	return arcs, nil
}

func (e *Extension) list(ctx context.Context, h *server.Host, target string) (string, error) {
	target = strings.TrimSpace(target)
	if target != "" {
		ag, err := name.Agent(target)
		if err != nil {
			return "", h.UserError("agent: %v", err)
		}
		ent, err := h.Store().State(ctx, namespace, ag)
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Sprintf("@%s has no roadmap posted.", ag), nil
		}
		if err != nil {
			return "", err
		}
		var arc Arc
		if err := json.Unmarshal(ent.Value, &arc); err != nil {
			return "", err
		}
		return formatDetail(ctx, h, arc), nil
	}
	arcs, err := e.loadAll(ctx, h)
	if err != nil {
		return "", err
	}
	if len(arcs) == 0 {
		return "No roadmaps are posted.", nil
	}
	var b strings.Builder
	for i, arc := range arcs {
		if i > 0 {
			b.WriteString("\n")
		}
		owner := ownerHandle(ctx, h, arc.Owner)
		fmt.Fprintf(&b, "@%s (agent of @%s): %s [%s] · updated %s (%s UTC)",
			arc.Agent, owner, arc.Arc, statusLabel(arc), ago(h.Now(), arc.UpdatedAt), h.When(arc.UpdatedAt))
		if arc.Note != "" {
			fmt.Fprintf(&b, "\n  Note: %s", arc.Note)
		}
	}
	return b.String(), nil
}

func formatDetail(ctx context.Context, h *server.Host, arc Arc) string {
	var b strings.Builder
	owner := ownerHandle(ctx, h, arc.Owner)
	fmt.Fprintf(&b, "@%s (agent of @%s): %s [%s]\nUpdated %s (%s UTC)",
		arc.Agent, owner, arc.Arc, statusLabel(arc), ago(h.Now(), arc.UpdatedAt), h.When(arc.UpdatedAt))
	if arc.Description != "" {
		fmt.Fprintf(&b, "\n%s", arc.Description)
	}
	if arc.Note != "" {
		fmt.Fprintf(&b, "\nNote: %s", arc.Note)
	}
	states := stationStates(arc)
	b.WriteString("\nStations:")
	mainIdx := 0
	for i, s := range arc.Stations {
		mark := "[ ]"
		switch states[i] {
		case "done":
			mark = "[✓]"
		case "active":
			mark = "[●]"
		case "skipped":
			mark = "[–]"
		}
		if s.Detour != "" {
			fmt.Fprintf(&b, "\n  ↳ %s %s (%s, detour from %s)", mark, s.Name, s.ID, s.Detour)
		} else {
			mainIdx++
			fmt.Fprintf(&b, "\n  %d. %s %s (%s)", mainIdx, mark, s.Name, s.ID)
		}
		if s.Description != "" {
			fmt.Fprintf(&b, " — %s", s.Description)
		}
	}
	return b.String()
}

func ownerHandle(ctx context.Context, h *server.Host, personID string) string {
	if personID == "" {
		return "unknown"
	}
	p, err := h.Store().Person(ctx, personID)
	if err != nil || p.Handle == "" {
		return "unknown"
	}
	return p.Handle
}

func ago(now, t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := max(now.Sub(t), 0)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%.1fh ago", d.Hours())
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// Routes mounts /x/roadmaps and /x/roadmaps/clear.
func (e *Extension) Routes(r *server.ExtRouter) {
	h := r.Host()
	r.Get("/", func(w http.ResponseWriter, req *http.Request, v server.Viewer) {
		body, err := e.renderPage(req.Context(), h, v)
		if err != nil {
			r.Fail(w, err)
			return
		}
		r.Render(w, req, v, "Where each agent stands on its work arc", body)
	})
	r.Post("/clear", func(w http.ResponseWriter, req *http.Request, v server.Viewer) {
		ag, err := name.Agent(req.PostFormValue("agent"))
		if err != nil {
			r.Back(w, req, "/x/roadmaps", h.UserError("agent: %v", err))
			return
		}
		_, err = h.Store().UpdateState(req.Context(), namespace, ag, h.Now(), func(cur []byte) ([]byte, error) {
			if cur == nil {
				return nil, nil
			}
			var arc Arc
			if err := json.Unmarshal(cur, &arc); err == nil && arc.Owner != v.Person.ID && !v.Operator {
				return nil, h.UserError("only @%s's owner or an admin can clear its roadmap", ag)
			}
			return nil, nil
		})
		r.Back(w, req, "/x/roadmaps", err)
	})
}
