package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"shared/team"
)

// identity is the caller, taken only from a verified Substrate actor JWT (never from client-chosen headers).
type identity struct {
	User     string // <id> from atespace <team>-u-<id>
	Atespace string
	Actor    string
	ActorUID string
}

type verifier interface {
	verify(ctx context.Context, rawJWT string) (identity, error)
}

// oidcVerifier checks Substrate actor JWTs (docs/guides/actor-jwts.md @ v1.0.0): signature against
// <issuer>/openid/v1/jwks, iss, aud, exp, ES256/RS256 only. go-oidc refetches the key set on an unknown kid.
type oidcVerifier struct {
	v    *oidc.IDTokenVerifier
	team team.ID
}

// newOIDCVerifier trusts caFile (the servicedns ClusterTrustBundle that signs the idp Service cert) for the JWKS fetch.
// The CA bundle is read once at startup; restart the pods after a servicedns CA rotation.
func newOIDCVerifier(id team.ID, issuer, audience, caFile string) (*oidcVerifier, error) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(caFile) //nolint:gosec // caFile is a startup config path (mounted ClusterTrustBundle)
		if err != nil {
			return nil, err
		}
		tlsCfg.RootCAs = x509.NewCertPool()
		if !tlsCfg.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificates in %s", caFile)
		}
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: tlsCfg}}
	ks := oidc.NewRemoteKeySet(oidc.ClientContext(context.Background(), client), strings.TrimSuffix(issuer, "/")+"/openid/v1/jwks")
	return &oidcVerifier{team: id, v: oidc.NewVerifier(issuer, ks, &oidc.Config{
		ClientID:             audience, // go-oidc requires aud to contain this
		SupportedSigningAlgs: []string{oidc.ES256, oidc.RS256},
	})}, nil
}

func (o *oidcVerifier) verify(ctx context.Context, raw string) (identity, error) {
	tok, err := o.v.Verify(ctx, raw)
	if err != nil {
		return identity{}, err
	}
	var c struct {
		Actor struct {
			Atespace  string `json:"atespace"`
			ActorName string `json:"actorName"`
			ActorUID  string `json:"actorUID"`
		} `json:"actor.ate.dev"`
	}
	if err := tok.Claims(&c); err != nil {
		return identity{}, err
	}
	return identityFromClaims(o.team, tok.Subject, c.Actor.Atespace, c.Actor.ActorName, c.Actor.ActorUID)
}

// identityFromClaims accepts only actor tokens (sub actor/<atespace>/<name>, not worker-for-actor/...) whose
// actor.ate.dev claim agrees with sub, in one of this team's user atespaces: Substrate signs tokens for every team on the
// cluster, and another team's actor must not spend this one's money.
func identityFromClaims(id team.ID, sub, atespace, name, uid string) (identity, error) {
	parts := strings.Split(sub, "/")
	if len(parts) != 3 || parts[0] != "actor" {
		return identity{}, errors.New("sub is not an actor subject")
	}
	if parts[1] != atespace || parts[2] != name {
		return identity{}, errors.New("sub does not match actor.ate.dev claim")
	}
	user, ok := id.UserOf(atespace)
	if !ok {
		return identity{}, errors.New("atespace is not one of this team's user atespaces")
	}
	return identity{User: user, Atespace: atespace, Actor: name, ActorUID: uid}, nil
}

func bearer(r *http.Request) string {
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return tok
}
