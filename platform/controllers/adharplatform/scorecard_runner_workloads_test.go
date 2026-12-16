package adharplatform

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runnerFunctions extracts the named multi-line functions from the shipped
// run.sh, in order.
func runnerFunctions(t *testing.T, names ...string) string {
	t.Helper()
	run := configMapData(t, scorecardsDir+"resilience-runner.yaml", "adhar-resilience-script")["run.sh"]
	var b strings.Builder
	for _, name := range names {
		start := strings.Index(run, "\n"+name+"() {")
		if start < 0 {
			t.Fatalf("run.sh no longer defines %s", name)
		}
		end := strings.Index(run[start+1:], "\n}\n")
		if end < 0 {
			t.Fatalf("cannot find the end of %s", name)
		}
		b.WriteString(run[start+1 : start+1+end+len("\n}\n")])
	}
	return b.String()
}

// runRunner runs script (after the extracted functions) under bash with a
// fake kubectl. The fake answers from files in dir: kubectl's arguments are
// matched against the case patterns in fake; every call is logged to
// dir/calls; `apply -f <file>` copies the file to dir/applied.json.
func runRunner(t *testing.T, fns, fake, script string) (string, string, string) {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed")
	}
	dir := t.TempDir()
	kubectl := `#!/usr/bin/env bash
echo "$*" >>"$FAKE_DIR/calls"
case "$*" in
  *"apply -f "*) args="$*"; cp "${args##*apply -f }" "$FAKE_DIR/applied.json"; exit 0 ;;
` + fake + `
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(kubectl), 0o755); err != nil {
		t.Fatal(err)
	}
	prelude := `set -uo pipefail
