/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"adhar-io/adhar/platform/events"
)

// Run and approval events (docs/design/0029 §11.6). The interpreter publishes
// io.adhar.workflow.run.{started,succeeded,failed,cancelled,terminated} and
// io.adhar.workflow.approval.{requested,decided} onto topic adhar.workflow with
// the `engine: temporal` extension, through the same advisory publisher as the
// manager (platform/events: bounded queue, drop-oldest, opt-in through
// ADHAR_EVENTS_BRIDGE_URL). Publishing never affects a run:
//
//   - it happens in workflow code but NEVER while replaying, and adds nothing to
//     history (no activity, no marker, no side effect recorded), so every
//     recorded history replays unchanged;
//   - a workflow task that is retried after a crash runs the same code again and
//     publishes again, so the event id is DETERMINISTIC —
//     sha256(rid:node:transition)[0:32] — and a consumer deduplicates on
//     (source, id); `time` is the workflow clock, so the copy is identical;
//   - run.terminated cannot come from workflow code (Terminate runs none): the
//     watcher publishes it when it carries out a terminate DurableRunAction.

// EventPublisher is what the interpreter publishes through (events.Publisher).
type EventPublisher interface {
	Publish(ctx context.Context, e events.Event)
}

// EventComponent is the interpreter's CloudEvents `source` component; the
// namespace is appended, so each interpreter is its own source.
const EventComponent = "durable-interpreter"

// EnvPlatformHost is the platform host the composition hands the interpreter,
// the `<cluster>` of its CloudEvents source (as the manager uses its host).
const EnvPlatformHost = "ADHAR_PLATFORM_HOST"

type publisherKey struct{}

// WithPublisher hands the workflow code a publisher. A workflow.Context value
// is not part of history, so a replayer without one replays identically.
func WithPublisher(ctx workflow.Context, p EventPublisher) workflow.Context {
	if p == nil {
		return ctx
	}
	return workflow.WithValue(ctx, publisherKey{}, p)
}

// interpreterWithEvents is adhar.interpreter with a publisher in its context.
func interpreterWithEvents(p EventPublisher) func(workflow.Context, RunInput) (Result, error) {
	return func(ctx workflow.Context, in RunInput) (Result, error) {
		return Interpreter(WithPublisher(ctx, p), in)
	}
}

// EventID is a run event's deterministic id (§11.6).
func EventID(runID, node, transition string) string {
	sum := sha256.Sum256([]byte(runID + ":" + node + ":" + transition))
	return hex.EncodeToString(sum[:])[:32]
}

// EventSubject is `<ns>/<wid>/<rid>`, `/<node>` appended for an approval.
func EventSubject(ns, wid, runID, node string) string {
	s := ns + "/" + wid + "/" + runID
	if node != "" {
		s += "/" + node
	}
	return s
}

// RunEventType is the run.* type for how a run ended.
func RunEventType(err error) string {
	switch {
	case err == nil:
		return events.TypeWorkflowRunSucceeded
	case temporal.IsCanceledError(err):
		return events.TypeWorkflowRunCancelled
	}
	return events.TypeWorkflowRunFailed
}

// emit publishes one transition of this run (a no-op while replaying, or with
// no publisher).
func (r *run) emit(ctx workflow.Context, typ, node, transition string, data map[string]any) {
	p, _ := ctx.Value(publisherKey{}).(EventPublisher)
	if p == nil || workflow.IsReplaying(ctx) {
		return
	}
	info := workflow.GetInfo(ctx)
	ns := strings.TrimSuffix(info.Namespace, CanvasNamespace(""))
	if data == nil {
		data = map[string]any{}
	}
	data["namespace"] = ns
	data["workflowId"] = r.wid
	data["runId"] = info.WorkflowExecution.RunID
	if r.start != nil {
		data["submitter"] = r.start.Submitter
		data["provenance"] = r.start.Provenance
		if r.start.Snapshot != nil {
			data["definition"] = r.start.Snapshot.Name
			data["specHash"] = r.start.Snapshot.SpecHash
		}
	}
	b, err := json.Marshal(data)
	if err != nil {
		return
	}
	p.Publish(context.Background(), events.Event{
		ID:              EventID(info.WorkflowExecution.RunID, node, transition),
		Type:            typ,
		Subject:         EventSubject(ns, r.wid, info.WorkflowExecution.RunID, node),
		Time:            events.Timestamp(workflow.Now(ctx)),
		DataContentType: "application/json",
		Data:            b,
		Engine:          events.EngineTemporal,
		Correlation:     r.wid,
	})
}

// endEvent publishes how the run ended (not for a continue-as-new segment).
func (r *run) endEvent(ctx workflow.Context, phase string, runErr error) {
	typ := RunEventType(runErr)
	data := map[string]any{"phase": phase}
	if runErr != nil {
		data["message"] = truncateTail(runErr.Error(), 512)
	}
	// A cancelled run publishes on a disconnected context: the run's own is done.
	dctx, _ := workflow.NewDisconnectedContext(ctx)
	r.emit(dctx, typ, "", typ[strings.LastIndex(typ, ".")+1:], data)
}
