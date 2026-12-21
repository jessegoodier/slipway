package main

// The SSH gateway: `workspace-gateway ssh`, its own Deployment and ServiceAccount (k8s/platform/ssh-gateway), so raw
// SSH traffic never reaches the process that is a Substrate owner. It is an SSH jump host without a shell:
//
//   ssh -J jane-doe@<SSH_HOST> dev@workspace.quark8s     the main workspace
//   ssh -J jane-doe@<SSH_HOST> dev@<name>.quark8s        an extra one
//
// The client authenticates as its quark8s user id with a key saved in settings, then asks to be forwarded to a workspace by
// name. ssh_policy.go decides. The bytes go through atenet-router (which resumes a suspended workspace) to
// workspace-pairing's GET /tcp/2222 WebSocket, because the router carries only HTTP and WebSocket, and on to sshd there.
// The inner SSH session is end to end: sshd checks the key again, and this process sees only ciphertext.
//
// A client that isn't allowed learns why only after proving it holds one of the user's keys. Open connections are checked
// again every sshRecheck, so turning someone's SSH off, or their SSO going stale, ends their sessions.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/net/websocket"
)

const (
	workspaceSSHPort    = 2222 // sshd in the workspace (images/base/rootfs/etc/ssh/sshd_config.workspace)
	sshRecheck          = time.Minute
	sshRecheckTolerance = 5                // failed policy reads in a row before open connections are closed
	sshHandshakeTimeout = 20 * time.Second // to authenticate
	sshResumeTimeout    = 2 * time.Minute  // for a suspended workspace to come up
	sshKeepAlive        = time.Minute      // under the NLB's 350 s and the router's idle timeouts
	sshMaxHandshakes    = 64               // unauthenticated connections at once
	sshMaxPerUser       = 16               // authenticated connections at once, per replica
	sshMaxChannels      = 8                // forwards at once on a connection
)

type sshRegistry interface {
	LookupUser(ctx context.Context, user string) (*workspace, error)
	Extra(ctx context.Context, owner *workspace, name string) (*workspace, error)
	SSHGroupsOff(ctx context.Context) (map[string]bool, error)
}

type sshGateway struct {
	reg        sshRegistry
	mode       sshMode
	admins     adminGroups
	staleAfter time.Duration
	now        func() time.Time
	dial       func(ctx context.Context, ref actorRef) (io.ReadWriteCloser, error) // to the workspace's sshd
	hostKey    ssh.Signer
	handshakes chan struct{}

	mu    sync.Mutex
	conns map[string]int // user -> open connections
}

// sshDeny is a refusal whose text is meant for the user; any other error is ours and is only logged.
type sshDeny string

func (e sshDeny) Error() string { return string(e) }

const userExt, keyExt = "quark8s-user", "quark8s-key-fingerprint"

func (g *sshGateway) config() *ssh.ServerConfig {
	c := &ssh.ServerConfig{MaxAuthTries: 6, ServerVersion: "SSH-2.0-quark8s", PublicKeyCallback: g.authenticate}
	c.AddHostKey(g.hostKey)
	return c
}

