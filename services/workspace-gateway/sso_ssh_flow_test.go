package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

func TestSSOStaleSuspendPolicy(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

	t.Run("isSSOStale and shouldRecordSSOSeen boundaries", func(t *testing.T) {
		if isSSOStale(now.Add(-24*time.Hour), now, 24*time.Hour) {
			t.Fatal("exact 24h should not be stale")
		}
		if !isSSOStale(now.Add(-24*time.Hour-time.Second), now, 24*time.Hour) {
			t.Fatal("24h+1s should be stale")
		}
		if isSSOStale(time.Time{}, now, 24*time.Hour) {
			t.Fatal("zero sso_seen should not be stale (rollout seeds it first)")
		}
		if !shouldRecordSSOSeen(time.Time{}, now) {
			t.Fatal("zero lastSeen should trigger write")
		}
		if shouldRecordSSOSeen(now.Add(-30*time.Minute), now) {
			t.Fatal("30m old sso_seen should not rewrite")
		}
		if !shouldRecordSSOSeen(now.Add(-time.Hour), now) {
			t.Fatal("1h old sso_seen should rewrite")
		}
	})

	countCalls := func(calls []string, target string) int {
		n := 0
		for _, c := range calls {
			if c == target {
				n++
			}
		}
		return n
	}

	t.Run("stale RUNNING workspace force-suspends even if Quark is busy and saves no wake", func(t *testing.T) {
		w := idleWorkspace{
			AwakeSince: now.Add(-10 * time.Minute),
			SSOSeen:    now.Add(-25 * time.Hour),
		}
		act := quarkActivity{Busy: true, LastActivity: now.Unix(), NextScheduled: now.Add(time.Hour).Unix()}
		ctl, ac, st, _ := idleSetup(w, ateapi.ActorState_ACTOR_STATE_RUNNING, act, nil)
		ctl.cfg.ssoStaleAfter = 24 * time.Hour
		ctl.now = func() time.Time { return now }

		ctl.tick(context.Background())

		if got := countCalls(ac.calls, "suspend"); got != 1 {
			t.Fatalf("suspends = %d (calls=%v), want 1", got, ac.calls)
		}
		if !st.wake.IsZero() {
			t.Fatalf("expected no idle_wake_at for SSO-stale suspend, got %v", st.wake)
		}
	})

	t.Run("stale RUNNING workspace waits for active Bedrock stream within evictBedrockWait", func(t *testing.T) {
		w := idleWorkspace{
			AwakeSince: now.Add(-10 * time.Minute),
			SSOSeen:    now.Add(-24*time.Hour - 2*time.Minute), // stale for 2m (< 10m evictBedrockWait)
		}
		bed := &bedrockActivity{InFlight: 1, Last: now.Add(-10 * time.Second)}
		ctl, ac, _, _ := idleSetup(w, ateapi.ActorState_ACTOR_STATE_RUNNING, quarkActivity{Busy: true}, bed)
		ctl.cfg.ssoStaleAfter = 24 * time.Hour
		ctl.now = func() time.Time { return now }

		ctl.tick(context.Background())
		if got := countCalls(ac.calls, "suspend"); got != 0 {
			t.Fatalf("suspends = %d, want 0 while Bedrock stream is within evictBedrockWait", got)
		}

		// Once stale for > evictBedrockWait, force-suspend anyway.
		ctl.now = func() time.Time { return now.Add(evictBedrockWait) }
		ctl.tick(context.Background())
		if got := countCalls(ac.calls, "suspend"); got != 1 {
			t.Fatalf("suspends = %d, want 1 after evictBedrockWait", got)
		}
	})

	t.Run("stale SUSPENDED workspace skips scheduled wake", func(t *testing.T) {
		w := idleWorkspace{
			SSOSeen: now.Add(-25 * time.Hour),
			WakeAt:  now.Add(time.Minute), // due within wakeEarly
		}
		ctl, ac, _, _ := idleSetup(w, ateapi.ActorState_ACTOR_STATE_SUSPENDED, quarkActivity{}, nil)
		ctl.cfg.ssoStaleAfter = 24 * time.Hour
		ctl.now = func() time.Time { return now }

		ctl.tick(context.Background())
		if got := countCalls(ac.calls, "resume"); got != 0 {
			t.Fatalf("resumes = %d, want 0 while SSO stale", got)
		}
	})

	t.Run("rollout seeds missing sso_seen without suspending", func(t *testing.T) {
		w := idleWorkspace{AwakeSince: now.Add(-5 * time.Minute)}
		ctl, ac, st, _ := idleSetup(w, ateapi.ActorState_ACTOR_STATE_RUNNING, quarkActivity{}, nil)
		ctl.cfg.ssoStaleAfter = 24 * time.Hour
		ctl.now = func() time.Time { return now }

		ctl.tick(context.Background())
		if got := countCalls(ac.calls, "suspend"); got != 0 {
			t.Fatalf("suspends = %d, want 0 on rollout seed", got)
		}
		if countCalls(st.calls, "seed-sso") != 1 {
			t.Fatalf("expected seed-sso call, got %v", st.calls)
		}
	})
}

