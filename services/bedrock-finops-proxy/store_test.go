package main

import (
	"context"
	"testing"
	"time"

	"shared/db/dbtest"
)

func TestStore(t *testing.T) {
	st, ctx := &pgStore{db: dbtest.New(t)}, context.Background()
	const day = "2026-12-15"
	if u, err := st.User(ctx, "jane"); err != nil || u != (userSettings{}) {
		t.Errorf("no such user: %+v %v", u, err)
	}
	dbtest.Exec(t, st.db, `INSERT INTO users (id, email, daily_limit_usd, prompt_log_opt_out) VALUES ('jane', 'jane@example.com', 5, true)`)
	if u, err := st.User(ctx, "jane"); err != nil || u != (userSettings{5, true}) {
		t.Errorf("jane: %+v %v", u, err)
	}
	if usd, err := st.Spend(ctx, "jane", day); err != nil || usd != 0 {
		t.Errorf("nothing spent: %v %v", usd, err)
	}
	for _, c := range []struct {
		user, day string
		usd       float64
	}{{"jane", day, 1.5}, {"jane", day, 0.25}, {"jane", "2026-12-14", 9}, {"joe", day, 9}} {
		if err := st.AddSpend(ctx, c.user, c.day, c.usd); err != nil {
			t.Fatal(err)
		}
	}
	if usd, err := st.Spend(ctx, "jane", day); err != nil || usd != 1.75 {
		t.Errorf("spend: %v %v, want 1.75", usd, err)
	}
	for _, d := range []int{1, 1, -1} {
		if err := st.Activity(ctx, "acme-u-jane/workspace", d); err != nil {
			t.Fatal(err)
		}
	}
	if n := dbtest.Get[int](t, st.db, `SELECT in_flight FROM bedrock_activity WHERE atespace = 'acme-u-jane' AND actor = 'workspace'`); n != 1 {
		t.Errorf("in flight: %d, want 1", n)
	}
	if err := st.Ledger(ctx, ledgerEntry{User: "jane", Actor: "acme-u-jane/workspace", Model: "claude-haiku-5-5", RequestID: "r1",
		Time: time.Now(), Usage: usage{Input: 10, CacheWrite1h: 3}, CostUSD: 0.5, Status: 200}); err != nil {
		t.Fatal(err)
	}
	if n := dbtest.Get[int](t, st.db, `SELECT input_tokens + cache_write_1h_tokens FROM bedrock_ledger WHERE user_id = 'jane' AND cost_usd = 0.5`); n != 13 {
		t.Errorf("ledger tokens: %d, want 13", n)
	}
}
