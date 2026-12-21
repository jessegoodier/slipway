package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"shared/team"
	"slices"
	"sort"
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

// memRegistry is the in-memory registry for handler tests.
type memRegistry struct {
	mu       sync.Mutex
	ws       map[string]*workspace // email
	logs     []requestLog
	limit    int
	visitors map[string]string     // email → groups, from SetVisitorSeen
	names    map[string]string     // extra workspace name → user
	extras   map[string]*workspace // "user#name"
}

func newMemRegistry(ready map[string]string) *memRegistry {
	m := &memRegistry{ws: map[string]*workspace{}, limit: 10}
	for email, user := range ready {
		m.add(email, user)
	}
	return m
}

func (m *memRegistry) add(email, user string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ws[email] = &workspace{User: user, Email: email, Ref: actorRef{"acme-u-" + user, actorName}, Status: statusReady}
}

func (m *memRegistry) Lookup(_ context.Context, email string) (*workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ws, ok := m.ws[email]; ok {
		c := *ws
		c.Email, c.Extras = email, append([]string(nil), ws.Extras...)
		return &c, nil
	}
	return nil, nil
}

func (m *memRegistry) ClaimExtra(_ context.Context, owner *workspace, name, persona string, cfg workspaceConfig) (*workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.names == nil {
		m.names, m.extras = map[string]string{}, map[string]*workspace{}
	}
	if _, taken := m.names[name]; taken {
		return nil, errNameTaken
	}
	if len(m.ws)+len(m.extras) >= m.limit {
		return nil, errFull
	}
	ws := &workspace{User: owner.User, Email: owner.Email, Name: name, Ref: actorRef{owner.Ref.atespace, name},
		Status: statusCreating, Persona: persona, workspaceConfig: cfg, Updated: time.Now()}
	m.names[name], m.extras[owner.User+"#"+name] = owner.User, ws
	for _, o := range m.ws {
		if o.User == owner.User {
			o.Extras = append(o.Extras, name)
			sort.Strings(o.Extras)
		}
	}
	c := *ws
	return &c, nil
}

func (m *memRegistry) Extra(_ context.Context, owner *workspace, name string) (*workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ws, ok := m.extras[owner.User+"#"+name]; ok {
		c := *ws
		return &c, nil
	}
	return nil, nil
}

func (m *memRegistry) SetExtraStatus(_ context.Context, user, name, status, detail string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ws, ok := m.extras[user+"#"+name]
	if !ok {
		return errors.New("no such extra workspace")
	}
	ws.Status, ws.Detail = status, detail
	return nil
}

func (m *memRegistry) DeleteExtra(_ context.Context, user, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.extras[user+"#"+name]; !ok {
		return errors.New("no such extra workspace")
	}
	delete(m.extras, user+"#"+name)
	delete(m.names, name)
	for _, o := range m.ws {
		if o.User == user {
			o.Extras = slices.DeleteFunc(o.Extras, func(n string) bool { return n == name })
		}
	}
	return nil
}

func (m *memRegistry) LookupUser(_ context.Context, user string) (*workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ws := range m.ws {
		if ws.User == user {
			c := *ws
			return &c, nil
		}
	}
	return nil, nil
}

func (m *memRegistry) Claim(_ context.Context, email, persona string, cfg workspaceConfig) (*workspace, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ws, ok := m.ws[email]; ok {
		c := *ws
		return &c, false, nil
	}
	if len(m.ws) >= m.limit {
		return nil, false, errFull
	}
	id := userIDs(email)[0]
	ws := &workspace{User: id, Ref: actorRef{"acme-u-" + id, actorName}, Status: statusCreating, Persona: persona, workspaceConfig: cfg, Updated: time.Now()}
	m.ws[email] = ws
	c := *ws
	return &c, true, nil
}

func (m *memRegistry) Retry(_ context.Context, user string, staleBefore time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ws := range m.ws {
		if ws.User == user && (ws.Status == statusFailed || (ws.Status == statusCreating && ws.Updated.Before(staleBefore))) {
			ws.Status = statusCreating
			return true, nil
		}
	}
	return false, nil
}

func (m *memRegistry) SetStatus(_ context.Context, user, st, detail string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ws := range m.ws {
		if ws.User == user {
			ws.Status, ws.Detail = st, detail
		}
	}
	return nil
}

func (m *memRegistry) BeginUpdate(_ context.Context, user, name, detail string, staleBefore time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ws *workspace
	if name != "" {
		ws = m.extras[user+"#"+name]
	} else {
		for _, w := range m.ws {
			if w.User == user {
				ws = w
			}
		}
	}
	if ws == nil || (ws.Status != statusReady && (ws.Status != statusUpdating || !ws.Updated.Before(staleBefore))) {
		return false, nil
	}
	ws.Status, ws.Detail, ws.Updated = statusUpdating, detail, time.Now()
	return true, nil
}

func (m *memRegistry) SetGitIdentity(_ context.Context, user, name, email string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ws := range m.ws {
		if ws.User == user {
			ws.GitName, ws.GitEmail = name, email
		}
	}
	return nil
}

func (m *memRegistry) SetGroups(_ context.Context, user, groups string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ws := range m.ws {
		if ws.User == user {
			ws.Groups = groups
		}
	}
	return nil
}

func (m *memRegistry) SetIdleTimeout(_ context.Context, user string, d time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ws := range m.ws {
		if ws.User == user {
			ws.IdleTimeout = d
		}
	}
	return nil
}

func (m *memRegistry) SetVisitorSeen(_ context.Context, email, groups string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.visitors == nil {
		m.visitors = map[string]string{}
	}
	m.visitors[email] = groups
	return nil
}

func (m *memRegistry) SetSSOSeen(_ context.Context, user string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ws := range m.ws {
		if ws.User == user {
			ws.SSOSeen = at
		}
	}
	return nil
}

func (m *memRegistry) Log(_ context.Context, e requestLog) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logs = append(m.logs, e)
	return nil
}

type fakeProv struct {
	mu         sync.Mutex
	provErr    error
	provDone   chan struct{}
	provision  []actorRef
	personas   []string
	provOpts   []egressOptions // Provision's, in order
	egress     []string        // EgressPolicy calls: "atespace/name persona kiro=<bool>"
	egressOpts []egressOptions // EgressPolicy options, in order
	egressErr  error
	gitErr     error
	git        []string // "atespace name <email>"
	labels     []string // "atespace label github"
	authKeys   [][]string
	authRefs   []actorRef // AuthorizedKeys targets, in order
	t3Token    string
	t3Err      error
	t3Refs     []actorRef // T3Pair targets, in order
	deleted    []actorRef
	deleteErr  error
}

func (f *fakeProv) Delete(_ context.Context, ref actorRef) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, ref)
	return f.deleteErr
}

func (f *fakeProv) EgressPolicy(_ context.Context, ref actorRef, persona string, opts egressOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.egress = append(f.egress, fmt.Sprintf("%s/%s %s kiro=%v", ref.atespace, ref.name, persona, opts.KiroAPIKey))
	f.egressOpts = append(f.egressOpts, opts)
	return f.egressErr
}

