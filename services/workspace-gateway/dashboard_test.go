package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const testMulti = "quark8s_users," + defaultMultiWorkspaceGroups

// Every allow/deny boundary of the extra workspace policy.
func TestExtraWorkspaceAccess(t *testing.T) {
	a := extraWorkspaceAccess{admins: parseAdminGroups(defaultAdminGroups), multi: parseAdminGroups(defaultMultiWorkspaceGroups)}
	for _, c := range []struct {
		groups []string
		want   bool
	}{
		{[]string{"quark8s_admins"}, true},
		{[]string{"quark8s_users,quark8s_multi_workspaces"}, true},
		{[]string{"quark8s_users", "quark8s_multi_workspaces"}, true}, // several header values
		{[]string{"quark8s_users"}, false},
		{[]string{"quark8s_multi_workspaces_x", "xquark8s_admins"}, false}, // exact names only
		{nil, false},           // no groups header: fail closed
		{[]string{""}, false},  // empty header
		{[]string{","}, false}, // no group in it
	} {
		if got := a.allows(c.groups); got != c.want {
			t.Errorf("%q: %v, want %v", c.groups, got, c.want)
		}
	}
	if (extraWorkspaceAccess{}).allows([]string{"quark8s_admins"}) {
		t.Error("no groups configured allowed someone")
	}
}

// Opening and deleting an extra workspace follows the extra workspace policy; creating one stays admins only.
func TestExtraWorkspaceRoutes(t *testing.T) {
	g, _ := workspacesFixture(t)
	post := func(path, groups string) int {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(url.Values{"name": {"kc-eng"}, "persona": {"base"}}.Encode()))
		r.Host = "t4.example"
		r.Header.Set("Origin", "https://t4.example")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("X-Forwarded-Email", "jane@example.org")
		r.Header.Set("X-Forwarded-Groups", groups)
		r.AddCookie(&http.Cookie{Name: noticeCookie, Value: noticeVersion})
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w.Code
	}
	for _, c := range []struct {
		path, groups string
		forbidden    bool
	}{
		{"/quark8s/workspaces/open", testUsers, true},
		{"/quark8s/workspaces/delete", testUsers, true},
		{"/quark8s/workspaces/open", testMulti, false},
		{"/quark8s/workspaces/delete", testMulti, false},
		{"/quark8s/workspaces", testMulti, true}, // create: advanced settings, admins only
		{"/quark8s/workspaces/open", testAdmins, false},
	} {
		if got := post(c.path, c.groups) == http.StatusForbidden; got != c.forbidden {
			t.Errorf("%s as %s: forbidden %v, want %v", c.path, c.groups, got, c.forbidden)
		}
	}
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestChangelog(t *testing.T) {
	t.Run("the repo's files", func(t *testing.T) {
		c, err := loadChangelog(testTemplates)
		if err != nil {
			t.Fatal(err)
		}
		if len(c.entries) == 0 {
			t.Fatalf("empty: %+v", c)
		}
		for i := 1; i < len(c.entries); i++ {
			if compareVersions(c.entries[i-1].Version, c.entries[i].Version) <= 0 {
				t.Errorf("not newest first, or a duplicate: %s then %s", c.entries[i-1].Version, c.entries[i].Version)
			}
		}
		for _, e := range c.entries {
			if e.Title == "" || len(e.Changes) == 0 {
				t.Errorf("%s: no title or changes", e.Version)
			}
		}
	})

	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		changelogFile: `
- {version: 0.3.9, title: nine, changes: [a]}
- {version: 0.3.10, title: ten, changes: [b]}
- {version: 0.4.0, title: eng only, changes: [c], personas: [engineering]}
- {version: 0.4.1, title: all, changes: [d]}
`,
	})
	c, err := loadChangelog(dir)
	if err != nil {
		t.Fatal(err)
	}
	versions := func(es []changeEntry) (out []string) {
		for _, e := range es {
			out = append(out, e.Version)
		}
		return out
	}
	for _, tc := range []struct {
		from, to, persona string
		want              []string
	}{
		{"0.3.9", "0.4.1", "base", []string{"0.4.1", "0.3.10"}}, // 0.3.10 sorts after 0.3.9; eng-only left out
		{"0.3.9", "0.4.1", "engineering", []string{"0.4.1", "0.4.0", "0.3.10"}},
		{"", "0.3.10", "base", []string{"0.3.10", "0.3.9"}}, // unknown running version: everything up to the target
		{"0.4.0", "", "base", []string{"0.4.1"}},            // unknown target: everything newer
		{"0.4.1", "0.4.1", "base", nil},
	} {
		if got := versions(c.between(tc.from, tc.to, tc.persona)); !slices.Equal(got, tc.want) {
			t.Errorf("between(%q, %q, %s) = %v, want %v", tc.from, tc.to, tc.persona, got, tc.want)
		}
	}
	if got := versions(c.recent("base", 2)); !slices.Equal(got, []string{"0.4.1", "0.3.10"}) {
		t.Errorf("recent: %v", got)
	}

	if c, err := loadChangelog(t.TempDir()); err != nil || len(c.entries) != 0 {
		t.Errorf("missing files: %v %+v", err, c)
	}
	for name, body := range map[string]string{
		changelogFile: "- {version: v1, title: x}\n",
	} {
		bad := t.TempDir()
		writeFiles(t, bad, map[string]string{name: body})
		if _, err := loadChangelog(bad); err == nil {
			t.Errorf("%s %q loaded", name, body)
		}
	}
	bad := t.TempDir()
	writeFiles(t, bad, map[string]string{changelogFile: "- {version: 0.1.0, titel: typo}\n"})
	if _, err := loadChangelog(bad); err == nil {
		t.Error("unknown field loaded")
	}
}

