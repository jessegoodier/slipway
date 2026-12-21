package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// fakeWaker: Resume blocks until release is closed (if set), then makes the actor RUNNING unless resumeErr.
type fakeWaker struct {
	mu        sync.Mutex
	state     ateapi.ActorState
	stateErr  error
	resumeErr error
	release   chan struct{}
	states    int
	resumes   int
	done      chan struct{} // gets a value after every Resume
}

func newFakeWaker(st ateapi.ActorState) *fakeWaker {
	return &fakeWaker{state: st, done: make(chan struct{}, 8)}
}

func (f *fakeWaker) ActorState(context.Context, actorRef) (ateapi.ActorState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states++
	return f.state, f.stateErr
}

func (f *fakeWaker) Resume(context.Context, actorRef) error {
	f.mu.Lock()
	f.resumes++
	rel := f.release
	f.mu.Unlock()
	if rel != nil {
		<-rel
	}
	f.mu.Lock()
	if f.resumeErr == nil {
		f.state = ateapi.ActorState_ACTOR_STATE_RUNNING
	}
	err := f.resumeErr
	f.mu.Unlock()
	f.done <- struct{}{}
	return err
}

func (f *fakeWaker) counts() (states, resumes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.states, f.resumes
}

var testRef = actorRef{atespace: "acme-u-jesse", name: "workspace"}

func wakingGateway(w actorWaker) *gateway {
	g := newGateway("X-Forwarded-Email", newMemRegistry(nil), &fakeProv{}, 8080, nil)
	g.waker = w
	return g
}

func TestAwakeRunningIsCached(t *testing.T) {
	f := newFakeWaker(ateapi.ActorState_ACTOR_STATE_RUNNING)
	g := wakingGateway(f)
	for range 3 {
		if ok, _ := g.awake(context.Background(), testRef); !ok {
			t.Fatal("running actor should be proxied")
		}
	}
	if states, resumes := f.counts(); states != 1 || resumes != 0 {
		t.Fatalf("want 1 state check and no resume, got %d and %d", states, resumes)
	}
}

// waitWakeSettled waits until the async resume goroutine has recorded its result in g.wakes or g.running.
// fakeWaker.done fires inside Resume before g.resume acquires g.mu to store the outcome.
func waitWakeSettled(t *testing.T, g *gateway, ref actorRef) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		g.mu.Lock()
		w, waking := g.wakes[ref]
		_, running := g.running[ref]
		g.mu.Unlock()
		if running || (waking && !w.ended.IsZero()) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for resume of %v to settle", ref)
}

func TestAwakeSuspendedResumesOnceThenProxies(t *testing.T) {
	f := newFakeWaker(ateapi.ActorState_ACTOR_STATE_SUSPENDED)
	f.release = make(chan struct{})
	g := wakingGateway(f)
	for range 3 { // a page reload and Quark's fetches while the resume runs
		if ok, w := g.awake(context.Background(), testRef); ok || w.started.IsZero() || w.err != nil {
			t.Fatalf("suspended actor: want a wake in progress, got ok=%v %+v", ok, w)
		}
	}
	close(f.release)
	<-f.done
	waitWakeSettled(t, g, testRef)
	if ok, _ := g.awake(context.Background(), testRef); !ok {
		t.Fatal("after the resume the actor should be proxied")
	}
	if _, resumes := f.counts(); resumes != 1 {
		t.Fatalf("want exactly one resume, got %d", resumes)
	}
}

func TestAwakeFailedResumeShowsErrorAndBacksOff(t *testing.T) {
	f := newFakeWaker(ateapi.ActorState_ACTOR_STATE_SUSPENDED)
	f.resumeErr = errors.New("rpc error: code = ResourceExhausted desc = no worker has room")
	g := wakingGateway(f)
	g.awake(context.Background(), testRef)
	<-f.done
	waitWakeSettled(t, g, testRef)
	ok, w := g.awake(context.Background(), testRef)
	if ok || w.err == nil || !strings.Contains(shortErr(w.err), "no worker has room") {
		t.Fatalf("want the failure shown, got ok=%v %+v", ok, w)
	}
	if _, resumes := f.counts(); resumes != 1 {
		t.Fatalf("within the backoff: want 1 resume, got %d", resumes)
	}
	// Once the backoff has passed, the next request tries again.
	g.mu.Lock()
	w = g.wakes[testRef]
	w.ended = time.Now().Add(-wakeBackoff)
	g.wakes[testRef] = w
	g.mu.Unlock()
	g.awake(context.Background(), testRef)
	<-f.done
	waitWakeSettled(t, g, testRef)
	if _, resumes := f.counts(); resumes != 2 {
		t.Fatalf("after the backoff: want 2 resumes, got %d", resumes)
	}
}

