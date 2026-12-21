package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

func TestIdentityFromClaims(t *testing.T) {
	id, err := identityFromClaims("acme", "actor/acme-u-42/workspace", "acme-u-42", "workspace", "uid-1")
	if err != nil || id != (identity{User: "42", Atespace: "acme-u-42", Actor: "workspace", ActorUID: "uid-1"}) {
		t.Fatalf("got %+v %v", id, err)
	}
	for name, c := range map[string][3]string{
		"worker-for-actor": {"worker-for-actor/acme-u-42/workspace", "acme-u-42", "workspace"},
		"not a user space": {"actor/team-a/workspace", "team-a", "workspace"},
		"empty user":       {"actor/acme-u-/workspace", "acme-u-", "workspace"},
		"another team":     {"actor/globex-u-42/workspace", "globex-u-42", "workspace"},
		"claim mismatch":   {"actor/acme-u-42/workspace", "acme-u-43", "workspace"},
		"extra segment":    {"actor/acme-u-42/workspace/x", "acme-u-42", "workspace"},
	} {
		if _, err := identityFromClaims("acme", c[0], c[1], c[2], ""); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// idp is a fake ate-idp-server: TLS, JWKS at /openid/v1/jwks, one ES256 key.
type idp struct {
	srv    *httptest.Server
	key    *ecdsa.PrivateKey
	caFile string
}

func newIDP(t *testing.T) *idp {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	jwks := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "ES256", Use: "sig"}}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/openid/v1/jwks" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(jwks)
	}))
	t.Cleanup(srv.Close)
	ca := filepath.Join(t.TempDir(), "trust-bundle.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return &idp{srv: srv, key: key, caFile: ca}
}

func (i *idp) sign(t *testing.T, claims map[string]any) string {
	t.Helper()
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: i.key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(claims)
	obj, err := s.Sign(b)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := obj.CompactSerialize()
	return tok
}

func (i *idp) claims(mut func(map[string]any)) map[string]any {
	now := time.Now().Unix()
	c := map[string]any{
		"iss": i.srv.URL, "sub": "actor/acme-u-42/workspace", "aud": []string{"bedrock-proxy"},
		"iat": now, "nbf": now - 300, "exp": now + 900, "jti": "j",
		"actor.ate.dev": map[string]string{"atespace": "acme-u-42", "actorName": "workspace", "actorUID": "uid-1"},
	}
	if mut != nil {
		mut(c)
	}
	return c
}

func TestOIDCVerifier(t *testing.T) {
	i := newIDP(t)
	v, err := newOIDCVerifier("acme", i.srv.URL, "bedrock-proxy", i.caFile)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	id, err := v.verify(ctx, i.sign(t, i.claims(nil)))
	if err != nil || id.User != "42" || id.ActorUID != "uid-1" {
		t.Fatalf("valid token: %+v %v", id, err)
	}

	bad := map[string]func(map[string]any){
		"wrong audience": func(c map[string]any) { c["aud"] = []string{"workspace-gateway"} },
		"wrong issuer":   func(c map[string]any) { c["iss"] = "https://evil.example" },
		"expired":        func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() },
		"worker token": func(c map[string]any) {
			c["sub"] = "worker-for-actor/acme-u-42/workspace"
			delete(c, "actor.ate.dev")
		},
	}
	for name, mut := range bad {
		if _, err := v.verify(ctx, i.sign(t, i.claims(mut))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// Signed by a different key with the same kid.
	other := &idp{srv: i.srv}
	other.key, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if _, err := v.verify(ctx, other.sign(t, i.claims(nil))); err == nil {
		t.Error("foreign signature accepted")
	}
	// Unsigned / garbage.
	if _, err := v.verify(ctx, "placeholder"); err == nil {
		t.Error("placeholder accepted")
	}
	tok := i.sign(t, i.claims(nil))
	parts := strings.Split(tok, ".")
	if _, err := v.verify(ctx, parts[0]+"."+parts[1]+"."); err == nil {
		t.Error("stripped signature accepted")
	}
}
