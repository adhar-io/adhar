package adharplatform

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// The Argo CD inventories of the three live applications on the Civo cluster
// (2026-12-16), reduced to what the projection reads: a Temporal worker (a
// Deployment beside its DurableWorker, no Service), a function (the Function
// XR alone — Argo CD never sees the Knative Service it composes) and a web
// service.
const servesRequestsArgoApps = `{"items":[
  {"metadata":{"name":"adhar-workflow-test","labels":{"adhar.io/application":"workflow","adhar.io/environment":"test"}},
   "spec":{"destination":{"namespace":"test"}},
   "status":{"health":{"status":"Healthy"},"sync":{"status":"Synced"},"resources":[
     {"kind":"ServiceAccount","namespace":"test","name":"workflow"},
     {"group":"apps","kind":"Deployment","namespace":"test","name":"workflow"},
     {"group":"platform.adhar.io","kind":"DurableWorker","namespace":"test","name":"workflow"},
     {"group":"policy","kind":"PodDisruptionBudget","namespace":"test","name":"workflow"}]}},
  {"metadata":{"name":"adhar-deno-func-test","labels":{"adhar.io/application":"deno-func","adhar.io/environment":"test"}},
   "spec":{"destination":{"namespace":"test"}},
   "status":{"health":{"status":"Healthy"},"sync":{"status":"Synced"},"resources":[
     {"group":"platform.adhar.io","kind":"Function","namespace":"test","name":"deno-func"}]}},
  {"metadata":{"name":"adhar-reactapp-test","labels":{"adhar.io/application":"reactapp","adhar.io/environment":"test"}},
   "spec":{"destination":{"namespace":"test"}},
   "status":{"health":{"status":"Healthy"},"sync":{"status":"Synced"},"resources":[
     {"kind":"Service","namespace":"test","name":"reactapp"},
     {"group":"argoproj.io","kind":"Rollout","namespace":"test","name":"reactapp"},
     {"group":"gateway.networking.k8s.io","kind":"HTTPRoute","namespace":"test","name":"reactapp"}]}}]}`

// projectApps runs score.sh's own `project apps` program over an Argo CD list.
func projectApps(t *testing.T, script map[string]string, raw string) string {
	t.Helper()
	src := script["score.sh"]
	const open = "project apps '"
	i := strings.Index(src, open)
	if i < 0 {
		t.Fatal("score.sh no longer projects the Argo CD applications with `project apps '…'`")
	}
	j := strings.Index(src[i+len(open):], "'\n")
	if j < 0 {
		t.Fatal("cannot find the end of the `project apps` program")
	}
	cmd := exec.Command("jq", "-c", src[i+len(open):i+len(open)+j])
	cmd.Stdin = strings.NewReader(raw)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("project apps: %v\n%s", err, out)
	}
	return string(out)
}

