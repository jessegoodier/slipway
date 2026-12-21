package main

// Admin GitHub App setup (/quark8s/admin/github): creates a GitHub App via GitHub's manifest flow or saves an
// existing app's OAuth client in the database (client_secret sealed), with fallback to the mounted
// Kubernetes Secret directory (GITHUB_APP_SECRET_DIR: client-secret, client-id, slug; plus GITHUB_APP_CLIENT_ID /
// GITHUB_APP_SLUG env vars for GitOps). Both workspace-gateway and github-credential-provider reload dynamically
// without restarting.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"shared/sealed"
)

const (
	githubAppCreatePath   = githubAdminPath + "/create"
	githubAppCallbackPath = githubAdminPath + "/callback"
	githubAppManualPath   = githubAdminPath + "/manual"
	githubAppDeletePath   = githubAdminPath + "/delete"
)

var (
	githubAppNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _-]{0,33}$`)
	githubOrgRe     = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`)
	githubSlugRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)
	githubCodeRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)
)

// githubAppConfig is the active GitHub App OAuth client used by workspace-gateway.
type githubAppConfig struct {
	Slug         string    `json:"slug"`
	ClientID     string    `json:"client_id"`
	ClientSecret string    `json:"client_secret"`
	Source       string    `json:"-"` // "admin" (the database) or "secret" (mounted K8s Secret file)
	Updated      time.Time `json:"-"`
}

type githubAppStore interface {
	LoadGitHubApp(ctx context.Context) (*githubAppConfig, error)
	SaveGitHubApp(ctx context.Context, cfg githubAppConfig) error
	DeleteGitHubApp(ctx context.Context) error
	ManifestStateKey(ctx context.Context) ([]byte, error)
}

// staticGitHubAppStore backs unit tests that construct githubConnect with fixed credentials.
type staticGitHubAppStore struct {
	cfg      *githubAppConfig
	stateKey []byte
}

func (s *staticGitHubAppStore) LoadGitHubApp(context.Context) (*githubAppConfig, error) {
	if s == nil || s.cfg == nil {
		return nil, nil
	}
	c := *s.cfg
	return &c, nil
}

func (s *staticGitHubAppStore) SaveGitHubApp(_ context.Context, cfg githubAppConfig) error {
	c := cfg
	c.Source = "admin"
	s.cfg = &c
	return nil
}

func (s *staticGitHubAppStore) DeleteGitHubApp(context.Context) error {
	s.cfg = nil
	return nil
}

func (s *staticGitHubAppStore) ManifestStateKey(context.Context) ([]byte, error) {
	if len(s.stateKey) > 0 {
		return s.stateKey, nil
	}
	k := sha256.Sum256([]byte("static-github-app-manifest-state-key"))
	return k[:], nil
}

// pgGitHubAppStore resolves the GitHub App an admin set up (github_app) first, falling back to GITHUB_APP_SECRET_DIR
// (flat Kubernetes Secret keys: client-secret, client-id, slug) plus optional GITHUB_APP_CLIENT_ID / GITHUB_APP_SLUG
// environment variables.
type pgGitHubAppStore struct {
	db        *pgxpool.Pool
	box       *sealed.Box
	secretDir string
	envCID    string
	envSlug   string
}

func newGitHubAppStore(pool *pgxpool.Pool, box *sealed.Box, secretDir string) *pgGitHubAppStore {
	return &pgGitHubAppStore{db: pool, box: box, secretDir: secretDir,
		envCID:  strings.TrimSpace(os.Getenv("GITHUB_APP_CLIENT_ID")),
		envSlug: strings.TrimSpace(os.Getenv("GITHUB_APP_SLUG"))}
}

func (a *pgGitHubAppStore) LoadGitHubApp(ctx context.Context) (*githubAppConfig, error) {
	cfg := githubAppConfig{Source: "admin"}
	var ct []byte
	err := a.db.QueryRow(ctx, `SELECT slug, client_id, ciphertext, updated FROM github_app`).Scan(&cfg.Slug, &cfg.ClientID, &ct, &cfg.Updated)
	if errors.Is(err, pgx.ErrNoRows) {
		return a.loadFromDir()
	}
	if err != nil {
		return nil, err
	}
	secret, err := a.box.Open(sealed.GitHubApp, "", ct)
	if err != nil {
		return nil, err
	}
	cfg.ClientSecret = string(secret)
	return &cfg, nil
}

