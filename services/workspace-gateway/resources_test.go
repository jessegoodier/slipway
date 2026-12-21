package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"shared/db/dbtest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProm answers instant queries from answers, and every range query about workspaces with one series.
type fakeProm struct {
	mu      sync.Mutex
	queries []string
	answers map[string]string // substring of the query -> result JSON, for an instant query
	oldest  time.Time         // start of the data; zero: unknown
	fail    bool
}

func (f *fakeProm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	q := r.PostForm.Get("query")
	f.mu.Lock()
	f.queries = append(f.queries, q)
	f.mu.Unlock()
	if f.fail {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"status":"error","error":"boom"}`))
		return
	}
	result := ""
	switch {
	case strings.Contains(q, "prometheus_tsdb_lowest_timestamp_seconds"):
		if !f.oldest.IsZero() {
			result = `{"metric":{},"value":[0,"` + strconv.FormatInt(f.oldest.Unix(), 10) + `"]}`
		}
	case r.URL.Path == "/api/v1/query":
		for k, v := range f.answers {
			if strings.Contains(q, k) {
				result = v
			}
		}
	case strings.Contains(q, "ate_actor_stats_"):
		result = `{"metric":{"ate_template_atespace":"acme-u-jane","persona":"base"},"values":[[` + r.PostForm.Get("start") + `,"2"],[` + r.PostForm.Get("end") + `,"NaN"]]}`
	}
	_, _ = w.Write([]byte(`{"status":"success","data":{"result":[` + result + `]}}`))
}

func resourcesGateway(t *testing.T, f *fakeProm) *gateway {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	g := newGateway("X-Forwarded-Email", newMemRegistry(nil), &fakeProv{}, 8080, nil)
	pool := dbtest.New(t)
	seedUser(t, pool, "jane")
	seedExtra(t, pool, "jane", "second", "base")
	seedExtra(t, pool, "jane", "eng", "engineering")
	g.admin = &adminSource{db: pool, bedrock: true, now: time.Now, templateDir: testTemplates}
	prom, err := newPromClient(srv.URL+"/", "acme", "slipway-acme")
	if err != nil {
		t.Fatal(err)
	}
	g.resources = newResourceSource(prom)
	g.resources.nodeUSDPerHour = map[string]float64{"r7a.4xlarge": 1.2172}
	return g
}

func getJSON(t *testing.T, g *gateway, path string, to any) int {
	t.Helper()
	rec := onboardReq(g, http.MethodGet, resourcesPath+path, "boss@example.org", "")
	if err := json.Unmarshal(rec.Body.Bytes(), to); err != nil {
		t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
	}
	return rec.Code
}

func TestResourcesAdminsOnly(t *testing.T) {
	f := &fakeProm{}
	g := resourcesGateway(t, f)
	for _, p := range []string{"", "/", ".js", "/uplot.js", "/usage.json?window=24h&view=pod-each", "/workspaces.json?window=24h", "/storage.json?window=24h"} {
		if rec := onboardReqGroups(g, http.MethodGet, resourcesPath+p, "jane@example.org", "", "quark8s_users"); rec.Code != http.StatusForbidden {
			t.Errorf("non-admin %q: %d", p, rec.Code)
		}
		if rec := onboardReq(g, http.MethodGet, resourcesPath+p, "boss@example.org", ""); rec.Code != http.StatusOK {
			t.Errorf("admin %q: %d %s", p, rec.Code, rec.Body)
		}
	}
	if rec := onboardReq(g, http.MethodGet, resourcesPath+"/nope", "boss@example.org", ""); rec.Code != http.StatusNotFound {
		t.Errorf("unknown path: %d", rec.Code)
	}
	if rec := onboardReq(g, http.MethodGet, settingsPath, "boss@example.org", ""); !strings.Contains(rec.Body.String(), `href="`+resourcesPath+`"`) {
		t.Error("no Resources link in the settings nav")
	}
	rec := onboardReq(g, http.MethodGet, resourcesPath, "boss@example.org", "")
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "script-src 'self';") {
		t.Errorf("csp %q", csp)
	}
	if b := rec.Body.String(); !strings.Contains(b, `href="`+resourcesPath+`" aria-current="page"`) || !strings.Contains(b, `src="/quark8s/admin/resources.js"`) {
		t.Error("page lacks its nav link or script")
	}
}

// Nothing from the request reaches PromQL: a window or view that isn't in the tables is refused before any query.
func TestResourcesRefusesUnknownInput(t *testing.T) {
	f := &fakeProm{}
	g := resourcesGateway(t, f)
	for _, p := range []string{"/usage.json", "/usage.json?window=24h", "/usage.json?window=1h&view=pod-each", "/storage.json?window=",
		"/usage.json?window=24h&view=" + url.QueryEscape(`pod-each) or up`), "/workspaces.json?window=" + url.QueryEscape("24h] or up[1h")} {
		var e struct{ Error string }
		if code := getJSON(t, g, p, &e); code != http.StatusBadRequest || e.Error == "" {
			t.Errorf("%s: %d %+v", p, code, e)
		}
	}
	if len(f.queries) != 0 {
		t.Errorf("queried %q", f.queries)
	}
}

func TestResourcesWithoutPrometheus(t *testing.T) {
	g := resourcesGateway(t, &fakeProm{})
	g.resources = nil
	if b := onboardReq(g, http.MethodGet, resourcesPath, "boss@example.org", "").Body.String(); !strings.Contains(b, "Prometheus isn't set up") || strings.Contains(b, "<script") {
		t.Error("page doesn't say Prometheus is missing")
	}
	var e struct{ Error string }
	if code := getJSON(t, g, "/storage.json?window=24h", &e); code != http.StatusServiceUnavailable || e.Error == "" {
		t.Errorf("data: %d %+v", code, e)
	}
	f := &fakeProm{fail: true}
	g = resourcesGateway(t, f)
	if code := getJSON(t, g, "/storage.json?window=24h", &e); code != http.StatusBadGateway || !strings.Contains(e.Error, "boom") {
		t.Errorf("failing Prometheus: %d %+v", code, e)
	}
	f.fail = false // a failure isn't cached
	if code := getJSON(t, g, "/storage.json?window=24h", &e); code != http.StatusOK {
		t.Errorf("recovered Prometheus: %d", code)
	}
}

func TestResourcesUsage(t *testing.T) {
	f := &fakeProm{}
	g := resourcesGateway(t, f)
	var d usageData
	getJSON(t, g, "/usage.json?window=90d&view=workspace-each", &d)
	if d.N < 290 || d.N > 302 || d.Step*(d.N-1) < 89*86400 || d.HistoryStart != nil || len(d.Problems) != 0 {
		t.Errorf("90d: n %d step %d history %v problems %v", d.N, d.Step, d.HistoryStart, d.Problems)
	}
	if len(d.Memory.Series) != 1 || d.Memory.Series[0].Name != "jane / base" || *d.Memory.Series[0].Values[0] != 2 || d.Memory.Series[0].Values[d.N-1] != nil {
		t.Errorf("series %+v", d.Memory.Series)
	}
	n := len(f.queries)
	getJSON(t, g, "/usage.json?window=90d&view=workspace-each", &d)
	if len(f.queries) != n {
		t.Error("not cached")
	}
	// A Prometheus younger than the window: the chart covers only what there is, finely.
	f.oldest = time.Now().Add(-time.Hour)
	getJSON(t, g, "/usage.json?window=90d&view=pod-each", &d)
	if d.HistoryStart == nil || d.Step != 60 || d.N < 55 || d.N > 62 {
		t.Errorf("young: n %d step %d history %v", d.N, d.Step, d.HistoryStart)
	}
}

func TestResourcesWorkspaces(t *testing.T) {
	row := func(space, persona, v string) string {
		return `{"metric":{"ate_template_atespace":"` + space + `","persona":"` + persona + `","node":"n1"},"value":[0,"` + v + `"]}`
	}
	f := &fakeProm{answers: map[string]string{
		"persona, node) (":        row("acme-u-jane", "base", "100"),
		"quantile_over_time(0.95": row("acme-u-jane", "base", "90"),
		"ate_actor_crashes_total": row("acme-u-gone", "base", "1"),
	}}
	g := resourcesGateway(t, f)
	var d workspacesData
	getJSON(t, g, "/workspaces.json?window=7d", &d)
	if len(d.Rows) != 3 || len(d.Problems) != 0 {
		t.Fatalf("rows %d, problems %v", len(d.Rows), d.Problems)
	}
	gone, base, eng := d.Rows[0], d.Rows[1], d.Rows[2] // by user, persona
	if gone.User != "gone" || gone.State != "deleted" || *gone.Crashes != 1 || gone.Email != "" {
		t.Errorf("gone %+v", gone)
	}
	// Two workspaces of one persona are one row, with the limit of both.
	if strings.Join(base.Names, ",") != "main,second" || base.Email != "jane@example.org" || base.State != "running" ||
		*base.MemNow != 100 || *base.MemP95 != 90 || base.Nodes[0] != "n1" || *base.MemLimit != 2*6442450944 || *base.CPULimit != 8 {
		t.Errorf("base %+v", base)
	}
	if strings.Join(eng.Names, ",") != "eng" || eng.State != "not running" || eng.MemNow != nil || eng.MemLimit == nil {
		t.Errorf("eng %+v", eng)
	}
}

func TestTopSeries(t *testing.T) {
	v := func(f float64) *float64 { return &f }
	var mem, cpu []promSeries
	for i := range 5 {
		l := map[string]string{"node": "n" + strconv.Itoa(i)}
		mem = append(mem, promSeries{l, []*float64{v(float64(i)), nil}})
		cpu = append(cpu, promSeries{l, []*float64{v(1), nil}})
	}
	fold := func(n int) (m, c []chartSeries) {
		names := topSeries(n, mem, cpu)
		return foldSeries(mem, names), foldSeries(cpu, names)
	}
	m, c := fold(5)
	if len(m) != 5 || m[0].Name != "n4" || m[4].Other || len(c) != 5 {
		t.Errorf("all fit: %+v", m)
	}
	m, c = fold(3)
	if len(m) != 3 || m[0].Name != "n4" || m[1].Name != "n3" || !m[2].Other || m[2].Count != 3 || *m[2].Values[0] != 3 || m[2].Values[1] != nil {
		t.Errorf("memory: %+v", m)
	}
	if len(c) != 3 || c[0].Name != "n4" || *c[2].Values[0] != 3 {
		t.Errorf("cpu: %+v", c)
	}
}

func TestVolumes(t *testing.T) {
	one := func(name string, v float64) promSeries {
		return promSeries{map[string]string{"persistentvolumeclaim": name}, []*float64{&v}}
	}
	size := []promSeries{one("a", 100), one("b", 100), one("unreported", 5)}
	used := []promSeries{one("a", 10), one("b", 80)}
	growth := []promSeries{one("a", -1), one("b", 10.0/86400)}
	got := volumes(size, used, growth, nil, 7*24*time.Hour)
	if len(got) != 3 || got[0].Name != "b" || got[1].Name != "a" || got[2].Used != nil {
		t.Fatalf("order %+v", got)
	}
	if d := got[0].DaysLeft; d == nil || *d < 1.99 || *d > 2.01 || got[1].DaysLeft != nil || got[2].DaysLeft != nil {
		t.Errorf("days left %v", d)
	}
	if got := volumes(size, used, growth, nil, time.Hour); got[0].DaysLeft != nil {
		t.Error("a forecast from an hour of history")
	}
}
