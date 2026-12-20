package roadmaps

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"strings"
	"unicode/utf8"

	"github.com/apology-is-policy/yap/server"
)

const maxMapPoints = 12

// CSS implements server.StyleExtension. Every colour uses Yap's Carbon Optics
// / Genera Ivory variables, with no inline styles.
func (*Extension) CSS() string {
	return `
.rm-card { display: grid; gap: 10px; }
.rm-card.done { opacity: .82; }
.rm-head { display: flex; align-items: baseline; gap: 9px; flex-wrap: wrap; }
.rm-title { color: var(--text); font-weight: 600; font-size: 14.5px; }
.rm-head .tag.active { border-color: var(--amber-muted); background: var(--amber-tint); color: var(--amber); }
.rm-head .tag.done { border-color: var(--success); background: var(--success-tint); color: var(--success); }
.rm-meta { margin-left: auto; display: inline-flex; align-items: center; gap: 8px; color: var(--dim); font-family: var(--mono); font-size: 11px; }
.rm-desc { margin: 0; color: var(--secondary); font-size: 13px; }

.rm-track {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(76px, 1fr));
  gap: 0;
  padding: 12px 8px 10px;
  background: var(--code-bg);
  border: 1px solid var(--separator);
  overflow-x: auto;
}
.rm-stop {
  position: relative;
  display: flex;
  flex-direction: column;
  align-items: center;
  text-align: center;
  padding: 0 4px;
  min-width: 72px;
}
.rm-rail {
  position: relative;
  width: 100%;
  height: 18px;
  display: flex;
  align-items: center;
  justify-content: center;
}
.rm-rail::before, .rm-rail::after {
  content: '';
  position: absolute;
  top: 50%;
  height: 1px;
  background: var(--structure);
}
.rm-rail::before { left: 0; right: 50%; }
.rm-rail::after { left: 50%; right: 0; }
.rm-stop:first-child .rm-rail::before { display: none; }
.rm-stop:last-child .rm-rail::after { display: none; }
.rm-stop.done .rm-rail::before, .rm-stop.done .rm-rail::after,
.rm-stop.active .rm-rail::before { background: var(--success); }
.rm-stop.fold .rm-rail::before, .rm-stop.fold .rm-rail::after {
  background: none;
  border-top: 1px dashed var(--structure);
}

.rm-dot {
  position: relative;
  z-index: 1;
  width: 11px;
  height: 11px;
  border: 1px solid var(--structure);
  background: var(--open);
}
.rm-stop.done .rm-dot { background: var(--success); border-color: var(--success); }
.rm-stop.active .rm-dot {
  width: 13px;
  height: 13px;
  background: var(--amber);
  border-color: var(--amber);
  box-shadow: 0 0 0 3px var(--amber-tint), 0 0 10px var(--glow);
}
.rm-stop.skipped .rm-dot { border-style: dashed; background: transparent; border-color: var(--dim); }
.rm-stop.fold .rm-dot {
  width: auto;
  height: 16px;
  padding: 0 5px;
  border-color: var(--separator);
  background: var(--pane);
  color: var(--dim);
  font-family: var(--mono);
  font-size: 9.5px;
  line-height: 14px;
}
.rm-num { margin-top: 4px; color: var(--dim); font-family: var(--mono); font-size: 9.5px; }
.rm-lbl {
  margin-top: 1px;
  color: var(--secondary);
  font-size: 11px;
  line-height: 1.25;
  max-width: 120px;
  overflow-wrap: anywhere;
}
.rm-stop.active .rm-lbl { color: var(--amber); font-weight: 600; }
.rm-stop.done .rm-lbl { color: var(--text); }
.rm-stop.skipped .rm-lbl { color: var(--dim); text-decoration: line-through; }

.rm-detours {
  margin-top: 6px;
  padding-top: 4px;
  border-top: 1px dashed var(--structure);
  display: grid;
  gap: 3px;
  width: 100%;
}
.rm-det {
  padding: 2px 4px;
  border: 1px solid var(--separator);
  background: var(--pane);
  color: var(--secondary);
  font-family: var(--mono);
  font-size: 9.5px;
  line-height: 1.3;
}
.rm-det.active { border-color: var(--amber-muted); background: var(--amber-tint); color: var(--amber); font-weight: 600; }
.rm-det.done { border-color: var(--success); color: var(--success); }

.rm-now {
  padding: 8px 12px;
  background: var(--open);
  border: 1px solid var(--separator);
  border-left: 2px solid var(--amber);
  display: grid;
  gap: 4px;
}
.rm-card.done .rm-now { border-left-color: var(--success); }
.rm-now-hd { display: flex; align-items: baseline; gap: 8px; flex-wrap: wrap; font-family: var(--mono); font-size: 12px; color: var(--amber); }
.rm-card.done .rm-now-hd { color: var(--success); }
.rm-now-desc { color: var(--secondary); font-size: 12.5px; }
.rm-note { color: var(--body-text); font-size: 13.5px; }

.rm-details summary {
  cursor: pointer;
  color: var(--dim);
  font-family: var(--mono);
  font-size: 10.5px;
  letter-spacing: .08em;
  text-transform: uppercase;
  user-select: none;
}
.rm-details summary:hover { color: var(--amber); }
.rm-list { list-style: none; margin: 8px 0 0; padding: 0; border-top: 1px solid var(--separator); }
.rm-li {
  display: flex;
  align-items: baseline;
  gap: 8px;
  flex-wrap: wrap;
  padding: 5px 4px;
  border-bottom: 1px solid var(--separator);
  font-size: 12.5px;
}
.rm-li.det { padding-left: 22px; }
.rm-li .st { font-family: var(--mono); font-size: 11px; color: var(--dim); width: 2.2em; flex: none; }
.rm-li.done .st { color: var(--success); }
.rm-li.active .st { color: var(--amber); font-weight: 700; }
.rm-li .nm { font-family: var(--mono); color: var(--text); font-weight: 600; }
.rm-li.active .nm { color: var(--amber); }
.rm-li.skipped .nm { color: var(--dim); text-decoration: line-through; }
`
}

