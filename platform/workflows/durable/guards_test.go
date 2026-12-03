/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"
)

// §7.3, F-14: Argo's retryStrategy, row by row.
func TestRetryMappingMatchesArgoSemantics(t *testing.T) {
	plan := func(rs string, params map[string]string) RetryPlan {
		t.Helper()
		var r RetryStrategy
		if err := yaml.Unmarshal([]byte(rs), &r); err != nil {
			t.Fatal(err)
		}
		p, err := ResolveRetry(&r, params)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	attempts := func(p RetryPlan, class string) int {
		n := 1
		for retries := 0; ; retries++ {
			ok, _ := p.Next(class, retries, 0)
			if !ok {
				return n
			}
			n++
		}
	}
	// limit counts RETRIES: total attempts limit+1; unset = no retries.
	unset, _ := ResolveRetry(nil, nil)
	for _, c := range []struct {
		p    RetryPlan
		want int
	}{{unset, 1}, {plan("limit: 0", nil), 1}, {plan("limit: 1", nil), 2}, {plan("limit: 3", nil), 4}} {
		if got := attempts(c.p, StepFailed); got != c.want {
			t.Errorf("limit %d: %d attempts, want %d", c.p.Limit, got, c.want)
		}
	}
	// an expression-valued limit is resolved once, from the run's parameters.
	if p := plan(`limit: "{{workflow.parameters.retries}}"`, map[string]string{"retries": "2"}); attempts(p, StepFailed) != 3 {
		t.Error("an expression limit did not resolve from the parameters")
	}
	if _, err := ResolveRetry(&RetryStrategy{Limit: "{{workflow.parameters.retries}}"}, map[string]string{"retries": "many"}); err == nil {
		t.Error("a limit that is not an integer once resolved was accepted")
	}
	// policies × outcome classes; unset policy = OnFailure.
	table := map[string]map[string]bool{
		"":                 {StepFailed: true, StepErrored: false, StepTransient: false},
		"OnFailure":        {StepFailed: true, StepErrored: false, StepTransient: false},
		"OnError":          {StepFailed: false, StepErrored: true, StepTransient: true},
		"OnTransientError": {StepFailed: false, StepErrored: false, StepTransient: true},
		"Always":           {StepFailed: true, StepErrored: true, StepTransient: true},
	}
	for pol, row := range table {
		p := plan(fmt.Sprintf("{limit: 1, retryPolicy: %q}", pol), nil)
		for class, want := range row {
			if got, _ := p.Next(class, 0, 0); got != want {
				t.Errorf("retryPolicy %q on %s: retry=%v, want %v", pol, class, got, want)
			}
		}
	}
	// delays: duration × factor^n, capped; bare numbers are seconds.
	p := plan("{limit: 5, backoff: {duration: 10, factor: 2, cap: 30s}}", nil)
	var delays []time.Duration
	for i := 0; i < 4; i++ {
		_, d := p.Next(StepFailed, i, 0)
		delays = append(delays, d)
	}
	if fmt.Sprint(delays) != "[10s 20s 30s 30s]" {
		t.Errorf("delays %v, want [10s 20s 30s 30s]", delays)
	}
	if _, d := plan("limit: 2", nil).Next(StepFailed, 0, 0); d != 0 {
		t.Error("no backoff must mean no delay")
	}
	// maxDuration: a total budget from the first attempt's start.
	p = plan("{limit: 10, backoff: {duration: 1m, maxDuration: 5m}}", nil)
	if ok, _ := p.Next(StepFailed, 0, 3*time.Minute); !ok {
		t.Error("a retry inside the budget was refused")
	}
	if ok, _ := p.Next(StepFailed, 1, 4*time.Minute+30*time.Second); ok {
		t.Error("a retry past maxDuration was allowed")
	}
	if d := p.AttemptDeadline(time.Hour, 4*time.Minute); d != time.Minute {
		t.Errorf("the attempt deadline is %v; maxDuration must cut activeDeadlineSeconds to the rest of the budget (1m)", d)
	}
}

func validateYAML(t *testing.T, y string) Verdict {
	t.Helper()
	var m map[string]any
	if err := yaml.Unmarshal([]byte(y), &m); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	s, raw, err := ParseSpec(b)
	if err != nil {
		return Verdict{Errors: []Diagnostic{{Path: "spec", Message: err.Error()}}}
	}
	return Validate(s, raw)
}

// INV-T8: the activity cap and the history-event budget are enforced at
// validation, so a run cannot be accepted that would grow past the warning.
func TestHistoryBudgetIsEnforced(t *testing.T) {
	var b strings.Builder
	b.WriteString("contract: 1\nentrypoint: main\ntemplates:\n  - name: main\n    dag:\n      tasks:\n")
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, "        - {name: t%d, template: step, withItems: [%s]}\n", i, strings.Repeat("1,", 99)+"1")
	}
	b.WriteString("  - name: step\n    container: {image: busybox:1.36, command: [x], resources: {requests: {cpu: 10m}}}\n")
	v := validateYAML(t, b.String())
	if v.OK() || !strings.Contains(v.Error(), "activities; the cap is 2000") {
		t.Fatalf("3000 activities were accepted: %s (activities=%d)", v.Error(), v.Activities)
	}
	// Under the activity cap but over the event budget once retries are spent.
	b.Reset()
	b.WriteString("contract: 1\nentrypoint: main\ntemplates:\n  - name: main\n    dag:\n      tasks:\n")
	for i := 0; i < 5; i++ {
		fmt.Fprintf(&b, "        - {name: t%d, template: step, withItems: [%s]}\n", i, strings.Repeat("1,", 99)+"1")
	}
	b.WriteString("  - name: step\n    retryStrategy: {limit: 3}\n    container: {image: busybox:1.36, command: [x], resources: {requests: {cpu: 10m}}}\n")
	v = validateYAML(t, b.String())
	if v.OK() || !strings.Contains(v.Error(), "history events") {
		t.Fatalf("a definition whose retries could write %d events was accepted", v.Events)
	}
}

