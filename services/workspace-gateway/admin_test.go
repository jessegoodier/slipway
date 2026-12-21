package main

import (
	"context"
	"encoding/json"
	"net/http"
	"shared/db/dbtest"
	"strings"
	"testing"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

func TestAdminDashboard(t *testing.T) {
	now := time.Date(2026, 11, 18, 15, 0, 0, 0, time.UTC)
	pool := dbtest.New(t)
	exec := func(sql string, args ...any) { t.Helper(); dbtest.Exec(t, pool, sql, args...) }
	seedUser(t, pool, "jesse") // stored persona base is stale: the live template says engineering
	exec(`UPDATE users SET email = 'admin@example.com', daily_limit_usd = 25, sso_groups = 'aaa_everyone,quark8s_admins', sso_groups_seen = $1`, now.Add(-2*time.Minute))
	exec(`INSERT INTO github_tokens (user_id, login, github_id, ciphertext, access_exp, refresh_exp) VALUES ('jesse', 'octocat', 1, 'SEALED', $1, $1)`, now)
	seedUser(t, pool, "jane")
	exec(`UPDATE users SET sso_groups = 'quark8s_admins' WHERE id = 'jane'`)
	exec(`UPDATE workspaces SET status = 'failed', detail = '<script>boom</script>' WHERE user_id = 'jane'`)
	seedExtra(t, pool, "jane", "kc-eng", "engineering")
	seedUser(t, pool, "nogroups")
	exec(`INSERT INTO visitors VALUES ('new@example.org', $1, 'quark8s_users', $1), ('jane@example.org', $1, 'stale_group', $1)`, now.Add(-30*time.Second))
	exec(`INSERT INTO bedrock_spend VALUES ('jesse', '2026-11-18', 1.5), ('jesse', '2026-11-17', 2)`)
	exec(`INSERT INTO bedrock_activity VALUES ('acme-u-jesse', 'workspace', 1, $1), ('acme-u-jane', 'workspace', 3, $2)`, now.Add(-time.Minute), now.Add(-24*time.Hour))
	for _, l := range []struct {
		at                    string
		usd                   float64
		model                 string
		status                int
		input, cacheRead, out int
	}{
		{"2026-11-01T10:00:00Z", 100, "claude-opus-5-5", 200, 0, 0, 0}, // before the window
		{"2026-11-17T10:00:00Z", 2, "claude-sonnet-5-5", 200, 10, 90, 1234},
		{"2026-11-18T10:00:00Z", 1.5, "claude-opus-5-5", 500, 0, 0, 0},
	} {
		exec(`INSERT INTO bedrock_ledger (at, user_id, actor, actor_uid, model_id, request_id, cost_usd, pricing_version, status, input_tokens, cache_read_tokens, output_tokens)
			VALUES ($1::text::timestamptz, 'jesse', 'acme-u-jesse/workspace', '', $2, '', $3, '', $4, $5, $6, $7)`, l.at, l.model, l.usd, l.status, l.input, l.cacheRead, l.out)
	}
	exec(`INSERT INTO requests (at, user_id, email, action, result, detail) VALUES
		('2026-11-18T09:00:00Z', 'jane', 'jane@example.org', 'create', 'failed', 'x'), ('2026-11-18T11:00:00Z', '-', 'late@example.org', 'create', 'full', '')`)
	reg := newMemRegistry(nil)
	g := newGateway("X-Forwarded-Email", reg, &fakeProv{}, 8080, nil)
	g.personas = &personaSet{names: []string{"base", "engineering"}, def: "base"}
	g.teams = teams{{"quark8s_admins", "engineering"}}
	g.admin = &adminSource{db: pool, bedrock: true, cap: 4,
		defaultLimit: 10, now: func() time.Time { return now }, templateDir: testTemplates,
		actor: func(_ context.Context, ref actorRef) (*ateapi.Actor, error) {
			if ref.atespace == "acme-u-jane" {
				return &ateapi.Actor{ActorTemplate: &ateapi.ObjectRef{Name: "workspace-base-v1"},
					Status: &ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_SUSPENDED}}, nil
			}
			return &ateapi.Actor{ActorTemplate: &ateapi.ObjectRef{Name: "workspace-engineering-v1"},
				Status: &ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_RUNNING,
					WorkerAssignment: &ateapi.WorkerAssignment{WorkerNamespace: "ate-workspaces", WorkerPod: "w-1", NodeName: "ip-10-0-0-1"}}}, nil
		}}

	// Logged in without a workspace still reaches the page; no identity does not.
	if rec := onboardReq(g, http.MethodGet, "/quark8s/admin", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no identity: %d", rec.Code)
	}
	rec := onboardReq(g, http.MethodGet, "/quark8s/admin", "someone@example.org", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin: %d %s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	for _, want := range []string{"4 / 4", "admin@example.com", "octocat", "$1.50 / $25.00", "$0.00 / $10.00",
		"$3.50", "claude-sonnet-5-5", "&lt;script&gt;boom", "1 running", "full", "1,234 output tokens", "90%",
		"quark8s_admins", "→ engineering", "workspace-engineering-v1", "running", "migrate pending",
		"ate-workspaces/w-1 on ip-10-0-0-1", "workspace/base@sha256:", "<summary>Details</summary>",
		"→ base", "suspended", "aaa_everyone, quark8s_admins", "groups give engineering", "groups not seen yet",
		"<h2>Extra workspaces</h2>", `<td class="mono">kc-eng</td>`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(body, "<script>") {
		t.Error("unescaped detail on the page")
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("csp %q", csp)
	}
	if strings.Contains(body, "SEALED") {
		t.Error("a sealed token on the page")
	}

	// The Groups page: visitors without a workspace too, a workspace user's record winning over her visitor record.
	rec = onboardReq(g, http.MethodGet, groupsPath, "someone@example.org", "")
	body = rec.Body.String()
	for _, want := range []string{"<h1>Groups</h1>", "new@example.org", `<span class="grp">quark8s_users</span>`,
		`<b>quark8s_users</b>`, "admin@example.com, jane@example.org", "groups not seen yet", `<span class="muted">none</span>`,
		`<th data-col="login">Last login</th>`, "<td>kc-eng</td>", `<script src="/quark8s/admin/groups.js" defer></script>`} {
		if !strings.Contains(body, want) {
			t.Errorf("groups page lacks %q", want)
		}
	}
	if strings.Contains(body, "stale_group") {
		t.Error("groups page shows a superseded visitor record")
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("groups csp %q", csp)
	}
	if rec = onboardReq(g, http.MethodGet, groupsPath+".js", "someone@example.org", ""); !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/javascript") ||
		!strings.Contains(rec.Body.String(), "localStorage") {
		t.Errorf("groups.js: %q %.80s", rec.Header().Get("Content-Type"), rec.Body)
	}
	// Cached: a second view inside the TTL reads nothing.
	exec(`DELETE FROM users WHERE id = 'nogroups'`)
	rec = onboardReq(g, http.MethodGet, "/quark8s/admin/stats.json", "someone@example.org", "")
	var st adminStats
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || len(st.Users) != 3 {
		t.Fatalf("json %v, %d users: not from the cache", err, len(st.Users))
	}
	if st.Spend7d != 3.5 || st.SpendToday != 1.5 || st.Requests7d != 2 || st.Errors7d != 1 || st.ActiveNow != 1 ||
		st.GitHubLinked != 1 || st.Status["failed"] != 1 || len(st.Events) != 2 || st.Events[0].Result != "full" {
		t.Errorf("stats %+v", st)
	}
	if d := st.Days[len(st.Days)-1]; d.Day != "2026-11-18" || d.USD != 1.5 || len(st.Days) != adminDays {
		t.Errorf("days %+v", st.Days)
	}

	g.admins = parseAdminGroups("boss_group") // onboardReq sends quark8s_admins
	for _, p := range []string{"/quark8s/admin", "/quark8s/admin/stats.json", groupsPath, groupsPath + ".js"} {
		if rec := onboardReq(g, http.MethodGet, p, "someone@example.org", ""); rec.Code != http.StatusForbidden {
			t.Errorf("non-admin %s: %d", p, rec.Code)
		}
	}
	g.admins = parseAdminGroups(defaultAdminGroups)
	if rec := onboardReq(g, http.MethodGet, "/quark8s/admin", "boss@example.com", ""); rec.Code != http.StatusOK {
		t.Errorf("admin: %d", rec.Code)
	}
	if rec := onboardReq(g, http.MethodPost, "/quark8s/admin", "someone@example.org", "http://example.com"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("post: %d", rec.Code)
	}
	if rec := onboardReq(g, http.MethodGet, "/quark8s/admin/nope", "someone@example.org", ""); rec.Code != http.StatusNotFound {
		t.Errorf("unknown: %d", rec.Code)
	}
}
