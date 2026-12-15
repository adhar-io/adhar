/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/workflows"
	"adhar-io/adhar/platform/workflows/durable"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"
)

// durableHarness is the Argo harness with a dynamic client that also serves
// the durable kinds, and an "interpreter" that settles every request it is
// handed with the status the test chose.
type durableHarness struct {
	*harness
	status map[string]any // written on every request the fake API server creates
	bff    *httptest.Server
	seen   []*http.Request // what the console received
	routes map[string]any  // path → JSON body
}

func newDurableHarness(t *testing.T, user string, groups []string, objs ...runtime.Object) *durableHarness {
	t.Helper()
	h := newHarness(t, user, groups)
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		workflows.WorkflowGVR:         "WorkflowList",
		durable.GVRDurableWorkflow:    "DurableWorkflowList",
		durable.GVRDurableRun:         "DurableRunList",
		durable.GVRDurableApproval:    "DurableApprovalList",
		durable.GVRDurableRunAction:   "DurableRunActionList",
		durable.GVRDurableWorker:      "DurableWorkerList",
		workflows.CronWorkflowGVR:     "CronWorkflowList",
		workflows.WorkflowTemplateGVR: "WorkflowTemplateList",
	}, objs...)
	d := &durableHarness{harness: h, status: map[string]any{"phase": durable.PhaseAccepted}, routes: map[string]any{}}
	n := 0
	dc.PrependReactor("create", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		u, ok := a.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if !ok {
			return false, nil, nil
		}
		if u.GetName() == "" {
			n++
			u.SetName(fmt.Sprintf("%sgen%d", u.GetGenerateName(), n))
		}
		if strings.HasPrefix(u.GetAPIVersion(), durable.Group+"/") {
			st := map[string]any{}
			for k, v := range d.status {
				st[k] = v
			}
			u.Object["status"] = st
		}
		return false, nil, nil
	})
	h.dc, h.cl.dc = dc, dc

	d.bff = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.seen = append(d.seen, r)
		body, ok := d.routes[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"no route ` + r.URL.Path + `"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	prevBFF, prevPoll, prevSettle := connectBFF, pollEvery, settleBudget
	connectBFF = func(*cobra.Command) (*workflows.TemporalBFF, error) {
		return workflows.NewTemporalBFF(d.bff.URL, "platform-token", d.bff.Client())
	}
	pollEvery, settleBudget = time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() {
		connectBFF, pollEvery, settleBudget = prevBFF, prevPoll, prevSettle
		d.bff.Close()
		resetDurableFlags()
	})
	return d
}

func resetDurableFlags() {
	engineFlag, consoleURLFlag = "", ""
	listDefinition, listStatus, listCode = "", "", false
	submitType, submitQueue, submitData = "", "", ""
	actionReason, signalData, resetTo, resetExclude, triggerWait = "", "", "last-completed", false, false
	historyFollow, requestsPending = false, false
	convertFile, convertTo, lintFile = "", "", ""
}

func (d *durableHarness) execute(t *testing.T, args ...string) error {
	t.Helper()
	resetDurableFlags()
	return d.harness.execute(t, args...)
}

// only returns the single object of a durable kind the command created.
func (d *durableHarness) only(t *testing.T, gvr schema.GroupVersionResource, ns string) *unstructured.Unstructured {
	t.Helper()
	l, err := d.dc.Resource(gvr).Namespace(ns).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Items) != 1 {
		t.Fatalf("%s in %s: want exactly one, have %d", gvr.Resource, ns, len(l.Items))
	}
	return &l.Items[0]
}

func durableWorkflow(name, ns string, schedules ...any) *unstructured.Unstructured {
	spec := map[string]any{
		"entrypoint": "main",
		"templates":  []any{map[string]any{"name": "main", "container": map[string]any{"image": "busybox"}}},
	}
	if len(schedules) > 0 {
		spec["schedules"] = schedules
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": durable.Group + "/v1alpha1", "kind": "DurableWorkflow",
		"metadata": map[string]any{"name": name, "namespace": ns},
		"spec":     spec,
	}}
}