func TestImageOf(t *testing.T) {
	for name, want := range map[string]string{
		"workspace-base-v40445740":               "0.4.4",
		"workspace-engineering-v31012345":        "0.3.10",
		"workspace-base-v1000000001":             "1.0.0",
		"t3-br-workspace-engineering-v101234567": "0.10.12",
		"workspace-base-v012345":                 "", // images without a version
		"workspace-base-v26":                     "",
		"workspace-base-v12345":                  "",
		"other-v40445740":                        "",
	} {
		if got := imageOf(name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

type fakeUpgrader struct {
	mu    sync.Mutex
	calls []string // "atespace/name persona"
	err   error
	done  chan struct{}
}

func (f *fakeUpgrader) Upgrade(_ context.Context, ref actorRef, persona string, _ egressOptions, step func(string)) error {
	step("Saving a snapshot of your workspace")
	f.mu.Lock()
	f.calls = append(f.calls, ref.atespace+"/"+ref.name+" "+persona)
	f.mu.Unlock()
	defer func() { f.done <- struct{}{} }()
	return f.err
}

// dashboardFixture: jane runs base v31000001 (base pins v40400001: an update with two releases) and an engineering extra kc-eng
// on v5 (current); joe runs base v40400001 (current); nobody@ has no workspace.
func dashboardFixture(t *testing.T) (*gateway, *memRegistry, *fakeUpgrader) {
	t.Helper()
	g, reg := workspacesFixture(t)
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"template-base.yaml":        "metadata:\n  name: workspace-base-v40400001\n",
		"template-engineering.yaml": "metadata:\n  name: workspace-engineering-v40400001\n",
		changelogFile: `
- {version: 0.4.4, date: "2026-12-10", title: Kiro everywhere, changes: [Kiro CLI in every persona]}
- {version: 0.4.3, title: Verified downloads, changes: [Checksums]}
- {version: 0.4.2, title: Engineering only, changes: [x], personas: [engineering]}
- {version: 0.3.10, title: Old news, changes: [z]}
`,
	})
	g.team, g.templateDir = "acme", dir
	var err error
	if g.changes, err = loadChangelog(dir); err != nil {
		t.Fatal(err)
	}
	g.liveTemplate = func(_ context.Context, ref actorRef) (string, error) {
		switch ref.atespace + "/" + ref.name {
		case "acme-u-jane/workspace":
			return "workspace-base-v31000001", nil
		case "acme-u-joe/workspace":
			return "workspace-base-v40400001", nil
		case "acme-u-jane/kc-eng":
			return "workspace-engineering-v40400001", nil
		}
		return "", errors.New("unexpected actor " + ref.name)
	}
	up := &fakeUpgrader{done: make(chan struct{}, 4)}
	g.upgrader, g.updateDrain = up, 0
	return g, reg, up
}

func TestDashboard(t *testing.T) {
	g, _, _ := dashboardFixture(t)

	t.Run("notice first", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, dashboardPath, nil)
		r.Header.Set("X-Forwarded-Email", "joe@example.org")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if !strings.Contains(w.Body.String(), "I understand, continue") {
			t.Fatalf("no notice: %s", w.Body)
		}
	})

	t.Run("up to date", func(t *testing.T) {
		b := settingsGet(g, dashboardPath, "joe@example.org", testUsers).Body.String()
		for _, want := range []string{`<h1 class="row">Dashboard</h1>`, "✓ Up to date", `<span class="mono">v40400001</span> <span class="muted">· image 0.4.4</span>`,
			`<span class="pill current">You're on this</span>`, "Kiro everywhere", `href="/" target="_blank"`} {
			if !strings.Contains(b, want) {
				t.Errorf("lacks %q: %s", want, b)
			}
		}
		for _, bad := range []string{"Review update", "New for you", "Engineering only", `http-equiv="refresh"`} {
			if strings.Contains(b, bad) {
				t.Errorf("has %q", bad)
			}
		}
	})

	t.Run("update available", func(t *testing.T) {
		b := settingsGet(g, dashboardPath, "jane@example.org", testUsers).Body.String()
		for _, want := range []string{"Update available", `<span class="mono">v31000001 → v40400001</span>`, `role="tooltip">This is the backend settings version.`,
			"2 releases of changes: Kiro everywhere, and more",
			`href="/quark8s/dashboard/update">Review update`, `<span class="pill update">New for you</span>`, "· image 0.3.10"} {
			if !strings.Contains(b, want) {
				t.Errorf("lacks %q: %s", want, b)
			}
		}
		if strings.Contains(b, "kc-eng") {
			t.Error("a plain user sees an extra workspace")
		}
	})

	t.Run("extras for the multi-workspace group", func(t *testing.T) {
		b := settingsGet(g, dashboardPath, "jane@example.org", testMulti).Body.String()
		for _, want := range []string{`<h2 id="ws-kc-eng">kc-eng`, "acme-u-jane/kc-eng", `<dd>engineering</dd>`, `<span class="pill creating">Creating</span>`,
			`http-equiv="refresh"`} { // wip is being created
			if !strings.Contains(b, want) {
				t.Errorf("lacks %q: %s", want, b)
			}
		}
		if strings.Count(b, "✓ Up to date") != 1 || strings.Count(b, "Review update") != 1 {
			t.Errorf("kc-eng should be current, main behind: %s", b)
		}
	})

	t.Run("no workspace", func(t *testing.T) { // goes to settings, where a workspace is created
		w := settingsGet(g, dashboardPath, "nobody@example.org", testUsers)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != setupPath {
			t.Errorf("no workspace: %d -> %q", w.Code, w.Header().Get("Location"))
		}
	})

	t.Run("version unreadable", func(t *testing.T) {
		g.liveTemplate = func(context.Context, actorRef) (string, error) { return "", errors.New("ate-api down") }
		b := settingsGet(g, dashboardPath, "joe@example.org", testUsers).Body.String()
		if !strings.Contains(b, "can't be read right now") || strings.Contains(b, "Up to date") {
			t.Errorf("ate-api down: %s", b)
		}
	})
}

