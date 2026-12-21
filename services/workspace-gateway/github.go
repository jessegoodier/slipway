package main

// GitHub onboarding (docs/github-app.md): GET /quark8s/github/connect sends the signed-in user to GitHub's
// authorize page. GET /github/callback exchanges the code for a user access and refresh token and stores both,
// sealed, in the database, where github-credential-provider reads (and refreshes) them.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"shared/sealed"
)

const stateTTL = 10 * time.Minute

type tokenStore interface {
	SaveGitHub(ctx context.Context, user string, u ghUser, t tokenSet) error
}

// ghUser is GitHub's /user: the login and the numeric id in the commit noreply address.
type ghUser struct {
	Login string `json:"login"`
	ID    int64  `json:"id"`
}

type tokenSet struct {
	Access, Refresh       string
	AccessExp, RefreshExp time.Time
}

type githubConnect struct {
	appStore               githubAppStore
	publicURLs             []string // the addresses this quark8s is reached at; <url>/github/callback is registered on the app
	webURL                 string   // https://github.com
	authorizeURL, tokenURL string   // github.com/login/oauth/{authorize,access_token}
	apiURL                 string   // https://api.github.com
	store                  tokenStore
	client                 *http.Client
	now                    func() time.Time
	onConnect              func(user, login string) // optional post-connect hook (e.g., GitHub SSH key auto-pull)
}

func newGitHubConnect(clientID, clientSecret, slug string, publicURLs []string, st tokenStore) *githubConnect {
	return newDynamicGitHubConnect(&staticGitHubAppStore{
		cfg: &githubAppConfig{ClientID: clientID, ClientSecret: clientSecret, Slug: slug, Source: "secret"},
	}, publicURLs, st)
}

func newDynamicGitHubConnect(appStore githubAppStore, publicURLs []string, st tokenStore) *githubConnect {
	return &githubConnect{ //nolint:gosec // public GitHub OAuth endpoint URLs, not credentials
		appStore:     appStore,
		publicURLs:   publicURLs,
		webURL:       "https://github.com",
		authorizeURL: "https://github.com/login/oauth/authorize",
		tokenURL:     "https://github.com/login/oauth/access_token",
		apiURL:       "https://api.github.com",
		store:        st,
		client:       &http.Client{Timeout: 15 * time.Second},
		now:          time.Now,
	}
}

func stateKeyFromSecret(clientSecret string) []byte {
	// Derived from the client secret: every replica gets the same key without another secret to manage.
	m := hmac.New(sha256.New, []byte(clientSecret))
	m.Write([]byte("workspace-gateway github oauth state v1"))
	return m.Sum(nil)
}

func (g *githubConnect) activeConfig(ctx context.Context) (*githubAppConfig, error) {
	if g == nil || g.appStore == nil {
		return nil, nil
	}
	return g.appStore.LoadGitHubApp(ctx)
}

func (g *githubConnect) configured(ctx context.Context) bool {
	cfg, err := g.activeConfig(ctx)
	if err != nil {
		slog.Error("load github app config", "err", err)
		return false
	}
	return cfg != nil
}

// parsePublicURLs reads PUBLIC_URL: one or more comma-separated http(s) addresses, the default one first. Fails closed:
// one bad entry refuses them all.
func parsePublicURLs(list string) ([]string, error) {
	var urls []string
	for _, s := range strings.Split(list, ",") {
		s = strings.TrimSuffix(strings.TrimSpace(s), "/")
		u, err := url.Parse(s)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || s != u.Scheme+"://"+u.Host {
			return nil, fmt.Errorf("bad PUBLIC_URL entry %q: want https://host[:port]", s)
		}
		urls = append(urls, s)
	}
	return urls, nil
}

// pickPublicURL chooses the matching configured public URL for host, defaulting to publicURLs[0].
func pickPublicURL(publicURLs []string, host string) string {
	chosen := publicURLs[0]
	for _, p := range publicURLs {
		if u, err := url.Parse(p); err == nil && strings.EqualFold(u.Host, host) {
			chosen = p
		}
	}
	return chosen
}

// callbackURL is where GitHub sends the browser back: the address it is using now, so it returns to the same site.
// The Host header only chooses among publicURLs. An unknown host gets the default; a URL is never built from the request.
func callbackURL(publicURLs []string, host string) string {
	return pickPublicURL(publicURLs, host) + githubCallbackPath
}

