package main

// Personas and admins. A persona is an ActorTemplate (template-<persona>.yaml, protojson as YAML, in
// WORKSPACE_TEMPLATE_DIR, which the chart renders from files/workspaces/template.yaml) that a new workspace is provisioned from. The persona is
// stored with the workspace when the workspace is claimed. A user gets their team's persona (PERSONA_GROUPS, by
// SSO group), else DEFAULT_PERSONA; only an admin may pick another. Changing the persona of an existing workspace is
// a template migration (`scripts/workspace.py migrate --assign`), not something create does. BEDROCK_GROUPS grants Bedrock separately.

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

const defaultPersona = "base"

// personaName is a template file name part, so it must not be able to leave the template directory.
var personaName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

type personaSet struct {
	names []string // sorted
	def   string
}

func (p *personaSet) has(name string) bool {
	for _, n := range p.names {
		if n == name {
			return true
		}
	}
	return false
}

// allowsPrimary keeps the cloud tooling opt-in through the extra-workspace form.
func (p *personaSet) allowsPrimary(name string) bool {
	return name != "sre" && p.has(name)
}

func (p *personaSet) primaryNames() []string {
	var names []string
	for _, name := range p.names {
		if p.allowsPrimary(name) {
			names = append(names, name)
		}
	}
	return names
}

func templatePath(dir, persona string) string {
	return filepath.Join(dir, "template-"+persona+".yaml")
}

// loadPersonas lists the template-<persona>.yaml files in dir; def must be one of them.
func loadPersonas(dir, def string) (*personaSet, error) {
	files, err := filepath.Glob(templatePath(dir, "*"))
	if err != nil {
		return nil, err
	}
	p := &personaSet{def: def}
	for _, f := range files {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "template-"), ".yaml")
		if personaName.MatchString(name) {
			p.names = append(p.names, name)

		}
	}
	sort.Strings(p.names)
	if def == "sre" {
		return nil, fmt.Errorf("the %q persona is for extra workspaces", def)
	}
	if !p.has(def) {
		return nil, fmt.Errorf("default persona %q has no %s", def, templatePath(dir, def))
	}
	return p, nil
}

// defaultAdminGroups is ADMIN_GROUPS when it is unset.
const defaultAdminGroups = "quark8s_admins"

// adminGroups is the set of SSO groups (ADMIN_GROUPS, a comma list) whose members are quark8s admins: they open the
// admin pages (/quark8s/admin and its Groups page) and the advanced settings (Quark app pairing,
// extra workspaces) and may choose a primary persona. NetworkPolicy restricts ingress to oauth2-proxy, which strips client copies
// of X-Forwarded-Groups before forwarding the authenticated user's groups.
type adminGroups map[string]bool

func parseAdminGroups(list string) adminGroups {
	a := adminGroups{}
	for _, g := range strings.Split(list, ",") {
		if g = strings.TrimSpace(g); g != "" {
			a[g] = true
		}
	}
	return a
}

// member reports whether any group in the header values is an admin group. Names match exactly. No header, no match,
// or no admin groups configured: not an admin.
func (a adminGroups) member(groupHeaders []string) bool {
	for _, g := range strings.Split(groupList(groupHeaders), ",") {
		if a[g] {
			return true
		}
	}
	return false
}

// defaultMultiWorkspaceGroups is MULTI_WORKSPACE_GROUPS when it is unset. It is a placeholder: nobody is in it yet.
// It marks where non-admins get more than one workspace once that is decided (AGENTS.md).
const defaultMultiWorkspaceGroups = "quark8s_multi_workspaces"

// extraWorkspaceAccess is who may list, open, update and delete their extra workspaces (extra.go), by SSO group.
// Creating one is not covered: that form is on the advanced settings page, which stays admins only (AGENTS.md).
type extraWorkspaceAccess struct {
	admins adminGroups // ADMIN_GROUPS
	multi  adminGroups // MULTI_WORKSPACE_GROUPS
}

