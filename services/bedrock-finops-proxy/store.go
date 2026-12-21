package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type userSettings struct {
	DailyLimitUSD   float64 // 0 = use the default
	PromptLogOptOut bool
}

type ledgerEntry struct {
	User, Actor, ActorUID, Model, RequestID, UpstreamRequestID string
	Time                                                       time.Time
	Usage                                                      usage
	CostUSD                                                    float64
	Status                                                     int
	Partial                                                    bool // client went away before invocationMetrics
}

type store interface {
	User(ctx context.Context, user string) (userSettings, error)
	Spend(ctx context.Context, user, day string) (float64, error)
	AddSpend(ctx context.Context, user, day string, usd float64) error
	Activity(ctx context.Context, actor string, delta int) error // actor: <atespace>/<name>
	Ledger(ctx context.Context, e ledgerEntry) error
	PromptLog(ctx context.Context, key string, body []byte) error
}

// pgStore keeps quotas and the ledger in the install's database, as the bedrock login (shared/db's bedrockGrants), and
// prompt logs in S3. workspace-gateway reads the same tables for its usage and admin pages, and deletes old rows.
type pgStore struct {
	db  *pgxpool.Pool
	s3  *s3.Client
	bkt string
}

func (p *pgStore) User(ctx context.Context, user string) (userSettings, error) {
	var u userSettings
	err := p.db.QueryRow(ctx, `SELECT daily_limit_usd, prompt_log_opt_out FROM users WHERE id = $1`, user).
		Scan(&u.DailyLimitUSD, &u.PromptLogOptOut)
	if errors.Is(err, pgx.ErrNoRows) {
		return userSettings{}, nil
	}
	return u, err
}

func (p *pgStore) Spend(ctx context.Context, user, day string) (float64, error) {
	var usd float64
	err := p.db.QueryRow(ctx, `SELECT usd FROM bedrock_spend WHERE user_id = $1 AND day = $2::text::date`, user, day).Scan(&usd)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return usd, err
}

func (p *pgStore) AddSpend(ctx context.Context, user, day string, usd float64) error {
	_, err := p.db.Exec(ctx, `INSERT INTO bedrock_spend (user_id, day, usd) VALUES ($1, $2::text::date, $3)
		ON CONFLICT (user_id, day) DO UPDATE SET usd = bedrock_spend.usd + excluded.usd`, user, day, usd)
	return err
}

// Activity feeds workspace-gateway's idle check: in_flight counts open Bedrock requests, last_at is the
// last start or end. A crashed pod leaks +1, so readers must treat in_flight>0 with an old last_at as stale.
func (p *pgStore) Activity(ctx context.Context, actor string, delta int) error {
	atespace, name, _ := strings.Cut(actor, "/")
	_, err := p.db.Exec(ctx, `INSERT INTO bedrock_activity (atespace, actor, in_flight, last_at) VALUES ($1, $2, $3, now())
		ON CONFLICT (atespace, actor) DO UPDATE SET in_flight = bedrock_activity.in_flight + excluded.in_flight, last_at = now()`,
		atespace, name, delta)
	return err
}

func (p *pgStore) Ledger(ctx context.Context, e ledgerEntry) error {
	_, err := p.db.Exec(ctx, `INSERT INTO bedrock_ledger (at, user_id, actor, actor_uid, model_id, request_id, upstream_request_id,
			input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, cache_write_1h_tokens, cost_usd, pricing_version, status, partial)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
		e.Time, e.User, e.Actor, e.ActorUID, e.Model, e.RequestID, e.UpstreamRequestID,
		e.Usage.Input, e.Usage.Output, e.Usage.CacheRead, e.Usage.CacheWrite, e.Usage.CacheWrite1h,
		e.CostUSD, pricingVersion, e.Status, e.Partial)
	return err
}

func (p *pgStore) PromptLog(ctx context.Context, key string, body []byte) error {
	if p.bkt == "" {
		return errors.New("prompt log bucket not configured")
	}
	_, err := p.s3.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &p.bkt, Key: &key, Body: bytes.NewReader(body), ContentType: aws.String("application/json"),
	}) // SSE-KMS comes from the bucket default
	return err
}