// INV-T15, T-8: a step's identity is fixed by the interpreter. A definition
// cannot name one, and the rendered Job carries no token.
func TestStepJobsRunAsTheFixedStepIdentity(t *testing.T) {
	v := validateYAML(t, `
contract: 1
entrypoint: main
templates:
  - name: main
    serviceAccountName: cluster-admin
    container: {image: busybox:1.36, resources: {requests: {cpu: 10m}}}
`)
	if v.OK() || !strings.Contains(v.Error(), "choosing a service account") {
		t.Fatalf("a definition chose a service account: %s", v.Error())
	}
	for _, kind := range []string{"container", "script", "http"} {
		s := JobStep{WorkflowID: "w", NodePath: "main/a", Kind: kind, Image: "busybox:1.36", Command: []string{"x"},
			Source: "echo", HTTP: &HTTP{URL: "https://x"}, Resources: Resources{Requests: map[string]string{"cpu": "10m"}},
			Outputs: []OutputPath{{Name: "o", Path: "/tmp/o"}}}
		j, err := BuildJob("shop-dev", "ghcr.io/adhar-io/adhar:test", s)
		if err != nil {
			t.Fatal(err)
		}
		ps := j.Spec.Template.Spec
		if ps.ServiceAccountName != StepServiceAccount || ps.AutomountServiceAccountToken == nil || *ps.AutomountServiceAccountToken {
			t.Errorf("%s step: runs as %q with automount %v", kind, ps.ServiceAccountName, ps.AutomountServiceAccountToken)
		}
		if ps.SecurityContext == nil || ps.SecurityContext.RunAsNonRoot == nil || !*ps.SecurityContext.RunAsNonRoot {
			t.Errorf("%s step: not runAsNonRoot", kind)
		}
		if j.Namespace != "shop-dev" || *j.Spec.BackoffLimit != 0 || ps.EnableServiceLinks == nil || *ps.EnableServiceLinks {
			t.Errorf("%s step: namespace %s backoffLimit %d serviceLinks %v", kind, j.Namespace, *j.Spec.BackoffLimit, ps.EnableServiceLinks)
		}
	}
}