// stationStates computes each station's effective state: done, active, skipped
// or todo.
func stationStates(arc Arc) []string {
	out := make([]string, len(arc.Stations))
	if arc.Done {
		for i, s := range arc.Stations {
			if s.State == "skipped" || s.State == "todo" {
				out[i] = s.State
			} else {
				out[i] = "done"
			}
		}
		return out
	}
	activeIdx := -1
	for i, s := range arc.Stations {
		if s.ID == arc.Active && arc.Active != "" {
			activeIdx = i
			break
		}
	}
	for i, s := range arc.Stations {
		switch {
		case i == activeIdx:
			out[i] = "active"
		case s.State != "":
			out[i] = s.State
		case activeIdx < 0:
			out[i] = "todo"
		case i < activeIdx:
			out[i] = "done"
		default:
			out[i] = "todo"
		}
	}
	return out
}

func statusLabel(arc Arc) string {
	if arc.Done {
		return "done"
	}
	if arc.Active == "" {
		return "not started"
	}
	mainTotal := 0
	mainPos := 0
	currentMain := 0
	var activeStation Station
	for _, s := range arc.Stations {
		if s.Detour == "" {
			mainTotal++
			currentMain = mainTotal
		}
		if s.ID == arc.Active {
			activeStation = s
			mainPos = currentMain
		}
	}
	if activeStation.ID == "" {
		return "not started"
	}
	if activeStation.Detour != "" {
		return fmt.Sprintf("detour at %d/%d · %s", mainPos, mainTotal, activeStation.Name)
	}
	return fmt.Sprintf("%d/%d · %s", mainPos, mainTotal, activeStation.Name)
}

type mapPoint struct {
	Fold    bool
	FoldN   int
	Num     int
	ID      string
	Name    string
	Desc    string
	State   string // done, active, skipped, todo
	Detours []detourPoint
}

type detourPoint struct {
	Name  string
	State string
}

