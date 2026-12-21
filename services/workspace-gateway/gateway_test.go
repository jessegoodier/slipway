package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// upstream is what the fake router hands tunnels to: a plain HTTP server standing in for `quarkd serve`.
func startStack(t *testing.T, upstream http.Handler) *httptest.Server {
	t.Helper()
	srv := &http.Server{Handler: upstream}
	fr := startFakeRouter(t, func(c net.Conn) {
		ln := &oneConnListener{c: c, done: make(chan struct{})}
		_ = srv.Serve(ln)
	})
	reg := newMemRegistry(map[string]string{"admin@example.com": "jesse"})
	g := newGateway("X-Forwarded-Email", reg, &fakeProv{}, 8080, fr.dialer)
	gw := httptest.NewServer(g)
	t.Cleanup(gw.Close)
	return gw
}

type oneConnListener struct {
	c    net.Conn
	done chan struct{}
	used bool
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	if !l.used {
		l.used = true
		return l.c, nil
	}
	<-l.done
	return nil, io.EOF
}
func (l *oneConnListener) Close() error   { return nil }
func (l *oneConnListener) Addr() net.Addr { return l.c.LocalAddr() }

func get(t *testing.T, url string, h map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(b)
}

func TestHeaderTrustAndMapping(t *testing.T) {
	var seen http.Header
	var seenHost string
	gw := startStack(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, seenHost = r.Header.Clone(), r.Host
		_, _ = io.WriteString(w, "quark page")
	}))

	if resp, _ := get(t, gw.URL+"/", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no identity: %d", resp.StatusCode)
	}
	// Only the configured header is trusted; a client-supplied alternative must not authenticate.
	if resp, _ := get(t, gw.URL+"/", map[string]string{"X-Auth-Request-Email": "admin@example.com"}); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("other header: %d", resp.StatusCode)
	}
	// No workspace yet: redirected (and followed) to the onboarding page.
	resp, body := get(t, gw.URL+"/some/path", map[string]string{"X-Forwarded-Email": "mallory@example.com",
		"Cookie": noticeCookie + "=" + noticeVersion})
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "mallory@example.com") || !strings.Contains(body, "Create my workspace") {
		t.Errorf("unknown email: %d %q", resp.StatusCode, body)
	}
	resp, body = get(t, gw.URL+"/", map[string]string{
		"X-Forwarded-Email": "Admin@Example.com",
		"ate-target-actor":  "acme-u-other/workspace",
		"Cookie":            "_oauth2_proxy=sso; quark_pref=keep; _oauth2_proxy_csrf=x; " + noticeCookie + "=" + noticeVersion,
	})
	if resp.StatusCode != http.StatusOK || body != "quark page" {
		t.Fatalf("mapped user: %d %q", resp.StatusCode, body)
	}
	if seenHost != strings.TrimPrefix(gw.URL, "http://") {
		t.Errorf("Host upstream = %q, want the client's", seenHost)
	}
	if seen.Get("ate-target-actor") != "" {
		t.Errorf("client ate-target-actor forwarded")
	}
	if c := seen.Get("Cookie"); c != "quark_pref=keep" {
		t.Errorf("Cookie upstream = %q", c)
	}
	if resp, _ := get(t, gw.URL+"/quark8s/healthz", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("healthz: %d", resp.StatusCode)
	}
}

func TestWebSocketUpgrade(t *testing.T) {
	gw := startStack(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" {
			http.Error(w, "want upgrade", 400)
			return
		}
		c, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_, _ = io.Copy(c, brw) // echo frames
		_ = c.Close()
	}))

	c, err := net.Dial("tcp", strings.TrimPrefix(gw.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = io.WriteString(c, "GET /ws HTTP/1.1\r\nHost: agents.example\r\nX-Forwarded-Email: admin@example.com\r\n"+
		"Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", resp, err)
	}
	_, _ = io.WriteString(c, "frame")
	buf := make([]byte, 5)
	if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "frame" {
		t.Fatalf("echo = %q %v", buf, err)
	}
}

