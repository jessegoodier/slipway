package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newCA(t *testing.T) *testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-ca"}, IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return &testCA{c, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// issue returns a PEM credential bundle (key first, then the leaf), like a podCertificate projection.
func (ca *testCA) issue(t *testing.T, dns string, uri string, usage x509.ExtKeyUsage) []byte {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{usage}, KeyUsage: x509.KeyUsageDigitalSignature}
	if dns != "" {
		tmpl.DNSNames = []string{dns}
	}
	if uri != "" {
		u, _ := url.Parse(uri)
		tmpl.URIs = []*url.URL{u}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalPKCS8PrivateKey(key)
	return append(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
}

const gatewaySPIFFE = "spiffe://cluster.local/ns/agent-system/sa/workspace-gateway"

// fakeRouter is a TLS CONNECT server that requires the gateway's client cert, checks the CONNECT target, then hands the
// tunnel to backend (or answers with status codes from failFirst first).
type fakeRouter struct {
	addr      string
	dialer    *routerDialer
	connects  atomic.Int32
	failFirst []int
	failBody  string // body of the failFirst responses
	lastActor atomic.Value
	lastHost  atomic.Value
}

func startFakeRouter(t *testing.T, backend func(net.Conn)) *fakeRouter {
	t.Helper()
	serverCA, clientCA := newCA(t), newCA(t)
	srvBundle := serverCA.issue(t, "atenet-router.ate-system.svc", "", x509.ExtKeyUsageServerAuth)
	srvCert, err := tls.X509KeyPair(srvBundle, srvBundle)
	if err != nil {
		t.Fatal(err)
	}
	clientPool := x509.NewCertPool()
	clientPool.AddCert(clientCA.cert)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{srvCert}, ClientCAs: clientPool,
		ClientAuth: tls.RequireAndVerifyClientCert})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	dir := t.TempDir()
	certFile, caFile := filepath.Join(dir, "credential-bundle.pem"), filepath.Join(dir, "router-ca.pem")
	_ = os.WriteFile(certFile, clientCA.issue(t, "", gatewaySPIFFE, x509.ExtKeyUsageClientAuth), 0o600)
	_ = os.WriteFile(caFile, serverCA.pem, 0o600)

	fr := &fakeRouter{addr: ln.Addr().String()}
	fr.dialer = &routerDialer{addr: fr.addr, serverName: "atenet-router.ate-system.svc", certFile: certFile, caFile: caFile, resumeWait: 10 * time.Second}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				tc := c.(*tls.Conn)
				if err := tc.Handshake(); err != nil {
					_ = c.Close()
					return
				}
				if got := tc.ConnectionState().PeerCertificates[0].URIs[0].String(); got != gatewaySPIFFE {
					_ = c.Close()
					return
				}
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect {
					_ = c.Close()
					return
				}
				fr.lastActor.Store(req.Header.Get(targetActorHeader))
				fr.lastHost.Store(req.Host)
				n := int(fr.connects.Add(1))
				if n <= len(fr.failFirst) {
					code := fr.failFirst[n-1]
					_, _ = fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Length: %d\r\n\r\n%s", code, http.StatusText(code), len(fr.failBody), fr.failBody)
					_ = c.Close()
					return
				}
				_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
				backend(&tunnelConn{Conn: c, r: br})
			}()
		}
	}()
	return fr
}

func echo(c net.Conn) { _, _ = io.Copy(c, c); _ = c.Close() }

func TestDialActorConnect(t *testing.T) {
	fr := startFakeRouter(t, echo)
	c, err := fr.dialer.dialActor(context.Background(), "acme-u-jesse", "workspace", 8080)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got := fr.lastActor.Load(); got != "acme-u-jesse/workspace" {
		t.Fatalf("ate-target-actor = %v", got)
	}
	if got := fr.lastHost.Load(); got != "workspace:8080" {
		t.Fatalf("CONNECT authority = %v", got)
	}
	_, _ = c.Write([]byte("ping"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo = %q, %v", buf, err)
	}
}

func TestDialActorRetriesWhileResuming(t *testing.T) {
	fr := startFakeRouter(t, echo)
	fr.failFirst = []int{503, 504}
	c, err := fr.dialer.dialActor(context.Background(), "acme-u-jesse", "workspace", 8080)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if n := fr.connects.Load(); n != 3 {
		t.Fatalf("connects = %d, want 3", n)
	}
}

// A crashed actor gets one revert, then the router's resume brings it back.
func TestDialActorRevertsCrashed(t *testing.T) {
	fr := startFakeRouter(t, echo)
	fr.failFirst = []int{503, 503}
	fr.failBody = "actor u-jesse/workspace unavailable: AssignWorker prerequisite not met for Actor: u-jesse/workspace (got: ACTOR_STATE_CRASHED, want ACTOR_STATE_SUSPENDED)"
	var reverts []string
	fr.dialer.revert = func(_ context.Context, atespace, actor string) error {
		reverts = append(reverts, atespace+"/"+actor)
		return nil
	}
	c, err := fr.dialer.dialActor(context.Background(), "acme-u-jesse", "workspace", 8080)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if len(reverts) != 1 || reverts[0] != "acme-u-jesse/workspace" || fr.connects.Load() != 3 {
		t.Fatalf("reverts %v, connects %d", reverts, fr.connects.Load())
	}
}

func TestDialActorNoRetryOnForbidden(t *testing.T) {
	fr := startFakeRouter(t, echo)
	fr.failFirst = []int{403}
	_, err := fr.dialer.dialActor(context.Background(), "acme-u-jesse", "workspace", 8080)
	var se *statusError
	if !errors.As(err, &se) || se.code != 403 {
		t.Fatalf("err = %v", err)
	}
	if n := fr.connects.Load(); n != 1 {
		t.Fatalf("connects = %d, want 1", n)
	}
}

func TestDialActorRejectsWrongRouterCert(t *testing.T) {
	fr := startFakeRouter(t, echo)
	fr.dialer.serverName = "evil.example"
	if _, err := fr.dialer.dialActor(context.Background(), "acme-u-jesse", "workspace", 8080); err == nil {
		t.Fatal("expected TLS verification failure")
	}
}

func TestDialContextAddr(t *testing.T) {
	fr := startFakeRouter(t, echo)
	c, err := fr.dialer.DialContext(context.Background(), "tcp", upstreamHost("acme-u-jesse", "workspace", 8080))
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if got := fr.lastActor.Load(); got != "acme-u-jesse/workspace" {
		t.Fatalf("ate-target-actor = %v", got)
	}
	if _, err := fr.dialer.DialContext(context.Background(), "tcp", "nodot:8080"); err == nil {
		t.Fatal("expected error for undecodable host")
	}
}