func updatePost(g http.Handler, email, groups, origin string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, updatePath, strings.NewReader(form.Encode()))
	r.Host = "t4.example"
	r.Header.Set("Origin", origin)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("X-Forwarded-Email", email)
	r.Header.Set("X-Forwarded-Groups", groups)
	r.AddCookie(&http.Cookie{Name: noticeCookie, Value: noticeVersion})
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestUpdateFlow(t *testing.T) {
	g, reg, up := dashboardFixture(t)
	const jane, origin = "jane@example.org", "https://t4.example"
	confirm := url.Values{"to": {"workspace-base-v40400001"}, "confirm": {"1"}}

	b := settingsGet(g, updatePath, jane, testUsers).Body.String()
	for _, want := range []string{"Update your main workspace", "<b>v31000001</b>", "<b>v40400001</b>", `role="tooltip">This is the backend settings version.`,
		"base · image 0.3.10", "base · image 0.4.4",
		"Kiro everywhere", "Verified downloads", "<details class=\"drawer new\" open>", "<b>Kept:</b>",
		`<input type="hidden" name="to" value="workspace-base-v40400001">`, `name="confirm" value="1" required`} {
		if !strings.Contains(b, want) {
			t.Errorf("confirm page lacks %q: %s", want, b)
		}
	}
	if strings.Contains(b, "Old news") || strings.Contains(b, "Engineering only") {
		t.Errorf("confirm page lists what jane has, or another persona's entry: %s", b)
	}
	if b := settingsGet(g, updatePath, "joe@example.org", testUsers).Body.String(); !strings.Contains(b, "It is up to date already.") {
		t.Errorf("current workspace: %s", b)
	}
	if b := settingsGet(g, updatePath+"?name=kc-eng", jane, testUsers).Body.String(); !strings.Contains(b, "No such workspace.") {
		t.Errorf("extra without the group: %s", b)
	}

	if w := updatePost(g, jane, testUsers, "https://evil.example", confirm); w.Code != http.StatusForbidden {
		t.Errorf("cross-origin: %d", w.Code)
	}
	if b := updatePost(g, jane, testUsers, origin, url.Values{"to": {"workspace-base-v40400001"}}).Body.String(); !strings.Contains(b, "Confirm that you&#39;ve saved your work first.") {
		t.Errorf("unconfirmed: %s", b)
	}
	if b := updatePost(g, jane, testUsers, origin, url.Values{"to": {"workspace-base-v31000001"}, "confirm": {"1"}}).Body.String(); !strings.Contains(b, "A newer version came out") {
		t.Errorf("stale review: %s", b)
	}
	if len(up.calls) != 0 {
		t.Fatalf("updated before a valid confirm: %v", up.calls)
	}

	w := updatePost(g, jane, testUsers, origin, confirm)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != dashboardPath {
		t.Fatalf("confirm: %d %s %s", w.Code, w.Header().Get("Location"), w.Body)
	}
	// While it runs, a second confirm is refused (BeginUpdate) rather than starting another.
	<-up.done
	waitFor(t, func() bool { ws, _ := reg.Lookup(context.Background(), jane); return ws.Status == statusReady })
	if !slices.Equal(up.calls, []string{"acme-u-jane/workspace base"}) {
		t.Fatalf("upgrades %v", up.calls)
	}
	ws, _ := reg.Lookup(context.Background(), jane)
	if ws.Detail != "" {
		t.Errorf("detail after success: %q", ws.Detail)
	}
	waitFor(t, func() bool {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		return slices.ContainsFunc(reg.logs, func(e requestLog) bool {
			return e.Action == "update" && e.Result == "ok" && e.Detail == "workspace-base-v31000001 -> workspace-base-v40400001"
		})
	})

	t.Run("already updating", func(t *testing.T) {
		_ = reg.SetStatus(context.Background(), "jane", statusUpdating, "Saving a snapshot of your workspace")
		if b := updatePost(g, jane, testUsers, origin, confirm).Body.String(); !strings.Contains(b, "It is being updated already.") {
			t.Errorf("second update: %s", b)
		}
		if b := settingsGet(g, dashboardPath, jane, testUsers).Body.String(); !strings.Contains(b, "<b>Updating</b> <span class=\"muted\">Saving a snapshot") ||
			!strings.Contains(b, `http-equiv="refresh"`) {
			t.Errorf("dashboard while updating: %s", b)
		}
		_ = reg.SetStatus(context.Background(), "jane", statusReady, "")
	})

	t.Run("failure keeps the old version", func(t *testing.T) {
		up.err = errors.New("actor is ACTOR_STATE_RESUMING; try again in a minute")
		if w := updatePost(g, jane, testUsers, origin, confirm); w.Code != http.StatusSeeOther {
			t.Fatalf("confirm: %d", w.Code)
		}
		<-up.done
		waitFor(t, func() bool {
			ws, _ := reg.Lookup(context.Background(), jane)
			return ws.Status == statusReady && ws.Detail != ""
		})
		if b := settingsGet(g, dashboardPath, jane, testUsers).Body.String(); !strings.Contains(b, "The last update failed; it still runs the old version.") {
			t.Errorf("dashboard after failure: %s", b)
		}
	})

	t.Run("no upgrader", func(t *testing.T) {
		g.upgrader = nil
		if b := settingsGet(g, updatePath, jane, testUsers).Body.String(); !strings.Contains(b, "an admin updates workspaces") {
			t.Errorf("confirm without upgrader: %s", b)
		}
		if b := settingsGet(g, dashboardPath, jane, testUsers).Body.String(); strings.Contains(b, "Review update") || !strings.Contains(b, "An admin updates it.") {
			t.Errorf("dashboard without upgrader: %s", b)
		}
	})
}