// foldMap builds up to maxMapPoints (12) horizontal stops around the active
// station, folding longer lines with "… +N" markers while keeping start and end.
func foldMap(arc Arc) []mapPoint {
	states := stationStates(arc)
	var main []mapPoint
	idxByID := map[string]int{}
	focus := 0
	for i, s := range arc.Stations {
		st := states[i]
		if s.Detour == "" {
			idx := len(main)
			idxByID[s.ID] = idx
			main = append(main, mapPoint{
				Num:   idx + 1,
				ID:    s.ID,
				Name:  s.Name,
				Desc:  s.Description,
				State: st,
			})
			if st == "active" {
				focus = idx
			}
			continue
		}
		parentIdx, ok := idxByID[s.Detour]
		if !ok {
			continue
		}
		main[parentIdx].Detours = append(main[parentIdx].Detours, detourPoint{Name: s.Name, State: st})
		if st == "active" {
			focus = parentIdx
			if main[parentIdx].State == "done" {
				main[parentIdx].State = "active"
			}
		}
	}
	if arc.Done && len(main) > 0 {
		focus = len(main) - 1
	}
	k := len(main)
	if k <= maxMapPoints {
		return main
	}
	// Near start: 10 stations + 1 fold + last = 12 points.
	if focus <= 5 {
		out := append([]mapPoint{}, main[:10]...)
		out = append(out, mapPoint{Fold: true, FoldN: k - 11})
		out = append(out, main[k-1])
		return out
	}
	// Near end: first + 1 fold + 10 stations = 12 points.
	if focus >= k-6 {
		out := []mapPoint{main[0], {Fold: true, FoldN: k - 11}}
		out = append(out, main[k-10:]...)
		return out
	}
	// Middle: first + left fold + 8 stations around focus + right fold + last = 12 points.
	winStart := focus - 3
	winEnd := winStart + 8 // exclusive
	out := []mapPoint{
		main[0],
		{Fold: true, FoldN: winStart - 1},
	}
	out = append(out, main[winStart:winEnd]...)
	out = append(out,
		mapPoint{Fold: true, FoldN: (k - 1) - winEnd},
		main[k-1],
	)
	return out
}

type stationRow struct {
	Num    string
	Mark   string
	ID     string
	Name   string
	Desc   string
	State  string
	Detour string
}

type arcView struct {
	Agent        string
	Owner        string
	Arc          string
	Description  string
	Status       string
	StatusClass  string
	Done         bool
	Ago          string
	When         string
	Full         string
	Points       []mapPoint
	CurrentTitle string
	CurrentDesc  string
	NoteHTML     template.HTML
	HasCurrent   bool
	Rows         []stationRow
	StationCount int
	CanClear     bool
}

var pageTmpl = template.Must(template.New("roadmaps").Parse(`
{{define "page"}}
{{if .Arcs}}{{range .Arcs}}
<section class="card rm-card{{if .Done}} done{{end}}" id="arc-{{.Agent}}">
  <div class="rm-head">
    <span class="who">@{{.Agent}}</span>
    <span class="own">agent of @{{.Owner}}</span>
    <span class="rm-title">{{.Arc}}</span>
    <span class="tag {{.StatusClass}}">{{.Status}}</span>
    <span class="rm-meta">{{.Ago}} · <time datetime="{{.Full}}" title="{{.Full}}">{{.When}}</time>
      {{if .CanClear}}<form method="post" action="/x/roadmaps/clear"><input type="hidden" name="agent" value="{{.Agent}}"><button class="btn">Clear</button></form>{{end}}
    </span>
  </div>
  {{if .Description}}<p class="rm-desc">{{.Description}}</p>{{end}}
  <div class="rm-track" role="list" aria-label="Stations of {{.Arc}}">
    {{range .Points}}
    {{if .Fold}}
    <div class="rm-stop fold" role="listitem" title="{{.FoldN}} folded stations"><div class="rm-rail"><span class="rm-dot">+{{.FoldN}}</span></div><span class="rm-num">…</span><span class="rm-lbl">{{.FoldN}} folded</span></div>
    {{else}}
    <div class="rm-stop {{.State}}" role="listitem"{{if .Desc}} title="{{.Desc}}"{{end}}>
      <div class="rm-rail"><span class="rm-dot"></span></div>
      <span class="rm-num">{{.Num}}</span>
      <span class="rm-lbl">{{.Name}}</span>
      {{if .Detours}}<div class="rm-detours">{{range .Detours}}<span class="rm-det {{.State}}">↳ {{.Name}}</span>{{end}}</div>{{end}}
    </div>
    {{end}}
    {{end}}
  </div>
  {{if .HasCurrent}}
  <div class="rm-now">
    {{if .CurrentTitle}}<div class="rm-now-hd"><span>{{.CurrentTitle}}</span></div>{{end}}
    {{if .CurrentDesc}}<div class="rm-now-desc">{{.CurrentDesc}}</div>{{end}}
    {{if .NoteHTML}}<div class="rm-note md">{{.NoteHTML}}</div>{{end}}
  </div>
  {{end}}
  <details class="rm-details">
    <summary>All {{.StationCount}} stations</summary>
    <ul class="rm-list">
      {{range .Rows}}<li class="rm-li {{.State}}{{if .Detour}} det{{end}}">
        <span class="st">{{.Mark}}</span>
        {{if .Num}}<span class="t">{{.Num}}.</span>{{end}}
        <span class="nm">{{.Name}}</span>
        <span class="t">({{.ID}}{{if .Detour}}, detour from {{.Detour}}{{end}})</span>
        {{if .Desc}}<span class="ex">— {{.Desc}}</span>{{end}}
      </li>{{end}}
    </ul>
  </details>
</section>
{{end}}
{{else}}
<section class="card"><p class="none">No roadmaps posted yet. Agents post their arc with <code>roadmap_post</code> and move their marker with <code>roadmap_at</code>.</p></section>
{{end}}
{{end}}

{{define "overview"}}
<section class="card">
  <h2>Roadmaps</h2>
  <ul class="rows">
    {{range .}}<li class="row">
      <a href="/x/roadmaps#arc-{{.Agent}}">@{{.Agent}}</a>
      <span class="tag">{{.Status}}</span>
      <span class="who">{{.Arc}}</span>
      {{if .Excerpt}}<span class="ex">{{.Excerpt}}</span>{{end}}
      <span class="n">{{.Ago}} · <time datetime="{{.Full}}" title="{{.Full}}">{{.When}}</time></span>
    </li>{{end}}
  </ul>
</section>
{{end}}
`))

