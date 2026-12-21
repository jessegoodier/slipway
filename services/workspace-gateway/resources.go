package main

// Admin Resources page under /quark8s/admin/resources: CPU, memory and storage from Prometheus (PROMETHEUS_URL,
// `just monitoring`), joined with the workspaces admin.go reads. Admins only (serveAdmin checks).
//
//	/quark8s/admin/resources                  the page; static/resources.js draws it with uPlot
//	.../resources/usage.json?window=&view=     memory and CPU over time, for one of usageViews
//	.../resources/workspaces.json?window=      one row per workspace: its peaks, limits and state
//	.../resources/storage.json?window=         node disks and persistent volumes
//
// The browser picks a window and a view by name from the tables below; no request text ever reaches PromQL.
//
// One Prometheus holds every team's series, so workspace queries carry $team, and pod and volume ones $namespace
// (prometheus.go). Node and worker numbers are the whole cluster's: every team runs on the same ones.
//
// Workspace usage is atelet's (k8s/platform/monitoring/podmonitors.yaml). It labels usage with the actor's template, not
// the actor. Templates live in each user's atespace, so a series is one user and persona: two workspaces of one user with
// the same persona (extra.go) are one line and one row.

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

const (
	resourcesPath     = adminPath + "/resources"
	resourcesCacheTTL = 30 * time.Second // per replica and dataset, like adminCacheTTL
	resourcesPoints   = 300              // per chart line
	resourcesSeries   = 8                // per chart: the palette has 8 colors, so the rest become "Other"
	sparkPoints       = 40
)

var (
	//go:embed static/resources.js
	resourcesJS []byte
	//go:embed static/vendor/uPlot.iife.min.js
	uplotJS []byte
	//go:embed static/vendor/uPlot.min.css
	uplotCSS string
)