// upgradeControl is ate-api for Upgrade: an actor whose state moves as Substrate's would.
type upgradeControl struct {
	ateapi.ControlClient // unimplemented methods panic
	calls                []string
	actor                *ateapi.Actor
	updated              *ateapi.Actor
	pol                  *ateapi.EgressPolicy
}

func (f *upgradeControl) GetActor(context.Context, *ateapi.GetActorRequest, ...grpc.CallOption) (*ateapi.Actor, error) {
	return proto.Clone(f.actor).(*ateapi.Actor), nil
}
func (f *upgradeControl) GetActorEgressPolicy(context.Context, *ateapi.GetActorEgressPolicyRequest, ...grpc.CallOption) (*ateapi.EgressPolicy, error) {
	return nil, status.Error(codes.NotFound, "none")
}
func (f *upgradeControl) CreateActorEgressPolicy(_ context.Context, in *ateapi.CreateActorEgressPolicyRequest, _ ...grpc.CallOption) (*ateapi.EgressPolicy, error) {
	f.calls = append(f.calls, "egress")
	f.pol = in.GetEgressPolicy()
	return f.pol, nil
}
func (f *upgradeControl) SuspendActor(_ context.Context, in *ateapi.SuspendActorRequest, _ ...grpc.CallOption) (*ateapi.SuspendActorResponse, error) {
	f.calls = append(f.calls, "suspend:"+in.GetOptions().GetMode().String())
	f.actor.Status.State = ateapi.ActorState_ACTOR_STATE_SUSPENDED
	return &ateapi.SuspendActorResponse{}, nil
}
func (f *upgradeControl) RevertActor(context.Context, *ateapi.RevertActorRequest, ...grpc.CallOption) (*ateapi.RevertActorResponse, error) {
	f.calls = append(f.calls, "revert")
	f.actor.Status.State = ateapi.ActorState_ACTOR_STATE_SUSPENDED
	return &ateapi.RevertActorResponse{}, nil
}
func (f *upgradeControl) CreateActorTemplate(_ context.Context, in *ateapi.CreateActorTemplateRequest, _ ...grpc.CallOption) (*ateapi.ActorTemplate, error) {
	f.calls = append(f.calls, "template:"+in.GetActorTemplate().GetMetadata().GetAtespace()+"/"+in.GetActorTemplate().GetMetadata().GetName())
	return nil, status.Error(codes.AlreadyExists, "another workspace of this user created it") // must be fine
}
func (f *upgradeControl) UpdateActor(_ context.Context, in *ateapi.UpdateActorRequest, _ ...grpc.CallOption) (*ateapi.Actor, error) {
	f.calls = append(f.calls, "repoint:"+in.GetActor().GetActorTemplate().GetAtespace()+"/"+in.GetActor().GetActorTemplate().GetName())
	if f.actor.GetStatus().GetState() != ateapi.ActorState_ACTOR_STATE_SUSPENDED {
		return nil, status.Error(codes.FailedPrecondition, "actor must be suspended")
	}
	f.updated = in.GetActor()
	return in.GetActor(), nil
}