func (f *fakeProv) Provision(_ context.Context, ref actorRef, persona string, opts egressOptions) error {
	f.mu.Lock()
	f.provision = append(f.provision, ref)
	f.personas = append(f.personas, persona)
	f.provOpts = append(f.provOpts, opts)
	f.mu.Unlock()
	if f.provDone != nil {
		defer func() { f.provDone <- struct{}{} }()
	}
	return f.provErr
}
func (f *fakeProv) GitIdentity(_ context.Context, ref actorRef, name, email string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.git = append(f.git, ref.atespace+" "+name+" <"+email+">")
	return f.gitErr
}
func (f *fakeProv) HostLabel(_ context.Context, ref actorRef, label, github string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.labels = append(f.labels, ref.atespace+" "+label+" "+github)
	return nil
}
func (f *fakeProv) AuthorizedKeys(_ context.Context, ref actorRef, keys []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := append([]string(nil), keys...)
	f.authKeys, f.authRefs = append(f.authKeys, cp), append(f.authRefs, ref)
	return nil
}
func (f *fakeProv) T3Pair(_ context.Context, ref actorRef) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t3Refs = append(f.t3Refs, ref)
	if f.t3Err != nil {
		return "", f.t3Err
	}
	if f.t3Token != "" {
		return f.t3Token, nil
	}
	return "TESTPAIRTOKEN", nil
}
func (f *fakeProv) Assignment(context.Context, actorRef) (string, string) {
	return "ate-workspaces/workspace-abc", "ip-10-42-0-1.ec2.internal"
}

func TestUserIDs(t *testing.T) {
	cases := map[string]string{
		"Jane.Doe@example.org": "jane-doe", "a--b__c@example.org": "a-b-c", ".x.@example.org": "x", "@example.org": "user",
		strings.Repeat("a", 70) + "@example.org": strings.Repeat("a", team.MaxUser),
	}
	for email, want := range cases {
		ids := userIDs(email)
		if ids[0] != want || ids[1] != want+"-2" || len(ids) != 9 {
			t.Errorf("userIDs(%q) = %v", email, ids)
		}
		for _, id := range ids {
			if !dnsLabel.MatchString("acme-u-" + id) {
				t.Errorf("acme-u-%s is not a DNS label", id)
			}
		}
	}
}

func onboardReq(g http.Handler, method, path, email, origin string) *httptest.ResponseRecorder {
	return onboardReqGroups(g, method, path, email, origin, "everyone,"+defaultAdminGroups) // an admin
}

