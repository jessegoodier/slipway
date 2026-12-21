package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Rules as the chart writes them (personaGroups) parse against its templates and give each group the persona we expect.
func TestPersonaGroups(t *testing.T) {
	ps, err := loadPersonas(testTemplates, defaultPersona)
	if err != nil {
		t.Fatal(err)
	}
	tm, err := parseTeams("quark8s_profile_engineering=engineering", ps)
	if err != nil {
		t.Fatal(err)
	}
	for groups, want := range map[string]string{
		"quark8s_profile_bedrock_users":                             "base",
		"quark8s_profile_engineering":                               "engineering",
		"quark8s_profile_engineering,quark8s_profile_bedrock_users": "engineering", // independent of Bedrock
		"quark8s_admins":                                            "base",        // admin rights (ADMIN_GROUPS), not a persona
		"quark8s_admins,quark8s_profile_engineering":                "engineering",
		"quark8s_users":                                             "base",
		"quark8s_claude":                                            "base", // unmapped group falls back to default
	} {
		if got := tm.pick([]string{groups}, ps.def); got != want {
			t.Errorf("groups %s: persona %q, want %q", groups, got, want)
		}
	}
}

// The advanced page lists the persona rules in PERSONA_GROUPS order, then the default.
func TestAdvancedPagePersonaRules(t *testing.T) {
	const email = "jane.doe@example.org"
	g := newGateway("X-Forwarded-Email", newMemRegistry(map[string]string{email: "jane-doe"}), &fakeProv{}, 8080, &routerDialer{})
	g.personas = &personaSet{names: []string{"base", "data", "engineering"}, def: "base"}
	var err error
	if g.teams, err = parseTeams("data_team=data,quark8s_profile_engineering=engineering", g.personas); err != nil {
		t.Fatal(err)
	}
	b := onboardReq(g, http.MethodGet, advancedPath, email, "").Body.String()
	want := []string{`id="personas"`,
		`<td>1</td><td class="mono">data_team</td><td class="nw">data</td>`,
		`<td>2</td><td class="mono">quark8s_profile_engineering</td><td class="nw">engineering</td>`,
		`<td class="muted">else</td><td class="muted">anyone else</td><td class="nw">base</td>`}
	at := 0
	for _, w := range want {
		i := strings.Index(b[at:], w)
		if i < 0 {
			t.Fatalf("advanced page lacks %q (in order) in %s", w, b)
		}
		at += i + len(w)
	}
	if s := onboardReq(g, http.MethodGet, settingsPath, email, "").Body.String(); strings.Contains(s, `id="personas"`) {
		t.Error("settings page shows the persona rules")
	}
}

func TestT3Pairing(t *testing.T) {
	ps, err := loadPersonas(testTemplates, defaultPersona)
	if err != nil {
		t.Fatal(err)
	}
	if ps.has("t3") || ps.has("bedrock-users") {
		t.Fatal(ps.names)
	}
	const email = "jane.doe@example.org"
	reg := newMemRegistry(nil)
	ws, _, err := reg.Claim(t.Context(), email, "base", workspaceConfig{Orchestrator: "t3"})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.SetStatus(t.Context(), ws.User, statusReady, ""); err != nil {
		t.Fatal(err)
	}
	prov := &fakeProv{t3Token: "ABC123TOKEN"}
	g := newGateway("X-Forwarded-Email", reg, prov, 8080, &routerDialer{})
	g.personas = ps

	rec := onboardReq(g, http.MethodPost, "/quark8s/pair", email, "https://t4.example")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("pairBrowser status = %d, want 303", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != "/pair#token=ABC123TOKEN" {
		t.Fatalf("pairBrowser Location = %q, want /pair#token=ABC123TOKEN", got)
	}
	if len(prov.t3Refs) != 1 || prov.t3Refs[0] != (actorRef{atespace: "acme-u-jane-doe", name: actorName}) {
		t.Fatalf("T3Pair called with %v", prov.t3Refs)
	}

	prov.t3Err = fmt.Errorf("workspace endpoint /t3-pair: HTTP 404: %w", errT3PairUnsupported)
	rec = onboardReq(g, http.MethodPost, "/quark8s/pair", email, "https://t4.example")
	if rec.Code != http.StatusOK {
		t.Fatalf("pairBrowser 404 status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "does not support T3 Code pairing") {
		t.Fatalf("pairBrowser 404 body did not explain unsupported image: %s", rec.Body.String())
	}
}

func TestRecordsGroup(t *testing.T) {
	g := &gateway{groupsHeader: "X-Forwarded-Groups", signIn: parseAdminGroups("acme_users"), admins: parseAdminGroups("acme_admins"),
		multi: parseAdminGroups("acme_multi"), bedrockGroups: parseAdminGroups("acme_bedrock"),
		teams: teams{{group: "acme_eng", persona: "engineering"}}}
	for group, want := range map[string]bool{
		"acme_users": true, "acme_admins": true, "acme_multi": true, "acme_bedrock": true, "acme_eng": true, "quark8s_x": true,
		"": false, "hr": false, "acme": false, "ACME_USERS": false, "xquark8s_users": false, "globex_users": false,
	} {
		if got := g.recordsGroup(group); got != want {
			t.Errorf("recordsGroup(%q) = %v, want %v", group, got, want)
		}
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Forwarded-Groups", "hr, acme_eng,acme_admins")
	r.Header.Add("X-Forwarded-Groups", "acme_eng,payroll")
	if got := g.storedGroups(r); got != "acme_admins,acme_eng" {
		t.Errorf("storedGroups %q", got)
	}
	if got := g.storedGroups(httptest.NewRequest("GET", "/", nil)); got != "" {
		t.Errorf("storedGroups without a header %q", got)
	}
}
