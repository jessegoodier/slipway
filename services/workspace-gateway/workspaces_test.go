package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

const testAdmins, testUsers = "everyone," + defaultAdminGroups, "quark8s_users"

// settingsGet is a GET as email in groups, with the notice acknowledged and any cookies.
func settingsGet(g http.Handler, path, email, groups string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Host = "t4.example"
	r.Header.Set("X-Forwarded-Email", email)
	r.Header.Set("X-Forwarded-Groups", groups)
	r.AddCookie(&http.Cookie{Name: noticeCookie, Value: noticeVersion})
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

// workspacesFixture: jane (main on base) with a ready extra kc-eng and a creating extra wip; joe has only a main one.
func workspacesFixture(t *testing.T) (*gateway, *memRegistry) {
	t.Helper()
	reg := newMemRegistry(map[string]string{"jane@example.org": "jane", "joe@example.org": "joe"})
	reg.ws["jane@example.org"].Persona, reg.ws["joe@example.org"].Persona = "base", "base"
	g := newGateway("X-Forwarded-Email", reg, &fakeProv{}, 8080, &routerDialer{})
	owner, _ := reg.Lookup(context.Background(), "jane@example.org")
	for _, name := range []string{"kc-eng", "wip"} {
		if _, err := reg.ClaimExtra(context.Background(), owner, name, "engineering", workspaceConfig{Orchestrator: "quark"}); err != nil {
			t.Fatal(err)
		}
	}
	_ = reg.SetExtraStatus(context.Background(), "jane", "kc-eng", statusReady, "")
	return g, reg
}

func TestWorkspacesTable(t *testing.T) {
	g, _ := workspacesFixture(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "template-base.yaml"), []byte("metadata:\n  name: workspace-base-v31000001\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g.templateDir = dir
	g.liveTemplate = func(_ context.Context, ref actorRef) (string, error) {
		switch ref.name {
		case actorName:
			return "workspace-base-v25", nil // base pins v26 now: update available
		case "kc-eng":
			return "workspace-engineering-v3", nil // no template file here: nothing to compare
		}
		return "", errors.New("unexpected actor " + ref.name)
	}

	t.Run("one workspace", func(t *testing.T) {
		b := settingsGet(g, settingsPath, "joe@example.org", testUsers).Body.String()
		for _, want := range []string{"Your workspace<", "<b class=\"nw\">Main</b>", "acme-u-joe/workspace", `<span class="mono">v25</span><br><a class="small" href="/quark8s/dashboard/update">update available</a>`,
			`href="/" target="_blank" rel="noopener"`} {
			if !strings.Contains(b, want) {
				t.Errorf("lacks %q: %s", want, b)
			}
		}
		for _, bad := range []string{"Your workspaces", "Workspaces<", "Delete</button>", `http-equiv="refresh"`} {
			if strings.Contains(b, bad) {
				t.Errorf("has %q", bad)
			}
		}
	})

	t.Run("non-admin owner of extras sees only main", func(t *testing.T) {
		b := settingsGet(g, settingsPath, "jane@example.org", testUsers, &http.Cookie{Name: extraCookie, Value: "kc-eng"}).Body.String()
		if strings.Contains(b, "kc-eng") || strings.Contains(b, "Your workspaces") || !strings.Contains(b, `href="/" target="_blank"`) {
			t.Errorf("non-admin: %s", b)
		}
	})

	t.Run("admin with extras", func(t *testing.T) {
		b := settingsGet(g, settingsPath, "jane@example.org", testAdmins).Body.String()
		for _, want := range []string{
			"Your workspaces<", `<span class="step">1</span>Workspaces<`, // heading and nav
			`href="/" target="_blank"`, `href="` + switchPath + `?name=kc-eng" target="_blank"`,
			`<span class="mono">v3</span></td>`, `<span class="pill creating">Creating</span>`,
			`<input type="hidden" name="name" value="kc-eng">`, `<input type="hidden" name="name" value="wip">`, // Delete, extras only
			`http-equiv="refresh"`, // wip is being created
			`href="/quark8s/settings/advanced#new-workspace">New workspace`,
		} {
			if !strings.Contains(b, want) {
				t.Errorf("lacks %q: %s", want, b)
			}
		}
		if strings.Contains(b, "?name=wip") || strings.Count(b, "Delete</button>") != 2 || !strings.Contains(b, `<b class="nw">Main</b><span class="tag nw">this browser</span>`) {
			t.Errorf("wip openable, Delete not on the two extras, or Main not marked current: %s", b)
		}
		// Switched to kc-eng: its Open goes straight in, Main's goes through the switch page.
		b = settingsGet(g, settingsPath, "jane@example.org", testAdmins, &http.Cookie{Name: extraCookie, Value: "kc-eng"}).Body.String()
		if !strings.Contains(b, `<b class="nw">kc-eng</b><span class="tag nw">this browser</span>`) || !strings.Contains(b, `href="/" target="_blank" rel="noopener" aria-label="Open kc-eng`) ||
			!strings.Contains(b, `href="`+switchPath+`" target="_blank" rel="noopener" aria-label="Open Main`) {
			t.Errorf("switched: %s", b)
		}
	})

	t.Run("version unknown", func(t *testing.T) {
		g.liveTemplate = func(context.Context, actorRef) (string, error) { return "", errors.New("ate-api down") }
		if b := settingsGet(g, settingsPath, "joe@example.org", testUsers).Body.String(); !strings.Contains(b, `<span class="mono">-</span>`) || strings.Contains(b, "update available") {
			t.Errorf("ate-api down: %s", b)
		}
	})
}

// The switch page changes nothing on GET; it offers only the user's own ready workspaces, and only extras to admins.
func TestSwitchPage(t *testing.T) {
	g, reg := workspacesFixture(t)
	noSideEffects := func(t *testing.T, w *httptest.ResponseRecorder) {
		t.Helper()
		if c := w.Header().Get("Set-Cookie"); c != "" {
			t.Errorf("GET set a cookie: %s", c)
		}
		if len(reg.logs) != 0 {
			t.Errorf("GET logged an open: %+v", reg.logs)
		}
	}

	// Main, from a browser switched to kc-eng (on main already, there is nothing to switch).
	atKC := &http.Cookie{Name: extraCookie, Value: "kc-eng"}
	w := settingsGet(g, switchPath, "jane@example.org", testAdmins, atKC)
	noSideEffects(t, w)
	if b := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(b, `<form method="post" action="/quark8s/pair">`) ||
		!strings.Contains(b, "switches every quark8s tab") || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("main: %d %s", w.Code, b)
	}
	w = settingsGet(g, switchPath+"?name=kc-eng", "jane@example.org", testAdmins)
	noSideEffects(t, w)
	if b := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(b, `action="/quark8s/workspaces/open"><input type="hidden" name="name" value="kc-eng">`) {
		t.Errorf("kc-eng: %d %s", w.Code, b)
	}
	// A single-workspace user is always on their main workspace: nothing to switch.
	if w := settingsGet(g, switchPath, "joe@example.org", testUsers); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Errorf("single workspace: %d %v", w.Code, w.Header())
	}

	// Already there: straight in (kc-eng from its own cookie; main without one).
	for name, w := range map[string]*httptest.ResponseRecorder{
		"main":   settingsGet(g, switchPath, "jane@example.org", testAdmins),
		"kc-eng": settingsGet(g, switchPath+"?name=kc-eng", "jane@example.org", testAdmins, &http.Cookie{Name: extraCookie, Value: "kc-eng"}),
	} {
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
			t.Errorf("%s, already there: %d %v", name, w.Code, w.Header())
		}
	}

	// Refused: the page renders settings with an error and no switch form.
	for name, w := range map[string]*httptest.ResponseRecorder{
		"non-admin":    settingsGet(g, switchPath+"?name=kc-eng", "jane@example.org", testUsers),
		"another's":    settingsGet(g, switchPath+"?name=kc-eng", "joe@example.org", testAdmins),
		"not ready":    settingsGet(g, switchPath+"?name=wip", "jane@example.org", testAdmins),
		"invalid name": settingsGet(g, switchPath+"?name=..%2Fx", "jane@example.org", testAdmins),
		"unknown":      settingsGet(g, switchPath+"?name=nope", "jane@example.org", testAdmins),
		"no workspace": settingsGet(g, switchPath, "nobody@example.org", testAdmins),
		"main not ready": func() *httptest.ResponseRecorder {
			reg.ws["joe@example.org"].Status = statusCreating
			return settingsGet(g, switchPath, "joe@example.org", testUsers)
		}(),
	} {
		b := w.Body.String()
		if !strings.Contains(b, `class="flash err"`) || strings.Contains(b, `action="/quark8s/workspaces/open"><input`) || strings.Contains(b, `<form method="post" action="/quark8s/pair">`) {
			t.Errorf("%s: %d %s", name, w.Code, b)
		}
		noSideEffects(t, w)
	}
	if w := onboardReq(g, http.MethodPost, switchPath, "jane@example.org", "https://t4.example"); w.Code == http.StatusOK {
		t.Errorf("POST to the switch page: %d", w.Code)
	}
}