var resourceWindows = map[string]time.Duration{
	"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour, "90d": 90 * 24 * time.Hour}

// Usage expressions. %s is a range for rate(). wsLabels adds the persona label, from the template name as personaOf does.
const (
	wsLabels = `label_replace(%s, "persona", "$1", "ate_template_name", "(?:(?:t3|paperclip)-)?(?:br-)?workspace-([a-z0-9-]+)-v[0-9]+")`
	wsBy     = "ate_template_atespace, persona"
	podMem   = `container_memory_working_set_bytes{$namespace,container!=""}`
	podCPU   = `rate(container_cpu_usage_seconds_total{$namespace,container!=""}[%s])`
	nodeMem  = `node_memory_MemTotal_bytes - node_memory_MemAvailable_bytes`
	nodeCPU  = `rate(node_cpu_seconds_total{mode!~"idle|iowait|steal"}[%s])`
	// What each level has to fit into: the workers' limits for workspaces (Substrate places them by those), what the
	// scheduler may give pods, and the machines themselves.
	workerMem = `sum(kube_pod_container_resource_limits{namespace="ate-workspaces",container="worker",resource="memory"})`
	workerCPU = `sum(kube_pod_container_resource_limits{namespace="ate-workspaces",container="worker",resource="cpu"})`
	allocMem  = `sum(kube_node_status_allocatable{resource="memory"})`
	allocCPU  = `sum(kube_node_status_allocatable{resource="cpu"})`
	totalMem  = `sum(node_memory_MemTotal_bytes)`
	totalCPU  = `count(node_cpu_seconds_total{mode="idle"})`
	// Real disks only, and each once however often it is mounted.
	diskMatch = `{fstype!~"tmpfs|ramfs|vfat|efivarfs",mountpoint!~"/boot.*"}`
)

// Node hours by instance type, from kube-state-metrics' node labels (metricLabelsAllowlist in
// k8s/platform/monitoring/values.yaml), sampled every 5 minutes as for the hours a workspace ran.
// max by (node, ...) deduplicates overlapping scrapes during a kube-state-metrics rollout.
const (
	nodeHoursBy    = `sum by (label_node_kubernetes_io_instance_type) (count_over_time((max by (node, label_node_kubernetes_io_instance_type) (kube_node_labels))[%s:5m])) / 12`
	nodeCPUBusy    = `sum(increase(node_cpu_seconds_total{mode!~"idle|iowait|steal"}[%s])) / sum(increase(node_cpu_seconds_total[%s]))`
	nodeCPUReqExpr = `sum(max by (namespace, pod, container) (kube_pod_container_resource_requests{resource="cpu"}) * on (namespace, pod) group_left () (max by (namespace, pod) (kube_pod_status_phase{phase="Running"}) == 1))`
)

// nodeCost prices node hours by instance type. unpriced counts the hours of types missing from nodeUSDPerHour,
// including nodes whose type label isn't recorded.
func nodeCost(prices, hours map[string]float64) (usd, unpriced float64) {
	for t, h := range hours {
		if p, ok := prices[t]; ok {
			usd += p * h
		} else {
			unpriced += h
		}
	}
	return usd, unpriced
}

var (
	wsMem = fmt.Sprintf(wsLabels, "ate_actor_stats_memory_working_set_bytes{$team}")
	wsCPU = fmt.Sprintf(wsLabels, "rate(ate_actor_stats_cpu_time_seconds_total{$team}[%s])")
)

// usageViews is every way the usage charts can be sliced.
var usageViews = map[string]struct{ by, mem, cpu, memLimit, cpuLimit, limitName string }{
	"workspace-each":    {wsBy, wsMem, wsCPU, workerMem, workerCPU, "Worker pool limit"},
	"workspace-persona": {"persona", wsMem, wsCPU, workerMem, workerCPU, "Worker pool limit"},
	"workspace-user":    {"ate_template_atespace", wsMem, wsCPU, workerMem, workerCPU, "Worker pool limit"},
	"workspace-node":    {"node", wsMem, wsCPU, workerMem, workerCPU, "Worker pool limit"},
	"pod-each":          {"namespace, pod", podMem, podCPU, allocMem, allocCPU, "Allocatable, all nodes"},
	"pod-namespace":     {"namespace", podMem, podCPU, allocMem, allocCPU, "Allocatable, all nodes"},
	"node-each":         {"node", nodeMem, nodeCPU, totalMem, totalCPU, "Total, all nodes"},
}

// seriesName is what a chart calls the series with these labels.
func seriesName(l map[string]string) string {
	var parts []string
	for _, k := range []string{"ate_template_atespace", "persona", "namespace", "pod", "persistentvolumeclaim", "node", "device"} {
		if v := l[k]; v != "" {
			if k == "ate_template_atespace" {
				v = userLabel(v)
			}
			parts = append(parts, v)
		}
	}
	if len(parts) == 0 {
		return "(unknown)"
	}
	return strings.Join(parts, " / ")
}

// userLabel is the user in an atespace, for display: <team>-u-<user>.
func userLabel(atespace string) string {
	if _, user, ok := strings.Cut(atespace, "-u-"); ok {
		return user
	}
	return atespace
}

type resourceSource struct {
	prom *promClient
	// nodeUSDPerHour prices each node.kubernetes.io/instance-type (NODE_USD_PER_HOUR); empty: no cost estimate.
	nodeUSDPerHour map[string]float64
	now            func() time.Time
	mu             sync.Mutex
	// cached JSON by dataset, window and view: at most a few dozen keys, as each comes from the tables above
	cached map[string]cachedJSON
}

type cachedJSON struct {
	body []byte
	at   time.Time
}

func newResourceSource(prom *promClient) *resourceSource {
	return &resourceSource{prom: prom, now: time.Now, cached: map[string]cachedJSON{}}
}

// span is one request's time range.
type span struct {
	grid
	window  time.Duration // what was asked for, shortened to the history there is
	inner   int64         // resolution of the charts' subqueries, in seconds; divides step
	rate    string        // range of rate(); at least 5m, as atelet samples each minute
	history time.Time     // when Prometheus's data starts; zero: before the window
}

func promDur(sec int64) string { return fmt.Sprintf("%ds", sec) }

// window resolves a window name. A Prometheus younger than the window gets a chart of just its history, at a resolution
// to match, instead of a sliver at the right edge.
func (s *resourceSource) window(ctx context.Context, w time.Duration) (span, error) {
	now := s.now()
	out := span{window: w}
	first, err := s.prom.query(ctx, "min(prometheus_tsdb_lowest_timestamp_seconds)")
	if err != nil {
		return out, err
	}
	if len(first) == 1 {
		if t := time.Unix(int64(*first[0].values[0]), 0); now.Sub(t) < w*98/100 {
			out.history, out.window = t, max(now.Sub(t), 10*time.Minute)
		}
	}
	sec := int64(out.window.Seconds())
	step := max((sec/resourcesPoints+59)/60*60, 60)
	out.inner = max((step/36+59)/60*60, 60)
	step = (step + out.inner - 1) / out.inner * out.inner
	out.grid = grid{step: step, n: int(sec/step) + 1}
	out.start = now.Unix() - step*int64(out.n-1)
	out.rate = promDur(max(step, 300))
	return out, nil
}

func (s span) over() string { return promDur(int64(s.window.Seconds())) }

// peaks is expr's highest value in each chart step, so a short spike survives a 90-day chart.
func (s span) peaks(expr string) string {
	return fmt.Sprintf("max_over_time((%s)[%ds:%ds])", expr, s.step, s.inner)
}

// means is expr's time average in each chart step, counting no sample (a suspended workspace) as 0. Unlike peaks, which
// fall at different moments, these add up to the true total.
func (s span) means(expr string) string {
	return fmt.Sprintf("sum_over_time((%s)[%ds:%ds]) / %d", expr, s.step, s.inner, s.step/s.inner)
}

// gather runs fns at once and returns their errors by name.
type gather struct {
	wg   sync.WaitGroup
	mu   sync.Mutex
	errs map[string]error
}

func (g *gather) run(name string, f func() error) {
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		if err := f(); err != nil {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.errs == nil {
				g.errs = map[string]error{}
			}
			g.errs[name] = err
		}
	}()
}

func (g *gather) problems() []string {
	g.wg.Wait()
	var out []string
	for name, err := range g.errs {
		slog.Error("resources", "source", name, "err", err)
		out = append(out, name+": "+err.Error())
	}
	sort.Strings(out)
	return out
}

// dataset is what the three JSON answers share.
type dataset struct {
	Start, Step, N int64
	HistoryStart   *time.Time // set when Prometheus's data starts inside the window
	Problems       []string
}

