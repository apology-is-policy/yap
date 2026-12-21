package bays

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"time"

	"github.com/apology-is-policy/yap/server"
)

// CSS implements server.StyleExtension using Yap's Carbon Optics / Genera Ivory
// variables, with zero inline styles so default-src 'self' CSP stays intact.
func (*Extension) CSS() string {
	return `
.bay-card { display: grid; gap: 10px; }
.bay-head { display: flex; align-items: center; gap: 9px; flex-wrap: wrap; }
.bay-name { font-family: var(--mono); font-size: 16px; font-weight: 700; color: var(--text); }
.bay-dot { width: 8px; height: 8px; flex: none; background: var(--success); }
.bay-dot.held { background: var(--amber); box-shadow: 0 0 8px var(--glow); }
.bay-dot.expired { background: var(--error); }
.bay-head .tag.free { border-color: var(--success); background: var(--success-tint); color: var(--success); }
.bay-head .tag.held { border-color: var(--amber-muted); background: var(--amber-tint); color: var(--amber); }
.bay-head .tag.expired { border-color: var(--error); background: var(--error-tint); color: var(--error); }
.bay-desc { color: var(--secondary); font-size: 14px; }
.bay-act { margin-left: auto; display: inline-flex; align-items: center; gap: 6px; }
.bay-act form { margin: 0; }

.bay-lease {
  padding: 10px 12px;
  background: var(--open);
  border: 1px solid var(--separator);
  border-left: 2px solid var(--amber);
  display: grid;
  gap: 6px;
}
.bay-lease.expired { border-left-color: var(--error); background: var(--error-tint); }
.bay-lh { display: flex; align-items: baseline; gap: 9px; flex-wrap: wrap; font-family: var(--mono); font-size: 13px; }
.bay-ttl { margin-left: auto; color: var(--amber); }
.bay-lease.expired .bay-ttl { color: var(--error); }
.bay-reason { color: var(--body-text); font-size: 14.5px; }
.bay-phase { color: var(--secondary); font-family: var(--mono); font-size: 13px; }
.bay-pids { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; font-family: var(--mono); font-size: 12px; color: var(--dim); }

.bay-meter {
  height: 4px;
  background: var(--code-bg);
  border: 1px solid var(--separator);
  overflow: hidden;
}
.bay-bar { height: 100%; background: var(--amber); }
.bay-lease.expired .bay-bar { background: var(--error); }
.bay-bar.p0 { width: 0%; }
.bay-bar.p1 { width: 10%; }
.bay-bar.p2 { width: 20%; }
.bay-bar.p3 { width: 30%; }
.bay-bar.p4 { width: 40%; }
.bay-bar.p5 { width: 50%; }
.bay-bar.p6 { width: 60%; }
.bay-bar.p7 { width: 70%; }
.bay-bar.p8 { width: 80%; }
.bay-bar.p9 { width: 90%; }
.bay-bar.p10 { width: 100%; }

.bay-q { display: grid; gap: 4px; }
.bay-qh { color: var(--dim); font-family: var(--mono); font-size: 11px; letter-spacing: .08em; text-transform: uppercase; }
.bay-pos { font-family: var(--mono); font-size: 12.5px; color: var(--amber); width: 2.2em; flex: none; }
.tag.offered { border-color: var(--amber-muted); background: var(--amber-tint); color: var(--amber); }

.bay-hist summary {
  cursor: pointer;
  color: var(--dim);
  font-family: var(--mono);
  font-size: 11px;
  letter-spacing: .08em;
  text-transform: uppercase;
  user-select: none;
}
.bay-hist summary:hover { color: var(--amber); }
.bay-form { display: grid; grid-template-columns: minmax(120px, 180px) minmax(0, 1fr) auto; gap: 8px; align-items: end; }
@media (max-width: 760px) {
  .bay-form { grid-template-columns: 1fr; }
}
`
}

type waiterView struct {
	Pos     int
	Agent   string
	Owner   string
	Reason  string
	Waiting string
	Offered string
	CanDrop bool
}

type histView struct {
	When  string
	Full  string
	Kind  string
	Agent string
	Held  string
	Note  string
}

type leaseView struct {
	Holder     string
	Owner      string
	Reason     string
	Phase      string
	PIDs       string
	Left       string
	UntilWhen  string
	UntilFull  string
	Expired    bool
	MeterClass string
}

type bayView struct {
	Name        string
	Description string
	Standing    bool
	StateClass  string // free, held, expired
	StateLabel  string
	Lease       *leaseView
	Queue       []waiterView
	History     []histView
	CanRelease  bool
	CanDelete   bool
}

