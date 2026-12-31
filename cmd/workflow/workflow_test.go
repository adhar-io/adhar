/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/workflows"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

var testNow = time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)

// decisionSent is one decision the CLI asked the console's gate for.
type decisionSent struct{ ns, name, node, decision, comment string }

// fakeArgo stands in for the console's gate (workflows.ArgoGate) and records
// what reached it. err is its answer to every action.
type fakeArgo struct {
	retries   []workflows.RetryOptions
	resubmits []map[string]string
	decisions []decisionSent
	archive   []unstructured.Unstructured
	queries   []workflows.ArchiveQuery
	// archiveCalls records archive retry/resubmit as "<verb> <ns>/<uid>…".
	archiveCalls []string
	err          error
}

func (f *fakeArgo) Retry(_ context.Context, ns, name string, o workflows.RetryOptions) (*workflows.GateRun, error) {
	f.retries = append(f.retries, o)
	if f.err != nil {
		return nil, f.err
	}
	return &workflows.GateRun{Name: name, Namespace: ns, Phase: "Running"}, nil
}

func (f *fakeArgo) ResubmitMemoized(_ context.Context, ns, name string, p map[string]string) (*workflows.GateRun, error) {
	f.resubmits = append(f.resubmits, p)
	if f.err != nil {
		return nil, f.err
	}
	return &workflows.GateRun{Name: name + "-memo", Namespace: ns, Phase: "Pending"}, nil
}

func (f *fakeArgo) Decide(_ context.Context, ns, name, node, decision, comment string) (*workflows.GateDecision, error) {
	f.decisions = append(f.decisions, decisionSent{ns, name, node, decision, comment})
	if f.err != nil {
		return nil, f.err
	}
	return &workflows.GateDecision{Decision: decision, Approver: "carol", NodeID: node}, nil
}

func (f *fakeArgo) ArchiveList(_ context.Context, q workflows.ArchiveQuery) ([]unstructured.Unstructured, string, error) {
	f.queries = append(f.queries, q)
	return f.archive, "", f.err
}

func (f *fakeArgo) ArchiveRetry(ctx context.Context, ns, uid string, o workflows.RetryOptions) (*workflows.GateRun, error) {
	wf, err := f.ArchiveGet(ctx, ns, uid)
	if err != nil {
		return nil, err
	}
	f.archiveCalls = append(f.archiveCalls, "retry "+ns+"/"+uid)
	f.retries = append(f.retries, o)
	return &workflows.GateRun{Name: wf.GetName(), Namespace: ns, Phase: "Running"}, f.err
}

func (f *fakeArgo) ArchiveResubmit(ctx context.Context, ns, uid string, memoized bool, p map[string]string) (*workflows.GateRun, error) {
	wf, err := f.ArchiveGet(ctx, ns, uid)
	if err != nil {
		return nil, err
	}
	f.archiveCalls = append(f.archiveCalls, fmt.Sprintf("resubmit %s/%s memoized=%v", ns, uid, memoized))
	f.resubmits = append(f.resubmits, p)
	return &workflows.GateRun{Name: wf.GetName() + "-again", Namespace: ns, Phase: "Pending"}, f.err
}

func (f *fakeArgo) ArchiveGet(_ context.Context, ns, uid string) (*unstructured.Unstructured, error) {
	for i := range f.archive {
		if string(f.archive[i].GetUID()) == uid && f.archive[i].GetNamespace() == ns {
			return &f.archive[i], nil
		}
	}
	return nil, &workflows.GateError{Status: http.StatusNotFound, Code: "not_found", Detail: "no archived run"}
}

func run(name, ns, phase string, labels map[string]interface{}, nodes map[string]interface{}) *unstructured.Unstructured {
	status := map[string]interface{}{"phase": phase, "startedAt": testNow.Add(-5 * time.Minute).Format(time.RFC3339)}
	if nodes != nil {
		status["nodes"] = nodes
	}
	meta := map[string]interface{}{
		"name": name, "namespace": ns, "uid": "uid-" + name,
		"creationTimestamp": testNow.Add(-5 * time.Minute).Format(time.RFC3339),
		"annotations":       map[string]interface{}{workflows.AnnotationSubmittedBy: "alice"},
	}
	if labels != nil {
		meta["labels"] = labels
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Workflow", "metadata": meta,
		"spec":   map[string]interface{}{"workflowTemplateRef": map[string]interface{}{"name": "nightly"}},
		"status": status,
	}}
}

func waitingNode(id, display string, outputs ...string) map[string]interface{} {
	n := map[string]interface{}{
		"id": id, "name": "r." + display, "displayName": display, "type": "Suspend", "phase": "Running",
		"inputs": map[string]interface{}{"parameters": []interface{}{
			map[string]interface{}{"name": "approvers", "value": "release-managers"},
			map[string]interface{}{"name": "forbidSelfApproval", "value": "true"},
		}},
	}
	if len(outputs) > 0 {
		var ps []interface{}
		for _, o := range outputs {
			// As Argo records an output a suspend node waits for: valueFrom.supplied.
			ps = append(ps, map[string]interface{}{"name": o, "valueFrom": map[string]interface{}{"supplied": map[string]interface{}{}}})
		}
		n["outputs"] = map[string]interface{}{"parameters": ps}
	}
	return n
}

func tmpl(name, ns string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "WorkflowTemplate",
		"metadata": map[string]interface{}{"name": name, "namespace": ns},
		"spec": map[string]interface{}{"entrypoint": "main", "arguments": map[string]interface{}{"parameters": []interface{}{
			map[string]interface{}{"name": "env", "value": "dev"},
		}}},
	}}
}

type harness struct {
	cl   *clients
	dc   *dynamicfake.FakeDynamicClient
	cs   *kfake.Clientset
	argo *fakeArgo
	out  *bytes.Buffer
}

