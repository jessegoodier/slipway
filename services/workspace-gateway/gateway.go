package main

import (
	"context"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"shared/team"
)

// dnsLabel is Substrate's resources.IsValidResourceName (RFC 1123 label).
var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

type actorRef struct{ atespace, name string }

func normalizeEmail(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

type gateway struct {
	emailHeader   string // set by oauth2-proxy; NetworkPolicy admits only oauth2-proxy pods
	reg           registry
	prov          provisioner
	actorPort     int
	proxy         *httputil.ReverseProxy
	github        *githubConnect  // nil: GitHub onboarding is disabled
	admin         *adminSource    // nil: no /quark8s/admin
	resources     *resourceSource // nil: no Prometheus, /quark8s/admin/resources says so
	bob           apiKeyStore     // nil: no Bob API key form (bob.go)
	kiro          apiKeyStore     // nil: no Kiro API key form (kiro.go)
	openrouter    apiKeyStore     // nil: no OpenRouter API key form (openrouter.go)
	anthropic     apiKeyStore     // nil: no Anthropic API key form (anthropic.go)
	openai        apiKeyStore     // nil: no OpenAI API key form (openai.go)
	sshMode       sshMode         // SSH_ACCESS (ssh_policy.go); "" is disabled
	sshHost       string          // what SSH clients connect to, for the settings page
	sshPort       string
	sshPolicy     sshPolicyStore
	sshKeys       sshKeyStore      // nil: no SSH authorized_keys form (ssh_keys.go)
	fetchGHKeys   githubKeyFetcher // fetches /users/<login>/keys when GitHub auto-pull is enabled
	actorRunning  func(context.Context, actorRef) (bool, error)
	appHost       string        // APP_WORKSPACE_HOST: where the Quark apps reach the workspace; "": no app pairing
	personas      *personaSet   // what an admin may pick when creating a workspace (persona.go)
	bedrockGroups adminGroups   // only these SSO groups may provision Bedrock access
	team          team.ID       // this install's team (TEAM): every atespace it acts on is <team>-u-<user>
	teams         teams         // SSO group -> persona for new workspaces (persona.go); none: personas.def
	groupsHeader  string        // set by oauth2-proxy, like emailHeader
	admins        adminGroups   // SSO groups of the admins (persona.go)
	signIn        adminGroups   // SIGN_IN_GROUPS: whom oauth2-proxy lets in; only for recordsGroup (persona.go)
	multi         adminGroups   // MULTI_WORKSPACE_GROUPS: may have extra workspaces without being an admin (persona.go)
	idle          *idleConfig   // nil: idle suspend off (IDLE_TIMEOUT=0), no settings section
	waker         actorWaker    // nil: proxy without checking the actor's state first (waking.go)
	idToken       *idTokenCheck // nil: don't verify oauth2-proxy's ID token (idtoken.go)
	// The settings page's Version column (workspaces.go): the running actor's template name, and the directory of the
	// template-<persona>.yaml files that say what each persona pins now. nil, "": no versions.
	liveTemplate func(context.Context, actorRef) (string, error)
	templateDir  string
	changes      *changelog        // what's new per image version (changelog.go); nil: none
	upgrader     workspaceUpgrader // a user's own update from the dashboard (dashboard.go); nil: admins migrate
	updateDrain  time.Duration     // defaultUpdateDrain (dashboard.go); tests shorten it

	mu    sync.Mutex
	ready map[string]cachedWorkspace // email (or "USER#<id>") -> ready workspace, so proxied requests skip the database
	// labels: user id -> host label (and GitHub login) this replica last pushed, so refreshHostLabel only sends changes.
	labels       map[string]string
	sshRefreshed map[string]time.Time   // user id -> last opportunistic SSH key refresh
	ssoNoted     map[string]time.Time   // user id -> last sso_seen write from this replica
	running      map[actorRef]time.Time // actor -> until when its last RUNNING answer is trusted (waking.go)
	wakes        map[actorRef]wake      // actor -> resume in progress, or the last one that failed
}

type cachedWorkspace struct {
	ws      *workspace
	expires time.Time
}

// readyTTL bounds how long a deleted, reassigned or updating workspace keeps being served from the cache.
// Updates wait a little longer than this (defaultUpdateDrain, dashboard.go) after marking a workspace updating.
const readyTTL = 10 * time.Second

func newGateway(emailHeader string, reg registry, prov provisioner, actorPort int, d *routerDialer) *gateway {
	g := &gateway{emailHeader: emailHeader, groupsHeader: "X-Forwarded-Groups", reg: reg, prov: prov, actorPort: actorPort, ready: map[string]cachedWorkspace{},
		labels:       map[string]string{},
		sshRefreshed: map[string]time.Time{},
		ssoNoted:     map[string]time.Time{},
		running:      map[actorRef]time.Time{},
		wakes:        map[actorRef]wake{},
		admins:       parseAdminGroups(defaultAdminGroups),
		multi:        parseAdminGroups(defaultMultiWorkspaceGroups),
		updateDrain:  defaultUpdateDrain,
		personas:     &personaSet{names: []string{defaultPersona}, def: defaultPersona}}
	g.proxy = &httputil.ReverseProxy{
		// The URL host is only the pool key DialContext decodes; the client's Host header goes through unchanged.
		Rewrite: func(r *httputil.ProxyRequest) {
			a := r.In.Context().Value(actorKey{}).(actorRef)
			r.Out.URL.Scheme = "http"
			r.Out.URL.Host = upstreamHost(a.atespace, a.name, g.actorPort)
			r.Out.Host = r.In.Host
			r.SetXForwarded()
			stripForwarded(r.Out.Header)
		},
		Transport: &http.Transport{
			DialContext:         d.DialContext,
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     50 * time.Second, // under the router's 60s tunnel idle timeout
		},
		// A bare 5xx (the router timing out a held request) would show the browser a blank error page.
		ModifyResponse: func(resp *http.Response) error {
			bare := resp.ContentLength == 0 || (resp.ContentLength < 0 && resp.Header.Get("Content-Type") == "")
			if resp.StatusCode >= 502 && resp.StatusCode <= 504 && bare && wantsPage(resp.Request) {
				return &bareUpstream{code: resp.StatusCode}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil { // the client gave up; nobody to answer
				return
			}
			slog.Warn("upstream", "err", err, "path", r.URL.Path)
			g.forgetRunning(r.Context().Value(actorKey{}).(actorRef))
			unreachable(w, r, err)
		},
	}
	return g
}

type actorKey struct{}

// stripForwarded keeps oauth2-proxy credentials and routing headers away from the actor, which
// runs code we don't trust with the user's OIDC ID token. oauth2-proxy sets `Authorization: Bearer <id_token>` on every
// request, replacing whatever the client sent, so no Quark credential can arrive there. Quark's own cookies pass through
// untouched; our notice cookie and oauth2-proxy's do not.
func stripForwarded(h http.Header) {
	h.Del(targetActorHeader)
	h.Del("Authorization")
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "x-auth-request-") {
			delete(h, k)
		}
	}
	h.Del("X-Forwarded-Access-Token")
	h.Del("X-Forwarded-Id-Token")
	var keep []string
	for _, c := range (&http.Request{Header: h}).Cookies() {
		if !strings.HasPrefix(c.Name, "_oauth2_proxy") && c.Name != noticeCookie && c.Name != extraCookie && c.Name != reauthCookie {
			keep = append(keep, c.String())
		}
	}
	h.Del("Cookie")
	if len(keep) > 0 {
		h.Set("Cookie", strings.Join(keep, "; "))
	}
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Accept the old probe path while existing deployments roll over to the new manifest.
	if r.URL.Path == healthPath || r.URL.Path == "/_gateway/healthz" {
		w.WriteHeader(http.StatusOK)
		return
	}
	email := normalizeEmail(r.Header.Get(g.emailHeader))
	if email == "" {
		page(w, http.StatusUnauthorized, "No signed-in identity on this request.")
		return
	}
	if g.idToken != nil { // shadow mode (ID_TOKEN_ENFORCE=false) always allows
		if ok, problem := g.idToken.allow(r, email, r.Header.Values(g.groupsHeader)); !ok {
			rejectIDToken(w, r, problem)
			return
		}
	}
	if to := legacyRedirect(r.URL.Path); to != "" {
		target := url.URL{Path: to, RawQuery: r.URL.RawQuery, ForceQuery: r.URL.ForceQuery}
		status := http.StatusMovedPermanently
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			status = http.StatusPermanentRedirect // Preserve the method and body of forms opened before the move.
		}
		http.Redirect(w, r, target.String(), status)
		return
	}
	path := r.URL.Path
	// GitHub connect lives at /quark8s/github/connect; its OAuth callback stays /github/callback, the URL registered
	// on the GitHub App. Both need a claimed workspace, not a ready one (below).
	gh := g.github != nil && (path == githubCallbackPath || strings.HasPrefix(path, platformPath+"/github/"))
	switch {
	case g.admin != nil && (path == adminPath || strings.HasPrefix(path, adminPath+"/")):
		g.serveAdmin(w, r, email)
		return
	case strings.HasPrefix(path, platformPath+"/") && !gh:
		g.onboard(w, r, email)
		return
	}
	if gh { // the token is saved on the user, not in the workspace, so it can be connected while that is being created
		ws, err := g.reg.Lookup(r.Context(), email)
		switch {
		case err != nil:
			slog.Error("registry", "err", err)
			page(w, http.StatusServiceUnavailable, "Looking up your workspace failed. Try again in a minute.")
		case ws == nil:
			http.Redirect(w, r, settingsPath, http.StatusSeeOther)
		default:
			g.github.serve(w, r, email, ws.User)
		}
		return
	}
	// Quark has no login of its own here (SSO at the edge is the only authentication), so the only gate before Quark
	// is the first-visit notice (notice.go). A browser that has not acknowledged it goes to settings, which shows the
	// notice, before any workspace lookup: a registry error must not hide the notice behind an error page.
	if r.Method == http.MethodGet && r.URL.Path == "/" && !noticeAcked(r) {
		http.Redirect(w, r, settingsPath, http.StatusSeeOther)
		return
	}
	ws, err := g.readyWorkspace(r.Context(), email, r)
	if err != nil {
		slog.Error("registry", "err", err)
		page(w, http.StatusServiceUnavailable, "Looking up your workspace failed. Try again in a minute.")
		return
	}
	if ws != nil && ws.Status == statusUpdating {
		updatingPage(w, ws)
		return
	}
	if ws == nil { // none yet, or still being created
		http.Redirect(w, r, settingsPath, http.StatusSeeOther)
		return
	}
	if name := currentExtra(r); name != "" { // this browser is switched to an extra workspace (extra.go)
		x, err := g.readyExtra(r.Context(), ws, name, r)
		switch {
		case err != nil:
			slog.Error("registry", "err", err)
			page(w, http.StatusServiceUnavailable, "Looking up your workspace failed. Try again in a minute.")
			return
		case x == nil: // deleted, not ready, or no longer an admin: back to the main workspace
			clearExtraCookie(w)
			http.Redirect(w, r, settingsPath, http.StatusSeeOther)
			return
		case x.Status == statusUpdating:
			updatingPage(w, x)
			return
		}
		ws = x
	}
	if ok, wk := g.awake(r.Context(), ws.Ref); !ok {
		notReady(w, r, wk)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), actorKey{}, ws.Ref))
	g.proxy.ServeHTTP(w, r)
}

