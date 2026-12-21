package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"shared/db/dbtest"
	"shared/sealed"
)

// testTemplates is a directory as the chart mounts it: charts/slipway/files/workspaces with the CAPITALS filled in, and a
// template per persona.
var testTemplates string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "templates")
	if err == nil {
		testTemplates, err = dir, renderTemplates(dir)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func renderTemplates(dir string) error {
	const src = "../../charts/slipway/files/workspaces"
	files, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(src, f.Name()))
		if err != nil {
			return err
		}
		s := strings.NewReplacer("CREDENTIAL_HOST", "acme.quark8s.internal", "BEDROCK_PROXY_HOST", "bedrock-proxy.slipway-acme.svc.cluster.local", // gitleaks:allow
			"BEDROCK_REGION", "us-east-1", "CPU_MILLICORES", "4000", "MEMORY_BYTES", "6442450944", "ATESPACE", "acme-u-x").Replace(string(b))
		out := map[string]string{f.Name(): s}
		if f.Name() == "template.yaml" {
			out = map[string]string{}
			for persona, image := range map[string]string{"base": "base", "engineering": "base", "sre": "sre"} {
				out["template-"+persona+".yaml"] = strings.NewReplacer("TEMPLATE_NAME", "workspace-"+persona+"-v41312345",
					"WORKSPACE_IMAGE", "registry.example/workspace/"+image+"@sha256:"+strings.Repeat("0", 64)).Replace(s)
			}
		}
		for name, s := range out {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}

// seedUser adds a user of team acme with a ready main workspace, <user>@example.org.
func seedUser(t *testing.T, pool *pgxpool.Pool, user string) {
	t.Helper()
	dbtest.Exec(t, pool, `INSERT INTO users (id, email) VALUES ($1, $1 || '@example.org')`, user)
	seedExtra(t, pool, user, "", "base")
}

func seedExtra(t *testing.T, pool *pgxpool.Pool, user, name, persona string) {
	t.Helper()
	actor := name
	if name == "" {
		actor = actorName
	}
	dbtest.Exec(t, pool, `INSERT INTO workspaces (user_id, name, atespace, actor, status, persona, orchestrator)
		VALUES ($1, $2, 'acme-u-' || $1, $3, 'ready', $4, 'quark')`, user, name, actor, persona)
}

func testRegistry(t *testing.T) *pgRegistry {
	return &pgRegistry{db: dbtest.New(t), team: "acme", limit: 10, now: time.Now, bedrock: true}
}

func testBox(t *testing.T) *sealed.Box {
	t.Helper()
	box, err := sealed.New(sealed.NewKey("k1"))
	if err != nil {
		t.Fatal(err)
	}
	return box
}

func TestRegistryClaim(t *testing.T) {
	d, ctx := testRegistry(t), context.Background()
	if ws, err := d.Lookup(ctx, "a.b@example.org"); ws != nil || err != nil {
		t.Fatalf("no workspace yet: %+v %v", ws, err)
	}
	cfg := workspaceConfig{Orchestrator: "t3", Bedrock: true}
	ws, isNew, err := d.Claim(ctx, "a-b@example.org", "base", workspaceConfig{Orchestrator: "quark"})
	if err != nil || !isNew || ws.User != "a-b" || ws.Ref != (actorRef{"acme-u-a-b", "workspace"}) {
		t.Fatalf("claim: %+v %v %v", ws, isNew, err)
	}
	// Another address that maps to the same id gets the next one.
	ws, isNew, err = d.Claim(ctx, "a.b@example.org", "engineering", cfg)
	if err != nil || !isNew || ws.User != "a-b-2" || ws.Status != statusCreating {
		t.Fatalf("second claim: %+v %v %v", ws, isNew, err)
	}
	// Claiming again returns the same one, unchanged.
	ws, isNew, err = d.Claim(ctx, "a.b@example.org", "base", workspaceConfig{Orchestrator: "quark"})
	if err != nil || isNew || ws.User != "a-b-2" || ws.Persona != "engineering" || ws.workspaceConfig != cfg || ws.Email != "a.b@example.org" {
		t.Fatalf("claim again: %+v %v %v", ws, isNew, err)
	}
	d.limit = 2
	if _, _, err := d.Claim(ctx, "c@example.org", "base", cfg); !errors.Is(err, errFull) {
		t.Fatalf("over the cap: %v", err)
	}
	if n := dbtest.Get[int](t, d.db, `SELECT count(*) FROM users`); n != 2 {
		t.Errorf("%d users: a refused claim left one behind", n)
	}
}

// Replicas claiming at once: one workspace per address, and never more than the cap.
func TestRegistryClaimConcurrently(t *testing.T) {
	d := testRegistry(t)
	d.limit = 3
	var wg sync.WaitGroup
	var mu sync.Mutex
	created, full := 0, 0
	for i := range 12 {
		wg.Go(func() {
			_, isNew, err := d.Claim(context.Background(), fmt.Sprintf("user%d@example.org", i%6), "base", workspaceConfig{Orchestrator: "quark"})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case errors.Is(err, errFull):
				full++
			case err != nil:
				t.Error(err)
			case isNew:
				created++
			}
		})
	}
	wg.Wait()
	if n := dbtest.Get[int](t, d.db, `SELECT count(*) FROM workspaces`); created != 3 || n != 3 || full == 0 {
		t.Errorf("created %d, %d rows, %d refused", created, n, full)
	}
}