// P5 admits a request only when spec.actor is exactly the creating request's
// userInfo. The CLI therefore asks the API server who the KUBECONFIG is — a
// --token, which the console and argo-server use, must not leak into it.
func TestDurableSubmitCreatesARunAsTheKubeconfigIdentity(t *testing.T) {
	def := durableWorkflow("deploy", "team-dev")
	d := newDurableHarness(t, "alice", []string{"oidc:ws-team-acme.shop", "system:authenticated"}, def)

	if err := d.execute(t, "submit", "--engine", "temporal", "--from", "durable/deploy", "-p", "env=prod", "--token", "someone-elses-token"); err != nil {
		t.Fatal(err)
	}
	run := d.only(t, durable.GVRDurableRun, "team-dev")
	actor, _, _ := unstructured.NestedMap(run.Object, "spec", "actor")
	if actor["username"] != "alice" {
		t.Errorf("actor %v: want the SelfSubjectReview username", actor)
	}
	if g, _ := actor["groups"].([]any); len(g) != 2 || g[0] != "oidc:ws-team-acme.shop" {
		t.Errorf("actor groups %v: want the SelfSubjectReview groups, in order", actor["groups"])
	}
	want, _ := durable.SpecHash(def.Object["spec"].(map[string]any))
	if got, _, _ := unstructured.NestedString(run.Object, "spec", "definition", "specHash"); got != want {
		t.Errorf("specHash %q, want %q (the definition as it stands now)", got, want)
	}
	if p, _, _ := unstructured.NestedString(run.Object, "spec", "parameters", "env"); p != "prod" {
		t.Errorf("parameters %v", run.Object["spec"])
	}
	if run.GetGenerateName() != "run-" || run.GetLabels()["app.kubernetes.io/managed-by"] != "adhar-cli" {
		t.Errorf("metadata %v", run.Object["metadata"])
	}
	if len(d.seen) != 0 {
		t.Errorf("a write went to the console: %v", d.seen[0].URL)
	}

	// --from durable/ selects the engine without --engine; a code-first run
	// is --type, with its input.
	d.dc.Fake.ClearActions()
	if err := d.dc.Resource(durable.GVRDurableRun).Namespace("team-dev").Delete(context.Background(), run.GetName(), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := d.execute(t, "submit", "--type", "OrderSaga", "--task-queue", "orders", "-d", `{"orderId":"o-1"}`); err != nil {
		t.Fatal(err)
	}
	run = d.only(t, durable.GVRDurableRun, "team-dev")
	if w, _, _ := unstructured.NestedStringMap(run.Object, "spec", "workflow"); w["type"] != "OrderSaga" || w["taskQueue"] != "orders" {
		t.Errorf("code-first spec %v", run.Object["spec"])
	}
	if id, _, _ := unstructured.NestedString(run.Object, "spec", "input", "orderId"); id != "o-1" {
		t.Errorf("input %v", run.Object["spec"])
	}
}

func TestDurableApprovalsAndActionsAreRequestObjects(t *testing.T) {
	d := newDurableHarness(t, "carol", []string{"oidc:release-managers"})

	if err := d.execute(t, "approve", "temporal:team-dev/canvas/release-42", "--comment", "LGTM"); err == nil || !strings.Contains(err.Error(), "--node") {
		t.Fatalf("an approval names its node: %v", err)
	}
	if err := d.execute(t, "approve", "temporal:team-dev/canvas/release-42", "--node", "gate", "--comment", "LGTM"); err != nil {
		t.Fatal(err)
	}
	a := d.only(t, durable.GVRDurableApproval, "team-dev")
	spec := a.Object["spec"].(map[string]any)
	if spec["decision"] != "approve" || spec["node"] != "gate" || spec["comment"] != "LGTM" {
		t.Errorf("approval spec %v", spec)
	}
	if r := spec["run"].(map[string]any); r["scope"] != "canvas" || r["workflowId"] != "release-42" || r["runId"] != nil {
		t.Errorf("approval run %v", r)
	}
	if spec["actor"].(map[string]any)["username"] != "carol" {
		t.Errorf("approval actor %v", spec["actor"])
	}
	if len(d.argo.decisions) != 0 {
		t.Errorf("a durable approval reached argo-server: %v", d.argo.decisions)
	}

	for _, tc := range []struct {
		args  []string
		check func(map[string]any) bool
	}{
		{[]string{"signal", "temporal:team-dev/code/order-7/r1", "paid", "-d", `{"amount":3}`, "--reason", "bank"},
			func(s map[string]any) bool {
				sig := s["signal"].(map[string]any)
				return s["action"] == "signal" && sig["name"] == "paid" && sig["payload"].(map[string]any)["amount"] == float64(3) &&
					s["reason"] == "bank" && s["run"].(map[string]any)["runId"] == "r1"
			}},
		{[]string{"cancel", "temporal:team-dev/canvas/release-42"},
			func(s map[string]any) bool { return s["action"] == "cancel" }},
		{[]string{"terminate", "temporal:team-dev/canvas/release-42", "--yes", "--reason", "stuck"},
			func(s map[string]any) bool { return s["action"] == "terminate" && s["reason"] == "stuck" }},
		{[]string{"reset", "temporal:team-dev/canvas/release-42", "--to", "42", "--exclude-signals"},
			func(s map[string]any) bool {
				r := s["reset"].(map[string]any)
				return s["action"] == "reset" && r["to"] == "event" && r["eventId"] == int64(42) && r["excludeSignals"] == true
			}},
		{[]string{"reset", "temporal:team-dev/canvas/release-42", "--to", "first"},
			func(s map[string]any) bool { return s["reset"].(map[string]any)["to"] == "first" }},
	} {
		if err := d.execute(t, tc.args...); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		u := d.only(t, durable.GVRDurableRunAction, "team-dev")
		if !tc.check(u.Object["spec"].(map[string]any)) {
			t.Errorf("%v: spec %v", tc.args, u.Object["spec"])
		}
		_ = d.dc.Resource(durable.GVRDurableRunAction).Namespace("team-dev").Delete(context.Background(), u.GetName(), metav1.DeleteOptions{})
	}

	if err := d.execute(t, "terminate", "temporal:team-dev/canvas/release-42"); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Errorf("terminate needs --yes: %v", err)
	}
	if err := d.execute(t, "reset", "temporal:team-dev/canvas/release-42", "--to", "yesterday"); err == nil {
		t.Error("a reset point that is no event id was accepted")
	}

	// A refusal is the interpreter's answer, and an error with its reason.
	d.status = map[string]any{"phase": durable.PhaseRefused, "reason": "NotAnApprover", "message": "carol is not in release-managers-prod"}
	err := d.execute(t, "reject", "temporal:team-dev/canvas/release-42", "--node", "gate")
	if err == nil || !strings.Contains(err.Error(), "NotAnApprover") || !strings.Contains(err.Error(), "release-managers-prod") {
		t.Errorf("refusal: %v", err)
	}
}

