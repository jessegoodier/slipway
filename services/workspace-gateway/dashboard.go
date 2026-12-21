package main

// /quark8s/dashboard: the signed-in user's home page (/quark8s redirects here). One card per workspace (the main one,
// then the extra ones for those who may use them, mayUseExtraWorkspaces) with its persona, the version it runs and the
// latest one, and the changelog as drawers (changelog.go).
//
// A workspace behind the latest version can be updated by its owner: Review update opens updatePath, which lists what
// the update brings and what it does to the workspace, and its confirm button POSTs there. The gateway then does for
// that one workspace what `workspace-gateway migrate` does for all (runUpdate, ateProvisioner.Upgrade), showing
// the updating page meanwhile.

import (
	"context"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// defaultUpdateDrain is how long an update waits after marking the workspace updating before it suspends it: every replica's
// cached ready entry (readyTTL) has expired by then, so no proxied request resumes it mid-update.
const defaultUpdateDrain = readyTTL + 5*time.Second

// dashboardCard is one workspace on the dashboard and the update page.
type dashboardCard struct {
	workspaceRow
	Image, LatestImage string        // the image versions of Template and Latest; "" when unknown
	State              string        // "current", "update" or "unknown" for a ready workspace; "" otherwise
	Pending            []changeEntry // what an update brings, newest first
}

// LatestVersion is the version of the template the persona pins now, e.g. v27.
func (c dashboardCard) LatestVersion() string { return templateVersion(c.Latest) }

// changeView is a changelog entry as a drawer.
type changeView struct {
	changeEntry
	New     bool // after the main workspace's version: an update brings it
	Running bool // the main workspace's version
	Open    bool // the drawer starts open
}

type dashboardView struct {
	Admin                         bool
	Nav                           template.HTML
	Email, Initial, Error, Notice string
	Status                        string // the main workspace's; "" when there is none
	Cards                         []dashboardCard
	Persona                       string // the main workspace's, for the changelog
	Changes                       []changeView
	Refresh                       bool       // a workspace is being created or updated
	Updates                       bool       // this gateway updates workspaces (upgrader is set)
	Usage                         *userUsage // usage.go; nil: nothing to show
}

// updateView is the review-and-confirm page.
type updateView struct {
	Nav     template.HTML
	Card    dashboardCard
	Changes []changeView
	Error   string
}

const dashboardCSS = `
.ws-tools{padding:0 16px 16px}.ws-tools details{margin-top:12px}
.cards{display:grid;gap:16px;margin-bottom:32px}
.ws-card{margin:0;padding:0}
.ws-card>:first-child{border-radius:5px 5px 0 0}.ws-card>:last-child{border-radius:0 0 5px 5px}
.ws-head{display:flex;flex-wrap:wrap;align-items:center;gap:12px;padding:16px}
.ws-head .who{flex:1;min-width:200px}.ws-head h2{margin:0;font-size:16px;font-weight:600;border:0;padding:0}
.facts{display:grid;grid-template-columns:repeat(auto-fit,minmax(160px,1fr));margin:0;border-top:1px solid var(--border-muted)}
.facts div{padding:12px 16px;border-right:1px solid var(--border-muted)}.facts div:last-child{border-right:0}
.facts dt{color:var(--fg-muted);font-size:12px;margin-bottom:2px}.facts dd{margin:0;font-weight:600}
.facts dd .muted{font-weight:400}
.state{display:flex;flex-wrap:wrap;align-items:center;gap:12px;padding:12px 16px;border-top:1px solid var(--border-muted)}
.state .what{flex:1;min-width:200px}
.state.current{background:rgba(46,160,67,.08)}.state.current b{color:var(--success)}
.state.update{background:rgba(187,128,9,.1)}.state.update b{color:var(--attention)}
.state.unknown{color:var(--fg-muted)}
.pill.updating{color:var(--attention)}.pill.updating::before{animation:pulse 1.2s ease-in-out infinite}
.pill.current{color:var(--success)}.pill.update{color:var(--attention)}.pill.unknown{color:var(--fg-muted)}
details.drawer{border:1px solid var(--border);border-radius:6px;background:var(--bg-subtle);margin-bottom:8px}
details.drawer>summary{list-style:none;cursor:pointer;display:flex;flex-wrap:wrap;align-items:center;gap:8px 12px;padding:12px 16px;border-radius:6px}
details.drawer>summary::-webkit-details-marker{display:none}
details.drawer>summary:hover{background:rgba(177,186,196,.08)}
details.drawer>summary:focus-visible{outline:2px solid var(--accent);outline-offset:-2px}
details.drawer>summary::before{content:"";flex:none;width:7px;height:7px;margin:0 4px;border-right:2px solid var(--fg-muted);
border-bottom:2px solid var(--fg-muted);transform:rotate(-45deg);transition:transform .15s}
details.drawer[open]>summary::before{transform:rotate(45deg)}
details.drawer>summary .ver{font-weight:600;font-size:13px}details.drawer>summary .title{flex:1;min-width:160px}
details.drawer .body{padding:12px 16px 4px 40px;border-top:1px solid var(--border-muted)}
details.drawer.new{border-color:rgba(187,128,9,.5)}
.versions{display:flex;flex-wrap:wrap;align-items:stretch;gap:12px}
.versions .v{flex:1;min-width:160px;display:flex;flex-direction:column;gap:2px;padding:12px 16px;border:1px solid var(--border);border-radius:6px;background:var(--bg)}
.versions .v b{font:600 20px var(--mono)}.versions .v.to{border-color:rgba(46,160,67,.6)}
.versions .v .ver-row{display:flex;align-items:center;gap:4px}
.versions .arrow{align-self:center;color:var(--fg-muted);font-size:20px}
.tip-wrap{position:relative;display:inline-flex;align-items:center;vertical-align:middle;margin-left:4px}
.tip-btn{display:inline-flex;align-items:center;justify-content:center;padding:0;border:0;background:none;color:var(--fg-muted);cursor:help;line-height:1;border-radius:50%}
.tip-btn:hover,.tip-btn:focus-visible{color:var(--fg)}
.tip-btn:focus-visible{outline:2px solid var(--accent);outline-offset:2px}
.tip{position:absolute;left:50%;bottom:calc(100% + 8px);transform:translateX(-50%);width:max-content;max-width:280px;padding:8px 10px;border:1px solid var(--border);border-radius:6px;background:var(--bg-inset);color:var(--fg);font:400 12px/1.45 var(--font);white-space:normal;text-align:left;box-shadow:0 4px 12px rgba(0,0,0,.45);opacity:0;visibility:hidden;pointer-events:none;transition:opacity .12s;z-index:20}
.tip-wrap:hover .tip,.tip-wrap:focus-within .tip{opacity:1;visibility:visible}
.usage .facts{border-top:0}.usage .meter{height:6px;background:var(--border-muted);border-radius:3px;margin-top:6px;overflow:hidden}.usage .meter>span{display:block;height:100%;background:var(--accent)}
h2.sub{font-size:20px;font-weight:400;margin:24px 0 8px;padding-bottom:8px;border-bottom:1px solid var(--border-muted)}
@media (max-width:760px){.facts div{border-right:0;border-bottom:1px solid var(--border-muted)}.facts div:last-child{border-bottom:0}.tip{left:auto;right:-8px;transform:none;max-width:min(260px,calc(100vw - 48px))}}
`

// changeDrawers renders []changeView as drawers.
const changeDrawers = `{{define "drawers"}}{{range .}}
<details class="drawer{{if .New}} new{{end}}"{{if .Open}} open{{end}}>
<summary><span class="mono ver">{{.Version}}</span><span class="title">{{.Title}}</span>
{{if .New}}<span class="pill update">New for you</span>{{else if .Running}}<span class="pill current">You're on this</span>{{end}}
{{if .Date}}<span class="muted small">{{.Date}}</span>{{end}}</summary>
<div class="body"><ul class="plain">{{range .Changes}}<li>{{.}}</li>{{end}}</ul>
{{if .Personas}}<p class="muted small">For the {{range $i, $p := .Personas}}{{if $i}}, {{end}}{{$p}}{{end}} persona{{if gt (len .Personas) 1}}s{{end}}.</p>{{end}}</div>
</details>{{end}}{{end}}`

// versionTip explains the backend settings version (vNUMBER) next to the target version.
const versionTip = `{{define "versionTip"}}<span class="tip-wrap"><button type="button" class="tip-btn" aria-label="About this version"><svg viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" stroke-width="1.5" aria-hidden="true"><circle cx="8" cy="8" r="6.5"/><path d="M8 7v4" stroke-linecap="round"/><circle cx="8" cy="4.75" r=".75" fill="currentColor" stroke="none"/></svg></button><span class="tip" role="tooltip">This is the backend settings version. If the image is current, you can generally ignore backend settings changes unless your workspace is experiencing a problem.</span></span>{{end}}`

var dashboardPage = template.Must(template.New("d").Funcs(adminFuncs).Parse(changeDrawers + versionTip + pageHead + `<title>Dashboard · quark8s</title>
{{if .Refresh}}<meta http-equiv="refresh" content="5">{{end}}
<style>` + dashboardCSS + choiceCSS + `</style>{{.Nav}}
<div class="user"><div class="avatar" aria-hidden="true">{{.Initial}}</div><div><b>{{.Email}}</b><span>Your workspaces</span></div></div>
{{if .Error}}<div class="flash err" role="alert">{{.Error}}</div>{{end}}
{{if .Notice}}<div class="flash ok" role="status">{{.Notice}}</div>{{end}}
<h1 class="row">Dashboard{{if and .Admin .Status}}<a style="margin-left:auto" class="btn" href="/quark8s/settings/advanced#new-workspace">+ New workspace</a>{{end}}</h1>
{{if not .Status}}
<div class="box"><p>You don't have a workspace yet. It's a persistent Linux environment with your choice of orchestrator.</p>
<a class="btn primary" href="` + setupPath + `">Set up your workspace</a></div>
{{else}}
<div class="cards">
{{range .Cards}}
<article class="box ws-card" aria-labelledby="ws-{{.Label}}">
<div class="ws-head">
<img width="34" height="34" alt="" src="{{if eq .Orchestrator "t3"}}/quark8s/static/t3.png{{else if eq .Orchestrator "paperclip"}}/quark8s/static/paperclip.svg{{else}}/quark8s/static/quark.svg{{end}}"><div class="who"><h2 id="ws-{{.Label}}">{{.Label}}{{if .Current}}<span class="tag">this browser</span>{{end}}</h2><span class="mono muted">{{.Ref}}</span></div>
<span class="pill {{.Status}}">{{.StatusLabel}}</span>
{{if eq .Status "ready"}}<a class="btn primary" href="{{.Open}}" target="_blank" rel="noopener" aria-label="Open {{.Label}} (opens in a new tab)">Open {{.UIName}} <span aria-hidden="true">↗</span></a>{{if .Current}}<a class="btn" target="_blank" rel="noopener" href="/code/">VSCodium ↗</a>{{end}}{{end}}
</div>
<dl class="facts">
<div><dt>Orchestrator</dt><dd>{{.UIName}}</dd></div>
<div><dt>Persona</dt><dd>{{.Persona}}</dd></div>
<div><dt>Running</dt><dd><span class="mono">{{or .Version "-"}}</span>{{if .Image}} <span class="muted">· image {{.Image}}</span>{{end}}</dd></div>
<div><dt>Latest</dt><dd><span class="mono">{{or .LatestVersion "-"}}</span>{{if .LatestImage}} <span class="muted">· image {{.LatestImage}}</span>{{end}}</dd></div>
</dl>
<div class="ws-tools">` + toolList + `{{if .Bedrock}}<p>Amazon Bedrock enabled</p>{{end}}
{{if and $.Updates .Latest (eq .Status "ready")}}` + switchForm + `{{end}}</div>
{{if eq .State "current"}}<div class="state current"><div class="what"><b>✓ Up to date</b> <span class="muted">It runs the latest {{.Persona}} version.</span></div></div>
{{else if eq .State "update"}}<div class="state update"><div class="what"><b>Update available</b> <span class="mono">{{.Version}} → {{.LatestVersion}}</span>{{template "versionTip"}}
{{if .Pending}}<br><span class="muted small">{{len .Pending}} release{{if gt (len .Pending) 1}}s{{end}} of changes: {{(index .Pending 0).Title}}{{if gt (len .Pending) 1}}, and more{{end}}</span>{{end}}</div>
{{if $.Updates}}<a class="btn primary" href="{{.UpdateLink}}">Review update</a>{{else}}<span class="muted small">An admin updates it.</span>{{end}}</div>
{{else if eq .State "unknown"}}<div class="state unknown"><div class="what">Its version can't be read right now. Reload in a minute.</div></div>{{end}}
{{if and (eq .Status "ready") .Detail}}<div class="state unknown"><div class="what">{{.Detail}}</div></div>
{{else if eq .Status "updating"}}<div class="state update"><div class="what"><b>Updating</b> <span class="muted">{{or .Detail "Preparing the update"}}. Your files are kept; this page refreshes by itself.</span></div></div>
{{else if eq .Status "creating"}}<div class="state unknown"><div class="what">Creating your workspace. This takes about a minute. <a href="/quark8s/settings#github">Connect GitHub while you wait</a>.</div></div>
{{else if eq .Status "failed"}}<div class="state unknown"><div class="what">Creating it failed. <a href="` + settingsPath + `#workspace">Try again in Settings</a>.</div></div>{{end}}
</article>
{{end}}
</div>
{{with .Usage}}
<section id="usage" class="usage">
<h2>Your usage today</h2>
<p class="desc">Since 00:00 UTC, all your workspaces together.</p>
<div class="box ws-card"><dl class="facts">
{{if .Prometheus}}<div><dt>Awake</dt><dd>{{printf "%.1f" .AwakeHours}} h <span class="muted">running, not suspended</span></dd></div>
<div><dt>CPU</dt><dd>{{printf "%.2f" .CPUHours}} core-hours</dd></div>{{end}}
{{if .Bedrock}}<div><dt>Bedrock spend</dt><dd>{{usd .SpendUSD}} <span class="muted">of {{usd .LimitUSD}} daily limit</span>
<div class="meter" role="meter" aria-label="Share of today's Bedrock limit" aria-valuemin="0" aria-valuemax="100" aria-valuenow="{{pct .SpendUSD .LimitUSD}}"><span style="width:{{pct .SpendUSD .LimitUSD}}%"></span></div></dd></div>{{end}}
</dl></div>
</section>
{{end}}
{{if .Changes}}
<section id="whats-new">
<h2>What's new</h2>
<p class="desc">Changes to the {{.Persona}} workspace image, newest first.</p>
{{template "drawers" .Changes}}
</section>
{{end}}
{{end}}` + pageEnd))

var updatePage = template.Must(template.New("u").Parse(changeDrawers + versionTip + pageHead + `<title>Update {{.Card.Label}} · quark8s</title>
<style>` + dashboardCSS + `</style>{{.Nav}}
<div style="max-width:760px;margin:0 auto">
{{if .Error}}<div class="flash err" role="alert">{{.Error}}</div>{{end}}
<h1>Update {{if .Card.Name}}<span class="mono" style="font-size:inherit">{{.Card.Name}}</span>{{else}}your main workspace{{end}}</h1>
<div class="box">
<div class="versions">
<div class="v"><span class="muted small">Now</span><b>{{or .Card.Version "-"}}</b><span class="muted small">{{.Card.Persona}}{{if .Card.Image}} · image {{.Card.Image}}{{end}}</span></div>
<span class="arrow" aria-hidden="true">→</span>
<div class="v to"><span class="muted small">After the update</span><span class="ver-row"><b>{{.Card.LatestVersion}}</b>{{template "versionTip"}}</span><span class="muted small">{{.Card.Persona}}{{if .Card.LatestImage}} · image {{.Card.LatestImage}}{{end}}</span></div>
</div>
</div>
<h2 class="sub">What you get</h2>
{{if .Changes}}{{template "drawers" .Changes}}{{else}}<div class="box muted">No release notes for this update: it carries
fixes and tool updates without user-facing changes.</div>{{end}}
<h2 class="sub">What happens</h2>
<div class="box"><ul class="plain">
<li>quark8s saves a snapshot of your workspace and stops it. Open {{.Card.UIName}}, editor and terminal sessions disconnect.</li>
<li>It switches to the new image. That takes a few minutes; your workspace shows its progress meanwhile.</li>
<li><b>Kept:</b> everything in your home directory (<code>/home/dev</code>): repositories, settings, agent and {{.Card.UIName}} history.</li>
<li><b>Not kept:</b> anything outside it, like system packages you installed, files in <code>/tmp</code>, and running processes.</li>
<li>The next time you open it, it starts fresh, which takes about a minute.</li>
</ul></div>
<form method="post" action="` + updatePath + `" class="box">
{{if .Card.Name}}<input type="hidden" name="name" value="{{.Card.Name}}">{{end}}
<input type="hidden" name="to" value="{{.Card.Latest}}">
<label class="check"><input type="checkbox" name="confirm" value="1" required> I've saved my work. Restart {{if .Card.Name}}{{.Card.Name}}{{else}}my workspace{{end}} on the new version.</label>
<div class="row"><button class="btn primary">Update now</button><a class="btn" href="` + dashboardPath + `">Cancel</a></div>
</form>
</div>` + pageEnd))

// card is row with its versions' image versions and update state.
func (g *gateway) card(row workspaceRow) dashboardCard {
	c := dashboardCard{workspaceRow: row, Image: imageOf(row.Template), LatestImage: imageOf(row.Latest)}
	if row.Status != statusReady {
		return c
	}
	switch {
	case row.Template == "" || row.Latest == "": // ate-api or the template file unreadable
		c.State = "unknown"
	case row.Update:
		c.State = "update"
		c.Pending = g.changes.between(c.Image, c.LatestImage, row.Persona)
	default:
		c.State = "current"
	}
	return c
}

func (g *gateway) dashboard(w http.ResponseWriter, r *http.Request, email string) {
	ctx := r.Context()
	ws, err := g.reg.Lookup(ctx, email)
	g.noteGroups(ws, r)
	g.noteSSOSeen(ws)
	if err == nil {
		g.noteVisitor(ws, email, r)
	}
	if err == nil && ws == nil { // new workspace setup
		http.Redirect(w, r, setupPath, http.StatusSeeOther)
		return
	}
	g.renderDashboard(w, r, email, ws, errText(err, "Looking up your workspace failed. Reload to try again."), "")
}

func (g *gateway) renderDashboard(w http.ResponseWriter, r *http.Request, email string, ws *workspace, errMsg, notice string) {
	admin := g.admin != nil && g.isAdmin(r)
	v := dashboardView{Admin: g.isAdmin(r), Nav: navBar(dashboardPath, admin, false), Email: email, Initial: strings.ToUpper(string([]rune(email)[:1])), Error: errMsg, Notice: notice,
		Updates: g.upgrader != nil}
	if ws != nil {
		v.Status = ws.Status
		var extras []*workspace
		current := ""
		if g.mayUseExtraWorkspaces(r) {
			current = currentExtra(r)
			if len(ws.Extras) > 0 {
				ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
				extras = g.extras(ctx, ws)
				cancel()
			}
		}
		for _, row := range g.workspaceRows(ws, extras, current) {
			v.Cards = append(v.Cards, g.card(row))
			v.Refresh = v.Refresh || row.Status == statusCreating || row.Status == statusUpdating
		}
		primary := v.Cards[0]
		v.Persona = primary.Persona
		pending := map[string]bool{}
		for _, e := range primary.Pending {
			pending[e.Version] = true
		}
		for i, e := range g.changes.recent(primary.Persona, 8) {
			v.Changes = append(v.Changes, changeView{changeEntry: e, New: pending[e.Version],
				Running: e.Version == primary.Image, Open: i == 0})
		}
		v.Usage = g.usageToday(r.Context(), ws, extras...)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := dashboardPage.Execute(w, v); err != nil {
		slog.Error("dashboard page", "err", err)
	}
}

// updateTarget is the workspace an update request names (form or query "name", "" the main one) with its version
// row, or what to tell the user instead. Only the requester's own workspaces are looked up (under their id), and an
// extra one only while they may use extra workspaces.
func (g *gateway) updateTarget(r *http.Request, email string) (owner, ws *workspace, c dashboardCard, problem string) {
	ctx := r.Context()
	owner, err := g.reg.Lookup(ctx, email)
	if err != nil || owner == nil {
		return owner, nil, c, lookupMsg(err, "You don't have a workspace yet.")
	}
	ws = owner
	if name := r.FormValue("name"); name != "" {
		if !g.mayUseExtraWorkspaces(r) || !validWorkspaceName(name) {
			return owner, nil, c, "No such workspace."
		}
		x, err := g.reg.Extra(ctx, owner, name)
		if err != nil || x == nil {
			return owner, nil, c, lookupMsg(err, "No such workspace.")
		}
		ws = x
	}
	if ws.Status == statusUpdating {
		return owner, nil, c, "It is being updated already."
	}
	if ws.Status != statusReady {
		return owner, nil, c, "It is not ready."
	}
	c = g.card(g.workspaceRows(ws, nil, "")[0])
	switch c.State {
	case "unknown":
		return owner, nil, c, "Its version can't be read right now. Try again in a minute."
	case "current":
		if r.URL.Path == orchestratorPath {
			break
		}
		return owner, nil, c, "It is up to date already."
	}
	return owner, ws, c, ""
}

// updateConfirm is GET updatePath: what the update brings and does, and the confirm form. It changes nothing.
func (g *gateway) updateConfirm(w http.ResponseWriter, r *http.Request, email string) {
	owner, _, c, problem := g.updateTarget(r, email)
	if problem == "" && g.upgrader == nil {
		problem = "Updates are not available here; an admin updates workspaces."
	}
	if problem != "" {
		g.renderDashboard(w, r, email, owner, problem, "")
		return
	}
	g.renderUpdate(w, r, c, "")
}

func (g *gateway) renderUpdate(w http.ResponseWriter, r *http.Request, c dashboardCard, errMsg string) {
	v := updateView{Nav: navBar(dashboardPath, g.admin != nil && g.isAdmin(r), false), Card: c, Error: errMsg}
	for i, e := range c.Pending {
		v.Changes = append(v.Changes, changeView{changeEntry: e, New: true, Open: i == 0})
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := updatePage.Execute(w, v); err != nil {
		slog.Error("update page", "err", err)
	}
}

// startUpdate is the confirm form's POST (sameOrigin-checked by onboard). It starts the update only for the version
// the user reviewed: if a newer one came out since, they review again.
func (g *gateway) startUpdate(w http.ResponseWriter, r *http.Request, email string) {
	owner, ws, c, problem := g.updateTarget(r, email)
	switch {
	case problem != "":
		g.renderDashboard(w, r, email, owner, problem, "")
		return
	case g.upgrader == nil:
		g.renderDashboard(w, r, email, owner, "Updates are not available here; an admin updates workspaces.", "")
		return
	case r.PostFormValue("confirm") != "1":
		g.renderUpdate(w, r, c, "Confirm that you've saved your work first.")
		return
	case r.PostFormValue("to") != c.Latest:
		g.renderUpdate(w, r, c, "A newer version came out while you were reviewing this one. Review it, then confirm again.")
		return
	}
	ctx := r.Context()
	ok, err := g.reg.BeginUpdate(ctx, ws.User, ws.Name, "Preparing the update", time.Now().Add(-staleUpdate))
	switch {
	case err != nil:
		g.renderDashboard(w, r, email, owner, errText(err, "Starting the update failed. Try again."), "")
		return
	case !ok:
		g.renderDashboard(w, r, email, owner, "It is being updated already.", "")
		return
	}
	slog.Info("updating workspace", "email", email, "user", ws.User, "name", ws.Name, "from", c.Template, "to", c.Latest)
	go g.runUpdate(owner, ws, c.Persona, c.Template+" -> "+c.Latest, false) //nolint:gosec // async update intentionally outlives the HTTP redirect
	http.Redirect(w, r, dashboardPath, http.StatusSeeOther)
}

// runUpdate updates ws (marked updating by BeginUpdate) to persona's current template, detached from the request like
// provision. Whatever happens, the workspace ends ready: on the new template, or on the old one with Detail saying the
// update failed. A replica that dies mid-update leaves it updating until staleUpdate.
func (g *gateway) runUpdate(owner, ws *workspace, persona, what string, switching bool) {
	ctx, cancel := context.WithTimeout(context.Background(), provisionTimeout)
	defer cancel()
	setStatus := func(status, detail string) error {
		if ws.Name == "" {
			return g.reg.SetStatus(ctx, ws.User, status, detail)
		}
		return g.reg.SetExtraStatus(ctx, ws.User, ws.Name, status, detail)
	}
	g.mu.Lock() // this replica's cache, now; the others' within readyTTL
	delete(g.ready, owner.Email)
	delete(g.ready, extraKey(ws.User, ws.Name))
	g.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-time.After(g.updateDrain):
	}
	e := requestLog{User: ws.User, Email: owner.Email, Action: "update", Result: "ok", Ref: ws.Ref, Detail: what}
	opts := ownerEgress(owner)
	opts.workspaceConfig = ws.workspaceConfig
	err := g.upgrader.Upgrade(ctx, ws.Ref, persona, opts, func(step string) {
		if err := setStatus(statusUpdating, step); err != nil {
			slog.Warn("update step", "user", ws.User, "name", ws.Name, "err", err)
		}
	})
	detail := ""
	if err != nil {
		slog.Error("update workspace", "user", ws.User, "name", ws.Name, "err", err)
		e.Result, e.Detail = statusFailed, what+": "+err.Error()
		detail = "The last update failed; it still runs the old version. Try again, or ask an admin."
	}
	if err == nil {
		err = g.reg.FinishUpdate(ctx, ws.User, ws.Name, ws.Orchestrator, switching)
	} else {
		err = setStatus(statusReady, detail)
	}
	if err != nil {
		e.Result, e.Detail = statusFailed, "Could not persist update status"
		slog.Error("update: set ready", "user", ws.User, "name", ws.Name, "err", err)
	}
	g.forgetRunning(ws.Ref) // suspended now: the next request wakes it with the waking page
	g.log(e)
}
