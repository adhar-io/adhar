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
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// Activities are the interpreter's activities. They act ONLY in Namespace, with
// the interpreter's own identities: its ServiceAccount at the API server (a
// Role in the tenant namespace with no secrets access, INV-T15) and its Keycloak
// client at Temporal. No input ever names a namespace.
type Activities struct {
	Namespace     string
	Dynamic       dynamic.Interface
	Kube          kubernetes.Interface
	Canvas        client.Client // namespace <ns>.adhar
	Code          client.Client // namespace <ns>
	PlatformImage string
	// PollInterval is how often a step's Job is read (default 2s).
	PollInterval time.Duration
	// Schedules describes <ns>.adhar's schedules (default: over Canvas).
	Schedules ScheduleAPI
	// Events publishes run and approval events (default: events.NewFromEnv,
	// set by NewWorker).
	Events EventPublisher
}

func notFound(f string, a ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(f, a...), ErrNotFound, nil)
}

// Start is the start activity (§7.5): it re-derives everything a run relies
// on with the interpreter's credentials and returns it for history to freeze.
func (a *Activities) Start(ctx context.Context, in RunInput) (*StartResult, error) {
	var actor Actor
	var params map[string]string
	var wantHash string
	switch in.Trigger {
	case TriggerRequest:
		if in.Request == nil {
			return nil, temporal.NewNonRetryableApplicationError("a request start names its DurableRun", ErrProvenanceUnverified, nil)
		}
		req, err := a.Dynamic.Resource(GVRDurableRun).Namespace(a.Namespace).Get(ctx, in.Request.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil, notFound("DurableRun %s/%s does not exist", a.Namespace, in.Request.Name)
		}
		if err != nil {
			return nil, err
		}
		if string(req.GetUID()) != in.Request.UID {
			return nil, temporal.NewNonRetryableApplicationError(fmt.Sprintf("DurableRun %s is not the object this run was started for (uid differs)", in.Request.Name), ErrProvenanceUnverified, nil)
		}
		def, _, _ := unstructured.NestedString(req.Object, "spec", "definition", "name")
		if def != in.Ref.Name {
			return nil, temporal.NewNonRetryableApplicationError(fmt.Sprintf("DurableRun %s names definition %q, not %q", in.Request.Name, def, in.Ref.Name), ErrProvenanceUnverified, nil)
		}
		wantHash, _, _ = unstructured.NestedString(req.Object, "spec", "definition", "specHash")
		actor.Username, _, _ = unstructured.NestedString(req.Object, "spec", "actor", "username")
		actor.Groups, _, _ = unstructured.NestedStringSlice(req.Object, "spec", "actor", "groups")
		if actor.Username == "" {
			return nil, temporal.NewNonRetryableApplicationError("DurableRun has no actor", ErrProvenanceUnverified, nil)
		}
		params, _, _ = unstructured.NestedStringMap(req.Object, "spec", "parameters")
	case TriggerSchedule:
		// §7.5: verified with DescribeSchedule and the interpreter's own
		// credential, never from TemporalScheduledById (F-11). The definition
		// is the current object; whether it still declares the schedule, and
		// the parameters, come from it below.
		if err := a.verifySchedule(ctx, in); err != nil {
			return nil, a.refuseSchedule(in, temporal.NewNonRetryableApplicationError(err.Error(), ErrProvenanceUnverified, nil))
		}
		actor.Username = "schedule:" + in.ScheduleID
	default:
		return nil, temporal.NewNonRetryableApplicationError(fmt.Sprintf("trigger %q cannot start a run here", in.Trigger), ErrProvenanceUnverified, nil)
	}

	snap, err := a.snapshot(ctx, in.Ref.Name, wantHash, 0, map[string]bool{})
	if err != nil {
		if in.Trigger == TriggerSchedule {
			return nil, a.refuseSchedule(in, err)
		}
		return nil, err
	}
	if in.Trigger == TriggerSchedule {
		d, ok := declaredSchedule(snap, in.ScheduleID)
		if !ok {
			return nil, a.refuseSchedule(in, temporal.NewNonRetryableApplicationError(fmt.Sprintf("schedule %s is not declared by the current DurableWorkflow %s; the interpreter deletes it at its next reconcile", in.ScheduleID, in.Ref.Name), ErrProvenanceUnverified, nil))
		}
		params = d.Parameters
	}
	if b, _ := json.Marshal(snap); len(b) > MaxSnapshotBytes {
		return nil, temporal.NewNonRetryableApplicationError(fmt.Sprintf("the definition and its references are %d bytes; the cap is %d", len(b), MaxSnapshotBytes), ErrInvalidDefinition, nil)
	}
	resolved, err := ResolveParameters(snap.Spec, params)
	if err != nil {
		return nil, temporal.NewNonRetryableApplicationError(err.Error(), ErrInvalidDefinition, nil)
	}
	prov := ProvenanceUser
	switch {
	case in.Trigger == TriggerSchedule:
		prov = ProvenanceSchedule
	case actor.IsServiceAccount():
		prov = ProvenanceServiceAccount
	}
	return &StartResult{Snapshot: snap, Parameters: resolved, Provenance: prov, Submitter: actor.Username, Groups: actor.Groups, RuleSet: RuleSet}, nil
}

