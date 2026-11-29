/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflows

import (
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// State is what a run is doing, as a person needs to read it. It refines
// Argo's status.phase with the two things the phase alone hides: a run that
// is paused (spec.suspend, or a suspend node waiting for a decision) and a run
// that ended because someone stopped or terminated it.
type State string

const (
	StatePending    State = "Pending"
	StateRunning    State = "Running"
	StateSuspended  State = "Suspended"
	StateWaiting    State = "Waiting"
	StateSucceeded  State = "Succeeded"
	StateFailed     State = "Failed"
	StateError      State = "Error"
	StateStopped    State = "Stopped"
	StateTerminated State = "Terminated"
	StateUnknown    State = "Unknown"
)

// Finished reports a state no run leaves.
func (s State) Finished() bool {
	switch s {
	case StateSucceeded, StateFailed, StateError, StateStopped, StateTerminated:
		return true
	}
	return false
}

// Exit codes a waiting command ends with, so a script or a workflow step can
// read the outcome without parsing output. `adhar batch` uses 4 for a stopped
// run as well.
const (
	ExitSucceeded = 0
	ExitFailed    = 1
	ExitError     = 2
	ExitStopped   = 4
)

// StateOf reads a run's state.
func StateOf(wf *unstructured.Unstructured) State {
	phase, _, _ := unstructured.NestedString(wf.Object, "status", "phase")
	shutdown, _, _ := unstructured.NestedString(wf.Object, "spec", "shutdown")
	switch phase {
	case PhaseSucceeded:
		return StateSucceeded
	case PhaseFailed, PhaseError:
		switch shutdown {
		case "Stop":
			return StateStopped
		case "Terminate":
			return StateTerminated
		}
		if phase == PhaseError {
			return StateError
		}
		return StateFailed
	case PhaseRunning:
		if suspended, _, _ := unstructured.NestedBool(wf.Object, "spec", "suspend"); suspended {
			return StateSuspended
		}
		if nodes, err := Nodes(wf); err == nil && len(WaitingNodes(nodes)) > 0 {
			return StateWaiting
		}
		return StateRunning
	case "", PhasePending:
		if suspended, _, _ := unstructured.NestedBool(wf.Object, "spec", "suspend"); suspended {
			return StateSuspended
		}
		return StatePending
	}
	return StateUnknown
}

// ExitCodeOf maps a finished state to the process exit code.
func ExitCodeOf(s State) int {
	switch s {
	case StateSucceeded:
		return ExitSucceeded
	case StateError:
		return ExitError
	case StateStopped, StateTerminated:
		return ExitStopped
	}
	return ExitFailed
}

// IsGameDay reports a game-day run. Abort for those means Stop — exit
// handlers run and every fault is reverted — and never Terminate (INV-8).
func IsGameDay(wf *unstructured.Unstructured) bool {
	l := wf.GetLabels()
	return l[LabelChaosGameDay] != "" || l[LabelGameDayRun] != "" || l[LabelGameDayPlan] != ""
}

// TemplateOf names what a run was started from: "template/<name>",
// "cluster-template/<name>", "cron/<name>", or "" for an inline spec.
func TemplateOf(wf *unstructured.Unstructured) string {
	l := wf.GetLabels()
	if ref, ok, _ := unstructured.NestedMap(wf.Object, "spec", "workflowTemplateRef"); ok {
		name, _ := ref["name"].(string)
		if cs, _ := ref["clusterScope"].(bool); cs {
			return "cluster-template/" + name
		}
		return "template/" + name
	}
	switch {
	case l[LabelCronWorkflow] != "":
		return "cron/" + l[LabelCronWorkflow]
	case l[LabelWorkflowTemplate] != "":
		return "template/" + l[LabelWorkflowTemplate]
	case l[LabelClusterWorkflowTemplate] != "":
		return "cluster-template/" + l[LabelClusterWorkflowTemplate]
	}
	return ""
}

// Times returns when the run started and finished (zero when not yet).
func Times(wf *unstructured.Unstructured) (started, finished time.Time) {
	s, _, _ := unstructured.NestedString(wf.Object, "status", "startedAt")
	f, _, _ := unstructured.NestedString(wf.Object, "status", "finishedAt")
	started, _ = time.Parse(time.RFC3339, s)
	finished, _ = time.Parse(time.RFC3339, f)
	return started, finished
}

// Summary is one run as the CLI lists it and as -o json carries it.
type Summary struct {
	Namespace   string    `json:"namespace"`
	Name        string    `json:"name"`
	UID         string    `json:"uid,omitempty"`
	State       State     `json:"state"`
	Phase       string    `json:"phase,omitempty"`
	From        string    `json:"from,omitempty"`
	Progress    string    `json:"progress,omitempty"`
	Message     string    `json:"message,omitempty"`
	SubmittedBy string    `json:"submittedBy,omitempty"`
	Created     time.Time `json:"created"`
	StartedAt   time.Time `json:"startedAt,omitempty"`
	FinishedAt  time.Time `json:"finishedAt,omitempty"`
	Archived    bool      `json:"archived,omitempty"`
}

// Summarize reads the Summary of a run.
func Summarize(wf *unstructured.Unstructured) Summary {
	phase, _, _ := unstructured.NestedString(wf.Object, "status", "phase")
	progress, _, _ := unstructured.NestedString(wf.Object, "status", "progress")
	message, _, _ := unstructured.NestedString(wf.Object, "status", "message")
	started, finished := Times(wf)
	return Summary{
		Namespace:   wf.GetNamespace(),
		Name:        wf.GetName(),
		UID:         string(wf.GetUID()),
		State:       StateOf(wf),
		Phase:       phase,
		From:        TemplateOf(wf),
		Progress:    progress,
		Message:     message,
		SubmittedBy: wf.GetAnnotations()[AnnotationSubmittedBy],
		Created:     wf.GetCreationTimestamp().Time,
		StartedAt:   started,
		FinishedAt:  finished,
	}
}
