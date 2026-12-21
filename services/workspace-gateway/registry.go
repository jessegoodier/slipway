package main

// Workspace registry: users, their workspaces (the main one, and an admin's extra ones, extra.go), SSO visitors without
// a workspace, and the request log. The tables are in services/shared/db/migrations.

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"shared/db"
	"shared/sealed"
	"shared/team"
)

const (
	statusCreating = "creating"
	statusReady    = "ready"
	statusFailed   = "failed"
	// statusUpdating is set by `workspace-gateway migrate` or for a user's own update (dashboard.go), while it
	// suspends and repoints the actor (ws_detail: the step);
	// the gateway shows a status page instead of proxying, so a reconnect can't resume the actor mid-update.
	statusUpdating = "updating"
	actorName      = "workspace"
	// An "updating" record older than this is a script that died before setting it back; serve the workspace again.
	staleUpdate = 30 * time.Minute
)

var (
	errFull      = errors.New("workspace cap reached")
	errNameTaken = errors.New("workspace name taken")
)

type workspace struct {
	workspaceConfig
	User    string // users.id; their atespace is <team>-u-<User>
	Name    string // an extra workspace's name (extra.go); "" for the user's main workspace
	Email   string // the owner's SSO email
	Ref     actorRef
	Status  string
	Detail  string
	Persona string // template the workspace was created from (persona.go); defaultPersona when never recorded
	Groups  string // the user's SSO groups when last seen (groupList); "" before the first visit that recorded them
	Updated time.Time
	// Saved git identity (empty: never saved) and the GitHub account it defaults to.
	GitName, GitEmail, GitHubLogin string
	GitHubID                       int64
	BobKeySaved                    time.Time     // when the Bob API key was saved (bob.go); zero: none
	KiroKeySaved                   time.Time     // when the Kiro API key was saved (kiro.go); zero: none
	OpenRouterKeySaved             time.Time     // when the OpenRouter API key was saved (openrouter.go); zero: none
	AnthropicKeySaved              time.Time     // when the Anthropic API key was saved (anthropic.go); zero: none
	OpenAIKeySaved                 time.Time     // when the OpenAI API key was saved (openai.go); zero: none
	IdleTimeout                    time.Duration // the user's idle timeout (idle.go); 0: IDLE_TIMEOUT
	DailyLimitUSD                  float64       // the user's Bedrock daily limit (bedrock-finops-proxy); 0: the default
	IdleSuspended                  time.Time     // last idle suspend; zero: never
	SSOSeen                        time.Time     // last corporate SSO visit (oauth2-proxy); zero: never recorded
	// SSH authorized_keys metadata (ssh_keys.go); the manual keys themselves are sealed.
	SSHGitHubPull  bool
	SSHManualFPs   []string
	SSHGitHubFPs   []string
	SSHKeysCount   int
	SSHKeysUpdated time.Time
	SSHKeysSyncAt  time.Time
	SSHKeysPending bool
	SSHAccess      string // an admin's switch for this user (ssh_policy.go): sshUserOn, sshUserOff, "" follows their groups
	// Extras are the names of the user's extra workspaces; read each with registry.Extra.
	Extras []string
}

type requestLog struct {
	User, Email, Action, Result, Detail string
	Ref                                 actorRef
	WorkerPod, Node                     string
}