// §7.11: the Job name is the run, node and USER attempt — never Temporal's
// attempt — and an existing Job of the same attempt is adopted, not re-created.
func TestContainerStepReattachesAfterAWorkerCrash(t *testing.T) {
	s := JobStep{WorkflowID: "release-check-1a2b3c4d", NodePath: "main/migrate", UserAttempt: 0, Kind: "container",
		Image: "busybox:1.36", Command: []string{"true"}, Resources: Resources{Requests: map[string]string{"cpu": "10m"}}}
	if JobName(s.WorkflowID, s.NodePath, 0) != JobName(s.WorkflowID, s.NodePath, 0) || JobName(s.WorkflowID, s.NodePath, 0) == JobName(s.WorkflowID, s.NodePath, 1) {
		t.Fatal("the Job name must be stable within a user attempt and differ between attempts")
	}
	existing, _ := BuildJob("shop-dev", "img", s)
	existing.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: "True"}}
	kube := kfake.NewSimpleClientset(existing)
	a := &Activities{Namespace: "shop-dev", Kube: kube, PollInterval: time.Millisecond}
	var env testsuite.WorkflowTestSuite
	aenv := env.NewTestActivityEnvironment()
	aenv.RegisterActivityWithOptions(a.Job, activityOpts(ActivityJob))
	if _, err := aenv.ExecuteActivity(ActivityJob, s); err != nil {
		t.Fatalf("a completed Job of this attempt was not adopted: %v", err)
	}
	for _, act := range kube.Actions() {
		if act.GetVerb() == "create" {
			t.Fatal("the activity created a second Job for an attempt whose Job already exists")
		}
	}
	// A Job of that name belonging to ANOTHER run is never adopted.
	other := existing.DeepCopy()
	other.Annotations[AnnWorkflowID] = "someone-else"
	a.Kube = kfake.NewSimpleClientset(other)
	_, err := aenv.ExecuteActivity(ActivityJob, s)
	var ae *temporal.ApplicationError
	if !errors.As(err, &ae) || ae.Type() != StepErrored {
		t.Fatalf("a Job of another run was adopted: %v", err)
	}
}

func durableRun(name, uid, def, hash string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "workflows.adhar.io/v1alpha1", "kind": "DurableRun",
		"metadata": map[string]any{"name": name, "namespace": "shop-dev"},
		"spec": map[string]any{"actor": map[string]any{"username": "alice", "groups": []any{"oidc:ws-team-acme.shop"}},
			"definition": map[string]any{"name": def, "specHash": hash}},
	}}
	u.SetUID(types.UID(uid))
	return u
}

func durableWorkflow(name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "workflows.adhar.io/v1alpha1", "kind": "DurableWorkflow",
		"metadata": map[string]any{"name": name, "namespace": "shop-dev"}, "spec": spec,
	}}
}

func fakeDynamic(objs ...runtime.Object) *dynfake.FakeDynamicClient {
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schemaGVR]string{
		GVRDurableRun: "DurableRunList", GVRDurableWorkflow: "DurableWorkflowList", GVRDurableApproval: "DurableApprovalList",
		GVRDurableRunAction: "DurableRunActionList", GVRDurableWorker: "DurableWorkerList",
	}, objs...)
}

var specMap = map[string]any{"contract": int64(1), "entrypoint": "main", "templates": []any{
	map[string]any{"name": "main", "suspend": map[string]any{"duration": "1s"}}}}

// INV-T4, T-4: a start names the hash the person saw; a definition changed
// since then is refused (DefinitionChanged), and the run must come from the
// DurableRun the workflow names (uid).
func TestStartFailsWhenTheSpecHashDiffers(t *testing.T) {
	hash, _ := SpecHash(jsonRoundTrip(specMap))
	ctx := context.Background()
	good := &Activities{Namespace: "shop-dev", Dynamic: fakeDynamic(durableRun("r1", "uid-1", "wf", hash), durableWorkflow("wf", specMap))}
	res, err := good.Start(ctx, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r1", UID: "uid-1"}})
	if err != nil || res.Submitter != "alice" || res.Provenance != ProvenanceUser || res.Snapshot.SpecHash != hash {
		t.Fatalf("a matching start was not accepted: %+v %v", res, err)
	}
	stale := &Activities{Namespace: "shop-dev", Dynamic: fakeDynamic(durableRun("r1", "uid-1", "wf", "sha256:"+strings.Repeat("0", 64)), durableWorkflow("wf", specMap))}
	_, err = stale.Start(ctx, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r1", UID: "uid-1"}})
	var ae *temporal.ApplicationError
	if !errors.As(err, &ae) || ae.Type() != ErrDefinitionChanged {
		t.Fatalf("a start whose hash differs was not refused DefinitionChanged: %v", err)
	}
	_, err = good.Start(ctx, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r1", UID: "uid-forged"}})
	if !errors.As(err, &ae) || ae.Type() != ErrProvenanceUnverified {
		t.Fatalf("a start naming another object's uid was accepted: %v", err)
	}
}

func jsonRoundTrip(m map[string]any) map[string]any {
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

// §7.7 parity: the shared vectors (read by the console's validate_test.ts too).
func TestValidateMatchesTheSharedVectors(t *testing.T) {
	b, err := os.ReadFile("testdata/validate-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Validate []struct {
			Name   string         `json:"name"`
			Spec   map[string]any `json:"spec"`
			OK     bool           `json:"ok"`
			Errors []string       `json:"errors"`
		} `json:"validate"`
		SpecHash []struct {
			Spec map[string]any `json:"spec"`
			Hash string         `json:"hash"`
		} `json:"specHash"`
	}
	if err := json.Unmarshal(b, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Validate) < 10 || len(vectors.SpecHash) < 2 {
		t.Fatal("the shared vectors are missing")
	}
	for _, v := range vectors.Validate {
		raw, _ := json.Marshal(v.Spec)
		s, m, err := ParseSpec(raw)
		var verdict Verdict
		if err != nil {
			verdict.Errors = []Diagnostic{{Message: err.Error()}}
		} else {
			verdict = Validate(s, m)
		}
		if verdict.OK() != v.OK {
			t.Errorf("%s: ok=%v, want %v (%s)", v.Name, verdict.OK(), v.OK, verdict.Error())
		}
		for _, want := range v.Errors {
			if !strings.Contains(verdict.Error(), want) {
				t.Errorf("%s: no error mentioning %q in %q", v.Name, want, verdict.Error())
			}
		}
	}
	for _, h := range vectors.SpecHash {
		if got, _ := SpecHash(h.Spec); got != h.Hash {
			t.Errorf("spec hash %s, want %s", got, h.Hash)
		}
	}
}

func TestDependsGrammar(t *testing.T) {
	r := map[string]TaskResult{"a": {Phase: NodeSucceeded}, "b": {Phase: NodeFailed}, "c": {Phase: NodeSkipped},
		"f": {Phase: NodeFailed, Items: []string{NodeFailed, NodeSucceeded}}}
	for expr, want := range map[string]bool{
		"a": true, "b": false, "c": true, "a && b": false, "a || b": true, "b.Failed": true, "!b": true,
		"(a && c) || b": true, "a.Succeeded && b.Failed": true, "f.AnySucceeded": true, "f.AllFailed": false, "b.Errored": false,
	} {
		e, err := ParseDepends(expr)
		if err != nil {
			t.Fatalf("%s: %v", expr, err)
		}
		if got := e.eval(r); got != want {
			t.Errorf("%s = %v, want %v", expr, got, want)
		}
	}
	for _, bad := range []string{"a &&", "a.Done", "(a", "a b", "&& a"} {
		if _, err := ParseDepends(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func activityOpts(name string) activityRegisterOptions { return activityRegisterOptions{Name: name} }

var _ = metav1.GetOptions{}
