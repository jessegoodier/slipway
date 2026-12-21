package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func workspacePost(g http.Handler, path, email, groups string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	r.Host = "t4.example"
	r.Header.Set("Origin", "https://t4.example")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("X-Forwarded-Email", email)
	r.Header.Set("X-Forwarded-Groups", groups)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestSetupChoice(t *testing.T) {
	const email = "new@example.org"
	for _, tc := range []struct {
		groups  string
		bedrock bool
	}{
		{"", false}, {"quark8s_admins", false}, {"br-other", false}, {"eng", false}, {"br", true}, {"eng, br", true},
	} {
		reg := newMemRegistry(nil)
		g := newGateway("X-Forwarded-Email", reg, &fakeProv{}, 8080, &routerDialer{})
		g.bedrockGroups = parseAdminGroups("br")
		g.teams = teams{{"eng", "engineering"}}
		g.personas = &personaSet{names: []string{"base", "engineering", "sre"}, def: "base"}
		b := settingsGet(g, setupPath, email, tc.groups).Body.String()
		if strings.Count(b, `name="orchestrator"`) != 3 || strings.Contains(b, " checked") || strings.Contains(b, "<select") != (tc.groups == "quark8s_admins") || strings.Contains(b, "Amazon Bedrock") != tc.bedrock {
			t.Fatalf("setup for %q: %s", tc.groups, b)
		}
		for _, bad := range [][]string{nil, {""}, {"T3"}, {"other"}, {"quark", "t3"}} {
			workspacePost(g, "/quark8s/create", email, tc.groups, url.Values{"orchestrator": bad})
			if len(reg.ws) != 0 {
				t.Fatalf("claimed with %v", bad)
			}
		}
		w := workspacePost(g, "/quark8s/create", email, tc.groups, url.Values{"orchestrator": {"t3"}, "bedrock": {"true"}})
		if w.Code != 303 {
			t.Fatal(w.Code)
		}
		ws, _ := reg.Lookup(t.Context(), email)
		if ws.Orchestrator != "t3" || ws.Bedrock != tc.bedrock || (ws.Persona == "engineering") != strings.Contains(tc.groups, "eng") {
			t.Fatalf("%q: %+v", tc.groups, ws)
		}
		waitFor(t, func() bool { ws, _ := reg.Lookup(t.Context(), email); return ws.Status == statusReady })
	}
}

func TestSwitchOrchestrator(t *testing.T) {
	const jane = "jane@example.org"
	g, reg, up := dashboardFixture(t)
	form := url.Values{"orchestrator": {"t3"}, "confirm": {"1"}, "to": {"workspace-engineering-v40400001"}, "name": {"kc-eng"}}
	if w := workspacePost(g, orchestratorPath, jane, testUsers, form); w.Code == 303 {
		t.Fatal("unauthorized extra")
	}
	for _, ui := range []string{"", "other", "quark"} {
		form.Set("orchestrator", ui)
		if w := workspacePost(g, orchestratorPath, jane, defaultAdminGroups, form); w.Code == 303 {
			t.Fatal(ui)
		}
	}
	form.Set("orchestrator", "t3")
	if w := workspacePost(g, orchestratorPath, jane, defaultAdminGroups, form); w.Code != 303 {
		t.Fatal(w.Body)
	}
	<-up.done
	owner, _ := reg.Lookup(t.Context(), jane)
	waitFor(t, func() bool {
		x, _ := reg.Extra(t.Context(), owner, "kc-eng")
		return x.Orchestrator == "t3" && x.Status == statusReady
	})
	if owner.Orchestrator == "t3" {
		t.Fatal("changed main")
	}
	g.liveTemplate = func(_ context.Context, _ actorRef) (string, error) { return "t3-workspace-engineering-v40400001", nil }
	form.Set("orchestrator", "paperclip")
	form.Set("to", "t3-workspace-engineering-v40400001")
	if w := workspacePost(g, orchestratorPath, jane, defaultAdminGroups, form); w.Code != 303 {
		t.Fatal(w.Body)
	}
	<-up.done
	waitFor(t, func() bool {
		x, _ := reg.Extra(t.Context(), owner, "kc-eng")
		return x.Orchestrator == "paperclip" && x.Status == statusReady
	})
}

func TestMainSwitchFailureAndRetry(t *testing.T) {
	const email = "joe@example.org"
	g, reg, up := dashboardFixture(t)
	form := url.Values{"orchestrator": {"t3"}, "to": {"workspace-base-v40400001"}}
	if w := workspacePost(g, orchestratorPath, email, testUsers, form); w.Code == http.StatusSeeOther {
		t.Fatal("missing confirmation")
	}
	form.Set("confirm", "1")
	form.Set("to", "workspace-base-v31000001")
	if w := workspacePost(g, orchestratorPath, email, testUsers, form); w.Code == http.StatusSeeOther {
		t.Fatal("stale confirmation")
	}
	form.Set("to", "workspace-base-v40400001")
	for _, fail := range []bool{true, false} {
		up.err = nil
		if fail {
			up.err = context.DeadlineExceeded
		}
		if w := workspacePost(g, orchestratorPath, email, testUsers, form); w.Code != http.StatusSeeOther {
			t.Fatal(w.Body)
		}
		<-up.done
		waitFor(t, func() bool { ws, _ := reg.Lookup(t.Context(), email); return ws.Status == statusReady })
		ws, _ := reg.Lookup(t.Context(), email)
		if (ws.Orchestrator == "t3") == fail || (ws.Detail != "") != fail {
			t.Fatalf("failure=%v: %+v", fail, ws)
		}
	}
}

func TestPaperclipSwitchChoices(t *testing.T) {
	for _, ui := range []string{"", "quark", "t3", "paperclip"} {
		r := workspaceRow{workspaceConfig: workspaceConfig{Orchestrator: ui}}
		seen := map[string]bool{}
		for _, other := range r.Alternatives() {
			if seen[other.Orchestrator] || r.isCurrent(other.Orchestrator) {
				t.Fatal(ui, other)
			}
			seen[other.Orchestrator] = true
		}
		if len(seen) != 2 || seen["paperclip"] != (ui != "paperclip") {
			t.Fatal(ui, seen)
		}
	}
	cfg := workspaceConfig{Orchestrator: "paperclip", Bedrock: true}
	const base = "workspace-engineering-v40400001"
	name := cfg.prefix() + base
	if name != "paperclip-br-"+base || sourceTemplate(name) != base {
		t.Fatal(name)
	}
}

func TestProductAssetsNoDirectoryListing(t *testing.T) {
	g := newGateway("X-Forwarded-Email", newMemRegistry(nil), &fakeProv{}, 8080, &routerDialer{})
	if w := settingsGet(g, "/quark8s/static/", "jane@example.org", ""); w.Code != http.StatusNotFound {
		t.Fatalf("GET /quark8s/static/: want 404, got %d", w.Code)
	}
	if w := settingsGet(g, "/quark8s/static/paperclip.svg", "jane@example.org", ""); w.Code != http.StatusOK {
		t.Fatalf("GET /quark8s/static/paperclip.svg: want 200, got %d", w.Code)
	}
}