// legacyRedirect preserves the reserved platform namespace and older bookmarks without claiming Quark routes.
func legacyRedirect(requestPath string) string {
	switch {
	case requestPath == platformPath || requestPath == platformPath+"/":
		return dashboardPath
	case strings.HasPrefix(requestPath, "/_gateway/"):
		return settingsPath
	case requestPath == "/admin" || requestPath == "/admin/":
		return adminPath
	case requestPath == "/admin/stats.json":
		return adminPath + "/stats.json"
	case requestPath == "/github/connect":
		return githubPath
	}
	return ""
}

// readyWorkspace returns email's workspace once it is ready (cached for readyTTL) or updating (not cached); nil otherwise.
// A lookup (a cache miss, at most once per readyTTL) also records the user's SSO groups and sso_seen freshness.
func (g *gateway) readyWorkspace(ctx context.Context, email string, r *http.Request) (*workspace, error) {
	return g.cachedReady(email, func() (*workspace, error) {
		ws, err := g.reg.Lookup(ctx, email)
		g.noteGroups(ws, r)
		g.noteSSOSeen(ws)
		return ws, err
	})
}

// noteVisitor records an SSO visit by email, who has no workspace (ws is nil), with its groups for the admin Groups page:
// at most once per hour per replica, like noteSSOSeen. ssoNoted shares the map: user ids never contain "@".
func (g *gateway) noteVisitor(ws *workspace, email string, r *http.Request) {
	now := time.Now()
	g.mu.Lock()
	last, ok := g.ssoNoted[email]
	if ws != nil || (ok && !shouldRecordSSOSeen(last, now)) {
		g.mu.Unlock()
		return
	}
	g.ssoNoted[email] = now
	g.mu.Unlock()
	groups := g.storedGroups(r)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := g.reg.SetVisitorSeen(ctx, email, groups, now); err != nil {
			slog.Error("set visitor seen", "email", email, "err", err)
		}
	}()
}

