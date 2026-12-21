package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestBuildGitHubAppManifest(t *testing.T) {
	raw, err := buildGitHubAppManifest("my-quark8s", []string{"https://t4.example.com", "http://localhost:8080"}, "localhost:8080", true)
	if err != nil {
		t.Fatalf("buildGitHubAppManifest: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	if m["redirect_url"] != "http://localhost:8080/quark8s/admin/github/callback" {
		t.Errorf("redirect_url = %v", m["redirect_url"])
	}
	if m["setup_url"] != "http://localhost:8080/quark8s/settings" {
		t.Errorf("setup_url = %v", m["setup_url"])
	}
	cbs, _ := m["callback_urls"].([]any)
	if len(cbs) != 2 || cbs[0] != "https://t4.example.com/github/callback" || cbs[1] != "http://localhost:8080/github/callback" {
		t.Errorf("callback_urls = %v", cbs)
	}
	perms, _ := m["default_permissions"].(map[string]any)
	if perms["contents"] != "write" || perms["pull_requests"] != "write" || perms["workflows"] != "write" || perms["actions"] != "read" {
		t.Errorf("unexpected permissions: %v", perms)
	}
	if _, hasAdmin := perms["administration"]; hasAdmin {
		t.Errorf("must not request administration permission")
	}
	if m["public"] != true {
		t.Errorf("public = %v, want true when requested", m["public"])
	}

	// The admin form leaves "Public app" unchecked, so the default app is private to its owner.
	raw, err = buildGitHubAppManifest("my-quark8s", []string{"https://t4.example.com"}, "t4.example.com", false)
	if err != nil {
		t.Fatalf("buildGitHubAppManifest private: %v", err)
	}
	m = nil
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	if m["public"] != false {
		t.Errorf("public = %v, want false", m["public"])
	}
}

func TestGitHubAdminSetupFlowAndHotReload(t *testing.T) {
	ghAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/app-manifests/goodcode123/conversions" {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":42,"slug":"my-quark8s","client_id":"Iv23liABC","client_secret":"sec_xyz","pem":"PRIVATE-KEY-IGNORED"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(ghAPI.Close)

	appStore := &staticGitHubAppStore{} // starts unconfigured
	gh := newDynamicGitHubConnect(appStore, []string{"https://t4.example.com"}, &fakeStore{})
	gh.apiURL = ghAPI.URL
	gh.webURL = "https://github.com"

	reg := newMemRegistry(map[string]string{"admin@x.com": "admin", "user@x.com": "alice"})
	g := newGateway("X-Forwarded-Email", reg, &fakeProv{}, 8080, &routerDialer{})
	g.admin = &adminSource{now: time.Now}
	g.admins = parseAdminGroups("quark8s_admins")
	g.github = gh

	req := func(method, target, email, groups string, form url.Values) *httptest.ResponseRecorder {
		var body *strings.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		} else {
			body = strings.NewReader("")
		}
		r := httptest.NewRequest(method, target, body)
		r.Host = "t4.example.com"
		r.Header.Set("X-Forwarded-Email", email)
		if groups != "" {
			r.Header.Set("X-Forwarded-Groups", groups)
		}
		if method == http.MethodPost {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Origin", "https://t4.example.com")
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w
	}

	// Non-admin is refused.
	if w := req(http.MethodGet, githubAdminPath, "user@x.com", "quark8s_users", nil); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin GET = %d, want 403", w.Code)
	}

	// Admin GET renders the explanatory drawer and GitHub Docs links.
	if w := req(http.MethodGet, githubAdminPath, "admin@x.com", "quark8s_admins", nil); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), "<summary>Why configure a GitHub App?</summary>") ||
		!strings.Contains(w.Body.String(), "https://docs.github.com/en/apps/oauth-apps/building-oauth-apps/differences-between-github-apps-and-oauth-apps") {
		t.Fatalf("admin GET missing drawer or docs link: %d %s", w.Code, w.Body.String())
	}
	// Private by default: the "Public app" checkbox starts unchecked.
	if w := req(http.MethodGet, githubAdminPath, "admin@x.com", "quark8s_admins", nil); !strings.Contains(w.Body.String(), `<input type="checkbox" name="public" value="1">`) {
		t.Fatalf("admin GET: Public app checkbox should start unchecked: %s", w.Body.String())
	}

	// Before setup, /quark8s/github/connect returns 503 cleanly.
	if w := req(http.MethodGet, githubPath, "user@x.com", "quark8s_users", nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured connect = %d, want 503", w.Code)
	}

	// Admin starts manifest creation for an org.
	w := req(http.MethodPost, githubAppCreatePath, "admin@x.com", "quark8s_admins", url.Values{
		"name":   {"my-quark8s"},
		"org":    {"acme-org"},
		"public": {"1"},
	})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "https://github.com/organizations/acme-org/settings/apps/new?state=") {
		t.Fatalf("manifest create: %d %s", w.Code, w.Body.String())
	}

	// Extract state from the rendered form action and simulate GitHub's callback.
	key, _ := appStore.ManifestStateKey(context.Background())
	state := signManifestState(key, "admin@x.com", gh.now())
	w = req(http.MethodGet, githubAppCallbackPath+"?code=goodcode123&state="+url.QueryEscape(state), "admin@x.com", "quark8s_admins", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "QUARK8S_GITHUB_APP_CLIENT_SECRET=sec_xyz") {
		t.Fatalf("manifest callback: %d %s", w.Code, w.Body.String())
	}
	if appStore.cfg == nil || appStore.cfg.ClientID != "Iv23liABC" || appStore.cfg.Slug != "my-quark8s" {
		t.Fatalf("saved app = %+v", appStore.cfg)
	}

	// Hot reload: user /quark8s/github/connect immediately redirects with the new client_id.
	w = req(http.MethodGet, githubPath, "user@x.com", "quark8s_users", nil)
	if w.Code != http.StatusFound || !strings.Contains(w.Header().Get("Location"), "client_id=Iv23liABC") {
		t.Fatalf("post-setup connect: %d %s", w.Code, w.Header().Get("Location"))
	}

	// Manual update rotates the secret.
	w = req(http.MethodPost, githubAppManualPath, "admin@x.com", "quark8s_admins", url.Values{
		"slug":          {"my-quark8s"},
		"client_id":     {"Iv23liABC"},
		"client_secret": {"sec_rotated"},
	})
	if w.Code != http.StatusSeeOther || appStore.cfg.ClientSecret != "sec_rotated" {
		t.Fatalf("manual save: %d %+v", w.Code, appStore.cfg)
	}

	// Delete clears the in-app config.
	w = req(http.MethodPost, githubAppDeletePath, "admin@x.com", "quark8s_admins", url.Values{})
	if w.Code != http.StatusSeeOther || appStore.cfg != nil {
		t.Fatalf("delete: %d %+v", w.Code, appStore.cfg)
	}
}
