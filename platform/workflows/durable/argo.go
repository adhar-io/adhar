/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"adhar-io/adhar/platform/workflows/steps"
)

// ActivityArgo is the Argo delegation (§7.10, §7.11).
const ActivityArgo = "adhar.step.argo"

// CatalogueTemplate is the platform's step catalogue. A durable workflow uses
// exactly one of its steps, the approval; its other steps are durable nodes of
// their own (§7.3), and its durable-run step would be a durable workflow
// calling itself through Argo (a workflowRef does that directly).
const CatalogueTemplate = "adhar-steps"

// ArgoDelegationDeadline bounds one delegated Workflow: a Workflow in a team
// namespace runs for at most a day (Kyverno adhar-workflows-reference-templates
// refuses activeDeadlineSeconds over 86400).
const ArgoDelegationDeadline = 24 * time.Hour

var gvrArgoWorkflow = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "workflows"}

// IsApproval reports whether a templateRef is the catalogue's approval.
func IsApproval(r *TemplateRef) bool {
	return r != nil && r.Name == CatalogueTemplate && r.Template == "approval" && r.ClusterScope
}

// ArgoWorkflowName is a delegation's Workflow: derived from the run and the
// node only — not the activity attempt — so a retried activity finds the
// Workflow it created (§7.11 create-or-get).
func ArgoWorkflowName(wid, nodePath string) string {
	return "da-" + ShortHash(wid+"\x00"+nodePath, 10)
}

// argo runs a delegation task: one activity, one delegated attempt (V-16: the
// Workflow's retries are its template's).
func (r *run) argo(ctx workflow.Context, ref *TemplateRef, path string, args map[string]string) (TaskOutputs, error) {
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		ActivityID:             path + "@0",
		ScheduleToCloseTimeout: ArgoDelegationDeadline + 10*time.Minute,
		StartToCloseTimeout:    ArgoDelegationDeadline + 5*time.Minute,
		HeartbeatTimeout:       time.Minute,
		WaitForCancellation:    true,
		RetryPolicy:            InfraRetryPolicy(),
	})
	var res steps.ArgoResult
	err := workflow.ExecuteActivity(actx, ActivityArgo, steps.ArgoStep{
		Name: ArgoWorkflowName(r.wid, path), WorkflowID: r.wid, NodePath: path,
		RunLabel: ShortHash(r.wid, 10), NodeLabel: ShortHash(path, 10),
		Submitter: r.start.Submitter, WorkflowTemplate: ref.Name, ClusterScope: ref.ClusterScope,
		Entrypoint: ref.Template, Parameters: args,
	}).Get(ctx, &res)
	if err != nil {
		return TaskOutputs{Phase: phaseOf(TaskOutputs{}, err)}, err
	}
	return TaskOutputs{Phase: NodeSucceeded, Result: res.Workflow, Parameters: res.Parameters}, nil
}

// Argo is the delegation activity over the interpreter's dynamic client, in
// the run's namespace only.
func (a *Activities) Argo(ctx context.Context, s steps.ArgoStep) (*steps.ArgoResult, error) {
	defer trackRunning(a.Namespace)()
	poll := a.PollInterval
	if poll == 0 {
		poll = 5 * time.Second
	}
	res, err := steps.RunArgo(ctx, argoWorkflows{a.Dynamic.Resource(gvrArgoWorkflow).Namespace(a.Namespace)}, a.Namespace, s,
		func(n string) { activity.RecordHeartbeat(ctx, n) }, poll)
	var se *steps.StepError
	if errors.As(err, &se) {
		return nil, temporal.NewNonRetryableApplicationError(se.Msg, se.Class, nil)
	}
	return res, err
}

// argoWorkflows adapts a namespaced dynamic client to steps.ArgoWorkflows.
type argoWorkflows struct{ c dynamic.ResourceInterface }

func (w argoWorkflows) Get(ctx context.Context, name string) (map[string]any, error) {
	u, err := w.c.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, argoErr(err)
	}
	return u.Object, nil
}

func (w argoWorkflows) Create(ctx context.Context, obj map[string]any) (map[string]any, error) {
	u, err := w.c.Create(ctx, &unstructured.Unstructured{Object: obj}, metav1.CreateOptions{})
	if err != nil {
		return nil, argoErr(err)
	}
	return u.Object, nil
}

func (w argoWorkflows) Stop(ctx context.Context, name string) error {
	_, err := w.c.Patch(ctx, name, types.MergePatchType, []byte(`{"spec":{"shutdown":"Stop"}}`), metav1.PatchOptions{})
	return argoErr(err)
}

func argoErr(err error) error {
	switch {
	case err == nil:
		return nil
	case apierrors.IsNotFound(err) && isNoKind(err):
		return fmt.Errorf("%w: %v", steps.ErrArgoNotInstalled, err)
	case meta.IsNoMatchError(err):
		return fmt.Errorf("%w: %v", steps.ErrArgoNotInstalled, err)
	case apierrors.IsNotFound(err):
		return fmt.Errorf("%w: %v", steps.ErrArgoNotFound, err)
	case apierrors.IsAlreadyExists(err):
		return fmt.Errorf("%w: %v", steps.ErrArgoAlreadyExists, err)
	case apierrors.IsForbidden(err):
		return fmt.Errorf("%w: %v", steps.ErrArgoForbidden, err)
	case apierrors.IsInvalid(err) || apierrors.IsBadRequest(err):
		return fmt.Errorf("%w: %v", steps.ErrArgoInvalid, err)
	}
	return err
}

// isNoKind tells "the Workflow does not exist" from "the API server serves no
// workflows resource at all" (no CRD: a 404 whose details name no object).
func isNoKind(err error) bool {
	var st apierrors.APIStatus
	if !errors.As(err, &st) {
		return false
	}
	d := st.Status().Details
	return d == nil || d.Name == ""
}
