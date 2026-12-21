package main

// Admin Groups page under /quark8s/admin/groups: every SSO group seen and the people in it, and every person seen
// (workspace users, and visitors without a workspace) with the groups they were in at
// their last visit, and the SSH switches per group and per person (ssh_policy.go). The data is the admin dashboard's (admin.go, same cache and ADMIN_GROUPS check).

import (
	"html/template"
	"sort"
	"strings"
	"time"
)

type groupsView struct {
	Generated    time.Time
	Problems     []string
	People       []adminUser
	Groups       []groupRow
	SSHMode      sshMode
	SSHAdmins    adminGroups
	recordsGroup func(string) bool // gateway.recordsGroup
	// SSHGroupsOff are the groups whose SSH is off.
	SSHGroupsOff map[string]bool
}

// SSHSwitchable: a switch on a group quark8s doesn't record would silently do nothing.
func (v groupsView) SSHSwitchable(group string) bool { return group != "" && v.recordsGroup(group) }

// SSHDenied is why a person may not use SSH; "" when they may.
func (v groupsView) SSHDenied(u adminUser) string {
	return sshAllowed(v.SSHMode, v.SSHAdmins.member(u.Groups), u.SSHAccess, u.Groups, v.SSHGroupsOff)
}

type groupRow struct {
	Name   string // "": people whose groups were never seen
	Emails []string
}

// groupsOf is everyone in st by email (a workspace user wins over a visitor record of the same email) and every
// group with its members' emails, by name, with the never-seen bucket last.
func groupsOf(st *adminStats) ([]adminUser, []groupRow) {
	var people []adminUser
	seen := map[string]bool{}
	for _, list := range [][]adminUser{st.Users, st.Visitors} {
		for _, u := range list {
			if e := strings.ToLower(u.Email); !seen[e] {
				seen[e] = true
				people = append(people, u)
			}
		}
	}
	sort.Slice(people, func(i, j int) bool { return people[i].Email < people[j].Email })
	by := map[string][]string{}
	for _, p := range people {
		if len(p.Groups) == 0 {
			by[""] = append(by[""], p.Email)
		}
		for _, g := range p.Groups {
			by[g] = append(by[g], p.Email)
		}
	}
	groups := make([]groupRow, 0, len(by))
	for name, emails := range by {
		groups = append(groups, groupRow{name, emails})
	}
	sort.Slice(groups, func(i, j int) bool {
		if (groups[i].Name == "") != (groups[j].Name == "") {
			return groups[j].Name == ""
		}
		return groups[i].Name < groups[j].Name
	})
	return people, groups
}