// A suspended workspace is woken by the switch page, not by the Open POST, which would outlast the edge's timeout.
func TestSwitchPageWakesFirst(t *testing.T) {
	g, reg := workspacesFixture(t)
	f := newFakeWaker(ateapi.ActorState_ACTOR_STATE_SUSPENDED)
	f.release = make(chan struct{})
	g.waker = f
	page := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-Forwarded-Email", "jane@example.org")
		r.Header.Set("X-Forwarded-Groups", testAdmins)
		r.Header.Set("Sec-Fetch-Mode", "navigate")
		r.AddCookie(&http.Cookie{Name: noticeCookie, Value: noticeVersion})
		if path == switchPath { // main, from a browser showing kc-eng (else there is nothing to switch)
			r.AddCookie(&http.Cookie{Name: extraCookie, Value: "kc-eng"})
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w
	}
	post := func(path, name string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(url.Values{"name": {name}}.Encode()))
		r.Host = "t4.example"
		r.Header.Set("X-Forwarded-Email", "jane@example.org")
		r.Header.Set("X-Forwarded-Groups", testAdmins)
		r.Header.Set("Origin", "https://t4.example")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w
	}
	for _, path := range []string{switchPath, switchPath + "?name=kc-eng"} {
		w := page(path)
		if b := w.Body.String(); w.Code != http.StatusServiceUnavailable || !strings.Contains(b, "Waking up your workspace") ||
			!strings.Contains(b, `http-equiv="refresh"`) || strings.Contains(b, `<button class="btn primary">Open`) {
			t.Errorf("%s while suspended: %d %s", path, w.Code, b)
		}
	}
	// The switch page must start a resume; awake() runs it in a goroutine, so wait for it.
	waitFor(t, func() bool { _, resumes := f.counts(); return resumes > 0 })
	for path, name := range map[string]string{"/quark8s/pair": "", "/quark8s/workspaces/open": "kc-eng"} {
		w := post(path, name)
		if want := openLink(name, "-"); w.Code != http.StatusSeeOther || w.Header().Get("Location") != want {
			t.Errorf("POST %s while suspended: %d %v, want a redirect to %s", path, w.Code, w.Header(), want)
		}
	}
	if len(reg.logs) != 0 {
		t.Errorf("opened a suspended workspace: %+v", reg.logs)
	}
	close(f.release)
	<-f.done
	<-f.done
	if w := page(switchPath + "?name=kc-eng"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `<button class="btn primary">Open Quark · kc-eng</button>`) {
		t.Errorf("after the resume: %d %s", w.Code, w.Body)
	}
	if w := post("/quark8s/workspaces/open", "kc-eng"); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Errorf("open after the resume: %d %v", w.Code, w.Header())
	}
}
