// workspace-gateway sits behind oauth2-proxy and forwards each signed-in user (HTTP and WebSocket) to their own Quark
// actor through atenet-router's CONNECT-TLS listener. Self-service create + pairing (/quark8s/*) is in onboard.go,
// GitHub OAuth onboarding (/github/*) in github.go, and idle suspend in idle.go.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"

	"shared/db"
	"shared/sealed"
	"shared/team"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// setupGitHub wires dynamic GitHub App config: what an admin set up at /quark8s/admin/github, falling back to the
// optional mounted Kubernetes Secret directory (GITHUB_APP_SECRET_DIR). Missing config at startup is normal; the gateway
// starts unconfigured and activates GitHub as soon as an admin sets it up or the secret appears.
func setupGitHub(pool *pgxpool.Pool, box *sealed.Box, secretDir string) (*githubConnect, error) {
	pub, err := parsePublicURLs(env("PUBLIC_URL", ""))
	if err != nil {
		return nil, err
	}
	return newDynamicGitHubConnect(newGitHubAppStore(pool, box, secretDir), pub, &pgTokenStore{db: pool, box: box}), nil
}

// registryFromEnv opens the install's database as TEAM.
func registryFromEnv(ctx context.Context) (*pgRegistry, team.ID, error) {
	id, err := team.Parse(os.Getenv("TEAM"))
	if err != nil {
		return nil, "", fmt.Errorf("TEAM: %w", err)
	}
	limit, err := strconv.Atoi(env("WORKSPACE_CAP", "10"))
	if err != nil {
		return nil, "", errors.New("bad WORKSPACE_CAP")
	}
	pool, err := db.Open(ctx)
	if err != nil {
		return nil, "", err
	}
	return &pgRegistry{db: pool, team: id, limit: limit, now: time.Now, bedrock: os.Getenv("BEDROCK_ENABLED") == "true"}, id, nil
}

// provisionerFromEnv is the ate-api client. d's CA is also ate-api's: the same servicedns signer.
func provisionerFromEnv(d *routerDialer) (*ateProvisioner, error) {
	pairPort, err := strconv.Atoi(env("PAIRING_PORT", "8081"))
	if err != nil {
		return nil, errors.New("bad PAIRING_PORT")
	}
	return &ateProvisioner{
		addr:        env("ATE_API_ADDR", "api.ate-system.svc:443"),
		serverName:  env("ATE_API_SERVER_NAME", "api.ate-system.svc"),
		caFile:      env("ATE_API_CA", d.caFile),
		tokenFile:   env("ATE_API_TOKEN", "/var/run/ate-api/token"),
		templateDir: env("WORKSPACE_TEMPLATE_DIR", "/etc/workspace-gateway"),
		egressFile:  env("WORKSPACE_EGRESS_POLICY", "/etc/workspace-gateway/egress-policy.yaml"),
		pairPort:    pairPort,
		pair:        &http.Client{Transport: &http.Transport{DialContext: d.DialContext}, Timeout: 2 * time.Minute},
		pollEvery:   2 * time.Second,
	}, nil
}

// idleFromEnv reads IDLE_TIMEOUT (default 30m; 0 turns idle suspend off), IDLE_TIMEOUT_MAX (4h, the ceiling for
// users' choices) and IDLE_CHECK_EVERY (1m; also how often evictions are checked, so at most 5m of the 30-minute window).
func idleFromEnv() (idleConfig, error) {
	var c idleConfig
	var errs []error
	for _, v := range []struct {
		name, def string
		to        *time.Duration
	}{
		{"IDLE_TIMEOUT", "30m", &c.def},
		{"IDLE_TIMEOUT_MAX", "4h", &c.max},
		{"IDLE_CHECK_EVERY", "1m", &c.every},
		{"SSO_STALE_AFTER", "24h", &c.ssoStaleAfter},
	} {
		d, err := time.ParseDuration(env(v.name, v.def))
		if err != nil || d < 0 {
			errs = append(errs, fmt.Errorf("bad %s", v.name))
		}
		*v.to = d
	}
	if c.every < 10*time.Second || c.every > 5*time.Minute {
		errs = append(errs, errors.New("IDLE_CHECK_EVERY must be 10s to 5m"))
	}
	if c.def > 0 && c.max < c.def {
		errs = append(errs, errors.New("IDLE_TIMEOUT_MAX must be at least IDLE_TIMEOUT"))
	}
	return c, errors.Join(errs...)
}

