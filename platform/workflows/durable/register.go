/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"os"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"adhar-io/adhar/platform/events"
)

// WorkflowRegistry is what registers the workflow: a worker or a replayer.
type WorkflowRegistry interface {
	RegisterWorkflowWithOptions(w interface{}, options workflow.RegisterOptions)
}

// RegisterWorkflow registers adhar.interpreter under its fixed name.
func RegisterWorkflow(r WorkflowRegistry) {
	r.RegisterWorkflowWithOptions(Interpreter, workflow.RegisterOptions{Name: WorkflowType})
}

// RegisterActivities registers the activities under their fixed names.
func RegisterActivities(w worker.ActivityRegistry, a *Activities) {
	w.RegisterActivityWithOptions(a.Start, activity.RegisterOptions{Name: ActivityStart})
	w.RegisterActivityWithOptions(a.ReadApproval, activity.RegisterOptions{Name: ActivityReadApproval})
	w.RegisterActivityWithOptions(a.VerifyParent, activity.RegisterOptions{Name: ActivityVerifyParent})
	w.RegisterActivityWithOptions(a.Job, activity.RegisterOptions{Name: ActivityJob})
	w.RegisterActivityWithOptions(a.CodeWorkflow, activity.RegisterOptions{Name: ActivityCodeWorkflow})
	w.RegisterActivityWithOptions(a.Argo, activity.RegisterOptions{Name: ActivityArgo})
}

// NewWorker is the interpreter's worker on `<ns>.adhar`, task queue
// adhar-interpreter, unversioned (tests; NewVersionedWorker is the process's).
func NewWorker(a *Activities) worker.Worker { return NewVersionedWorker(a, Versioning{}) }

// NewVersionedWorker is the interpreter's worker on `<ns>.adhar`, task queue
// adhar-interpreter, registered as version v of its Worker Deployment with
// every run Pinned (versioning.go, D-20); the zero Versioning is unversioned.
//
// The workflow is registered with the activities' event publisher in its
// context (events.go); with none configured it is the bus's own opt-in
// default, ADHAR_EVENTS_BRIDGE_URL.
func NewVersionedWorker(a *Activities, v Versioning) worker.Worker {
	w := worker.New(a.Canvas, TaskQueue, v.WorkerOptions())
	if a.Events == nil {
		a.Events = events.NewFromEnv(os.Getenv(EnvPlatformHost), EventComponent+"/"+a.Namespace)
	}
	w.RegisterWorkflowWithOptions(interpreterWithEvents(a.Events), workflow.RegisterOptions{Name: WorkflowType})
	RegisterActivities(w, a)
	return w
}

func resetRequest(ns, wid, runID, reason string, eventID int64, requestID string, excludeSignals bool) *workflowservice.ResetWorkflowExecutionRequest {
	req := &workflowservice.ResetWorkflowExecutionRequest{
		Namespace:                 ns,
		WorkflowExecution:         &commonpb.WorkflowExecution{WorkflowId: wid, RunId: runID},
		Reason:                    reason,
		WorkflowTaskFinishEventId: eventID,
		RequestId:                 requestID,
	}
	if excludeSignals {
		req.ResetReapplyExcludeTypes = []enumspb.ResetReapplyExcludeType{enumspb.RESET_REAPPLY_EXCLUDE_TYPE_SIGNAL}
	}
	return req
}