// newHarness wires fake clients into every command and fixes the clock, the
// output and the flags, restoring them afterwards.
func newHarness(t *testing.T, user string, groups []string, objs ...runtime.Object) *harness {
	t.Helper()
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		workflows.WorkflowGVR:                "WorkflowList",
		workflows.WorkflowTemplateGVR:        "WorkflowTemplateList",
		workflows.ClusterWorkflowTemplateGVR: "ClusterWorkflowTemplateList",
		workflows.CronWorkflowGVR:            "CronWorkflowList",
		workflows.WorkflowEventBindingGVR:    "WorkflowEventBindingList",
	}, objs...)
	// The API server fills generateName; the fake does not.
	generated := 0
	dc.PrependReactor("create", "workflows", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if u, ok := a.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured); ok && u.GetName() == "" {
			generated++
			u.SetName(fmt.Sprintf("%sgen%d", u.GetGenerateName(), generated))
		}
		return false, nil, nil
	})
	cs := kfake.NewSimpleClientset()
	cs.PrependReactor("create", "selfsubjectreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authenticationv1.SelfSubjectReview{Status: authenticationv1.SelfSubjectReviewStatus{
			UserInfo: authenticationv1.UserInfo{Username: user, Groups: groups}}}, nil
	})
	h := &harness{dc: dc, cs: cs, argo: &fakeArgo{}, out: &bytes.Buffer{}}
	h.cl = &clients{dc: dc, cs: cs, namespace: "team-dev", argo: h.argo}

	prevConnect, prevOut, prevNow, prevPoll, prevResync := connect, stdout, now, pollInterval, resync
	connect = func(*cobra.Command) (*clients, error) { return h.cl, nil }
	stdout = h.out
	now = func() time.Time { return testNow }
	pollInterval = time.Millisecond
	resync = 20 * time.Millisecond
	t.Cleanup(func() {
		connect, stdout, now, pollInterval, resync = prevConnect, prevOut, prevNow, prevPoll, prevResync
		resetFlags()
	})
	resetFlags()
	return h
}

func resetFlags() {
	namespaceFlag, outputFlag, tokenFlag = "", "table", ""
	listAll, listTemplate, listPhase, listMine, listArchived, listLimit, listSince = false, "", "", false, false, 200, ""
	submitFrom, submitParams, submitWait, submitWatch, submitTimeout = "", nil, false, false, 0
	terminateYes = false
	retryRestartSuccessful, retryNodeSelector, retryParams = false, "", nil
	resubmitMemoized, resubmitParams = false, nil
	archiveRetryRestartSuccessful, archiveRetryNodeSelector, archiveRetryParams = false, "", nil
	archiveResubmitMemoized, archiveResubmitParams = false, nil
	decideNode, decideComment = "", ""
	logsNode, logsContainer, logsFollow = "", "main", false
	cronAll, cronRunWait, cronRunWatch, cronRunTimeout = false, false, false, 0
	triggerAll, triggerTemplate, triggerClusterTemplate, triggerSelector, triggerParams = false, "", false, "", nil
	triggerEvent, triggerSubject, triggerDryRun, triggerData, triggerYes = "", "", false, "", false
	for _, c := range append([]*cobra.Command{WorkflowCmd}, allCommands(WorkflowCmd)...) {
		c.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false })
	}
}

// execute runs `adhar workflow <args>` the way a person types it.
func (h *harness) execute(t *testing.T, args ...string) error {
	t.Helper()
	h.out.Reset()
	resetFlags()
	WorkflowCmd.SetArgs(args)
	WorkflowCmd.SetOut(h.out)
	WorkflowCmd.SetErr(h.out)
	_, err := WorkflowCmd.ExecuteC()
	return err
}

func (h *harness) get(t *testing.T, ns, name string) *unstructured.Unstructured {
	t.Helper()
	wf, err := h.dc.Resource(workflows.WorkflowGVR).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get %s/%s: %v", ns, name, err)
	}
	return wf
}

// Acceptance 6 of design 0026 W1: every action the console offers on a run,
// a template, the archive or a schedule has a CLI verb.
func TestEveryConsoleRunActionHasACLIVerb(t *testing.T) {
	have := map[string]bool{}
	for _, c := range allCommands(WorkflowCmd) {
		have[c.CommandPath()] = true
	}
	for _, verb := range []string{
		"list", "get", "watch", "submit", "logs", "stop", "suspend", "resume", "terminate",
		"retry", "resubmit", "approve", "reject", "delete",
		"archive list", "archive get", "archive retry", "archive resubmit",
		"cron list", "cron suspend", "cron resume",
		// Durable runs (design 0029 §9): the console's Temporal views and actions.
		"durable list", "durable get", "durable lint", "durable convert",
		"signal", "cancel", "reset", "history", "query",
		"requests list", "worker list", "cron get", "cron trigger",
	} {
		if !have["workflow "+verb] {
			t.Errorf("adhar workflow lacks %q", verb)
		}
	}
	// The verbs both engines serve choose one with --engine; without it a
	// durable run reachable from the console has no CLI form at all.
	for _, c := range allCommands(WorkflowCmd) {
		path := strings.TrimPrefix(c.CommandPath(), "workflow ")
		switch path {
		case "list", "get", "watch", "submit", "approve", "reject", "terminate", "resubmit", "cron list", "cron get":
			if c.Flags().Lookup("engine") == nil {
				t.Errorf("adhar workflow %s has no --engine: it cannot reach a durable run", path)
			}
		}
	}
}

func allCommands(c *cobra.Command) []*cobra.Command {
	var out []*cobra.Command
	for _, s := range c.Commands() {
		out = append(out, s)
		out = append(out, allCommands(s)...)
	}
	return out
}

