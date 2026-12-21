package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestFirstVisitNotice(t *testing.T) {
	const email = "jane.doe@example.org"
	reg := newMemRegistry(map[string]string{email: "jane-doe"})
	g := newGateway("X-Forwarded-Email", reg, &fakeProv{}, 8080, &routerDialer{})
	req := func(method, path, cookie, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Host = "t4.example"
		r.Header.Set("X-Forwarded-Email", email)
		r.Header.Set("Origin", origin)
		if cookie != "" {
			r.Header.Set("Cookie", cookie)
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w
	}
	if w := req(http.MethodGet, "/quark8s/settings", "", ""); !strings.Contains(w.Body.String(), "I understand, continue") {
		t.Fatalf("no notice: %s", w.Body)
	}
	// A browser that never acknowledged is sent to the notice instead of Quark; a stale version counts as none.
	for _, c := range []string{"", "t4_notice=0"} {
		if w := req(http.MethodGet, "/", c, ""); w.Code != http.StatusSeeOther || w.Header().Get("Location") != settingsPath {
			t.Fatalf("%q: %d %s", c, w.Code, w.Header().Get("Location"))
		}
	}
	if w := req(http.MethodPost, "/quark8s/notice", "", "https://evil.example"); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin ack: %d", w.Code)
	}
	w := req(http.MethodPost, "/quark8s/notice", "", "https://t4.example")
	set := w.Result().Cookies()
	if w.Code != http.StatusSeeOther || len(set) != 1 || set[0].Name != noticeCookie || set[0].Value != noticeVersion ||
		!set[0].Secure || !set[0].HttpOnly || set[0].MaxAge < 300*24*3600 {
		t.Fatalf("ack: %d %+v", w.Code, set)
	}
	if len(reg.logs) != 1 || reg.logs[0].Action != "notice-ack" || reg.logs[0].User != "jane-doe" {
		t.Fatalf("logs %+v", reg.logs)
	}
	if w := req(http.MethodGet, "/quark8s/settings", noticeCookie+"="+noticeVersion, ""); !strings.Contains(w.Body.String(), "Your workspace") {
		t.Fatalf("after ack: %s", w.Body)
	}
}

// memAPIKeys stands in for <attr>_ct on USER# (apikeys.go).
type memAPIKeys struct {
	keys map[string]string
	err  error
}

func (m *memAPIKeys) SaveKey(_ context.Context, user, key string) error {
	if m.err == nil {
		m.keys[user] = key
	}
	return m.err
}

func (m *memAPIKeys) DeleteKey(_ context.Context, user string) error {
	if m.err == nil {
		delete(m.keys, user)
	}
	return m.err
}

func bobForm(g http.Handler, email, origin string, v url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/quark8s/bob", strings.NewReader(v.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Host = "t4.example"
	r.Header.Set("X-Forwarded-Email", email)
	r.Header.Set("Origin", origin)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestBobKeyForm(t *testing.T) {
	const email, origin = "jane.doe@example.org", "https://t4.example"
	const key = "bob_live_0123456789abcdef"
	reg := newMemRegistry(map[string]string{email: "jane-doe"})
	g := newGateway("X-Forwarded-Email", reg, &fakeProv{}, 8080, &routerDialer{})

	if w := onboardReq(g, http.MethodGet, "/quark8s/settings", email, ""); strings.Contains(w.Body.String(), "Bob API key") {
		t.Fatal("form shown without a key store")
	}
	if w := bobForm(g, email, origin, url.Values{"key": {key}}); w.Code != http.StatusForbidden {
		t.Fatalf("endpoint without a key store: %d", w.Code)
	}
	st := &memAPIKeys{keys: map[string]string{}}
	g.bob = st
	if w := onboardReq(g, http.MethodGet, "/quark8s/settings", email, ""); !strings.Contains(w.Body.String(), "Bob API key") {
		t.Fatalf("no form: %s", w.Body)
	}
	if w := bobForm(g, email, "https://evil.example", url.Values{"key": {key}}); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin: %d", w.Code)
	}
	for _, bad := range []string{"", "short", "has space inside the key", "line\r\nX-Injected: 1aaaaaaaaaaaaa", strings.Repeat("a", 513)} {
		if w := bobForm(g, email, origin, url.Values{"key": {bad}}); !strings.Contains(w.Body.String(), "look like a Bob API key") {
			t.Fatalf("%q accepted: %s", bad, w.Body)
		}
	}
	if len(st.keys) != 0 {
		t.Fatal("rejected forms stored a key")
	}
	w := bobForm(g, email, origin, url.Values{"key": {" " + key + "\n"}})
	if !strings.Contains(w.Body.String(), "Saved. bob") || !strings.Contains(w.Body.String(), "Remove key") || st.keys["jane-doe"] != key {
		t.Fatalf("save: %v %s", st.keys, w.Body)
	}
	if strings.Contains(w.Body.String(), key) {
		t.Fatal("key echoed back")
	}
	if w := bobForm(g, "nobody@example.org", origin, url.Values{"key": {key}}); !strings.Contains(w.Body.String(), "don't have a workspace") {
		t.Fatalf("no workspace: %s", w.Body)
	}
	if w := bobForm(g, email, origin, url.Values{"remove": {"1"}}); !strings.Contains(w.Body.String(), "Removed.") || len(st.keys) != 0 {
		t.Fatalf("remove: %v %s", st.keys, w.Body)
	}
	st.err = errors.New("kms down")
	if w := bobForm(g, email, origin, url.Values{"key": {key}}); !strings.Contains(w.Body.String(), "Saving failed") {
		t.Fatalf("failure: %s", w.Body)
	}
	for i, want := range []string{"saved", "removed", "failed"} {
		if e := reg.logs[i]; e.Action != "bob-key" || e.Result != want || strings.Contains(e.Detail, key) {
			t.Errorf("log %d = %+v", i, e)
		}
	}
}