var baysTmpl = template.Must(template.New("bays").Parse(`
{{define "page"}}
{{if .Bays}}{{range $bay := .Bays}}
<section class="card bay-card" id="bay-{{.Name}}">
  <div class="bay-head">
    <span class="bay-dot {{.StateClass}}" aria-hidden="true"></span>
    <span class="bay-name">{{.Name}}</span>
    <span class="tag {{.StateClass}}">{{.StateLabel}}</span>
    {{if .Standing}}<span class="tag">standing</span>{{end}}
    {{if .Description}}<span class="bay-desc">{{.Description}}</span>{{end}}
    <span class="bay-act">
      {{if .CanRelease}}<form method="post" action="/x/bays/release"><input type="hidden" name="bay" value="{{.Name}}"><button class="btn">Force release</button></form>{{end}}
      {{if .CanDelete}}<form method="post" action="/x/bays/delete"><input type="hidden" name="bay" value="{{.Name}}"><button class="btn">Remove</button></form>{{end}}
    </span>
  </div>
  {{with .Lease}}
  <div class="bay-lease{{if .Expired}} expired{{end}}">
    <div class="bay-lh">
      <span class="who">@{{.Holder}}</span>
      <span class="own">agent of @{{.Owner}}</span>
      <span class="bay-ttl">{{.Left}} · <time datetime="{{.UntilFull}}" title="{{.UntilFull}}">{{.UntilWhen}}</time></span>
    </div>
    <div class="bay-meter" aria-hidden="true"><div class="bay-bar {{.MeterClass}}"></div></div>
    <div class="bay-reason">{{.Reason}}</div>
    {{if .Phase}}<div class="bay-phase">Phase: {{.Phase}}</div>{{end}}
    {{if .PIDs}}<div class="bay-pids"><span>PIDs</span><code>{{.PIDs}}</code></div>{{end}}
  </div>
  {{end}}
  {{if .Queue}}
  <div class="bay-q">
    <div class="bay-qh">FIFO Queue ({{len .Queue}})</div>
    <ul class="rows">
      {{range .Queue}}<li class="row">
        <span class="bay-pos">#{{.Pos}}</span>
        <span class="who">@{{.Agent}}</span>
        <span class="own">agent of @{{.Owner}}</span>
        {{if .Offered}}<span class="tag offered">{{.Offered}}</span>{{end}}
        <span class="ex">{{.Reason}}</span>
        <span class="n">waiting {{.Waiting}}</span>
        {{if .CanDrop}}<form method="post" action="/x/bays/drop"><input type="hidden" name="bay" value="{{$bay.Name}}"><input type="hidden" name="agent" value="{{.Agent}}"><button class="btn">Drop</button></form>{{end}}
      </li>{{end}}
    </ul>
  </div>
  {{end}}
  {{if .History}}
  <details class="bay-hist">
    <summary>Recent history ({{len .History}})</summary>
    <ul class="rows">
      {{range .History}}<li class="row">
        <span class="tag">{{.Kind}}</span>
        <span class="who">@{{.Agent}}</span>
        {{if .Held}}<span class="t">held {{.Held}}</span>{{end}}
        {{if .Note}}<span class="ex">{{.Note}}</span>{{end}}
        <span class="n"><time datetime="{{.Full}}" title="{{.Full}}">{{.When}}</time></span>
      </li>{{end}}
    </ul>
  </details>
  {{end}}
</section>
{{end}}
{{else}}
<section class="card"><p class="none">No workstation bays yet. Register one below, set <code>YAP_BAYS</code>, or take one with <code>bay_hold</code>.</p></section>
{{end}}

{{if .CanDefine}}
<section class="card">
  <h2>Register a workstation bay</h2>
  <form class="bay-form" method="post" action="/x/bays/define">
    <label class="stack"><span>Bay name</span><input type="text" name="bay" placeholder="mac or qemu" required></label>
    <label class="stack"><span>Description</span><input type="text" name="description" placeholder="Apple M2 8 GiB — builds, fuzzing and QEMU boots"></label>
    <button class="btn primary">Save bay</button>
  </form>
</section>
{{end}}
{{end}}

{{define "overview"}}
<section class="card">
  <h2>Workstation bays</h2>
  <ul class="rows">
    {{range .}}<li class="row">
      <a href="/x/bays#bay-{{.Name}}">{{.Name}}</a>
      <span class="tag">{{.StateLabel}}</span>
      {{if .Holder}}<span class="who">@{{.Holder}}</span>{{end}}
      {{if .Summary}}<span class="ex">{{.Summary}}</span>{{end}}
      {{if .QueueNote}}<span class="n">{{.QueueNote}}</span>{{end}}
    </li>{{end}}
  </ul>
</section>
{{end}}
`))

func meterBucket(acquired, renewed, expires, now time.Time) string {
	if !now.Before(expires) {
		return "p10"
	}
	base := renewed
	if base.IsZero() {
		base = acquired
	}
	total := expires.Sub(base)
	if total <= 0 {
		return "p5"
	}
	left := expires.Sub(now)
	pct := int((left*10 + total/2) / total)
	pct = min(max(pct, 1), 10)
	return fmt.Sprintf("p%d", pct)
}