// allows is the policy, failing closed (no groups header: no extra workspaces). Losing the group closes the extra
// workspaces a user already has; their records stay and come back with the group.
func (a extraWorkspaceAccess) allows(groupHeaders []string) bool {
	switch {
	case a.admins.member(groupHeaders): // extra workspaces began as admins' way to test each persona
		return true
	case a.multi.member(groupHeaders): // the multi-workspace group (placeholder, see defaultMultiWorkspaceGroups)
		return true
	default:
		return false
	}
}

// teams maps SSO groups to personas, from PERSONA_GROUPS "group=persona,group=persona": the first pair whose group
// the user is in wins. Groups come from oauth2-proxy's X-Forwarded-Groups, which, like the email
// header, only oauth2-proxy can set (NetworkPolicy; oauth2-proxy strips client copies).
type teams []struct{ group, persona string }

func parseTeams(list string, ps *personaSet) (teams, error) {
	var t teams
	for _, pair := range strings.Split(list, ",") {
		if pair = strings.TrimSpace(pair); pair == "" {
			continue
		}
		g, p, ok := strings.Cut(pair, "=")
		if g, p = strings.TrimSpace(g), strings.TrimSpace(p); !ok || g == "" || !ps.allowsPrimary(p) {
			return nil, fmt.Errorf("PERSONA_GROUPS: %q is not group=<primary persona>", pair)
		}
		t = append(t, struct{ group, persona string }{g, p})
	}
	return t, nil
}

// pick is the persona for a user in groups (header values, each a comma list), else def.
func (t teams) pick(headers []string, def string) string {
	in := map[string]bool{}
	for _, h := range headers {
		for _, g := range strings.Split(h, ",") {
			in[strings.TrimSpace(g)] = true
		}
	}
	for _, m := range t {
		if in[m.group] {
			return m.persona
		}
	}
	return def
}

// rules is the PERSONA_GROUPS pairs in order, for the advanced page.
func (t teams) rules() []personaRule {
	out := make([]personaRule, len(t))
	for i, m := range t {
		out[i] = personaRule{m.group, m.persona}
	}
	return out
}

func envDefaultPersona() string {
	if v := os.Getenv("DEFAULT_PERSONA"); v != "" {
		return v
	}
	return defaultPersona
}

// groupList is the groups in the header values (each a comma list), sorted, deduplicated and comma-joined.
func groupList(headers []string) string {
	var gs []string
	for _, h := range headers {
		for _, g := range strings.Split(h, ",") {
			if g = strings.TrimSpace(g); g != "" && !slices.Contains(gs, g) {
				gs = append(gs, g)
			}
		}
	}
	sort.Strings(gs)
	return strings.Join(gs, ",")
}

// recordsGroup says whether quark8s stores that someone is in an SSO group: one its settings name, or one called quark8s_*.
// A person's other groups are none of its business. The Groups page shows the stored ones, and SSH's checks between browser
// visits (ssh_policy.go) use them, so a group that isn't stored can't be switched either.
func (g *gateway) recordsGroup(group string) bool {
	for _, named := range []adminGroups{
		g.signIn,        // who may sign in
		g.admins,        // who is an admin
		g.multi,         // who may use extra workspaces
		g.bedrockGroups, // who may use Bedrock
	} {
		if named[group] {
			return true
		}
	}
	return len(g.teams.teamGroups(group)) > 0 || strings.HasPrefix(group, "quark8s_")
}

// storedGroups is the request's SSO groups that quark8s records, comma-joined.
func (g *gateway) storedGroups(r *http.Request) string {
	var out []string
	for _, group := range strings.Split(groupList(r.Header.Values(g.groupsHeader)), ",") {
		if group != "" && g.recordsGroup(group) {
			out = append(out, group)
		}
	}
	return strings.Join(out, ",")
}

// teamGroups is the groups of list (a groupList) that PERSONA_GROUPS maps to a persona.
func (t teams) teamGroups(list string) []string {
	var out []string
	for _, g := range strings.Split(list, ",") {
		if slices.ContainsFunc(t, func(m struct{ group, persona string }) bool { return m.group == g }) {
			out = append(out, g)
		}
	}
	return out
}
