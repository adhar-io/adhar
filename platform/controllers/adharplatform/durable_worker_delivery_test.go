package adharplatform

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// A durable worker (design 0029 §6.5) is an Application labelled
// adhar.io/workload: durable-worker: a Temporal worker Deployment beside the
// DurableWorker its overlays declare. It is delivered like a service, but it
// serves no traffic and has no Rollout, so three things written for HTTP
// services do not fit it: the Rollout check passes on silence, the resilience
// gate fails on "no Service named after the application" and holds it in test
// for ever, and the dashboard's golden signals have nothing to read. These hold
// the durable-worker branch of each (§10.4, §11.2 item 4).

func dwProjectDocs(t *testing.T) []map[string]any {
	t.Helper()
	project := readYAMLDocs(t, filepath.Join(fdFixtureDir, "project.yaml"))[0]
	var items []any
	for _, a := range readYAMLDocs(t, filepath.Join(fdFixtureDir, "required-applications.yaml")) {
		items = append(items, map[string]any{"resource": a})
	}
	items = append(items, map[string]any{"resource": map[string]any{
		"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Application",
		"metadata": map[string]any{"name": "orders-worker", "namespace": "adhar-system",
			"labels": map[string]any{"adhar.io/workload": "durable-worker"}},
		"spec": map[string]any{"parameters": map[string]any{"type": "worker", "project": "adhar"}},
		"status": map[string]any{"delivery": map[string]any{
			"promote": true, "image": "harbor-core.adhar-system.svc.cluster.local/library/orders-worker",
			"repoURL": "http://gitea-http.adhar-system.svc.cluster.local:3000/adhar/orders-worker.git", "path": "deploy",
		}},
	}})
	return renderGoTemplate(t, map[string]any{
		"observed":       map[string]any{"composite": map[string]any{"resource": project}},
		"extraResources": map[string]any{"applications": map[string]any{"items": items}},
	}, "compositions", "project", "local.yaml")
}

func TestADurableWorkerIsVerifiedByItsTemporalMetrics(t *testing.T) {
	docs := dwProjectDocs(t)
	const app = "orders-worker"
	for _, env := range []string{"dev", "test", "prod"} {
		at := composedManifest(docs, "AnalysisTemplate", env+"-health")
		if at == nil {
			t.Fatalf("no AnalysisTemplate %s-health", env)
		}
		metrics := map[string]map[string]any{}
		for _, m := range dig(at, "spec", "metrics").([]any) {
			mm := m.(map[string]any)
			metrics[fmt.Sprint(mm["name"])] = mm
		}
		query := func(name string) string { return fmt.Sprint(dig(metrics[name], "provider", "prometheus", "query")) }
		ens := "adhar-" + env
		pods := app + "-[a-z0-9]+-[a-z0-9]+"
		// A Deployment, not a Rollout; no Service for the runner to load.
		for _, gone := range []string{"-rollout-healthy", "-not-degraded", "-resilience", "-batchjob-healthy", "-function-healthy"} {
			if _, ok := metrics[app+gone]; ok {
				t.Errorf("%s-health has %s%s, which a durable worker passes without measuring or can never pass", env, app, gone)
			}
		}
		for name, want := range map[string]struct {
			query   []string
			success string
		}{
			app + "-pods-ready":  {[]string{fmt.Sprintf(`kube_pod_status_ready{namespace=%q,pod=~%q,condition="false"}`, ens, pods)}, "result[0] < 1"},
			app + "-no-restarts": {[]string{fmt.Sprintf(`kube_pod_container_status_restarts_total{namespace=%q,pod=~%q`, ens, pods)}, "result[0] < 1"},
			// §10.4: the slot gauge present: the worker reached its Temporal namespace and polls.
			app + "-worker-polling": {[]string{fmt.Sprintf(`count(temporal_worker_task_slots_available{namespace=%q,pod=~%q})`, ens, pods)}, "result[0] >= 1"},
			// §10.4: no workflow-task failure (the non-determinism signal) over the window.
			app + "-no-workflow-task-failures": {[]string{fmt.Sprintf(`increase(temporal_workflow_task_execution_failed_total{namespace=%q,pod=~%q}[480s])`, ens, pods), "or vector(0)"}, "result[0] < 1"},
		} {
			if _, ok := metrics[name]; !ok {
				t.Errorf("%s-health has no %s metric", env, name)
				continue
			}
			for _, w := range want.query {
				if !strings.Contains(query(name), w) {
					t.Errorf("%s-health %s does not query %s:\n%s", env, name, w, query(name))
				}
			}
			if got := dig(metrics[name], "successCondition"); got != want.success {
				t.Errorf("%s-health %s succeeds on %v, want %s", env, name, got, want.success)
			}
		}
		// "within 5 minutes": a booting JVM is not a worker that never polls.
		if d := dig(metrics[app+"-worker-polling"], "initialDelay"); d != "5m" {
			t.Errorf("%s-health %s-worker-polling starts at %v, want 5m", env, app, d)
		}
		// The others are untouched.
		if _, ok := metrics["transaction-service-rollout-healthy"]; !ok {
			t.Errorf("%s-health lost transaction-service's Rollout check", env)
		}
		if _, ok := metrics["transaction-service-resilience"]; ok != (env == "test") {
			t.Errorf("%s-health: transaction-service's gate present=%v", env, ok)
		}
	}
}

// The Application composition gives a durable worker the temporal-jvm dashboard
// whatever its template stamped: the first worker template shipped backend-jvm.
func TestADurableWorkersDashboardIsTemporalJVM(t *testing.T) {
	cm := composedDashboardConfigMap(t, "    type: worker\n", map[string]any{
		"adhar.io/workload": "durable-worker", "adhar.io/dashboard-type": "backend-jvm"})
	body, _ := dig(cm, "data", "cart.json").(string)
	var d struct {
		Description string `json:"description"`
	}
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(d.Description, "temporal-jvm dashboard") || dig(cm, "metadata", "labels", "adhar.io/dashboard-type") != "temporal-jvm" {
		t.Errorf("a durable worker got %v: %s", dig(cm, "metadata", "labels", "adhar.io/dashboard-type"), d.Description)
	}
	// Selected like a service's pods: the worker's Deployment is named after the app.
	if !strings.Contains(body, `cart-[a-z0-9]{6,10}-[a-z0-9]{5}`) {
		t.Error("the worker dashboard's pod variable does not select the Deployment's pods")
	}
}