// noteSSOSeen records the user's corporate SSO visit at most once per hour.
// Called ONLY on requests authenticated by oauth2-proxy (never by traffic that reaches the workspace directly).
func (g *gateway) noteSSOSeen(ws *workspace) {
	if ws == nil {
		return
	}
	now := time.Now()
	if !shouldRecordSSOSeen(ws.SSOSeen, now) {
		return
	}
	g.mu.Lock()
	if last, ok := g.ssoNoted[ws.User]; ok && !shouldRecordSSOSeen(last, now) {
		g.mu.Unlock()
		return
	}
	g.ssoNoted[ws.User] = now
	g.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := g.reg.SetSSOSeen(ctx, ws.User, now); err != nil {
			slog.Error("set sso_seen", "user", ws.User, "err", err)
		}
	}()
}

// isAdmin reports whether the request's SSO groups include an admin group (adminGroups, persona.go).
func (g *gateway) isAdmin(r *http.Request) bool {
	return g.admins.member(r.Header.Values(g.groupsHeader))
}

// mayUseExtraWorkspaces reports whether the request may list, open, update and delete extra workspaces
// (extraWorkspaceAccess, persona.go).
func (g *gateway) mayUseExtraWorkspaces(r *http.Request) bool {
	return extraWorkspaceAccess{admins: g.admins, multi: g.multi}.allows(r.Header.Values(g.groupsHeader))
}