func (s span) dataset() dataset {
	d := dataset{Start: s.start, Step: s.step, N: int64(s.n)}
	if !s.history.IsZero() {
		d.HistoryStart = &s.history
	}
	return d
}

type chartSeries struct {
	Name   string
	Other  bool // the sum of Count series that didn't get a color
	Count  int
	Values []*float64
}

type chart struct {
	Series []chartSeries
	Limit  []*float64
}

type usageData struct {
	dataset
	Memory, CPU chart         // Memory: peaks, for lines
	MemoryMean  []chartSeries // for the stack
	LimitName   string
}

func (s *resourceSource) usage(ctx context.Context, w time.Duration, view string) (*usageData, error) {
	sp, err := s.window(ctx, w)
	if err != nil {
		return nil, err
	}
	v := usageViews[view]
	out := &usageData{dataset: sp.dataset(), LimitName: v.limitName}
	var g gather
	var mem, mean, cpu []promSeries
	fetch := func(name, q string, to *[]promSeries) {
		g.run(name, func() (err error) { *to, err = s.prom.queryRange(ctx, q, sp.grid); return })
	}
	sum := func(expr string) string { return fmt.Sprintf("sum by (%s) (%s)", v.by, expr) }
	fetch("memory", sp.peaks(sum(v.mem)), &mem)
	fetch("memory average", sp.means(sum(v.mem)), &mean)
	fetch("cpu", sum(fmt.Sprintf(v.cpu, sp.rate)), &cpu)
	var memLimit, cpuLimit []promSeries
	fetch("memory limit", v.memLimit, &memLimit)
	fetch("cpu limit", v.cpuLimit, &cpuLimit)
	out.Problems = g.problems()
	top := topSeries(resourcesSeries, mem, cpu)
	out.Memory.Series, out.MemoryMean, out.CPU.Series = foldSeries(mem, top), foldSeries(mean, top), foldSeries(cpu, top)
	for _, l := range []struct {
		from []promSeries
		to   *[]*float64
	}{{memLimit, &out.Memory.Limit}, {cpuLimit, &out.CPU.Limit}} {
		if len(l.from) == 1 {
			*l.to = l.from[0].values
		}
	}
	return out, nil
}

// topSeries names the series a chart of n shows: those with the highest peaks (in each list relative to its largest, added
// up). When there are more, one place is left for "Other".
func topSeries(n int, lists ...[]promSeries) []string {
	score := map[string]float64{}
	for _, list := range lists {
		peaks, top := map[string]float64{}, 0.0
		for _, s := range list {
			name := seriesName(s.labels)
			for _, v := range s.values {
				if v != nil {
					peaks[name] = max(peaks[name], *v)
				}
			}
			top = max(top, peaks[name])
		}
		for name, p := range peaks {
			score[name] += p / max(top, 1e-9)
		}
	}
	var names []string
	for name := range score {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if score[names[i]] != score[names[j]] {
			return score[names[i]] > score[names[j]]
		}
		return names[i] < names[j]
	})
	if len(names) > n {
		names = names[:n-1]
	}
	return names
}

// foldSeries is the named series of list, in that order, with the rest summed into "Other".
func foldSeries(list []promSeries, names []string) []chartSeries {
	by := map[string]chartSeries{}
	other := chartSeries{Name: "Other", Other: true}
	for _, s := range list {
		name := seriesName(s.labels)
		if slices.Contains(names, name) {
			by[name] = chartSeries{Name: name, Count: 1, Values: s.values}
			continue
		}
		other.Count++
		if other.Values == nil {
			other.Values = make([]*float64, len(s.values))
		}
		for i, v := range s.values {
			if v == nil {
				continue
			}
			if other.Values[i] == nil {
				other.Values[i] = new(float64)
			}
			*other.Values[i] += *v
		}
	}
	out := []chartSeries{}
	for _, name := range names {
		if cs, ok := by[name]; ok {
			out = append(out, cs)
		}
	}
	if other.Count > 0 {
		out = append(out, other)
	}
	return out
}

// resourceRow is one user's workspaces of one persona (see the top of the file). nil: no data.
type resourceRow struct {
	User, Email, Persona string
	Names                []string // its workspaces; none: usage of one that is gone from the registry
	State, Status        string
	Nodes                []string // where it runs now
	Template             string
	Outdated             bool     // a migration is pending
	MemLimit, CPULimit   *float64 // bytes, cores
	MemNow, MemPeak      *float64
	MemP95, MemAvg       *float64 // while running
	CPUNow, CPUPeak      *float64
	CPUHours, RunHours   *float64
	Resumes, ResumeSec   *float64 // how many, and seconds each on average
	SnapshotBytes        *float64 // average
	Crashes              *float64
	Trend                []*float64 // memory, sparkPoints of them
	LastActive, SSOSeen  *time.Time // last Bedrock call, last sign-in
	Spend7d              float64
}

type workspacesData struct {
	dataset
	Rows  []*resourceRow
	Total struct {
		MemNow, MemPeak, MemLimit, CPUNow, CPUPeak, CPULimit *float64
		Workers                                              map[string]float64 // worker state -> pods
		// The nodes over the window: hours by instance type, their on-demand cost (nodeCost), and the share of their
		// CPU that was busy on average and that pods request now.
		NodeHours                     map[string]float64
		NodeUSD, NodeUnpricedHours    float64
		NodeCPUBusy, NodeCPURequested *float64
	}
}

