// github-credential-provider: Substrate CredentialProvider (FetchSecret over mTLS) that hands atenet-egress the
// calling actor's user's GitHub App user token, so git and gh in a workspace act as that user while the token never
// enters the sandbox. Tokens come from the install's database (written by workspace-gateway's /github/callback), are
// encrypted at rest and refreshed here with GitHub's single-use refresh tokens.
package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github-credential-provider/credprovider"

	"shared/db"
	"shared/sealed"
	"shared/team"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// serverTLS presents the pod's servicedns certificate (SAN github-credential-provider.<namespace>.svc, which
// atenet-egress checks) and requires a podidentity client certificate carrying the egress gateway's SPIFFE ID.
// Files are re-read per handshake: kubelet rotates them in place.
func serverTLS(certFile, clientCAFile, callerID string) (*tls.Config, error) {
	loadPool := func() (*x509.CertPool, error) {
		pem, err := os.ReadFile(clientCAFile) //nolint:gosec // clientCAFile is mounted podidentity trust bundle path
		if err != nil {
			return nil, err
		}
		p := x509.NewCertPool()
		if !p.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificates in %s", clientCAFile)
		}
		return p, nil
	}
	loadCert := func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		b, err := os.ReadFile(certFile) //nolint:gosec // certFile is mounted servicedns cert bundle path
		if err != nil {
			return nil, err
		}
		c, err := tls.X509KeyPair(b, b) // credential bundle: key + chain in one PEM
		return &c, err
	}
	if _, err := loadPool(); err != nil { // fail fast on a missing projection
		return nil, err
	}
	if _, err := loadCert(nil); err != nil {
		return nil, err
	}
	return &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		pool, err := loadPool()
		if err != nil {
			return nil, err
		}
		return &tls.Config{MinVersion: tls.VersionTLS13, GetCertificate: loadCert, ClientAuth: tls.RequireAndVerifyClientCert,
			ClientCAs: pool, VerifyConnection: requireURISAN(callerID)}, nil
	}}, nil
}

func requireURISAN(want string) func(tls.ConnectionState) error {
	return func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("client certificate required")
		}
		for _, u := range cs.PeerCertificates[0].URIs {
			if u.String() == want {
				return nil
			}
		}
		return fmt.Errorf("client certificate is not %s", want)
	}
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	ctx := context.Background()
	id, err := team.Parse(os.Getenv("TEAM"))
	if err != nil {
		slog.Error("bad TEAM", "err", err)
		os.Exit(2)
	}
	box, err := sealed.Load(env("ENCRYPTION_KEYS", "/var/run/encryption/keys"))
	if err != nil {
		slog.Error("encryption keys", "err", err)
		os.Exit(2)
	}
	pool, err := db.Open(ctx)
	if err != nil {
		slog.Error("database", "err", err)
		os.Exit(1)
	}
	defer pool.Close()
	tlsCfg, err := serverTLS(env("SERVER_CERT", "/run/servicedns/credential-bundle.pem"),
		env("CLIENT_CA", "/run/podidentity/trust-bundle.pem"),
		env("CALLER_SPIFFE_ID", "spiffe://cluster.local/ns/ate-system/sa/atenet-egress"))
	if err != nil {
		slog.Error("tls", "err", err)
		os.Exit(1)
	}
	owner := make([]byte, 8)
	_, _ = rand.Read(owner)
	st := &pgStore{db: pool, box: box}
	appSrc := newDynamicAppSecret(st, os.Getenv("GITHUB_APP_SECRET_DIR"))
	gh := &githubOAuth{tokenURL: env("GITHUB_TOKEN_URL", "https://github.com/login/oauth/access_token"),
		secret: appSrc.Current, client: &http.Client{Timeout: 20 * time.Second}}

	tok := newTokens(st, gh, hex.EncodeToString(owner))
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsCfg)))
	credprovider.RegisterCredentialProviderServer(srv, &server{team: id, tokens: tok, keys: st})
	lis, err := (&net.ListenConfig{}).Listen(ctx, "tcp", env("LISTEN_ADDR", ":50051"))
	if err != nil {
		slog.Error("listen", "err", err)
		os.Exit(1)
	}
	// Plain HTTP health on its own port: kubelet probes can't present the client certificate gRPC requires.
	health := &http.Server{Addr: env("HEALTH_ADDR", ":9091"), ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })}
	go func() { _ = health.ListenAndServe() }()

	go func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
		<-ch
		_ = health.Close()
		t := time.AfterFunc(10*time.Second, srv.Stop)
		srv.GracefulStop()
		t.Stop()
		tok.Wait() // bounded by leaseFor; terminationGracePeriodSeconds covers it
	}()
	slog.Info("listening", "addr", lis.Addr().String(), "provider", id.CredentialHost())
	if err := srv.Serve(lis); err != nil {
		slog.Error("serve", "err", err)
		os.Exit(1)
	}
	tok.Wait()
}
