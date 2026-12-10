/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"encoding/json"
	"sort"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// VersionContinueAsNew is the workflow.GetVersion change id of continue-as-new
// (§7.8, INV-T10). A run recorded before it never continues as new on replay;
// a new run records the marker the first time it reaches a quiescent point
// over its budget.
const VersionContinueAsNew = "adhar.continue-as-new"

// MaxCarriedBytes caps what one segment hands the next (§7.8): with the
// snapshot (≤ 256 KiB) inside it, the carried input stays well under the 2 MiB
// payload error.
const MaxCarriedBytes = 768 * 1024

// continueAsNewAt is the history length at which a run continues as new at
// its next quiescent point, whatever the server suggests: the interpreter's
// event budget per segment (§7.8), below Temporal's 10,240-event warning.
// A variable only so the replay tests can force the decision.
var continueAsNewAt = EventBudget

// CarriedState is what one execution segment hands the next through
// continue-as-new (§7.5). It carries the SNAPSHOT, the verdict and the
// provenance, so a new segment never re-reads the definition: a promotion
// between segments cannot fail the run with DefinitionChanged, and the run
// stays frozen.
type CarriedState struct {
	Start *StartResult `json:"start"`
	// Done are the entrypoint DAG's finished tasks, by task name.
	Done map[string]CarriedTask `json:"done,omitempty"`
	// Nodes are the outputs recorded so far, by node path.
	Nodes map[string]TaskOutputs `json:"nodes,omitempty"`
	// Compensations is the saga stack, oldest first.
	Compensations []CarriedCompensation `json:"compensations,omitempty"`
	// Seen are request uids already decided or delivered (replays refused).
	Seen []string `json:"seen,omitempty"`
	// Signals are delivered signals no node has consumed yet.
	Signals map[string][]map[string]any `json:"signals,omitempty"`
	// Segment counts continue-as-new hops (the first execution is 0).
	Segment int `json:"segment"`
}

// CarriedTask is one finished task of the entrypoint DAG.
type CarriedTask struct {
	Phase  string      `json:"phase"`
	Items  []string    `json:"items,omitempty"`
	Output TaskOutputs `json:"output"`
}

// CarriedCompensation is one saga entry, by template name.
type CarriedCompensation struct {
	Path     string            `json:"path"`
	Template string            `json:"template"`
	Inputs   map[string]string `json:"inputs,omitempty"`
}

// restore takes a carried segment's state into the run (no commands: a run
// with no Carry takes none of this path, so old histories replay unchanged).
func (r *run) restore(c *CarriedState) {
	r.segment = c.Segment
	r.carried = c.Done
	for k, v := range c.Nodes {
		r.nodes[k] = v
	}
	for _, uid := range c.Seen {
		r.seen[uid] = true
	}
	for k, v := range c.Signals {
		r.signals[k] = v
	}
	for _, cc := range c.Compensations {
		if t := r.spec.Template(cc.Template); t != nil {
			r.comps = append(r.comps, compensation{path: cc.Path, tmpl: t, in: cc.Inputs})
		}
	}
}

// overBudget is true when the server suggests continue-as-new or the
// segment's history passed the interpreter's own budget. Both read the
// workflow task's recorded attributes, so the answer is the same on replay.
func overBudget(ctx workflow.Context) bool {
	info := workflow.GetInfo(ctx)
	return info.GetContinueAsNewSuggested() || int(info.GetCurrentHistoryLength()) > continueAsNewAt
}

// continueAsNew is asked at a quiescent point of the entrypoint DAG — nothing
// in flight, no handler running — and returns the ContinueAsNew error when
// this segment should end, or nil to carry on. The GetVersion question is
// asked only once the budget is exceeded, so a recorded run that never
// exceeded it replays with no marker.
func (r *run) continueAsNew(ctx workflow.Context, in RunInput, states map[string]*taskState) error {
	if !overBudget(ctx) || !workflow.AllHandlersFinished(ctx) {
		return nil
	}
	if workflow.GetVersion(ctx, VersionContinueAsNew, workflow.DefaultVersion, 1) < 1 {
		return nil
	}
	c := &CarriedState{Start: r.start, Nodes: r.nodes, Segment: r.segment + 1, Done: map[string]CarriedTask{}}
	names := make([]string, 0, len(states))
	for n := range states {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if st := states[n]; st.done {
			c.Done[n] = CarriedTask{Phase: st.result.Phase, Items: st.result.Items, Output: st.out}
		}
	}
	for _, cp := range r.comps {
		c.Compensations = append(c.Compensations, CarriedCompensation{Path: cp.path, Template: cp.tmpl.Name, Inputs: cp.in})
	}
	for uid := range r.seen {
		c.Seen = append(c.Seen, uid)
	}
	sort.Strings(c.Seen)
	if len(r.signals) > 0 {
		c.Signals = map[string][]map[string]any{}
		for k, v := range r.signals {
			if len(v) > 0 {
				c.Signals[k] = v
			}
		}
	}
	if b, err := json.Marshal(c); err != nil || len(b) > MaxCarriedBytes {
		// Carrying on in place is better than failing a run whose state
		// outgrew the hand-over: the server's hard limit is far above this.
		workflow.GetLogger(ctx).Warn("not continuing as new: the carried state is over its cap", "bytes", len(b), "cap", MaxCarriedBytes)
		return nil
	}
	next := RunInput{Ref: in.Ref, Request: in.Request, Parameters: in.Parameters, Trigger: in.Trigger, ScheduleID: in.ScheduleID, Carry: c}
	return workflow.NewContinueAsNewError(ctx, WorkflowType, next)
}

// carriedStart is begin() for a continued segment: the snapshot is taken from
// the carried state, never re-read — and only when the SERVER says this
// execution continued another (a Carry in a fresh start is refused).
func carriedStart(ctx workflow.Context, in RunInput) (*StartResult, error) {
	if workflow.GetInfo(ctx).ContinuedExecutionRunID == "" {
		return nil, temporal.NewNonRetryableApplicationError("carried state is accepted only from a continued execution", ErrProvenanceUnverified, nil)
	}
	if in.Carry.Start == nil || in.Carry.Start.Snapshot == nil || in.Carry.Start.Snapshot.Spec == nil {
		return nil, temporal.NewNonRetryableApplicationError("the carried state holds no snapshot", ErrInvalidDefinition, nil)
	}
	return in.Carry.Start, nil
}