// The verbs keep their Argo meaning unless the reference or --engine says
// Temporal.
func TestEngineIsInferredFromTheReference(t *testing.T) {
	d := newDurableHarness(t, "bob", []string{"oidc:release-managers"})
	for _, tc := range []struct {
		cmd    *cobra.Command
		engine string
		from   string
		args   []string
		want   string
	}{
		{getCmd, "", "", []string{"team/wf-1"}, engineArgo},
		{getCmd, "", "", []string{"temporal:team/canvas/wid"}, engineTemporal},
		{getCmd, "argo", "", []string{"temporal:team/canvas/wid"}, engineArgo},
		{listCmd, "temporal", "", nil, engineTemporal},
		{submitCmd, "", "template/build", nil, engineArgo},
		{submitCmd, "", "durable/build", nil, engineTemporal},
	} {
		resetDurableFlags()
		engineFlag, submitFrom = tc.engine, tc.from
		got, err := engineOf(tc.cmd, tc.args)
		if err != nil || got != tc.want {
			t.Errorf("%s %v --engine=%q --from=%q: %s, %v; want %s", tc.cmd.Name(), tc.args, tc.engine, tc.from, got, err, tc.want)
		}
	}
	engineFlag = "airflow"
	if _, err := engineOf(getCmd, nil); err == nil {
		t.Error("--engine airflow accepted")
	}
	resetDurableFlags()
	submitFrom = ""

	// An Argo approval still goes to argo-server, through the console gate.
	nodes := map[string]interface{}{"n1": waitingNode("n1", "approve")}
	if _, err := d.dc.Resource(workflows.WorkflowGVR).Namespace("team").Create(context.Background(), run("rel", "team", "Running", nil, nodes), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := d.execute(t, "approve", "team/rel"); err != nil {
		t.Fatal(err)
	}
	if len(d.argo.decisions) != 1 {
		t.Errorf("argo approval: decisions %v", d.argo.decisions)
	}
	l, _ := d.dc.Resource(durable.GVRDurableApproval).Namespace("team").List(context.Background(), metav1.ListOptions{})
	if len(l.Items) != 0 {
		t.Errorf("an Argo approval created a DurableApproval")
	}
}

// --wait exits with the run's outcome, as the Argo submit does.
func TestDurableSubmitWaitExitsWithTheOutcome(t *testing.T) {
	d := newDurableHarness(t, "alice", nil, durableWorkflow("deploy", "team-dev"))
	for reason, code := range map[string]int{"Succeeded": 0, "Failed": 1, "Cancelled": 4, "Terminated": 4} {
		d.status = map[string]any{"phase": durable.PhaseDone, "reason": reason, "workflowId": "w"}
		err := d.execute(t, "submit", "--from", "durable/deploy", "--wait")
		got := 0
		if err != nil {
			got, _ = helpers.ExitCodeOf(err)
		}
		if got != code {
			t.Errorf("%s: exit %d (%v), want %d", reason, got, err, code)
		}
		u := d.only(t, durable.GVRDurableRun, "team-dev")
		_ = d.dc.Resource(durable.GVRDurableRun).Namespace("team-dev").Delete(context.Background(), u.GetName(), metav1.DeleteOptions{})
	}
}

// Reads go to the console with the caller's platform token, for the
// namespace -n names; the CLI never calls Temporal.
func TestDurableReadsGoToTheConsole(t *testing.T) {
	d := newDurableHarness(t, "alice", nil)
	d.routes["/api/workflows/temporal/team-dev/canvas/runs"] = map[string]any{"runs": []any{
		map[string]any{"workflowId": "release-42", "runId": "r1", "status": "Running", "definition": "release", "submitter": "alice", "awaiting": []any{"gate"}},
	}}
	if err := d.execute(t, "list", "--engine", "temporal", "-n", "team-dev", "--definition", "release", "--mine"); err != nil {
		t.Fatal(err)
	}
	if len(d.seen) != 1 {
		t.Fatalf("console requests: %d", len(d.seen))
	}
	r := d.seen[0]
	if r.Header.Get("Authorization") != "Bearer platform-token" || r.Method != http.MethodGet {
		t.Errorf("request %s %v", r.Method, r.Header)
	}
	if q := r.URL.Query(); q.Get("definition") != "release" || q.Get("submitter") != "alice" {
		t.Errorf("query %v", q)
	}
	if !strings.Contains(d.out.String(), "temporal:team-dev/canvas/release-42") || !strings.Contains(d.out.String(), "gate") {
		t.Errorf("list output:\n%s", d.out.String())
	}

	if err := d.execute(t, "list", "--engine", "temporal", "-A"); err == nil {
		t.Error("durable runs listed across namespaces")
	}

	d.seen = nil
	d.routes["/api/workflows/temporal/team-dev/schedules"] = map[string]any{"schedules": []any{
		map[string]any{"scheduleId": "adhar-deploy-nightly", "paused": false},
	}}
	if err := d.execute(t, "schedule", "list", "--engine", "temporal", "-n", "team-dev"); err != nil {
		t.Fatal(err)
	}
	if len(d.seen) != 1 || !strings.Contains(d.out.String(), "adhar-deploy-nightly") {
		t.Errorf("schedule list: %d requests, output:\n%s", len(d.seen), d.out.String())
	}

	// `cron get` is engine-aware too: --engine temporal reads the durable
	// schedule through the console; without it the CronWorkflow is read.
	d.seen = nil
	d.routes["/api/workflows/temporal/team-dev/schedules/adhar-deploy-nightly"] = map[string]any{
		"scheduleId": "adhar-deploy-nightly", "spec": map[string]any{"cron": "0 2 * * *"}}
	if err := d.execute(t, "schedule", "get", "adhar-deploy-nightly", "--engine", "temporal", "-n", "team-dev", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	if len(d.seen) != 1 || !strings.Contains(d.out.String(), "0 2 * * *") {
		t.Errorf("schedule get --engine temporal: %d requests, output:\n%s", len(d.seen), d.out.String())
	}
	d.seen = nil
	if err := d.execute(t, "schedule", "get", "adhar-deploy-nightly", "-n", "team-dev"); err == nil {
		t.Error("schedule get without --engine must read a CronWorkflow (there is none), not the durable schedule")
	}
	if len(d.seen) != 0 {
		t.Errorf("schedule get without --engine reached the console %d times; Argo is the default", len(d.seen))
	}
}

// trigger starts the scheduled definition as the caller, with the schedule's
// parameters.
func TestScheduleTriggerStartsTheDefinitionAsYou(t *testing.T) {
	def := durableWorkflow("deploy", "team-dev",
		map[string]any{"name": "nightly", "cron": "0 2 * * *", "parameters": map[string]any{"env": "staging"}})
	d := newDurableHarness(t, "alice", nil, def)
	if err := d.execute(t, "schedule", "trigger", "adhar-deploy-nightly", "-n", "team-dev"); err != nil {
		t.Fatal(err)
	}
	run := d.only(t, durable.GVRDurableRun, "team-dev")
	if p, _, _ := unstructured.NestedString(run.Object, "spec", "parameters", "env"); p != "staging" {
		t.Errorf("parameters %v", run.Object["spec"])
	}
	if a, _, _ := unstructured.NestedString(run.Object, "spec", "actor", "username"); a != "alice" {
		t.Errorf("actor %q", a)
	}
	err := d.execute(t, "schedule", "trigger", "adhar-deploy-hourly", "-n", "team-dev")
	if code, _ := helpers.ExitCodeOf(err); code != 2 {
		t.Errorf("unknown schedule: %v", err)
	}
}

// §8.10: every durable verb of the design exists.
func TestEveryDurableVerbOfTheDesignExists(t *testing.T) {
	for _, path := range [][]string{
		{"history"}, {"signal"}, {"query"}, {"cancel"}, {"reset"},
		{"requests", "list"}, {"worker", "list"},
		{"schedule", "list"}, {"schedule", "get"}, {"schedule", "trigger"},
		{"durable", "list"}, {"durable", "get"}, {"durable", "lint"}, {"durable", "convert"},
	} {
		c, rest, err := WorkflowCmd.Find(path)
		if err != nil || len(rest) != 0 || c.Name() != path[len(path)-1] {
			t.Errorf("adhar workflow %s: %v (found %q)", strings.Join(path, " "), err, c.CommandPath())
		}
	}
	for _, c := range []*cobra.Command{listCmd, getCmd, watchCmd, submitCmd, approveCmd, rejectCmd, terminateCmd, resubmitCmd, cronListCmd, temporalCancelCmd} {
		if c.Flags().Lookup("engine") == nil {
			t.Errorf("%s has no --engine", c.CommandPath())
		}
	}
}

// The console client has no verb that writes: every write is a request
// object (INV-T3).
func TestTheCLIHasNoTemporalWritePath(t *testing.T) {
	d := newDurableHarness(t, "alice", nil, durableWorkflow("deploy", "team-dev"))
	for _, args := range [][]string{
		{"submit", "--from", "durable/deploy"},
		{"approve", "temporal:team-dev/canvas/w", "--node", "gate"},
		{"signal", "temporal:team-dev/canvas/w", "go"},
		{"cancel", "temporal:team-dev/canvas/w"},
		{"reset", "temporal:team-dev/canvas/w"},
	} {
		d.seen = nil
		_ = d.execute(t, args...)
		for _, r := range d.seen {
			if r.Method != http.MethodGet {
				t.Errorf("%v sent %s %s to the console", args, r.Method, r.URL.Path)
			}
		}
	}
}

// convert writes the other engine's document, refuses what that engine
// cannot honour (nothing written, exit 1), and lists stated differences.
func TestDurableConvertRefusesWhatItCannotCarry(t *testing.T) {
	d := newDurableHarness(t, "alice", nil)
	dir := t.TempDir()
	write := func(name, body string) string {
		p := dir + "/" + name
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	wt := write("wt.yaml", `apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata: {name: build, namespace: team-dev, resourceVersion: "7", labels: {app: shop}}
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - {name: a, template: step}
  - name: step
    container: {image: "busybox:1.36", command: ["true"], resources: {requests: {cpu: 10m}}}
`)
	if err := d.execute(t, "durable", "convert", "-f", wt, "--to", "temporal"); err != nil {
		t.Fatalf("a common-subset template did not convert: %v\n%s", err, d.out.String())
	}
	var out map[string]any
	if err := yaml.Unmarshal(d.out.Bytes(), &out); err != nil {
		t.Fatalf("%v\n%s", err, d.out.String())
	}
	md := out["metadata"].(map[string]any)
	if out["kind"] != "DurableWorkflow" || out["spec"].(map[string]any)["contract"] != float64(1) || md["resourceVersion"] != nil || md["name"] != "build" {
		t.Errorf("converted:\n%s", d.out.String())
	}

	side := write("side.yaml", strings.Replace(string(mustRead(t, wt)), "    container:", "    sidecars: [{name: s, image: x}]\n    container:", 1))
	err := d.execute(t, "durable", "convert", "-f", side, "--to", "temporal")
	if code, _ := helpers.ExitCodeOf(err); code != 1 || !strings.Contains(d.out.String(), "Argo only: sidecars") {
		t.Errorf("sidecars: %v\n%s", err, d.out.String())
	}
	if strings.Contains(d.out.String(), "DurableWorkflow") {
		t.Errorf("a refused conversion wrote a document:\n%s", d.out.String())
	}

	if err := d.execute(t, "durable", "convert", "-f", wt, "--to", "argo"); err == nil {
		t.Error("--to argo accepted a WorkflowTemplate")
	}
}

func TestDurableListShowsTheSpecHash(t *testing.T) {
	def := durableWorkflow("deploy", "team-dev", map[string]any{"name": "nightly", "cron": "0 2 * * *"})
	d := newDurableHarness(t, "alice", nil, def)
	if err := d.execute(t, "durable", "list", "-n", "team-dev"); err != nil {
		t.Fatal(err)
	}
	hash, _ := durable.SpecHash(def.Object["spec"].(map[string]any))
	if !strings.Contains(d.out.String(), shortHash(hash)) || !strings.Contains(d.out.String(), "nightly") {
		t.Errorf("list:\n%s", d.out.String())
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The durable-run catalogue step (§7.10) runs this CLI from an image with no
// shell, so a run's parameters arrive as ONE JSON argument. A key given twice
// is refused rather than one source silently winning, and a non-string value
// is refused because a DurableRun's parameters are strings.
func TestDurableRunStepPassesParametersInOneArgument(t *testing.T) {
	got, err := mergeParamsJSON(map[string]any{"env": "dev"}, `{"region":"eu","tier":"gold"}`)
	if err != nil || len(got) != 3 || got["region"] != "eu" || got["env"] != "dev" {
		t.Fatalf("merge: %v %v", got, err)
	}
	if _, err := mergeParamsJSON(map[string]any{"env": "dev"}, `{"env":"prod"}`); err == nil {
		t.Fatal("a key in both -p and --parameters-json must be refused")
	}
	if _, err := mergeParamsJSON(nil, `{"replicas":3}`); err == nil {
		t.Fatal("a non-string parameter must be refused")
	}
	if got, err := mergeParamsJSON(nil, `{}`); err != nil || got != nil {
		t.Fatalf("an empty object is no parameters: %v %v", got, err)
	}
	if submitCmd.Flags().Lookup("parameters-json") == nil {
		t.Fatal("submit has no --parameters-json")
	}
}