type registry interface {
	Lookup(ctx context.Context, email string) (*workspace, error)    // nil, nil: no workspace
	LookupUser(ctx context.Context, user string) (*workspace, error) // by id; nil, nil: none
	// Claim reserves a workspace for email (new = true), or returns the one it already has.
	// persona is stored for a new workspace only; an existing one keeps its own.
	Claim(ctx context.Context, email, persona string, cfg workspaceConfig) (ws *workspace, isNew bool, err error)
	// Retry moves a failed (or stale creating) workspace back to creating; false if someone else already did.
	Retry(ctx context.Context, user string, staleBefore time.Time) (bool, error)
	SetStatus(ctx context.Context, user, status, detail string) error
	// BeginUpdate marks the user's workspace name ("" the main one) updating with detail, only while it is ready (or
	// updating since before staleBefore: an update whose replica died). False: it isn't, e.g. a second click got there first.
	BeginUpdate(ctx context.Context, user, name, detail string, staleBefore time.Time) (bool, error)
	FinishUpdate(ctx context.Context, user, name, ui string, switching bool) error
	SetGitIdentity(ctx context.Context, user, name, email string) error
	// SetGroups records the user's SSO groups (a groupList) for the admin page.
	SetGroups(ctx context.Context, user, groups string) error
	// SetIdleTimeout saves the user's idle timeout; 0 goes back to the default.
	SetIdleTimeout(ctx context.Context, user string, d time.Duration) error
	// SetSSOSeen records the user's latest corporate SSO visit (at most once per hour; idle.go).
	SetSSOSeen(ctx context.Context, user string, at time.Time) error
	// SetVisitorSeen records an SSO visit by email, which has no workspace, and its groups (a groupList; "": not sent).
	SetVisitorSeen(ctx context.Context, email, groups string, at time.Time) error
	// ClaimExtra reserves name (validWorkspaceName) for owner's new extra workspace with persona: errNameTaken, errFull.
	ClaimExtra(ctx context.Context, owner *workspace, name, persona string, cfg workspaceConfig) (*workspace, error)
	// Extra reads owner's extra workspace name; nil, nil when there is none.
	Extra(ctx context.Context, owner *workspace, name string) (*workspace, error)
	SetExtraStatus(ctx context.Context, user, name, status, detail string) error
	// DeleteExtra forgets it, which frees its name and its WORKSPACE_CAP slot.
	DeleteExtra(ctx context.Context, user, name string) error
	Log(ctx context.Context, e requestLog) error
}

var notLabel = regexp.MustCompile(`[^a-z0-9]+`)

// userIDs are the candidate ids for email: its local part as a DNS label ("jane.doe" -> "jane-doe"), then -2 .. -9
// when another address already owns that id (a.b@ and a-b@ map to the same label).
func userIDs(email string) []string {
	local, _, _ := strings.Cut(email, "@")
	base := strings.Trim(notLabel.ReplaceAllString(strings.ToLower(local), "-"), "-")
	if len(base) > team.MaxUser {
		base = strings.TrimRight(base[:team.MaxUser], "-")
	}
	if base == "" {
		base = "user"
	}
	ids := []string{base}
	for i := 2; i <= 9; i++ {
		ids = append(ids, base+"-"+strconv.Itoa(i))
	}
	return ids
}

// pgRegistry is the registry in the install's database.
type pgRegistry struct {
	db    *pgxpool.Pool
	team  team.ID
	limit int // WORKSPACE_CAP
	now   func() time.Time
	// bedrock: the team has Bedrock (BEDROCK_ENABLED). Without it every workspace reads as not granted, so the next update
	// takes Bedrock out of one that was. Its record keeps the grant, for when the team has Bedrock again.
	bedrock bool
}

var errNoWorkspace = errors.New("registry: no such workspace")

// one runs a statement that must change exactly one row, else it returns errNoWorkspace.
func one(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) error {
	ok, err := changed(ctx, pool, sql, args...)
	if err == nil && !ok {
		return errNoWorkspace
	}
	return err
}

// changed runs a conditional statement and reports whether its WHERE matched.
func changed(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) (bool, error) {
	tag, err := pool.Exec(ctx, sql, args...)
	return err == nil && tag.RowsAffected() > 0, err
}

// checkRef refuses a workspace that is not the user's own in this team. Every read passes through it, so a bad row can't
// make this gateway act on another team's actor, which Substrate would let it do.
func (d *pgRegistry) checkRef(user string, ref actorRef) error {
	if owner, ok := d.team.UserOf(ref.atespace); !ok || owner != user || !dnsLabel.MatchString(ref.name) {
		return errors.New("registry: workspace of " + user + " is not in their atespace")
	}
	return nil
}

func (d *pgRegistry) Lookup(ctx context.Context, email string) (*workspace, error) {
	return d.user(ctx, "u.email = $1", email)
}