func TestUpdatingWorkspace(t *testing.T) {
	proxied := 0
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied++
		_, _ = io.WriteString(w, "quark page")
	})}
	fr := startFakeRouter(t, func(c net.Conn) { _ = srv.Serve(&oneConnListener{c: c, done: make(chan struct{})}) })
	reg := newMemRegistry(map[string]string{"admin@example.com": "jesse"})
	g := newGateway("X-Forwarded-Email", reg, &fakeProv{}, 8080, fr.dialer)
	sso := httptest.NewServer(g)
	t.Cleanup(sso.Close)
	hdr := map[string]string{"X-Forwarded-Email": "admin@example.com", "Cookie": noticeCookie + "=" + noticeVersion}

	_ = reg.SetStatus(t.Context(), "jesse", statusUpdating, "Saving a snapshot")
	resp, body := get(t, sso.URL+"/", hdr)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" ||
		!strings.Contains(body, "Saving a snapshot") || !strings.Contains(body, `http-equiv="refresh"`) {
		t.Errorf("sso while updating: %d %q", resp.StatusCode, body)
	}
	if _, body := get(t, sso.URL+settingsPath, hdr); !strings.Contains(body, "Updating</span>") || !strings.Contains(body, "Saving a snapshot. Your files") {
		t.Errorf("onboard page while updating: %q", body)
	}
	if proxied != 0 {
		t.Fatalf("proxied %d requests to an updating workspace", proxied)
	}
	// Updating is never cached: the workspace is served again as soon as the flag clears.
	_ = reg.SetStatus(t.Context(), "jesse", statusReady, "")
	if resp, body := get(t, sso.URL+"/", hdr); resp.StatusCode != http.StatusOK || body != "quark page" {
		t.Errorf("after the update: %d %q", resp.StatusCode, body)
	}
}

func TestLegacyRedirects(t *testing.T) {
	g := newGateway("X-Forwarded-Email", newMemRegistry(nil), &fakeProv{}, 8080, nil)
	for from, to := range map[string]string{
		"/quark8s":          dashboardPath,
		"/quark8s/":         dashboardPath,
		"/_gateway/x":       settingsPath,
		"/admin":            adminPath,
		"/admin/stats.json": adminPath + "/stats.json",
		"/github/connect":   githubPath,
	} {
		if w := onboardReq(g, http.MethodGet, from, "a@example.org", ""); w.Code != http.StatusMovedPermanently || w.Header().Get("Location") != to {
			t.Errorf("%s: %d -> %q, want %q", from, w.Code, w.Header().Get("Location"), to)
		}
	}
	for _, unchanged := range []string{"/admin/other", "/github/callback", "/settings", "/pair", "/quark8ss/settings"} {
		if legacyRedirect(unchanged) != "" {
			t.Errorf("redirected %q, which did not move", unchanged)
		}
	}
	w := onboardReq(g, http.MethodPost, "/quark8s", "a@example.org", "https://t4.example")
	if w.Code != http.StatusPermanentRedirect || w.Header().Get("Location") != dashboardPath {
		t.Errorf("legacy form POST: %d -> %q, want 308", w.Code, w.Header().Get("Location"))
	}
}

// quarkd has no login, so once the first-visit notice is acknowledged "/" goes straight to the workspace: no pairing
// step, no Quark cookie needed. Without the acknowledgement it goes to settings, which shows the notice.
func TestRootProxiedAfterNotice(t *testing.T) {
	var seenPath string
	gw := startStack(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		_, _ = w.Write([]byte("quarkd"))
	}))
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req := func(cookie string) *http.Response {
		r, _ := http.NewRequest(http.MethodGet, gw.URL+"/", nil)
		r.Header.Set("X-Forwarded-Email", "admin@example.com")
		if cookie != "" {
			r.Header.Set("Cookie", cookie)
		}
		resp, err := noRedirect.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	if resp := req(""); resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != settingsPath || seenPath != "" {
		t.Fatalf("without the notice: %d %s, workspace saw %q", resp.StatusCode, resp.Header.Get("Location"), seenPath)
	}
	if resp := req(noticeCookie + "=" + noticeVersion); resp.StatusCode != http.StatusOK || seenPath != "/" {
		t.Fatalf("with the notice only: %d, workspace saw %q", resp.StatusCode, seenPath)
	}
}

// downRegistry fails every lookup, like a registry backend that cannot be reached.
type downRegistry struct{ *memRegistry }

func (downRegistry) Lookup(context.Context, string) (*workspace, error) {
	return nil, errors.New("registry down")
}

// A browser that has not acknowledged the first-visit notice goes to settings before any workspace lookup, so a
// registry outage shows the notice rather than an error page.
func TestRootNoticeBeforeLookup(t *testing.T) {
	g := newGateway("X-Forwarded-Email", downRegistry{newMemRegistry(nil)}, &fakeProv{}, 8080, nil)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("X-Forwarded-Email", "new@example.com")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != settingsPath {
		t.Fatalf("without the notice, registry down: %d -> %q, want 303 to %s", w.Code, w.Header().Get("Location"), settingsPath)
	}
}

// Signed in with the notice acknowledged but no workspace yet: "/" goes to settings to create one.
func TestRootNoWorkspaceToSettings(t *testing.T) {
	g := newGateway("X-Forwarded-Email", newMemRegistry(nil), &fakeProv{}, 8080, nil)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("X-Forwarded-Email", "new@example.com")
	r.AddCookie(&http.Cookie{Name: noticeCookie, Value: noticeVersion})
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != settingsPath {
		t.Fatalf("no workspace: %d -> %q, want 303 to %s", w.Code, w.Header().Get("Location"), settingsPath)
	}
}