func readOptionalKeyFile(dir, name string) (val string, mod time.Time, err error) {
	p := filepath.Join(dir, name)
	st, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return "", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	b, err := os.ReadFile(p) //nolint:gosec // operator-configured GITHUB_APP_SECRET_DIR key file
	if errors.Is(err, os.ErrNotExist) {
		return "", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	return strings.TrimSpace(string(b)), st.ModTime().UTC(), nil
}

func (a *pgGitHubAppStore) loadFromDir() (*githubAppConfig, error) {
	if a.secretDir == "" {
		return nil, nil
	}
	secret, mod, err := readOptionalKeyFile(a.secretDir, "client-secret")
	if err != nil || secret == "" {
		return nil, err
	}
	cid, _, err := readOptionalKeyFile(a.secretDir, "client-id")
	if err != nil {
		return nil, err
	}
	if cid == "" {
		cid = a.envCID
	}
	if cid == "" {
		return nil, errors.New("github app secret has client-secret without client-id (or GITHUB_APP_CLIENT_ID)")
	}
	slug, _, err := readOptionalKeyFile(a.secretDir, "slug")
	if err != nil {
		return nil, err
	}
	if slug == "" {
		slug = a.envSlug
	}
	return &githubAppConfig{
		Slug:         slug,
		ClientID:     cid,
		ClientSecret: secret,
		Source:       "secret",
		Updated:      mod,
	}, nil
}

func (a *pgGitHubAppStore) SaveGitHubApp(ctx context.Context, cfg githubAppConfig) error {
	_, err := a.db.Exec(ctx, `INSERT INTO github_app (slug, client_id, ciphertext) VALUES ($1, $2, $3)
		ON CONFLICT (single) DO UPDATE SET slug = excluded.slug, client_id = excluded.client_id, ciphertext = excluded.ciphertext, updated = now()`,
		cfg.Slug, cfg.ClientID, a.box.Seal(sealed.GitHubApp, "", []byte(cfg.ClientSecret)))
	return err
}

func (a *pgGitHubAppStore) DeleteGitHubApp(ctx context.Context) error {
	_, err := a.db.Exec(ctx, `DELETE FROM github_app`)
	return err
}

// ManifestStateKey returns a 32-byte HMAC key every gateway replica shares, created on first use, so a manifest
// callback succeeds whichever replica handles it.
func (a *pgGitHubAppStore) ManifestStateKey(ctx context.Context) ([]byte, error) {
	raw := make([]byte, 32)
	_, _ = rand.Read(raw) // never fails (crypto/rand)
	if _, err := a.db.Exec(ctx, `INSERT INTO gateway_keys (name, ciphertext) VALUES ($1, $2) ON CONFLICT (name) DO NOTHING`,
		sealed.GitHubState, a.box.Seal(sealed.GitHubState, "", raw)); err != nil {
		return nil, err
	}
	var ct []byte
	if err := a.db.QueryRow(ctx, `SELECT ciphertext FROM gateway_keys WHERE name = $1`, sealed.GitHubState).Scan(&ct); err != nil {
		return nil, err
	}
	return a.box.Open(sealed.GitHubState, "", ct)
}

// buildGitHubAppManifest builds the GitHub App manifest JSON with least-privilege repository permissions
// (docs/github-app.md).
func buildGitHubAppManifest(name string, publicURLs []string, host string, public bool) (string, error) {
	if len(publicURLs) == 0 {
		return "", errors.New("PUBLIC_URL is not configured")
	}
	base := pickPublicURL(publicURLs, host)
	callbacks := make([]string, len(publicURLs))
	for i, u := range publicURLs {
		callbacks[i] = u + githubCallbackPath
	}
	manifest := map[string]any{
		"name":                     name,
		"url":                      base,
		"redirect_url":             base + githubAppCallbackPath,
		"callback_urls":            callbacks,
		"setup_url":                base + settingsPath,
		"public":                   public,
		"request_oauth_on_install": false,
		"default_permissions": map[string]string{
			"metadata":      "read",
			"contents":      "write",
			"pull_requests": "write",
			"issues":        "write",
			"workflows":     "write",
			"checks":        "read",
			"actions":       "read",
			"statuses":      "read",
		},
		"default_events": []string{},
	}
	b, err := json.Marshal(manifest)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func githubManifestActionURL(webURL, org, state string) string {
	base := strings.TrimSuffix(webURL, "/")
	q := url.Values{"state": {state}}.Encode()
	if org != "" {
		return base + "/organizations/" + url.PathEscape(org) + "/settings/apps/new?" + q
	}
	return base + "/settings/apps/new?" + q
}

func signManifestState(key []byte, email string, now time.Time) string {
	p := make([]byte, 24)
	exp := now.Add(stateTTL).Unix()
	if exp < 0 {
		exp = 0
	}
	binary.BigEndian.PutUint64(p, uint64(exp))
	_, _ = rand.Read(p[8:])
	m := hmac.New(sha256.New, key)
	m.Write([]byte("manifest\x00"))
	m.Write([]byte(email))
	m.Write([]byte{0})
	m.Write(p)
	return base64.RawURLEncoding.EncodeToString(p) + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func verifyManifestState(key []byte, email, state string, now time.Time) error {
	ps, ms, ok := strings.Cut(state, ".")
	p, err1 := base64.RawURLEncoding.DecodeString(ps)
	sig, err2 := base64.RawURLEncoding.DecodeString(ms)
	m := hmac.New(sha256.New, key)
	m.Write([]byte("manifest\x00"))
	m.Write([]byte(email))
	m.Write([]byte{0})
	m.Write(p)
	if !ok || err1 != nil || err2 != nil || len(p) != 24 || !hmac.Equal(sig, m.Sum(nil)) {
		return errors.New("state does not match this admin session")
	}
	exp := binary.BigEndian.Uint64(p)
	if exp > math.MaxInt64 || now.Unix() > int64(exp) {
		return errors.New("state expired")
	}
	return nil
}

// convertManifestCode exchanges GitHub's single-use manifest code for the new app's OAuth client.
// The private key (pem) is deliberately not kept; runtime only needs slug, client_id and client_secret.
func (g *githubConnect) convertManifestCode(ctx context.Context, code string) (githubAppConfig, error) {
	if !githubCodeRe.MatchString(code) {
		return githubAppConfig{}, errors.New("invalid manifest code")
	}
	endpoint := strings.TrimSuffix(g.apiURL, "/") + "/app-manifests/" + url.PathEscape(code) + "/conversions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil) //nolint:gosec // g.apiURL is fixed GitHub API base and code is strict [A-Za-z0-9_-] validated above
	if err != nil {
		return githubAppConfig{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := g.client.Do(req) //nolint:gosec // g.apiURL is fixed GitHub API base and code is strict [A-Za-z0-9_-] validated above
	if err != nil {
		return githubAppConfig{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return githubAppConfig{}, fmt.Errorf("github manifest conversion: HTTP %d", resp.StatusCode)
	}
	var res struct {
		Slug         string `json:"slug"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return githubAppConfig{}, errors.New("github manifest conversion response is not JSON")
	}
	if res.Slug == "" || res.ClientID == "" || res.ClientSecret == "" {
		return githubAppConfig{}, errors.New("github manifest conversion response lacks slug/client_id/client_secret")
	}
	return githubAppConfig{Slug: res.Slug, ClientID: res.ClientID, ClientSecret: res.ClientSecret}, nil
}

type githubAdminView struct {
	Configured  bool
	Config      *githubAppConfig
	InstallURL  string
	CallbackURL string
	PublicURLs  []string
	DefaultName string
	DefaultOrg  string
	Flash       string
	FlashErr    string
	EnvSnippet  string
}

func formatGitHubEnvSnippet(cfg githubAppConfig) string {
	return fmt.Sprintf("QUARK8S_GITHUB_APP_SLUG=%s\nQUARK8S_GITHUB_APP_CLIENT_ID=%s\nQUARK8S_GITHUB_APP_CLIENT_SECRET=%s",
		cfg.Slug, cfg.ClientID, cfg.ClientSecret)
}

func (g *gateway) serveGitHubAdmin(w http.ResponseWriter, r *http.Request, email string) {
	if g.github == nil || g.github.appStore == nil {
		page(w, http.StatusServiceUnavailable, "GitHub App setup requires PUBLIC_URL.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")

	switch r.URL.Path {
	case githubAdminPath, githubAdminPath + "/":
		if r.Method != http.MethodGet {
			page(w, http.StatusMethodNotAllowed, "GET only.")
			return
		}
		var flash, flashErr string
		switch r.URL.Query().Get("msg") {
		case "saved":
			flash = "GitHub App configuration saved. Both workspace-gateway and github-credential-provider pick it up automatically."
		case "cleared":
			flash = "In-app GitHub App configuration removed."
		}
		g.renderGitHubAdmin(w, r, flash, flashErr, "")

	case githubAppCreatePath:
		if r.Method != http.MethodPost || !sameOrigin(r) {
			page(w, http.StatusForbidden, "POST from this page only.")
			return
		}
		name := strings.TrimSpace(r.FormValue("name"))
		org := strings.TrimSpace(r.FormValue("org"))
		public := r.FormValue("public") != ""
		if !githubAppNameRe.MatchString(name) {
			g.renderGitHubAdmin(w, r, "", "App name must be 1–34 letters, digits, spaces, hyphens or underscores.", "")
			return
		}
		if org != "" && !githubOrgRe.MatchString(org) {
			g.renderGitHubAdmin(w, r, "", "Organization name must be a valid GitHub organization login.", "")
			return
		}
		manifest, err := buildGitHubAppManifest(name, g.github.publicURLs, r.Host, public)
		if err != nil {
			g.renderGitHubAdmin(w, r, "", err.Error(), "")
			return
		}
		key, err := g.github.appStore.ManifestStateKey(r.Context())
		if err != nil {
			slog.Error("github manifest state key", "err", err)
			g.renderGitHubAdmin(w, r, "", "Could not prepare manifest state. Try again.", "")
			return
		}
		state := signManifestState(key, email, g.github.now())
		action := githubManifestActionURL(g.github.webURL, org, state)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; form-action https://github.com "+g.github.webURL)
		if err := githubManifestPostPage.Execute(w, struct{ Action, Manifest, Name string }{action, manifest, name}); err != nil {
			slog.Error("github manifest page", "err", err)
		}

	case githubAppCallbackPath:
		if r.Method != http.MethodGet {
			page(w, http.StatusMethodNotAllowed, "GET only.")
			return
		}
		key, err := g.github.appStore.ManifestStateKey(r.Context())
		if err != nil {
			slog.Error("github manifest state key", "err", err)
			g.renderGitHubAdmin(w, r, "", "Could not verify manifest state.", "")
			return
		}
		if err := verifyManifestState(key, email, r.URL.Query().Get("state"), g.github.now()); err != nil {
			slog.Warn("github manifest callback rejected", "email", email, "err", err)
			g.renderGitHubAdmin(w, r, "", "This setup link expired or was started by someone else. Try again.", "")
			return
		}
		cfg, err := g.github.convertManifestCode(r.Context(), r.URL.Query().Get("code"))
		if err != nil {
			slog.Error("github manifest convert", "email", email, "err", err)
			g.renderGitHubAdmin(w, r, "", "GitHub did not accept the manifest code ("+err.Error()+"). Try again.", "")
			return
		}
		if err := g.github.appStore.SaveGitHubApp(r.Context(), cfg); err != nil {
			slog.Error("save github app config", "email", email, "err", err)
			g.renderGitHubAdmin(w, r, "", "Saving the GitHub App configuration failed. Try again.", "")
			return
		}
		slog.Info("github app created", "email", email, "slug", cfg.Slug, "client_id", cfg.ClientID)
		g.renderGitHubAdmin(w, r,
			"GitHub App "+cfg.Slug+" created and active. Install it on your account or organization, then copy the .env snippet below if you want it persisted across cluster rebuilds.",
			"", formatGitHubEnvSnippet(cfg))

	case githubAppManualPath:
		if r.Method != http.MethodPost || !sameOrigin(r) {
			page(w, http.StatusForbidden, "POST from this page only.")
			return
		}
		slug := strings.TrimSpace(r.FormValue("slug"))
		cid := strings.TrimSpace(r.FormValue("client_id"))
		secret := strings.TrimSpace(r.FormValue("client_secret"))
		if (slug != "" && !githubSlugRe.MatchString(slug)) || cid == "" || secret == "" {
			g.renderGitHubAdmin(w, r, "", "Provide a valid slug (optional), client ID, and client secret.", "")
			return
		}
		cfg := githubAppConfig{Slug: slug, ClientID: cid, ClientSecret: secret}
		if err := g.github.appStore.SaveGitHubApp(r.Context(), cfg); err != nil {
			slog.Error("save github app manual", "email", email, "err", err)
			g.renderGitHubAdmin(w, r, "", "Saving the GitHub App configuration failed. Try again.", "")
			return
		}
		slog.Info("github app updated manually", "email", email, "slug", cfg.Slug, "client_id", cfg.ClientID)
		http.Redirect(w, r, githubAdminPath+"?msg=saved", http.StatusSeeOther)

	case githubAppDeletePath:
		if r.Method != http.MethodPost || !sameOrigin(r) {
			page(w, http.StatusForbidden, "POST from this page only.")
			return
		}
		if err := g.github.appStore.DeleteGitHubApp(r.Context()); err != nil {
			slog.Error("delete github app config", "email", email, "err", err)
			g.renderGitHubAdmin(w, r, "", "Removing the GitHub App configuration failed.", "")
			return
		}
		slog.Info("github app config cleared", "email", email)
		http.Redirect(w, r, githubAdminPath+"?msg=cleared", http.StatusSeeOther)

	default:
		page(w, http.StatusNotFound, "Not found.")
	}
}

func (g *gateway) renderGitHubAdmin(w http.ResponseWriter, r *http.Request, flash, flashErr, envSnippet string) {
	cfg, err := g.github.appStore.LoadGitHubApp(r.Context())
	if err != nil {
		slog.Error("load github app config", "err", err)
		if flashErr == "" {
			flashErr = "Could not load the current GitHub App configuration."
		}
	}
	v := githubAdminView{
		Configured:  cfg != nil,
		Config:      cfg,
		CallbackURL: callbackURL(g.github.publicURLs, r.Host),
		PublicURLs:  g.github.publicURLs,
		DefaultName: env("QUARK8S_GITHUB_APP", "quark8s"),
		DefaultOrg:  os.Getenv("QUARK8S_GITHUB_ORG"),
		Flash:       flash,
		FlashErr:    flashErr,
		EnvSnippet:  envSnippet,
	}
	if cfg != nil && cfg.Slug != "" {
		v.InstallURL = "https://github.com/apps/" + url.PathEscape(cfg.Slug) + "/installations/new"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'")
	if err := githubAdminPage.Execute(w, v); err != nil {
		slog.Error("github admin page", "err", err)
	}
}

var githubAdminPage = template.Must(template.New("github-admin").Funcs(adminFuncs).Parse(pageHead + `<title>GitHub App · quark8s admin</title>
<style>
.admin{display:grid;gap:24px;max-width:760px}
.admin section{margin:0}
.kv{display:grid;grid-template-columns:140px 1fr;gap:6px 12px;margin:0}
.kv dt{color:var(--fg-muted)}.kv dd{margin:0;word-break:break-all}
.envbox{background:var(--bg);border:1px solid var(--border);border-radius:6px;padding:12px;overflow-x:auto;font-family:var(--mono);font-size:12px;margin:10px 0 0}
.warn{border-color:rgba(187,128,9,.6)}
details.drawer{border:1px solid var(--border);border-radius:6px;background:var(--bg-subtle);margin-top:12px}
details.drawer>summary{list-style:none;cursor:pointer;display:flex;align-items:center;gap:10px;padding:12px 16px;border-radius:6px;color:var(--fg);font-weight:600}
details.drawer>summary::-webkit-details-marker{display:none}
details.drawer>summary:hover{background:rgba(177,186,196,.08)}
details.drawer>summary:focus-visible{outline:2px solid var(--accent);outline-offset:-2px}
details.drawer>summary::before{content:"";flex:none;width:7px;height:7px;margin:0 2px;border-right:2px solid var(--fg-muted);border-bottom:2px solid var(--fg-muted);transform:rotate(-45deg);transition:transform .15s}
details.drawer[open]>summary::before{transform:rotate(45deg)}
details.drawer .body{padding:12px 16px 16px 38px;border-top:1px solid var(--border-muted);color:var(--fg)}
details.drawer .body ul{margin:0 0 12px;padding-left:18px;display:grid;gap:8px}
details.drawer .body p{margin:0}
details.drawer .links{display:flex;flex-wrap:wrap;gap:6px 16px;font-size:13px}
</style>` + adminBar(githubAdminPath) + `
<div class="admin">
<div>
<h1>GitHub App</h1>
<p class="desc">Configure the GitHub App that workspaces use for <code>git</code> and <code>gh</code>. Changes take effect immediately without restarting pods.</p>
<details class="drawer">
<summary>Why configure a GitHub App?</summary>
<div class="body">
<ul>
<li><b>Credentials stay outside the workspace:</b> <code>git</code> and <code>gh</code> send placeholder headers, and the egress gateway injects each user's real token on the way out—so agents and prompt injections inside the sandbox never see raw GitHub tokens.</li>
<li><b>Least-privilege permissions &amp; repository scoping:</b> Unlike an OAuth App (whose <code>repo</code> scope grants read/write access to every repository a user can reach), a GitHub App requests only specific repository permissions (contents, PRs, issues, workflows, read-only CI—no org, admin, or secrets access) and can be installed on <b>Only select repositories</b>.</li>
<li><b>Short-lived, rotating user tokens:</b> Workspaces act as the signed-in user (preserving branch protection, <code>CODEOWNERS</code>, and audit attribution) using 8-hour access tokens and single-use refresh tokens rotated automatically by <code>github-credential-provider</code>.</li>
<li><b>Enterprise &amp; SAML SSO friendly:</b> Organization owners approve one scoped GitHub App installation rather than a broad OAuth App, and quark8s guides users through per-org SAML SSO authorization when they connect.</li>
</ul>
<p class="muted small">Learn more on GitHub Docs:</p>
<div class="links">
<a href="https://docs.github.com/en/apps/oauth-apps/building-oauth-apps/differences-between-github-apps-and-oauth-apps" target="_blank" rel="noopener">GitHub Apps vs. OAuth Apps ↗</a>
<a href="https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-a-user-access-token-for-a-github-app" target="_blank" rel="noopener">User access tokens &amp; expiration ↗</a>
<a href="https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest" target="_blank" rel="noopener">Registering from a manifest ↗</a>
<a href="https://docs.github.com/en/enterprise-cloud@latest/authentication/authenticating-with-saml-single-sign-on/about-authentication-with-saml-single-sign-on" target="_blank" rel="noopener">SAML single sign-on ↗</a>
</div>
</div>
</details>
{{if .Flash}}<div class="flash ok" style="margin-top:16px">{{.Flash}}</div>{{end}}
{{if .FlashErr}}<div class="flash err" style="margin-top:16px">{{.FlashErr}}</div>{{end}}
{{if .EnvSnippet}}
<div class="box" style="margin-top:16px">
<strong>Save to <code>.env</code> (shown once)</strong>
<p class="desc">Optional: paste these into your local <code>.env</code> so <code>just kind-up</code> writes them to the <code>github-app</code> Kubernetes Secret on rebuilds.</p>
<pre class="envbox">{{.EnvSnippet}}</pre>
</div>
{{end}}
</div>

<section>
<h2>Current configuration</h2>
{{if .Configured}}
<div class="box">
<dl class="kv">
<dt>Status</dt><dd><span class="pill ready">Configured</span></dd>
<dt>Source</dt><dd>{{if eq .Config.Source "admin"}}In-app{{else}}Kubernetes Secret (<code>github-app</code>){{end}}</dd>
{{if .Config.Slug}}<dt>App slug</dt><dd><code>{{.Config.Slug}}</code></dd>{{end}}
<dt>Client ID</dt><dd><code>{{.Config.ClientID}}</code></dd>
<dt>OAuth callback</dt><dd><code>{{.CallbackURL}}</code></dd>
{{if not .Config.Updated.IsZero}}<dt>Updated</dt><dd>{{ago .Config.Updated}}</dd>{{end}}
</dl>
<div class="row" style="margin-top:14px;gap:8px">
{{if .InstallURL}}<a class="btn primary" href="{{.InstallURL}}" target="_blank" rel="noopener">Install GitHub App</a>{{end}}
{{if eq .Config.Source "admin"}}
<form method="post" action="` + githubAppDeletePath + `" style="margin-left:auto">
<button class="btn danger" type="submit">Remove in-app config</button>
</form>
{{end}}
</div>
</div>
{{else}}
<div class="box muted">No GitHub App is configured yet. Create one below or enter an existing app's OAuth client credentials.</div>
{{end}}
</section>

<section>
<h2>Create a new GitHub App</h2>
<p class="desc">Uses GitHub's App Manifest flow to register a least-privilege app (repo contents, PRs, issues, workflows, read-only CI; no org or admin permissions) with callback <code>{{.CallbackURL}}</code>.</p>
<div class="box{{if .Configured}} warn{{end}}">
{{if .Configured}}<p class="muted small">Replacing the GitHub App changes the Client ID; existing users will need to click <b>Connect GitHub</b> again.</p>{{end}}
<form method="post" action="` + githubAppCreatePath + `">
<div class="field"><label for="gh-name">App name (unique on GitHub)</label><input id="gh-name" name="name" value="{{.DefaultName}}" required maxlength="34" autocomplete="off"></div>
<div class="field"><label for="gh-org">GitHub organization (optional; leave blank for your personal account)</label><input id="gh-org" name="org" value="{{.DefaultOrg}}" maxlength="39" autocomplete="off"></div>
<label class="check"><input type="checkbox" name="public" value="1"> Public app (installable on any account or organization; unchecked, only the owning account or organization can install it)</label>
<div style="margin-top:12px"><button class="btn primary" type="submit">Create GitHub App on GitHub</button></div>
</form>
</div>
</section>

<section>
<h2>Connect existing app or rotate client secret</h2>
<p class="desc">Save credentials from an existing GitHub App here (stored encrypted). Make sure <code>{{.CallbackURL}}</code> is registered as a Callback URL on the app and <b>User-to-server token expiration</b> is enabled.</p>
<div class="box">
<form method="post" action="` + githubAppManualPath + `">
<div class="field"><label for="gh-slug">App slug (from <code>github.com/apps/&lt;slug&gt;</code>)</label><input id="gh-slug" name="slug" value="{{if .Config}}{{.Config.Slug}}{{end}}" maxlength="64" autocomplete="off"></div>
<div class="field"><label for="gh-cid">Client ID</label><input id="gh-cid" name="client_id" value="{{if .Config}}{{.Config.ClientID}}{{end}}" required autocomplete="off"></div>
<div class="field"><label for="gh-secret">Client Secret</label><input id="gh-secret" name="client_secret" type="password" required autocomplete="new-password"></div>
<button class="btn" type="submit">Save credentials</button>
</form>
</div>
</section>
</div>
` + pageEnd))

var githubManifestPostPage = template.Must(template.New("github-manifest-post").Parse(pageHead + `<title>Create GitHub App · quark8s</title>` + pageBar + `
<div style="max-width:560px;margin:0 auto">
<h1>Redirecting to GitHub…</h1>
<p class="desc">Review and click <b>Create GitHub App</b> for <b>{{.Name}}</b> on GitHub. You will be redirected back to quark8s automatically.</p>
<form id="mf" method="post" action="{{.Action}}">
<input type="hidden" name="manifest" value="{{.Manifest}}">
<button class="btn primary" type="submit">Continue to GitHub</button>
</form>
<script>document.getElementById("mf").submit();</script>
</div>
` + pageEnd))