// noteGroups saves the request's SSO groups on ws's user when they differ from the stored ones. No header (GROUPS_HEADER
// unset upstream) leaves the stored groups alone: oauth2-proxy only lets in users who are in an allowed group.
func (g *gateway) noteGroups(ws *workspace, r *http.Request) {
	groups := g.storedGroups(r)
	if ws == nil || groups == "" || groups == ws.Groups {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := g.reg.SetGroups(ctx, ws.User, groups); err != nil {
			slog.Error("set groups", "user", ws.User, "err", err)
		}
	}()
}

// cachedReady caches lookup's ready workspace under key and passes an updating one through uncached, so the page
// clears as soon as the update does. Keys never collide: emails are lowercase, "USER#" is not.
func (g *gateway) cachedReady(key string, lookup func() (*workspace, error)) (*workspace, error) {
	g.mu.Lock()
	c, ok := g.ready[key]
	g.mu.Unlock()
	if ok && time.Now().Before(c.expires) {
		return c.ws, nil
	}
	ws, err := lookup()
	if err == nil && ws != nil && ws.Status == statusUpdating {
		return ws, nil
	}
	if err != nil || ws == nil || ws.Status != statusReady {
		return nil, err
	}
	g.mu.Lock()
	g.ready[key] = cachedWorkspace{ws, time.Now().Add(readyTTL)}
	g.mu.Unlock()
	// Every active workspace passes here once per readyTTL: catch upgrades, node moves, GitHub connects and SSH key syncs.
	// Not extra workspaces: their label and keys follow the main one's (extra.go).
	if ws.Name == "" {
		go g.refreshHostLabel(ws)
		go g.refreshSSHKeys(ws)
	}
	return ws, nil
}

// updatingPage answers every request to an updating workspace: a page that reloads itself for browser navigations,
// and a 503 with Retry-After for Quark's own fetches and WebSocket reconnects, which keep retrying until it clears.
func updatingPage(w http.ResponseWriter, ws *workspace) {
	step := ws.Detail
	if step == "" {
		step = "Updating"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", "5")
	w.WriteHeader(http.StatusServiceUnavailable)
	//nolint:gosec // step is html.EscapeString'd; pageHead, pageBar, pageEnd and duration are server-controlled
	fmt.Fprintf(w, `%s<title>Updating · quark8s</title><meta http-equiv="refresh" content="5">%s
<div style="max-width:640px;margin:0 auto"><h1>Your workspace is being updated</h1>
<div class="box"><p class="row"><span class="pill creating">%s</span> <span class="muted">started %s ago</span></p>
<p class="muted" role="status">This usually takes a few minutes. Your files are kept. This page reloads by itself and
opens your workspace when it is back.</p></div></div>%s`,
		pageHead, pageBar, html.EscapeString(step), time.Since(ws.Updated).Round(time.Second), pageEnd)
}

func page(w http.ResponseWriter, code int, msg string) {
	shell(w, code, http.StatusText(code), "<p>"+html.EscapeString(msg)+"</p>")
}

// extraKey is g.ready's key of an extra workspace.
func extraKey(user, name string) string { return "WS#" + user + "#" + name }
