package main

// A minimal Prometheus HTTP API client for the Resources page (resources.go). Two read-only calls; the PromQL is always
// ours. Prometheus has no auth: NetworkPolicy admits only this gateway and Grafana (k8s/platform/network-policy).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"shared/team"
)

const promMaxBody = 64 << 20

type promClient struct {
	base string // http://host:port
	http *http.Client
	// scope fills in $team and $namespace, the label matchers that keep queries to this install's series: one
	// Prometheus holds every team's.
	scope *strings.Replacer
}

func newPromClient(rawURL string, id team.ID, namespace string) (*promClient, error) {
	if !dnsLabel.MatchString(namespace) { // it goes into PromQL
		return nil, fmt.Errorf("bad namespace %q", namespace)
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("bad PROMETHEUS_URL")
	}
	scope := strings.NewReplacer("$team", `ate_template_atespace=~"`+id.Atespace("")+`.+"`, "$namespace", `namespace="`+namespace+`"`)
	return &promClient{scope: scope, base: strings.TrimSuffix(u.String(), "/"), http: &http.Client{Timeout: 30 * time.Second}}, nil
}

// promSeries is one series of a result. values is on the range's grid (nil: no sample there); an instant query has one.
type promSeries struct {
	labels map[string]string
	values []*float64
}

type promPoint [2]any // [unix seconds, "value"], as Prometheus sends it

func (p promPoint) parse() (t float64, v *float64) {
	t, _ = p[0].(float64)
	s, _ := p[1].(string)
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) { // e.g. x/0; JSON has no NaN
		return t, nil
	}
	return t, &f
}

type promResult struct {
	Metric map[string]string `json:"metric"`
	Value  promPoint         `json:"value"`  // instant
	Values []promPoint       `json:"values"` // range
}

func (c *promClient) call(ctx context.Context, path string, form url.Values) ([]promResult, error) {
	form.Set("query", c.scope.Replace(form.Get("query")))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			Result []promResult `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, promMaxBody)).Decode(&out); err != nil {
		return nil, fmt.Errorf("prometheus: %s: %w", resp.Status, err)
	}
	if out.Status != "success" {
		return nil, fmt.Errorf("prometheus: %s", out.Error)
	}
	return out.Data.Result, nil
}

// query is the value of q now. Series without one (NaN) are left out.
func (c *promClient) query(ctx context.Context, q string) ([]promSeries, error) {
	rs, err := c.call(ctx, "/api/v1/query", url.Values{"query": {q}})
	if err != nil {
		return nil, err
	}
	var out []promSeries
	for _, r := range rs {
		if _, v := r.Value.parse(); v != nil {
			out = append(out, promSeries{r.Metric, []*float64{v}})
		}
	}
	return out, nil
}

// queryRange is q over g.
func (c *promClient) queryRange(ctx context.Context, q string, g grid) ([]promSeries, error) {
	rs, err := c.call(ctx, "/api/v1/query_range", url.Values{"query": {q}, "start": {strconv.FormatInt(g.start, 10)},
		"end": {strconv.FormatInt(g.end(), 10)}, "step": {strconv.FormatInt(g.step, 10)}})
	if err != nil {
		return nil, err
	}
	var out []promSeries
	for _, r := range rs {
		s := promSeries{r.Metric, make([]*float64, g.n)}
		for _, p := range r.Values {
			t, v := p.parse()
			if i := (int64(t) - g.start) / g.step; i >= 0 && i < int64(g.n) {
				s.values[i] = v
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// grid is the timestamps of a range query: start, start+step, ... (n of them), in unix seconds.
type grid struct {
	start, step int64
	n           int
}

func (g grid) end() int64 { return g.start + g.step*int64(g.n-1) }