// authenticate accepts a key its user saved. One answer for every failure, so it can't be used to find user ids.
func (g *sshGateway) authenticate(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	refused := errors.New("permission denied")
	user, fp := meta.User(), ssh.FingerprintSHA256(key)
	if !dnsLabel.MatchString(user) {
		return nil, refused
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, err := g.reg.LookupUser(ctx, user)
	if err != nil {
		slog.Error("ssh lookup", "user", user, "err", err)
		return nil, refused
	}
	if ws == nil || !g.admins.member([]string{ws.Groups}) || !sshKeyAllowed(ws, fp) {
		return nil, refused
	}
	return &ssh.Permissions{Extensions: map[string]string{userExt: user, keyExt: fp}}, nil
}

// authorize is the whole policy for an authenticated connection, read fresh: the owner it may act as, or sshDeny.
func (g *sshGateway) authorize(ctx context.Context, user, fingerprint string) (*workspace, error) {
	owner, err := g.reg.LookupUser(ctx, user)
	if err != nil {
		return nil, err
	}
	if owner == nil || !sshKeyAllowed(owner, fingerprint) { // removed since the connection was opened
		return nil, sshDeny("This key is no longer allowed.")
	}
	groupsOff, err := g.reg.SSHGroupsOff(ctx)
	if err != nil {
		return nil, err
	}
	if why := sshAllowed(g.mode, g.admins.member([]string{owner.Groups}), owner.SSHAccess, strings.Split(owner.Groups, ","), groupsOff); why != "" {
		return nil, sshDeny(why)
	}
	if !sshFresh(owner.SSOSeen, g.now(), g.staleAfter) {
		return nil, sshDeny("Your sign-in is too old. Open quark8s in your browser, then connect again.")
	}
	return owner, nil
}

// workspaceFor is owner's workspace by name ("" the main one). It is only ever looked up under owner's own id.
func (g *sshGateway) workspaceFor(ctx context.Context, owner *workspace, name string) (*workspace, error) {
	ws := owner
	if name != "" {
		if !g.admins.member([]string{owner.Groups}) { // extra workspaces are an admin feature (readyExtra)
			return nil, sshDeny("You have no workspace " + name + ".")
		}
		x, err := g.reg.Extra(ctx, owner, name)
		if err != nil {
			return nil, err
		}
		if x == nil {
			return nil, sshDeny("You have no workspace " + name + ".")
		}
		ws = x
	}
	if ws.Status != statusReady { // updating: resuming it now would break the migration
		return nil, sshDeny("That workspace is not ready (" + ws.Status + "). Try again in a few minutes.")
	}
	return ws, nil
}

func (g *sshGateway) admit(user string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conns[user] >= sshMaxPerUser {
		return false
	}
	g.conns[user]++
	return true
}

func (g *sshGateway) leave(user string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conns[user]--; g.conns[user] <= 0 {
		delete(g.conns, user)
	}
}

func (g *sshGateway) serve(ln net.Listener) error {
	cfg := g.config()
	for {
		c, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		if err != nil {
			slog.Error("ssh accept", "err", err)
			time.Sleep(100 * time.Millisecond) // e.g. out of file descriptors
			continue
		}
		select {
		case g.handshakes <- struct{}{}:
			go g.handle(c, cfg)
		default:
			_ = c.Close()
		}
	}
}

func (g *sshGateway) handle(c net.Conn, cfg *ssh.ServerConfig) {
	_ = c.SetDeadline(time.Now().Add(sshHandshakeTimeout))
	conn, chans, reqs, err := ssh.NewServerConn(c, cfg)
	<-g.handshakes
	if err != nil { // load balancer health checks and scanners, mostly
		slog.Debug("ssh handshake", "remote", c.RemoteAddr().String(), "err", err)
		_ = c.Close()
		return
	}
	defer func() { _ = conn.Close() }()
	_ = c.SetDeadline(time.Time{})
	user, fp := conn.Permissions.Extensions[userExt], conn.Permissions.Extensions[keyExt]
	log := slog.With("user", user, "key", fp, "remote", c.RemoteAddr().String())
	if !g.admit(user) {
		log.Warn("ssh too many connections")
		return
	}
	defer g.leave(user)
	log.Info("ssh connected")
	defer log.Info("ssh disconnected")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ssh.DiscardRequests(reqs) // no remote (-R) forwards
	go g.watch(ctx, conn, user, fp, log)

	slots := make(chan struct{}, sshMaxChannels)
	for nc := range chans {
		if nc.ChannelType() != "direct-tcpip" {
			_ = nc.Reject(ssh.Prohibited, "this is a jump host: use ssh -J "+user+"@<this host> dev@"+actorName+sshHostSuffix)
			continue
		}
		select {
		case slots <- struct{}{}:
			go func() {
				defer func() { <-slots }()
				g.forward(ctx, nc, user, fp, log)
			}()
		default:
			_ = nc.Reject(ssh.ResourceShortage, "too many forwards on this connection")
		}
	}
}

// watch keeps the connection alive through idle timeouts and closes it once policy no longer allows it.
func (g *sshGateway) watch(ctx context.Context, conn *ssh.ServerConn, user, fp string, log *slog.Logger) {
	t := time.NewTicker(sshRecheck)
	defer t.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		// In the background: the reply never comes from a client that is gone, and must not hold up the check.
		go func() { _, _, _ = conn.SendRequest("keepalive@openssh.com", true, nil) }()
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := g.authorize(cctx, user, fp)
		cancel()
		var deny sshDeny
		switch {
		case err == nil:
			failures = 0
			continue
		case errors.As(err, &deny):
			log.Info("ssh access ended", "reason", deny.Error())
		default:
			if failures++; failures < sshRecheckTolerance {
				log.Warn("ssh recheck", "err", err)
				continue
			}
			log.Error("ssh recheck; closing", "err", err)
		}
		_ = conn.Close()
		return
	}
}