func (s *resourceSource) workspaces(ctx context.Context, w time.Duration, g *gateway) (*workspacesData, error) {
	sp, err := s.window(ctx, w)
	if err != nil {
		return nil, err
	}
	out := &workspacesData{dataset: sp.dataset()}
	type key struct{ atespace, persona string }
	rows := map[key]*resourceRow{}
	row := func(atespace, persona string) *resourceRow {
		k := key{atespace, persona}
		if rows[k] == nil {
			rows[k] = &resourceRow{User: userLabel(atespace), Persona: persona}
		}
		return rows[k]
	}

	var ga gather
	var mu sync.Mutex // guards rows and out.Total from the goroutines
	sum := func(expr string) string { return fmt.Sprintf("sum by (%s) (%s)", wsBy, expr) }
	each := func(name, q string, set func(*resourceRow, promSeries)) {
		ga.run(name, func() error {
			rs, err := s.prom.query(ctx, q)
			mu.Lock()
			defer mu.Unlock()
			for _, r := range rs {
				set(row(r.labels["ate_template_atespace"], r.labels["persona"]), r)
			}
			return err
		})
	}
	over, mem := sp.over(), sum(wsMem)
	cpu := sum(fmt.Sprintf(wsCPU, "5m"))
	// How much a counter of rare events grew. Not increase(): that misses the first event, when the series appears at 1.
	events := func(metric string) string {
		last := "max_over_time(" + metric + "[" + over + "])"
		return sum(fmt.Sprintf(wsLabels, "("+last+" - "+metric+" offset "+over+") or "+last))
	}
	// One resolution for every window, or a longer one could show a lower peak.
	sub := "[" + over + ":2m]"
	each("memory now", fmt.Sprintf("sum by (%s, node) (%s)", wsBy, wsMem), func(r *resourceRow, v promSeries) {
		if r.MemNow == nil {
			r.MemNow = new(float64)
		}
		*r.MemNow += *v.values[0]
		r.Nodes = append(r.Nodes, v.labels["node"])
	})
	// From every sample, so exact. A workspace changes series when it migrates or moves, hence max and not sum.
	peak := fmt.Sprintf(wsLabels, "max_over_time(ate_actor_stats_memory_working_set_bytes{$team}["+over+"])")
	each("memory peak", fmt.Sprintf("max by (%s) (%s)", wsBy, peak), func(r *resourceRow, v promSeries) { r.MemPeak = v.values[0] })
	each("memory p95", "quantile_over_time(0.95, "+mem+sub+")", func(r *resourceRow, v promSeries) { r.MemP95 = v.values[0] })
	each("memory average", "avg_over_time("+mem+sub+")", func(r *resourceRow, v promSeries) { r.MemAvg = v.values[0] })
	each("cpu now", cpu, func(r *resourceRow, v promSeries) { r.CPUNow = v.values[0] })
	each("cpu peak", "max_over_time("+cpu+sub+")", func(r *resourceRow, v promSeries) { r.CPUPeak = v.values[0] })
	each("cpu hours", sum(fmt.Sprintf(wsLabels, "increase(ate_actor_stats_cpu_time_seconds_total{$team}["+over+"])"))+" / 3600", func(r *resourceRow, v promSeries) { r.CPUHours = v.values[0] })
	// "It was running", every 2 minutes.
	each("hours running", "count_over_time("+mem+sub+") / 30", func(r *resourceRow, v promSeries) { r.RunHours = v.values[0] })
	restores, saves := `ate_actor_restore_duration_seconds_%s{$team,ate_snapshot_phase="total"}`, `ate_actor_checkpoint_duration_seconds_count{$team,ate_snapshot_phase="total"}`
	each("resumes", events(fmt.Sprintf(restores, "count")), func(r *resourceRow, v promSeries) { r.Resumes = v.values[0] })
	each("resume time", events(fmt.Sprintf(restores, "sum"))+" / "+events(fmt.Sprintf(restores, "count")),
		func(r *resourceRow, v promSeries) { r.ResumeSec = v.values[0] })
	each("snapshot size", events("atelet_snapshot_size_bytes_sum{$team}")+" / "+events(saves),
		func(r *resourceRow, v promSeries) { r.SnapshotBytes = v.values[0] })
	each("crashes", events("ate_actor_crashes_total{$team}"), func(r *resourceRow, v promSeries) { r.Crashes = v.values[0] })

	total := func(name, q string, to **float64) {
		ga.run(name, func() error {
			rs, err := s.prom.query(ctx, q)
			if len(rs) == 1 {
				*to = rs[0].values[0]
			}
			return err
		})
	}
	t := &out.Total
	allCPU := "sum(" + fmt.Sprintf(wsCPU, "5m") + ")"
	total("total memory", "sum("+wsMem+")", &t.MemNow)
	total("total memory peak", "max_over_time(sum("+wsMem+")"+sub+")", &t.MemPeak)
	total("memory limit", workerMem, &t.MemLimit)
	total("total cpu", allCPU, &t.CPUNow)
	total("total cpu peak", "max_over_time("+allCPU+sub+")", &t.CPUPeak)
	total("cpu limit", workerCPU, &t.CPULimit)
	ga.run("workers", func() error {
		// Every ate-api replica reports the whole fleet.
		rs, err := s.prom.query(ctx, "sum by (ate_worker_state) (avg by (ate_worker_state, ate_workerpool_namespace, ate_workerpool_name, ate_sandbox_class) (ate_workerpool_workers))")
		t.Workers = map[string]float64{}
		for _, r := range rs {
			t.Workers[r.labels["ate_worker_state"]] = *r.values[0]
		}
		return err
	})
	ga.run("node hours", func() error {
		rs, err := s.prom.query(ctx, fmt.Sprintf(nodeHoursBy, over))
		t.NodeHours = map[string]float64{}
		for _, r := range rs {
			t.NodeHours[r.labels["label_node_kubernetes_io_instance_type"]] += *r.values[0]
		}
		t.NodeUSD, t.NodeUnpricedHours = nodeCost(s.nodeUSDPerHour, t.NodeHours)
		return err
	})
	total("node cpu busy", fmt.Sprintf(nodeCPUBusy, over, over), &t.NodeCPUBusy)
	total("node cpu requested", nodeCPUReqExpr+" / "+allocCPU, &t.NodeCPURequested)
	var trends []promSeries
	tg := grid{step: max(int64(sp.window.Seconds())/sparkPoints, 60), n: sparkPoints}
	tg.start = s.now().Unix() - tg.step*int64(tg.n-1)
	ga.run("memory trend", func() (err error) {
		trends, err = s.prom.queryRange(ctx, fmt.Sprintf("max_over_time((%s)[%ds:%ds])", mem, tg.step, min(sp.inner, tg.step)), tg)
		return
	})
	out.Problems = ga.problems()
	for _, tr := range trends {
		row(tr.labels["ate_template_atespace"], tr.labels["persona"]).Trend = tr.values
	}

	// The registry's side of each row.
	st := g.admin.stats(ctx, g)
	out.Problems = append(out.Problems, st.Problems...)
	at := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	}
	owner := map[string]*adminUser{}
	for i := range st.Users {
		u := &st.Users[i]
		owner[u.User] = u
		r := row(u.atespace, u.Persona)
		r.Names = append(r.Names, "main")
		r.State, r.Status, r.Template = u.State, u.Status, u.Template
		r.Outdated = u.Template != "" && u.CurrentTemplate != "" && u.Template != u.CurrentTemplate
		r.LastActive, r.Spend7d = at(u.LastActive), u.WeekUSD
	}
	for _, x := range st.Extras {
		if u := owner[x.User]; u != nil { // an extra workspace is in its owner's atespace
			r := row(u.atespace, x.Persona)
			r.Names = append(r.Names, x.Name)
			if r.Status == "" {
				r.Status = x.Status
			}
		}
	}
	for _, u := range owner {
		for k, r := range rows {
			if k.atespace == u.atespace {
				r.User, r.Email, r.SSOSeen = u.User, u.Email, at(u.SSOSeen)
			}
		}
	}
	for _, r := range rows {
		switch {
		case len(r.Names) == 0:
			r.State = "deleted"
		case r.State == "" && r.MemNow != nil: // an extra workspace: admin.go doesn't read its actor
			r.State = "running"
		case r.State == "":
			r.State = "not running"
		}
		r.MemLimit, r.CPULimit = personaLimits(g.admin.templateDir, r.Persona, max(len(r.Names), 1))
		out.Rows = append(out.Rows, r)
	}
	sort.Slice(out.Rows, func(i, j int) bool {
		a, b := out.Rows[i], out.Rows[j]
		if a.User != b.User {
			return a.User < b.User
		}
		return a.Persona < b.Persona
	})
	return out, nil
}

