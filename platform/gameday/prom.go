package gameday

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Querier evaluates an instant PromQL query to one number (ok=false: no data).
type Querier interface {
	Query(ctx context.Context, q string) (value float64, ok bool, err error)
}

// PromQuerier talks to the platform Prometheus (ADHAR_GAMEDAY_PROMETHEUS_URL,
// default the kube-prometheus service the resilience runner uses).
type PromQuerier struct {
	URL    string
	Client *http.Client
}

func (p PromQuerier) Query(ctx context.Context, q string) (float64, bool, error) {
	u := strings.TrimRight(p.URL, "/") + "/api/v1/query?query=" + url.QueryEscape(q)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, false, err
	}
	c := p.Client
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, false, fmt.Errorf("prometheus answered %s", resp.Status)
	}
	var body struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Value [2]any `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return 0, false, err
	}
	if body.Status != "success" || len(body.Data.Result) == 0 {
		return 0, false, nil
	}
	s, _ := body.Data.Result[0].Value[1].(string)
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false, err
	}
	return v, true, nil
}

// SLIQuery is the PromQL of a steady-state indicator in namespace ns.
//
// http-availability and http-latency-p95 read Hubble's L7 HTTP metrics (Cilium
// is the platform's data path and records every request to a workload);
// ready-replicas reads kube-state-metrics; promql is the plan's own query with
// $NS replaced. Availability is a percentage, latency seconds.
func SLIQuery(s SLI, ns string) (string, error) {
	app := s.App
	switch s.Kind {
	case "http-availability":
		sel := fmt.Sprintf(`destination_namespace=%q,destination_workload=%q`, ns, app)
		return fmt.Sprintf(`100 * (1 - (sum(rate(hubble_http_requests_total{%s,status=~"5.."}[1m])) or vector(0)) / sum(rate(hubble_http_requests_total{%s}[1m])))`, sel, sel), nil
	case "http-latency-p95":
		sel := fmt.Sprintf(`destination_namespace=%q,destination_workload=%q`, ns, app)
		return fmt.Sprintf(`histogram_quantile(0.95, sum by (le) (rate(hubble_http_request_duration_seconds_bucket{%s}[1m])))`, sel), nil
	case "ready-replicas":
		return fmt.Sprintf(`sum(kube_deployment_status_replicas_ready{namespace=%q,deployment=%q}) or sum(kube_statefulset_status_replicas_ready{namespace=%q,statefulset=%q})`, ns, app, ns, app), nil
	case "promql":
		if strings.TrimSpace(s.Query) == "" {
			return "", fmt.Errorf("SLI %s is kind promql with no query", s.Name)
		}
		return strings.ReplaceAll(s.Query, "$NS", ns), nil
	}
	return "", fmt.Errorf("SLI %s has unknown kind %q", s.Name, s.Kind)
}

// Objective is a parsed ">= 99.5%" / "<= 400ms".
type Objective struct {
	Op    string
	Value float64
}

// ParseObjective reads the XRD's objective pattern; ms and s become seconds,
// % stays a percentage.
func ParseObjective(s string) (Objective, error) {
	s = strings.TrimSpace(s)
	var o Objective
	for _, op := range []string{">=", "<=", ">", "<"} {
		if strings.HasPrefix(s, op) {
			o.Op = op
			s = strings.TrimSpace(strings.TrimPrefix(s, op))
			break
		}
	}
	if o.Op == "" {
		return o, fmt.Errorf("objective %q has no comparison", s)
	}
	scale := 1.0
	switch {
	case strings.HasSuffix(s, "ms"):
		s, scale = strings.TrimSuffix(s, "ms"), 0.001
	case strings.HasSuffix(s, "s"):
		s = strings.TrimSuffix(s, "s")
	case strings.HasSuffix(s, "%"):
		s = strings.TrimSuffix(s, "%")
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return o, fmt.Errorf("objective value %q: %w", s, err)
	}
	o.Value = v * scale
	return o, nil
}

// Holds reports whether v meets the objective.
func (o Objective) Holds(v float64) bool {
	switch o.Op {
	case ">=":
		return v >= o.Value
	case "<=":
		return v <= o.Value
	case ">":
		return v > o.Value
	case "<":
		return v < o.Value
	}
	return false
}

// CriticalAlertsQuery counts critical alerts firing in a namespace.
func CriticalAlertsQuery(ns string) string {
	return fmt.Sprintf(`count(ALERTS{alertstate="firing",severity="critical",namespace=%q})`, ns)
}

// HoldsSteadyState evaluates every SLI once. A missing series is a breach in a
// preflight (nothing proves the steady state) — the reason says which.
func HoldsSteadyState(ctx context.Context, q Querier, slis []SLI, ns string) (bool, string) {
	for _, s := range slis {
		query, err := SLIQuery(s, ns)
		if err != nil {
			return false, err.Error()
		}
		obj, err := ParseObjective(s.Objective)
		if err != nil {
			return false, err.Error()
		}
		v, ok, err := q.Query(ctx, query)
		if err != nil {
			return false, fmt.Sprintf("SLI %s: %v", s.Name, err)
		}
		if !ok {
			return false, fmt.Sprintf("SLI %s has no data", s.Name)
		}
		if !obj.Holds(v) {
			return false, fmt.Sprintf("SLI %s is %.4g, objective %s", s.Name, v, s.Objective)
		}
	}
	return true, ""
}