func (d *pgRegistry) LookupUser(ctx context.Context, user string) (*workspace, error) {
	return d.user(ctx, "u.id = $1", user)
}

// user reads the main workspace of the user where (a condition on $1) finds; nil, nil when there is none.
func (d *pgRegistry) user(ctx context.Context, where, arg string) (*workspace, error) {
	ws := &workspace{}
	var idleMin int
	var ssoSeen, idleSuspended, sshUpdated, sshSynced db.Time
	var kinds []string
	var saved []time.Time
	err := d.db.QueryRow(ctx, `SELECT u.id, u.email, u.sso_groups, u.sso_seen, u.git_name, u.git_email, u.idle_timeout_min,
			u.daily_limit_usd, u.ssh_access,
			w.atespace, w.actor, w.status, w.status_changed, w.detail, w.persona, w.orchestrator, w.bedrock, w.idle_suspended,
			coalesce(g.login, ''), coalesce(g.github_id, 0),
			coalesce(k.github_pull, false), coalesce(k.manual_fingerprints, '{}'), coalesce(k.github_fingerprints, '{}'),
			coalesce(k.total, 0), k.updated, k.synced, coalesce(k.pending, false),
			ARRAY(SELECT name FROM workspaces x WHERE x.user_id = u.id AND x.name <> '' ORDER BY name),
			ARRAY(SELECT kind FROM api_keys a WHERE a.user_id = u.id ORDER BY kind),
			ARRAY(SELECT a.saved FROM api_keys a WHERE a.user_id = u.id ORDER BY kind)
		FROM users u JOIN workspaces w ON w.user_id = u.id AND w.name = ''
			LEFT JOIN github_tokens g ON g.user_id = u.id LEFT JOIN ssh_keys k ON k.subject = u.id
		WHERE `+where, arg).Scan(&ws.User, &ws.Email, &ws.Groups, &ssoSeen, &ws.GitName, &ws.GitEmail, &idleMin,
		&ws.DailyLimitUSD, &ws.SSHAccess,
		&ws.Ref.atespace, &ws.Ref.name, &ws.Status, &ws.Updated, &ws.Detail, &ws.Persona, &ws.Orchestrator, &ws.Bedrock, &idleSuspended,
		&ws.GitHubLogin, &ws.GitHubID,
		&ws.SSHGitHubPull, &ws.SSHManualFPs, &ws.SSHGitHubFPs, &ws.SSHKeysCount, &sshUpdated, &sshSynced, &ws.SSHKeysPending,
		&ws.Extras, &kinds, &saved)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ws.Bedrock = ws.Bedrock && d.bedrock
	ws.IdleTimeout = time.Duration(idleMin) * time.Minute
	ws.SSOSeen, ws.IdleSuspended, ws.SSHKeysUpdated, ws.SSHKeysSyncAt = ssoSeen.Time, idleSuspended.Time, sshUpdated.Time, sshSynced.Time
	for i, kind := range kinds {
		switch kind {
		case sealed.BobKey:
			ws.BobKeySaved = saved[i]
		case sealed.KiroKey:
			ws.KiroKeySaved = saved[i]
		case sealed.OpenRouterKey:
			ws.OpenRouterKeySaved = saved[i]
		case sealed.AnthropicKey:
			ws.AnthropicKeySaved = saved[i]
		case sealed.OpenAIKey:
			ws.OpenAIKeySaved = saved[i]
		}
	}
	d.recoverStale(ws)
	if err := d.checkRef(ws.User, ws.Ref); err != nil {
		return nil, err
	}
	return ws, nil
}

// recoverStale serves a workspace again whose update died (staleUpdate).
func (d *pgRegistry) recoverStale(ws *workspace) {
	if ws.Status == statusUpdating && d.now().Sub(ws.Updated) > staleUpdate {
		ws.Status = statusReady
	}
}