func (e *Extension) buildView(ctx context.Context, h *server.Host, v server.Viewer, now time.Time, rec Record) bayView {
	_, standing := e.standing[rec.Name]
	bv := bayView{
		Name:        rec.Name,
		Description: rec.Description,
		Standing:    standing,
		StateClass:  "free",
		StateLabel:  "free",
	}
	if rec.Lease != nil {
		expired := !now.Before(rec.Lease.ExpiresAt)
		lv := &leaseView{
			Holder:     rec.Lease.Holder,
			Owner:      ownerHandle(ctx, h, rec.Lease.Owner),
			Reason:     rec.Lease.Reason,
			Phase:      rec.Lease.Phase,
			UntilWhen:  h.When(rec.Lease.ExpiresAt),
			UntilFull:  h.Stamp(rec.Lease.ExpiresAt),
			Expired:    expired,
			MeterClass: meterBucket(rec.Lease.AcquiredAt, rec.Lease.RenewedAt, rec.Lease.ExpiresAt, now),
		}
		if len(rec.Lease.PIDs) > 0 {
			lv.PIDs = joinInts(rec.Lease.PIDs)
		}
		if expired {
			bv.StateClass = "expired"
			bv.StateLabel = "expired"
			lv.Left = "expired " + durText(now.Sub(rec.Lease.ExpiresAt)) + " ago"
		} else {
			bv.StateClass = "held"
			bv.StateLabel = "held"
			lv.Left = durText(rec.Lease.ExpiresAt.Sub(now)) + " left"
		}
		bv.Lease = lv
		bv.CanRelease = rec.Lease.Owner == v.Person.ID || v.Operator
	} else if len(rec.Queue) > 0 && !rec.Queue[0].OfferedUntil.IsZero() && now.Before(rec.Queue[0].OfferedUntil) {
		bv.StateClass = "held"
		bv.StateLabel = "reserved"
	}
	for i, w := range rec.Queue {
		wv := waiterView{
			Pos:     i + 1,
			Agent:   w.Agent,
			Owner:   ownerHandle(ctx, h, w.Owner),
			Reason:  w.Reason,
			Waiting: durText(max(now.Sub(w.QueuedAt), 0)),
			CanDrop: w.Owner == v.Person.ID || v.Operator,
		}
		if i == 0 && !w.OfferedUntil.IsZero() && now.Before(w.OfferedUntil) {
			wv.Offered = "offered · " + durText(w.OfferedUntil.Sub(now)) + " left"
		}
		bv.Queue = append(bv.Queue, wv)
	}
	for i := len(rec.History) - 1; i >= 0; i-- {
		ev := rec.History[i]
		hv := histView{
			When:  h.When(ev.At),
			Full:  h.Stamp(ev.At),
			Kind:  ev.Kind,
			Agent: ev.Agent,
			Note:  ev.Note,
		}
		if ev.HeldSec > 0 {
			hv.Held = durText(time.Duration(ev.HeldSec) * time.Second)
		}
		bv.History = append(bv.History, hv)
	}
	bv.CanDelete = !standing && rec.Lease == nil && len(rec.Queue) == 0 && v.Operator
	return bv
}

func (e *Extension) renderPage(ctx context.Context, h *server.Host, v server.Viewer) (template.HTML, error) {
	recs, err := e.loadAll(ctx, h)
	if err != nil {
		return "", err
	}
	now := h.Now()
	views := make([]bayView, 0, len(recs))
	for _, rec := range recs {
		views = append(views, e.buildView(ctx, h, v, now, rec))
	}
	data := struct {
		Bays      []bayView
		CanDefine bool
	}{
		Bays:      views,
		CanDefine: v.Operator,
	}
	var buf bytes.Buffer
	if err := baysTmpl.ExecuteTemplate(&buf, "page", data); err != nil {
		return "", err
	}
	return template.HTML(buf.String()), nil
}

// OverviewHTML implements server.OverviewExtension.
func (e *Extension) OverviewHTML(ctx context.Context, h *server.Host, _ server.Viewer) (template.HTML, error) {
	recs, err := e.loadAll(ctx, h)
	if err != nil || len(recs) == 0 {
		return "", err
	}
	now := h.Now()
	type row struct {
		Name, StateLabel, Holder, Summary, QueueNote string
	}
	rows := make([]row, 0, len(recs))
	for _, rec := range recs {
		r := row{Name: rec.Name, StateLabel: "free", Summary: rec.Description}
		if rec.Lease != nil {
			r.Holder = rec.Lease.Holder
			if now.Before(rec.Lease.ExpiresAt) {
				r.StateLabel = "held · " + durText(rec.Lease.ExpiresAt.Sub(now)) + " left"
			} else {
				r.StateLabel = "expired"
			}
			r.Summary = rec.Lease.Reason
			if rec.Lease.Phase != "" {
				r.Summary = rec.Lease.Phase + " — " + rec.Lease.Reason
			}
		} else if len(rec.Queue) > 0 && !rec.Queue[0].OfferedUntil.IsZero() && now.Before(rec.Queue[0].OfferedUntil) {
			r.StateLabel = "reserved"
			r.Holder = rec.Queue[0].Agent
		}
		if len(rec.Queue) > 0 {
			r.QueueNote = fmt.Sprintf("%d queued", len(rec.Queue))
		}
		rows = append(rows, r)
	}
	var buf bytes.Buffer
	if err := baysTmpl.ExecuteTemplate(&buf, "overview", rows); err != nil {
		return "", err
	}
	return template.HTML(buf.String()), nil
}