// personaLimits is the memory and CPU n workspaces of persona may use, by the template it pins now.
func personaLimits(dir, persona string, n int) (mem, cpu *float64) {
	if !personaName.MatchString(persona) { // it becomes a file name
		return nil, nil
	}
	t, err := loadProto[ateapi.ActorTemplate](templatePath(dir, persona))
	if err != nil { // a persona that is gone
		return nil, nil
	}
	l := t.GetResources().GetLimits()
	if b := float64(l.GetMemoryBytes()) * float64(n); b > 0 {
		mem = &b
	}
	if c := float64(l.GetCpuMillicores()) / 1000 * float64(n); c > 0 {
		cpu = &c
	}
	return mem, cpu
}

// volume is a node's disk or a persistent volume claim.
type volume struct {
	Name       string
	Used, Size *float64   // bytes; Used nil: the volume's driver doesn't report it (kind's local-path)
	PerDay     *float64   // bytes a day, the trend over the window
	DaysLeft   *float64   // until full at that rate; nil: not growing, or under a day of history
	Values     []*float64 // percent used
}

type storageData struct {
	dataset
	Disks, Volumes []*volume
}

func (s *resourceSource) storage(ctx context.Context, w time.Duration) (*storageData, error) {
	sp, err := s.window(ctx, w)
	if err != nil {
		return nil, err
	}
	out := &storageData{dataset: sp.dataset()}
	var g gather
	// read fills a list from queries for its size, used and growth, grouped by the same labels.
	read := func(kind string, sizeQ, usedQ, growthQ string, done func([]*volume)) {
		var size, used, growth, trend []promSeries
		var in gather
		fetch := func(name, q string, to *[]promSeries) {
			in.run(name, func() (err error) { *to, err = s.prom.query(ctx, q); return })
		}
		g.run(kind, func() error {
			fetch("size", sizeQ, &size)
			fetch("used", usedQ, &used)
			fetch("growth", growthQ, &growth)
			in.run("trend", func() (err error) {
				trend, err = s.prom.queryRange(ctx, "100 * ("+usedQ+") / ("+sizeQ+")", sp.grid)
				return
			})
			probs := in.problems()
			done(volumes(size, used, growth, trend, sp.window))
			if len(probs) > 0 {
				return fmt.Errorf("%s", strings.Join(probs, "; "))
			}
			return nil
		})
	}
	avail, size := "node_filesystem_avail_bytes"+diskMatch, "node_filesystem_size_bytes"+diskMatch
	by := "max by (node, device) (%s)"
	read("node disks", fmt.Sprintf(by, size), fmt.Sprintf(by, size+" - "+avail),
		fmt.Sprintf(by, "-deriv("+avail+"["+sp.over()+"])"), func(v []*volume) { out.Disks = v })
	// The kubelet reports the real size and use of CSI volumes; for others there is only what the claim asked for.
	byPVC := "max by (namespace, persistentvolumeclaim) (%s)"
	read("volumes", fmt.Sprintf(byPVC, "kubelet_volume_stats_capacity_bytes{$namespace}")+" or "+fmt.Sprintf(byPVC, "kube_persistentvolumeclaim_resource_requests_storage_bytes{$namespace}"),
		fmt.Sprintf(byPVC, "kubelet_volume_stats_used_bytes{$namespace}"), fmt.Sprintf(byPVC, "deriv(kubelet_volume_stats_used_bytes{$namespace}["+sp.over()+"])"),
		func(v []*volume) { out.Volumes = v })
	out.Problems = g.problems()
	return out, nil
}

