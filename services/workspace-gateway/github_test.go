package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestStateBoundToEmailAndExpiry(t *testing.T) {
	g := newGitHubConnect("cid", "secret", "my-app", []string{"https://t4"}, nil)
	s := g.newState("a@x.com")
	if err := g.checkState("a@x.com", s); err != nil {
		t.Fatalf("own state rejected: %v", err)
	}
	if g.checkState("b@x.com", s) == nil {
		t.Fatal("state accepted for another user (CSRF)")
	}
	flip := func(i int) string { // change one payload character
		c := byte('A')
		if s[i] == 'A' {
			c = 'B'
		}
		return s[:i] + string(c) + s[i+1:]
	}
	for _, bad := range []string{"", ".", "x.y", s + "x", flip(5), flip(20), strings.Replace(s, ".", "", 1)} {
		if g.checkState("a@x.com", bad) == nil {
			t.Errorf("tampered state %q accepted", bad)
		}
	}
	if newGitHubConnect("cid", "other-secret", "my-app", []string{"https://t4"}, nil).checkState("a@x.com", s) == nil {
		t.Fatal("state accepted under a different key")
	}
	g.now = func() time.Time { return time.Now().Add(stateTTL + time.Second) }
	if g.checkState("a@x.com", s) == nil {
		t.Fatal("expired state accepted")
	}
}

type savedToken struct {
	user, login string
	ts          tokenSet
}

type fakeStore struct{ saved []savedToken }

func (f *fakeStore) SaveGitHub(_ context.Context, user string, u ghUser, t tokenSet) error {
	f.saved = append(f.saved, savedToken{user, u.Login, t})
	return nil
}

const (
	onUserAndOrg = `{"installations":[{"id":7,"account":{"login":"acme"}},{"id":8,"account":{"login":"octo"}}]}`
	onOrg        = `{"installations":[{"id":7,"account":{"login":"acme"}}]}`
	onNothing    = `{"installations":[]}`
)

