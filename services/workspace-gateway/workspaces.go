package main

// The "Your workspaces" table on /quark8s/settings, and the switch page its Open links go through.
//
// Quark can't run under a sub path, so the gateway serves one workspace per browser: extraCookie picks it (extra.go), and
// switching sets that cookie. Open ↗ goes straight to / when this browser already shows that workspace; otherwise it goes to the switch page (GET switchPath?name=<name>, no name
// for the main workspace). That page only renders. Switching is its POST button, the same sameOrigin-checked forms as
// before (/quark8s/pair, /quark8s/workspaces/open), so a link from another site can't move a browser to another of
// its user's workspaces.
//
// Opening goes through the workspace, and a suspended one takes about 40 s to resume: longer than the edge waits for
// the POST. So the switch page wakes it first (awake, waking.go) and shows the waking page, which reloads, until it
// runs; only then does it offer the button. The POSTs check too, for a workspace that went back to sleep meanwhile.

import (
	"context"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

const switchPath = "/quark8s/workspaces/switch"

// liveTemplateTimeout bounds the ate-api reads behind the Version column; a slow read shows "-", not a slow page.
const liveTemplateTimeout = 3 * time.Second

// workspaceRow is one row of the workspaces table: the main workspace first, then the extra ones (admins only).
type workspaceRow struct {
	workspaceConfig
	Name                    string // "" for the main workspace
	Ref                     string // atespace/actor
	Persona, Status, Detail string
	Version                 string // the running template's version, e.g. v25; "" when unknown
	Update                  bool   // the persona pins another template now: the user can update (dashboard.go)
	Template, Latest        string // the running template and the one its persona pins now; "" when unknown
	Current                 bool   // this browser shows it
	Open                    string // where Open ↗ goes
}

// Label is the row's name as shown: extra workspaces are lowercase DNS labels, so "Main" can't be mistaken for one.
func (r workspaceRow) Label() string {
	if r.Name == "" {
		return "Main"
	}
	return r.Name
}

// UpdateLink is the row's review-and-confirm update page (dashboard.go).
func (r workspaceRow) UpdateLink() string {
	if r.Name == "" {
		return updatePath
	}
	return updatePath + "?name=" + url.QueryEscape(r.Name)
}

// StatusLabel is Status for a pill: "ready" -> "Ready".
func (r workspaceRow) StatusLabel() string {
	if r.Status == "" {
		return ""
	}
	return strings.ToUpper(r.Status[:1]) + r.Status[1:]
}

// openLink is where a ready row's Open ↗ goes: straight in when this browser already shows that workspace, else the
// switch page, which points the browser at it.
func openLink(name, current string) string {
	if name == current {
		return "/"
	}
	if name == "" {
		return switchPath
	}
	return switchPath + "?name=" + url.QueryEscape(name)
}

// templateVersionOf is the version suffix of a template name (workspace-<persona>-v<n>, as the chart names them).
var templateVersionOf = regexp.MustCompile(`^workspace-[a-z0-9-]+-(v\d+)$`)

func templateVersion(name string) string {
	if m := templateVersionOf.FindStringSubmatch(sourceTemplate(name)); m != nil {
		return m[1]
	}
	return ""
}

// pinnedTemplate is the template name template-<persona>.yaml pins now; "" when it can't be read.
func (g *gateway) pinnedTemplate(persona string) string {
	if g.templateDir == "" || !personaName.MatchString(persona) { // persona becomes a file name
		return ""
	}
	t, err := loadProto[ateapi.ActorTemplate](templatePath(g.templateDir, persona))
	if err != nil {
		return ""
	}
	return t.GetMetadata().GetName()
}

// workspaceRows builds the table for owner and their extra workspaces. Versions come from ate-api, read in parallel.
func (g *gateway) workspaceRows(owner *workspace, extras []*workspace, current string) []workspaceRow {
	all := append([]*workspace{owner}, extras...)
	rows := make([]workspaceRow, len(all))
	live := make([]string, len(all))
	ctx, cancel := context.WithTimeout(context.Background(), liveTemplateTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for i, ws := range all {
		rows[i] = workspaceRow{workspaceConfig: ws.workspaceConfig, Name: ws.Name, Ref: ws.Ref.atespace + "/" + ws.Ref.name, Persona: ws.Persona,
			Status: ws.Status, Detail: ws.Detail, Current: ws.Name == current, Open: openLink(ws.Name, current)}
		if ws.Orchestrator == "t3" {
			rows[i].Open = openLink(ws.Name, "-")
		}
		if g.liveTemplate == nil || (ws.Status != statusReady && ws.Status != statusUpdating) { // no actor to read yet
			continue
		}
		wg.Add(1)
		go func(i int, ref actorRef) {
			defer wg.Done()
			name, err := g.liveTemplate(ctx, ref)
			if err != nil {
				slog.Warn("workspace template", "ref", ref.atespace+"/"+ref.name, "err", err)
				return
			}
			live[i] = name
		}(i, ws.Ref)
	}
	wg.Wait()
	pinned := map[string]string{}
	for i := range rows {
		if live[i] == "" {
			continue
		}
		rows[i].Version, rows[i].Template = templateVersion(live[i]), live[i]
		// The running template's persona, not the record's: `scripts/workspace.py migrate --assign` moves an actor to
		// another persona without touching the record (as EgressPolicy, provision.go).
		if m := personaOf.FindStringSubmatch(sourceTemplate(live[i])); m != nil {
			rows[i].Persona = m[1]
		}
		p, seen := pinned[rows[i].Persona]
		if !seen {
			p = g.pinnedTemplate(rows[i].Persona)
			pinned[rows[i].Persona] = p
		}
		if p != "" {
			p = rows[i].prefix() + p
		}
		rows[i].Latest = p
		// Any difference, as `workspace-gateway migrate`: template numbers are not ordered (they carry a
		// checksum, changelog.go), and the files are what the workspace should run.
		rows[i].Update = p != "" && p != live[i]
	}
	return rows
}

// switchView is the switch page: what it opens, and the form that does it.
type switchView struct {
	workspaceConfig
	Nav                  template.HTML
	Name, Label, Persona string
	Action               string // /quark8s/pair for the main workspace, /quark8s/workspaces/open for an extra one
	Switches             bool   // the user has more than one workspace: opening this one moves the browser off another
}

var switchPage = template.Must(template.New("s").Parse(pageHead + `<title>Open {{.Label}} · quark8s</title>{{.Nav}}
<div style="max-width:640px;margin:0 auto">
<h1>Open {{if .Name}}<span class="mono" style="font-size:inherit">{{.Name}}</span>{{else}}your main workspace{{end}}</h1>
<div class="box">
{{if .Switches}}<p>This browser shows one workspace at a time. Opening <b>{{.Label}}</b> switches every quark8s tab in
this browser to it; tabs showing another workspace reconnect to this one.</p>
<p class="muted small">To use two side by side, open the other one in another browser profile.</p>
{{else}}<p>Open your workspace in this browser.</p>{{end}}
<form method="post" action="{{.Action}}">{{if .Name}}<input type="hidden" name="name" value="{{.Name}}">{{end}}
<button class="btn primary">Open {{.UIName}} · {{.Label}}</button></form>
</div>
<p class="muted"><a href="` + settingsPath + `#workspace">Back to settings</a></p></div>` + pageEnd))

// switchWorkspace is GET switchPath: the page between Open ↗ and the switch. It changes nothing itself.
func (g *gateway) switchWorkspace(w http.ResponseWriter, r *http.Request, email string) {
	ctx := r.Context()
	owner, err := g.reg.Lookup(ctx, email)
	if err != nil || owner == nil || owner.Status != statusReady {
		g.render(w, email, owner, lookupMsg(err, "Your workspace is not ready yet."))
		return
	}
	name := r.URL.Query().Get("name")
	ref := owner.Ref
	v := switchView{workspaceConfig: owner.workspaceConfig, Label: "Main", Persona: owner.Persona, Action: "/quark8s/pair",
		Switches: g.mayUseExtraWorkspaces(r) && len(owner.Extras) > 0}
	if name != "" {
		// An extra workspace opens only for its owner (the lookup is under their id) while they may use extra
		// workspaces (readyExtra): the same rule the proxy applies, so the page never offers what the switch would refuse.
		x, err := g.extraToOpen(ctx, owner, name, r)
		if err != nil || x == nil {
			g.render(w, email, owner, lookupMsg(err, "That workspace is not ready."))
			return
		}
		ref, v = x.Ref, switchView{workspaceConfig: x.workspaceConfig, Name: x.Name, Label: x.Name, Persona: x.Persona, Action: "/quark8s/workspaces/open", Switches: true}
	}
	current := ""
	if g.mayUseExtraWorkspaces(r) { // as onboard: the cookie only counts for those who may use extra workspaces
		current = currentExtra(r)
	}
	if name == current && v.Orchestrator != "t3" { // T3 still needs a token in a fresh browser: nothing to switch
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if ok, wk := g.awake(ctx, ref); !ok {
		notReady(w, r, wk)
		return
	}
	v.Nav = navBar(dashboardPath, g.admin != nil && g.isAdmin(r), false)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := switchPage.Execute(w, v); err != nil {
		slog.Error("switch page", "err", err)
	}
}

// extraToOpen is owner's ready extra workspace name, or nil when the request may not open it: no extra workspaces
// for this user (mayUseExtraWorkspaces), a name
// that can't be a workspace, or one that isn't theirs or isn't ready.
func (g *gateway) extraToOpen(ctx context.Context, owner *workspace, name string, r *http.Request) (*workspace, error) {
	if !g.mayUseExtraWorkspaces(r) || !validWorkspaceName(name) {
		return nil, nil
	}
	x, err := g.reg.Extra(ctx, owner, name)
	if err != nil || x == nil || x.Status != statusReady {
		return nil, err
	}
	return x, nil
}

// wakeFirst sends an Open POST for a workspace that isn't running back to the switch page, which wakes it, instead
// of holding the request for the resume (see the top of this file). It reports whether it did.
func (g *gateway) wakeFirst(w http.ResponseWriter, r *http.Request, ref actorRef, name string) bool {
	if ok, _ := g.awake(r.Context(), ref); ok {
		return false
	}
	http.Redirect(w, r, openLink(name, "-"), http.StatusSeeOther) // "-": never current, so always the switch page
	return true
}
