package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var idleNow = time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

type fakeIdleActors struct {
	mu        sync.Mutex
	state     ateapi.ActorState
	act       quarkActivity
	probeErr  error
	resumeErr error
	sigterm   time.Time // GET /eviction; not recorded in calls (every RUNNING check makes it)
	calls     []string
}

func (f *fakeIdleActors) rec(c string) {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
}
func (f *fakeIdleActors) ActorState(context.Context, actorRef) (ateapi.ActorState, error) {
	return f.state, nil
}
func (f *fakeIdleActors) Suspend(context.Context, actorRef) error { f.rec("suspend"); return nil }
func (f *fakeIdleActors) Resume(context.Context, actorRef) error  { f.rec("resume"); return f.resumeErr }
func (f *fakeIdleActors) Eviction(context.Context, actorRef) (time.Time, error) {
	return f.sigterm, nil
}
func (f *fakeIdleActors) Activity(context.Context, actorRef) (quarkActivity, error) {
	f.rec("probe")
	return f.act, f.probeErr
}

type fakeIdleStore struct {
	mu     sync.Mutex
	leased bool
	ws     []idleWorkspace
	bed    map[actorRef]bedrockActivity
	calls  []string
	wake   time.Time // last MarkSuspended wake
}

func (f *fakeIdleStore) rec(c string) {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
}
func (f *fakeIdleStore) Lease(context.Context, string, time.Time) (bool, error) { return f.leased, nil }
func (f *fakeIdleStore) Workspaces(context.Context) ([]idleWorkspace, error)    { return f.ws, nil }
func (f *fakeIdleStore) Bedrock(context.Context, []actorRef) (map[actorRef]bedrockActivity, error) {
	return f.bed, nil
}
func (f *fakeIdleStore) MarkAwake(context.Context, idleWorkspace, time.Time) error {
	f.rec("awake")
	return nil
}
func (f *fakeIdleStore) MarkAsleep(context.Context, idleWorkspace) error { f.rec("asleep"); return nil }
func (f *fakeIdleStore) MarkSuspended(_ context.Context, _ idleWorkspace, _, wake time.Time) error {
	f.rec("suspended")
	f.wake = wake
	return nil
}
func (f *fakeIdleStore) ClearWake(context.Context, idleWorkspace) error {
	f.rec("clear-wake")
	return nil
}
func (f *fakeIdleStore) Release(context.Context, string) error { f.rec("release"); return nil }
func (f *fakeIdleStore) MarkEvicted(_ context.Context, _ idleWorkspace, _, wake time.Time) error {
	f.rec("evicted")
	f.wake = wake
	return nil
}
func (f *fakeIdleStore) SeedSSOSeen(_ context.Context, _ string, _ time.Time) error {
	f.rec("seed-sso")
	return nil
}

func (f *fakeIdleStore) Purge(context.Context, time.Time) error { return nil }

func idleSetup(w idleWorkspace, state ateapi.ActorState, act quarkActivity, bed *bedrockActivity) (*idleController, *fakeIdleActors, *fakeIdleStore, *[]requestLog) {
	if w.User == "" {
		w.User, w.Email, w.Ref, w.Status = "jane", "jane@example.org", actorRef{"acme-u-jane", "workspace"}, statusReady
	}
	st := &fakeIdleStore{leased: true, ws: []idleWorkspace{w}, bed: map[actorRef]bedrockActivity{}}
	if bed != nil {
		st.bed[w.Ref] = *bed
	}
	ac := &fakeIdleActors{state: state, act: act}
	var logs []requestLog
	var mu sync.Mutex
	c := &idleController{cfg: idleConfig{def: 30 * time.Minute, max: 4 * time.Hour, every: time.Minute}, store: st, actors: ac,
		holder: "gw-1", now: func() time.Time { return idleNow },
		log: func(e requestLog) { mu.Lock(); logs = append(logs, e); mu.Unlock() }}
	return c, ac, st, &logs
}