log() { echo "adhar-resilience: $*" >&2; }
now_epoch() { date -u +%s; }
now_iso() { date -u +%Y-%m-%dT%H:%M:%SZ; }
kname() { printf '%s-%s' "$1" "$2" | tr -c 'a-z0-9-' '-' | cut -c1-63 | sed 's/-*$//'; }
sleep() { :; }
NS=adhar-system; PREFIX=adhar; CHAOS_SA=k8s-chaos-admin; CHAOS_SECONDS=30; NET_LATENCY_MS=300
SOCKET_PATH=/run/containerd/containerd.sock; SETTLE_MAX=1; W="$FAKE_DIR"
`
	cmd := exec.Command("bash", "-c", prelude+fns+script)
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "FAKE_DIR="+dir)
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = string(ee.Stderr)
		}
		t.Fatalf("runner: %v\n%s\n%s", err, out, stderr)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	applied, _ := os.ReadFile(filepath.Join(dir, "applied.json"))
	return strings.TrimSpace(string(out)), string(calls), string(applied)
}

// The Knative Service of deno-func on the Civo cluster (2026-12-16), reduced.
func knativeService(minScale string) string {
	return `{"metadata":{"name":"deno-func"},"spec":{"template":{"metadata":{"annotations":{"autoscaling.knative.dev/min-scale":"` + minScale +
		`"}},"spec":{"containers":[{"image":"harbor/library/deno-func@sha256:cb27","readinessProbe":{"tcpSocket":{"port":0}}}]}}},` +
		`"status":{"latestReadyRevisionName":"deno-func-00001"}}`
}

type runnerWorkload struct {
	Kind, Name, Image, Selector string
	Replicas, Ready             int
	ReadinessPath               *string
}

// A function's pods are its latest revision's Deployment, never one named
// after the application, so the runner looked for a Rollout or Deployment
// called deno-func, found none and never tested it: the scorecard said
// "awaiting the first automated run" for ever.
func TestTheResilienceRunnerFindsAFunctionsWorkload(t *testing.T) {
	fns := runnerFunctions(t, "describe_workload")
	out, _, _ := runRunner(t, fns, `
  *"get services.serving.knative.dev deno-func -o json"*) printf '%s' "$KSVC" ;;
  *"get deployments.apps deno-func-00001-deployment -o jsonpath={.status.readyReplicas}"*) printf 2 ;;`,
		`export KSVC='`+knativeService("0")+`'; describe_workload test deno-func`)
	var wl runnerWorkload
	if err := json.Unmarshal([]byte(out), &wl); err != nil {
		t.Fatalf("describe_workload printed %q: %v", out, err)
	}
	want := runnerWorkload{Kind: "knative", Name: "deno-func-00001-deployment", Image: "harbor/library/deno-func@sha256:cb27",
		Selector: "serving.knative.dev/service=deno-func", Replicas: 0, Ready: 2}
	if wl.Kind != want.Kind || wl.Name != want.Name || wl.Image != want.Image || wl.Selector != want.Selector ||
		wl.Replicas != want.Replicas || wl.Ready != want.Ready || wl.ReadinessPath != nil {
		t.Errorf("describe_workload = %+v, want %+v", wl, want)
	}
}

// Knative scales a function itself: there is no HPA and no workload named
// after the app to wait for, so the runner must not poll for one.
func TestTheResilienceRunnerDoesNotWaitForAFunctionToSettle(t *testing.T) {
	out, calls, _ := runRunner(t, runnerFunctions(t, "wait_settled"), "", `wait_settled test deno-func knative`)
	if out != "0" || calls != "" {
		t.Errorf("wait_settled on a function printed %q after kubectl %q; want 0 and no calls", out, calls)
	}
}

// A function scaled to zero has no standing pod: every fault is recorded as
// unavailable (the scorer does not count it) and nothing is created. With
// standing pods the faults run, Litmus targets the revision's pods as a
// Deployment, and recovery is read from the revision's Deployment.
func TestTheResilienceRunnerChaosOnAFunction(t *testing.T) {
	fns := runnerFunctions(t, "fault_env", "fault_effect", "run_chaos")
	wl := func(replicas string) string {
		return `{"kind":"knative","name":"deno-func-00001-deployment","selector":"serving.knative.dev/service=deno-func","replicas":` + replicas + `,"ready":` + replicas + `,"startupSeconds":0}`
	}
	for _, exp := range []string{"pod-delete", "pod-network-latency", "pod-cpu-hog"} {
		out, calls, _ := runRunner(t, fns, "", `run_chaos deno-func test '`+wl("0")+`' http://deno-func.test.svc.cluster.local:80/healthz `+exp)
		var r struct{ Status, Experiment, Detail string }
		if err := json.Unmarshal([]byte(out), &r); err != nil {
			t.Fatalf("%s: run_chaos printed %q: %v", exp, out, err)
		}
		if r.Status != "unavailable" || r.Experiment != exp || !strings.Contains(r.Detail, "scales to zero") {
			t.Errorf("%s on a function at zero = %+v, want unavailable because it scales to zero", exp, r)
		}
		if calls != "" {
			t.Errorf("%s on a function at zero still called kubectl: %q", exp, calls)
		}
	}

	out, calls, applied := runRunner(t, fns, `
  *"get crd chaosengines.litmuschaos.io"*) exit 0 ;;
  *"get chaosexperiments.litmuschaos.io pod-network-latency"*) exit 0 ;;
  *"get chaosresult"*"verdict"*) printf Pass ;;
  *"get chaosresult"*"phase"*) printf Completed ;;
  *"get chaosresult"*"probeSuccessPercentage"*) printf 100 ;;
  *"get deployments.apps deno-func-00001-deployment -o jsonpath={.status.readyReplicas}"*) printf 2 ;;
  *"delete "*|*"patch "*) exit 0 ;;`,
		`run_chaos deno-func test '`+wl("2")+`' http://deno-func.test.svc.cluster.local:80/healthz pod-network-latency`)
	var engine struct {
		Spec struct {
			Appinfo struct{ Appns, Applabel, Appkind string }
		}
	}
	if err := json.Unmarshal([]byte(applied), &engine); err != nil {
		t.Fatalf("no ChaosEngine applied (%v); kubectl calls:\n%s", err, calls)
	}
	if engine.Spec.Appinfo.Appkind != "deployment" || engine.Spec.Appinfo.Applabel != "serving.knative.dev/service=deno-func" || engine.Spec.Appinfo.Appns != "test" {
		t.Errorf("the ChaosEngine targets %+v; Litmus knows a function's pods as a Deployment selected by serving.knative.dev/service", engine.Spec.Appinfo)
	}
	var r struct {
		Status          string
		RecoverySeconds *int
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("run_chaos printed %q: %v", out, err)
	}
	if r.Status != "passed" || r.RecoverySeconds == nil {
		t.Errorf("a passing fault on a function = %s (recovery %v); recovery must be read from the revision's Deployment.\nkubectl calls:\n%s", out, r.RecoverySeconds, calls)
	}
}

// A Temporal worker serves no requests. The runner records that as
// unavailable — never as the error it recorded before, which the scorer
// counted — and it needs to read Knative Services and DurableWorkers to tell.
func TestTheResilienceRunnerRecordsAWorkerAsServingNoRequests(t *testing.T) {
	run := configMapData(t, scorecardsDir+"resilience-runner.yaml", "adhar-resilience-script")["run.sh"]
	i := strings.Index(run, `if [ -z "$svc" ] && kubectl -n "$ns" get durableworkers.platform.adhar.io "$app" >/dev/null 2>&1; then`)
	j := strings.Index(run, `no Service named $app in $ns; recording that instead of testing`)
	if i < 0 || j < 0 || i > j {
		t.Fatal("run.sh no longer checks for a DurableWorker before recording a missing Service as an error")
	}
	branch := run[i:j]
	for _, want := range []string{`performance: {status: "unavailable"`, `chaos: {status: "unavailable"`, `continue`} {
		if !strings.Contains(branch, want) {
			t.Errorf("the worker branch no longer records %s", want)
		}
	}
	role := stackObject(t, scorecardsDir+"resilience-runner.yaml", "ClusterRole", "adhar-resilience-runner")
	b, _ := json.Marshal(role["rules"])
	for _, want := range []string{`"apiGroups":["serving.knative.dev"],"resources":["services"]`, `"apiGroups":["platform.adhar.io"],"resources":["durableworkers"]`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("ClusterRole adhar-resilience-runner cannot read %s", want)
		}
	}
	wake := strings.Index(run, `curl -fsS -o /dev/null --max-time 120 "$url"`)
	gate := strings.LastIndex(run[:max(wake, 0)], `if [ "$kind" = knative ]; then`)
	if wake < 0 || gate < 0 || wake-gate > 80 || wake > strings.Index(run, `perf="$(run_perf "$app"`) {
		t.Error("the runner no longer wakes a function before its load test, so the load test measures a cold start")
	}
}

// fault_env with no suite overrides: `${2:-{\}}` expanded to `{\}`, which is
// not JSON, so jq failed and the fault ran with none of its settings.
func TestTheResilienceRunnerFaultSettingsNeedNoOverrides(t *testing.T) {
	out, _, _ := runRunner(t, runnerFunctions(t, "fault_env"), "", `STATUS_TIMEOUT=300; fault_env pod-delete`)
	var env []struct{ Name, Value string }
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("fault_env without overrides printed %q: %v", out, err)
	}
	got := map[string]string{}
	for _, e := range env {
		got[e.Name] = e.Value
	}
	if got["CHAOS_INTERVAL"] != "30" || got["STATUS_CHECK_TIMEOUT"] != "300" {
		t.Errorf("fault_env pod-delete without overrides = %v", got)
	}
}
