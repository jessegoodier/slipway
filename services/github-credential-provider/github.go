package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// appSecret is the subset of the GitHub App configuration this service needs to refresh user tokens.
type appSecret struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

type appSecretStore interface {
	LoadAppSecret(ctx context.Context) (*appSecret, error)
}

// dynamicAppSecret resolves the GitHub App OAuth client from the database first (written by
// workspace-gateway's /quark8s/admin/github), falling back to GITHUB_APP_SECRET_DIR (flat Kubernetes Secret keys:
// client-secret, client-id) plus optional GITHUB_APP_CLIENT_ID env var. Missing config is not fatal at startup;
// refreshes pick up new credentials automatically.
type dynamicAppSecret struct {
	store     appSecretStore
	secretDir string
	envCID    string
}

func newDynamicAppSecret(store appSecretStore, secretDir string) *dynamicAppSecret {
	return &dynamicAppSecret{
		store:     store,
		secretDir: secretDir,
		envCID:    strings.TrimSpace(os.Getenv("GITHUB_APP_CLIENT_ID")),
	}
}

func (d *dynamicAppSecret) Current(ctx context.Context) (appSecret, error) {
	if s, err := d.store.LoadAppSecret(ctx); err != nil {
		return appSecret{}, err
	} else if s != nil {
		return *s, nil
	}
	if s, err := d.fromDir(); err != nil {
		return appSecret{}, err
	} else if s != nil {
		return *s, nil
	}
	return appSecret{}, errors.New("github app is not configured")
}

func readKeyFile(dir, name string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // operator-configured GITHUB_APP_SECRET_DIR key file
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func (d *dynamicAppSecret) fromDir() (*appSecret, error) {
	if d.secretDir == "" {
		return nil, nil
	}
	secret, err := readKeyFile(d.secretDir, "client-secret")
	if err != nil || secret == "" {
		return nil, err
	}
	cid, err := readKeyFile(d.secretDir, "client-id")
	if err != nil {
		return nil, err
	}
	if cid == "" {
		cid = d.envCID
	}
	if cid == "" {
		return nil, errors.New("secret directory has client-secret without client-id (or GITHUB_APP_CLIENT_ID)")
	}
	return &appSecret{ClientID: cid, ClientSecret: secret}, nil
}

// githubOAuth refreshes user access tokens (docs/github-app.md: 8 h access, 6 month single-use refresh tokens).
type githubOAuth struct {
	tokenURL string // https://github.com/login/oauth/access_token
	secret   func(context.Context) (appSecret, error)
	client   *http.Client
}

func (g *githubOAuth) Refresh(ctx context.Context, refreshToken string) (tokenPair, error) {
	app, err := g.secret(ctx)
	if err != nil {
		return tokenPair{}, err
	}
	form := url.Values{"client_id": {app.ClientID}, "client_secret": {app.ClientSecret},
		"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenPair{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := g.client.Do(req)
	if err != nil {
		return tokenPair{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return tokenPair{}, fmt.Errorf("github token endpoint: HTTP %d", resp.StatusCode)
	}
	return parseTokenResponse(body)
}

// parseTokenResponse reads GitHub's token response; errors come back as HTTP 200 with an "error" field.
// Error messages never include the body (it carries tokens on success).
func parseTokenResponse(body []byte) (tokenPair, error) {
	var r struct {
		AccessToken           string `json:"access_token"`
		ExpiresIn             int64  `json:"expires_in"`
		RefreshToken          string `json:"refresh_token"`
		RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
		Error                 string `json:"error"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return tokenPair{}, fmt.Errorf("github token response is not JSON")
	}
	switch {
	case r.Error == "bad_refresh_token" || r.Error == "bad_verification_code":
		return tokenPair{}, fmt.Errorf("%w (%s)", errBadRefresh, r.Error)
	case r.Error != "":
		return tokenPair{}, fmt.Errorf("github token endpoint: %s", r.Error)
	case r.AccessToken == "" || r.RefreshToken == "" || r.ExpiresIn <= 0 || r.RefreshTokenExpiresIn <= 0:
		// Without a refresh token the app has token expiration off; this service relies on it being on.
		return tokenPair{}, fmt.Errorf("github token response lacks an expiring access/refresh pair")
	}
	return tokenPair{Access: r.AccessToken, Refresh: r.RefreshToken,
		AccessExpiresIn: time.Duration(r.ExpiresIn) * time.Second, RefreshExpires: time.Duration(r.RefreshTokenExpiresIn) * time.Second}, nil
}