var groupsPage = template.Must(template.New("groups").Funcs(adminFuncs).Parse(pageHead + `<title>Groups · quark8s admin</title>
<style>` + adminTableCSS + `
.admin{display:grid;gap:24px}.admin section{margin:0}
.tools{display:flex;flex-wrap:wrap;gap:8px;align-items:center}.tools input{max-width:360px}
details.cols{position:relative}details.cols>summary{list-style:none}details.cols>summary::-webkit-details-marker{display:none}
.colmenu{position:absolute;z-index:10;top:calc(100% + 4px);left:0;min-width:12rem;padding:8px 12px;background:var(--bg-subtle);
border:1px solid var(--border);border-radius:6px}
.colmenu label{display:flex;align-items:center;gap:8px;margin:0;padding:4px 0;font-weight:400;cursor:pointer}
.grp{display:inline-block;margin:0 4px 4px 0;padding:0 8px;border:1px solid var(--border);border-radius:999px;font-size:12px;white-space:nowrap}
form.ssh{display:flex;gap:4px}form.ssh select,form.ssh .btn{padding:2px 8px;font-size:12px}
.problems{border-color:rgba(248,81,73,.4);color:#ffdcd7}
</style>` + adminBar(groupsPath) + `
<h1>Groups</h1>
<p class="desc">SSO groups of everyone who has signed in, as of their last visit: {{len .People}} people ·
updated {{stamp .Generated}}. Last login is recorded at most hourly.</p>
<p class="desc">SSH access is <b>{{or .SSHMode "disabled"}}</b> on this quark8s{{if or (not .SSHMode) (eq .SSHMode "disabled")}}, so the SSH
switches have no effect yet{{end}}. It is on for everyone unless switched off here: one group that is off turns it off for
its members, and a person's own switch beats their groups. Turning it off ends open sessions within about a minute.</p>
<div class="admin">
{{if .Problems}}<div class="card problems" role="alert"><b>Some data could not be read:</b>
<ul>{{range .Problems}}<li>{{.}}</li>{{end}}</ul></div>{{end}}
<div class="tools"><input id="q" type="search" placeholder="Search people, groups, status…" aria-label="Search people and groups" autofocus>
<details class="cols"><summary class="btn">Columns</summary><div class="colmenu" id="colmenu"></div></details>
<span class="muted small" id="shown" aria-live="polite"></span></div>

<section class="card"><h2>Groups</h2><div class="scroll">
<table id="groups"><thead><tr><th>Group</th><th class="n">People</th><th>SSH</th><th>Emails</th></tr></thead><tbody>
{{range .Groups}}<tr><td>{{if .Name}}<b>{{.Name}}</b>{{else}}<span class="muted">groups not seen yet</span>{{end}}</td>
<td class="n">{{len .Emails}}</td>
<td>{{if $.SSHSwitchable .Name}}{{$off := index $.SSHGroupsOff .Name}}<form class="ssh" method="post" action="` + sshAccessPath + `"><input type="hidden" name="group" value="{{.Name}}">
<select name="access" aria-label="SSH for {{.Name}}"><option value="on">On</option><option value="off"{{if $off}} selected{{end}}>Off</option></select><button class="btn">Save</button></form>{{else}}-{{end}}</td><td>{{range $i, $e := .Emails}}{{if $i}}, {{end}}{{$e}}{{end}}</td></tr>
{{else}}<tr><td colspan="4" class="muted">Nobody seen yet.</td></tr>{{end}}
</tbody></table></div></section>

<section class="card"><h2>People</h2><div class="scroll">
<table id="people"><thead><tr><th data-col="email">Email</th><th data-col="groups">Groups</th><th data-col="user">User</th>
<th data-col="persona">Persona</th><th data-col="status">Workspace</th><th data-col="ssh">SSH</th><th data-col="updated">Status changed</th>
<th data-col="login">Last login</th><th data-col="active">Last activity</th><th data-col="github">GitHub</th>
<th data-col="extras">Extra workspaces</th><th data-col="groupsseen">Groups seen</th></tr></thead><tbody>
{{range .People}}<tr><td>{{.Email}}</td>
<td>{{range .Groups}}<span class="grp">{{.}}</span>{{else}}<span class="muted">not seen yet</span>{{end}}</td>
<td>{{or .User "-"}}</td><td>{{or .Persona "-"}}</td>
<td>{{if .Status}}<span class="pill {{.Status}}">{{.Status}}</span>{{else}}<span class="muted">none</span>{{end}}</td>
<td>{{if .User}}{{$why := $.SSHDenied .}}<form class="ssh" method="post" action="` + sshAccessPath + `"><input type="hidden" name="user" value="{{.User}}">
<select name="access" aria-label="SSH for {{.Email}}"><option value="">Follow groups</option><option value="on"{{if eq .SSHAccess "on"}} selected{{end}}>On</option><option value="off"{{if eq .SSHAccess "off"}} selected{{end}}>Off</option></select><button class="btn">Save</button></form>
<span class="muted small"{{if $why}} title="{{$why}}"{{end}}>now {{if $why}}off{{else}}on{{end}}</span>{{else}}-{{end}}</td>
<td title="{{stamp .Updated}}">{{if .User}}{{ago .Updated}}{{else}}-{{end}}</td>
<td title="{{stamp .SSOSeen}}">{{ago .SSOSeen}}</td>
<td title="{{stamp .LastActive}}">{{if .User}}{{ago .LastActive}}{{else}}-{{end}}</td>
<td>{{or .GitHubLogin "-"}}</td>
<td>{{range $i, $x := .Extras}}{{if $i}}, {{end}}{{$x}}{{else}}-{{end}}</td>
<td title="{{stamp .GroupsSeen}}">{{if .Groups}}{{ago .GroupsSeen}}{{else}}-{{end}}</td></tr>
{{end}}</tbody></table></div></section>
</div>
<script src="` + groupsPath + `.js" defer></script>` + pageEnd))

// groupsJS is the page's only script (CSP script-src 'self'): one search over both tables, and a column picker for
// People kept in localStorage. It never talks to the server.
const groupsJS = `(() => {
  const q = document.getElementById('q'), shown = document.getElementById('shown');
  const people = document.getElementById('people'), menu = document.getElementById('colmenu');
  const rows = document.querySelectorAll('#people tbody tr, #groups tbody tr');
  q.addEventListener('input', () => {
    const s = q.value.trim().toLowerCase();
    let n = 0;
    for (const r of rows) {
      r.hidden = s !== '' && !r.textContent.toLowerCase().includes(s);
      if (!r.hidden && people.contains(r)) n++;
    }
    shown.textContent = s ? n + ' of ' + people.tBodies[0].rows.length + ' people match' : '';
  });

  const key = 'quark8s.admin.groups.hidden';
  let hidden;
  try { hidden = new Set(JSON.parse(localStorage.getItem(key)) || []); } catch { hidden = new Set(); }
  const heads = [...people.tHead.rows[0].cells];
  const apply = () => heads.forEach((th, i) => {
    for (const row of people.rows) if (row.cells[i]) row.cells[i].hidden = hidden.has(th.dataset.col);
  });
  for (const th of heads) {
    const label = document.createElement('label'), box = document.createElement('input');
    box.type = 'checkbox';
    box.checked = !hidden.has(th.dataset.col);
    box.addEventListener('change', () => {
      if (box.checked) hidden.delete(th.dataset.col); else hidden.add(th.dataset.col);
      localStorage.setItem(key, JSON.stringify([...hidden]));
      apply();
    });
    label.append(box, th.textContent);
    menu.append(label);
  }
  apply();
})();
`