func TestAwakeFallsBackToProxying(t *testing.T) {
	for name, f := range map[string]*fakeWaker{
		"state check fails": {stateErr: errors.New("ate api down")},
		"crashed":           {state: ateapi.ActorState_ACTOR_STATE_CRASHED}, // the dialer reverts it
	} {
		if ok, _ := wakingGateway(f).awake(context.Background(), testRef); !ok {
			t.Errorf("%s: want proxied as before", name)
		}
		if _, resumes := f.counts(); resumes != 0 {
			t.Errorf("%s: want no resume, got %d", name, resumes)
		}
	}
	if ok, _ := wakingGateway(nil).awake(context.Background(), testRef); !ok {
		t.Error("no waker: want proxied")
	}
}

func TestNotReadyPageOrStatus(t *testing.T) {
	wk := wake{started: time.Now().Add(-12 * time.Second)}
	nav := httptest.NewRequest(http.MethodGet, "/", nil)
	nav.Header.Set("Sec-Fetch-Mode", "navigate")
	rec := httptest.NewRecorder()
	notReady(rec, nav, wk)
	body := rec.Body.String()
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != wakeRetry ||
		!strings.Contains(body, `http-equiv="refresh"`) || !strings.Contains(body, "Waking up your workspace") ||
		!strings.Contains(body, "started 12s ago") {
		t.Fatalf("navigation: got %d %q", rec.Code, body)
	}

	fetch := httptest.NewRequest(http.MethodGet, "/.well-known/quark/environment", nil)
	fetch.Header.Set("Sec-Fetch-Mode", "cors")
	rec = httptest.NewRecorder()
	notReady(rec, fetch, wake{started: time.Now(), err: errors.New("pool full")})
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != wakeRetry ||
		strings.Contains(rec.Body.String(), "<html") {
		t.Fatalf("fetch: want a plain 503, got %d %q", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	notReady(rec, nav, wake{started: time.Now(), err: errors.New("rpc error: code = Unavailable desc = pool full")})
	if b := rec.Body.String(); !strings.Contains(b, "Retrying") || !strings.Contains(b, "(pool full)") {
		t.Fatalf("failed wake: want the reason on the page, got %q", b)
	}
}

func TestWantsPage(t *testing.T) {
	cases := []struct {
		method, mode, accept string
		want                 bool
	}{
		{http.MethodGet, "navigate", "", true},
		{http.MethodGet, "cors", "text/html", false}, // fetch() from Quark's page
		{http.MethodGet, "websocket", "", false},
		{http.MethodGet, "", "text/html,application/xhtml+xml", true}, // browser without Sec-Fetch-*
		{http.MethodGet, "", "application/json", false},
		{http.MethodPost, "navigate", "text/html", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.method, "/", nil)
		if c.mode != "" {
			r.Header.Set("Sec-Fetch-Mode", c.mode)
		}
		if c.accept != "" {
			r.Header.Set("Accept", c.accept)
		}
		if got := wantsPage(r); got != c.want {
			t.Errorf("%s mode=%q accept=%q: got %v", c.method, c.mode, c.accept, got)
		}
	}
}

// A bare 504 from the router reaches a browser page load as the status page; Quark's fetches still see the 504.
func TestBareUpstream5xxBecomesStatusPage(t *testing.T) {
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusGatewayTimeout)
	})}
	fr := startFakeRouter(t, func(c net.Conn) { _ = srv.Serve(&oneConnListener{c: c, done: make(chan struct{})}) })
	g := newGateway("X-Forwarded-Email", newMemRegistry(map[string]string{"admin@example.com": "jesse"}), &fakeProv{}, 8080, fr.dialer)
	gw := httptest.NewServer(g)
	t.Cleanup(gw.Close)
	hdr := map[string]string{"X-Forwarded-Email": "admin@example.com", "Cookie": noticeCookie + "=" + noticeVersion}

	hdr["Sec-Fetch-Mode"] = "navigate"
	resp, body := get(t, gw.URL+"/draft/1", hdr)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "Your workspace is not answering") ||
		!strings.Contains(body, ">504<") || resp.Header.Get("Retry-After") != wakeRetry {
		t.Fatalf("navigation: got %d %q", resp.StatusCode, body)
	}

	hdr["Sec-Fetch-Mode"] = "cors"
	if resp, _ := get(t, gw.URL+"/api/x", hdr); resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("fetch: want the 504 passed through, got %d", resp.StatusCode)
	}
}