// GitHub redirects to this exact path, which is registered on the GitHub App.
const githubCallbackPath = "/github/callback"

// installURL is GitHub's page for installing the app on any account or organization, "" when unconfigured or slug is unknown.
func (g *githubConnect) installURL(ctx context.Context) string {
	cfg, err := g.activeConfig(ctx)
	if err != nil || cfg == nil || cfg.Slug == "" {
		return ""
	}
	return "https://github.com/apps/" + url.PathEscape(cfg.Slug) + "/installations/new"
}

// newState returns exp||nonce plus an HMAC over the email and that payload: a callback is accepted only for the
// SSO user who started the flow, within stateTTL. GitHub's code is single-use, so no server-side state is kept.
func (g *githubConnect) newState(email string) string {
	cfg, _ := g.activeConfig(context.Background())
	if cfg == nil {
		return ""
	}
	return g.newStateWithSecret(email, cfg.ClientSecret)
}

func (g *githubConnect) newStateWithSecret(email, clientSecret string) string {
	p := make([]byte, 24)
	exp := g.now().Add(stateTTL).Unix()
	if exp < 0 {
		exp = 0
	}
	binary.BigEndian.PutUint64(p, uint64(exp))
	_, _ = rand.Read(p[8:])
	return base64.RawURLEncoding.EncodeToString(p) + "." + base64.RawURLEncoding.EncodeToString(macForSecret(clientSecret, email, p))
}

func macForSecret(clientSecret, email string, payload []byte) []byte {
	m := hmac.New(sha256.New, stateKeyFromSecret(clientSecret))
	m.Write([]byte(email))
	m.Write([]byte{0})
	m.Write(payload)
	return m.Sum(nil)
}

func (g *githubConnect) checkState(email, state string) error {
	cfg, _ := g.activeConfig(context.Background())
	if cfg == nil {
		return errors.New("github app is not configured")
	}
	return g.checkStateWithSecret(email, state, cfg.ClientSecret)
}

func (g *githubConnect) checkStateWithSecret(email, state, clientSecret string) error {
	ps, ms, ok := strings.Cut(state, ".")
	p, err1 := base64.RawURLEncoding.DecodeString(ps)
	m, err2 := base64.RawURLEncoding.DecodeString(ms)
	if !ok || err1 != nil || err2 != nil || len(p) != 24 || !hmac.Equal(m, macForSecret(clientSecret, email, p)) {
		return errors.New("state does not match this user")
	}
	exp := binary.BigEndian.Uint64(p)
	if exp > math.MaxInt64 || g.now().Unix() > int64(exp) {
		return errors.New("state expired")
	}
	return nil
}

func (g *githubConnect) serve(w http.ResponseWriter, r *http.Request, email, user string) {
	if r.Method != http.MethodGet {
		page(w, http.StatusMethodNotAllowed, "GET only.")
		return
	}
	cfg, err := g.activeConfig(r.Context())
	if err != nil {
		slog.Error("load github app config", "err", err)
		page(w, http.StatusServiceUnavailable, "Loading the GitHub App configuration failed. Try again in a minute.")
		return
	}
	if cfg == nil {
		githubPage(w, http.StatusServiceUnavailable, "GitHub is not configured",
			"No GitHub App is configured on this quark8s yet. Ask an admin to set it up under Admin → GitHub.", false)
		return
	}
	switch r.URL.Path {
	case githubPath:
		q := url.Values{"client_id": {cfg.ClientID}, "redirect_uri": {callbackURL(g.publicURLs, r.Host)}, "state": {g.newStateWithSecret(email, cfg.ClientSecret)}}
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, g.authorizeURL+"?"+q.Encode(), http.StatusFound) // no scope: app permissions apply
	case githubCallbackPath:
		g.callback(w, r, email, user, cfg)
	default:
		page(w, http.StatusNotFound, "Not found.")
	}
}