// claim runs f, which adds a workspace, if the cap allows one more. One claim runs at a time across replicas.
func (d *pgRegistry) claim(ctx context.Context, f func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, d.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE workspaces IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		if err := f(tx); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspaces`).Scan(&n); err != nil {
			return err
		}
		if n > d.limit {
			return errFull // and roll back
		}
		return nil
	})
}

func insertWorkspace(ctx context.Context, tx pgx.Tx, ws *workspace) error {
	_, err := tx.Exec(ctx, `INSERT INTO workspaces (user_id, name, atespace, actor, status, status_changed, persona, orchestrator, bedrock)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		ws.User, ws.Name, ws.Ref.atespace, ws.Ref.name, ws.Status, ws.Updated, ws.Persona, ws.Orchestrator, ws.Bedrock)
	return err
}

func (d *pgRegistry) Claim(ctx context.Context, email, persona string, cfg workspaceConfig) (*workspace, bool, error) {
	var ws *workspace
	isNew := false
	err := d.claim(ctx, func(tx pgx.Tx) error {
		var exists bool // a double click, or another replica
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM users WHERE email = $1)`, email).Scan(&exists); err != nil || exists {
			return err
		}
		for _, id := range userIDs(email) {
			tag, err := tx.Exec(ctx, `INSERT INTO users (id, email) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`, id, email)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				continue // another address owns this id
			}
			isNew = true
			ws = &workspace{User: id, Email: email, Ref: actorRef{d.team.Atespace(id), actorName}, Status: statusCreating, Persona: persona,
				workspaceConfig: cfg, Updated: d.now()}
			return insertWorkspace(ctx, tx, ws)
		}
		return errors.New("registry: no free user id for " + email)
	})
	if err != nil {
		return nil, false, err
	}
	if !isNew {
		ws, err = d.Lookup(ctx, email)
	}
	return ws, isNew, err
}

func (d *pgRegistry) Retry(ctx context.Context, user string, staleBefore time.Time) (bool, error) {
	return changed(ctx, d.db, `UPDATE workspaces SET status = 'creating', status_changed = $2, detail = ''
		WHERE user_id = $1 AND name = '' AND (status = 'failed' OR (status = 'creating' AND status_changed < $3))`, user, d.now(), staleBefore)
}

func (d *pgRegistry) SetStatus(ctx context.Context, user, status, detail string) error {
	return d.SetExtraStatus(ctx, user, "", status, detail)
}

func (d *pgRegistry) SetExtraStatus(ctx context.Context, user, name, status, detail string) error {
	return one(ctx, d.db, `UPDATE workspaces SET status = $3, detail = $4, status_changed = $5 WHERE user_id = $1 AND name = $2`,
		user, name, status, detail, d.now())
}

func (d *pgRegistry) BeginUpdate(ctx context.Context, user, name, detail string, staleBefore time.Time) (bool, error) {
	return changed(ctx, d.db, `UPDATE workspaces SET status = 'updating', detail = $3, status_changed = $4
		WHERE user_id = $1 AND name = $2 AND (status = 'ready' OR (status = 'updating' AND status_changed < $5))`,
		user, name, detail, d.now(), staleBefore)
}

// FinishUpdate publishes the new orchestrator and the ready status together, only after the actor was repointed. When
// switching, the old app's scheduled wake goes: it belongs only to that app.
func (d *pgRegistry) FinishUpdate(ctx context.Context, user, name, ui string, switching bool) error {
	return one(ctx, d.db, `UPDATE workspaces SET orchestrator = $3, status = 'ready', detail = '', status_changed = $4,
		wake_at = CASE WHEN $5 THEN NULL ELSE wake_at END WHERE user_id = $1 AND name = $2 AND status = 'updating'`,
		user, name, ui, d.now(), switching)
}

// Users are the ids of everyone with a workspace (migrate.go).
func (d *pgRegistry) Users(ctx context.Context) ([]string, error) {
	rows, err := d.db.Query(ctx, `SELECT id FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// SetPersona records the persona a workspace was moved to.
func (d *pgRegistry) SetPersona(ctx context.Context, user, name, persona string) error {
	return one(ctx, d.db, `UPDATE workspaces SET persona = $3 WHERE user_id = $1 AND name = $2`, user, name, persona)
}

func (d *pgRegistry) SetGitIdentity(ctx context.Context, user, name, email string) error {
	return one(ctx, d.db, `UPDATE users SET git_name = $2, git_email = $3 WHERE id = $1`, user, name, email)
}

func (d *pgRegistry) SetGroups(ctx context.Context, user, groups string) error {
	return one(ctx, d.db, `UPDATE users SET sso_groups = $2, sso_groups_seen = $3 WHERE id = $1`, user, groups, d.now())
}

func (d *pgRegistry) SetIdleTimeout(ctx context.Context, user string, t time.Duration) error {
	return one(ctx, d.db, `UPDATE users SET idle_timeout_min = $2 WHERE id = $1`, user, int(t/time.Minute))
}

func (d *pgRegistry) SetSSOSeen(ctx context.Context, user string, at time.Time) error {
	return one(ctx, d.db, `UPDATE users SET sso_seen = $2 WHERE id = $1`, user, at)
}

func (d *pgRegistry) SetVisitorSeen(ctx context.Context, email, groups string, at time.Time) error {
	_, err := d.db.Exec(ctx, `INSERT INTO visitors (email, sso_seen, sso_groups, sso_groups_seen)
		VALUES ($1, $2, $3, CASE WHEN $3 <> '' THEN $2::timestamptz END)
		ON CONFLICT (email) DO UPDATE SET sso_seen = excluded.sso_seen,
			sso_groups = CASE WHEN $3 <> '' THEN excluded.sso_groups ELSE visitors.sso_groups END,
			sso_groups_seen = coalesce(excluded.sso_groups_seen, visitors.sso_groups_seen)`, email, at, groups)
	return err
}

func (d *pgRegistry) ClaimExtra(ctx context.Context, owner *workspace, name, persona string, cfg workspaceConfig) (*workspace, error) {
	ws := &workspace{User: owner.User, Email: owner.Email, Name: name, Ref: actorRef{owner.Ref.atespace, name}, Status: statusCreating,
		Persona: persona, workspaceConfig: cfg, Updated: d.now()}
	if err := d.checkRef(ws.User, ws.Ref); err != nil {
		return nil, err
	}
	err := d.claim(ctx, func(tx pgx.Tx) error { return insertWorkspace(ctx, tx, ws) })
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" { // unique_violation
		return nil, errNameTaken
	}
	if err != nil {
		return nil, err
	}
	return ws, nil
}

func (d *pgRegistry) Extra(ctx context.Context, owner *workspace, name string) (*workspace, error) {
	if name == "" { // the main workspace is not an extra one
		return nil, nil
	}
	ws := &workspace{User: owner.User, Email: owner.Email, Name: name}
	var idleSuspended db.Time
	err := d.db.QueryRow(ctx, `SELECT atespace, actor, status, status_changed, detail, persona, orchestrator, bedrock, idle_suspended
		FROM workspaces WHERE user_id = $1 AND name = $2`, owner.User, name).Scan(&ws.Ref.atespace, &ws.Ref.name, &ws.Status, &ws.Updated,
		&ws.Detail, &ws.Persona, &ws.Orchestrator, &ws.Bedrock, &idleSuspended)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ws.Bedrock = ws.Bedrock && d.bedrock
	ws.IdleSuspended = idleSuspended.Time
	d.recoverStale(ws)
	if err := d.checkRef(ws.User, ws.Ref); err != nil {
		return nil, err
	}
	return ws, nil
}

func (d *pgRegistry) DeleteExtra(ctx context.Context, user, name string) error {
	return one(ctx, d.db, `DELETE FROM workspaces WHERE user_id = $1 AND name = $2 AND name <> ''`, user, name)
}

func (d *pgRegistry) Log(ctx context.Context, e requestLog) error {
	_, err := d.db.Exec(ctx, `INSERT INTO requests (at, user_id, email, action, result, detail, atespace, actor, worker_pod, node)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		d.now(), e.User, e.Email, e.Action, e.Result, e.Detail, e.Ref.atespace, e.Ref.name, e.WorkerPod, e.Node)
	return err
}