// forward serves one direct-tcpip channel (RFC 4254 7.2): check, dial the workspace, copy.
func (g *sshGateway) forward(ctx context.Context, nc ssh.NewChannel, user, fp string, log *slog.Logger) {
	var req struct {
		Host       string
		Port       uint32
		OriginHost string
		OriginPort uint32
	}
	if err := ssh.Unmarshal(nc.ExtraData(), &req); err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, "bad request")
		return
	}
	name, ok := sshTarget(req.Host, req.Port)
	if !ok {
		log.Warn("ssh target refused", "host", req.Host, "port", req.Port)
		_ = nc.Reject(ssh.Prohibited, "connect to "+actorName+sshHostSuffix+" or <workspace name>"+sshHostSuffix+", port 22")
		return
	}
	dctx, cancel := context.WithTimeout(ctx, sshResumeTimeout)
	defer cancel()
	up, ref, err := g.open(dctx, user, fp, name)
	var deny sshDeny
	switch {
	case errors.As(err, &deny):
		log.Info("ssh refused", "workspace", name, "reason", deny.Error())
		_ = nc.Reject(ssh.Prohibited, deny.Error())
		return
	case err != nil:
		log.Error("ssh dial", "workspace", name, "err", err)
		_ = nc.Reject(ssh.ConnectionFailed, "the workspace did not answer; try again in a minute")
		return
	}
	defer up.Close()
	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	defer func() { _ = ch.Close() }()
	go ssh.DiscardRequests(reqs)
	log.Info("ssh forward opened", "actor", ref.atespace+"/"+ref.name)
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, ch); done <- struct{}{} }()
	go func() { _, _ = io.Copy(ch, up); done <- struct{}{} }()
	select { // either end closing ends an SSH session
	case <-done:
	case <-ctx.Done():
	}
	log.Info("ssh forward closed", "actor", ref.atespace+"/"+ref.name)
}

func (g *sshGateway) open(ctx context.Context, user, fp, name string) (io.ReadWriteCloser, actorRef, error) {
	owner, err := g.authorize(ctx, user, fp)
	if err != nil {
		return nil, actorRef{}, err
	}
	ws, err := g.workspaceFor(ctx, owner, name)
	if err != nil {
		return nil, actorRef{}, err
	}
	up, err := g.dial(ctx, ws.Ref)
	return up, ws.Ref, err
}

// dialWorkspaceSSH reaches a workspace's sshd: router tunnel to workspace-pairing, WebSocket to its loopback :2222.
func dialWorkspaceSSH(d *routerDialer, pairPort int) func(context.Context, actorRef) (io.ReadWriteCloser, error) {
	return func(ctx context.Context, ref actorRef) (io.ReadWriteCloser, error) {
		// A workspace that was just resumed may not be listening yet.
		for {
			c, err := dialBridge(ctx, d, ref, pairPort)
			if err == nil {
				return c, nil
			}
			slog.Debug("ssh bridge", "actor", ref.atespace+"/"+ref.name, "err", err)
			select {
			case <-ctx.Done():
				return nil, err
			case <-time.After(2 * time.Second):
			}
		}
	}
}