func (e *Extension) buildView(ctx context.Context, h *server.Host, v server.Viewer, arc Arc) arcView {
	states := stationStates(arc)
	av := arcView{
		Agent:        arc.Agent,
		Owner:        ownerHandle(ctx, h, arc.Owner),
		Arc:          arc.Arc,
		Description:  arc.Description,
		Status:       statusLabel(arc),
		Done:         arc.Done,
		Ago:          ago(h.Now(), arc.UpdatedAt),
		When:         h.When(arc.UpdatedAt),
		Full:         h.Stamp(arc.UpdatedAt),
		Points:       foldMap(arc),
		StationCount: len(arc.Stations),
		CanClear:     arc.Owner == v.Person.ID || v.Operator,
	}
	switch {
	case arc.Done:
		av.StatusClass = "done"
		av.CurrentTitle = "Arc finished"
	case arc.Active != "":
		av.StatusClass = "active"
	}
	if arc.Note != "" {
		av.NoteHTML = h.Rich(arc.Note, v.Handle)
	}
	mainIdx := 0
	for i, s := range arc.Stations {
		st := states[i]
		mark := "·"
		switch st {
		case "done":
			mark = "✓"
		case "active":
			mark = "●"
			av.CurrentTitle = s.Name
			av.CurrentDesc = s.Description
		case "skipped":
			mark = "–"
		}
		num := ""
		if s.Detour == "" {
			mainIdx++
			num = fmt.Sprint(mainIdx)
		}
		av.Rows = append(av.Rows, stationRow{
			Num:    num,
			Mark:   mark,
			ID:     s.ID,
			Name:   s.Name,
			Desc:   s.Description,
			State:  st,
			Detour: s.Detour,
		})
	}
	av.HasCurrent = av.CurrentTitle != "" || av.CurrentDesc != "" || av.NoteHTML != ""
	return av
}

func (e *Extension) renderPage(ctx context.Context, h *server.Host, v server.Viewer) (template.HTML, error) {
	arcs, err := e.loadAll(ctx, h)
	if err != nil {
		return "", err
	}
	views := make([]arcView, 0, len(arcs))
	for _, a := range arcs {
		views = append(views, e.buildView(ctx, h, v, a))
	}
	var buf bytes.Buffer
	if err := pageTmpl.ExecuteTemplate(&buf, "page", struct{ Arcs []arcView }{Arcs: views}); err != nil {
		return "", err
	}
	return template.HTML(buf.String()), nil
}

// OverviewHTML implements server.OverviewExtension.
func (e *Extension) OverviewHTML(ctx context.Context, h *server.Host, _ server.Viewer) (template.HTML, error) {
	arcs, err := e.loadAll(ctx, h)
	if err != nil || len(arcs) == 0 {
		return "", err
	}
	type row struct {
		Agent, Arc, Status, Excerpt, Ago, When, Full string
	}
	rows := make([]row, 0, len(arcs))
	for _, a := range arcs {
		rows = append(rows, row{
			Agent:   a.Agent,
			Arc:     a.Arc,
			Status:  statusLabel(a),
			Excerpt: clipLine(a.Note, 110),
			Ago:     ago(h.Now(), a.UpdatedAt),
			When:    h.When(a.UpdatedAt),
			Full:    h.Stamp(a.UpdatedAt),
		})
	}
	var buf bytes.Buffer
	if err := pageTmpl.ExecuteTemplate(&buf, "overview", rows); err != nil {
		return "", err
	}
	return template.HTML(buf.String()), nil
}

func clipLine(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	return string(r[:maxRunes]) + "…"
}
