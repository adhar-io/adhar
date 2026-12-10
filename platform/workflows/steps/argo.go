/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package steps

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Argo delegation (`adhar.step.argo`, docs/design/0029 §7.10, §7.11): a durable
// DAG task whose templateRef names a WorkflowTemplate (or, with clusterScope, a
// ClusterWorkflowTemplate) other than the adhar-steps catalogue runs as an Argo
// Workflow in the run's own namespace, and the durable task waits for it.
//
// This file holds the delegation's rules and its wait loop over a small
// interface, NOT a Kubernetes client: the package is linked into the adhar-step
// binary that step pods copy in, and must stay small
// (TestTheStepPackageImportsNoKubernetesClient). The interpreter adapts its
// dynamic client to ArgoWorkflows.

// Labels and annotations of a delegated Workflow (§4.7). The label is what the
// console and `adhar workflow list` use to show "started by a durable run".
const (
	LabelLaunchedByDurable = "adhar.io/launched-by-durable"
	AnnDurableWorkflowID   = "adhar.io/durable-workflow-id"
	AnnDurableNodePath     = "adhar.io/durable-node-path"
	AnnDurableSubmitter    = "adhar.io/durable-submitter"
)

// RunFormFields are the ONLY spec fields a Workflow in a team namespace may set
// (Kyverno adhar-workflows-reference-templates, argo-workflows
// manifests/platform/policies.yaml #5, variables.runForm). A delegation sets a
// subset of them; TestADelegatedWorkflowIsARunForm holds the two together.
var RunFormFields = []string{"workflowTemplateRef", "arguments", "entrypoint", "podMetadata",
	"workflowMetadata", "priority", "shutdown", "suspend"}

// ArgoStep is the delegation activity's input. It names no namespace: that is
// the interpreter's to fix (the run's own, 0026 INV-2).
type ArgoStep struct {
	// Name is the Workflow's name, derived by the interpreter from the run and
	// node only, so every infrastructure retry of the activity finds the same
	// Workflow (create-or-get).
	Name             string            `json:"name"`
	WorkflowID       string            `json:"workflowId"`
	NodePath         string            `json:"nodePath"`
	RunLabel         string            `json:"runLabel"`  // the run's short hash (adhar.io/durable-run)
	NodeLabel        string            `json:"nodeLabel"` // the node's short hash (adhar.io/durable-node)
	Submitter        string            `json:"submitter,omitempty"`
	WorkflowTemplate string            `json:"workflowTemplate"`
	ClusterScope     bool              `json:"clusterScope,omitempty"`
	Entrypoint       string            `json:"entrypoint,omitempty"`
	Parameters       map[string]string `json:"parameters,omitempty"`
}

// ArgoResult is what returns into the durable run's history: the Workflow's
// output parameters (its global outputs, then its root node's), each within
// MaxArgoOutputBytes, the whole within MaxArgoOutputsBytes.
type ArgoResult struct {
	Workflow   string            `json:"workflow"`
	Phase      string            `json:"phase"`
	Message    string            `json:"message,omitempty"`
	Parameters map[string]string `json:"parameters,omitempty"`
	Truncated  []string          `json:"truncated,omitempty"`
}

// Output bounds: a step's termination message is 4 KiB, and a delegation's
// outputs reach history the same way, so they are held to the same order.
const (
	MaxArgoOutputBytes  = 3 * 1024
	MaxArgoOutputsBytes = 16 * 1024
)

// Errors an ArgoWorkflows implementation returns, so the wait loop can tell
// them apart without a Kubernetes client.
var (
	ErrArgoNotFound      = errors.New("not found")
	ErrArgoAlreadyExists = errors.New("already exists")
	ErrArgoForbidden     = errors.New("forbidden")
	ErrArgoInvalid       = errors.New("invalid")
	ErrArgoNotInstalled  = errors.New("Argo Workflows is not installed in this cluster")
)

// ArgoWorkflows is the run namespace's Workflows, as the interpreter sees them.
type ArgoWorkflows interface {
	Get(ctx context.Context, name string) (map[string]any, error)
	Create(ctx context.Context, obj map[string]any) (map[string]any, error)
	// Stop sets spec.shutdown: Stop (a merge patch). Never Terminate (0026 INV-8):
	// Stop lets the Workflow's exit handlers run, which is what a game day's
	// clean-up is.
	Stop(ctx context.Context, name string) error
}