// submit references the template with the given parameters, in the
// kubeconfig context's namespace, and refuses an undeclared parameter before
// creating anything.
func TestSubmitStartsTheTemplateWithItsParameters(t *testing.T) {
	h := newHarness(t, "alice", nil, tmpl("nightly", "team-dev"))
	if err := h.execute(t, "submit", "--from", "template/nightly", "-p", "env=test", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	list, _ := h.dc.Resource(workflows.WorkflowGVR).Namespace("team-dev").List(context.Background(), metav1.ListOptions{})
	if len(list.Items) != 1 {
		t.Fatalf("%d runs created", len(list.Items))
	}
	wf := list.Items[0]
	ref, _, _ := unstructured.NestedString(wf.Object, "spec", "workflowTemplateRef", "name")
	params, _, _ := unstructured.NestedSlice(wf.Object, "spec", "arguments", "parameters")
	if ref != "nightly" || len(params) != 1 || params[0].(map[string]interface{})["value"] != "test" {
		t.Errorf("run %v", wf.Object)
	}
	if _, found, _ := unstructured.NestedString(wf.Object, "spec", "serviceAccountName"); found {
		t.Error("submit must never choose a service account")
	}
	if err := h.execute(t, "submit", "--from", "template/nightly", "-p", "region=eu"); err == nil || !strings.Contains(err.Error(), "not a parameter") {
		t.Errorf("an undeclared parameter: %v", err)
	}
	list, _ = h.dc.Resource(workflows.WorkflowGVR).Namespace("team-dev").List(context.Background(), metav1.ListOptions{})
	if len(list.Items) != 1 {
		t.Error("a refused submission must create nothing")
	}
	if err := h.execute(t, "submit", "--from", "template/missing", "-n", "team-dev"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("a missing template: %v", err)
	}
}

// --wait ends with the run's outcome as the exit code.
func TestSubmitWaitExitsWithTheOutcome(t *testing.T) {
	h := newHarness(t, "alice", nil, tmpl("nightly", "team-dev"))
	done := make(chan error, 1)
	go func() { done <- h.execute(t, "submit", "--from", "nightly", "--wait", "--timeout", "5s") }()
	// Wait for the run, then finish it as the controller would.
	var name string
	for i := 0; i < 500 && name == ""; i++ {
		list, _ := h.dc.Resource(workflows.WorkflowGVR).Namespace("team-dev").List(context.Background(), metav1.ListOptions{})
		if len(list.Items) == 1 {
			name = list.Items[0].GetName()
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if name == "" {
		t.Fatal("no run was created")
	}
	wf := h.get(t, "team-dev", name)
	_ = unstructured.SetNestedField(wf.Object, "Failed", "status", "phase")
	if _, err := h.dc.Resource(workflows.WorkflowGVR).Namespace("team-dev").Update(context.Background(), wf, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	err := <-done
	if code, ok := helpers.ExitCodeOf(err); !ok || code != workflows.ExitFailed || err.Error() != "exit 1" {
		t.Errorf("a failed run must end submit --wait with exit 1 (not a timeout): %v", err)
	}
}

// The workflow-level controls are spec patches made as the caller; terminate
// needs --yes and is refused for game days (INV-8); resume does not decide
// an approval.
func TestControlsPatchTheRunAndGuardTerminate(t *testing.T) {
	gd := run("gameday-x", "team", "Running", map[string]interface{}{workflows.LabelChaosGameDay: "true"}, nil)
	waiting := run("rel-x", "team", "Running", nil, map[string]interface{}{"n1": waitingNode("n1", "approve")})
	h := newHarness(t, "bob", nil, run("r", "team", "Running", nil, nil), gd, waiting, run("old", "team", "Succeeded", nil, nil))

	if err := h.execute(t, "stop", "team/r"); err != nil {
		t.Fatal(err)
	}
	if s, _, _ := unstructured.NestedString(h.get(t, "team", "r").Object, "spec", "shutdown"); s != "Stop" {
		t.Errorf("stop: shutdown=%q", s)
	}
	if err := h.execute(t, "terminate", "team/gameday-x", "--yes"); err == nil || !strings.Contains(err.Error(), "game day") {
		t.Errorf("a game day must not be terminated: %v", err)
	}
	if s, _, _ := unstructured.NestedString(h.get(t, "team", "gameday-x").Object, "spec", "shutdown"); s != "" {
		t.Errorf("the game day was patched: %q", s)
	}
	if err := h.execute(t, "delete", "team/gameday-x"); err == nil || !strings.Contains(err.Error(), "game day") {
		t.Errorf("deleting a running game day skips its exit handler as terminate would: %v", err)
	}
	if _, err := h.dc.Resource(workflows.WorkflowGVR).Namespace("team").Get(context.Background(), "gameday-x", metav1.GetOptions{}); err != nil {
		t.Errorf("the running game day was deleted: %v", err)
	}
	if err := h.execute(t, "stop", "team/gameday-x"); err != nil {
		t.Errorf("a game day is stopped, not terminated: %v", err)
	}
	if err := h.execute(t, "terminate", "team/rel-x"); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Errorf("terminate without --yes: %v", err)
	}
	if err := h.execute(t, "terminate", "team/rel-x", "--yes"); err != nil {
		t.Fatal(err)
	}
	if s, _, _ := unstructured.NestedString(h.get(t, "team", "rel-x").Object, "spec", "shutdown"); s != "Terminate" {
		t.Errorf("terminate: %q", s)
	}
	if err := h.execute(t, "stop", "team/old"); err == nil || !strings.Contains(err.Error(), "already ended") {
		t.Errorf("stopping a finished run: %v", err)
	}

	if err := h.execute(t, "suspend", "team/old"); err == nil {
		t.Error("suspending a finished run must be refused")
	}
	h2 := newHarness(t, "bob", nil, run("r", "team", "Running", nil, nil), waiting)
	if err := h2.execute(t, "suspend", "team/r"); err != nil {
		t.Fatal(err)
	}
	if s, _, _ := unstructured.NestedBool(h2.get(t, "team", "r").Object, "spec", "suspend"); !s {
		t.Error("suspend did not set spec.suspend")
	}
	if err := h2.execute(t, "resume", "team/r"); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := unstructured.NestedBool(h2.get(t, "team", "r").Object, "spec", "suspend"); found {
		t.Error("resume must clear spec.suspend")
	}
	if err := h2.execute(t, "resume", "team/rel-x"); err == nil || !strings.Contains(err.Error(), "approve or reject") {
		t.Errorf("resume on a waiting approval must point at approve: %v", err)
	}
	if err := h2.execute(t, "delete", "team/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := h2.dc.Resource(workflows.WorkflowGVR).Namespace("team").Get(context.Background(), "r", metav1.GetOptions{}); err == nil {
		t.Error("delete left the run")
	}
}

// approve signs the decision with the identity the API server reports,
// applies the step's approvers and separation of duties, and sends set +
// resume for exactly that node.
func TestApproveAsksTheConsoleForTheDecision(t *testing.T) {
	nodes := map[string]interface{}{"n1": waitingNode("n1", "approve", "decision", "approver")}
	h := newHarness(t, "carol", []string{"oidc:release-managers"}, run("rel", "team", "Running", nil, nodes))
	if err := h.execute(t, "approve", "team/rel", "--comment", "LGTM"); err != nil {
		t.Fatal(err)
	}
	if want := []decisionSent{{"team", "rel", "n1", "approve", "LGTM"}}; fmt.Sprint(h.argo.decisions) != fmt.Sprint(want) {
		t.Errorf("decisions %v, want %v", h.argo.decisions, want)
	}
	if !strings.Contains(h.out.String(), "as carol") {
		t.Errorf("the output must name who the console signed the decision as: %q", h.out.String())
	}

	// The approver rule is the console's: its refusal is the answer, and it is
	// not a token problem (no exit 3).
	self := newHarness(t, "alice", []string{"release-managers"}, run("rel", "team", "Running", nil, nodes))
	self.argo.err = &workflows.GateError{Status: http.StatusForbidden, Code: "self_approval_forbidden", Detail: "You submitted this run, and its approval forbids self-approval. Ask another approver."}
	err := self.execute(t, "approve", "team/rel")
	if err == nil || !strings.Contains(err.Error(), "forbids self-approval") {
		t.Errorf("self-approval: %v", err)
	}
	if _, ok := helpers.ExitCodeOf(err); ok {
		t.Errorf("a refusal of the decision is not exit 3: %v", err)
	}
	// Two waiting steps: --node is required, and resolves by display name.
	two := map[string]interface{}{"n1": waitingNode("n1", "qa", "decision"), "n2": waitingNode("n2", "security", "decision")}
	h2 := newHarness(t, "carol", []string{"release-managers"}, run("rel", "team", "Running", nil, two))
	if err := h2.execute(t, "reject", "team/rel"); err == nil || !strings.Contains(err.Error(), "--node") {
		t.Errorf("ambiguous: %v", err)
	}
	if len(h2.argo.decisions) != 0 {
		t.Error("an ambiguous decision reached the console")
	}
	if err := h2.execute(t, "reject", "team/rel", "--node", "security"); err != nil {
		t.Fatal(err)
	}
	if d := h2.argo.decisions[0]; d.node != "n2" || d.decision != "reject" {
		t.Errorf("reject %+v", d)
	}
}

// retry goes to argo-server only for a failed run; resubmit is a create as
// the caller unless memoized.
func TestRetryAndResubmitTakeTheRightPath(t *testing.T) {
	steps := map[string]interface{}{
		"bad-b": map[string]interface{}{"id": "bad-b", "name": "bad.build", "displayName": "build", "templateName": "compile", "type": "Pod", "phase": "Succeeded"},
		"bad-d": map[string]interface{}{"id": "bad-d", "name": "bad.deploy", "displayName": "deploy", "templateName": "deploy", "type": "Pod", "phase": "Failed"},
	}
	h := newHarness(t, "bob", nil, tmpl("nightly", "team"), run("ok", "team", "Running", nil, nil), run("bad", "team", "Failed", map[string]interface{}{workflows.LabelWorkflowTemplate: "nightly", workflows.LabelPhase: "Failed"}, steps))
	if err := h.execute(t, "retry", "team/ok"); err == nil || !strings.Contains(err.Error(), "only a run that has ended") {
		t.Errorf("retrying a running run: %v", err)
	}
	if len(h.argo.retries) != 0 {
		t.Fatal("a refused retry reached argo-server")
	}
	if err := h.execute(t, "retry", "team/bad", "--restart-successful"); err == nil || !strings.Contains(err.Error(), "--node-field-selector") {
		t.Errorf("restart-successful without a selector: %v", err)
	}
	if err := h.execute(t, "retry", "team/bad", "--restart-successful", "--node-field-selector", "templateName=deploy"); err != nil {
		t.Fatal(err)
	}
	// The console retries a step by id: the selector is resolved against the run.
	if len(h.argo.retries) != 1 || !h.argo.retries[0].RestartSuccessful || h.argo.retries[0].NodeFieldSelector != "id=bad-d" {
		t.Errorf("retries %+v", h.argo.retries)
	}
	if err := h.execute(t, "retry", "team/bad", "--restart-successful", "--node-field-selector", "type=Pod"); err == nil || len(h.argo.retries) != 1 {
		t.Errorf("a selector that does not name one step must be refused before the console: %v", err)
	}

	// The run's spec carries only the arguments it was given, so -p is
	// checked against the template it references, as submit checks it.
	if err := h.execute(t, "resubmit", "team/bad", "-p", "region=eu"); err == nil || !strings.Contains(err.Error(), "not a parameter") {
		t.Errorf("resubmit with a parameter the template does not declare: %v", err)
	}
	if err := h.execute(t, "resubmit", "team/bad", "-p", "env=test"); err != nil {
		t.Fatal(err)
	}
	list, _ := h.dc.Resource(workflows.WorkflowGVR).Namespace("team").List(context.Background(), metav1.ListOptions{LabelSelector: workflows.LabelResubmittedFrom + "=bad"})
	if len(list.Items) != 1 || len(h.argo.resubmits) != 0 {
		t.Fatalf("plain resubmit: %d created, %d through argo-server", len(list.Items), len(h.argo.resubmits))
	}
	if _, ok := list.Items[0].GetLabels()[workflows.LabelPhase]; ok {
		t.Error("the old run's phase label was carried over")
	}
	if err := h.execute(t, "resubmit", "team/bad", "--memoized"); err != nil {
		t.Fatal(err)
	}
	if len(h.argo.resubmits) != 1 {
		t.Error("a memoized resubmit must go through argo-server")
	}
}

// retry follows argo-server's own rule (v4.1.6 FormulateRetryWorkflow): a run
// that ENDED Failed or Error — a stopped or terminated one included, since a
// retry clears spec.shutdown — and a succeeded one only with
// --restart-successful and a selector. A run still going is refused.
func TestRetryTakesWhatArgoServerRetries(t *testing.T) {
	stopped := run("stopped", "team", "Failed", nil, nil)
	_ = unstructured.SetNestedField(stopped.Object, "Stop", "spec", "shutdown")
	terminated := run("terminated", "team", "Error", nil, nil)
	_ = unstructured.SetNestedField(terminated.Object, "Terminate", "spec", "shutdown")
	suspended := run("paused", "team", "Running", nil, nil)
	_ = unstructured.SetNestedField(suspended.Object, true, "spec", "suspend")
	done := run("done", "team", "Succeeded", nil, map[string]interface{}{
		"done-d": map[string]interface{}{"id": "done-d", "name": "done.deploy", "displayName": "deploy", "templateName": "deploy", "type": "Pod", "phase": "Succeeded"},
	})
	h := newHarness(t, "bob", nil, stopped, terminated, suspended, done, run("queued", "team", "Pending", nil, nil))
	for _, r := range []string{"stopped", "terminated"} {
		if err := h.execute(t, "retry", "team/"+r); err != nil {
			t.Errorf("a %s run is retryable: %v", r, err)
		}
	}
	for _, r := range []string{"paused", "queued", "done"} {
		if err := h.execute(t, "retry", "team/"+r); err == nil {
			t.Errorf("retry of the %s run must be refused", r)
		}
	}
	if err := h.execute(t, "retry", "team/done", "--restart-successful", "--node-field-selector", "templateName=deploy"); err != nil {
		t.Errorf("a succeeded run is retried with --restart-successful and a selector: %v", err)
	}
	if len(h.argo.retries) != 3 {
		t.Errorf("%d retries reached argo-server, want 3", len(h.argo.retries))
	}
}

// No platform token the console accepts — no sign-in at all, or one it
// refuses — is exit 3, as the design's CLI contract says. On a cluster with no
// argo-server at all, the answer is that, not a request to sign in. The
// console refusing the ACTION (RBAC, the approver rule) is not exit 3.
func TestArgoServerActionsWithoutAPlatformTokenExitThree(t *testing.T) {
	absent := newHarness(t, "bob", nil, run("bad", "team", "Failed", nil, nil))
	absent.argo.err = workflows.ErrNoGateToken
	err := absent.execute(t, "retry", "team/bad")
	if _, ok := helpers.ExitCodeOf(err); ok || err == nil || !strings.Contains(err.Error(), "argo-server is not running") {
		t.Errorf("no argo-server Service: %v", err)
	}
	for _, e := range []error{workflows.ErrNoGateToken, &workflows.GateError{Status: 401, Code: "invalid_bearer", Detail: "token expired"}} {
		h := newHarness(t, "bob", nil, run("bad", "team", "Failed", nil, nil))
		if _, err := h.cs.CoreV1().Services("adhar-system").Create(context.Background(), &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "argo-server", Namespace: "adhar-system"}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		h.argo.err = e
		err := h.execute(t, "retry", "team/bad")
		if code, ok := helpers.ExitCodeOf(err); !ok || code != exitNeedsToken {
			t.Errorf("%v: exit %d %v", e, code, ok)
		}
	}
	refused := &workflows.GateError{Status: 403, Code: "forbidden", Detail: `not permitted. It needs the Kubernetes RBAC permission "update workflows.argoproj.io in namespace team".`}
	if _, ok := helpers.ExitCodeOf(argoErr(refused)); ok {
		t.Error("the console refusing the action is the caller's rights, not exit 3")
	}
}

// list: the phase label selects server side, the CLI's own states and --mine
// client side, and --archived adds the archive without duplicating live runs.
func TestListFiltersAndMergesTheArchive(t *testing.T) {
	waiting := run("rel", "team", "Running", map[string]interface{}{workflows.LabelPhase: "Running"}, map[string]interface{}{"n1": waitingNode("n1", "approve")})
	mine := run("mine", "team", "Failed", map[string]interface{}{workflows.LabelPhase: "Failed"}, nil)
	_ = unstructured.SetNestedField(mine.Object, "bob", "metadata", "annotations", workflows.AnnotationSubmittedBy)
	h := newHarness(t, "bob", nil, waiting, mine, run("other", "team", "Succeeded", map[string]interface{}{workflows.LabelPhase: "Succeeded"}, nil))
	names := func() []string {
		var rows []workflows.Summary
		if err := json.Unmarshal(h.out.Bytes(), &rows); err != nil {
			t.Fatalf("output %q: %v", h.out.String(), err)
		}
		var out []string
		for _, r := range rows {
			n := r.Name
			if r.Archived {
				n += "*"
			}
			out = append(out, n)
		}
		return out
	}
	if err := h.execute(t, "list", "-n", "team", "--phase", "waiting", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	if got := names(); len(got) != 1 || got[0] != "rel" {
		t.Errorf("--phase waiting: %v", got)
	}
	if err := h.execute(t, "list", "-n", "team", "--mine", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	if got := names(); len(got) != 1 || got[0] != "mine" {
		t.Errorf("--mine: %v", got)
	}
	archived := *run("gone", "team", "Succeeded", nil, nil)
	h.argo.archive = []unstructured.Unstructured{archived, *mine}
	if err := h.execute(t, "list", "-n", "team", "--archived", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names(), ","); !strings.Contains(got, "gone*") || strings.Contains(got, "mine*") {
		t.Errorf("--archived: %v", got)
	}
	if got := names(); len(got) != 4 {
		t.Errorf("a run both live and archived must be listed once: %v", got)
	}
	if q := h.argo.queries[0]; q.Namespace != "team" {
		t.Errorf("archive query %+v", q)
	}
	if err := h.execute(t, "list", "-A", "--archived"); err == nil {
		t.Error("--archived with -A must be refused: the archive is read one namespace at a time")
	}
	if err := h.execute(t, "list", "--phase", "bogus"); err == nil {
		t.Error("an unknown phase must be refused")
	}
}

// get draws the tree and lists the waiting steps with their ids.
func TestGetShowsTheTreeAndTheWaitingSteps(t *testing.T) {
	nodes := map[string]interface{}{
		"rel": map[string]interface{}{"id": "rel", "name": "rel", "displayName": "rel", "type": "DAG", "phase": "Running", "children": []interface{}{"b"}},
		"b":   map[string]interface{}{"id": "b", "name": "rel.build", "displayName": "build", "type": "Pod", "phase": "Succeeded", "boundaryID": "rel"},
		"n1":  mergeMap(waitingNode("n1", "approve"), map[string]interface{}{"boundaryID": "rel"}),
	}
	h := newHarness(t, "bob", nil, run("rel", "team", "Running", nil, nodes))
	if err := h.execute(t, "get", "team/rel"); err != nil {
		t.Fatal(err)
	}
	out := h.out.String()
	for _, want := range []string{"team/rel", "├─ approve", "└─ build", "Waiting for a decision", "(node n1)", "approvers: release-managers", "adhar workflow approve team/rel"} {
		if !strings.Contains(out, want) {
			t.Errorf("get output lacks %q:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line != "" && !strings.HasPrefix(line, helpers.Gutter) {
			t.Errorf("a line is not behind the gutter: %q", line)
		}
	}
}

func mergeMap(a, b map[string]interface{}) map[string]interface{} {
	for k, v := range b {
		a[k] = v
	}
	return a
}

// logs reads the pods of the run by Argo's labels and node annotations, and
// says where a cleaned-up run's logs went.
func TestLogsReadsTheStepPodsOrPointsAtLoki(t *testing.T) {
	nodes := map[string]interface{}{"n-build": map[string]interface{}{"id": "n-build", "name": "r.build", "displayName": "build", "type": "Pod", "phase": "Succeeded"}}
	h := newHarness(t, "bob", nil, run("r", "team", "Running", nil, nodes), run("old", "team", "Succeeded", nil, nil))
	pod := func(name, nodeID string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team",
			Labels:      map[string]string{workflows.LabelPodWorkflow: "r"},
			Annotations: map[string]string{workflows.AnnotationPodNodeID: nodeID, workflows.AnnotationPodNodeName: "r." + nodeID}},
			Status: corev1.PodStatus{Phase: corev1.PodSucceeded}}
	}
	for _, p := range []*corev1.Pod{pod("r-build-1", "n-build"), pod("r-test-2", "n-test")} {
		if _, err := h.cs.CoreV1().Pods("team").Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.execute(t, "logs", "team/r", "--node", "build"); err != nil {
		t.Fatal(err)
	}
	if out := h.out.String(); !strings.Contains(out, "r-build-1") || strings.Contains(out, "r-test-2") {
		t.Errorf("--node build:\n%s", out)
	}
	if err := h.execute(t, "logs", "team/old"); err != nil {
		t.Fatal(err)
	}
	if out := h.out.String(); !strings.Contains(out, "Loki") || !strings.Contains(out, `pod=~"old-.*"`) {
		t.Errorf("a cleaned-up run must point at Loki:\n%s", out)
	}
	if err := h.execute(t, "logs", "team/r", "-c", "sidecar"); err == nil {
		t.Error("an unknown container must be refused")
	}
}

// The archive is read through argo-server for one namespace; a UID from
// another namespace is not found.
func TestArchiveGetIsPinnedToTheNamespace(t *testing.T) {
	h := newHarness(t, "bob", nil)
	h.argo.archive = []unstructured.Unstructured{*run("gone", "team", "Succeeded", nil, nil)}
	if err := h.execute(t, "archive", "get", "team/uid-gone", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	if err := h.execute(t, "archive", "get", "other/uid-gone"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("a UID asked for in another namespace: %v", err)
	}
	if err := h.execute(t, "archive", "list", "-n", "team", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	if q := h.argo.queries[len(h.argo.queries)-1]; q.Namespace != "team" {
		t.Errorf("query %+v", q)
	}
}

// cron list reads v4 schedules (and the removed singular field); suspend and
// resume patch spec.suspend.
func TestCronListSuspendResume(t *testing.T) {
	cron := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "CronWorkflow",
		"metadata": map[string]interface{}{"name": "hourly", "namespace": "team"},
		"spec": map[string]interface{}{"schedules": []interface{}{"0 * * * *"}, "timezone": "Asia/Singapore",
			"workflowSpec": map[string]interface{}{"workflowTemplateRef": map[string]interface{}{"name": "sync"}}},
		"status": map[string]interface{}{"succeeded": int64(3), "failed": int64(1)},
	}}
	h := newHarness(t, "bob", nil, cron)
	if err := h.execute(t, "cron", "list", "-n", "team", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	var rows []CronRow
	if err := json.Unmarshal(h.out.Bytes(), &rows); err != nil || len(rows) != 1 || rows[0].Schedules[0] != "0 * * * *" || rows[0].From != "template/sync" || rows[0].Succeeded != 3 {
		t.Fatalf("rows %+v %v", rows, err)
	}
	if err := h.execute(t, "cron", "suspend", "team/hourly"); err != nil {
		t.Fatal(err)
	}
	got, _ := h.dc.Resource(workflows.CronWorkflowGVR).Namespace("team").Get(context.Background(), "hourly", metav1.GetOptions{})
	if s, _, _ := unstructured.NestedBool(got.Object, "spec", "suspend"); !s {
		t.Error("cron suspend did not set spec.suspend")
	}
	if err := h.execute(t, "cron", "resume", "team/hourly"); err != nil {
		t.Fatal(err)
	}
	got, _ = h.dc.Resource(workflows.CronWorkflowGVR).Namespace("team").Get(context.Background(), "hourly", metav1.GetOptions{})
	if s, _, _ := unstructured.NestedBool(got.Object, "spec", "suspend"); s {
		t.Error("cron resume did not clear spec.suspend")
	}
}

// watch returns at once for a finished run, with its outcome.
func TestWatchExitsWithTheRunsOutcome(t *testing.T) {
	stopped := run("s", "team", "Failed", nil, nil)
	_ = unstructured.SetNestedField(stopped.Object, "Stop", "spec", "shutdown")
	h := newHarness(t, "bob", nil, run("ok", "team", "Succeeded", nil, nil), stopped)
	if err := h.execute(t, "watch", "team/ok"); err != nil {
		t.Errorf("a succeeded run: %v", err)
	}
	err := h.execute(t, "watch", "team/s")
	if code, ok := helpers.ExitCodeOf(err); !ok || code != workflows.ExitStopped {
		t.Errorf("a stopped run must exit 4: %v", err)
	}
	if err := h.execute(t, "watch", "team/nope"); err == nil || errors.Is(err, context.Canceled) {
		t.Errorf("a missing run: %v", err)
	}
}

// A game day that has ended may be deleted; only an unfinished one is held.
func TestAnEndedGameDayMayBeDeleted(t *testing.T) {
	ended := run("gameday-y", "team", "Failed", map[string]interface{}{workflows.LabelGameDayRun: "y"}, nil)
	_ = unstructured.SetNestedField(ended.Object, "Stop", "spec", "shutdown")
	h := newHarness(t, "bob", nil, ended)
	if err := h.execute(t, "delete", "team/gameday-y"); err != nil {
		t.Errorf("an ended game day: %v", err)
	}
}

// With --token, argo-server acts as the token's owner, so that is who signs the
// decision and who separation of duties is checked against — not the
// kubeconfig's certificate user.
// A plain `suspend: {}` declares no decision output: reject marks it Failed
// without resuming it, as the console does.
func TestRejectEndsAPlainSuspendAsTheConsoleDoes(t *testing.T) {
	plain := map[string]interface{}{"p": map[string]interface{}{"id": "p", "name": "r.wait", "displayName": "wait", "type": "Suspend", "phase": "Running"}}
	h := newHarness(t, "bob", nil, run("r", "team", "Running", nil, plain))
	if err := h.execute(t, "reject", "team/r", "--comment", "not now"); err != nil {
		t.Fatal(err)
	}
	// The console's setBody turns a reject on a node with no decision output
	// into phase Failed without a resume (handler_test.ts); the CLI names it.
	if d := h.argo.decisions[0]; d.node != "p" || d.decision != "reject" || d.comment != "not now" {
		t.Errorf("reject on a plain suspend: %+v", d)
	}
	// A Pending suspend node is not waiting yet: nothing to decide.
	pending := map[string]interface{}{"p": map[string]interface{}{"id": "p", "name": "r.wait", "displayName": "wait", "type": "Suspend", "phase": "Pending"}}
	h2 := newHarness(t, "bob", nil, run("r", "team", "Running", nil, pending))
	if err := h2.execute(t, "approve", "team/r"); err == nil || !strings.Contains(err.Error(), "no step") {
		t.Errorf("approve with no Running suspend node: %v", err)
	}
	if err := h2.execute(t, "approve", "team/r", "--node", "p"); err == nil || len(h2.argo.decisions) != 0 {
		t.Errorf("approve on a node that is not suspended must be refused before argo-server: %v", err)
	}
}

// list reads every page before it cuts: the API server pages in name order,
// so a limit sent with the request would keep the alphabetically first runs,
// not the newest. -A that the caller may not do says to name a namespace.
func TestListReadsEveryPageAndKeepsTheNewest(t *testing.T) {
	h := newHarness(t, "bob", nil)
	old := func(name string, ago time.Duration) unstructured.Unstructured {
		r := run(name, "team", "Succeeded", nil, nil)
		_ = unstructured.SetNestedField(r.Object, testNow.Add(-ago).Format(time.RFC3339), "metadata", "creationTimestamp")
		return *r
	}
	pages := map[string][]unstructured.Unstructured{
		"":   {old("a-oldest", 5*time.Hour), old("b-old", 4*time.Hour)},
		"p2": {old("c-mid", 3*time.Hour)},
		"p3": {old("z-newest", time.Minute)},
	}
	next := map[string]string{"": "p2", "p2": "p3", "p3": ""}
	var calls []int64
	h.dc.PrependReactor("list", "workflows", func(a k8stesting.Action) (bool, runtime.Object, error) {
		la := a.(k8stesting.ListActionImpl)
		if la.GetNamespace() == "" {
			return true, nil, apierrors.NewForbidden(workflows.WorkflowGVR.GroupResource(), "", errors.New("cluster-wide list"))
		}
		opts := la.ListOptions
		calls = append(calls, opts.Limit)
		l := &unstructured.UnstructuredList{Items: pages[opts.Continue]}
		l.SetContinue(next[opts.Continue])
		return true, l, nil
	})
	if err := h.execute(t, "list", "-n", "team", "--limit", "1", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	var rows []workflows.Summary
	if err := json.Unmarshal(h.out.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Name != "z-newest" || len(calls) != 3 {
		t.Errorf("--limit 1 must be the newest run of all pages: %+v after %d requests", rows, len(calls))
	}
	if err := h.execute(t, "list", "-A"); err == nil || !strings.Contains(err.Error(), "-n") {
		t.Errorf("-A forbidden must say to name a namespace: %v", err)
	}
}

// The CLI has ONE left margin. helpers.CreateMuted and CreateWarning already
// indent, so wrapping them in say/Indent again drew a second gutter on every
// "nothing here" line, warning and log banner.
func TestMessagesSitAtTheGutterOnce(t *testing.T) {
	nodes := map[string]interface{}{"n1": waitingNode("n1", "approve")}
	h := newHarness(t, "bob", nil, run("rel", "team", "Running", nil, nodes), run("old", "team", "Succeeded", nil, nil))
	// Deliberate sub-items sit two further in, under the line they belong to.
	sub := []string{helpers.IconBullet, "adhar workflow", "{namespace="}
	check := func(what string) {
		t.Helper()
		for _, line := range strings.Split(strings.TrimRight(h.out.String(), "\n"), "\n") {
			if line == "" {
				continue
			}
			rest, ok := strings.CutPrefix(line, helpers.Gutter)
			if !ok {
				t.Errorf("%s: %q is not behind the gutter", what, line)
				continue
			}
			if !strings.HasPrefix(rest, " ") {
				continue
			}
			deeper := false
			for _, p := range sub {
				deeper = deeper || strings.HasPrefix(strings.TrimLeft(rest, " "), p)
			}
			if !deeper {
				t.Errorf("%s: %q sits behind the gutter twice", what, line)
			}
		}
	}
	for _, args := range [][]string{
		{"list", "-n", "empty"},
		{"cron", "list", "-n", "empty"},
		{"logs", "team/old"},
		{"get", "team/rel"},
	} {
		if err := h.execute(t, args...); err != nil {
			t.Fatal(err)
		}
		check(strings.Join(args, " "))
	}
}

// The console's History drawer retries and resubmits archived runs; so does
// the CLI, through the same namespace pin.
func TestArchiveRetryAndResubmit(t *testing.T) {
	h := newHarness(t, "bob", nil)
	h.argo.archive = []unstructured.Unstructured{*run("gone", "team", "Failed", nil, nil)}
	if err := h.execute(t, "archive", "retry", "team/uid-gone"); err != nil {
		t.Fatal(err)
	}
	if err := h.execute(t, "archive", "resubmit", "team/uid-gone", "--memoized", "-p", "env=test"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(h.argo.archiveCalls, "; "); got != "retry team/uid-gone; resubmit team/uid-gone memoized=true" {
		t.Errorf("archive calls %q", got)
	}
	if len(h.argo.resubmits) != 1 || h.argo.resubmits[0]["env"] != "test" {
		t.Errorf("resubmit parameters %v", h.argo.resubmits)
	}
	if err := h.execute(t, "archive", "retry", "other/uid-gone"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("an archived UID asked for through another namespace: %v", err)
	}
	if err := h.execute(t, "archive", "retry", "team/uid-gone", "--restart-successful"); err == nil || !strings.Contains(err.Error(), "--node-field-selector") {
		t.Errorf("restart-successful without a selector: %v", err)
	}
	if len(h.argo.archiveCalls) != 2 {
		t.Errorf("a refused archive action reached argo-server: %v", h.argo.archiveCalls)
	}
}

// A timer waits for the clock: approve finds nothing to decide on it, as the
// console offers nothing (data/nodes.ts isTimerNode).
func TestATimerIsNotAnApproval(t *testing.T) {
	r := run("r", "team", "Running", nil, map[string]interface{}{
		"t": map[string]interface{}{"id": "t", "name": "r.sleep", "displayName": "sleep", "type": "Suspend", "phase": "Running", "templateName": "sleep"},
	})
	_ = unstructured.SetNestedSlice(r.Object, []interface{}{
		map[string]interface{}{"name": "sleep", "suspend": map[string]interface{}{"duration": "1h"}},
	}, "spec", "templates")
	h := newHarness(t, "bob", nil, r)
	if err := h.execute(t, "approve", "team/r"); err == nil || !strings.Contains(err.Error(), "no step") {
		t.Errorf("approve on a run sleeping on a timer: %v", err)
	}
	if err := h.execute(t, "approve", "team/r", "--node", "t"); err == nil || !strings.Contains(err.Error(), "not waiting") {
		t.Errorf("approve naming the timer: %v", err)
	}
	if len(h.argo.decisions) != 0 {
		t.Error("a decision on a timer reached argo-server")
	}
}

// Acceptance 6 of design 0026 W1, read from the console itself: every route
// the console's BFF serves (apps/console/app/server/workflows/model.ts, the
// Route union) is an action with a CLI verb, or is named here with the reason
// it has none. A new BFF route fails this until it is given one or the other.
// Skipped without a checkout of adhar-console ($ADHAR_CONSOLE_DIR, else the
// workspace layout the two repositories are developed in).
func TestEveryConsoleBFFRouteHasACLIVerb(t *testing.T) {
	model := ""
	for _, d := range []string{os.Getenv("ADHAR_CONSOLE_DIR"), "../../../../Anication/AdharWS/adhar-console"} {
		if d == "" {
			continue
		}
		p := filepath.Join(d, "apps/console/app/server/workflows/model.ts")
		if _, err := os.Stat(p); err == nil {
			model = p
			break
		}
	}
	if model == "" {
		t.Skip("adhar-console checkout not found; set ADHAR_CONSOLE_DIR to cross-check the CLI against the console's routes")
	}
	src, err := os.ReadFile(model)
	if err != nil {
		t.Fatal(err)
	}
	union := regexp.MustCompile(`(?s)export type Route =(.*?)\n\n`).FindSubmatch(src)
	if union == nil {
		t.Fatal("no `export type Route =` union in model.ts; update this test's parser")
	}
	ops := regexp.MustCompile(`op: '([a-z.-]+)'`).FindAllSubmatch(union[1], -1)
	if len(ops) < 10 {
		t.Fatalf("parsed %d routes from model.ts; update this test's parser", len(ops))
	}
	// The Temporal routes (temporal-authz.ts, /api/workflows/temporal/*) are
	// held to the same rule (design 0029 §9).
	tmodel := filepath.Join(filepath.Dir(model), "temporal-authz.ts")
	tsrc, err := os.ReadFile(tmodel)
	if err != nil {
		t.Fatal(err)
	}
	tunion := regexp.MustCompile(`(?s)export type TemporalRoute =(.*?)\n\n`).FindSubmatch(tsrc)
	if tunion == nil {
		t.Fatal("no `export type TemporalRoute =` union in temporal-authz.ts; update this test's parser")
	}
	tops := regexp.MustCompile(`op: '([a-z.-]+)'`).FindAllSubmatch(tunion[1], -1)
	if len(tops) < 5 {
		t.Fatalf("parsed %d routes from temporal-authz.ts; update this test's parser", len(tops))
	}
	ops = append(ops, tops...)
	verbs := map[string][]string{
		"t.runs.list":      {"list"},
		"t.run.get":        {"get"},
		"t.run.history":    {"history"},
		"t.run.query":      {"query"},
		"t.schedules.list": {"cron list"},
		"t.schedule.get":   {"cron get"},
		"t.taskqueue.get":  {"worker list"},
		"t.lint":           {"durable lint"},
		"run.get":          {"get"},
		"run.retry":        {"retry"},
		"run.resubmit":     {"resubmit"},
		"run.approve":      {"approve", "reject"},
		"run.logs":         {"logs"},
		"archive.list":     {"archive list"},
		"archive.get":      {"archive get"},
		"archive.retry":    {"archive retry"},
		"archive.resubmit": {"archive resubmit"},
		// W4 triggers (design 0026 §7.4): the console's Triggers page.
		"triggers.webhook.create": {"trigger create-webhook"},
		"triggers.bus.create":     {"trigger subscribe"},
		"triggers.token":          {"trigger token"},
		"triggers.test":           {"trigger test"},
		"triggers.rotate":         {"trigger rotate"},
	}
	noVerb := map[string]string{
		"capabilities":       "the console's own module gate, not an action",
		"run.artifact":       "artifacts exist only for adhar-system platform runs until W5 (D-12); not in design §9",
		"archive.delete":     "platform staff only in the console (workflows-admin); not in design §9",
		"lint":               "the designer's level-C Validate (W2-C2); `adhar workflow lint` is not in the CLI yet (§9, drift 21)",
		"drafts.test-run":    "the designer's test run of an unpublished draft (dev namespaces only); from a terminal the same thing is `kubectl apply` of the template and `adhar workflow submit --from template/NAME`",
		"engine.get":         "the platform-staff Engine page; operators use Grafana and the native UI",
		"engine.suspend-all": "the platform-staff Engine page; `cron suspend` covers one schedule",
		"t.capabilities":     "the console's own module gate, not an action",
		"t.runs.count":       "the run list's total, a header number; `list --engine temporal` lists the runs",
		"t.engine":           "the platform-staff Engine page; operators use Grafana and the Temporal UI",
		"t.failures":         "the dashboard's failure panel (failed, timed-out and terminated runs with their close reason); from a terminal `list --engine temporal --status Failed`, then `history` for the reason",
		"t.worker.metrics":   "a worker's Prometheus charts on its page; operators use Grafana",
	}
	have := map[string]bool{}
	for _, c := range allCommands(WorkflowCmd) {
		have[strings.TrimPrefix(c.CommandPath(), "workflow ")] = true
	}
	for _, m := range ops {
		op := string(m[1])
		if _, ok := noVerb[op]; ok {
			continue
		}
		vs, ok := verbs[op]
		if !ok {
			t.Errorf("the console serves %q and the CLI has no verb for it: add one, or name it in noVerb with the reason", op)
			continue
		}
		for _, v := range vs {
			if !have[v] {
				t.Errorf("the console serves %q; `adhar workflow %s` does not exist", op, v)
			}
		}
	}
}

// `cron get` defaults to Argo (as `cron list` does; --engine temporal reads a
// durable schedule): one CronWorkflow, its row and its spec; a missing one is
// an error, not empty output.
func TestArgoCronGetShowsTheScheduleAndItsSpec(t *testing.T) {
	cron := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "CronWorkflow",
		"metadata": map[string]interface{}{"name": "hourly", "namespace": "team"},
		"spec": map[string]interface{}{"schedules": []interface{}{"0 * * * *"}, "concurrencyPolicy": "Forbid",
			"stopStrategy": map[string]interface{}{"expression": "cronworkflow.failed >= 3"},
			"workflowSpec": map[string]interface{}{"workflowTemplateRef": map[string]interface{}{"name": "sync"}}},
		"status": map[string]interface{}{"failed": int64(3), "phase": "Stopped"},
	}}
	h := newHarness(t, "bob", nil, cron)
	engineFlag = ""
	if err := h.execute(t, "cron", "get", "team/hourly", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	var d CronDetail
	if err := json.Unmarshal(h.out.Bytes(), &d); err != nil {
		t.Fatalf("%v: %s", err, h.out.String())
	}
	if d.Name != "hourly" || d.Namespace != "team" || d.From != "template/sync" || !d.Stopped || d.StopStrategy == "" || d.Spec["concurrencyPolicy"] != "Forbid" {
		t.Errorf("cron get %+v", d)
	}
	if err := h.execute(t, "cron", "get", "team/hourly"); err != nil || !strings.Contains(h.out.String(), "concurrencyPolicy: Forbid") {
		t.Errorf("cron get without -o is yaml: %v %s", err, h.out.String())
	}
	if err := h.execute(t, "cron", "get", "team/nope"); err == nil {
		t.Error("a missing schedule must be an error")
	}
}