func (g *githubConnect) callback(w http.ResponseWriter, r *http.Request, email, user string, cfg *githubAppConfig) {
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		slog.Info("github authorize declined", "user", user, "error", e)
		githubPage(w, http.StatusBadRequest, "GitHub was not connected", "GitHub returned: "+e+".", true)
		return
	}
	if err := g.checkStateWithSecret(email, q.Get("state"), cfg.ClientSecret); err != nil {
		slog.Warn("github callback rejected", "user", user, "err", err)
		githubPage(w, http.StatusBadRequest, "GitHub was not connected", "This link is stale or was started by someone else.", true)
		return
	}
	ctx := r.Context()
	ts, err := g.exchange(ctx, cfg, q.Get("code"), callbackURL(g.publicURLs, r.Host))
	if err != nil {
		slog.Error("github code exchange", "user", user, "err", err)
		githubPage(w, http.StatusBadGateway, "GitHub was not connected", "The GitHub code could not be exchanged ("+err.Error()+").", true)
		return
	}
	u, probe, reached, blocked := g.probe(ctx, ts.Access)
	login := u.Login
	if err := g.store.SaveGitHub(ctx, user, u, ts); err != nil {
		slog.Error("store github token", "user", user, "err", err)
		githubPage(w, http.StatusInternalServerError, "GitHub was not connected", "Saving the authorization failed. Try again.", true)
		return
	}
	slog.Info("github connected", "user", user, "login", login, "probe", probe, "accounts", reached, "sso_blocked", blocked)
	if g.onConnect != nil && login != "" && login != "(unknown)" {
		go g.onConnect(user, login)
	}
	switch {
	case probe == probeNoInstall:
		g.notInstalledPage(w, ctx, login)
	case probe == probeSAML:
		githubPage(w, http.StatusOK, "GitHub connected, but blocked by single sign-on", "Signed in as "+login+". "+ssoHint(blocked), true)
	case probe == probeOK && len(blocked) > 0:
		githubPage(w, http.StatusOK, "GitHub connected",
			"Signed in as "+login+". git and gh in your workspace now act as you in "+strings.Join(reached, ", ")+". "+ssoHint(blocked), true)
	case probe == probeOK:
		githubPage(w, http.StatusOK, "GitHub connected",
			"Signed in as "+login+". git and gh in your workspace now act as you in "+strings.Join(reached, ", ")+". You can close this tab.", false)
	default:
		githubPage(w, http.StatusOK, "GitHub connected",
			"Signed in as "+login+". git and gh in your workspace now act as you. You can close this tab.", false)
	}
}

// notInstalledPage: the authorization worked, but the app is on no account the user can reach, so it opens no repositories.
func (g *githubConnect) notInstalledPage(w http.ResponseWriter, ctx context.Context, login string) {
	body := "<p>" + html.EscapeString("Signed in as "+login+", but the app isn't installed anywhere you have access to yet. "+
		"Install it on your account or an organization, and choose the repositories it may use.") + "</p>"
	if u := g.installURL(ctx); u != "" {
		body += `<p><a class="btn primary" href="` + html.EscapeString(u) + `">Install GitHub App</a></p>`
	}
	shell(w, http.StatusOK, "GitHub connected, app not installed", body)
}

// ssoHint covers orgs the token could not reach: SAML orgs need an active SSO session when the user authorizes.
func ssoHint(orgs []string) string {
	if len(orgs) == 0 { // GitHub blocked the list itself, so it named no org
		return "Your organization uses SAML single sign-on: sign in to it on GitHub, then connect again."
	}
	urls := make([]string, len(orgs))
	for i, o := range orgs {
		urls[i] = "https://github.com/orgs/" + o + "/sso"
	}
	return "To use " + strings.Join(orgs, ", ") + ", which requires SAML single sign-on, first sign in at " +
		strings.Join(urls, ", ") + ", then connect again."
}

func githubPage(w http.ResponseWriter, code int, title, msg string, retry bool) {
	body := "<p>" + html.EscapeString(msg) + "</p>"
	if retry {
		body += `<p><a class="btn" href="` + githubPath + `">Connect GitHub again</a></p>`
	}
	shell(w, code, title, body)
}

