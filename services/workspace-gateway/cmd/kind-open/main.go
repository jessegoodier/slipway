// kind-open owns the browser port across cluster restarts. Only kubectl's
// private loopback port changes when the selected dev-sso pod goes away.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

type bridge struct {
	upstream atomic.Pointer[httputil.ReverseProxy]
}

func (b *bridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if proxy := b.upstream.Load(); proxy != nil {
		proxy.ServeHTTP(w, r)
		return
	}
	unavailable(w, r, false)
}

var errStarting = errors.New("gateway starting")

func newProxy(port int) *httputil.ReverseProxy {
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port))}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// Preserve the browser host, including the Tailscale port, for Origin checks.
			pr.Out.Host = pr.In.Host
			// dev-sso uses this hint only to avoid redirecting an HTTPS proxy back to itself.
			if pr.In.Header.Get("X-Forwarded-Proto") == "https" {
				pr.Out.Header.Set("X-Forwarded-Proto", "https")
			}
		},
		Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true},
		ModifyResponse: func(resp *http.Response) error {
			// dev-sso can accept connections before the gateway has ready endpoints.
			// Preserve application 503 pages (workspace wake and update progress).
			if (resp.StatusCode == 502 || resp.StatusCode == 504) && browserPage(resp.Request) {
				return errStarting
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			unavailable(w, r, errors.Is(err, errStarting))
		},
	}
}

// Only safe page navigations can auto-reload. Never retry writes, callbacks,
// API calls, subresources or WebSocket handshakes.
func browserPage(r *http.Request) bool {
	if r.Method != http.MethodGet || r.Header.Get("Upgrade") != "" {
		return false
	}
	switch r.URL.Path {
	case "/", "/quark8s", "/quark8s/", "/quark8s/dashboard", "/quark8s/setup", "/quark8s/settings", "/quark8s/settings/advanced", "/quark8s/admin", "/quark8s/admin/groups", "/quark8s/admin/resources":
	default:
		return false
	}
	if dest := r.Header.Get("Sec-Fetch-Dest"); dest != "" {
		return dest == "document"
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

func unavailable(w http.ResponseWriter, r *http.Request, gateway bool) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", "3")
	if !browserPage(r) {
		http.Error(w, "quark8s is unavailable", http.StatusServiceUnavailable)
		return
	}
	showStartup(w, gateway)
}

// Request an ephemeral port from kubectl so a second kind-open cannot
// accidentally forward to another process already using a fixed port.
func forwardedPort(line string) int {
	const prefix = "Forwarding from 127.0.0.1:"
	const suffix = " -> 8080"
	if !strings.HasPrefix(line, prefix) || !strings.HasSuffix(line, suffix) {
		return 0
	}
	p, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(line, prefix), suffix), 10, 16)
	if err != nil {
		return 0
	}
	return int(p)
}

func (b *bridge) forward(ctx context.Context, cluster, namespace string) error {
	cmd := exec.CommandContext(ctx, "kubectl", "--context", cluster, "-n", namespace, "port-forward", "--address=127.0.0.1", "svc/dev-sso", ":8080") //nolint:gosec // local kind helper invoking kubectl with its CLI flags
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	defer b.upstream.Store(nil)
	lines := bufio.NewScanner(out)
	for lines.Scan() {
		if port := forwardedPort(lines.Text()); port != 0 {
			b.upstream.Store(newProxy(port))
			log.Print("Connected to dev-sso")
		}
	}
	return cmd.Wait()
}

func main() {
	addresses := flag.String("addresses", "localhost", "localhost or 0.0.0.0,::")
	port := flag.Int("port", 8080, "browser port")
	cluster := flag.String("context", "kind-quark8s", "kubectl context")
	namespace := flag.String("namespace", "slipway-dev", "the team's namespace")
	flag.Parse()
	// dev-sso has no login. Only the explicit all-interfaces option may expose it.
	var hosts []string
	switch *addresses {
	case "localhost":
		hosts = []string{"127.0.0.1", "::1"}
	case "0.0.0.0,::":
		hosts = []string{""}
	default:
		log.Fatal("invalid listener addresses")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	b := new(bridge)
	server := &http.Server{Handler: b, ReadHeaderTimeout: 15 * time.Second}
	var listeners []net.Listener
	for _, host := range hosts {
		l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(*port)))
		if err != nil {
			if host == "::1" && (errors.Is(err, syscall.EAFNOSUPPORT) || errors.Is(err, syscall.EADDRNOTAVAIL)) {
				continue
			}
			log.Fatal(err)
		}
		listeners = append(listeners, l)
	}
	for _, l := range listeners {
		go func() {
			if err := server.Serve(l); !errors.Is(err, http.ErrServerClosed) {
				log.Fatal(err)
			}
		}()
	}
	for ctx.Err() == nil {
		if err := b.forward(ctx, *cluster, *namespace); err != nil && ctx.Err() == nil {
			log.Printf("Waiting for dev-sso: %v", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	_ = server.Close()
}