// refuseSchedule counts a refused schedule firing for
// DurableScheduleDefinitionChanged and returns the refusal.
func (a *Activities) refuseSchedule(in RunInput, err error) error {
	reason := "Error"
	var ae *temporal.ApplicationError
	if errors.As(err, &ae) {
		reason = ae.Type()
	}
	scheduleStartsRefused.WithLabelValues(a.Namespace, in.ScheduleID, reason).Inc()
	return err
}

// snapshot reads, hashes and validates a definition and, transitively, every
// definition it references (same namespace, depth ≤ MaxDepth).
func (a *Activities) snapshot(ctx context.Context, name, wantHash string, depth int, onPath map[string]bool) (*Snapshot, error) {
	if depth > MaxDepth {
		return nil, temporal.NewNonRetryableApplicationError(fmt.Sprintf("workflowRef nesting deeper than %d", MaxDepth), ErrInvalidDefinition, nil)
	}
	if onPath[name] {
		return nil, temporal.NewNonRetryableApplicationError(fmt.Sprintf("workflowRef %s refers back to itself", name), ErrInvalidDefinition, nil)
	}
	obj, err := a.Dynamic.Resource(GVRDurableWorkflow).Namespace(a.Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, notFound("DurableWorkflow %s/%s does not exist", a.Namespace, name)
	}
	if err != nil {
		return nil, err
	}
	rawSpec, ok := obj.Object["spec"].(map[string]any)
	if !ok {
		return nil, temporal.NewNonRetryableApplicationError("the DurableWorkflow has no spec", ErrInvalidDefinition, nil)
	}
	hash, err := SpecHash(rawSpec)
	if err != nil {
		return nil, err
	}
	if wantHash != "" && hash != wantHash {
		return nil, temporal.NewNonRetryableApplicationError(fmt.Sprintf("the definition changed between opening the form and starting (%s, the request named %s); reload", hash, wantHash), ErrDefinitionChanged, nil)
	}
	b, _ := json.Marshal(rawSpec)
	spec, raw, err := ParseSpec(b)
	if err != nil {
		return nil, temporal.NewNonRetryableApplicationError(err.Error(), ErrInvalidDefinition, nil)
	}
	if v := Validate(spec, raw); !v.OK() {
		return nil, temporal.NewNonRetryableApplicationError(fmt.Sprintf("DurableWorkflow %s is not valid: %s", name, v.Error()), ErrInvalidDefinition, nil, v.Errors)
	}
	snap := &Snapshot{Name: name, SpecHash: hash, Spec: spec}
	onPath[name] = true
	defer delete(onPath, name)
	for _, t := range spec.Templates {
		if t.DAG == nil {
			continue
		}
		for _, tk := range t.DAG.Tasks {
			if tk.WorkflowRef == nil {
				continue
			}
			if snap.Refs == nil {
				snap.Refs = map[string]*Snapshot{}
			}
			if _, done := snap.Refs[tk.WorkflowRef.Name]; done {
				continue
			}
			child, err := a.snapshot(ctx, tk.WorkflowRef.Name, "", depth+1, onPath)
			if err != nil {
				return nil, err
			}
			snap.Refs[tk.WorkflowRef.Name] = child
		}
	}
	return snap, nil
}