func TestUpgradeRepointsActor(t *testing.T) {
	pinned := func(t *testing.T) string {
		tm, err := loadProto[ateapi.ActorTemplate](templatePath(testTemplates, "base"))
		if err != nil {
			t.Fatal(err)
		}
		return tm.GetMetadata().GetName()
	}(t)
	run := func(state ateapi.ActorState, template string) (*upgradeControl, []string, error) {
		fc := &upgradeControl{actor: &ateapi.Actor{
			Metadata:      &ateapi.ResourceMetadata{Atespace: "acme-u-jane", Name: "workspace", Uid: "uid-1", Version: 7},
			ActorTemplate: &ateapi.ObjectRef{Atespace: "acme-u-jane", Name: template},
			Status:        &ateapi.ActorStatus{State: state}}}
		p := &ateProvisioner{templateDir: testTemplates, egressFile: testTemplates + "/egress-policy.yaml", pollEvery: time.Millisecond,
			control: func() (ateapi.ControlClient, func(), error) { return fc, func() {}, nil }}
		var steps []string
		err := p.Upgrade(context.Background(), actorRef{"acme-u-jane", "workspace"}, "base", egressOptions{}, func(s string) { steps = append(steps, s) })
		return fc, steps, err
	}

	fc, steps, err := run(ateapi.ActorState_ACTOR_STATE_RUNNING, "workspace-base-v1")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"egress", "suspend:DURABILITY_MODE_SYNCHRONOUS", "template:acme-u-jane/" + pinned, "repoint:acme-u-jane/" + pinned}
	if !slices.Equal(fc.calls, want) {
		t.Fatalf("calls %v, want %v", fc.calls, want)
	}
	if m := fc.updated.GetMetadata(); m.GetUid() != "uid-1" || m.GetVersion() != 7 || fc.updated.GetStatus() != nil {
		t.Errorf("update preconditions or status: %+v", fc.updated)
	}
	if !slices.Equal(steps, []string{"Saving a snapshot of your workspace", "Switching to the new image"}) {
		t.Errorf("steps %v", steps)
	}

	if fc, _, err := run(ateapi.ActorState_ACTOR_STATE_CRASHED, "workspace-base-v1"); err != nil || fc.calls[1] != "revert" {
		t.Errorf("crashed: %v %v", err, fc.calls)
	}
	if fc, _, err := run(ateapi.ActorState_ACTOR_STATE_SUSPENDED, pinned); err != nil || len(fc.calls) != 0 {
		t.Errorf("already on the template: %v %v", err, fc.calls)
	}
	if fc, _, err := run(ateapi.ActorState_ACTOR_STATE_RESUMING, "workspace-base-v1"); err == nil || slices.ContainsFunc(fc.calls, func(c string) bool {
		return strings.HasPrefix(c, "repoint")
	}) {
		t.Errorf("resuming: %v %v", err, fc.calls)
	}
}
