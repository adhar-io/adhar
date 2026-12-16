/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

// The durable-workflow scorecard signals (§11.7, T5-4) live in the scorecards
// package as a script; this runs that script END TO END — temporal.sh with
// kubectl and curl replaced by stubs serving fixtures — so the collection, the
// PromQL-to-input transform and temporal.jq are all exercised together.

const scorecardManifest = "../../stack/packages/application/adhar-scorecards/manifests/temporal-signals.yaml"

func scorecardScripts(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile(scorecardManifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range strings.Split(string(b), "\n---") {
		var m struct {
			Kind     string                `json:"kind"`
			Metadata struct{ Name string } `json:"metadata"`
			Data     map[string]string     `json:"data"`
		}
		if yaml.Unmarshal([]byte(d), &m) == nil && m.Kind == "ConfigMap" && m.Metadata.Name == "adhar-scorecard-temporal-script" {
			return m.Data
		}
	}
	t.Fatal("no adhar-scorecard-temporal-script ConfigMap")
	return nil
}

type signal struct {
	Name       string  `json:"name"`
	Category   string  `json:"category"`
	Applicable bool    `json:"applicable"`
	Score      float64 `json:"score"`
	Detail     string  `json:"detail"`
}

// runTemporalSignals runs temporal.sh against fixtures; prom false makes every
// Prometheus query fail.
func runTemporalSignals(t *testing.T, prom bool) map[string]map[string]signal {
	t.Helper()
	for _, bin := range []string{"jq", "bash"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not installed")
		}
	}
	dir := t.TempDir()
	scripts := scorecardScripts(t)
	for k, v := range scripts {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	ago := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	day := 24 * time.Hour
	fx := map[string]string{
		"dw": fmt.Sprintf(`{"items":[
		  {"metadata":{"namespace":"shop-prod","name":"deploy","creationTimestamp":%q,"managedFields":[{"time":%q}]},
		   "spec":{"schedules":[{"name":"nightly","cron":["0 2 * * *"],"paused":true}],
		     "templates":[{"name":"main","dag":{"tasks":[{"name":"call","template":"call"}]}},
		                  {"name":"call","http":{"url":"https://x"}}]}},
		  {"metadata":{"namespace":"shop-prod","name":"stray","creationTimestamp":%q},
		   "spec":{"templates":[{"name":"main","container":{"image":"busybox"}}]}},
		  {"metadata":{"namespace":"shop-dev","name":"deploy","creationTimestamp":%q,"labels":{"adhar.io/application":"shop"}},
		   "spec":{"templates":[{"name":"main","dag":{"tasks":[{"name":"call","template":"call","compensate":{"template":"undo"}},
		                         {"name":"chaos","templateRef":{"name":"adhar-gameday-steps","template":"pod-delete","clusterScope":true}}]}},
		                  {"name":"call","activeDeadlineSeconds":60,"http":{"url":"https://x"}},
		                  {"name":"undo","activeDeadlineSeconds":60,"container":{"image":"busybox"}}]}}]}`,
			ago(40*day), ago(10*day), ago(day), ago(day)),
		// orders is shop's by its label, ledger is another application's
		// worker in the SAME namespace, pay is alone in its own.
		"workers": `{"items":[
		  {"metadata":{"namespace":"shop-prod","name":"orders","labels":{"adhar.io/application":"shop"}},"spec":{}},
		  {"metadata":{"namespace":"shop-prod","name":"ledger","labels":{"adhar.io/application":"ledger"}},"spec":{}},
		  {"metadata":{"namespace":"pay-prod","name":"pay","labels":{"adhar.io/application":"pay"}},"spec":{}}]}`,
		// shop-prod/deploy is shop's through Argo CD's inventory; stray is
		// claimed only by an Argo CD Application that is no application.
		"argo": `{"items":[
		  {"metadata":{"name":"adhar-shop-prod","labels":{"adhar.io/application":"shop"}},
		   "status":{"resources":[{"group":"workflows.adhar.io","kind":"DurableWorkflow","namespace":"shop-prod","name":"deploy"},
		                          {"group":"apps","kind":"Deployment","namespace":"shop-prod","name":"shop"}]}},
		  {"metadata":{"name":"platform-thing"},
		   "status":{"resources":[{"group":"workflows.adhar.io","kind":"DurableWorkflow","namespace":"shop-prod","name":"stray"}]}}]}`,
		"actions": fmt.Sprintf(`{"items":[
		  {"metadata":{"namespace":"shop-prod","name":"t-recent","creationTimestamp":%q},"spec":{"action":"terminate","run":{"workflowId":"deploy-1a2b3c4d"}}},
		  {"metadata":{"namespace":"shop-prod","name":"t-old","creationTimestamp":%q},"spec":{"action":"terminate","run":{"workflowId":"deploy-9f8e7d6c"}}},
		  {"metadata":{"namespace":"shop-prod","name":"t-stray","creationTimestamp":%q},"spec":{"action":"terminate","run":{"workflowId":"stray-00aa11bb"}}},
		  {"metadata":{"namespace":"pay-prod","name":"t-code","creationTimestamp":%q},"spec":{"action":"terminate","run":{"scope":"code","workflowId":"payment-42"}}},
		  {"metadata":{"namespace":"shop-dev","name":"t-dev","creationTimestamp":%q},"spec":{"action":"terminate","run":{"workflowId":"deploy-00000000"}}}]}`,
			ago(3*day), ago(40*day), ago(2*day), ago(2*day), ago(day)),
		"namespaces": `{"items":[{"metadata":{"name":"shop-prod","labels":{"adhar.io/environment":"prod"}}},
		  {"metadata":{"name":"pay-prod","labels":{"adhar.io/environment":"prod"}}},
		  {"metadata":{"name":"shop-dev","labels":{"adhar.io/environment":"dev"}}}]}`,
	}
	for k, v := range fx {
		if err := os.WriteFile(filepath.Join(dir, k+".fx"), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	vec := func(rows ...string) string {
		return `{"status":"success","data":{"resultType":"vector","result":[` + strings.Join(rows, ",") + `]}}`
	}
	tn := func(ns, v string) string {
		return fmt.Sprintf(`{"metric":{"temporal_namespace":%q},"value":[0,%q]}`, ns, v)
	}
	// The SERVER's Prometheus reporter rewrites label values: "-" and "." become
	// "_", so shop-prod.adhar arrives as shop_prod_adhar (live on EKS,
	// 2026-12-10). SDK metrics (NonDeterminismError) keep the real name.
	if err := os.WriteFile(filepath.Join(dir, "closed.fx"), []byte(vec(tn("shop_prod_adhar", "60"), tn("shop_prod", "40"), tn("shop_dev_adhar", "50"))), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "failed.fx"), []byte(vec(tn("shop_prod_adhar", "7"), tn("shop_prod", "3"), tn("shop_dev_adhar", "1"))), 0o644)
	// SDK series carry their worker's PodMonitor job.
	job := func(j, v string) string { return fmt.Sprintf(`{"metric":{"job":%q},"value":[0,%q]}`, j, v) }
	_ = os.WriteFile(filepath.Join(dir, "nondet.fx"), []byte(vec(job("shop-prod/orders-temporal", "2"), job("shop-prod/ledger-temporal", "0"))), 0o644)
	// Grouped any other way the series lose the job, and with it the worker.
	_ = os.WriteFile(filepath.Join(dir, "nondet-ns.fx"), []byte(vec(tn("shop-prod", "2"))), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "up.fx"), []byte(vec(
		`{"metric":{"namespace":"shop-prod","job":"shop-prod/orders-temporal"},"value":[0,"0"]}`,
		`{"metric":{"namespace":"shop-prod","job":"shop-prod/ledger-temporal"},"value":[0,"1"]}`)), 0o644)
	bin := filepath.Join(dir, "bin")
	_ = os.Mkdir(bin, 0o755)
	kubectl := `#!/usr/bin/env bash
D=` + dir + `
case "$1 $2" in
  "get durableworkflows.workflows.adhar.io") cat $D/dw.fx ;;
  "get durableworkers.platform.adhar.io") cat $D/workers.fx ;;
  "get durablerunactions.workflows.adhar.io") cat $D/actions.fx ;;
  "get namespaces") cat $D/namespaces.fx ;;
  "get applications.argoproj.io") cat $D/argo.fx ;;
  "create configmap") for a in "$@"; do case "$a" in --from-file=*) cp "${a#--from-file=temporal.json=}" $D/out.json ;; esac; done ;;
  *) cat >/dev/null ;;
esac
`
	curl := `#!/usr/bin/env bash
D=` + dir + `
[ "` + fmt.Sprint(prom) + `" = true ] || exit 22
q="$*"
case "$q" in
  *NonDeterminismError*) case "$q" in *"sum by (job)"*) cat $D/nondet.fx ;; *) cat $D/nondet-ns.fx ;; esac ;;
  *"workflow_(success"*) cat $D/closed.fx ;;
  *"workflow_(failed"*) cat $D/failed.fx ;;
  *"up{"*) cat $D/up.fx ;;
  *) exit 22 ;;
esac
`
	_ = os.WriteFile(filepath.Join(bin, "kubectl"), []byte(kubectl), 0o755)
	_ = os.WriteFile(filepath.Join(bin, "curl"), []byte(curl), 0o755)
	cmd := exec.Command("bash", filepath.Join(dir, "temporal.sh"))
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "SCRIPT_DIR="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("temporal.sh: %v\n%s", err, out)
	}
	b, err := os.ReadFile(filepath.Join(dir, "out.json"))
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Prometheus bool                `json:"prometheus"`
		ByApp      map[string][]signal `json:"byApp"`
	}
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	if res.Prometheus != prom {
		t.Errorf("prometheus %v, want %v", res.Prometheus, prom)
	}
	out := map[string]map[string]signal{}
	for key, sigs := range res.ByApp {
		out[key] = map[string]signal{}
		for _, s := range sigs {
			out[key][s.Name] = s
		}
	}
	return out
}

