package adharplatform

// The temporal-jvm application dashboard (design 0029 §11.2 item 4) and the
// durable-worker promotion checks (§10.4) read the Temporal Java SDK's own
// meters. A query on a name the worker does not publish reads "No data" — which,
// on a panel of failures, looks exactly like a healthy worker — and a gate
// waiting for a series that never appears holds every release in test.
//
// So every worker-side name they use is checked against a REAL scrape of a
// worker (testdata/temporal-worker-metrics/metrics.txt: the
// springboot-temporal-worker template on adhar-kit / temporal-sdk 1.41.1, after
// successful, failed and task-failing workflows). The platform's own exporters
// (kube-state-metrics, cAdvisor, Argo CD, Argo Rollouts, Tempo) are not the
// worker's and are not checked here.

import (
	"regexp"
	"sort"
	"strings"
	"testing"
)

// workerMetricRe matches the metric families a Spring Boot Temporal worker
// publishes itself: the SDK's temporal_*, and Micrometer's JVM, process,
// executor and Logback binders.
var workerMetricRe = regexp.MustCompile(`\b(?:temporal|jvm|process|executor|logback|system)_[a-z0-9_]+`)

// exportedWorkerMetrics returns every series name in the fixture.
func exportedWorkerMetrics(t *testing.T) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	name := regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*`)
	for _, line := range strings.Split(string(mustReadTestdata(t, "testdata/temporal-worker-metrics/metrics.txt")), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if n := name.FindString(line); n != "" {
			out[n] = true
		}
	}
	// The fixture must hold the failure counters (the SDK creates them on the
	// first failure, so a scrape of a worker that never failed lacks them),
	// or this guard would refuse exactly the panels that matter.
	for _, must := range []string{"temporal_workflow_task_execution_failed_total", "temporal_workflow_failed_total",
		"temporal_activity_execution_failed_total", "temporal_worker_task_slots_available", "jvm_memory_used_bytes"} {
		if !out[must] {
			t.Fatalf("the fixture has no %s; it is not a scrape of a worker that failed something", must)
		}
	}
	return out
}

// usedWorkerMetrics returns the worker-side metric names in s, minus PromQL
// label names that happen to share a prefix.
func usedWorkerMetrics(s string) []string {
	seen := map[string]bool{}
	for _, n := range workerMetricRe.FindAllString(s, -1) {
		if n != "temporal_namespace" { // a label (the PodMonitor's rename, F-13), not a series
			seen[n] = true
		}
	}
	var out []string
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func TestTemporalJvmDashboardQueriesOnlyExportedMetrics(t *testing.T) {
	exported := exportedWorkerMetrics(t)
	_, d := dashboardOfType(t, "temporal-jvm")
	var all []paPanel
	_, byRow := panelsDeep(d)
	for _, ps := range byRow {
		all = append(all, ps...)
	}
	used := usedWorkerMetrics(queriesOf(all))
	temporal := 0
	for _, n := range used {
		if strings.HasPrefix(n, "temporal_") {
			temporal++
		}
		if !exported[n] {
			t.Errorf("the temporal-jvm dashboard queries %s, which a Temporal Java worker does not publish", n)
		}
	}
	if temporal < 20 {
		t.Errorf("the temporal-jvm dashboard queries %d temporal_* names; this guard is not reading it", temporal)
	}
}

// The delivery checks of a durable worker (compositions/project/local.yaml) read
// the same SDK meters: they must exist too.
func TestDurableWorkerVerificationQueriesOnlyExportedMetrics(t *testing.T) {
	exported := exportedWorkerMetrics(t)
	body := readConfigurationFile(t, "compositions", "project", "local.yaml")
	start := strings.Index(body, "A DURABLE WORKER")
	end := strings.Index(body, "{{- else if get $functions $app }}")
	if start < 0 || end < start {
		t.Fatal("the project composition has no durable-worker verification branch before the function one")
	}
	var queries strings.Builder
	for _, l := range strings.Split(body[start:end], "\n") {
		if strings.Contains(l, "query:") {
			queries.WriteString(l + "\n")
		}
	}
	used := usedWorkerMetrics(queries.String())
	if len(used) < 2 {
		t.Fatalf("the durable-worker branch queries %v; this guard is not reading it", used)
	}
	for _, n := range used {
		if !exported[n] {
			t.Errorf("the durable-worker verification queries %s, which a Temporal Java worker does not publish", n)
		}
	}
}
