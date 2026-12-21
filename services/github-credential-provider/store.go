package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"shared/db"
	"shared/sealed"
)

// pgStore reads what workspace-gateway stores (its github.go, apikeys.go and github_app.go), and writes only refreshed
// GitHub tokens: shared/db's credentialsGrants allow nothing else. Every secret is sealed to its purpose and user, so a
// value copied to another row or kind does not open.
type pgStore struct {
	db  *pgxpool.Pool
	box *sealed.Box
}

var errNoAPIKey = errors.New("no api key saved")

type sealedPair struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
}

func (p *pgStore) Get(ctx context.Context, user string) (*record, error) {
	var r record
	var ct []byte
	var lease db.Time
	var status string
	err := p.db.QueryRow(ctx, `SELECT ciphertext, access_exp, refresh_exp, version, lease_until, status
		FROM github_tokens WHERE user_id = $1`, user).Scan(&ct, &r.AccessExp, &r.RefreshExp, &r.Version, &lease, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pt, err := p.box.Open(sealed.GitHubToken, user, ct)
	if err != nil {
		return nil, err
	}
	var pair sealedPair
	if err := json.Unmarshal(pt, &pair); err != nil || pair.Access == "" {
		return nil, errors.New("sealed github token is malformed")
	}
	r.Access, r.Refresh, r.LeaseUntil, r.Reauth = pair.Access, pair.Refresh, lease.Time, status == "reauth_required"
	return &r, nil
}

// changed runs an UPDATE and reports false when its WHERE matched nothing.
func (p *pgStore) changed(ctx context.Context, sql string, args ...any) (bool, error) {
	tag, err := p.db.Exec(ctx, sql, args...)
	return err == nil && tag.RowsAffected() == 1, err
}

func (p *pgStore) Lease(ctx context.Context, user string, version int64, until, now time.Time) (bool, error) {
	return p.changed(ctx, `UPDATE github_tokens SET lease_until = $3
		WHERE user_id = $1 AND version = $2 AND (lease_until IS NULL OR lease_until < $4)`, user, version, until, now)
}

func (p *pgStore) SaveRefreshed(ctx context.Context, user string, version int64, r record) (bool, error) {
	pt, err := json.Marshal(sealedPair{r.Access, r.Refresh}) //nolint:gosec // marshaled only to be sealed
	if err != nil {
		return false, err
	}
	return p.changed(ctx, `UPDATE github_tokens SET ciphertext = $3, access_exp = $4, refresh_exp = $5,
		version = version + 1, status = 'ok', updated = now(), lease_until = NULL WHERE user_id = $1 AND version = $2`,
		user, version, p.box.Seal(sealed.GitHubToken, user, pt), r.AccessExp, r.RefreshExp)
}

func (p *pgStore) MarkReauth(ctx context.Context, user string, version int64) error {
	_, err := p.changed(ctx, `UPDATE github_tokens SET status = 'reauth_required', lease_until = NULL
		WHERE user_id = $1 AND version = $2`, user, version)
	return err
}

// APIKey returns user's API key of kind, one of sealed's *Key purposes.
func (p *pgStore) APIKey(ctx context.Context, user, kind string) (string, error) {
	var ct []byte
	err := p.db.QueryRow(ctx, `SELECT ciphertext FROM api_keys WHERE user_id = $1 AND kind = $2`, user, kind).Scan(&ct)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNoAPIKey
	}
	if err != nil {
		return "", err
	}
	pt, err := p.box.Open(kind, user, ct)
	if err == nil && len(pt) == 0 {
		err = errors.New("sealed " + kind + " is empty")
	}
	return string(pt), err
}

// LoadAppSecret reads the GitHub App an admin set up at /quark8s/admin/github; nil, nil when there is none.
func (p *pgStore) LoadAppSecret(ctx context.Context) (*appSecret, error) {
	var s appSecret
	var ct []byte
	err := p.db.QueryRow(ctx, `SELECT client_id, ciphertext FROM github_app`).Scan(&s.ClientID, &ct)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pt, err := p.box.Open(sealed.GitHubApp, "", ct)
	if err != nil {
		return nil, err
	}
	s.ClientSecret = string(pt)
	return &s, nil
}