func TestTemporalScorecardSignals(t *testing.T) {
	got := runTemporalSignals(t, true)
	want := []string{"shop-prod/shop", "shop-prod/ledger", "shop-dev/shop", "pay-prod/pay"}
	if len(got) != len(want) {
		t.Fatalf("application environments %v, want exactly %v: only applications owning durable objects have signals", keysOf(got), want)
	}
	for _, k := range want {
		if _, ok := got[k]; !ok {
			t.Fatalf("no signals for %s in %v", k, keysOf(got))
		}
	}
	prod, dev := got["shop-prod/shop"], got["shop-dev/shop"]
	// shop in shop-prod fails every signal, each with a reason.
	for _, name := range []string{"durable_failure_ratio", "durable_nondeterminism", "durable_steps_bounded",
		"durable_schedules_active", "durable_no_terminate", "durable_worker_metrics", "durable_compensation"} {
		s, ok := prod[name]
		if !ok || !s.Applicable || s.Score != 0 || s.Detail == "" {
			t.Errorf("shop-prod/shop %s: %+v, want applicable, score 0, a detail", name, s)
		}
	}
	if !strings.Contains(prod["durable_failure_ratio"].Detail, "10% of 100") {
		t.Errorf("shop runs canvas AND code workflows, so it reads both Temporal namespaces: %q", prod["durable_failure_ratio"].Detail)
	}
	if d := prod["durable_no_terminate"].Detail; !strings.Contains(d, "t-recent") || strings.Contains(d, "t-old") || strings.Contains(d, "t-stray") {
		t.Errorf("only shop's own terminates within 30 days count: %q", d)
	}
	if d := prod["durable_worker_metrics"].Detail; !strings.Contains(d, "orders") || strings.Contains(d, "ledger") {
		t.Errorf("shop is graded on its own worker only: %q", d)
	}
	if d := prod["durable_steps_bounded"].Detail; strings.Contains(d, "stray") {
		t.Errorf("a workflow no application owns grades nobody: %q", d)
	}

	// ledger shares shop-prod with shop and is graded on nothing of shop's.
	ledger := got["shop-prod/ledger"]
	for _, name := range []string{"durable_worker_metrics", "durable_nondeterminism", "durable_no_terminate"} {
		if s := ledger[name]; !s.Applicable || s.Score != 1 {
			t.Errorf("shop-prod/ledger %s: %+v, want applicable score 1 (shop's worker and terminates are not ledger's)", name, s)
		}
	}
	for _, name := range []string{"durable_steps_bounded", "durable_compensation", "durable_schedules_active"} {
		if ledger[name].Applicable {
			t.Errorf("shop-prod/ledger owns no workflow definition, so %s must not apply: %+v", name, ledger[name])
		}
	}
	// It runs code-first workers only, so it reads only the code namespace's
	// runs (3 of 40), and says who else runs there.
	if s := ledger["durable_failure_ratio"]; !s.Applicable || s.Score != 0 ||
		!strings.Contains(s.Detail, "7.5% of 40") || !strings.Contains(s.Detail, "shared with shop") {
		t.Errorf("shop-prod/ledger durable_failure_ratio: %+v, want 7.5%% of 40, shared with shop", s)
	}

	// A code-first terminate belongs to the applications running workers there.
	if s := got["pay-prod/pay"]["durable_no_terminate"]; !s.Applicable || s.Score != 0 || !strings.Contains(s.Detail, "t-code") {
		t.Errorf("pay-prod/pay durable_no_terminate: %+v, want t-code counted", s)
	}

	// shop-dev: 2% failures, bounded steps, its outbound workflow compensates.
	for _, name := range []string{"durable_failure_ratio", "durable_steps_bounded", "durable_compensation"} {
		if s := dev[name]; !s.Applicable || s.Score != 1 {
			t.Errorf("shop-dev/shop %s: %+v, want applicable score 1", name, s)
		}
	}
	// Not applicable — never a 0: no workers, no schedules, not prod.
	for _, name := range []string{"durable_nondeterminism", "durable_worker_metrics", "durable_schedules_active", "durable_no_terminate"} {
		if dev[name].Applicable {
			t.Errorf("shop-dev/shop %s must not apply: %+v", name, dev[name])
		}
	}
}