// fakeGitHub serves the token endpoint and the three API calls the callback probe makes. samlBlocked: acme's SSO refuses.
func fakeGitHub(t *testing.T, installations string, samlBlocked bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/oauth/access_token":
			_ = r.ParseForm()
			if r.Form.Get("code") != "good" || r.Form.Get("client_secret") != "secret" || r.Form.Get("redirect_uri") != "https://t4/github/callback" {
				_, _ = w.Write([]byte(`{"error":"bad_verification_code"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"ghu_a","expires_in":28800,"refresh_token":"ghr_b","refresh_token_expires_in":15897600,"token_type":"bearer","scope":""}`))
		case "/user":
			if r.Header.Get("Authorization") != "Bearer ghu_a" {
				w.WriteHeader(401)
				return
			}
			_, _ = w.Write([]byte(`{"login":"octo"}`))
		case "/user/installations":
			_, _ = w.Write([]byte(installations))
		case "/user/installations/8/repositories":
			_, _ = w.Write([]byte(`{"total_count":3,"repositories":[]}`))
		case "/user/installations/7/repositories":
			if samlBlocked {
				w.Header().Set("X-GitHub-SSO", "required; url=https://github.com/orgs/acme/sso?authorization_request=x")
				w.WriteHeader(403)
				_, _ = w.Write([]byte(`{"message":"Resource protected by organization SAML enforcement."}`))
				return
			}
			_, _ = w.Write([]byte(`{"total_count":42,"repositories":[]}`))
		default:
			t.Errorf("unexpected GitHub call %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
}

func githubGateway(t *testing.T, installations string, samlBlocked bool) (*gateway, *fakeStore, *httptest.Server) {
	ghs := fakeGitHub(t, installations, samlBlocked)
	t.Cleanup(ghs.Close)
	st := &fakeStore{}
	gh := newGitHubConnect("cid", "secret", "my-app", []string{"https://t4", "http://localhost:8080"}, st)
	gh.authorizeURL, gh.tokenURL, gh.apiURL = ghs.URL+"/login/oauth/authorize", ghs.URL+"/login/oauth/access_token", ghs.URL
	reg := newMemRegistry(map[string]string{"a@x.com": "alice"})
	g := newGateway("X-Forwarded-Email", reg, &fakeProv{}, 8080, &routerDialer{})
	g.github = gh
	return g, st, ghs
}

func ghGet(g http.Handler, email, target string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, target, nil)
	if email != "" {
		r.Header.Set("X-Forwarded-Email", email)
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestGitHubConnectFlow(t *testing.T) {
	g, st, _ := githubGateway(t, onOrg, false)
	w := ghGet(g, "a@x.com", "/quark8s/github/connect")
	if w.Code != http.StatusFound {
		t.Fatalf("connect: %d", w.Code)
	}
	loc, _ := url.Parse(w.Header().Get("Location"))
	q := loc.Query()
	if q.Get("client_id") != "cid" || q.Get("redirect_uri") != "https://t4/github/callback" || q.Has("scope") || q.Get("state") == "" {
		t.Fatalf("authorize URL %s", loc)
	}
	state := url.QueryEscape(q.Get("state"))

	// Another signed-in user replaying alice's callback (login CSRF) is refused before any exchange.
	if w := ghGet(g, "b@x.com", "/github/callback?code=good&state="+state); w.Code != http.StatusSeeOther || len(st.saved) != 0 {
		t.Fatalf("user without a workspace: %d", w.Code)
	}
	g.reg.(*memRegistry).add("b@x.com", "bob")
	if w := ghGet(g, "b@x.com", "/github/callback?code=good&state="+state); w.Code != http.StatusBadRequest || len(st.saved) != 0 {
		t.Fatalf("cross-user callback: %d, saved %d", w.Code, len(st.saved))
	}

	w = ghGet(g, "a@x.com", "/github/callback?code=good&state="+state)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Signed in as octo") {
		t.Fatalf("callback: %d %s", w.Code, w.Body)
	}
	if len(st.saved) != 1 || st.saved[0].user != "alice" || st.saved[0].ts.Access != "ghu_a" || st.saved[0].ts.Refresh != "ghr_b" ||
		time.Until(st.saved[0].ts.AccessExp) < 7*time.Hour {
		t.Fatalf("saved %+v", st.saved)
	}
	if strings.Contains(w.Body.String(), "ghu_") || strings.Contains(w.Body.String(), "ghr_") {
		t.Fatal("token on the page")
	}
	if w := ghGet(g, "a@x.com", "/github/callback?code=bad&state="+state); w.Code != http.StatusBadGateway {
		t.Fatalf("bad code: %d", w.Code)
	}
	if w := ghGet(g, "a@x.com", "/github/callback?error=access_denied&state="+state); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "access_denied") {
		t.Fatalf("declined: %d %s", w.Code, w.Body)
	}
	if w := ghGet(g, "", "/quark8s/github/connect"); w.Code != http.StatusUnauthorized {
		t.Fatalf("no identity: %d", w.Code)
	}
}

// connectPage runs the whole flow for alice and returns the page she lands on.
func connectPage(t *testing.T, installations string, samlBlocked bool) string {
	t.Helper()
	g, st, _ := githubGateway(t, installations, samlBlocked)
	loc, _ := url.Parse(ghGet(g, "a@x.com", "/quark8s/github/connect").Header().Get("Location"))
	w := ghGet(g, "a@x.com", "/github/callback?code=good&state="+url.QueryEscape(loc.Query().Get("state")))
	if w.Code != http.StatusOK || len(st.saved) != 1 {
		t.Fatalf("callback: %d, saved %d: %s", w.Code, len(st.saved), w.Body)
	}
	return w.Body.String()
}

// The app may be installed on any user or org: no list of allowed ones is configured anywhere.
func TestGitHubCallbackAnyAccount(t *testing.T) {
	const install, sso = "https://github.com/apps/my-app/installations/new", "https://github.com/orgs/acme/sso"
	for name, c := range map[string]struct {
		installations string
		saml          bool
		want, not     []string
	}{
		"a user and an org":       {onUserAndOrg, false, []string{"act as you in acme, octo."}, []string{install, sso}},
		"one org":                 {onOrg, false, []string{"act as you in acme."}, []string{install, sso}},
		"installed nowhere":       {onNothing, false, []string{"isn&#39;t installed anywhere", install}, []string{sso}},
		"org blocked by SSO":      {onOrg, true, []string{"blocked by single sign-on", sso}, []string{install}},
		"one blocked, one usable": {onUserAndOrg, true, []string{"act as you in octo.", sso}, []string{install, "blocked by"}},
	} {
		body := connectPage(t, c.installations, c.saml)
		for _, s := range c.want {
			if !strings.Contains(body, s) {
				t.Errorf("%s: no %q in %s", name, s, body)
			}
		}
		for _, s := range c.not {
			if strings.Contains(body, s) {
				t.Errorf("%s: unexpected %q in %s", name, s, body)
			}
		}
	}
}

// GitHub must send the browser back to the address it came from, and only ever to a configured one.
func TestCallbackURL(t *testing.T) {
	urls := []string{"https://a.example:8443", "http://localhost:8080"}
	for host, want := range map[string]string{
		"a.example:8443":      "https://a.example:8443/github/callback",
		"A.EXAMPLE:8443":      "https://a.example:8443/github/callback",
		"localhost:8080":      "http://localhost:8080/github/callback",
		"a.example":           "https://a.example:8443/github/callback", // another port is another site: the default
		"localhost:9999":      "https://a.example:8443/github/callback",
		"evil.example":        "https://a.example:8443/github/callback",
		"localhost:8080.evil": "https://a.example:8443/github/callback",
		"":                    "https://a.example:8443/github/callback",
	} {
		if got := callbackURL(urls, host); got != want {
			t.Errorf("%q: got %s, want %s", host, got, want)
		}
	}
}

func TestParsePublicURLs(t *testing.T) {
	got, err := parsePublicURLs("https://a.example:8443/, http://localhost:8080")
	if err != nil || strings.Join(got, " ") != "https://a.example:8443 http://localhost:8080" {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, bad := range []string{"", ",", "a.example", "ftp://a.example", "https://", "https://a.example/x", "https://u@a.example",
		"https://a.example?x", "https://a.example,"} {
		if got, err := parsePublicURLs(bad); err == nil {
			t.Errorf("%q accepted: %v", bad, got)
		}
	}
}

// The settings page offers GitHub only when it works, and links this quark8s's own app.
func TestSettingsGitHubSection(t *testing.T) {
	g, _, _ := githubGateway(t, onOrg, false)
	// The install link lives on the admin-only Advanced page, not the settings page.
	pageAt := func(path string) string {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-Forwarded-Email", "a@x.com")
		r.Header.Set("X-Forwarded-Groups", defaultAdminGroups)
		r.Header.Set("Cookie", noticeCookie+"="+noticeVersion)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w.Body.String()
	}
	page := func() string { return pageAt(settingsPath) }
	const connect, install = `href="/quark8s/github/connect"`, `href="https://github.com/apps/my-app/installations/new"`
	if b := page(); !strings.Contains(b, connect) || strings.Contains(b, install) {
		t.Fatalf("GitHub on: %s", b)
	}
	if b := pageAt(advancedPath); !strings.Contains(b, install) {
		t.Fatalf("GitHub on, advanced page: %s", b)
	}
	g.github.appStore = &staticGitHubAppStore{cfg: &githubAppConfig{ClientID: "cid", ClientSecret: "secret", Slug: ""}}
	if b := page(); !strings.Contains(b, connect) || strings.Contains(b, "/installations/new") {
		t.Fatalf("no slug: %s", b)
	}
	if b := pageAt(advancedPath); strings.Contains(b, "/installations/new") {
		t.Fatalf("no slug, advanced page: %s", b)
	}
	g.github = nil
	if b := page(); strings.Contains(b, connect) || strings.Contains(b, "/installations/new") || !strings.Contains(b, "set up on this quark8s") {
		t.Fatalf("GitHub off: %s", b)
	}
}

func TestGitHubConnectWhileCreating(t *testing.T) {
	g, _, _ := githubGateway(t, onOrg, false)
	reg := g.reg.(*memRegistry)
	reg.mu.Lock()
	reg.ws["a@x.com"].Status = statusCreating
	reg.mu.Unlock()
	if w := ghGet(g, "a@x.com", "/quark8s/github/connect"); w.Code != http.StatusFound {
		t.Fatalf("connect while creating: %d", w.Code)
	}
	if w := ghGet(g, "nobody@x.com", "/quark8s/github/connect"); w.Code != http.StatusSeeOther || w.Header().Get("Location") != settingsPath {
		t.Fatalf("connect without a workspace: %d %s", w.Code, w.Header().Get("Location"))
	}
}
