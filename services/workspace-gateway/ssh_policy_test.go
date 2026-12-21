package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"shared/db/dbtest"
	"strings"
	"sync"
	"testing"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"golang.org/x/crypto/ssh"
	"golang.org/x/net/websocket"
)

type memSSHPolicy struct {
	off   map[string]bool
	users map[string]string
	err   error
}

func (m *memSSHPolicy) SSHGroupsOff(context.Context) (map[string]bool, error) { return m.off, m.err }
func (m *memSSHPolicy) SetSSHGroup(_ context.Context, group string, on bool) error {
	m.off = map[string]bool{group: !on}
	return m.err
}
func (m *memSSHPolicy) SetSSHUser(_ context.Context, user, setting string) error {
	m.users = map[string]string{user: setting}
	return m.err
}

func TestParseSSHMode(t *testing.T) {
	for in, want := range map[string]sshMode{"": sshDisabled, "disabled": sshDisabled, "public": sshPublic, "vpn": sshVPN, "tailscale": sshTailscale} {
		if got, err := parseSSHMode(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, in := range []string{"Public", "on", "vpn ", "true"} {
		if got, err := parseSSHMode(in); err == nil || got != sshDisabled {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

func TestSSHAllowed(t *testing.T) {
	off := map[string]bool{"quark8s_contractors": true}
	for _, c := range []struct {
		name   string
		admin  bool
		mode   sshMode
		user   string
		groups []string
		allow  bool
	}{
		{"admin", true, sshVPN, "", []string{defaultAdminGroups}, true},
		{"ordinary user", false, sshVPN, "", []string{"quark8s_users"}, false},
		{"override cannot grant admin access", false, sshVPN, "on", nil, false},
		{"tailscale", true, sshTailscale, "", nil, true},
		{"group off", true, sshVPN, "", []string{"quark8s_contractors"}, false},
		{"one group off beats another that is on", true, sshVPN, "", []string{"quark8s_admins", "quark8s_contractors"}, false},
		{"user on beats group off", true, sshVPN, "on", []string{"quark8s_contractors"}, true},
		{"user off beats groups on", true, sshVPN, "off", []string{"quark8s_admins"}, false},
		{"unknown user setting fails closed", true, sshVPN, "yes", nil, false},
		{"disabled beats user on", true, sshDisabled, "on", nil, false},
		{"unset mode", true, "", "on", nil, false},
		{"unknown mode", true, "internet", "on", nil, false},
	} {
		if why := sshAllowed(c.mode, c.admin, c.user, c.groups, off); (why == "") != c.allow {
			t.Errorf("%s: %q", c.name, why)
		}
	}
}

func TestSSHKeyFreshAndTarget(t *testing.T) {
	ws := &workspace{SSHManualFPs: []string{"SHA256:m"}, SSHGitHubFPs: []string{"SHA256:g"}}
	if !sshKeyAllowed(ws, "SHA256:m") || sshKeyAllowed(ws, "SHA256:g") || sshKeyAllowed(ws, "SHA256:x") || sshKeyAllowed(&workspace{}, "") {
		t.Error("keys with GitHub pull off")
	}
	ws.SSHGitHubPull = true
	if !sshKeyAllowed(ws, "SHA256:g") {
		t.Error("GitHub key with pull on")
	}

	now := time.Unix(1_800_000_000, 0)
	day := 24 * time.Hour
	if !sshFresh(now.Add(-day), now, day) || sshFresh(now.Add(-day-time.Second), now, day) || sshFresh(time.Time{}, now, day) || !sshFresh(time.Time{}, now, 0) {
		t.Error("freshness boundaries")
	}

	for _, c := range []struct {
		host string
		port uint32
		name string
		ok   bool
	}{
		{"workspace.quark8s", 22, "", true},
		{"workspace", 2222, "", true},
		{"GPU-test.quark8s", 22, "gpu-test", true},
		{"workspace.quark8s", 8080, "", false}, // Quark
		{"workspace.quark8s", 8081, "", false}, // pairing
		{"127.0.0.1", 22, "", false},
		{"atenet-router.ate-system.svc", 22, "", false},
		{"a#b", 22, "", false},
		{"", 22, "", false},
	} {
		if name, ok := sshTarget(c.host, c.port); ok != c.ok || ok && name != c.name {
			t.Errorf("%s:%d: %q %v", c.host, c.port, name, ok)
		}
	}
}

func TestSSHAccessAdminForm(t *testing.T) {
	pol := &memSSHPolicy{}
	g := newGateway("X-Forwarded-Email", newMemRegistry(nil), &fakeProv{}, 8080, &routerDialer{})
	g.sshMode, g.sshPolicy = sshVPN, pol
	pool := dbtest.New(t)
	seedUser(t, pool, "jane")
	dbtest.Exec(t, pool, `UPDATE users SET sso_groups = 'quark8s_users'`)
	dbtest.Exec(t, pool, `INSERT INTO ssh_groups_off VALUES ('quark8s_users')`)
	g.admin = &adminSource{now: time.Now, db: pool}
	post := func(groups, origin string, form url.Values) int {
		r := httptest.NewRequest(http.MethodPost, sshAccessPath, strings.NewReader(form.Encode()))
		r.Host = "t4.example"
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("X-Forwarded-Email", "boss@example.org")
		r.Header.Set("X-Forwarded-Groups", groups)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w.Code
	}
	const admin, here = defaultAdminGroups, "https://t4.example"
	for _, c := range []struct {
		groups, origin, form string
		want                 int
	}{
		{admin, here, "group=quark8s_users&access=off", 303},
		{admin, here, "user=jane&access=on", 303},
		{admin, here, "user=jane&access=", 303},
		{"quark8s_users", here, "user=jane&access=on", 403},
		{admin, "https://evil.example", "user=jane&access=on", 403},
		{admin, here, "group=everyone&access=off", 400}, // never recorded, so it would do nothing
		{admin, here, "group=quark8s_users&access=", 400},
		{admin, here, "group=quark8s_users&user=jane&access=on", 400},
		{admin, here, "user=jane&access=maybe", 400},
		{admin, here, "user=a%23b&access=on", 400},
		{admin, here, "", 400},
	} {
		form, _ := url.ParseQuery(c.form)
		pol.off, pol.users = nil, nil
		if got := post(c.groups, c.origin, form); got != c.want {
			t.Errorf("%s as %s from %s: %d, want %d", c.form, c.groups, c.origin, got, c.want)
		}
		if saved := pol.off != nil || pol.users != nil; saved != (c.want == 303) {
			t.Errorf("%s as %s: saved %v", c.form, c.groups, saved)
		}
	}
	b := onboardReq(g, http.MethodGet, groupsPath, "boss@example.org", "").Body.String()
	for _, want := range []string{`name="group" value="quark8s_users"`, `<option value="off" selected>`, `name="user" value="jane"`, "now off", "<b>vpn</b>"} {
		if !strings.Contains(b, want) {
			t.Errorf("groups page lacks %q", want)
		}
	}
}

func TestSSHSettingsSection(t *testing.T) {
	const email = "jane@example.org"
	g := newGateway("X-Forwarded-Email", newMemRegistry(map[string]string{email: "jane"}), &fakeProv{}, 8080, &routerDialer{})
	pol := &memSSHPolicy{}
	g.sshKeys, g.sshPolicy, g.sshHost, g.sshPort = newMemSSHKeyStore(), pol, "ssh.example", "2222"
	get := func() string {
		return onboardReqGroups(g, http.MethodGet, advancedPath, email, "", defaultAdminGroups).Body.String()
	}
	if strings.Contains(get(), `id="ssh"`) {
		t.Error("disabled, but shown")
	}
	g.sshMode = sshTailscale
	if b := get(); !strings.Contains(b, "ProxyJump jane@ssh.example:2222") || !strings.Contains(b, "Save SSH keys") {
		t.Error("not shown to an admin")
	}
	for _, path := range []string{"/quark8s/ssh-keys", "/quark8s/ssh-keys/sync"} {
		if w := onboardReqGroups(g, http.MethodPost, path, email, "https://t4.example", "quark8s_users"); w.Code != http.StatusForbidden {
			t.Errorf("non-admin POST %s: %d", path, w.Code)
		}
	}
	if b := onboardReqGroups(g, http.MethodGet, settingsPath, email, "", "quark8s_users").Body.String(); strings.Contains(b, "#ssh") {
		t.Error("SSH navigation shown to a non-admin")
	}
	pol.off = map[string]bool{defaultAdminGroups: true}
	if b := get(); strings.Contains(b, "Save SSH keys") || !strings.Contains(b, "turned off for your group "+defaultAdminGroups) {
		t.Error("shown to a group that is off")
	}
	if b := onboardReqGroups(g, http.MethodPost, "/quark8s/ssh-keys", email, "https://t4.example", defaultAdminGroups).Body.String(); !strings.Contains(b, "turned off for your group") {
		t.Error("keys saved for a group that is off")
	}
	pol.off, pol.err = nil, errors.New("down")
	if strings.Contains(get(), "Save SSH keys") {
		t.Error("unreadable policy allows")
	}
}

// --- The SSH gateway, with a real SSH client ---

type memSSHRegistry struct {
	mu     sync.Mutex
	owner  workspace
	extras map[string]*workspace
	off    map[string]bool
}

func (m *memSSHRegistry) LookupUser(_ context.Context, user string) (*workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if user != m.owner.User {
		return nil, nil
	}
	ws := m.owner
	return &ws, nil
}

func (m *memSSHRegistry) Extra(_ context.Context, _ *workspace, name string) (*workspace, error) {
	return m.extras[name], nil
}

func (m *memSSHRegistry) SSHGroupsOff(context.Context) (map[string]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.off, nil
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sg, err := ssh.NewSignerFromKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return sg
}

func TestSSHGateway(t *testing.T) {
	now := time.Now()
	mine, other, host := newSigner(t), newSigner(t), newSigner(t)
	reg := &memSSHRegistry{owner: workspace{User: "jane", Status: statusReady, Ref: actorRef{"acme-u-jane", "workspace"}, Groups: "quark8s_users," + defaultAdminGroups,
		SSOSeen: now, SSHManualFPs: []string{ssh.FingerprintSHA256(mine.PublicKey())}},
		extras: map[string]*workspace{"gpu": {Name: "gpu", Status: statusReady, Ref: actorRef{"acme-u-jane", "gpu"}},
			"moving": {Name: "moving", Status: statusUpdating, Ref: actorRef{"acme-u-jane", "moving"}}}}
	g := &sshGateway{reg: reg, mode: sshVPN, admins: parseAdminGroups(defaultAdminGroups), staleAfter: 24 * time.Hour,
		now: func() time.Time { return now }, hostKey: host, handshakes: make(chan struct{}, 4), conns: map[string]int{},
		dial: func(_ context.Context, ref actorRef) (io.ReadWriteCloser, error) { // greets with the actor, then echoes
			a, b := net.Pipe()
			go func() {
				_, _ = io.WriteString(b, ref.atespace+"/"+ref.name+"\n")
				_, _ = io.Copy(b, b)
			}()
			return a, nil
		}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() { _ = g.serve(ln) }()
	connect := func(user string, key ssh.Signer) (*ssh.Client, error) {
		return ssh.Dial("tcp", ln.Addr().String(), &ssh.ClientConfig{User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(key)},
			HostKeyCallback: ssh.FixedHostKey(host.PublicKey()), Timeout: 5 * time.Second})
	}
	for _, c := range []struct {
		user string
		key  ssh.Signer
	}{{"jane", other}, {"bob", mine}, {"", mine}, {"USER#jane", mine}} {
		if cl, err := connect(c.user, c.key); err == nil {
			_ = cl.Close()
			t.Errorf("%q let in with the wrong key or name", c.user)
		}
	}
	cl, err := connect("jane", mine)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()
	if _, err := cl.NewSession(); err == nil || !strings.Contains(err.Error(), "jump host") {
		t.Errorf("shell on the jump host: %v", err)
	}
	if _, err := cl.Listen("tcp", "127.0.0.1:0"); err == nil {
		t.Error("remote forward allowed")
	}
	// refused is the reason target is refused, "" when the tunnel opens.
	refused := func(target string) string {
		t.Helper()
		c, err := cl.Dial("tcp", target)
		if err != nil {
			return err.Error()
		}
		defer c.Close()
		_, _ = io.WriteString(c, "hello")
		want := "acme-u-jane/" + strings.Split(target, ".")[0] + "\nhello"
		got := make([]byte, len(want))
		if _, err := io.ReadFull(c, got); err != nil || string(got) != want {
			t.Errorf("%s: %q %v", target, got, err)
		}
		return ""
	}
	set := func(f func()) { reg.mu.Lock(); f(); reg.mu.Unlock() }
	check := func(name, target, want string) {
		t.Helper()
		if got := refused(target); (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	const main = "workspace.quark8s:22"
	check("main", main, "")
	check("not SSH", "workspace.quark8s:8081", "connect to")
	set(func() { reg.owner.Groups = "quark8s_users" })
	check("admin membership revoked", main, "admins only")
	if denied, err := connect("jane", mine); err == nil {
		_ = denied.Close()
		t.Error("non-admin authenticated")
	}
	set(func() { reg.owner.Groups = "quark8s_users," + defaultAdminGroups })
	check("extra, admin", "gpu.quark8s:22", "")
	check("someone else's", "nope.quark8s:22", "no workspace nope")
	check("being migrated", "moving.quark8s:22", "not ready")
	set(func() { reg.off = map[string]bool{"quark8s_users": true} })
	check("group off", main, "turned off for your group")
	set(func() { reg.owner.SSHAccess = sshUserOn })
	check("user on beats group off", main, "")
	set(func() { reg.owner.SSOSeen = now.Add(-25 * time.Hour) })
	check("stale SSO", main, "sign-in is too old")
	set(func() { reg.owner.SSOSeen, reg.owner.SSHAccess = now, sshUserOff })
	check("user off", main, "turned SSH off for you")
	set(func() { reg.owner.SSHAccess, reg.owner.SSHManualFPs = sshUserOn, nil })
	check("key removed", main, "no longer allowed")
}

func TestSSHConnectionLimit(t *testing.T) {
	g := &sshGateway{conns: map[string]int{}}
	for range sshMaxPerUser {
		if !g.admit("jane") {
			t.Fatal("under the limit")
		}
	}
	if g.admit("jane") || !g.admit("bob") {
		t.Error("the limit is per user")
	}
	g.leave("jane")
	if !g.admit("jane") {
		t.Error("a closed connection frees its slot")
	}
}

// The dialer against a WebSocket echo server behind the fake router, as workspace-pairing is behind atenet-router.
func TestSSHBridge(t *testing.T) {
	asked := make(chan string, 1)
	conns := make(chan net.Conn, 1)
	ln := &chanListener{conns}
	srv := &http.Server{Handler: websocket.Handler(func(ws *websocket.Conn) {
		asked <- ws.Request().Host + ws.Request().URL.Path
		ws.PayloadType = websocket.BinaryFrame
		_, _ = io.Copy(ws, ws)
	})}
	go func() { _ = srv.Serve(ln) }()
	block := make(chan struct{})
	defer close(block)
	fr := startFakeRouter(t, func(c net.Conn) { conns <- c; <-block })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	c, err := dialWorkspaceSSH(fr.dialer, 8081)(ctx, actorRef{"acme-u-jane", "workspace"})
	cancel() // the dial's deadline must not end the session
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := pingCodec.Send(c.(*bridgeConn).Conn, nil); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 300<<10)
	_, _ = rand.Read(big)
	go func() { _, _ = io.Copy(c, bytes.NewReader(big)) }()
	got := make([]byte, len(big))
	if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("echo: %v", err)
	}
	if got := <-asked; got != "workspace.acme-u-jane:8081/tcp/2222" || fr.lastActor.Load() != "acme-u-jane/workspace" {
		t.Errorf("asked for %s on actor %v", got, fr.lastActor.Load())
	}
}

type chanListener struct{ c chan net.Conn }

func (l *chanListener) Accept() (net.Conn, error) { return <-l.c, nil }
func (l *chanListener) Close() error              { return nil }
func (l *chanListener) Addr() net.Addr            { return &net.TCPAddr{} }

func TestSSHKeysPushedOnWake(t *testing.T) {
	ctl, _, _, _ := idleSetup(idleWorkspace{}, ateapi.ActorState_ACTOR_STATE_RUNNING, quarkActivity{}, nil)
	woke := 0
	ctl.onAwake = func(context.Context, string) { woke++ }
	ctl.tick(context.Background())
	if woke != 1 {
		t.Errorf("onAwake ran %d times for a workspace just resumed", woke)
	}
	reg := newMemRegistry(map[string]string{"jane@example.org": "jane"})
	prov := &fakeProv{}
	g := newGateway("X-Forwarded-Email", reg, prov, 8080, &routerDialer{})
	g.sshKeys = newMemSSHKeyStore()
	g.actorRunning = func(context.Context, actorRef) (bool, error) { return true, nil }
	g.pushSSHKeysOnWake(context.Background(), "jane")
	if len(prov.authKeys) != 0 {
		t.Error("pushed for a user who never saved keys")
	}
	reg.ws["jane@example.org"].SSHKeysUpdated = time.Now() // saved, then emptied: the old keys must go
	g.pushSSHKeysOnWake(context.Background(), "jane")
	if len(prov.authKeys) != 1 || len(prov.authKeys[0]) != 0 {
		t.Errorf("pushed %v, want one empty list", prov.authKeys)
	}
}