func ago(d time.Duration) time.Time { return idleNow.Add(-d) }

func TestIdleDecisions(t *testing.T) {
	running := ateapi.ActorState_ACTOR_STATE_RUNNING
	quiet := quarkActivity{LastActivity: ago(45 * time.Minute).Unix()}
	cases := []struct {
		name    string
		w       idleWorkspace
		act     quarkActivity
		bed     *bedrockActivity
		probe   error
		actors  []string // calls on the actors
		store   []string // writes to the store
		wantLog string   // substring of the logged detail; "" = no log
	}{
		{name: "first sight starts the clock", w: idleWorkspace{}, act: quiet,
			store: []string{"awake"}},
		{name: "quiet past the timeout", w: idleWorkspace{AwakeSince: ago(2 * time.Hour)}, act: quiet,
			actors: []string{"probe", "suspend"}, store: []string{"suspended"}, wantLog: "quiet 45m0s"},
		{name: "resumed recently: awake clock wins, no probe", w: idleWorkspace{AwakeSince: ago(10 * time.Minute)}, act: quiet},
		{name: "recent Quark event", w: idleWorkspace{AwakeSince: ago(2 * time.Hour)}, act: quarkActivity{LastActivity: ago(5 * time.Minute).Unix()},
			actors: []string{"probe"}},
		{name: "bedrock in flight", w: idleWorkspace{AwakeSince: ago(2 * time.Hour)}, act: quiet,
			bed: &bedrockActivity{InFlight: 1, Last: ago(40 * time.Minute)}},
		{name: "bedrock recent", w: idleWorkspace{AwakeSince: ago(2 * time.Hour)}, act: quiet,
			bed: &bedrockActivity{Last: ago(10 * time.Minute)}},
		{name: "stale in_flight (crashed proxy pod)", w: idleWorkspace{AwakeSince: ago(3 * time.Hour)}, act: quiet,
			bed: &bedrockActivity{InFlight: 1, Last: ago(2 * time.Hour)}, actors: []string{"probe", "suspend"}, store: []string{"suspended"}, wantLog: "quiet"},
		{name: "busy run with no events for a while (long build)", w: idleWorkspace{AwakeSince: ago(5 * time.Hour)},
			act: quarkActivity{Busy: true, LastActivity: ago(2 * time.Hour).Unix()}, actors: []string{"probe"}},
		{name: "busy run stuck", w: idleWorkspace{AwakeSince: ago(10 * time.Hour)},
			act: quarkActivity{Busy: true, LastActivity: ago(7 * time.Hour).Unix()}, actors: []string{"probe", "suspend"}, store: []string{"suspended"}, wantLog: "quiet 7h"},
		{name: "waiting on the user counts as idle", w: idleWorkspace{AwakeSince: ago(2 * time.Hour)},
			act: quarkActivity{Waiting: true, LastActivity: ago(45 * time.Minute).Unix()}, actors: []string{"probe", "suspend"}, store: []string{"suspended"}, wantLog: "waiting for input"},
		{name: "probe fails (older image): never suspend", w: idleWorkspace{AwakeSince: ago(2 * time.Hour)}, probe: errors.New("HTTP 404"),
			actors: []string{"probe"}},
		{name: "user's longer timeout", w: idleWorkspace{AwakeSince: ago(2 * time.Hour), Timeout: 4 * time.Hour}, act: quiet},
		{name: "user's timeout above the ceiling is capped", w: idleWorkspace{AwakeSince: ago(5 * time.Hour), Timeout: 12 * time.Hour},
			act: quarkActivity{LastActivity: ago(4*time.Hour + time.Minute).Unix()}, actors: []string{"probe", "suspend"}, store: []string{"suspended"}, wantLog: "quiet 4h1m"},
		{name: "scheduled task due soon", w: idleWorkspace{AwakeSince: ago(2 * time.Hour)},
			act: quarkActivity{LastActivity: quiet.LastActivity, NextScheduled: idleNow.Add(3 * time.Minute).Unix()}, actors: []string{"probe"}},
		{name: "scheduled task later: suspend and wake", w: idleWorkspace{AwakeSince: ago(2 * time.Hour)},
			act:    quarkActivity{LastActivity: quiet.LastActivity, NextScheduled: idleNow.Add(time.Hour).Unix()},
			actors: []string{"probe", "suspend"}, store: []string{"suspended"}, wantLog: "wakes 2026-11-21T13:00:00Z"},
		{name: "not ready: hands off", w: idleWorkspace{User: "jane", Ref: actorRef{"acme-u-jane", "workspace"}, Status: statusUpdating, AwakeSince: ago(2 * time.Hour)}, act: quiet},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, ac, st, logs := idleSetup(tc.w, running, tc.act, tc.bed)
			ac.probeErr = tc.probe
			c.tick(context.Background())
			if !slices.Equal(ac.calls, tc.actors) || !slices.Equal(st.calls, tc.store) {
				t.Fatalf("actors %v store %v, want %v %v", ac.calls, st.calls, tc.actors, tc.store)
			}
			switch {
			case tc.wantLog == "" && len(*logs) != 0:
				t.Fatalf("logged %+v", *logs)
			case tc.wantLog != "" && (len(*logs) != 1 || (*logs)[0].Action != "idle-suspend" || !strings.Contains((*logs)[0].Detail, tc.wantLog)):
				t.Fatalf("log %+v, want detail with %q", *logs, tc.wantLog)
			}
		})
	}
}