func (g *githubConnect) exchange(ctx context.Context, cfg *githubAppConfig, code, redirectURI string) (tokenSet, error) {
	if code == "" {
		return tokenSet{}, errors.New("no code")
	}
	form := url.Values{"client_id": {cfg.ClientID}, "client_secret": {cfg.ClientSecret}, "code": {code}, "redirect_uri": {redirectURI}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenSet{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := g.client.Do(req)
	if err != nil {
		return tokenSet{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return tokenSet{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	// Same response shape as github-credential-provider's parseTokenResponse. Errors never include the body.
	var t struct {
		AccessToken           string `json:"access_token"`
		ExpiresIn             int64  `json:"expires_in"`
		RefreshToken          string `json:"refresh_token"`
		RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
		Error                 string `json:"error"`
	}
	if err := json.Unmarshal(body, &t); err != nil {
		return tokenSet{}, errors.New("response is not JSON")
	}
	if t.Error != "" {
		return tokenSet{}, errors.New(t.Error)
	}
	if t.AccessToken == "" || t.RefreshToken == "" || t.ExpiresIn <= 0 || t.RefreshTokenExpiresIn <= 0 {
		return tokenSet{}, errors.New("no expiring access/refresh pair; the app must have user token expiration on")
	}
	now := g.now()
	return tokenSet{Access: t.AccessToken, Refresh: t.RefreshToken,
		AccessExp: now.Add(time.Duration(t.ExpiresIn) * time.Second), RefreshExp: now.Add(time.Duration(t.RefreshTokenExpiresIn) * time.Second)}, nil
}

const (
	probeOK        = "ok"
	probeSAML      = "saml"
	probeNoInstall = "no_installation"
	probeError     = "error"
)

// probe reports the GitHub login and, for every account or org the app is installed on that the user can see, whether
// the new token reaches it or SAML SSO blocks it. GitHub marks SAML-blocked responses with an X-GitHub-SSO header.
func (g *githubConnect) probe(ctx context.Context, tok string) (u ghUser, result string, reached, blocked []string) {
	if _, err := g.api(ctx, tok, "/user", &u); err != nil {
		return ghUser{Login: "(unknown)"}, probeError, nil, nil
	}
	var inst struct {
		Installations []struct {
			ID      int64 `json:"id"`
			Account struct {
				Login string `json:"login"`
			} `json:"account"`
		} `json:"installations"`
	}
	if saml, err := g.api(ctx, tok, "/user/installations?per_page=100", &inst); saml {
		return u, probeSAML, nil, nil
	} else if err != nil {
		return u, probeError, nil, nil
	}
	for _, i := range inst.Installations {
		var repos struct {
			TotalCount int `json:"total_count"`
		}
		saml, err := g.api(ctx, tok, "/user/installations/"+strconv.FormatInt(i.ID, 10)+"/repositories?per_page=1", &repos)
		switch {
		case saml:
			blocked = append(blocked, i.Account.Login)
		case err != nil:
			return u, probeError, reached, blocked
		default:
			reached = append(reached, i.Account.Login)
		}
	}
	switch {
	case len(reached) > 0:
		return u, probeOK, reached, blocked
	case len(blocked) > 0:
		return u, probeSAML, nil, blocked
	}
	return u, probeNoInstall, nil, nil
}

// api GETs path and decodes the JSON body into out. saml is true for a SAML SSO block.
func (g *githubConnect) api(ctx context.Context, tok, path string, out any) (saml bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.apiURL+path, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := g.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		saml = resp.Header.Get("X-GitHub-SSO") != "" || bytes.Contains(body, []byte("SAML"))
		return saml, fmt.Errorf("GET %s: HTTP %d", strings.SplitN(path, "?", 2)[0], resp.StatusCode)
	}
	return false, json.Unmarshal(body, out)
}

type pgTokenStore struct {
	db  *pgxpool.Pool
	box *sealed.Box
}

// SaveGitHub stores a fresh authorization as a new version: an in-flight refresh of the old one (conditional on the
// old version, github-credential-provider store.go) is then discarded, and any refresh lease is dropped.
func (p *pgTokenStore) SaveGitHub(ctx context.Context, user string, u ghUser, t tokenSet) error {
	pt, err := json.Marshal(map[string]string{"access_token": t.Access, "refresh_token": t.Refresh})
	if err != nil {
		return err
	}
	_, err = p.db.Exec(ctx, `INSERT INTO github_tokens (user_id, login, github_id, ciphertext, access_exp, refresh_exp)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (user_id) DO UPDATE SET login = excluded.login, github_id = excluded.github_id, ciphertext = excluded.ciphertext,
			access_exp = excluded.access_exp, refresh_exp = excluded.refresh_exp, version = github_tokens.version + 1,
			status = 'ok', lease_until = NULL, updated = now()`,
		user, u.Login, u.ID, p.box.Seal(sealed.GitHubToken, user, pt), t.AccessExp, t.RefreshExp)
	return err
}
