package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
)

const testOpenRouterKey = "sk-or-v1-synthetic0123456789abcdef"

var openrouterHosts = []string{"openrouter.ai", "eu.openrouter.ai", "us.openrouter.ai"}

func TestOpenRouterEgressPolicyRules(t *testing.T) {
	p := &ateProvisioner{egressFile: testTemplates + "/egress-policy.yaml"}
	ref := actorRef{"acme-u-jane", "workspace"}
	without, err := p.egressPolicy(ref, "base", egressOptions{})
	if err != nil {
		t.Fatal(err)
	}
	with, err := p.egressPolicy(ref, "base", egressOptions{OpenRouterAPIKey: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(with.Rules) != len(without.Rules)+1 {
		t.Fatalf("rules: without=%d with=%d", len(without.Rules), len(with.Rules))
	}
	r := with.Rules[len(with.Rules)-1].GetHttps()
	if r == nil || !slices.Equal(r.Hostnames, openrouterHosts) {
		t.Fatalf("unexpected openrouter rule: %+v", with.Rules[len(with.Rules)-1])
	}
	hdrs := r.GetEffects().GetReplaceHeaders()
	if len(hdrs) != 1 || hdrs[0].Header != "Authorization" || hdrs[0].Prefix != "Bearer " ||
		hdrs[0].CredentialUri != "ate-secret://acme.quark8s.internal/openrouter/api-key" {
		t.Fatalf("unexpected openrouter replaceHeaders: %+v", hdrs)
	}
}

func TestOpenRouterKeySaveAndRemove(t *testing.T) {
	const email = "jane@example.org"
	reg := newMemRegistry(map[string]string{email: "jane"})
	prov := &fakeProv{}
	store := &memAPIKeys{keys: map[string]string{}}
	g := newGateway("X-Forwarded-Email", reg, prov, 8080, &routerDialer{})
	g.openrouter = store

	// Invalid key is rejected without writing store or egress.
	w := workspacePost(g, "/quark8s/openrouter", email, "", url.Values{"key": {"not-an-openrouter-key"}})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "sk-or-") || len(store.keys) != 0 || len(prov.egress) != 0 {
		t.Fatalf("bad key: code=%d store=%v egress=%v", w.Code, store.keys, prov.egress)
	}

	// Valid key saves to store first, then updates egress with OpenRouterAPIKey=true.
	w = workspacePost(g, "/quark8s/openrouter", email, "", url.Values{"key": {testOpenRouterKey}})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Saved.") || store.keys["jane"] != testOpenRouterKey {
		t.Fatalf("save: code=%d store=%v body=%s", w.Code, store.keys, w.Body.String())
	}
	if strings.Contains(w.Body.String(), testOpenRouterKey) {
		t.Fatal("key echoed back")
	}
	if len(prov.egressOpts) != 1 || !prov.egressOpts[0].OpenRouterAPIKey {
		t.Fatalf("egress opts after save: %+v", prov.egressOpts)
	}

	// Remove fails if egress update fails: key is NOT deleted.
	prov.egressErr = errors.New("ate-api down")
	w = workspacePost(g, "/quark8s/openrouter", email, "", url.Values{"remove": {"1"}})
	if !strings.Contains(w.Body.String(), "still in use") || store.keys["jane"] != testOpenRouterKey {
		t.Fatalf("remove egress fail: store=%v body=%s", store.keys, w.Body.String())
	}

	// Remove succeeds when egress succeeds: rules removed first, then key deleted.
	prov.egressErr = nil
	w = workspacePost(g, "/quark8s/openrouter", email, "", url.Values{"remove": {"1"}})
	if !strings.Contains(w.Body.String(), "Removed.") || store.keys["jane"] != "" {
		t.Fatalf("remove: store=%v body=%s", store.keys, w.Body.String())
	}
	if last := prov.egressOpts[len(prov.egressOpts)-1]; last.OpenRouterAPIKey {
		t.Fatalf("egress opts after remove: %+v", last)
	}
}

func TestConsistentNavBar(t *testing.T) {
	const email = "jane@example.org"
	reg := newMemRegistry(map[string]string{email: "jane"})
	g := newGateway("X-Forwarded-Email", reg, &fakeProv{}, 8080, &routerDialer{})
	g.admin = &adminSource{}

	for _, tc := range []struct {
		path    string
		groups  string
		admin   bool
		current string
	}{
		{dashboardPath, "", false, dashboardPath},
		{settingsPath, "", false, settingsPath},
		{dashboardPath, "quark8s_admins", true, dashboardPath},
		{settingsPath, "quark8s_admins", true, settingsPath},
		{advancedPath, "quark8s_admins", true, settingsPath},
	} {
		r := httptest.NewRequest(http.MethodGet, tc.path, nil)
		r.Header.Set("X-Forwarded-Email", email)
		r.Header.Set("X-Forwarded-Groups", tc.groups)
		r.AddCookie(&http.Cookie{Name: noticeCookie, Value: noticeVersion})
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != http.StatusOK {
			t.Fatalf("%s (%q): status %d", tc.path, tc.groups, w.Code)
		}
		if !strings.Contains(body, `<a href="`+tc.current+`" aria-current="page">`) {
			t.Fatalf("%s (%q): missing aria-current on %s", tc.path, tc.groups, tc.current)
		}
		hasAdminLinks := strings.Contains(body, `<a href="`+adminPath+`">Workspaces</a>`) &&
			strings.Contains(body, `<a href="`+resourcesPath+`">Resources</a>`) &&
			strings.Contains(body, `<a href="`+groupsPath+`">Groups</a>`)
		if hasAdminLinks != tc.admin {
			t.Fatalf("%s (%q): admin nav links=%v, want %v", tc.path, tc.groups, hasAdminLinks, tc.admin)
		}
	}

	// Setup page for a new admin user also shows the full consistent nav bar.
	regNew := newMemRegistry(nil)
	gNew := newGateway("X-Forwarded-Email", regNew, &fakeProv{}, 8080, &routerDialer{})
	gNew.admin = &adminSource{}
	r := httptest.NewRequest(http.MethodGet, setupPath, nil)
	r.Header.Set("X-Forwarded-Email", "new@example.org")
	r.Header.Set("X-Forwarded-Groups", "quark8s_admins")
	r.AddCookie(&http.Cookie{Name: noticeCookie, Value: noticeVersion})
	w := httptest.NewRecorder()
	gNew.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), `<a href="`+adminPath+`">Workspaces</a>`) {
		t.Fatalf("setup page for admin missing admin nav links")
	}
}
