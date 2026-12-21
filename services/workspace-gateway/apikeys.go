package main

// Per-user API keys for agents in the workspace (Bob: bob.go, Kiro: kiro.go, OpenRouter: openrouter.go,
// Anthropic: anthropic.go, OpenAI: openai.go). Each is sealed for its kind and user (services/shared/sealed) and never
// enters the workspace: github-credential-provider opens it for atenet-egress, which puts it into the agent's requests.

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"shared/sealed"
)

type apiKeyStore interface {
	SaveKey(ctx context.Context, user, key string) error
	DeleteKey(ctx context.Context, user string) error
}

// pgAPIKeys stores one kind of key: api_keys.kind, one of sealed's *Key purposes.
type pgAPIKeys struct {
	kind string
	db   *pgxpool.Pool
	box  *sealed.Box
}

func (a *pgAPIKeys) SaveKey(ctx context.Context, user, key string) error {
	_, err := a.db.Exec(ctx, `INSERT INTO api_keys (user_id, kind, ciphertext) VALUES ($1, $2, $3)
		ON CONFLICT (user_id, kind) DO UPDATE SET ciphertext = excluded.ciphertext, saved = now()`,
		user, a.kind, a.box.Seal(a.kind, user, []byte(key)))
	return err
}

func (a *pgAPIKeys) DeleteKey(ctx context.Context, user string) error {
	_, err := a.db.Exec(ctx, `DELETE FROM api_keys WHERE user_id = $1 AND kind = $2`, user, a.kind)
	return err
}