// Outcome classes, spelled as the interpreter's (durable/retry.go).
const (
	ClassFailed    = "StepFailed"
	ClassErrored   = "StepErrored"
	ClassTransient = "StepTransient"
	ClassInvalid   = "InvalidStep"
	ClassForbidden = "Forbidden"
)

// StepError is a delegation that ended without succeeding, with its class.
type StepError struct {
	Class string
	Msg   string
}

func (e *StepError) Error() string { return e.Msg }

func stepErr(class, f string, a ...any) error {
	return &StepError{Class: class, Msg: fmt.Sprintf(f, a...)}
}

// BuildArgoWorkflow renders the delegated Workflow (pure). Its spec is a run
// form: it names the template and sets the entrypoint and arguments, and
// nothing else — in particular NO retryStrategy (V-16): Argo would only use a
// Workflow-level retryStrategy for templates that declare none
// (operator.go retryStrategy(), v4.1.6), it cannot remove the template's own,
// and policy #5 refuses the field in a team namespace anyway. A delegation's
// retries are therefore the template's, reviewed in Git, and the durable side
// makes ONE delegated attempt.
func BuildArgoWorkflow(ns string, s ArgoStep) (map[string]any, error) {
	if s.Name == "" || s.WorkflowTemplate == "" {
		return nil, stepErr(ClassInvalid, "a delegation names its Workflow and its WorkflowTemplate")
	}
	ref := map[string]any{"name": s.WorkflowTemplate}
	if s.ClusterScope {
		ref["clusterScope"] = true
	}
	spec := map[string]any{"workflowTemplateRef": ref}
	if s.Entrypoint != "" {
		spec["entrypoint"] = s.Entrypoint
	}
	if len(s.Parameters) > 0 {
		names := make([]string, 0, len(s.Parameters))
		for n := range s.Parameters {
			names = append(names, n)
		}
		sort.Strings(names)
		params := make([]any, 0, len(names))
		for _, n := range names {
			params = append(params, map[string]any{"name": n, "value": s.Parameters[n]})
		}
		spec["arguments"] = map[string]any{"parameters": params}
	}
	ann := map[string]any{AnnDurableWorkflowID: s.WorkflowID, AnnDurableNodePath: s.NodePath}
	if s.Submitter != "" {
		// The provenance policy stamps the interpreter's identity as the
		// Workflow's submitter; the person the durable run acts for rides here.
		ann[AnnDurableSubmitter] = s.Submitter
	}
	return map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Workflow",
		"metadata": map[string]any{
			"name": s.Name, "namespace": ns,
			"labels": map[string]any{
				LabelLaunchedByDurable:         "true",
				"adhar.io/durable-run":         s.RunLabel,
				"adhar.io/durable-node":        s.NodeLabel,
				"app.kubernetes.io/managed-by": "adhar-interpreter",
			},
			"annotations": ann,
		},
		"spec": spec,
	}, nil
}

