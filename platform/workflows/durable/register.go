/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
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
}

// NewWorker is the interpreter's worker on `<ns>.adhar`, task queue
// adhar-interpreter.
func NewWorker(a *Activities) worker.Worker {
	w := worker.New(a.Canvas, TaskQueue, worker.Options{})
	RegisterWorkflow(w)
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
