/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const canDoc = `
contract: 1
entrypoint: main
onExit: notify
templates:
  - name: main
    dag:
      tasks:
        - {name: a, template: step, compensate: {template: undo}}
        - {name: b, template: step, depends: a}
        - {name: c, template: step, depends: b}
  - name: step
    container: {image: busybox:1.36, command: ["true"], resources: {requests: {cpu: 10m}}}
  - name: undo
    container: {image: busybox:1.36, command: ["true"], resources: {requests: {cpu: 10m}}}
  - name: notify
    container: {image: busybox:1.36, command: ["true"], resources: {requests: {cpu: 10m}}}
`

// §7.5, §7.8: continue-as-new carries the snapshot, so a promotion of the
// definition between segments never fails the run and the next segment never
// reads the object; the saga stack and the finished tasks cross over.
func TestContinueAsNewCarriesTheSnapshot(t *testing.T) {
	s := doc(t, canDoc)
	env := newEnv(t)
	started(env, s, "alice")
	env.SetContinueAsNewSuggested(true)
	var ran []string
	env.OnActivity(ActivityJob, mock.Anything, mock.Anything).Return(func(_ context.Context, js JobStep) (*StepResult, error) {
		ran = append(ran, js.NodePath)
		return &StepResult{Result: "ok"}, nil
	})
	env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r", UID: "u"}})
	var can *workflow.ContinueAsNewError
	if !errors.As(env.GetWorkflowError(), &can) {
		t.Fatalf("a run the server asked to continue as new did not: %v (ran %v)", env.GetWorkflowError(), ran)
	}
	if strings.Join(ran, ",") != "main/a" {
		t.Fatalf("the first segment should stop at the first quiescent point, after a: ran %v", ran)
	}
	var next RunInput
	if err := converter.GetDefaultDataConverter().FromPayloads(can.Input, &next); err != nil {
		t.Fatal(err)
	}
	c := next.Carry
	if c == nil || c.Start == nil || c.Start.Snapshot == nil || c.Start.Snapshot.Spec == nil || c.Segment != 1 {
		t.Fatalf("the next segment does not carry the snapshot: %+v", c)
	}
	if c.Done["a"].Phase != NodeSucceeded || len(c.Compensations) != 1 || c.Compensations[0].Template != "undo" {
		t.Fatalf("finished tasks or the saga stack did not cross over: %+v", c)
	}

	// Segment 2: the definition was promoted meanwhile — reading it now would
	// fail DefinitionChanged — but the segment must not read it at all.
	env2 := newEnv(t)
	env2.SetContinuedExecutionRunID("segment-1")
	reads := 0
	env2.OnActivity(ActivityStart, mock.Anything, mock.Anything).Return(func(context.Context, RunInput) (*StartResult, error) {
		reads++
		return nil, temporal.NewNonRetryableApplicationError("promoted", ErrDefinitionChanged, nil)
	})
	ran = nil
	env2.OnActivity(ActivityJob, mock.Anything, mock.Anything).Return(func(_ context.Context, js JobStep) (*StepResult, error) {
		ran = append(ran, js.NodePath)
		return &StepResult{Result: "ok"}, nil
	})
	env2.ExecuteWorkflow(WorkflowType, next)
	if err := env2.GetWorkflowError(); err != nil || reads != 0 {
		t.Fatalf("the continued segment read the definition (%d reads) or failed: %v", reads, err)
	}
	if strings.Join(ran, ",") != "main/b,main/c,onExit" {
		t.Fatalf("the continued segment ran %v; want b, c and the exit handler, never a again", ran)
	}
}

// INV-T4: a Carry is accepted only from an execution the SERVER says
// continued another — never from a fresh start that hands itself a snapshot.
func TestACarryOutsideAContinuedExecutionIsRefused(t *testing.T) {
	env := newEnv(t)
	env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest,
		Carry: &CarriedState{Start: &StartResult{Snapshot: &Snapshot{Spec: doc(t, canDoc)}, Submitter: "admin"}}})
	var ae *temporal.ApplicationError
	if !errors.As(env.GetWorkflowError(), &ae) || ae.Type() != ErrProvenanceUnverified {
		t.Fatalf("a fresh start carrying its own snapshot ran: %v", env.GetWorkflowError())
	}
}

// INV-T10: continue-as-new is behind GetVersion(adhar.continue-as-new). With
// the budget forced to a few events, every history recorded before it existed
// still replays: the version question answers DefaultVersion for them.
func TestContinueAsNewIsBehindItsVersionGate(t *testing.T) {
	continueAsNewAt = 5
	defer func() { continueAsNewAt = EventBudget }()
	n := 0
	for _, file := range corpus(t) {
		if strings.HasPrefix(filepath.Base(filepath.Dir(file)), "v0.1.83") {
			n++
			if err := replay(t, file); err != nil {
				t.Errorf("%s, recorded before continue-as-new, no longer replays: %v", file, err)
			}
		}
	}
	if n == 0 {
		t.Fatal("no pre-continue-as-new history to replay")
	}
}