func TestRegistryReadsEverything(t *testing.T) {
	d, ctx, box := testRegistry(t), context.Background(), testBox(t)
	seedUser(t, d.db, "jane")
	seedExtra(t, d.db, "jane", "lab", "base")
	seedExtra(t, d.db, "jane", "eng", "base")
	now := time.Now().Truncate(time.Second)
	for _, err := range []error{
		d.SetGitIdentity(ctx, "jane", "Jane", "jane@example.com"), d.SetGroups(ctx, "jane", "quark8s_users"),
		d.SetIdleTimeout(ctx, "jane", time.Hour), d.SetSSOSeen(ctx, "jane", now), d.SetSSHUser(ctx, "jane", sshUserOff),
		(&pgTokenStore{db: d.db, box: box}).SaveGitHub(ctx, "jane", ghUser{"octo", 42}, tokenSet{AccessExp: now, RefreshExp: now}),
		(&pgAPIKeys{kind: sealed.KiroKey, db: d.db, box: box}).SaveKey(ctx, "jane", "k"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	ws, err := d.LookupUser(ctx, "jane")
	if err != nil || ws.GitName != "Jane" || ws.GitEmail != "jane@example.com" || ws.Groups != "quark8s_users" || ws.IdleTimeout != time.Hour ||
		!ws.SSOSeen.Equal(now) || ws.SSHAccess != sshUserOff || ws.GitHubLogin != "octo" || ws.GitHubID != 42 || !slices.Equal(ws.Extras, []string{"eng", "lab"}) ||
		ws.KiroKeySaved.IsZero() || !ws.BobKeySaved.IsZero() {
		t.Fatalf("%+v %v", ws, err)
	}
	if err := d.SetGitIdentity(ctx, "nobody", "", ""); !errors.Is(err, errNoWorkspace) {
		t.Errorf("unknown user: %v", err)
	}
}

// A row that names an atespace which is not the user's own in this team is an error, never a workspace to act on.
func TestRegistryRefusesForeignAtespaces(t *testing.T) {
	d, ctx := testRegistry(t), context.Background()
	seedUser(t, d.db, "jane")
	seedExtra(t, d.db, "jane", "lab", "base")
	for _, atespace := range []string{"globex-u-jane", "acme-u-joe", "u-jane", "ate-system"} {
		dbtest.Exec(t, d.db, `UPDATE workspaces SET atespace = $1`, atespace)
		if ws, err := d.Lookup(ctx, "jane@example.org"); err == nil {
			t.Errorf("%s: main %+v", atespace, ws)
		}
		if ws, err := d.Extra(ctx, &workspace{User: "jane"}, "lab"); err == nil {
			t.Errorf("%s: extra %+v", atespace, ws)
		}
		if ws, err := (&pgIdleStore{db: d.db, team: "acme", now: time.Now}).Workspaces(ctx); err != nil || len(ws) != 0 {
			t.Errorf("%s: the idle controller would manage %+v %v", atespace, ws, err)
		}
	}
	owner := &workspace{User: "jane", Ref: actorRef{"globex-u-jane", actorName}}
	if _, err := d.ClaimExtra(ctx, owner, "x", "base", workspaceConfig{Orchestrator: "quark"}); err == nil {
		t.Error("claimed an extra workspace in another team's atespace")
	}
}

func TestRegistryStatus(t *testing.T) {
	d, ctx := testRegistry(t), context.Background()
	now := time.Now()
	d.now = func() time.Time { return now }
	seedUser(t, d.db, "jane")
	seedExtra(t, d.db, "jane", "lab", "base")
	status := func() string { return dbtest.Get[string](t, d.db, `SELECT status FROM workspaces WHERE name = ''`) }
	stale := func() time.Time { return now.Add(-staleUpdate) }

	if ok, err := d.Retry(ctx, "jane", stale()); ok || err != nil {
		t.Errorf("retry of a ready workspace: %v %v", ok, err)
	}
	for _, name := range []string{"", "lab"} {
		if ok, err := d.BeginUpdate(ctx, "jane", name, "Preparing", stale()); !ok || err != nil {
			t.Errorf("%q: update: %v %v", name, ok, err)
		}
		if ok, err := d.BeginUpdate(ctx, "jane", name, "Preparing", stale()); ok || err != nil {
			t.Errorf("%q: a second click started another update: %v %v", name, ok, err)
		}
	}
	// An update that died: the workspace reads as ready, and another update may start.
	now = now.Add(staleUpdate + time.Minute)
	if ws, _ := d.LookupUser(ctx, "jane"); ws.Status != statusReady {
		t.Errorf("stale update still %s", ws.Status)
	}
	if ws, _ := d.Extra(ctx, &workspace{User: "jane"}, "lab"); ws.Status != statusReady {
		t.Errorf("stale extra update still %s", ws.Status)
	}
	if ok, err := d.BeginUpdate(ctx, "jane", "", "Again", stale()); !ok || err != nil {
		t.Errorf("update after a dead one: %v %v", ok, err)
	}

	// Only a switch drops the old app's scheduled wake.
	for _, switching := range []bool{false, true} {
		dbtest.Exec(t, d.db, `UPDATE workspaces SET status = 'updating', wake_at = now() WHERE name = ''`)
		if err := d.FinishUpdate(ctx, "jane", "", "paperclip", switching); err != nil {
			t.Fatal(err)
		}
		if kept := dbtest.Get[bool](t, d.db, `SELECT wake_at IS NOT NULL FROM workspaces WHERE name = ''`); kept == switching || status() != statusReady {
			t.Errorf("switching %v: wake kept %v, status %s", switching, kept, status())
		}
	}
	if err := d.FinishUpdate(ctx, "jane", "", "t3", true); err == nil {
		t.Error("finished an update that was not running")
	}

	if err := d.SetStatus(ctx, "jane", statusFailed, "boom"); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.Retry(ctx, "jane", stale()); !ok || err != nil || status() != statusCreating {
		t.Errorf("retry: %v %v %s", ok, err, status())
	}
	if ok, _ := d.Retry(ctx, "jane", stale()); ok {
		t.Error("retried twice")
	}
}

func TestRegistryExtra(t *testing.T) {
	d, ctx := testRegistry(t), context.Background()
	seedUser(t, d.db, "jane")
	seedUser(t, d.db, "joe")
	jane, _ := d.LookupUser(ctx, "jane")
	joe, _ := d.LookupUser(ctx, "joe")
	cfg := workspaceConfig{Orchestrator: "t3", Bedrock: true}
	x, err := d.ClaimExtra(ctx, jane, "kc", "engineering", cfg)
	if err != nil || x.Ref != (actorRef{"acme-u-jane", "kc"}) || x.Status != statusCreating {
		t.Fatalf("%+v %v", x, err)
	}
	if _, err := d.ClaimExtra(ctx, joe, "kc", "base", cfg); !errors.Is(err, errNameTaken) {
		t.Errorf("a name another user has: %v", err)
	}
	if x, err := d.Extra(ctx, jane, "kc"); err != nil || x.Persona != "engineering" || x.workspaceConfig != cfg || x.Email != "jane@example.org" {
		t.Errorf("read back %+v %v", x, err)
	}
	if x, err := d.Extra(ctx, joe, "kc"); x != nil || err != nil {
		t.Errorf("joe sees jane's: %+v %v", x, err)
	}
	if x, err := d.Extra(ctx, jane, ""); x != nil || err != nil {
		t.Errorf("the main workspace as an extra: %+v %v", x, err)
	}
	d.limit = 3
	if _, err := d.ClaimExtra(ctx, joe, "other", "base", cfg); !errors.Is(err, errFull) {
		t.Errorf("over the cap: %v", err)
	}
	if err := d.DeleteExtra(ctx, "joe", "kc"); err == nil {
		t.Error("joe deleted jane's")
	}
	if err := d.DeleteExtra(ctx, "jane", ""); err == nil {
		t.Error("deleted the main workspace")
	}
	if err := d.DeleteExtra(ctx, "jane", "kc"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ClaimExtra(ctx, joe, "kc", "base", cfg); err != nil {
		t.Errorf("deleting did not free the name and the slot: %v", err)
	}
}

func TestRegistryVisitorsAndLog(t *testing.T) {
	d, ctx := testRegistry(t), context.Background()
	at := time.Now().Truncate(time.Second)
	for _, groups := range []string{"quark8s_users", ""} { // "": not sent, so the recorded ones stay
		if err := d.SetVisitorSeen(ctx, "new@example.org", groups, at); err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Minute)
	}
	if g := dbtest.Get[string](t, d.db, `SELECT sso_groups FROM visitors WHERE sso_seen = $1 AND sso_groups_seen = $2`, at.Add(-time.Minute), at.Add(-2*time.Minute)); g != "quark8s_users" {
		t.Errorf("groups %q", g)
	}
	if err := d.Log(ctx, requestLog{User: "c", Email: "c@example.org", Action: "pair", Result: "ok", Ref: actorRef{"acme-u-c", "workspace"}, Node: "n1"}); err != nil {
		t.Fatal(err)
	}
	if n := dbtest.Get[int](t, d.db, `SELECT count(*) FROM requests WHERE user_id = 'c' AND action = 'pair' AND atespace = 'acme-u-c' AND node = 'n1'`); n != 1 {
		t.Error("not logged")
	}
}

func TestSSHPolicyStore(t *testing.T) {
	d, ctx := testRegistry(t), context.Background()
	for _, on := range []bool{false, false, true} {
		if err := d.SetSSHGroup(ctx, "quark8s_x", on); err != nil {
			t.Fatal(err)
		}
		if off, err := d.SSHGroupsOff(ctx); err != nil || off["quark8s_x"] == on || off["quark8s_y"] {
			t.Errorf("after on=%v: %v %v", on, off, err)
		}
	}
	if err := d.SetSSHUser(ctx, "nobody", sshUserOn); err == nil {
		t.Error("set SSH for a user who does not exist")
	}
}

func TestIdleStore(t *testing.T) {
	reg, ctx := testRegistry(t), context.Background()
	now := time.Now().Truncate(time.Second)
	d := &pgIdleStore{db: reg.db, team: "acme", now: func() time.Time { return now }}
	seedUser(t, d.db, "jane")
	seedExtra(t, d.db, "jane", "kc", "base")
	dbtest.Exec(t, d.db, `UPDATE users SET idle_timeout_min = 60`)
	read := func() (main, extra idleWorkspace) {
		t.Helper()
		ws, err := d.Workspaces(ctx)
		if err != nil || len(ws) != 2 {
			t.Fatalf("%+v %v", ws, err)
		}
		return ws[0], ws[1]
	}
	w, x := read()
	if w.User != "jane" || w.Email != "jane@example.org" || w.Ref != (actorRef{"acme-u-jane", actorName}) || w.Timeout != time.Hour || w.Status != statusReady ||
		x.Name != "kc" || x.Ref != (actorRef{"acme-u-jane", "kc"}) || x.Timeout != time.Hour {
		t.Fatalf("main %+v, extra %+v", w, x)
	}

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(d.SeedSSOSeen(ctx, "jane", now))
	must(d.SeedSSOSeen(ctx, "jane", now.Add(time.Hour))) // only the first sight counts
	must(d.MarkAwake(ctx, x, now))
	if w, x = read(); !w.AwakeSince.IsZero() || !x.AwakeSince.Equal(now) || !w.SSOSeen.Equal(now) || !x.SSOSeen.Equal(now) {
		t.Errorf("awake: main %+v, extra %+v", w, x)
	}
	must(d.MarkSuspended(ctx, x, now, now.Add(time.Hour)))
	if _, x = read(); !x.AwakeSince.IsZero() || !x.WakeAt.Equal(now.Add(time.Hour)) {
		t.Errorf("suspended %+v", x)
	}
	must(d.MarkEvicted(ctx, x, now, time.Time{}))
	if _, x = read(); !x.Evicted.Equal(now) || !x.WakeAt.IsZero() {
		t.Errorf("evicted %+v", x)
	}
	// A suspend that races with an orchestrator switch must not put the old app's wake time back.
	dbtest.Exec(t, d.db, `UPDATE workspaces SET status = 'updating' WHERE name = 'kc'`)
	must(d.MarkSuspended(ctx, x, now, now.Add(time.Hour)))
	must(d.MarkEvicted(ctx, x, now, now.Add(time.Hour)))
	if _, x = read(); !x.WakeAt.IsZero() {
		t.Errorf("wake time on an updating workspace: %+v", x)
	}

	dbtest.Exec(t, d.db, `INSERT INTO bedrock_activity VALUES ('acme-u-jane', 'workspace', 1, $1), ('acme-u-joe', 'workspace', 1, $1)`, now)
	bed, err := d.Bedrock(ctx, []actorRef{w.Ref, x.Ref})
	if b := bed[w.Ref]; err != nil || len(bed) != 1 || b.InFlight != 1 || !b.Last.Equal(now) {
		t.Errorf("bedrock %+v %v", bed, err)
	}

	lease := func(holder string, want bool) {
		t.Helper()
		if ok, err := d.Lease(ctx, holder, now.Add(time.Minute)); ok != want || err != nil {
			t.Errorf("lease for %s: %v %v, want %v", holder, ok, err, want)
		}
	}
	lease("gw-1", true)
	lease("gw-1", true) // renew
	lease("gw-2", false)
	must(d.Release(ctx, "gw-2")) // not its own: no effect
	lease("gw-2", false)
	must(d.Release(ctx, "gw-1"))
	lease("gw-2", true)
	now = now.Add(2 * time.Minute) // expired
	lease("gw-1", true)
}

func TestSecretStores(t *testing.T) {
	pool, box, ctx := dbtest.New(t), testBox(t), context.Background()
	seedUser(t, pool, "jane")

	keys := &pgAPIKeys{kind: sealed.BobKey, db: pool, box: box}
	for _, k := range []string{"first", "second"} {
		if err := keys.SaveKey(ctx, "jane", k); err != nil {
			t.Fatal(err)
		}
	}
	ct := dbtest.Get[[]byte](t, pool, `SELECT ciphertext FROM api_keys WHERE user_id = 'jane' AND kind = 'bob-api-key'`)
	if pt, err := box.Open(sealed.BobKey, "jane", ct); err != nil || string(pt) != "second" {
		t.Errorf("key %q %v", pt, err)
	}
	if err := keys.SaveKey(ctx, "nobody", "k"); err == nil {
		t.Error("saved a key for a user who does not exist")
	}
	if err := keys.DeleteKey(ctx, "jane"); err != nil || dbtest.Get[int](t, pool, `SELECT count(*) FROM api_keys`) != 0 {
		t.Errorf("delete: %v", err)
	}

	// What github-credential-provider reads: the sealed pair, and a version that moves on every connect.
	st, exp := &pgTokenStore{db: pool, box: box}, time.Unix(1_900_000_000, 0)
	for range 2 {
		if err := st.SaveGitHub(ctx, "jane", ghUser{"octo", 42}, tokenSet{"ghu_a", "ghr_b", exp, exp.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		dbtest.Exec(t, pool, `UPDATE github_tokens SET status = 'reauth_required', lease_until = now()`)
	}
	if err := st.SaveGitHub(ctx, "jane", ghUser{"octo", 42}, tokenSet{"ghu_a", "ghr_b", exp, exp.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	ct = dbtest.Get[[]byte](t, pool, `SELECT ciphertext FROM github_tokens WHERE version = 3 AND status = 'ok' AND lease_until IS NULL AND access_exp = $1`, exp)
	if pt, err := box.Open(sealed.GitHubToken, "jane", ct); err != nil || string(pt) != `{"access_token":"ghu_a","refresh_token":"ghr_b"}` {
		t.Errorf("token %q %v", pt, err)
	}
}

func TestGitHubAppStore(t *testing.T) {
	pool, box, ctx, dir := dbtest.New(t), testBox(t), context.Background(), t.TempDir()
	st := newGitHubAppStore(pool, box, dir)
	write := func(name, v string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want := func(source, id, slug, secret string) {
		t.Helper()
		cfg, err := newGitHubAppStore(pool, box, dir).LoadGitHubApp(ctx) // as another replica
		if err != nil || cfg == nil {
			cfg, err = st.LoadGitHubApp(ctx)
		}
		if err != nil || cfg == nil || cfg.Source != source || cfg.ClientID != id || cfg.Slug != slug || cfg.ClientSecret != secret {
			t.Fatalf("got %+v %v, want %s %s", cfg, err, source, id)
		}
	}
	if cfg, err := st.LoadGitHubApp(ctx); cfg != nil || err != nil {
		t.Fatalf("unconfigured: %+v %v", cfg, err)
	}
	write("client-secret", "sec-dir")
	st.envCID, st.envSlug = "cid-env", "slug-env"
	want("secret", "cid-env", "slug-env", "sec-dir")
	write("client-id", "cid-file")
	write("slug", "file-app")
	want("secret", "cid-file", "file-app", "sec-dir")
	for _, id := range []string{"cid-1", "cid-2"} { // set up, then replaced
		if err := st.SaveGitHubApp(ctx, githubAppConfig{Slug: "admin-app", ClientID: id, ClientSecret: "sec-" + id}); err != nil {
			t.Fatal(err)
		}
		want("admin", id, "admin-app", "sec-"+id)
	}
	if err := st.DeleteGitHubApp(ctx); err != nil {
		t.Fatal(err)
	}
	want("secret", "cid-file", "file-app", "sec-dir")

	k1, err1 := st.ManifestStateKey(ctx)
	k2, err2 := newGitHubAppStore(pool, box, dir).ManifestStateKey(ctx)
	if err1 != nil || err2 != nil || len(k1) != 32 || !slices.Equal(k1, k2) {
		t.Errorf("replicas don't share the state key: %d bytes, %v %v", len(k1), err1, err2)
	}
}

func TestSSHKeyStore(t *testing.T) {
	pool, ctx := dbtest.New(t), context.Background()
	st := &pgSSHKeyStore{db: pool, box: testBox(t), now: time.Now}
	manual := []ValidatedSSHKey{{Line: "ssh-ed25519 AAAA jane", Fingerprint: "SHA256:a"}}
	if cfg, err := st.LoadSSHKeys(ctx, "jane"); err != nil || cfg.ManualKeys != nil || cfg.Pending {
		t.Fatalf("none saved: %+v %v", cfg, err)
	}
	if err := st.SavePreSSHKeys(ctx, "jane@example.org", manual, true); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveSSHKeys(ctx, "jane", manual, false, true); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkSSHSynced(ctx, "jane", nil, 1, time.Now()); err != nil {
		t.Fatal(err)
	}
	cfg, err := st.LoadSSHKeys(ctx, "jane")
	if err != nil || !slices.Equal(cfg.ManualKeys, []string{manual[0].Line}) || !slices.Equal(cfg.ManualFPs, []string{"SHA256:a"}) ||
		cfg.GitHubPull || cfg.Pending || cfg.TotalCount != 1 || cfg.LastSync.IsZero() {
		t.Errorf("%+v %v", cfg, err)
	}
	if pre, err := st.LoadPreSSHKeys(ctx, "jane@example.org"); err != nil || !pre.GitHubPull || !pre.Pending || len(pre.ManualKeys) != 1 {
		t.Errorf("before the workspace: %+v %v", pre, err)
	}
	if err := st.ClearPreSSHKeys(ctx, "jane@example.org"); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveSSHKeys(ctx, "jane", nil, false, false); err != nil {
		t.Fatal(err)
	}
	if n := dbtest.Get[int](t, pool, `SELECT count(*) FROM ssh_keys WHERE ciphertext IS NOT NULL`); n != 0 {
		t.Errorf("%d sealed key rows left", n)
	}
}

// Prometheus is shared by every team, so each query about workspaces or pods has to name this team's.
func TestPromQueriesAreScoped(t *testing.T) {
	src, err := os.ReadFile("resources.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, metric := range []string{"ate_actor", "atelet_", "container_memory", "container_cpu", "kubelet_volume_stats", "kube_persistentvolumeclaim"} {
		for _, line := range strings.Split(string(src), "\n") {
			if strings.Contains(line, metric) && !strings.HasPrefix(strings.TrimSpace(line), "//") && !strings.Contains(line, "$team") && !strings.Contains(line, "$namespace") {
				t.Errorf("not scoped to the team: %s", strings.TrimSpace(line))
			}
		}
	}
}

// A team that turns Bedrock off: its workspaces read as not granted, so they get templates and egress rules without Bedrock.
func TestRegistryWithoutBedrock(t *testing.T) {
	d, ctx := testRegistry(t), context.Background()
	granted := workspaceConfig{Orchestrator: "quark", Bedrock: true}
	if _, _, err := d.Claim(ctx, "jane@example.org", "base", granted); err != nil {
		t.Fatal(err)
	}
	for _, on := range []bool{false, true} { // off, then on again: the record kept the grant
		d.bedrock = on
		ws, err := d.Lookup(ctx, "jane@example.org")
		if err != nil || ws.Bedrock != on {
			t.Fatalf("bedrock %v: %+v %v", on, ws, err)
		}
		if on {
			_, err = d.ClaimExtra(ctx, ws, "kc-eng", "base", granted)
			if err != nil {
				t.Fatal(err)
			}
			d.bedrock = false
			if x, err := d.Extra(ctx, ws, "kc-eng"); err != nil || x.Bedrock {
				t.Fatalf("extra: %+v %v", x, err)
			}
		}
	}
}