func TestEviction(t *testing.T) {
	running := ateapi.ActorState_ACTOR_STATE_RUNNING
	quiet := quarkActivity{LastActivity: ago(45 * time.Minute).Unix()}
	cases := []struct {
		name      string
		w         idleWorkspace
		sigterm   time.Time
		act       quarkActivity
		bed       *bedrockActivity
		resumeErr error
		idleOff   bool
		actors    []string
		store     []string
		wake      time.Time // MarkEvicted's wake
		wantLog   string    // substring of the evict-suspend detail; "" = no log
	}{
		{name: "no SIGTERM: idle checks as usual", w: idleWorkspace{AwakeSince: ago(10 * time.Minute)}, act: quiet},
		{name: "SIGTERM, quiet: suspend, stay suspended", w: idleWorkspace{AwakeSince: ago(10 * time.Minute)}, sigterm: ago(time.Minute), act: quiet,
			actors: []string{"probe", "suspend"}, store: []string{"evicted"}, wantLog: "SIGTERM 1m0s ago"},
		{name: "before first sight of the clock", sigterm: ago(time.Minute), act: quiet,
			actors: []string{"probe", "suspend"}, store: []string{"evicted"}, wantLog: "SIGTERM"},
		{name: "already handled (memory snapshot kept the record)", w: idleWorkspace{AwakeSince: ago(10 * time.Minute), Evicted: ago(time.Hour)},
			sigterm: ago(time.Hour + time.Minute), act: quiet},
		{name: "a later SIGTERM is new", w: idleWorkspace{AwakeSince: ago(10 * time.Minute), Evicted: ago(time.Hour)},
			sigterm: ago(time.Minute), act: quiet, actors: []string{"probe", "suspend"}, store: []string{"evicted"}, wantLog: "SIGTERM"},
		{name: "Quark run in progress: suspend and resume", w: idleWorkspace{AwakeSince: ago(time.Hour)}, sigterm: ago(time.Minute),
			act: quarkActivity{Busy: true, LastActivity: ago(time.Minute).Unix()}, actors: []string{"probe", "suspend", "resume"}, store: []string{"evicted"},
			wantLog: "was working: resuming"},
		{name: "pool full: resume later through the wake path", w: idleWorkspace{AwakeSince: ago(time.Hour)}, sigterm: ago(time.Minute),
			act: quarkActivity{Busy: true, LastActivity: ago(time.Minute).Unix()}, resumeErr: status.Error(codes.ResourceExhausted, "no worker"),
			actors: []string{"probe", "suspend", "resume"}, store: []string{"evicted"}, wake: idleNow, wantLog: "retrying"},
		{name: "Bedrock stream: wait", w: idleWorkspace{AwakeSince: ago(time.Hour)}, sigterm: ago(3 * time.Minute), act: quiet,
			bed: &bedrockActivity{InFlight: 1, Last: ago(time.Minute)}},
		{name: "Bedrock stream past the wait: suspend and resume", w: idleWorkspace{AwakeSince: ago(time.Hour)}, sigterm: ago(evictBedrockWait),
			act: quiet, bed: &bedrockActivity{InFlight: 1, Last: ago(time.Minute)}, actors: []string{"probe", "suspend", "resume"},
			store: []string{"evicted"}, wantLog: "resuming"},
		{name: "scheduled task: wake for it", w: idleWorkspace{AwakeSince: ago(time.Hour)}, sigterm: ago(time.Minute),
			act: quarkActivity{NextScheduled: idleNow.Add(3 * time.Minute).Unix()}, actors: []string{"probe", "suspend"}, store: []string{"evicted"},
			wake: idleNow.Add(3 * time.Minute), wantLog: "wakes 2026-11-21T12:03:00Z"},
		{name: "idle suspend off: evictions still handled", idleOff: true, w: idleWorkspace{AwakeSince: ago(10 * time.Minute)},
			sigterm: ago(time.Minute), act: quiet, actors: []string{"probe", "suspend"}, store: []string{"evicted"}, wantLog: "SIGTERM"},
		{name: "idle suspend off: no idle checks", idleOff: true, w: idleWorkspace{AwakeSince: ago(2 * time.Hour)}, act: quiet},
		{name: "not ready: hands off", w: idleWorkspace{User: "jane", Ref: actorRef{"acme-u-jane", "workspace"}, Status: statusUpdating},
			sigterm: ago(time.Minute), act: quiet},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, ac, st, logs := idleSetup(tc.w, running, tc.act, tc.bed)
			ac.sigterm, ac.resumeErr = tc.sigterm, tc.resumeErr
			if tc.idleOff {
				c.cfg.def = 0
			}
			c.tick(context.Background())
			if !slices.Equal(ac.calls, tc.actors) || !slices.Equal(st.calls, tc.store) || !st.wake.Equal(tc.wake) {
				t.Fatalf("actors %v store %v wake %v, want %v %v %v", ac.calls, st.calls, st.wake, tc.actors, tc.store, tc.wake)
			}
			switch {
			case tc.wantLog == "" && len(*logs) != 0:
				t.Fatalf("logged %+v", *logs)
			case tc.wantLog != "" && (len(*logs) != 1 || (*logs)[0].Action != "evict-suspend" || !strings.Contains((*logs)[0].Detail, tc.wantLog)):
				t.Fatalf("log %+v, want detail with %q", *logs, tc.wantLog)
			}
		})
	}
}