func onboardReqGroups(g http.Handler, method, path, email, origin, groups string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	if path == "/quark8s/create" {
		r = httptest.NewRequest(method, path, strings.NewReader("orchestrator=quark"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	r.Host = "t4.example"
	r.Header.Set("X-Forwarded-Email", email)
	r.AddCookie(&http.Cookie{Name: noticeCookie, Value: noticeVersion}) // notice_test.go covers the notice itself
	r.Header.Set("X-Forwarded-Groups", groups)
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestOnboardCreateAndPair(t *testing.T) {
	reg := newMemRegistry(nil)
	prov := &fakeProv{provDone: make(chan struct{}, 1)}
	g := newGateway("X-Forwarded-Email", reg, prov, 8080, &routerDialer{})
	const email = "jane.doe@example.org"

	if w := onboardReq(g, http.MethodGet, "/", email, ""); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/quark8s/settings" {
		t.Fatalf("no workspace: %d %s", w.Code, w.Header().Get("Location"))
	}
	if w := onboardReq(g, http.MethodGet, "/quark8s/settings", email, ""); !strings.Contains(w.Body.String(), "Create my workspace") {
		t.Fatalf("onboarding page: %s", w.Body)
	}
	for _, origin := range []string{"", "https://evil.example", "null"} {
		if w := onboardReq(g, http.MethodPost, "/quark8s/create", email, origin); w.Code != http.StatusForbidden {
			t.Fatalf("origin %q: %d", origin, w.Code)
		}
	}
	if len(reg.ws) != 0 {
		t.Fatal("cross-origin POST claimed a workspace")
	}

	if w := onboardReq(g, http.MethodPost, "/quark8s/create", email, "https://t4.example"); w.Code != http.StatusSeeOther {
		t.Fatalf("create: %d", w.Code)
	}
	if w := onboardReq(g, http.MethodGet, "/quark8s/settings", email, ""); !strings.Contains(w.Body.String(), "acme-u-jane-doe/workspace") {
		t.Fatalf("creating page: %s", w.Body)
	}
	<-prov.provDone
	// A second click while it runs (or after) does not provision again.
	onboardReq(g, http.MethodPost, "/quark8s/create", email, "https://t4.example")
	waitFor(t, func() bool { ws, _ := reg.Lookup(context.Background(), email); return ws.Status == statusReady })
	if len(prov.provision) != 1 || prov.provision[0] != (actorRef{"acme-u-jane-doe", "workspace"}) {
		t.Fatalf("provisioned %v", prov.provision)
	}

	// Ready: "/" is proxied with no pairing step (here: no router, so 502).
	if w := onboardReq(g, http.MethodGet, "/", email, ""); w.Code != http.StatusBadGateway {
		t.Fatalf("/: %d", w.Code)
	}
	w := onboardReq(g, http.MethodPost, "/quark8s/pair", email, "https://t4.example")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("pair: %d %v", w.Code, w.Header())
	}
	waitFor(t, func() bool { reg.mu.Lock(); defer reg.mu.Unlock(); return len(reg.logs) == 2 })
	for i, want := range []string{"create", "pair"} {
		e := reg.logs[i]
		if e.Action != want || e.User != "jane-doe" || e.WorkerPod != "ate-workspaces/workspace-abc" || e.Node == "" || e.Email != email {
			t.Errorf("log %d = %+v", i, e)
		}
	}
	// The desktop pairing button and endpoint are off until APP_WORKSPACE_HOST gives the apps a private path.
	if w := onboardReq(g, http.MethodPost, "/quark8s/pair-desktop", email, "https://t4.example"); w.Code != http.StatusForbidden {
		t.Fatalf("pair-desktop without an app host: %d", w.Code)
	}
	g.appHost = "ws.t4-stage.quark8s.example.com"
	if w := onboardReq(g, http.MethodGet, advancedPath, email, ""); !strings.Contains(w.Body.String(), "Get a pairing code") {
		t.Fatalf("no desktop button: %s", w.Body)
	}
	w = onboardReq(g, http.MethodPost, "/quark8s/pair-desktop", email, "https://t4.example")
	if b := w.Body.String(); !strings.Contains(b, "not available with Quark yet") || strings.Contains(b, "token") || strings.Contains(b, `aria-label="Pairing QR code"`) {
		t.Fatalf("pair-desktop: %d %s", w.Code, b)
	}
	for old, to := range map[string]string{"/_gateway/": settingsPath, "/_gateway/create": settingsPath, "/quark8s": dashboardPath} { // pre-rename links
		if w := onboardReq(g, http.MethodGet, old, email, ""); w.Code != http.StatusMovedPermanently || w.Header().Get("Location") != to {
			t.Fatalf("%s: %d %s", old, w.Code, w.Header().Get("Location"))
		}
	}
	if w := onboardReq(g, http.MethodPost, "/quark8s/pair", "other@example.org", "https://t4.example"); w.Code != http.StatusOK ||
		strings.Contains(w.Header().Get("Location"), "token") {
		t.Fatalf("pair without a workspace: %d %v", w.Code, w.Header())
	}
}

func TestOnboardFailureRetryAndCap(t *testing.T) {
	reg := newMemRegistry(map[string]string{"x@example.org": "x"})
	reg.limit = 2
	prov := &fakeProv{provErr: errors.New("boom"), provDone: make(chan struct{}, 1)}
	g := newGateway("X-Forwarded-Email", reg, prov, 8080, &routerDialer{})
	onboardReq(g, http.MethodPost, "/quark8s/create", "a@example.org", "https://t4.example")
	<-prov.provDone
	waitFor(t, func() bool {
		ws, _ := reg.Lookup(context.Background(), "a@example.org")
		return ws.Status == statusFailed
	})
	if w := onboardReq(g, http.MethodGet, "/quark8s/settings", "a@example.org", ""); !strings.Contains(w.Body.String(), "Try again") ||
		strings.Contains(w.Body.String(), "boom") {
		t.Fatalf("failed page: %s", w.Body)
	}
	prov.mu.Lock()
	prov.provErr = nil
	prov.mu.Unlock()
	onboardReq(g, http.MethodPost, "/quark8s/create", "a@example.org", "https://t4.example")
	<-prov.provDone
	waitFor(t, func() bool {
		ws, _ := reg.Lookup(context.Background(), "a@example.org")
		return ws.Status == statusReady
	})

	w := onboardReq(g, http.MethodPost, "/quark8s/create", "b@example.org", "https://t4.example")
	if !strings.Contains(w.Body.String(), "This cluster is full") {
		t.Fatalf("cap: %d %s", w.Code, w.Body)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal("condition not met")
}

// --- ateProvisioner ---

type fakeControl struct {
	ateapi.ControlClient // unimplemented methods panic
	mu                   sync.Mutex
	calls                []string
	tmpl                 *ateapi.ActorTemplate
	pol                  *ateapi.EgressPolicy
	state                ateapi.ActorState
	gets                 int
	noActor              bool   // GetActor answers NotFound
	actorTemplate        string // GetActor's ActorTemplate.Name, when set
	conflicts            int    // UpdateActorEgressPolicy answers Aborted this many times first
}

func (f *fakeControl) rec(c string) {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
}

func (f *fakeControl) CreateAtespace(context.Context, *ateapi.CreateAtespaceRequest, ...grpc.CallOption) (*ateapi.Atespace, error) {
	f.rec("atespace")
	return nil, status.Error(codes.AlreadyExists, "exists") // a retry after a partial run
}
func (f *fakeControl) CreateActorTemplate(_ context.Context, in *ateapi.CreateActorTemplateRequest, _ ...grpc.CallOption) (*ateapi.ActorTemplate, error) {
	f.rec("template")
	f.tmpl = in.GetActorTemplate()
	return in.GetActorTemplate(), nil
}
func (f *fakeControl) CreateActor(_ context.Context, in *ateapi.CreateActorRequest, _ ...grpc.CallOption) (*ateapi.Actor, error) {
	f.rec("actor:" + in.GetActor().GetActorTemplate().GetAtespace() + "/" + in.GetActor().GetActorTemplate().GetName())
	return in.GetActor(), nil
}
func (f *fakeControl) CreateActorEgressPolicy(_ context.Context, in *ateapi.CreateActorEgressPolicyRequest, _ ...grpc.CallOption) (*ateapi.EgressPolicy, error) {
	f.rec("egress:" + in.GetActor().GetAtespace() + "/" + in.GetActor().GetName())
	if m := in.GetEgressPolicy().GetMetadata(); len(in.GetEgressPolicy().GetRules()) == 0 || m.GetAtespace() != in.GetActor().GetAtespace() || m.GetName() != "default" {
		return nil, status.Error(codes.InvalidArgument, "no rules")
	}
	f.pol = proto.Clone(in.GetEgressPolicy()).(*ateapi.EgressPolicy)
	f.pol.Metadata.Uid, f.pol.Metadata.Version = "uid-1", 1
	return in.GetEgressPolicy(), nil
}
func (f *fakeControl) GetActorEgressPolicy(_ context.Context, in *ateapi.GetActorEgressPolicyRequest, _ ...grpc.CallOption) (*ateapi.EgressPolicy, error) {
	f.rec("get-egress")
	if f.pol == nil {
		return nil, status.Error(codes.NotFound, "no policy")
	}
	return proto.Clone(f.pol).(*ateapi.EgressPolicy), nil
}
func (f *fakeControl) UpdateActorEgressPolicy(_ context.Context, in *ateapi.UpdateActorEgressPolicyRequest, _ ...grpc.CallOption) (*ateapi.EgressPolicy, error) {
	f.rec("update-egress:" + in.GetActor().GetAtespace() + "/" + in.GetActor().GetName())
	if f.conflicts > 0 {
		f.conflicts--
		f.pol.Metadata.Version++ // someone else wrote it
		return nil, status.Error(codes.Aborted, "version changed")
	}
	m := in.GetEgressPolicy().GetMetadata()
	if m.GetUid() != f.pol.GetMetadata().GetUid() || m.GetVersion() != f.pol.GetMetadata().GetVersion() || m.GetName() != "default" || len(in.GetEgressPolicy().GetRules()) == 0 {
		return nil, status.Error(codes.FailedPrecondition, "stale or bad metadata")
	}
	f.pol = proto.Clone(in.GetEgressPolicy()).(*ateapi.EgressPolicy)
	f.pol.Metadata.Version++
	return f.pol, nil
}
func (f *fakeControl) DeleteActorEgressPolicy(_ context.Context, in *ateapi.DeleteActorEgressPolicyRequest, _ ...grpc.CallOption) (*ateapi.EgressPolicy, error) {
	f.rec("delete-egress:" + in.GetActor().GetAtespace() + "/" + in.GetActor().GetName() + "/" + in.GetName())
	if in.GetName() != "default" {
		return nil, status.Error(codes.InvalidArgument, "egress policy name must be default")
	}
	return &ateapi.EgressPolicy{}, nil
}
func (f *fakeControl) DeleteActor(_ context.Context, in *ateapi.DeleteActorRequest, _ ...grpc.CallOption) (*ateapi.Actor, error) {
	f.rec("delete-actor:" + in.GetActor().GetAtespace() + "/" + in.GetActor().GetName())
	return &ateapi.Actor{}, nil
}
func (f *fakeControl) GetActor(context.Context, *ateapi.GetActorRequest, ...grpc.CallOption) (*ateapi.Actor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.noActor {
		return nil, status.Error(codes.NotFound, "no actor")
	}
	f.gets++
	if f.gets == 3 { // running a couple of polls after the resume
		f.state = ateapi.ActorState_ACTOR_STATE_RUNNING
	}
	a := &ateapi.Actor{Status: &ateapi.ActorStatus{State: f.state}}
	if f.actorTemplate != "" {
		a.ActorTemplate = &ateapi.ObjectRef{Name: f.actorTemplate}
	}
	return a, nil
}
func (f *fakeControl) ResumeActor(context.Context, *ateapi.ResumeActorRequest, ...grpc.CallOption) (*ateapi.ResumeActorResponse, error) {
	f.rec("resume")
	f.mu.Lock()
	f.state = ateapi.ActorState_ACTOR_STATE_RESUMING
	f.mu.Unlock()
	return &ateapi.ResumeActorResponse{}, nil
}

func (f *fakeControl) RevertActor(context.Context, *ateapi.RevertActorRequest, ...grpc.CallOption) (*ateapi.RevertActorResponse, error) {
	f.rec("revert")
	f.mu.Lock()
	f.state = ateapi.ActorState_ACTOR_STATE_SUSPENDED
	f.mu.Unlock()
	return &ateapi.RevertActorResponse{}, nil
}

func TestDeleteWorkspaceNamesEgressPolicy(t *testing.T) {
	fc := &fakeControl{}
	p := &ateProvisioner{control: func() (ateapi.ControlClient, func(), error) { return fc, func() {}, nil }}
	if err := p.Delete(context.Background(), actorRef{"acme-u-jane", "extra"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"delete-egress:acme-u-jane/extra/default", "delete-actor:acme-u-jane/extra"}
	if !slices.Equal(fc.calls, want) {
		t.Fatalf("calls %v, want %v", fc.calls, want)
	}
}

// A retry on a workspace whose node went away reverts it to its snapshot and resumes it.
func TestProvisionRevertsCrashed(t *testing.T) {
	fc := &fakeControl{state: ateapi.ActorState_ACTOR_STATE_CRASHED}
	p := &ateProvisioner{templateDir: testTemplates, egressFile: testTemplates + "/egress-policy.yaml",
		pollEvery: time.Millisecond, control: func() (ateapi.ControlClient, func(), error) { return fc, func() {}, nil }}
	if err := p.Provision(context.Background(), actorRef{"acme-u-jane", "workspace"}, "base", egressOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(fc.calls[len(fc.calls)-2:], " "); got != "revert resume" {
		t.Fatalf("calls %q", fc.calls)
	}
}

// Provision uses the real manifests from the chart, in the user's own atespace.
func TestProvisionFromManifests(t *testing.T) {
	fc := &fakeControl{state: ateapi.ActorState_ACTOR_STATE_SUSPENDED}
	p := &ateProvisioner{templateDir: testTemplates, egressFile: testTemplates + "/egress-policy.yaml",
		pollEvery: time.Millisecond,
		control:   func() (ateapi.ControlClient, func(), error) { return fc, func() {}, nil }}
	if err := p.Provision(context.Background(), actorRef{"acme-u-jane", "workspace"}, "base", egressOptions{}); err != nil {
		t.Fatal(err)
	}
	want := "atespace template actor:acme-u-jane/" + fc.tmpl.GetMetadata().GetName() + " get-egress egress:acme-u-jane/workspace resume"
	if got := strings.Join(fc.calls, " "); got != want {
		t.Fatalf("calls %q, want %q", got, want)
	}
	if fc.tmpl.GetMetadata().GetAtespace() != "acme-u-jane" || fc.tmpl.GetContainers()[0].GetImage() == "" {
		t.Fatalf("template %v", fc.tmpl.GetMetadata())
	}
}

func TestProvisionPersona(t *testing.T) {
	dir := t.TempDir()
	base, err := os.ReadFile(testTemplates + "/template-base.yaml")
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Replace(string(base), "name: workspace-base-v", "name: workspace-frontend-dev-v", 1)
	for name, body := range map[string]string{"template-base.yaml": string(base), "template-frontend-dev.yaml": other} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fc := &fakeControl{state: ateapi.ActorState_ACTOR_STATE_SUSPENDED}
	p := &ateProvisioner{templateDir: dir, egressFile: testTemplates + "/egress-policy.yaml",
		pollEvery: time.Millisecond, control: func() (ateapi.ControlClient, func(), error) { return fc, func() {}, nil }}
	if err := p.Provision(context.Background(), actorRef{"acme-u-jane", "workspace"}, "frontend-dev", egressOptions{}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(fc.tmpl.GetMetadata().GetName(), "workspace-frontend-dev-v") {
		t.Fatalf("template %v image %q", fc.tmpl.GetMetadata(), fc.tmpl.GetContainers()[0].GetImage())
	}
	for _, bad := range []string{"../base", "a/b", "Base", "-x", "nope"} {
		if err := p.Provision(context.Background(), actorRef{"acme-u-jane", "workspace"}, bad, egressOptions{}); err == nil {
			t.Errorf("persona %q provisioned", bad)
		}
	}
	ps, err := loadPersonas(dir, "base")
	if err != nil || !reflect.DeepEqual(ps.names, []string{"base", "frontend-dev"}) {
		t.Fatalf("loadPersonas: %v %v", ps, err)
	}
	if _, err := loadPersonas(dir, "sre-ops"); err == nil {
		t.Error("missing default persona accepted")
	}
}

func TestSREPersonaIsExtraOnly(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"base", "sre"} {
		if err := os.WriteFile(templatePath(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ps, err := loadPersonas(dir, "base")
	if err != nil {
		t.Fatal(err)
	}
	if !ps.has("sre") || ps.allowsPrimary("sre") || !reflect.DeepEqual(ps.primaryNames(), []string{"base"}) {
		t.Fatalf("unexpected persona availability: %v", ps)
	}
	if _, err := parseTeams("team=sre", ps); err == nil {
		t.Error("group can select SRE as a primary persona")
	}
	if _, err := loadPersonas(dir, "sre"); err == nil {
		t.Error("SRE accepted as the primary default")
	}
}

func TestProvisionVariants(t *testing.T) {
	// Like kind, synthesize the SRE template before its first ECR pin.
	dir := t.TempDir()
	for _, name := range []string{"template-base.yaml", "template-engineering.yaml", "bedrock-env.yaml"} {
		data, err := os.ReadFile(testTemplates + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+"/"+name, data, 0600); err != nil {
			t.Fatal(err)
		}
		if name == "template-base.yaml" {
			sre := strings.NewReplacer("workspace-base-v", "workspace-sre-v", "workspace/base@", "workspace/sre@").Replace(string(data))
			if err := os.WriteFile(dir+"/template-sre.yaml", []byte(sre), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, persona := range []string{"base", "engineering", "sre"} {
		for _, ui := range []string{"quark", "t3", "paperclip"} {
			for _, want := range []bool{true, false} {
				fc := &fakeControl{state: ateapi.ActorState_ACTOR_STATE_SUSPENDED}
				p := &ateProvisioner{templateDir: dir, egressFile: testTemplates + "/egress-policy.yaml",
					pollEvery: time.Millisecond, control: func() (ateapi.ControlClient, func(), error) { return fc, func() {}, nil }}
				cfg := workspaceConfig{Orchestrator: ui, Bedrock: want}
				if err := p.Provision(t.Context(), actorRef{"acme-u-jane", "workspace"}, persona, egressOptions{workspaceConfig: cfg}); err != nil {
					t.Fatal(err)
				}
				if !strings.HasPrefix(fc.tmpl.Metadata.Name, cfg.prefix()+"workspace-"+persona+"-v") {
					t.Fatal(fc.tmpl.Metadata.Name)
				}
				bedrock := false
				for _, r := range fc.pol.GetRules() {
					bedrock = bedrock || slices.Contains(r.GetHttp().GetHostnames(), "bedrock-proxy.slipway-acme.svc.cluster.local")
				}
				env := false
				active := "quark"
				for _, e := range fc.tmpl.GetContainers()[0].GetEnv() {
					if e.Name == "WORKSPACE_UI" {
						active = e.Value
					}
					env = env || e.GetName() == "CLAUDE_CODE_USE_BEDROCK"
				}
				path := fc.tmpl.Containers[0].GetWakeupProbe().GetHttpGet().GetPath()
				if (path == "/quark8s/ready") != (ui == "paperclip") {
					t.Fatalf("%s wakeup probe: %q", ui, path)
				}
				if active != ui {
					t.Fatalf("got %s, want %s", active, ui)
				}
				if bedrock != want || env != want || len(fc.pol.GetRules()) < 4 {
					t.Errorf("%s: bedrock rule %v, env %v, %d rules", persona, bedrock, env, len(fc.pol.GetRules()))
				}
			}
		}
	}
}

func TestTeams(t *testing.T) {
	ps := &personaSet{names: []string{"base", "claude", "engineering"}, def: "base"}
	tm, err := parseTeams(" quark8s_admins=claude, kc_eng=engineering ,", ps)
	if err != nil || len(tm) != 2 {
		t.Fatalf("parseTeams: %v %v", tm, err)
	}
	for _, bad := range []string{"x=nope", "=base", "nogroup", "a=../base"} {
		if _, err := parseTeams(bad, ps); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	cases := []struct {
		headers []string
		want    string
	}{
		{nil, "base"},
		{[]string{"other"}, "base"},
		{[]string{"kc_eng"}, "engineering"},
		{[]string{"kc_eng,quark8s_admins"}, "claude"}, // list order wins, not header order
		{[]string{"x", " kc_eng"}, "engineering"},
		{[]string{"quark8s_admins_x"}, "base"},
	}
	for _, c := range cases {
		if got := tm.pick(c.headers, "base"); got != c.want {
			t.Errorf("pick(%q) = %q, want %q", c.headers, got, c.want)
		}
	}
	if got := groupList([]string{"zz, kc_eng", "", "aa,zz"}); got != "aa,kc_eng,zz" {
		t.Errorf("groupList %q", got)
	}
	if got := tm.teamGroups("aa,quark8s_admins,kc_eng"); len(got) != 2 || got[0] != "quark8s_admins" || got[1] != "kc_eng" {
		t.Errorf("teamGroups %q", got)
	}
}

// The settings page records the user's quark8s_* SSO groups when they change; no header leaves them alone.
func TestNoteGroups(t *testing.T) {
	reg := newMemRegistry(map[string]string{"jane@example.org": "jane"})
	g := newGateway("X-Forwarded-Email", reg, &fakeProv{}, 8080, nil)
	get := func(groups string) {
		r := httptest.NewRequest(http.MethodGet, settingsPath, nil)
		r.Header.Set("X-Forwarded-Email", "jane@example.org")
		r.AddCookie(&http.Cookie{Name: noticeCookie, Value: noticeVersion})
		if groups != "" {
			r.Header.Set("X-Forwarded-Groups", groups)
		}
		g.ServeHTTP(httptest.NewRecorder(), r)
	}
	groups := func() string {
		for i := 0; i < 100; i++ { // the write is asynchronous
			if ws, _ := reg.Lookup(context.Background(), "jane@example.org"); ws.Groups != "" {
				return ws.Groups
			}
			time.Sleep(10 * time.Millisecond)
		}
		return ""
	}
	get("kc_eng, quark8s_admins, quark8s_users")
	if got := groups(); got != "quark8s_admins,quark8s_users" {
		t.Fatalf("groups %q", got)
	}
	get("")
	time.Sleep(50 * time.Millisecond)
	if got := groups(); got != "quark8s_admins,quark8s_users" {
		t.Errorf("no header changed groups to %q", got)
	}
}

func TestPersonaChoice(t *testing.T) {
	const email, origin = "jane.doe@example.org", "https://t4.example"
	post := func(g http.Handler, email, persona string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/quark8s/create", strings.NewReader(url.Values{"orchestrator": {"quark"}, "persona": {persona}}.Encode()))
		r.Host = "t4.example"
		r.Header.Set("X-Forwarded-Email", email)
		r.Header.Set("X-Forwarded-Groups", "everyone,quark8s_admins")
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w
	}
	newG := func(adm string) (*gateway, *memRegistry, *fakeProv) {
		reg, prov := newMemRegistry(nil), &fakeProv{provDone: make(chan struct{}, 1)}
		g := newGateway("X-Forwarded-Email", reg, prov, 8080, &routerDialer{})
		g.personas = &personaSet{names: []string{"backend-dev", "base", "sre"}, def: "base"}
		g.admins = parseAdminGroups(adm)
		return g, reg, prov
	}

	// An admin (quark8s_admins is in ADMIN_GROUPS): the form offers the personas and the pick is used.
	g, reg, prov := newG("quark8s_admins")
	if w := onboardReq(g, http.MethodGet, setupPath, email, ""); !strings.Contains(w.Body.String(), `value="backend-dev"`) ||
		!strings.Contains(w.Body.String(), `<option value="base" selected>base</option>`) ||
		strings.Contains(w.Body.String(), `value="sre"`) {
		t.Fatalf("no persona select: %s", w.Body)
	}
	if w := post(g, email, "backend-dev"); w.Code != http.StatusSeeOther {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	<-prov.provDone
	if reg.ws[email].Persona != "backend-dev" || prov.personas[0] != "backend-dev" {
		t.Fatalf("persona %q, provisioned %v", reg.ws[email].Persona, prov.personas)
	}

	// Unknown persona: nothing is claimed.
	g, reg, _ = newG("quark8s_admins")
	if w := post(g, email, "../etc"); !strings.Contains(w.Body.String(), "Unknown persona.") || len(reg.ws) != 0 {
		t.Fatalf("unknown persona: %d %s", w.Code, w.Body)
	}

	if w := post(g, email, "sre"); !strings.Contains(w.Body.String(), "only available for extra workspaces") || len(reg.ws) != 0 {
		t.Fatalf("SRE primary workspace: %d %s", w.Code, w.Body)
	}

	// Not an admin: no select, a forged pick is refused, and the default is used.
	g, reg, prov = newG("other_admins")
	if w := onboardReq(g, http.MethodGet, setupPath, email, ""); strings.Contains(w.Body.String(), "<select") {
		t.Fatalf("select for a non-admin: %s", w.Body)
	}
	if w := post(g, email, "backend-dev"); !strings.Contains(w.Body.String(), "Only admins") || len(reg.ws) != 0 {
		t.Fatalf("forged pick: %d %s", w.Code, w.Body)
	}
	if w := post(g, email, ""); w.Code != http.StatusSeeOther {
		t.Fatalf("create: %d", w.Code)
	}
	<-prov.provDone
	if reg.ws[email].Persona != "base" || prov.personas[0] != "base" {
		t.Fatalf("persona %q, provisioned %v", reg.ws[email].Persona, prov.personas)
	}
	if !g.admins.member([]string{"x, other_admins"}) || g.admins.member([]string{"everyone,quark8s_admins"}) {
		t.Fatal("admin list")
	}

	// A non-admin in a mapped group gets that team's persona, and may also send it explicitly.
	for _, form := range []string{"", "backend-dev"} {
		g, reg, prov = newG("other_admins")
		g.teams = teams{{"be_team", "backend-dev"}}
		r := httptest.NewRequest(http.MethodPost, "/quark8s/create", strings.NewReader(url.Values{"orchestrator": {"quark"}, "persona": {form}}.Encode()))
		r.Host = "t4.example"
		r.Header.Set("X-Forwarded-Email", email)
		r.Header.Set("X-Forwarded-Groups", "everyone,be_team")
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != http.StatusSeeOther {
			t.Fatalf("team create %q: %d %s", form, w.Code, w.Body)
		}
		<-prov.provDone
		if reg.ws[email].Persona != "backend-dev" || prov.personas[0] != "backend-dev" {
			t.Fatalf("team persona %q, provisioned %v", reg.ws[email].Persona, prov.personas)
		}
	}
}

func TestGitIdentityDefaults(t *testing.T) {
	const sso = "jane.doe@example.org"
	cases := []struct {
		ws         workspace
		name, mail string
		saved      bool
	}{
		{workspace{}, "jane.doe", sso, false},
		{workspace{GitHubLogin: "(unknown)"}, "jane.doe", sso, false},
		{workspace{GitHubLogin: "octo"}, "octo", "octo@users.noreply.github.com", false},
		{workspace{GitHubLogin: "octo", GitHubID: 42}, "octo", "42+octo@users.noreply.github.com", false},
		{workspace{GitHubLogin: "octo", GitHubID: 42, GitName: "Jane Doe", GitEmail: "jd@example.com"}, "Jane Doe", "jd@example.com", true},
	}
	for _, c := range cases {
		if n, m, s := gitIdentity(&c.ws, sso); n != c.name || m != c.mail || s != c.saved {
			t.Errorf("gitIdentity(%+v) = %q %q %v", c.ws, n, m, s)
		}
	}
	for _, bad := range []string{"", "-c", "a<b", "a\nb", strings.Repeat("a", 101)} {
		if gitName.MatchString(bad) {
			t.Errorf("name %q accepted", bad)
		}
	}
	for _, bad := range []string{"a", "a@", "@b", "-x@b", "a b@c", "a@b\n", "<a@b>"} {
		if gitEmail.MatchString(bad) {
			t.Errorf("email %q accepted", bad)
		}
	}
}

func gitForm(g http.Handler, email, origin, name, mail string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/quark8s/git", strings.NewReader(url.Values{"name": {name}, "email": {mail}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Host = "t4.example"
	r.Header.Set("X-Forwarded-Email", email)
	r.AddCookie(&http.Cookie{Name: noticeCookie, Value: noticeVersion})
	r.Header.Set("Origin", origin)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestGitIdentitySave(t *testing.T) {
	const email = "jane.doe@example.org"
	reg := newMemRegistry(map[string]string{email: "jane-doe"})
	reg.ws[email].GitHubLogin, reg.ws[email].GitHubID = "octo", 42
	prov := &fakeProv{}
	g := newGateway("X-Forwarded-Email", reg, prov, 8080, &routerDialer{})

	if w := onboardReq(g, http.MethodGet, "/quark8s/settings", email, ""); !strings.Contains(w.Body.String(), `value="42&#43;octo@users.noreply.github.com"`) ||
		!strings.Contains(w.Body.String(), "Not saved yet") {
		t.Fatalf("prefill: %s", w.Body)
	}
	if w := gitForm(g, email, "https://evil.example", "x", "x@y"); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin: %d", w.Code)
	}
	if w := gitForm(g, email, "https://t4.example", "-c core.pager=x", "a@b"); !strings.Contains(w.Body.String(), "Enter a name") {
		t.Fatalf("invalid accepted: %s", w.Body)
	}
	if len(prov.git) != 0 || reg.ws[email].GitName != "" {
		t.Fatal("rejected forms changed something")
	}
	if w := gitForm(g, email, "https://t4.example", " Jane Doe ", "jd@example.com"); !strings.Contains(w.Body.String(), "Saved. git in your workspace") {
		t.Fatalf("save: %s", w.Body)
	}
	if reg.ws[email].GitName != "Jane Doe" || len(prov.git) != 1 || prov.git[0] != "acme-u-jane-doe Jane Doe <jd@example.com>" {
		t.Fatalf("stored %+v pushed %v", reg.ws[email], prov.git)
	}
	prov.gitErr = errors.New("HTTP 404")
	if w := gitForm(g, email, "https://t4.example", "Jane", "jd@example.com"); !strings.Contains(w.Body.String(), "could not be updated") ||
		reg.ws[email].GitName != "Jane" {
		t.Fatalf("push failure: %s", w.Body)
	}
}

func TestProvisionSetsDefaultGitIdentity(t *testing.T) {
	reg := newMemRegistry(nil)
	prov := &fakeProv{provDone: make(chan struct{}, 1)}
	g := newGateway("X-Forwarded-Email", reg, prov, 8080, &routerDialer{})
	onboardReq(g, http.MethodPost, "/quark8s/create", "jane.doe@example.org", "https://t4.example")
	<-prov.provDone
	waitFor(t, func() bool { prov.mu.Lock(); defer prov.mu.Unlock(); return len(prov.git) == 1 })
	if prov.git[0] != "acme-u-jane-doe jane.doe <jane.doe@example.org>" {
		t.Fatalf("pushed %v", prov.git)
	}
	waitFor(t, func() bool { prov.mu.Lock(); defer prov.mu.Unlock(); return len(prov.labels) == 1 })
	if prov.labels[0] != "acme-u-jane-doe jane-doe@ip-10-42-0-1 " {
		t.Fatalf("host label %v", prov.labels)
	}
}

func TestHostLabel(t *testing.T) {
	cases := []struct{ login, node, want string }{
		{"octo", "ip-10-42-4-123.ec2.internal", "octo@ip-10-42-4-123"},
		{"", "ip-10-42-4-123.ec2.internal", "u1@ip-10-42-4-123"},
		{"(unknown)", "ip-10-42-4-123", "u1@ip-10-42-4-123"},
		{"octo", "", ""},
	}
	for _, c := range cases {
		if got := hostLabel(&workspace{User: "u1", GitHubLogin: c.login}, c.node); got != c.want {
			t.Errorf("hostLabel(%q, %q) = %q, want %q", c.login, c.node, got, c.want)
		}
	}
}

func TestRefreshHostLabelPushesChanges(t *testing.T) {
	prov := &fakeProv{}
	g := newGateway("X-Forwarded-Email", newMemRegistry(nil), prov, 8080, &routerDialer{})
	ws := &workspace{User: "u1", Ref: actorRef{atespace: "acme-u-u1", name: "workspace"}, Status: statusReady}
	g.refreshHostLabel(ws)
	g.refreshHostLabel(ws) // unchanged: not pushed again
	ws.GitHubLogin = "octo"
	g.refreshHostLabel(ws)
	want := []string{"acme-u-u1 u1@ip-10-42-0-1 ", "acme-u-u1 octo@ip-10-42-0-1 octo"}
	if strings.Join(prov.labels, "|") != strings.Join(want, "|") {
		t.Fatalf("pushed %q, want %q", prov.labels, want)
	}
}

func TestAdminGroupsMember(t *testing.T) {
	a := parseAdminGroups(" quark8s_admins, ops_oncall ,")
	for _, c := range []struct {
		headers []string
		want    bool
	}{
		{nil, false},                                        // no groups header: fail closed
		{[]string{""}, false},                               // empty header
		{[]string{"quark8s_users"}, false},                  // signed in, but not an admin
		{[]string{"quark8s_admins_old"}, false},             // prefix of another group is not membership
		{[]string{"x_quark8s_admins"}, false},               // nor is a suffix
		{[]string{"Quark8s_Admins"}, false},                 // group_claim names are exact
		{[]string{"quark8s_admins"}, true},                  // member
		{[]string{"ops_oncall"}, true},                      // any listed group counts
		{[]string{"a, quark8s_admins ,b"}, true},            // in a comma list, padded
		{[]string{"quark8s_users", "quark8s_admins"}, true}, // in a second header value
	} {
		if got := a.member(c.headers); got != c.want {
			t.Errorf("member(%q) = %v, want %v", c.headers, got, c.want)
		}
	}
	if parseAdminGroups("").member([]string{"quark8s_admins"}) || parseAdminGroups(" , ").member([]string{""}) {
		t.Error("no admin groups configured must mean no admins")
	}
}

func TestAdvancedSettingsGate(t *testing.T) {
	const email = "jane.doe@example.org"
	reg := newMemRegistry(map[string]string{email: "jane-doe"})
	g := newGateway("X-Forwarded-Email", reg, &fakeProv{}, 8080, &routerDialer{})
	g.appHost, g.sshKeys = "ws.t4.example", newMemSSHKeyStore()
	asUser := func(method, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Host = "t4.example"
		r.Header.Set("X-Forwarded-Email", email)
		r.Header.Set("X-Forwarded-Groups", "quark8s_users")
		r.Header.Set("Origin", "https://t4.example")
		r.AddCookie(&http.Cookie{Name: noticeCookie, Value: noticeVersion})
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w
	}
	for path := range advancedRoutes {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			if w := asUser(method, path); w.Code != http.StatusForbidden {
				t.Errorf("non-admin %s %s: %d", method, path, w.Code)
			}
		}
	}
	if b := asUser(http.MethodGet, settingsPath).Body.String(); strings.Contains(b, advancedPath) || strings.Contains(b, "Advanced settings") {
		t.Errorf("non-admin settings page links the advanced page: %s", b)
	}
	if b := onboardReq(g, http.MethodGet, settingsPath, email, "").Body.String(); !strings.Contains(b, `href="/quark8s/settings/advanced#apps">Pair mobile app`) {
		t.Errorf("admin settings page has no advanced nav: %s", b)
	}
	b := onboardReq(g, http.MethodGet, advancedPath, email, "").Body.String()
	for _, want := range []string{`<h1>Advanced settings</h1>`, `id="apps"`, "Get a pairing code", `id="personas"`} {
		if !strings.Contains(b, want) {
			t.Errorf("advanced page lacks %q", want)
		}
	}
	if strings.Contains(b, `id="github"`) {
		t.Error("advanced page shows the setup steps")
	}
}

func TestSettingsSteps(t *testing.T) {
	const email = "jane.doe@example.org"
	const installLink = `href="https://github.com/apps/my-app/installations/new"`
	reg := newMemRegistry(map[string]string{email: "jane-doe"})
	g := newGateway("X-Forwarded-Email", reg, &fakeProv{}, 8080, &routerDialer{})
	g.github = newGitHubConnect("cid", "secret", "my-app", []string{"https://t4.example"}, nil)
	g.bob = &memAPIKeys{keys: map[string]string{}}
	done := `aria-label="done"`
	if b := onboardReq(g, http.MethodGet, settingsPath, "new@example.org", "").Body.String(); strings.Contains(b, installLink) || strings.Contains(b, "Install GitHub App") {
		t.Error("settings page for a user without a workspace shows the Repository access box")
	}
	// Ready workspace: step 1 done (nav and heading); GitHub, git identity and Bob not yet.
	b := onboardReq(g, http.MethodGet, settingsPath, email, "").Body.String()
	if n := strings.Count(b, done); n != 2 {
		t.Errorf("ready, nothing else set: %d checkmarks, want 2", n)
	}
	if !strings.Contains(b, `href="https://bob.ibm.com/admin/apikeys" target="_blank" rel="noopener noreferrer"`) || !strings.Contains(b, `Optional`) {
		t.Errorf("Bob step: %s", b)
	}
	reg.mu.Lock()
	ws := reg.ws[email]
	ws.GitHubLogin, ws.GitName, ws.GitEmail, ws.BobKeySaved = "janedoe", "Jane", "jane@example.com", time.Now()
	reg.mu.Unlock()
	b = onboardReq(g, http.MethodGet, settingsPath, email, "").Body.String()
	if n := strings.Count(b, done); n != 8 {
		t.Errorf("all four steps done: %d checkmarks, want 8", n)
	}
	if strings.Contains(b, installLink) || strings.Contains(b, "Install GitHub App") {
		t.Error("settings page for a connected user still shows the GitHub App install link")
	}
	if !strings.Contains(b, `href="/quark8s/settings/advanced#repo-access">Repository access</a>`) {
		t.Error("admin settings nav lacks the Repository access link")
	}
	adv := onboardReq(g, http.MethodGet, advancedPath, email, "").Body.String()
	for _, want := range []string{`id="repo-access"`, "Install the GitHub App on your account", installLink, "Install GitHub App"} {
		if !strings.Contains(adv, want) {
			t.Errorf("advanced page lacks %q", want)
		}
	}
	g.github = newGitHubConnect("cid", "secret", "", []string{"https://t4.example"}, nil)
	if adv := onboardReq(g, http.MethodGet, advancedPath, email, "").Body.String(); strings.Contains(adv, `id="repo-access"`) || strings.Contains(adv, "#repo-access") {
		t.Error("advanced page shows Repository access without an install URL")
	}
	if b := onboardReq(g, http.MethodGet, settingsPath, email, "").Body.String(); strings.Contains(b, "#repo-access") {
		t.Error("settings nav links Repository access without an install URL")
	}
	g.github = newGitHubConnect("cid", "secret", "my-app", []string{"https://t4.example"}, nil)
	// Creating: GitHub can be connected already; git identity waits for the workspace.
	reg.mu.Lock()
	ws.Status, ws.GitHubLogin = statusCreating, ""
	reg.mu.Unlock()
	b = onboardReq(g, http.MethodGet, settingsPath, email, "").Body.String()
	if !strings.Contains(b, "Connect GitHub") || strings.Contains(b, `id="gitname"`) {
		t.Errorf("creating page: %s", b)
	}
}

// A settings visit without a workspace records the visitor and their quark8s_* groups for the Groups page, once per hour per
// replica; a user with a workspace is recorded on USER# instead (TestNoteGroups).
func TestNoteVisitor(t *testing.T) {
	reg := newMemRegistry(map[string]string{"jane@example.org": "jane"})
	g := newGateway("X-Forwarded-Email", reg, &fakeProv{}, 8080, nil)
	visitor := func(email string) (string, bool) {
		for i := 0; i < 100; i++ { // the write is asynchronous
			reg.mu.Lock()
			v, ok := reg.visitors[email]
			reg.mu.Unlock()
			if ok {
				return v, true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return "", false
	}
	onboardReqGroups(g, http.MethodGet, settingsPath, "new@example.org", "", "quark8s_users, aaa")
	if v, ok := visitor("new@example.org"); !ok || v != "quark8s_users" {
		t.Fatalf("visitor %q %v", v, ok)
	}
	reg.mu.Lock()
	delete(reg.visitors, "new@example.org")
	reg.mu.Unlock()
	onboardReqGroups(g, http.MethodGet, settingsPath, "new@example.org", "", "quark8s_users")
	onboardReqGroups(g, http.MethodGet, settingsPath, "jane@example.org", "", "quark8s_users")
	time.Sleep(50 * time.Millisecond)
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if len(reg.visitors) != 0 {
		t.Errorf("recorded again within the hour, or a workspace user as a visitor: %v", reg.visitors)
	}
}

func TestGroupsOf(t *testing.T) {
	st := &adminStats{
		Users:    []adminUser{{User: "b", Email: "b@x.com", Groups: []string{"g2", "g1"}}, {User: "a", Email: "a@x.com"}},
		Visitors: []adminUser{{Email: "B@x.com", Groups: []string{"old"}}, {Email: "c@x.com", Groups: []string{"g1"}}},
	}
	people, groups := groupsOf(st)
	if len(people) != 3 || people[0].Email != "a@x.com" || people[1].User != "b" || people[2].Email != "c@x.com" {
		t.Fatalf("people %+v", people)
	}
	want := []groupRow{{"g1", []string{"b@x.com", "c@x.com"}}, {"g2", []string{"b@x.com"}}, {"", []string{"a@x.com"}}}
	if !reflect.DeepEqual(groups, want) {
		t.Errorf("groups %+v, want %+v", groups, want)
	}
}

func TestValidWorkspaceName(t *testing.T) {
	for name, want := range map[string]bool{
		"team-eng": true, "be2": true, "a1": true,
		"a": false, "2fast": false, "-x": false, "x-": false, "Upper": false, "has_underscore": false, "dot.ted": false,
		"xn--punycode": false, "a--b": false, strings.Repeat("a", 31): false, strings.Repeat("a", 30): true,
		"workspace": false, "ws": false, "vpn": false, "t4-stage": false, // quark8s's own hosts and the main actor
	} {
		if got := validWorkspaceName(name); got != want {
			t.Errorf("validWorkspaceName(%q) = %v, want %v", name, got, want)
		}
	}
}

// An admin creates an extra workspace in their own atespace, it gets their SSH keys, and deleting it frees its name.
func TestExtraWorkspaces(t *testing.T) {
	const email, origin = "jane.doe@example.org", "https://t4.example"
	reg := newMemRegistry(map[string]string{email: "jane-doe", "joe@example.org": "joe"})
	prov := &fakeProv{provDone: make(chan struct{}, 4)}
	g := newGateway("X-Forwarded-Email", reg, prov, 8080, &routerDialer{})
	g.personas = &personaSet{names: []string{"base", "engineering"}, def: "base"}
	g.sshKeys = newMemSSHKeyStore()
	g.actorRunning = func(context.Context, actorRef) (bool, error) { return true, nil }
	key := genEd25519Line(t, "jane@laptop")
	manual, _ := ValidateAuthorizedKeys(key)
	_ = g.sshKeys.SaveSSHKeys(context.Background(), "jane-doe", manual, false, false)
	post := func(email, path, groups string, form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		r.Host = "t4.example"
		r.Header.Set("X-Forwarded-Email", email)
		r.Header.Set("X-Forwarded-Groups", groups)
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w
	}
	create := url.Values{"orchestrator": {"quark"}, "name": {"kc-eng"}, "persona": {"engineering"}}
	if w := post(email, "/quark8s/workspaces", "quark8s_users", create); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin create: %d", w.Code)
	}
	for _, bad := range []url.Values{{"name": {"ws"}, "persona": {"base"}}, {"name": {"Bad_Name"}, "persona": {"base"}},
		{"name": {"ok-name"}, "persona": {"../etc"}}} {
		if w := post(email, "/quark8s/workspaces", "quark8s_admins", bad); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `class="flash err"`) {
			t.Errorf("bad create %v: %d", bad, w.Code)
		}
	}
	if w := post(email, "/quark8s/workspaces", "quark8s_admins", create); w.Code != http.StatusSeeOther {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	<-prov.provDone
	ref := actorRef{"acme-u-jane-doe", "kc-eng"}
	waitFor(t, func() bool {
		prov.mu.Lock()
		defer prov.mu.Unlock()
		return slices.Contains(prov.authRefs, ref)
	})
	prov.mu.Lock()
	if len(prov.provision) != 1 || prov.provision[0] != ref || prov.personas[0] != "engineering" ||
		!slices.Contains(prov.git, "acme-u-jane-doe jane.doe <jane.doe@example.org>") {
		t.Errorf("provisioned %v %v, git %v", prov.provision, prov.personas, prov.git)
	}
	prov.mu.Unlock()
	if w := post("joe@example.org", "/quark8s/workspaces", "quark8s_admins", create); !strings.Contains(w.Body.String(), "is taken") {
		t.Errorf("another user took the name: %s", w.Body)
	}
	b := onboardReq(g, http.MethodGet, settingsPath, email, "").Body.String()
	if !strings.Contains(b, "<b class=\"nw\">kc-eng</b>") || !strings.Contains(b, `<span class="pill ready">Ready</span>`) {
		t.Errorf("settings page lacks the workspace: %s", b)
	}
	if !strings.Contains(b, `href="`+switchPath+`?name=kc-eng" target="_blank"`) {
		t.Errorf("settings page lacks the open link: %s", b)
	}
	if b := onboardReq(g, http.MethodGet, advancedPath, email, "").Body.String(); strings.Contains(b, "<b class=\"nw\">kc-eng</b>") ||
		!strings.Contains(b, `<h2>New workspace</h2>`) {
		t.Errorf("advanced page still lists workspaces, or lacks New workspace: %s", b)
	}
	testSwitchToExtra(t, g, post)
	// Only the owner can delete it: joe's request looks up WS#joe#kc-eng, which doesn't exist.
	if w := post("joe@example.org", "/quark8s/workspaces/delete", "quark8s_admins", url.Values{"name": {"kc-eng"}}); !strings.Contains(w.Body.String(), "No such workspace") {
		t.Errorf("other user's delete: %s", w.Body)
	}
	if w := post(email, "/quark8s/workspaces/delete", "quark8s_admins", url.Values{"name": {"kc-eng"}}); !strings.Contains(w.Body.String(), "Deleted kc-eng") ||
		!strings.Contains(w.Body.String(), "<h1>Settings</h1>") || strings.Contains(w.Body.String(), "<b class=\"nw\">kc-eng</b>") {
		t.Fatalf("delete (renders the settings table without it): %s", w.Body)
	}
	if len(prov.deleted) != 1 || prov.deleted[0] != ref {
		t.Errorf("deleted %v", prov.deleted)
	}
	if w := post("joe@example.org", "/quark8s/workspaces", "quark8s_admins", create); w.Code != http.StatusSeeOther {
		t.Errorf("name not freed: %d %s", w.Code, w.Body)
	}
	<-prov.provDone
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// testSwitchToExtra opens jane's ready extra workspace kc-eng in the browser and checks where requests are proxied.
func testSwitchToExtra(t *testing.T, g *gateway, post func(email, path, groups string, form url.Values) *httptest.ResponseRecorder) {
	t.Helper()
	const email = "jane.doe@example.org"
	var got actorRef
	var gotCookie string
	g.proxy.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		got, gotCookie = r.Context().Value(actorKey{}).(actorRef), r.Header.Get("Cookie")
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})
	get := func(groups string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		got = actorRef{}
		r := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
		r.Header.Set("X-Forwarded-Email", email)
		r.Header.Set("X-Forwarded-Groups", groups)
		for _, c := range cookies {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w
	}
	cleared := func(w *httptest.ResponseRecorder) bool {
		for _, c := range w.Result().Cookies() {
			if c.Name == extraCookie && c.MaxAge < 0 {
				return true
			}
		}
		return false
	}

	w := post(email, "/quark8s/workspaces/open", "quark8s_admins", url.Values{"name": {"kc-eng"}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" ||
		!strings.Contains(w.Header().Get("Set-Cookie"), extraCookie+"=kc-eng") {
		t.Fatalf("open: %d %v", w.Code, w.Header())
	}
	sw := &http.Cookie{Name: extraCookie, Value: "kc-eng"}
	other := &http.Cookie{Name: "quark_pref", Value: "s"}
	if get("quark8s_admins", sw, other); got != (actorRef{"acme-u-jane-doe", "kc-eng"}) || strings.Contains(gotCookie, extraCookie) ||
		!strings.Contains(gotCookie, "quark_pref=s") {
		t.Errorf("switched request went to %v with cookies %q", got, gotCookie)
	}
	if get("quark8s_admins", other); got != (actorRef{"acme-u-jane-doe", "workspace"}) {
		t.Errorf("unswitched request went to %v", got)
	}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"non-admin":    get("quark8s_users", sw),
		"unknown name": get("quark8s_admins", &http.Cookie{Name: extraCookie, Value: "nope"}),
	} {
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != settingsPath || !cleared(w) || got != (actorRef{}) {
			t.Errorf("%s: %d %v proxied to %v", name, w.Code, w.Header(), got)
		}
	}
	if w := post(email, "/quark8s/workspaces/open", "quark8s_admins", url.Values{"name": {""}}); w.Code != http.StatusSeeOther || !cleared(w) {
		t.Errorf("back to main: %d %v", w.Code, w.Header())
	}
	if w := post(email, "/quark8s/workspaces/open", "quark8s_users", url.Values{"name": {"kc-eng"}}); w.Code != http.StatusForbidden {
		t.Errorf("non-admin open: %d", w.Code)
	}
}

func (m *memRegistry) FinishUpdate(_ context.Context, user, name, ui string, _ bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, records := range []map[string]*workspace{m.ws, m.extras} {
		for _, ws := range records {
			if ws.User == user && ws.Name == name && ws.Status == statusUpdating {
				ws.Orchestrator, ws.Status, ws.Detail = ui, statusReady, ""
				return nil
			}
		}
	}
	return errors.New("not updating")
}