// volumes joins one volume per size series with the others, fullest first.
func volumes(size, used, growth, trend []promSeries, window time.Duration) []*volume {
	out, by := []*volume{}, map[string]*volume{}
	for _, s := range size {
		v := &volume{Name: seriesName(s.labels), Size: s.values[0]}
		out, by[v.Name] = append(out, v), v
	}
	for _, s := range used {
		if v := by[seriesName(s.labels)]; v != nil {
			v.Used = s.values[0]
		}
	}
	for _, s := range trend {
		if v := by[seriesName(s.labels)]; v != nil {
			v.Values = s.values
		}
	}
	for _, s := range growth {
		v := by[seriesName(s.labels)]
		if v == nil || v.Used == nil || window < 24*time.Hour { // too short to call a trend
			continue
		}
		perDay := *s.values[0] * 86400
		v.PerDay = &perDay
		if perDay > 0 {
			left := max(*v.Size-*v.Used, 0) / perDay
			v.DaysLeft = &left
		}
	}
	pct := func(v *volume) float64 {
		if v.Used == nil || *v.Size == 0 {
			return -1
		}
		return *v.Used / *v.Size
	}
	sort.Slice(out, func(i, j int) bool {
		if pct(out[i]) != pct(out[j]) {
			return pct(out[i]) > pct(out[j])
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// serveResources answers everything under resourcesPath. serveAdmin has checked that the request is an admin's GET.
func (g *gateway) serveResources(w http.ResponseWriter, r *http.Request) {
	script := func(body []byte) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(body)
	}
	switch r.URL.Path {
	case resourcesPath, resourcesPath + "/":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'self'; connect-src 'self'")
		if err := resourcesPage.Execute(w, g.resources != nil); err != nil {
			slog.Error("resources page", "err", err)
		}
	case resourcesPath + ".js":
		script(resourcesJS)
	case resourcesPath + "/uplot.js":
		w.Header().Set("Cache-Control", "private, max-age=86400")
		script(uplotJS)
	case resourcesPath + "/usage.json", resourcesPath + "/workspaces.json", resourcesPath + "/storage.json":
		g.serveResourceData(w, r)
	default:
		page(w, http.StatusNotFound, "Not found.")
	}
}

func (g *gateway) serveResourceData(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"Error": msg})
	}
	s := g.resources
	if s == nil {
		fail(http.StatusServiceUnavailable, "Prometheus is not set up (PROMETHEUS_URL).")
		return
	}
	kind, window, view := strings.TrimPrefix(r.URL.Path, resourcesPath+"/"), r.URL.Query().Get("window"), ""
	span, ok := resourceWindows[window]
	if kind == "usage.json" && ok {
		view = r.URL.Query().Get("view")
		_, ok = usageViews[view]
	}
	if !ok {
		fail(http.StatusBadRequest, "Unknown window or view.")
		return
	}

	key := kind + " " + window + " " + view
	s.mu.Lock()
	c, hit := s.cached[key]
	s.mu.Unlock()
	if !hit || s.now().Sub(c.at) >= resourcesCacheTTL {
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		var data any
		var problems []string
		var err error
		switch kind {
		case "usage.json":
			d, e := s.usage(ctx, span, view)
			if data, err = d, e; e == nil {
				problems = d.Problems
			}
		case "workspaces.json":
			d, e := s.workspaces(ctx, span, g)
			if data, err = d, e; e == nil {
				problems = d.Problems
			}
		case "storage.json":
			d, e := s.storage(ctx, span)
			if data, err = d, e; e == nil {
				problems = d.Problems
			}
		}
		if err != nil {
			slog.Error("resources", "dataset", key, "err", err)
			fail(http.StatusBadGateway, "Prometheus did not answer: "+err.Error())
			return
		}
		var buf bytes.Buffer
		if err := json.NewEncoder(&buf).Encode(data); err != nil {
			fail(http.StatusInternalServerError, err.Error())
			return
		}
		c = cachedJSON{buf.Bytes(), s.now()}
		if len(problems) == 0 { // a partial read is shown once, not cached
			s.mu.Lock()
			s.cached[key] = c
			s.mu.Unlock()
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(c.body)
}

var resourcesPage = template.Must(template.New("resources").Parse(pageHead + `<title>Resources · quark8s admin</title>
<style>` + uplotCSS + adminTableCSS + `
.admin{display:grid;grid-template-columns:minmax(0,1fr);gap:32px}.admin section{margin:0}.admin section>h2{margin:0}
.wrap.wide{max-width:1440px}
.bar{position:sticky;top:0;z-index:20;display:flex;flex-wrap:wrap;align-items:center;gap:12px;margin:0 -8px 24px;padding:12px 8px;background:var(--bg);border-bottom:1px solid var(--border-muted)}
.head{display:flex;flex-wrap:wrap;align-items:center;gap:8px 12px;margin-bottom:16px}.head h2{font-size:20px;font-weight:400;margin:0 auto 0 0}
.head select,.head input[type=search]{padding:4px 10px;font-size:13px}.head input[type=search]{width:200px}
.head label{display:flex;align-items:center;gap:8px;margin:0;font-weight:400;font-size:13px;color:var(--fg-muted)}
.head .btn{padding:3px 12px;font-size:13px}
.seg{display:inline-flex;border:1px solid var(--border);border-radius:6px;overflow:hidden}
.seg button{font:500 13px/20px var(--font);color:var(--fg);background:var(--bg-subtle);border:0;border-left:1px solid var(--border);padding:4px 14px;cursor:pointer}
.seg button:first-child{border-left:0}.seg button:hover{background:#21262d}
.seg button[aria-pressed=true]{background:rgba(68,147,248,.2);color:#79c0ff}
.seg button:focus-visible,th button:focus-visible,.legend button:focus-visible{outline:2px solid var(--accent);outline-offset:-2px}
.kpis{display:grid;grid-template-columns:repeat(auto-fit,minmax(13rem,1fr));gap:12px}
.kpi .label{color:var(--fg-muted);font-size:12px;font-weight:600}.kpi .value{font-size:24px;font-weight:600;margin-top:4px}
.kpi .value small{font-size:14px;font-weight:400;color:var(--fg-muted)}.kpi .sub{color:var(--fg-muted);font-size:12px}
.meter{height:6px;background:rgba(68,147,248,.18);border-radius:3px;margin-top:8px;overflow:hidden}.meter>span{display:block;height:100%;background:var(--accent);border-radius:3px}
.meter.warn{background:rgba(210,153,34,.2)}.meter.warn>span{background:var(--attention)}.meter.bad{background:rgba(248,81,73,.2)}.meter.bad>span{background:var(--danger)}
.cols{display:grid;grid-template-columns:1fr 1fr;gap:16px}@media (max-width:960px){.cols{grid-template-columns:1fr}}
.cols>.card{min-width:0}.card h3{font-size:14px;font-weight:600;margin:0}.card h3+p{margin:0 0 8px;color:var(--fg-muted);font-size:12px}
.plot{position:relative;min-height:260px}.plot .empty{position:absolute;inset:0;display:grid;place-items:center;color:var(--fg-muted);text-align:center;padding:0 16px}
.u-legend{display:none}.uplot{font-family:var(--font)}.u-select{background:rgba(68,147,248,.15)}
.u-hz .u-cursor-x,.u-hz .u-cursor-y{border-color:#6e7681}
.tip{position:absolute;z-index:15;pointer-events:none;min-width:150px;max-width:320px;padding:8px 10px;background:#010409;border:1px solid var(--border);border-radius:6px;font-size:12px;box-shadow:0 8px 24px rgba(1,4,9,.6)}
.tip .when{color:var(--fg-muted);margin-bottom:4px;white-space:nowrap}.tip div.r{display:flex;align-items:center;gap:8px;white-space:nowrap}
.tip b{min-width:64px;text-align:right;font-variant-numeric:tabular-nums}.tip .nm{color:var(--fg-muted);overflow:hidden;text-overflow:ellipsis}
.key{flex:none;width:12px;height:3px;border-radius:2px}
.legend{display:flex;flex-wrap:wrap;gap:4px;margin-top:12px}
.legend button{display:inline-flex;align-items:center;gap:8px;font:12px/20px var(--font);color:var(--fg);background:none;border:1px solid transparent;border-radius:6px;padding:1px 8px;cursor:pointer;max-width:100%}
.legend button:hover{background:rgba(177,186,196,.12)}.legend button[aria-pressed=false]{color:var(--fg-muted);text-decoration:line-through}.legend button[aria-pressed=false] .key{opacity:.3}
.busy{opacity:.5;transition:opacity .15s}
th{white-space:nowrap}th button{font:600 12px/18px var(--font);color:inherit;background:none;border:0;padding:0;cursor:pointer}th button:hover{color:var(--fg)}
th[aria-sort] button{color:var(--fg)}td{white-space:nowrap}.note{align-self:center;font-size:12px;color:var(--fg-muted);padding:1px 8px}tbody tr:hover td{background:rgba(177,186,196,.06)}
#ws td:first-child,#ws th:first-child{position:sticky;left:0;background:var(--bg-subtle);z-index:1}#ws tbody tr:hover td:first-child{background:#1c2128}
td .meter{width:88px;margin:5px 0 0 auto;height:4px}.spark{display:block}
.pill.running{color:var(--success)}.pill.suspended,.pill.not{color:var(--fg-muted)}#ws td{vertical-align:middle}.pill.ok{color:var(--fg-muted)}.pill.near{color:var(--danger)}.pill.watch{color:var(--attention)}.pill.roomy{color:var(--accent)}.pill.crashed{color:var(--danger)}
details.menu{position:relative}details.menu>summary{list-style:none}details.menu>summary::-webkit-details-marker{display:none}
.colmenu{position:absolute;z-index:30;top:calc(100% + 4px);right:0;min-width:15rem;max-height:24rem;overflow:auto;padding:8px 12px;background:var(--bg-subtle);border:1px solid var(--border);border-radius:6px;box-shadow:0 8px 24px rgba(1,4,9,.6)}
.colmenu label{padding:4px 0;color:var(--fg);cursor:pointer}
.vols{margin-top:12px}.vols td{padding:6px 8px;font-size:13px}.vols tr:last-child td{border-bottom:0}.vols td:first-child{white-space:normal;overflow-wrap:anywhere}
@media (max-width:760px){.vols tr{display:flex;flex-wrap:wrap;justify-content:space-between;border-bottom:1px solid var(--border-muted)}.vols td{border:0}.vols td:first-child{flex:1 0 100%}}
.problems{border-color:rgba(248,81,73,.4);color:#ffdcd7}[hidden]{display:none!important}
</style>` + adminBar(resourcesPath) + `
<h1>Resources</h1>
{{if not .}}<div class="flash err" role="alert">Prometheus isn't set up, so there is nothing to show. Set <code>PROMETHEUS_URL</code> on
workspace-gateway and install it with <code>just monitoring</code> (kind: <code>just kind-monitoring</code>).</div>{{else}}
<div class="bar"><div class="seg" id="window" role="group" aria-label="Time window">
<button type="button" data-v="24h">24h</button><button type="button" data-v="7d">7d</button><button type="button" data-v="30d">30d</button><button type="button" data-v="90d">90d</button></div>
<span class="muted small" id="history"></span><span class="muted small" id="updated" style="margin-left:auto" aria-live="polite"></span>
<button class="btn" type="button" id="refresh" style="padding:3px 12px;font-size:13px">Refresh</button></div>
<div class="admin">
<div class="card problems" id="problems" role="alert" hidden></div>
<section class="kpis" id="kpis" aria-label="Summary"></section>

<section id="usage"><div class="head"><h2>Usage</h2>
<div class="seg" id="level" role="group" aria-label="Show"><button type="button" data-v="workspace">Workspaces</button><button type="button" data-v="pod">Pods</button><button type="button" data-v="node">Nodes</button></div>
<label>Aggregate by <select id="group"></select></label>
<div class="seg" id="style" role="group" aria-label="Chart style"><button type="button" data-v="stacked">Stacked</button><button type="button" data-v="lines">Lines</button></div>
<label><input type="checkbox" id="limit"> Show capacity</label></div>
<div class="cols"><div class="card"><h3>Memory</h3><p id="memnote">Working set</p><div class="plot" id="mem"></div></div>
<div class="card"><h3>CPU</h3><p>Cores, average over each interval</p><div class="plot" id="cpu"></div></div></div>
<div class="legend" id="legend" aria-label="Series"></div>
<p class="muted small" style="margin:8px 0 0">Drag across a chart to zoom, double-click to reset. A suspended workspace uses nothing: a gap in its line.</p></section>

<section><div class="head"><h2>Workspaces</h2>
<input id="q" type="search" placeholder="Filter…" aria-label="Filter workspaces">
<label>Aggregate by <select id="agg"><option value="">Nothing</option><option value="persona">Persona</option><option value="user">User</option><option value="node">Node</option><option value="state">State</option></select></label>
<details class="menu"><summary class="btn">Columns</summary><div class="colmenu" id="colmenu"></div></details>
<button class="btn" type="button" id="csv">CSV</button></div>
<div class="card"><div class="scroll"><table id="ws"><thead></thead><tbody></tbody></table></div></div></section>

<section><div class="head"><h2>Storage</h2></div>
<div class="cols"><div class="card"><h3>Node disks</h3><p>Percent used</p><div class="plot" id="disks"></div><table class="vols" id="disklist"></table></div>
<div class="card"><h3>Persistent volumes</h3><p>Percent used</p><div class="plot" id="pvcs"></div><table class="vols" id="pvclist"></table></div></div></section>
</div>
<script src="` + resourcesPath + `/uplot.js" defer></script><script src="` + resourcesPath + `.js" defer></script>{{end}}` + pageEnd))
