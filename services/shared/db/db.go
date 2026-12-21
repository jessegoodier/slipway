// Package db opens an install's Postgres database, keeps its schema current and says which login may do what.
package db

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Keep is how long log rows live: the request log and the Bedrock ledger.
const Keep = 90 * 24 * time.Hour

// Open connects with libpq's environment variables (PGHOST, PGUSER, PGPASSWORD, PGDATABASE, PGSSLMODE, PGSSLROOTCERT),
// which the chart sets. It retries for a minute, as Postgres may be starting alongside.
func Open(ctx context.Context) (*pgxpool.Pool, error) {
	if os.Getenv("PGHOST") == "" {
		return nil, errors.New("PGHOST is required")
	}
	cfg, err := pgxpool.ParseConfig("")
	if err != nil {
		return nil, errors.New("bad PG* environment variables") // pgx's error can quote the password
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	for try := 0; ; try++ {
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = pool.Ping(c)
		cancel()
		if err == nil {
			return pool, nil
		}
		if try == 30 || ctx.Err() != nil {
			pool.Close()
			return nil, fmt.Errorf("postgres: %w", err)
		}
		time.Sleep(2 * time.Second)
	}
}

// Roles are the logins beside the gateway's own, which owns the schema. Empty: not used.
type Roles struct{ Credentials, SSH, Bedrock string }

// grant is one thing a login may do. An empty columns means the whole table.
type grant struct{ privilege, columns, table string }

// Every privilege the other logins have: nothing else, and no login but the gateway's can change the schema.
var (
	// github-credential-provider hands out users' tokens and keys, and refreshes GitHub tokens.
	credentialsGrants = []grant{
		{"SELECT", "", "api_keys"},
		{"SELECT", "", "github_app"},
		{"SELECT", "", "github_tokens"},
		{"UPDATE", "ciphertext, access_exp, refresh_exp, version, lease_until, status, updated", "github_tokens"},
	}
	// The SSH gateway reads who may connect where. It is reachable from outside without SSO, so it changes nothing and
	// sees no sealed value.
	sshGrants = []grant{
		{"SELECT", "", "users"},
		{"SELECT", "", "workspaces"},
		{"SELECT", "", "ssh_groups_off"},
		{"SELECT", "subject, manual_fingerprints, github_pull, github_fingerprints, total, updated, synced, pending", "ssh_keys"},
		{"SELECT", "user_id, kind, saved", "api_keys"},
		{"SELECT", "user_id, login, github_id", "github_tokens"},
	}
	// bedrock-finops-proxy reads a user's limit and records spend.
	bedrockGrants = []grant{
		{"SELECT", "id, daily_limit_usd, prompt_log_opt_out", "users"},
		{"SELECT, INSERT, UPDATE", "", "bedrock_spend"},
		{"SELECT, INSERT, UPDATE", "", "bedrock_activity"},
		{"INSERT", "", "bedrock_ledger"},
	}
)

// Any number unique to slipway: gateway replicas starting together migrate one after another.
const migrateLock = 7233001

// Migrate brings the schema up to date, then sets each login's privileges to exactly the grants above.
func Migrate(ctx context.Context, pool *pgxpool.Pool, roles Roles) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrateLock); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version integer PRIMARY KEY, applied timestamptz NOT NULL DEFAULT now())`); err != nil {
			return err
		}
		var have int
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM schema_migrations`).Scan(&have); err != nil {
			return err
		}
		files, err := fs.Glob(migrations, "migrations/*.sql")
		if err != nil {
			return err
		}
		slices.Sort(files)
		for _, f := range files {
			num, _, _ := strings.Cut(strings.TrimPrefix(f, "migrations/"), "_")
			v, err := strconv.Atoi(num)
			if err != nil {
				return fmt.Errorf("%s: name starts with no number", f)
			}
			if v <= have {
				continue
			}
			sql, err := migrations.ReadFile(f)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("%s: %w", f, err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, v); err != nil {
				return err
			}
		}
		return applyGrants(ctx, tx, roles)
	})
}

func applyGrants(ctx context.Context, tx pgx.Tx, roles Roles) error {
	var schema string
	if err := tx.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		return err
	}
	in := pgx.Identifier{schema}.Sanitize()
	for _, r := range []struct {
		role   string
		grants []grant
	}{{roles.Credentials, credentialsGrants}, {roles.SSH, sshGrants}, {roles.Bedrock, bedrockGrants}} {
		if r.role == "" {
			continue
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_roles WHERE rolname = $1)`, r.role).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("postgres role %q does not exist", r.role)
		}
		role := pgx.Identifier{r.role}.Sanitize()
		stmts := []string{
			"REVOKE ALL ON ALL TABLES IN SCHEMA " + in + " FROM " + role,
			"GRANT USAGE ON SCHEMA " + in + " TO " + role,
		}
		for _, g := range r.grants {
			p := g.privilege
			if g.columns != "" {
				p += " (" + g.columns + ")"
			}
			stmts = append(stmts, "GRANT "+p+" ON "+g.table+" TO "+role)
		}
		for _, s := range stmts {
			if _, err := tx.Exec(ctx, s); err != nil {
				return fmt.Errorf("%s: %w", s, err)
			}
		}
	}
	return nil
}

// Purge deletes log rows older than Keep and counters nothing reads any more.
func Purge(ctx context.Context, pool *pgxpool.Pool, now time.Time) error {
	for _, s := range []struct {
		sql    string
		before time.Time
	}{
		{`DELETE FROM requests WHERE at < $1`, now.Add(-Keep)},
		{`DELETE FROM bedrock_ledger WHERE at < $1`, now.Add(-Keep)},
		{`DELETE FROM bedrock_spend WHERE day < $1`, now.Add(-48 * time.Hour)},
		{`DELETE FROM bedrock_activity WHERE last_at < $1`, now.Add(-24 * time.Hour)},
	} {
		if _, err := pool.Exec(ctx, s.sql, s.before); err != nil {
			return err
		}
	}
	return nil
}

// Time is a nullable column's value, the zero time for NULL.
type Time struct{ time.Time }

// Scan implements sql.Scanner.
func (t *Time) Scan(v any) error {
	switch v := v.(type) {
	case nil:
		t.Time = time.Time{}
	case time.Time:
		t.Time = v
	default:
		return fmt.Errorf("not a time: %T", v)
	}
	return nil
}

// OrNull is t as a parameter: NULL for the zero time.
func OrNull(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