func dialBridge(ctx context.Context, d *routerDialer, ref actorRef, pairPort int) (io.ReadWriteCloser, error) {
	raw, err := d.dialActor(ctx, ref.atespace, ref.name, pairPort)
	if err != nil {
		return nil, err
	}
	host := upstreamHost(ref.atespace, ref.name, pairPort)
	cfg := &websocket.Config{Version: websocket.ProtocolVersionHybi13,
		Location: &url.URL{Scheme: "ws", Host: host, Path: "/tcp/" + strconv.Itoa(workspaceSSHPort)},
		Origin:   &url.URL{Scheme: "http", Host: host}}
	_ = raw.SetDeadline(time.Now().Add(15 * time.Second))
	ws, err := websocket.NewClient(cfg, raw)
	if err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("workspace SSH bridge: %w", err)
	}
	_ = raw.SetDeadline(time.Time{})
	ws.PayloadType = websocket.BinaryFrame
	b := &bridgeConn{Conn: ws, stop: make(chan struct{})}
	go b.ping()
	return b, nil
}

// bridgeConn pings so a quiet session outlives the router's idle timeout. Pings aren't input, so they don't keep the
// workspace from its idle pause (workspace-pairing counts only data).
type bridgeConn struct {
	*websocket.Conn
	stop chan struct{}
	once sync.Once
}

var pingCodec = websocket.Codec{Marshal: func(any) ([]byte, byte, error) { return nil, websocket.PingFrame, nil }}

func (b *bridgeConn) ping() {
	t := time.NewTicker(sshKeepAlive)
	defer t.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-t.C:
			if pingCodec.Send(b.Conn, nil) != nil {
				return
			}
		}
	}
}

func (b *bridgeConn) Close() error {
	b.once.Do(func() { close(b.stop) })
	return b.Conn.Close()
}

// sshMain is `workspace-gateway ssh`.
func sshMain() error {
	mode, err := parseSSHMode(os.Getenv("SSH_ACCESS"))
	if err != nil {
		return err
	}
	if mode == sshDisabled {
		return errors.New("SSH_ACCESS is disabled; not starting")
	}
	staleAfter, err := time.ParseDuration(env("SSO_STALE_AFTER", "24h"))
	if err != nil || staleAfter < 0 {
		return errors.New("bad SSO_STALE_AFTER")
	}
	pairPort, err := strconv.Atoi(env("PAIRING_PORT", "8081"))
	if err != nil {
		return errors.New("bad PAIRING_PORT")
	}
	pemKey, err := os.ReadFile(env("SSH_HOST_KEY", "/var/run/ssh-gateway/host-key"))
	if err != nil {
		return err
	}
	hostKey, err := ssh.ParsePrivateKey(pemKey)
	if err != nil {
		return fmt.Errorf("SSH_HOST_KEY: %w", err)
	}
	d, err := routerDialerFromEnv(90 * time.Second)
	if err != nil {
		return err
	}
	reg, _, err := registryFromEnv(context.Background()) // as the ssh login, which can only read (shared/db sshGrants)
	if err != nil {
		return err
	}
	defer reg.db.Close()
	g := &sshGateway{reg: reg, mode: mode,
		admins: parseAdminGroups(env("ADMIN_GROUPS", defaultAdminGroups)), staleAfter: staleAfter, now: time.Now,
		dial: dialWorkspaceSSH(d, pairPort), hostKey: hostKey,
		handshakes: make(chan struct{}, sshMaxHandshakes), conns: map[string]int{}}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", env("SSH_LISTEN_ADDR", ":2222"))
	if err != nil {
		return err
	}
	go func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
		<-ch
		_ = ln.Close()
	}()
	slog.Info("ssh listening", "addr", ln.Addr().String(), "mode", mode, "sso_stale_after", staleAfter,
		"host_key", ssh.FingerprintSHA256(hostKey.PublicKey()))
	return g.serve(ln)
}