// A load test and a pod-delete under an HTTP probe presuppose an application
// that serves requests, and so does an HTTPRoute. A Temporal worker serves
// none: it was graded 0 on performance ("awaiting the first automated run",
// for ever) and on its route, while a batch job — the same situation — was
// not. A function DOES serve requests, so its load test and pod-delete stay
// applicable until the runner says a fault cannot be given (`unavailable`, a
// function scaled to zero); its route is its own `visibility`, not an
// HTTPRoute it ships.
func TestTheScorerOnlyGradesRequestSignalsOnAppsThatServeRequests(t *testing.T) {
	script := scorerScript(t)
	now := time.Now().Unix()
	apps := projectApps(t, script, servesRequestsArgoApps)

	var projected struct {
		Items []struct {
			App string
			Own struct {
				Services  int
				Routes    int
				Functions []string
			}
		}
	}
	if err := json.Unmarshal([]byte(apps), &projected); err != nil {
		t.Fatalf("%v: %s", err, apps)
	}
	own := map[string][3]int{}
	for _, it := range projected.Items {
		own[it.App] = [3]int{it.Own.Services, it.Own.Routes, len(it.Own.Functions)}
	}
	for app, want := range map[string][3]int{"workflow": {0, 0, 0}, "deno-func": {0, 0, 1}, "reactapp": {1, 1, 0}} {
		if own[app] != want {
			t.Errorf("%s projects services/routes/functions %v, want %v", app, own[app], want)
		}
	}

	files := scorerInputs(apps, `{}`, `{}`)
	files["workloadsf"] = `{"byKey":{
	  "test/Deployment/workflow":{"kind":"Deployment","ns":"test","name":"workflow","replicas":1,"podLabels":{"app":"workflow"},
	    "containers":[{"image":"h/library/workflow@sha256:1","probes":true,"res":true,"preStop":false}]},
	  "test/Rollout/reactapp":{"kind":"Rollout","ns":"test","name":"reactapp","replicas":2,"podLabels":{"app":"reactapp"},"progressive":true,"spread":true,
	    "containers":[{"image":"h/library/reactapp@sha256:1","probes":true,"res":true,"preStop":true}]}},
	  "byInstance":{},"byNs":{}}`

	grade := func(evidence string) map[string][]scoredSignal {
		files["evidencef"] = evidence
		return gradeScorerInputs(t, script, files, now, nil)
	}
	applicable := func(by map[string][]scoredSignal, app, signal string) bool {
		t.Helper()
		s := signalOf(by[app], signal)
		if s == nil {
			t.Fatalf("%s carries no %s signal", app, signal)
		}
		return s.Applicable
	}

	// No evidence yet.
	by := grade(`{}`)
	for _, sig := range []string{"load_test", "chaos_pod_delete", "httproute_exposed"} {
		if applicable(by, "workflow", sig) {
			t.Errorf("the worker serves no requests, yet %s counts against it", sig)
		}
		if !applicable(by, "reactapp", sig) {
			t.Errorf("the web app serves requests, yet %s does not count", sig)
		}
	}
	for _, sig := range []string{"load_test", "chaos_pod_delete"} {
		if !applicable(by, "deno-func", sig) {
			t.Errorf("a function serves requests, yet %s does not count before it has been tested", sig)
		}
	}
	if applicable(by, "deno-func", "httproute_exposed") {
		t.Error("a function's exposure is its visibility; the HTTPRoute check must not count against it")
	}

	// What the runner records: the worker as serving nothing (and, from an
	// older runner, as an error about its missing Service — still not the
	// worker's fault), the function's load test passed and pod-delete not
	// givable while it scales to zero.
	ev := func(app, perf, chaos string) string {
		return `"` + app + `":{"environment":"test","namespace":"test","testedAtEpoch":` + itoa(now) +
			`,"performance":` + perf + `,"chaos":` + chaos + `}`
	}
	by = grade(`{` +
		ev("workflow", `{"status":"error","detail":"no Service named after the application in test"}`,
			`{"status":"error","experiment":"pod-delete","detail":"no Service to probe in test"}`) + `,` +
		ev("deno-func", `{"status":"passed","p95Ms":40,"errorRate":0,"rps":20,"vus":10}`,
			`{"status":"unavailable","experiment":"pod-delete","detail":"scales to zero"}`) + `}`)
	for _, sig := range []string{"load_test", "chaos_pod_delete"} {
		if applicable(by, "workflow", sig) {
			t.Errorf("recorded evidence for a worker made %s count against it", sig)
		}
	}
	if s := signalOf(by["deno-func"], "load_test"); s == nil || !s.Applicable || s.Score != 1 {
		t.Errorf("the function's passed load test should count and pass; got %+v", s)
	}
	if applicable(by, "deno-func", "chaos_pod_delete") {
		t.Error("a pod-delete the runner could not give a scale-to-zero function counts against it")
	}
	by = grade(`{` + ev("deno-func", `{"status":"unavailable","detail":"x"}`, `null`) + `}`)
	if applicable(by, "deno-func", "load_test") {
		t.Error("a load test recorded as unavailable counts against the function")
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }
