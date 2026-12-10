/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"adhar-io/adhar/platform/workflows/steps"
)

const delegationDoc = `
contract: 1
entrypoint: main
arguments:
  parameters:
    - {name: env, value: dev}
defaults:
  retryStrategy: {limit: 3, retryPolicy: Always}
templates:
  - name: main
    dag:
      tasks:
        - name: load
          templateRef: {name: release-checks, template: smoke}
          arguments:
            parameters:
              - {name: url, value: "https://shop.{{workflow.parameters.env}}.example.com"}
          compensate: {template: undo}
        - name: report
          depends: load
          template: step
          arguments:
            parameters:
              - {name: p95, value: "{{tasks.load.outputs.parameters.p95}}"}
  - name: step
    inputs:
      parameters:
        - name: p95
    container:
      image: busybox:1.36
      command: [sh, -c, "echo {{inputs.parameters.p95}}"]
      resources: {requests: {cpu: 10m}}
  - name: undo
    container:
      image: busybox:1.36
      command: ["true"]
      resources: {requests: {cpu: 10m}}
`

// §7.10/§7.11: a templateRef to a WorkflowTemplate runs as ONE adhar.step.argo
// activity — the Workflow named by run and node, the task's arguments resolved
// in workflow code, the run's submitter recorded — and its outputs feed the
// tasks that depend on it. spec.defaults.retryStrategy does NOT apply (V-16:
// the delegated Workflow's retries are its template's), and a delegation that
// succeeded is compensated when the run later fails.
func TestArgoDelegationRunsAsOneActivity(t *testing.T) {
	run := func(stepErr error) (calls []steps.ArgoStep, jobs []JobStep, wfErr error) {
		env := newEnv(t)
		a := &Activities{}
		env.RegisterActivityWithOptions(a.Argo, activity.RegisterOptions{Name: ActivityArgo})
		startedWith(env, doc(t, delegationDoc), "alice", map[string]string{"env": "dev"})
		env.OnActivity(ActivityArgo, mock.Anything, mock.Anything).Return(func(_ context.Context, s steps.ArgoStep) (*steps.ArgoResult, error) {
			calls = append(calls, s)
			if s.Entrypoint == "fail" {
				return nil, temporal.NewNonRetryableApplicationError("failed", StepFailed, nil)
			}
			return &steps.ArgoResult{Workflow: s.Name, Phase: "Succeeded", Parameters: map[string]string{"p95": "120"}}, nil
		})
		env.OnActivity(ActivityJob, mock.Anything, mock.Anything).Return(func(_ context.Context, s JobStep) (*StepResult, error) {
			jobs = append(jobs, s)
			if s.Template == "step" && stepErr != nil {
				return nil, stepErr
			}
			return &StepResult{}, nil
		})
		env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r", UID: "u"}})
		return calls, jobs, env.GetWorkflowError()
	}
	calls, jobs, err := run(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Fatalf("%d delegations, want 1", len(calls))
	}
	c := calls[0]
	if c.Name != ArgoWorkflowName("default-test-workflow-id", "main/load") || c.WorkflowTemplate != "release-checks" ||
		c.Entrypoint != "smoke" || c.ClusterScope || c.Submitter != "alice" || c.Parameters["url"] != "https://shop.dev.example.com" {
		t.Fatalf("delegation input %+v", c)
	}
	if len(jobs) != 1 || !strings.Contains(strings.Join(jobs[0].Command, " "), "echo 120") {
		t.Fatalf("the dependant did not receive the delegation's output: %+v", jobs)
	}

	// A later failure compensates the delegation (it succeeded).
	_, jobs, err = run(temporal.NewNonRetryableApplicationError("exit 1", StepFailed, nil))
	if err == nil {
		t.Fatal("the run should fail")
	}
	undone := false
	for _, j := range jobs {
		undone = undone || j.Template == "undo"
	}
	if !undone {
		t.Fatalf("a delegation that succeeded was not compensated: %+v", jobs)
	}
}

// One delegated attempt, whatever spec.defaults.retryStrategy says.
func TestArgoDelegationIsNotRetriedByTheWorkflow(t *testing.T) {
	env := newEnv(t)
	a := &Activities{}
	env.RegisterActivityWithOptions(a.Argo, activity.RegisterOptions{Name: ActivityArgo})
	startedWith(env, doc(t, delegationDoc), "alice", map[string]string{"env": "dev"})
	n := 0
	env.OnActivity(ActivityArgo, mock.Anything, mock.Anything).Return(func(_ context.Context, s steps.ArgoStep) (*steps.ArgoResult, error) {
		n++
		return nil, temporal.NewNonRetryableApplicationError("Workflow failed", StepFailed, nil)
	})
	env.OnActivity(ActivityJob, mock.Anything, mock.Anything).Return(&StepResult{}, nil)
	env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r", UID: "u"}})
	if env.GetWorkflowError() == nil {
		t.Fatal("a failed delegation must fail the run")
	}
	if n != 1 {
		t.Fatalf("%d delegated attempts; the durable side makes exactly one", n)
	}
}

// The adapter tells a missing Workflow from a missing Argo: the first is
// create-or-get, the second is a definition that cannot run here.
func TestArgoErrorsMapToTheDelegationsClasses(t *testing.T) {
	gr := schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}
	noCRD := &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: 404, Reason: metav1.StatusReasonNotFound,
		Message: "the server could not find the requested resource"}}
	for _, c := range []struct {
		err  error
		want error
	}{
		{apierrors.NewNotFound(gr, "da-1"), steps.ErrArgoNotFound},
		{noCRD, steps.ErrArgoNotInstalled},
		{&meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "argoproj.io", Kind: "Workflow"}}, steps.ErrArgoNotInstalled},
		{apierrors.NewAlreadyExists(gr, "da-1"), steps.ErrArgoAlreadyExists},
		{apierrors.NewForbidden(gr, "da-1", errors.New("no")), steps.ErrArgoForbidden},
		{apierrors.NewBadRequest("refused by policy"), steps.ErrArgoInvalid},
	} {
		if got := argoErr(c.err); !errors.Is(got, c.want) {
			t.Errorf("%v → %v, want %v", c.err, got, c.want)
		}
	}
	if argoErr(nil) != nil {
		t.Error("nil must stay nil")
	}
}

// The interpreter's Role in a team namespace lets it delegate — create, read
// and Stop (patch) Workflows there, nothing else of Argo's — and
// provider-kubernetes holds the same grant, or the API server refuses to let
// it write the Role ("attempting to grant RBAC permissions not currently
// held") and the interpreter loses EVERY permission, not just this one.
func TestTheInterpreterMayDelegateToArgo(t *testing.T) {
	root := filepath.Join("..", "..", "controlplane", "configuration")
	comp, err := os.ReadFile(filepath.Join(root, "compositions", "temporalnamespace", "local.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	rbac, err := os.ReadFile(filepath.Join(root, "rbac", "temporal-compose-rbac.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	role := regexp.MustCompile(`(?s)name: adhar-interpreter\n.*?rules:\n(.*?)\n\s*---`).FindSubmatch(comp)
	if role == nil {
		t.Fatal("the interpreter's Role is not in the TemporalNamespace composition")
	}
	argo := regexp.MustCompile(`- apiGroups: \[argoproj\.io\]\s+resources: \[workflows\]\s+verbs: \[create, get, patch\]`)
	if !argo.Match(role[1]) {
		t.Errorf("the interpreter's Role must grant argoproj.io workflows [create, get, patch]:\n%s", role[1])
	}
	if strings.Count(string(role[1]), "argoproj.io") != 1 {
		t.Errorf("the interpreter's Role grants more of Argo than Workflows:\n%s", role[1])
	}
	held := regexp.MustCompile(`- apiGroups: \["argoproj\.io"\]\s+resources: \["workflows"\]\s+verbs: \["create", "get", "patch"\]`)
	if !held.Match(rbac) {
		t.Error("provider-kubernetes (temporal-compose-rbac.yaml) does not hold argoproj.io workflows [create, get, patch], so it cannot grant them")
	}
}

func startedWith(env *testsuite.TestWorkflowEnvironment, s *Spec, submitter string, params map[string]string) {
	env.OnActivity(ActivityStart, mock.Anything, mock.Anything).Return(&StartResult{
		Snapshot: &Snapshot{Name: "wf", SpecHash: "sha256:x", Spec: s}, Parameters: params,
		Provenance: ProvenanceUser, Submitter: submitter, Groups: []string{"oidc:ws-team-acme.shop"}, RuleSet: RuleSet,
	}, nil)
}