func keysOf(m map[string]map[string]signal) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

// A monitoring outage never lowers a grade: every Prometheus signal stops
// applying, the static ones still do.
func TestTemporalScorecardSignalsWithoutPrometheus(t *testing.T) {
	prod := runTemporalSignals(t, false)["shop-prod/shop"]
	for _, name := range []string{"durable_failure_ratio", "durable_nondeterminism", "durable_worker_metrics"} {
		if prod[name].Applicable {
			t.Errorf("%s applies without Prometheus: %+v", name, prod[name])
		}
	}
	if !prod["durable_steps_bounded"].Applicable || !prod["durable_no_terminate"].Applicable {
		t.Errorf("static signals must still apply: %+v", prod)
	}
}

// Ownership comes from Argo CD's inventory, so the job must be allowed to list
// Applications: refused, its `kubectl get` falls back to no items, every
// Argo-tracked durable object is owned by nobody, and the signals vanish
// without an error anywhere.
func TestTemporalScorecardJobMayReadArgoApplications(t *testing.T) {
	b, err := os.ReadFile(scorecardManifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range strings.Split(string(b), "\n---") {
		var m struct {
			Kind     string                `json:"kind"`
			Metadata struct{ Name string } `json:"metadata"`
			Rules    []struct {
				APIGroups []string `json:"apiGroups"`
				Resources []string `json:"resources"`
				Verbs     []string `json:"verbs"`
			} `json:"rules"`
		}
		if yaml.Unmarshal([]byte(d), &m) != nil || m.Kind != "ClusterRole" || m.Metadata.Name != "adhar-scorecard-temporal" {
			continue
		}
		for _, r := range m.Rules {
			if strings.Join(r.APIGroups, ",") == "argoproj.io" && strings.Contains(strings.Join(r.Resources, ","), "applications") &&
				strings.Contains(strings.Join(r.Verbs, ","), "list") {
				return
			}
		}
		t.Fatal("ClusterRole adhar-scorecard-temporal cannot list argoproj.io applications")
	}
	t.Fatal("no ClusterRole adhar-scorecard-temporal")
}