func TestIdleReleasesLease(t *testing.T) {
	c, _, st, _ := idleSetup(idleWorkspace{}, ateapi.ActorState_ACTOR_STATE_SUSPENDED, quarkActivity{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.run(ctx)
	if !slices.Contains(st.calls, "release") {
		t.Fatalf("store %v", st.calls)
	}
}

func TestIdleScheduledWake(t *testing.T) {
	suspended := ateapi.ActorState_ACTOR_STATE_SUSPENDED
	t.Run("records the wake on suspend, not an overdue one", func(t *testing.T) {
		for _, next := range []time.Time{idleNow.Add(time.Hour), ago(time.Minute)} {
			c, _, st, _ := idleSetup(idleWorkspace{}, ateapi.ActorState_ACTOR_STATE_RUNNING,
				quarkActivity{LastActivity: ago(time.Hour).Unix(), NextScheduled: next.Unix()}, nil)
			st.ws[0].AwakeSince = ago(2 * time.Hour)
			c.tick(context.Background())
			if want := next; (next.Before(idleNow) && !st.wake.IsZero()) || (next.After(idleNow) && !st.wake.Equal(want)) {
				t.Fatalf("next %v: wake %v", next, st.wake)
			}
		}
	})
	t.Run("wakes shortly before", func(t *testing.T) {
		c, ac, st, logs := idleSetup(idleWorkspace{}, suspended, quarkActivity{}, nil)
		st.ws[0].WakeAt = idleNow.Add(time.Minute)
		c.tick(context.Background())
		if !slices.Equal(ac.calls, []string{"resume"}) || !slices.Equal(st.calls, []string{"clear-wake"}) || len(*logs) != 1 || (*logs)[0].Action != "scheduled-wake" {
			t.Fatalf("actors %v store %v logs %+v", ac.calls, st.calls, *logs)
		}
	})
	t.Run("not yet", func(t *testing.T) {
		c, ac, st, _ := idleSetup(idleWorkspace{}, suspended, quarkActivity{}, nil)
		st.ws[0].WakeAt = idleNow.Add(10 * time.Minute)
		c.tick(context.Background())
		if len(ac.calls)+len(st.calls) != 0 {
			t.Fatalf("actors %v store %v", ac.calls, st.calls)
		}
	})
	t.Run("pool full: retry, then give up", func(t *testing.T) {
		c, ac, st, logs := idleSetup(idleWorkspace{}, suspended, quarkActivity{}, nil)
		ac.resumeErr = status.Error(codes.ResourceExhausted, "no worker")
		st.ws[0].WakeAt = ago(10 * time.Minute)
		c.tick(context.Background())
		if len(st.calls) != 0 || len(*logs) != 0 {
			t.Fatalf("gave up early: store %v logs %+v", st.calls, *logs)
		}
		st.ws[0].WakeAt = ago(2 * time.Hour)
		c.tick(context.Background())
		if !slices.Equal(st.calls, []string{"clear-wake"}) || len(*logs) != 1 || (*logs)[0].Result != "failed" {
			t.Fatalf("store %v logs %+v", st.calls, *logs)
		}
	})
	t.Run("suspended by someone else clears the clock", func(t *testing.T) {
		c, ac, st, _ := idleSetup(idleWorkspace{}, suspended, quarkActivity{}, nil)
		st.ws[0].AwakeSince = ago(time.Hour)
		c.tick(context.Background())
		if len(ac.calls) != 0 || !slices.Equal(st.calls, []string{"asleep"}) {
			t.Fatalf("actors %v store %v", ac.calls, st.calls)
		}
	})
}

func TestIdleNeedsLease(t *testing.T) {
	c, ac, st, _ := idleSetup(idleWorkspace{}, ateapi.ActorState_ACTOR_STATE_RUNNING, quarkActivity{}, nil)
	st.leased = false
	st.ws[0].AwakeSince = ago(2 * time.Hour)
	c.tick(context.Background())
	if len(ac.calls)+len(st.calls) != 0 {
		t.Fatalf("acted without the lease: %v %v", ac.calls, st.calls)
	}
}

func TestIdleConfig(t *testing.T) {
	c := idleConfig{def: 30 * time.Minute, max: time.Hour}
	for _, tc := range []struct{ user, want time.Duration }{{0, 30 * time.Minute}, {15 * time.Minute, 15 * time.Minute}, {4 * time.Hour, time.Hour}} {
		if got := c.timeout(tc.user); got != tc.want {
			t.Errorf("timeout(%v) = %v, want %v", tc.user, got, tc.want)
		}
	}
	if got := c.choices(); !slices.Equal(got, []time.Duration{15 * time.Minute, 30 * time.Minute, time.Hour}) {
		t.Errorf("choices %v", got)
	}
	if (idleConfig{}).timeout(time.Hour) != 0 {
		t.Error("off still has a timeout")
	}
	if fmtIdle(90*time.Minute) != "90 min" || fmtIdle(2*time.Hour) != "2 h" {
		t.Error("fmtIdle")
	}
	t.Setenv("IDLE_TIMEOUT", "0")
	if c, err := idleFromEnv(); err != nil || c.def != 0 {
		t.Errorf("IDLE_TIMEOUT=0: %+v %v", c, err)
	}
	t.Setenv("IDLE_TIMEOUT", "8h")
	if _, err := idleFromEnv(); err == nil {
		t.Error("IDLE_TIMEOUT above IDLE_TIMEOUT_MAX accepted")
	}
}

func idleForm(g http.Handler, email, v string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/quark8s/idle", strings.NewReader(url.Values{"timeout": {v}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Host, r.Header["Origin"] = "t4.example", []string{"https://t4.example"}
	r.Header.Set("X-Forwarded-Email", email)
	r.AddCookie(&http.Cookie{Name: noticeCookie, Value: noticeVersion})
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestIdleSettings(t *testing.T) {
	const email = "jane.doe@example.org"
	reg := newMemRegistry(map[string]string{email: "jane-doe"})
	g := newGateway("X-Forwarded-Email", reg, &fakeProv{}, 8080, &routerDialer{})
	if w := onboardReq(g, http.MethodGet, "/quark8s/settings", email, ""); strings.Contains(w.Body.String(), `id="idle"`) {
		t.Fatal("idle section shown while idle suspend is off")
	}
	if w := idleForm(g, email, "60"); w.Code != http.StatusForbidden { // unrouted POSTs are refused, like /quark8s/bob without keys
		t.Fatalf("POST with idle off: %d", w.Code)
	}
	g.idle = &idleConfig{def: 30 * time.Minute, max: 2 * time.Hour, every: time.Minute}
	w := onboardReq(g, http.MethodGet, "/quark8s/settings", email, "")
	if b := w.Body.String(); !strings.Contains(b, `id="idle"`) || !strings.Contains(b, `<option value="" selected>Default (30 min)</option>`) || strings.Contains(b, `value="240"`) {
		t.Fatalf("settings: %s", b)
	}
	if w := idleForm(g, email, "240"); !strings.Contains(w.Body.String(), "Pick one of the listed times") || reg.ws[email].IdleTimeout != 0 {
		t.Fatalf("above the ceiling accepted: %s", w.Body)
	}
	if w := idleForm(g, email, "60"); !strings.Contains(w.Body.String(), "pauses after 1 h") || reg.ws[email].IdleTimeout != time.Hour ||
		!strings.Contains(w.Body.String(), `<option value="60" selected>1 h</option>`) {
		t.Fatalf("save: %s", w.Body)
	}
	if w := idleForm(g, email, ""); !strings.Contains(w.Body.String(), "pauses after 30 min") || reg.ws[email].IdleTimeout != 0 {
		t.Fatalf("back to default: %s", w.Body)
	}
}

func TestProvisionerEviction(t *testing.T) {
	var code int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/eviction" || r.Host != "workspace.acme-u-jane:8081" {
			t.Errorf("request %s %s", r.Host, r.URL.Path)
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	p := &ateProvisioner{pairPort: 8081, pair: &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u)}}}
	ref := actorRef{"acme-u-jane", "workspace"}
	for _, tc := range []struct {
		code    int
		body    string
		want    time.Time
		wantErr bool
	}{
		{200, `{"sigterm": 1795298969}`, time.Unix(1795298969, 0), false},
		{200, `{"sigterm": 0}`, time.Time{}, false},
		{404, "", time.Time{}, false}, // image without the endpoint
		{500, "", time.Time{}, true},
		{200, `{"sigterm": "x"}`, time.Time{}, true},
	} {
		code, body = tc.code, tc.body
		got, err := p.Eviction(context.Background(), ref)
		if !got.Equal(tc.want) || (err != nil) != tc.wantErr {
			t.Errorf("HTTP %d %s: %v %v", tc.code, tc.body, got, err)
		}
	}
}