// ReadApproval reads a DurableApproval for Update adhar.decide.
func (a *Activities) ReadApproval(ctx context.Context, in DecideArgs) (*Approval, error) {
	obj, err := a.Dynamic.Resource(GVRDurableApproval).Namespace(a.Namespace).Get(ctx, in.ApprovalName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, notFound("DurableApproval %s does not exist", in.ApprovalName)
	}
	if err != nil {
		return nil, err
	}
	if string(obj.GetUID()) != in.ApprovalUID {
		return nil, temporal.NewNonRetryableApplicationError("the DurableApproval was replaced (uid differs)", ErrRefused, nil)
	}
	ap := &Approval{Name: obj.GetName(), UID: string(obj.GetUID())}
	ap.Actor.Username, _, _ = unstructured.NestedString(obj.Object, "spec", "actor", "username")
	ap.Actor.Groups, _, _ = unstructured.NestedStringSlice(obj.Object, "spec", "actor", "groups")
	ap.Node, _, _ = unstructured.NestedString(obj.Object, "spec", "node")
	ap.Decision, _, _ = unstructured.NestedString(obj.Object, "spec", "decision")
	ap.Comment, _, _ = unstructured.NestedString(obj.Object, "spec", "comment")
	ap.WorkflowID, _, _ = unstructured.NestedString(obj.Object, "spec", "run", "workflowId")
	return ap, nil
}

// VerifyParent confirms, with the interpreter's own credential, that a child's
// parent is an interpreter run in this namespace (§7.5).
func (a *Activities) VerifyParent(ctx context.Context, wid, runID string) error {
	d, err := a.Canvas.DescribeWorkflowExecution(ctx, wid, runID)
	if err != nil {
		return temporal.NewNonRetryableApplicationError(fmt.Sprintf("parent %s cannot be described: %v", wid, err), ErrProvenanceUnverified, nil)
	}
	if t := d.GetWorkflowExecutionInfo().GetType().GetName(); t != WorkflowType {
		return temporal.NewNonRetryableApplicationError(fmt.Sprintf("parent %s is a %s, not an interpreter run", wid, t), ErrProvenanceUnverified, nil)
	}
	return nil
}

// CodeStep is a code-first workflow started from the canvas (§7.3).
type CodeStep struct {
	WorkflowID string         `json:"workflowId"`
	Type       string         `json:"type"`
	TaskQueue  string         `json:"taskQueue,omitempty"`
	Input      map[string]any `json:"input,omitempty"`
	Submitter  string         `json:"submitter"`
}

// CodeWorkflow starts the declared type in `<ns>` (never cross-namespace) and
// waits for its result, heartbeating; a retried activity attaches to the same
// run (RejectDuplicate + no error when already started), and a cancelled one
// requests the code run's cancellation.
func (a *Activities) CodeWorkflow(ctx context.Context, s CodeStep) (*StepResult, error) {
	defer trackRunning(a.Namespace)()
	tq := s.TaskQueue
	if tq == "" {
		return nil, temporal.NewNonRetryableApplicationError("a code workflow step names its task queue", InvalidStep, nil)
	}
	var args []any
	if s.Input != nil {
		args = append(args, s.Input)
	}
	run, err := a.Code.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: s.WorkflowID, TaskQueue: tq,
		WorkflowIDReusePolicy:                    enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
		WorkflowExecutionErrorWhenAlreadyStarted: false,
	}, s.Type, args...)
	if err != nil {
		return nil, err
	}
	resc := make(chan error, 1)
	var out any
	go func() { resc <- run.Get(ctx, &out) }()
	// ended handles the activity's context ending, however the select noticed:
	// run.Get returns the context's error too, and reading that as the code
	// workflow failing would fail the step for good on a mere shutdown.
	ended := func() (*StepResult, error) {
		if workerStopping(ctx) {
			// Shutting down: the code run carries on and the retried
			// activity attaches to it (RejectDuplicate, no error if started).
			return nil, ctx.Err()
		}
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = a.Code.CancelWorkflow(cctx, run.GetID(), run.GetRunID())
		cancel()
		return nil, ctx.Err()
	}
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case err := <-resc:
			if ctx.Err() != nil {
				return ended()
			}
			if err != nil {
				return nil, temporal.NewNonRetryableApplicationError(fmt.Sprintf("code workflow %s failed: %v", s.Type, err), StepFailed, nil)
			}
			b, _ := json.Marshal(out)
			return &StepResult{Result: truncateTail(string(b), 3*1024)}, nil
		case <-tick.C:
			activity.RecordHeartbeat(ctx)
		case <-ctx.Done():
			return ended()
		}
	}
}

// workerStopping reports whether an activity's context ended because this
// interpreter is stopping (a deploy, an eviction, scale to zero) rather than
// because Temporal cancelled the activity. The SDK closes the worker stop
// channel before it cancels running activities, so the two can be told apart.
// Treating a shutdown as a cancel deleted a running step's Job and ran the step
// a second time on the next attempt (T1 live, EKS 2026-12-10).
func workerStopping(ctx context.Context) bool {
	select {
	case <-activity.GetWorkerStopChannel(ctx):
		return true
	default:
		return false
	}
}

func truncateTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