// --- In-memory sshKeyStore for gateway flow tests ---

type memSSHKeyStore struct {
	mu   sync.Mutex
	pre  map[string]sshKeyConfig
	user map[string]sshKeyConfig
}

func newMemSSHKeyStore() *memSSHKeyStore {
	return &memSSHKeyStore{pre: map[string]sshKeyConfig{}, user: map[string]sshKeyConfig{}}
}

func (m *memSSHKeyStore) LoadSSHKeys(_ context.Context, user string) (sshKeyConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.user[user], nil
}

func (m *memSSHKeyStore) SaveSSHKeys(_ context.Context, user string, manual []ValidatedSSHKey, githubPull, pending bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.user[user]
	c.ManualKeys = make([]string, len(manual))
	for i, k := range manual {
		c.ManualKeys[i] = k.Line
	}
	c.ManualFPs = keyFingerprints(manual)
	c.GitHubPull = githubPull
	c.Pending = pending
	m.user[user] = c
	return nil
}

func (m *memSSHKeyStore) MarkSSHSynced(_ context.Context, user string, githubFPs []string, total int, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.user[user]
	c.GitHubFPs = githubFPs
	c.TotalCount = total
	c.LastSync = at
	c.Pending = false
	m.user[user] = c
	return nil
}

func (m *memSSHKeyStore) LoadPreSSHKeys(_ context.Context, email string) (sshKeyConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pre[email], nil
}

func (m *memSSHKeyStore) SavePreSSHKeys(_ context.Context, email string, manual []ValidatedSSHKey, githubPull bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	lines := make([]string, len(manual))
	for i, k := range manual {
		lines[i] = k.Line
	}
	m.pre[email] = sshKeyConfig{ManualKeys: lines, ManualFPs: keyFingerprints(manual), GitHubPull: githubPull, Pending: true}
	return nil
}

func (m *memSSHKeyStore) ClearPreSSHKeys(_ context.Context, email string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.pre, email)
	return nil
}

