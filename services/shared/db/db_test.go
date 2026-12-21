package db_test

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"shared/db"
	"shared/db/dbtest"
)

func TestMigrateTwiceAtOnce(t *testing.T) {
	pool := dbtest.New(t) // migrated once already
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Go(func() { errs[i] = db.Migrate(context.Background(), pool, db.Roles{}) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(context.Background(), pool, db.Roles{SSH: "nobody_has_this_role"}); err == nil {
		t.Error("a missing role must stop the gateway")
	}
}

// Every login against the statements it must and must not be able to run.
func TestGrants(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	suffix := strings.ToLower(rand.Text()[:10]) // roles are shared by the whole server
	roles := db.Roles{Credentials: "cred_" + suffix, SSH: "ssh_" + suffix, Bedrock: "bedrock_" + suffix}
	for _, r := range []string{roles.Credentials, roles.SSH, roles.Bedrock} {
		dbtest.Exec(t, pool, "CREATE ROLE "+r)
		t.Cleanup(func() {
			dbtest.Exec(t, pool, "DROP OWNED BY "+r)
			dbtest.Exec(t, pool, "DROP ROLE "+r)
		})
	}
	dbtest.Exec(t, pool, "GRANT DELETE ON users TO "+roles.SSH) // left over from something: Migrate takes it away
	if err := db.Migrate(ctx, pool, roles); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		role, sql string
		ok        bool
	}{
		{roles.Credentials, "SELECT ciphertext FROM api_keys", true},
		{roles.Credentials, "SELECT ciphertext FROM github_app", true},
		{roles.Credentials, "UPDATE github_tokens SET ciphertext = '', version = version + 1, lease_until = NULL", true},
		{roles.Credentials, "UPDATE github_tokens SET user_id = 'x'", false},
		{roles.Credentials, "UPDATE api_keys SET ciphertext = ''", false},
		{roles.Credentials, "SELECT * FROM users", false},
		{roles.Credentials, "SELECT * FROM ssh_keys", false},
		{roles.Credentials, "CREATE TABLE x (y int)", false},

		{roles.SSH, "SELECT * FROM users", true},
		{roles.SSH, "SELECT * FROM workspaces", true},
		{roles.SSH, "SELECT manual_fingerprints FROM ssh_keys", true},
		{roles.SSH, "SELECT ciphertext FROM ssh_keys", false},
		{roles.SSH, "SELECT saved FROM api_keys", true},
		{roles.SSH, "SELECT ciphertext FROM api_keys", false},
		{roles.SSH, "SELECT login FROM github_tokens", true},
		{roles.SSH, "SELECT ciphertext FROM github_tokens", false},
		{roles.SSH, "SELECT * FROM github_app", false},
		{roles.SSH, "UPDATE users SET ssh_access = 'on'", false},
		{roles.SSH, "DELETE FROM users", false},

		{roles.Bedrock, "SELECT daily_limit_usd FROM users", true},
		{roles.Bedrock, "SELECT email FROM users", false},
		{roles.Bedrock, "INSERT INTO bedrock_spend VALUES ('jane', now(), 1) ON CONFLICT (user_id, day) DO UPDATE SET usd = bedrock_spend.usd + 1", true},
		{roles.Bedrock, "SELECT * FROM bedrock_ledger", false},
		{roles.Bedrock, "UPDATE users SET daily_limit_usd = 1000", false},
		{roles.Bedrock, "SELECT * FROM api_keys", false},
	} {
		err := as(ctx, pool, c.role, c.sql)
		var pg *pgconn.PgError
		denied := errors.As(err, &pg) && pg.Code == "42501"
		if c.ok && err != nil || !c.ok && !denied {
			t.Errorf("%s: %s: %v, want ok %v", strings.TrimSuffix(c.role, suffix), c.sql, err, c.ok)
		}
	}
}

func as(ctx context.Context, pool *pgxpool.Pool, role, sql string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+pgx.Identifier{role}.Sanitize()); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, sql)
	return err
}

func TestPurge(t *testing.T) {
	pool := dbtest.New(t)
	now := time.Now()
	for _, age := range []time.Duration{time.Hour, db.Keep + time.Hour} {
		dbtest.Exec(t, pool, `INSERT INTO requests (at, user_id, email, action, result) VALUES ($1, 'jane', 'j@x', 'create', 'ok')`, now.Add(-age))
		dbtest.Exec(t, pool, `INSERT INTO bedrock_spend VALUES ('jane', $1, 1)`, now.Add(-age))
		dbtest.Exec(t, pool, `INSERT INTO bedrock_activity VALUES ($1, 'workspace', 1, $2)`, age.String(), now.Add(-age))
	}
	if err := db.Purge(context.Background(), pool, now); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"requests", "bedrock_spend", "bedrock_activity"} {
		if n := dbtest.Get[int](t, pool, "SELECT count(*) FROM "+table); n != 1 {
			t.Errorf("%s has %d rows, want the fresh one", table, n)
		}
	}
}