func routerDialerFromEnv(resumeWait time.Duration) (*routerDialer, error) {
	d := &routerDialer{
		addr:       env("ROUTER_ADDR", "atenet-router.ate-system.svc:8444"),
		serverName: env("ROUTER_SERVER_NAME", "atenet-router.ate-system.svc"),
		certFile:   env("ROUTER_CLIENT_CERT", "/var/run/router-client/credential-bundle.pem"),
		caFile:     env("ROUTER_CA", "/var/run/router-client/router-ca.pem"),
		resumeWait: resumeWait,
	}
	if _, err := d.tlsConfig(); err != nil { // fail fast on a missing projected volume
		return nil, fmt.Errorf("router tls: %w", err)
	}
	return d, nil
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if len(os.Args) > 1 { // the same image runs the SSH gateway (ssh_gateway.go) and the fleet commands (migrate.go)
		var err error
		switch cmd := os.Args[1]; cmd {
		case "ssh":
			err = sshMain()
		case "migrate", "suspend":
			err = fleetMain(cmd, os.Args[2:])
		default:
			err = errors.New("unknown command")
		}
		if err != nil {
			slog.Error("command failed", "command", os.Args[1], "err", err)
			os.Exit(1)
		}
		return
	}
	port, err := strconv.Atoi(env("ACTOR_PORT", "8080"))
	if err != nil {
		slog.Error("bad ACTOR_PORT")
		os.Exit(2)
	}
	resumeWait, err := time.ParseDuration(env("RESUME_WAIT", "90s"))
	if err != nil {
		slog.Error("bad RESUME_WAIT")
		os.Exit(2)
	}
	d, err := routerDialerFromEnv(resumeWait)
	if err != nil {
		slog.Error("router", "err", err)
		os.Exit(1)
	}
	prov, err := provisionerFromEnv(d)
	if err != nil {
		slog.Error("provisioner", "err", err)
		os.Exit(2)
	}
	box, err := sealed.Load(env("ENCRYPTION_KEYS", "/var/run/encryption/keys"))
	if err != nil {
		slog.Error("encryption keys", "err", err)
		os.Exit(2)
	}
	reg, id, err := registryFromEnv(context.Background())
	if err != nil {
		slog.Error("registry", "err", err)
		os.Exit(1)
	}
	pool := reg.db
	defer pool.Close()
	if err := db.Migrate(context.Background(), pool, db.Roles{Credentials: os.Getenv("DB_CREDENTIALS_ROLE"),
		SSH: os.Getenv("DB_SSH_ROLE"), Bedrock: os.Getenv("DB_BEDROCK_ROLE")}); err != nil {
		slog.Error("database migration", "err", err)
		os.Exit(1)
	}
	d.revert = prov.Revert
	g := newGateway(env("EMAIL_HEADER", "X-Forwarded-Email"), reg, prov, port, d)
	g.team = id
	g.waker = prov // waking.go: wake suspended workspaces with a status page instead of a held request
	g.templateDir = prov.templateDir
	g.liveTemplate = func(ctx context.Context, ref actorRef) (string, error) {
		a, err := prov.Actor(ctx, ref)
		return a.GetActorTemplate().GetName(), err
	}
	g.upgrader = prov
	if g.changes, err = loadChangelog(prov.templateDir); err != nil { // dashboard.go: versions without notes
		slog.Error("changelog", "err", err)
	}
	if g.personas, err = loadPersonas(prov.templateDir, envDefaultPersona()); err != nil {
		slog.Error("personas", "err", err)
		os.Exit(2)
	}
	g.bedrockGroups = parseAdminGroups(os.Getenv("BEDROCK_GROUPS"))
	if g.teams, err = parseTeams(os.Getenv("PERSONA_GROUPS"), g.personas); err != nil {
		slog.Error("personas", "err", err)
		os.Exit(2)
	}
	g.groupsHeader = env("GROUPS_HEADER", g.groupsHeader)
	if g.idToken, err = idTokenCheckFromEnv(); err != nil { // idtoken.go
		slog.Error("id token check", "err", err)
		os.Exit(2)
	}
	g.admins = parseAdminGroups(env("ADMIN_GROUPS", defaultAdminGroups))
	g.signIn = parseAdminGroups(os.Getenv("SIGN_IN_GROUPS"))
	g.multi = parseAdminGroups(env("MULTI_WORKSPACE_GROUPS", defaultMultiWorkspaceGroups))
	if v := os.Getenv("PROMETHEUS_URL"); v != "" {
		prom, err := newPromClient(v, id, env("POD_NAMESPACE", "default"))
		if err != nil {
			slog.Error("prometheus", "err", err)
			os.Exit(2)
		}
		g.resources = newResourceSource(prom)
		if err := json.Unmarshal([]byte(env("NODE_USD_PER_HOUR", "{}")), &g.resources.nodeUSDPerHour); err != nil {
			slog.Error("bad NODE_USD_PER_HOUR", "err", err)
			os.Exit(2)
		}
	}
	if os.Getenv("PUBLIC_URL") != "" {
		if g.github, err = setupGitHub(pool, box, os.Getenv("GITHUB_APP_SECRET_DIR")); err != nil {
			slog.Error("github", "err", err)
			os.Exit(1)
		}
	}
	keys := func(kind string) apiKeyStore { return &pgAPIKeys{kind: kind, db: pool, box: box} }
	g.bob, g.kiro, g.openrouter = keys(sealed.BobKey), keys(sealed.KiroKey), keys(sealed.OpenRouterKey)
	g.anthropic, g.openai = keys(sealed.AnthropicKey), keys(sealed.OpenAIKey)
	g.sshKeys = &pgSSHKeyStore{db: pool, box: box, now: time.Now}
	g.fetchGHKeys = newGitHubKeyFetcher("https://api.github.com", nil)
	g.actorRunning = func(ctx context.Context, ref actorRef) (bool, error) {
		st, err := prov.ActorState(ctx, ref)
		return st == ateapi.ActorState_ACTOR_STATE_RUNNING, err
	}
	if g.github != nil {
		g.github.onConnect = func(user, _ string) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			ws, err := reg.LookupUser(ctx, user)
			if err != nil || ws == nil || ws.Status != statusReady || !ws.SSHGitHubPull {
				return
			}
			cfg, err := g.sshKeys.LoadSSHKeys(ctx, ws.User)
			if err != nil {
				return
			}
			manual, err := ValidateAuthorizedKeys(strings.Join(cfg.ManualKeys, "\n"))
			if err != nil {
				return
			}
			_, _, _, _ = g.syncSSHKeysToWorkspace(ctx, ws, manual, true, true)
		}
	}
	// Who may use SSH, and where (ssh_policy.go). The SSH gateway itself is another Deployment (ssh_gateway.go).
	if g.sshMode, err = parseSSHMode(os.Getenv("SSH_ACCESS")); err != nil {
		slog.Error("ssh", "err", err)
		os.Exit(2)
	}
	g.sshHost, g.sshPort, g.sshPolicy = os.Getenv("SSH_HOST"), env("SSH_PORT", "22"), reg
	// Unset until the VPC-level VPN gives the apps a private path to workspaces.
	g.appHost = os.Getenv("APP_WORKSPACE_HOST")
	// /quark8s/admin (admin.go) always runs; it shows Bedrock spend too with the slipway-bedrock add-on.
	dl, err := strconv.ParseFloat(env("DEFAULT_DAILY_LIMIT_USD", "10"), 64)
	if err != nil {
		slog.Error("bad DEFAULT_DAILY_LIMIT_USD")
		os.Exit(2)
	}
	g.admin = &adminSource{db: pool, bedrock: os.Getenv("BEDROCK_ENABLED") == "true",
		cap: reg.limit, defaultLimit: dl, now: time.Now, templateDir: prov.templateDir, actor: prov.Actor}

	idle, err := idleFromEnv()
	if err != nil {
		slog.Error("idle", "err", err)
		os.Exit(2)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	// The controller always runs: with idle suspend off it still suspends evicted workspaces (idle.go).
	if idle.def > 0 {
		g.idle = &idle
	}
	host, _ := os.Hostname()
	ctl := &idleController{cfg: idle, actors: prov, log: g.log, holder: host, now: time.Now,
		store: &pgIdleStore{db: pool, team: id, now: time.Now}}
	if g.sshMode != sshDisabled {
		ctl.onAwake = g.pushSSHKeysOnWake
	}
	ctlDone := make(chan struct{})
	go func() { defer close(ctlDone); ctl.run(ctx) }()

	// No WriteTimeout/ReadTimeout: WebSockets and streamed turns are long-lived.
	srv := &http.Server{Addr: env("LISTEN_ADDR", ":8080"), Handler: g, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
		<-ch
		stop() // the idle controller: it releases its lease, so the other replica takes over at its next tick
		select {
		case <-ctlDone:
		case <-time.After(5 * time.Second):
		}
		// Shutdown does not wait for upgraded (WebSocket) connections; clients reconnect to the other replica.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	slog.Info("listening", "addr", srv.Addr, "router", d.addr, "team", id, "workspace_cap", reg.limit, "email_header", g.emailHeader,
		"github", g.github != nil, "app_host", g.appHost, "ssh_access", g.sshMode,
		"id_token_enforce", g.idToken.enforce, "idle_timeout", idle.def, "idle_timeout_max", idle.max, "sso_stale_after", idle.ssoStaleAfter)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		slog.Error("serve", "err", err)
		os.Exit(1)
	}
	<-drained
}