func TestPreCreationSSHKeysInjectedOnProvision(t *testing.T) {
	reg := &memRegistry{limit: 5, ws: map[string]*workspace{}}
	prov := &fakeProv{provDone: make(chan struct{}, 1)}
	g := newGateway("X-Forwarded-Email", reg, prov, 8080, &routerDialer{})
	store := newMemSSHKeyStore()
	g.sshKeys, g.sshMode, g.sshPolicy = store, sshVPN, &memSSHPolicy{}

	edKey := genEd25519Line(t, "jane@laptop")

	// 1. Before workspace exists, the advanced settings page shows #ssh section.
	req := httptest.NewRequest(http.MethodGet, advancedPath, nil)
	req.Header.Set("X-Forwarded-Email", "jane@example.org")
	req.Header.Set("X-Forwarded-Groups", defaultAdminGroups)
	req.AddCookie(&http.Cookie{Name: noticeCookie, Value: noticeVersion})
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `id="ssh"`) {
		t.Fatalf("expected #ssh section before workspace creation, code=%d", rec.Code)
	}

	// 2. User saves manual SSH key + github_pull before creating workspace.
	form := url.Values{"keys": {edKey}, "github_pull": {"1"}}
	req = httptest.NewRequest(http.MethodPost, "/quark8s/ssh-keys", strings.NewReader(form.Encode()))
	req.Host = "quark8s.example"
	req.Header.Set("Origin", "https://quark8s.example")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Forwarded-Email", "jane@example.org")
	req.Header.Set("X-Forwarded-Groups", defaultAdminGroups)
	rec = httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "injected automatically") {
		t.Fatalf("pre-create ssh save failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. User creates workspace -> provision() migrates pre-creation keys and calls AuthorizedKeys.
	req = httptest.NewRequest(http.MethodPost, "/quark8s/create", strings.NewReader("orchestrator=quark"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Host = "quark8s.example"
	req.Header.Set("Origin", "https://quark8s.example")
	req.Header.Set("X-Forwarded-Email", "jane@example.org")
	req.Header.Set("X-Forwarded-Groups", defaultAdminGroups)
	rec = httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("create got %d, want 303", rec.Code)
	}
	select {
	case <-prov.provDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for provision")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		prov.mu.Lock()
		n := len(prov.authKeys)
		prov.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	prov.mu.Lock()
	defer prov.mu.Unlock()
	if len(prov.authKeys) != 1 || len(prov.authKeys[0]) != 1 || prov.authKeys[0][0] != edKey {
		t.Fatalf("expected pre-creation key injected during provision, got %v", prov.authKeys)
	}
}

func TestSSHKeysSuspendedQueuesAndReadyMergesGitHub(t *testing.T) {
	ws := &workspace{User: "jane", Ref: actorRef{"acme-u-jane", "workspace"}, Status: statusReady, GitHubLogin: "janedev"}
	reg := &memRegistry{limit: 5, ws: map[string]*workspace{"jane@example.org": ws}}
	prov := &fakeProv{}
	g := newGateway("X-Forwarded-Email", reg, prov, 8080, &routerDialer{})
	g.sshKeys, g.sshMode, g.sshPolicy = newMemSSHKeyStore(), sshVPN, &memSSHPolicy{}

	edManual := genEd25519Line(t, "manual@mac")
	edGH := genEd25519Line(t, "github:janedev#7")
	g.fetchGHKeys = func(_ context.Context, login string) ([]ValidatedSSHKey, error) {
		if login != "janedev" {
			t.Fatalf("unexpected github login %q", login)
		}
		return ValidateAuthorizedKeys(edGH)
	}

	running := false
	g.actorRunning = func(context.Context, actorRef) (bool, error) { return running, nil }

	postKeys := func() *httptest.ResponseRecorder {
		form := url.Values{"keys": {edManual}, "github_pull": {"1"}}
		req := httptest.NewRequest(http.MethodPost, "/quark8s/ssh-keys", strings.NewReader(form.Encode()))
		req.Host = "quark8s.example"
		req.Header.Set("Origin", "https://quark8s.example")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Forwarded-Email", "jane@example.org")
		req.Header.Set("X-Forwarded-Groups", defaultAdminGroups)
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, req)
		return rec
	}

	rec := postKeys()
	if !strings.Contains(rec.Body.String(), "paused") || len(prov.authKeys) != 0 {
		t.Fatalf("suspended save should queue without pushing; pushed=%v body=%s", prov.authKeys, rec.Body.String())
	}

	running = true
	rec = postKeys()
	if !strings.Contains(rec.Body.String(), "synced 2 SSH key") || len(prov.authKeys) != 1 || len(prov.authKeys[0]) != 2 {
		t.Fatalf("running save should push 2 merged keys; pushed=%v body=%s", prov.authKeys, rec.Body.String())
	}
}