// RunArgo is the delegation: create-or-get the Workflow, adopt it only when it
// is this run's node, wait with a heartbeat, and on cancellation ask Argo to
// Stop it (never delete, never Terminate) and return ctx.Err().
func RunArgo(ctx context.Context, api ArgoWorkflows, ns string, s ArgoStep, heartbeat func(string), poll time.Duration) (*ArgoResult, error) {
	want, err := BuildArgoWorkflow(ns, s)
	if err != nil {
		return nil, err
	}
	wf, err := api.Get(ctx, s.Name)
	if errors.Is(err, ErrArgoNotFound) {
		wf, err = api.Create(ctx, want)
		if errors.Is(err, ErrArgoAlreadyExists) {
			wf, err = api.Get(ctx, s.Name)
		}
	}
	switch {
	case errors.Is(err, ErrArgoNotInstalled):
		return nil, stepErr(ClassInvalid, "templateRef %s: %v (a delegation needs the argo-workflows package)", s.WorkflowTemplate, err)
	case errors.Is(err, ErrArgoForbidden):
		return nil, stepErr(ClassForbidden, "Workflow %s: %v", s.Name, err)
	case errors.Is(err, ErrArgoInvalid):
		// Admission refused it (a policy, or a template that does not exist is
		// only found by the controller, below): the definition cannot run.
		return nil, stepErr(ClassInvalid, "Workflow %s was refused: %v", s.Name, err)
	case err != nil:
		return nil, err // infrastructure: the activity's retry policy
	}
	if a := annotations(wf); a[AnnDurableWorkflowID] != s.WorkflowID || a[AnnDurableNodePath] != s.NodePath {
		return nil, stepErr(ClassErrored, "Workflow %s belongs to another run", s.Name)
	}
	if poll <= 0 {
		poll = 2 * time.Second
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		if res, done, err := ArgoOutcome(wf); done {
			return res, err
		}
		heartbeat(s.Name)
		select {
		case <-ctx.Done():
			dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			_ = api.Stop(dctx, s.Name)
			cancel()
			return nil, ctx.Err()
		case <-tick.C:
		}
		next, err := api.Get(ctx, s.Name)
		if errors.Is(err, ErrArgoNotFound) {
			return nil, stepErr(ClassTransient, "Workflow %s was deleted before it finished", s.Name)
		}
		if err != nil {
			continue
		}
		wf = next
	}
}

// ArgoOutcome reads a Workflow's status: done once its phase is final.
// Succeeded returns its outputs; Failed is the step failing (StepFailed);
// Error is Argo erroring — a template that does not exist, an invalid spec —
// (StepErrored).
func ArgoOutcome(wf map[string]any) (*ArgoResult, bool, error) {
	status, _ := wf["status"].(map[string]any)
	phase, _ := status["phase"].(string)
	msg, _ := status["message"].(string)
	name := nameOf(wf)
	switch phase {
	case "Succeeded":
		res := &ArgoResult{Workflow: name, Phase: phase, Message: msg}
		res.Parameters, res.Truncated = argoOutputs(status, name)
		return res, true, nil
	case "Failed":
		return nil, true, stepErr(ClassFailed, "Workflow %s failed: %s", name, orDefault(msg, "no message"))
	case "Error":
		return nil, true, stepErr(ClassErrored, "Workflow %s errored: %s", name, orDefault(msg, "no message"))
	}
	return nil, false, nil
}

// argoOutputs collects the root node's output parameters, then the
// Workflow's global outputs for names the root does not carry, bounded.
func argoOutputs(status map[string]any, root string) (map[string]string, []string) {
	all := map[string]string{}
	// The root node first: a name it carries is not replaced by a global output.
	add := func(outputs any) {
		o, _ := outputs.(map[string]any)
		ps, _ := o["parameters"].([]any)
		for _, p := range ps {
			pm, _ := p.(map[string]any)
			n, _ := pm["name"].(string)
			v, ok := pm["value"].(string)
			if n == "" || !ok {
				continue
			}
			if _, seen := all[n]; seen {
				continue
			}
			all[n] = v
		}
	}
	if nodes, ok := status["nodes"].(map[string]any); ok {
		if rn, ok := nodes[root].(map[string]any); ok {
			add(rn["outputs"])
		}
	}
	add(status["outputs"])
	if len(all) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(all))
	for n := range all {
		names = append(names, n)
	}
	sort.Strings(names)
	out := map[string]string{}
	var truncated []string
	total := 0
	for _, n := range names {
		v := all[n]
		if len(v) > MaxArgoOutputBytes {
			v = strings.ToValidUTF8(v[:MaxArgoOutputBytes], "")
			truncated = append(truncated, n)
		}
		if total+len(n)+len(v) > MaxArgoOutputsBytes {
			truncated = append(truncated, n)
			continue
		}
		total += len(n) + len(v)
		out[n] = v
	}
	return out, truncated
}

func annotations(o map[string]any) map[string]string {
	md, _ := o["metadata"].(map[string]any)
	raw, _ := md["annotations"].(map[string]any)
	out := map[string]string{}
	for k, v := range raw {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

func nameOf(o map[string]any) string {
	md, _ := o["metadata"].(map[string]any)
	n, _ := md["name"].(string)
	return n
}

func orDefault(s, d string) string {
	if strings.TrimSpace(s) == "" {
		return d
	}
	return s
}
