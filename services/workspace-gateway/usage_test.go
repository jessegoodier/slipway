package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"shared/db/dbtest"
	"strings"
	"testing"
	"time"
)

// Without bedrock-finops-proxy's tables the admin pages still run, read no Bedrock data and say why spend is missing.
func TestAdminWithoutBedrock(t *testing.T) {
	pool := dbtest.New(t)
	seedUser(t, pool, "jane")
	g := newGateway("X-Forwarded-Email", newMemRegistry(nil), &fakeProv{}, 8080, nil)
	g.admin = &adminSource{db: pool, cap: 2, defaultLimit: 10, now: time.Now}
	rec := onboardReq(g, http.MethodGet, adminPath, "boss@example.org", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	b := rec.Body.String()
	for _, want := range []string{"jane@example.org", "Bedrock is off on this cluster", `colspan="6"`} {
		if !strings.Contains(b, want) {
			t.Errorf("lacks %q", want)
		}
	}
	for _, bad := range []string{"Spend today", "Daily spend", "Today / limit", "Last Bedrock call"} {
		if strings.Contains(b, bad) {
			t.Errorf("has %q", bad)
		}
	}
	if rec := onboardReq(g, http.MethodGet, resourcesPath, "boss@example.org", ""); rec.Code != http.StatusOK {
		t.Errorf("resources: %d", rec.Code)
	}
}

func TestUsageToday(t *testing.T) {
	fixedNow := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	today := fixedNow.Format("2006-01-02")
	setup := func(t *testing.T, bedrock bool) (*gateway, *memRegistry, *fakeProm) {
		g, reg, _ := dashboardFixture(t)
		reg.ws["jane@example.org"].Bedrock, reg.ws["jane@example.org"].DailyLimitUSD = bedrock, 25
		f := &fakeProm{answers: map[string]string{
			"ate_actor_stats_memory_working_set_bytes": `{"metric":{},"value":[0,"9.75"]}`,
			"ate_actor_stats_cpu_time_seconds_total":   `{"metric":{},"value":[0,"0.57"]}`,
		}}
		srv := httptest.NewServer(f)
		t.Cleanup(srv.Close)
		prom, err := newPromClient(srv.URL, "acme", "slipway-acme")
		if err != nil {
			t.Fatal(err)
		}
		g.resources = newResourceSource(prom)
		g.resources.now = func() time.Time { return fixedNow }
		pool := dbtest.New(t)
		dbtest.Exec(t, pool, `INSERT INTO bedrock_spend VALUES ('jane', $1::text::date, 1.5)`, today)
		g.admin = &adminSource{db: pool, bedrock: true, defaultLimit: 10, now: func() time.Time { return fixedNow }}
		return g, reg, f
	}

	t.Run("prometheus and bedrock", func(t *testing.T) {
		g, _, f := setup(t, true)
		b := settingsGet(g, dashboardPath, "jane@example.org", testUsers).Body.String()
		for _, want := range []string{"Your usage today", "9.8 h", "0.57 core-hours", "$1.50", "of $25.00 daily limit", `aria-valuenow="6"`} {
			if !strings.Contains(b, want) {
				t.Errorf("lacks %q", want)
			}
		}
		for _, q := range f.queries {
			if !strings.Contains(q, `ate_template_atespace="acme-u-jane"`) {
				t.Errorf("query not scoped to jane: %s", q)
			}
		}
	})

	t.Run("default daily limit fallback", func(t *testing.T) {
		g, reg, _ := setup(t, true)
		reg.ws["jane@example.org"].DailyLimitUSD = 0
		b := settingsGet(g, dashboardPath, "jane@example.org", testUsers).Body.String()
		for _, want := range []string{"$1.50", "of $10.00 daily limit", `aria-valuenow="15"`} {
			if !strings.Contains(b, want) {
				t.Errorf("lacks %q", want)
			}
		}
	})

	t.Run("bedrock granted on extra workspace only", func(t *testing.T) {
		g, reg, _ := setup(t, false)
		reg.ws["jane@example.org"].Extras = []string{"eng"}
		reg.extras["jane#eng"] = &workspace{
			workspaceConfig: workspaceConfig{Orchestrator: "quark", Bedrock: true},
			User:            "jane", Name: "eng", Email: "jane@example.org",
			Ref: actorRef{"acme-u-jane", "eng"}, Status: statusReady, Persona: "engineering",
		}
		b := settingsGet(g, dashboardPath, "jane@example.org", testMulti).Body.String()
		for _, want := range []string{"9.8 h", "Bedrock spend", "$1.50"} {
			if !strings.Contains(b, want) {
				t.Errorf("lacks %q", want)
			}
		}
	})

	t.Run("prometheus failure still shows bedrock", func(t *testing.T) {
		g, _, f := setup(t, true)
		f.fail = true
		b := settingsGet(g, dashboardPath, "jane@example.org", testUsers).Body.String()
		if !strings.Contains(b, "Bedrock spend") || !strings.Contains(b, "$1.50") || strings.Contains(b, "core-hours") {
			t.Errorf("want bedrock spend without prometheus hours: %s", b)
		}
	})

	t.Run("database failure still shows prometheus", func(t *testing.T) {
		g, _, _ := setup(t, true)
		g.admin.db.Close()
		b := settingsGet(g, dashboardPath, "jane@example.org", testUsers).Body.String()
		if !strings.Contains(b, "9.8 h") || strings.Contains(b, "Bedrock spend") {
			t.Errorf("want prometheus hours without bedrock spend: %s", b)
		}
	})

	t.Run("no bedrock grant", func(t *testing.T) {
		g, _, _ := setup(t, false)
		b := settingsGet(g, dashboardPath, "jane@example.org", testUsers).Body.String()
		if !strings.Contains(b, "9.8 h") || strings.Contains(b, "Bedrock spend") {
			t.Errorf("want hours without spend")
		}
	})

	t.Run("nothing to show", func(t *testing.T) {
		g, _, _ := setup(t, false)
		g.resources = nil
		if b := settingsGet(g, dashboardPath, "jane@example.org", testUsers).Body.String(); strings.Contains(b, "Your usage today") {
			t.Error("empty usage card")
		}
	})

	// The atespace goes into PromQL: anything that isn't one is never queried.
	t.Run("odd atespace", func(t *testing.T) {
		g, _, f := setup(t, false)
		ws := &workspace{User: "x", Ref: actorRef{`u-x"} or up{a="`, actorName}}
		if u := g.usageToday(context.Background(), ws); u != nil || len(f.queries) != 0 {
			t.Errorf("queried %q", f.queries)
		}
	})
}

func TestNodeCost(t *testing.T) {
	usd, unpriced := nodeCost(map[string]float64{"r7a.4xlarge": 1.2172, "m7i.xlarge": 0.2016}, map[string]float64{"r7a.4xlarge": 10, "m7i.xlarge": 5, "": 3, "x1.huge": 2})
	if want := 10*1.2172 + 5*0.2016; usd < want-1e-9 || usd > want+1e-9 || unpriced != 5 {
		t.Errorf("usd %v unpriced %v", usd, unpriced)
	}
}

func TestResourcesNodeCost(t *testing.T) {
	f := &fakeProm{answers: map[string]string{
		"kube_node_labels": `{"metric":{"label_node_kubernetes_io_instance_type":"r7a.4xlarge"},"value":[0,"24"]},` +
			`{"metric":{},"value":[0,"2"]}`,
		"increase(node_cpu_seconds_total":      `{"metric":{},"value":[0,"0.35"]}`,
		"kube_pod_container_resource_requests": `{"metric":{},"value":[0,"0.62"]}`,
	}}
	g := resourcesGateway(t, f)
	var d workspacesData
	if code := getJSON(t, g, "/workspaces.json?window=24h", &d); code != http.StatusOK {
		t.Fatalf("%d", code)
	}
	if got := d.Total.NodeUSD; got < 29.21 || got > 29.22 || d.Total.NodeUnpricedHours != 2 {
		t.Errorf("node cost %+v", d.Total)
	}
	if d.Total.NodeCPUBusy == nil || *d.Total.NodeCPUBusy != 0.35 {
		t.Errorf("node cpu busy %v", d.Total.NodeCPUBusy)
	}
	if d.Total.NodeCPURequested == nil || *d.Total.NodeCPURequested != 0.62 {
		t.Errorf("node cpu requested %v", d.Total.NodeCPURequested)
	}
	var sawNodeBusy, sawNodeHours, sawNodeReq bool
	for _, q := range f.queries {
		if strings.Contains(q, "sum(increase(node_cpu_seconds_total{") && strings.Contains(q, "/ sum(increase(node_cpu_seconds_total[") {
			sawNodeBusy = true
		}
		if strings.Contains(q, "max by (node, label_node_kubernetes_io_instance_type) (kube_node_labels)") {
			sawNodeHours = true
		}
		if strings.Contains(q, "max by (namespace, pod) (kube_pod_status_phase") {
			sawNodeReq = true
		}
	}
	if !sawNodeBusy || !sawNodeHours || !sawNodeReq {
		t.Errorf("expected hardened PromQL queries (busy=%v hours=%v req=%v) in %q", sawNodeBusy, sawNodeHours, sawNodeReq, f.queries)
	}
}
