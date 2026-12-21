package main

// "Your usage today" on the dashboard: the signed-in user's own awake hours and CPU hours since 00:00 UTC (Prometheus,
// atelet's series for their atespace, as resources.go reads them) and, with Bedrock, today's spend against their daily
// limit (bedrock_spend). A source that is off or fails is left out; the page still renders.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

type userUsage struct {
	Prometheus           bool // AwakeHours and CPUHours were read
	AwakeHours, CPUHours float64
	Bedrock              bool // SpendUSD and LimitUSD were read
	SpendUSD, LimitUSD   float64
}

// usageToday reads ws's owner's usage since 00:00 UTC. All of the user's workspaces share one atespace and one daily
// Bedrock quota, so it is the user's total. nil when there is nothing to show.
func (g *gateway) usageToday(ctx context.Context, ws *workspace, extras ...*workspace) *userUsage {
	if ws == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	now := time.Now().UTC()
	if g.admin != nil && g.admin.now != nil {
		now = g.admin.now().UTC()
	} else if g.resources != nil && g.resources.now != nil {
		now = g.resources.now().UTC()
	}

	hasBedrock := ws.Bedrock
	for _, x := range extras {
		if x != nil && x.Bedrock {
			hasBedrock = true
			break
		}
	}

	var (
		wg                    sync.WaitGroup
		wantProm, wantBedrock bool
		awake, cpu            float64
		awakeErr, cpuErr      error
		spend                 float64
		spendErr              error
	)
	// The atespace goes into PromQL, so anything but one of this team's is refused rather than escaped.
	_, ours := g.team.UserOf(ws.Ref.atespace)
	if g.resources != nil && ours {
		wantProm = true
		// At least 5m, as atelet samples each minute; "It was running", every 2 minutes, as resources.go counts.
		over := promDur(max(int64(now.Sub(now.Truncate(24*time.Hour)).Seconds()), 300))
		sel := fmt.Sprintf(`{ate_template_atespace=%q}`, ws.Ref.atespace)
		one := func(q string) (float64, error) {
			rs, err := g.resources.prom.query(ctx, q)
			if err != nil || len(rs) != 1 { // no series: it didn't run today
				return 0, err
			}
			return *rs[0].values[0], nil
		}
		wg.Add(2)
		go func() {
			defer wg.Done()
			awake, awakeErr = one("count_over_time(sum(ate_actor_stats_memory_working_set_bytes" + sel + ")[" + over + ":2m]) / 30")
		}()
		go func() {
			defer wg.Done()
			cpu, cpuErr = one("sum(increase(ate_actor_stats_cpu_time_seconds_total" + sel + "[" + over + "])) / 3600")
		}()
	}
	a := g.admin
	if a != nil && a.bedrock && hasBedrock {
		wantBedrock = true
		day := now.Format("2006-01-02")
		wg.Add(1)
		go func() {
			defer wg.Done()
			spend, spendErr = a.spendToday(ctx, ws.User, day)
		}()
	}
	wg.Wait()

	u := &userUsage{}
	if wantProm {
		if err := errors.Join(awakeErr, cpuErr); err != nil {
			slog.Warn("usage", "user", ws.User, "err", err)
		} else {
			u.Prometheus, u.AwakeHours, u.CPUHours = true, awake, cpu
		}
	}
	if wantBedrock {
		if spendErr != nil {
			slog.Warn("usage spend", "user", ws.User, "err", spendErr)
		} else {
			u.Bedrock, u.SpendUSD, u.LimitUSD = true, spend, a.defaultLimit
			if ws.DailyLimitUSD > 0 {
				u.LimitUSD = ws.DailyLimitUSD
			}
		}
	}
	if !u.Prometheus && !u.Bedrock {
		return nil
	}
	return u
}

// spendToday is user's Bedrock spend on day (UTC), counted by bedrock-finops-proxy.
func (a *adminSource) spendToday(ctx context.Context, user, day string) (float64, error) {
	var usd float64
	err := a.db.QueryRow(ctx, `SELECT usd FROM bedrock_spend WHERE user_id = $1 AND day = $2::text::date`, user, day).Scan(&usd)
	if errors.Is(err, pgx.ErrNoRows) { // nothing spent today
		return 0, nil
	}
	return usd, err
}
