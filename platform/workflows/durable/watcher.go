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
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"

	"adhar-io/adhar/platform/events"
)

// GVRDurableWorker is the code-first catalogue (§6.5).
var GVRDurableWorker = schema.GroupVersionResource{Group: "platform.adhar.io", Version: "v1alpha1", Resource: "durableworkers"}

var (
	requestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "adhar_durable_requests_total", Help: "Request objects the interpreter carried out, by kind and outcome.",
	}, []string{"kind", "outcome"})
	requestErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "adhar_durable_request_errors_total", Help: "Transient errors carrying out request objects (retried).",
	}, []string{"kind"})
)

func init() { prometheus.MustRegister(requestsTotal, requestErrors) }

// Watcher turns admitted request objects into Temporal calls with the
// interpreter's own client, and writes their status (§7.6). It never acts on
// an object whose status is already final, so a point-in-time restore of the
// database never re-applies a decision (§5.4).
type Watcher struct {
	A      *Activities
	Log    *slog.Logger
	Resync time.Duration

	mu      sync.Mutex
	waiting map[string]bool // run uids with a completion waiter
	queue   chan item
}

type item struct {
	gvr  schema.GroupVersionResource
	name string
}

// Run starts the informers and the single worker loop; it returns when ctx ends.
func (w *Watcher) Run(ctx context.Context) error {
	if w.Resync == 0 {
		w.Resync = time.Minute
	}
	w.waiting = map[string]bool{}
	w.queue = make(chan item, 1024)
	f := dynamicinformer.NewFilteredDynamicSharedInformerFactory(w.A.Dynamic, w.Resync, w.A.Namespace, nil)
	for _, gvr := range []schema.GroupVersionResource{GVRDurableRun, GVRDurableApproval, GVRDurableRunAction} {
		gvr := gvr
		inf := f.ForResource(gvr).Informer()
		enqueue := func(obj any) {
			if u, ok := obj.(*unstructured.Unstructured); ok {
				select {
				case w.queue <- item{gvr: gvr, name: u.GetName()}:
				default:
					requestErrors.WithLabelValues(gvr.Resource).Inc() // full: the resync brings it back
				}
			}
		}
		if _, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: enqueue, UpdateFunc: func(_, n any) { enqueue(n) }}); err != nil {
			return err
		}
	}
	f.Start(ctx.Done())
	for gvr, ok := range f.WaitForCacheSync(ctx.Done()) {
		if !ok {
			return fmt.Errorf("informer for %s never synced", gvr.Resource)
		}
	}
	// Schedules (§4.5, T5-1): the interpreter is the only writer of
	// <ns>.adhar, so it keeps the declared schedules there itself.
	api := w.A.Schedules
	if api == nil && w.A.Canvas != nil {
		api = TemporalSchedules{C: w.A.Canvas}
	}
	if api != nil {
		log := w.Log
		if log == nil {
			log = slog.Default()
		}
		go RunScheduleReconciler(ctx, w.A.Dynamic, w.A.Namespace, api, w.Resync, log)
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case it := <-w.queue:
			lister := f.ForResource(it.gvr).Lister().ByNamespace(w.A.Namespace)
			o, err := lister.Get(it.name)
			if err != nil {
				continue
			}
			u := o.(*unstructured.Unstructured).DeepCopy()
			cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			switch it.gvr {
			case GVRDurableRun:
				w.handleRun(cctx, ctx, u)
			case GVRDurableApproval:
				w.handleApproval(cctx, u)
			case GVRDurableRunAction:
				w.handleAction(cctx, u)
			}
			cancel()
		}
	}
}

func phase(u *unstructured.Unstructured) string {
	p, _, _ := unstructured.NestedString(u.Object, "status", "phase")
	return p
}

// setStatus writes a request's status; settled ones get settledAt (P4 deletes
// them a week later).
func (w *Watcher) setStatus(ctx context.Context, gvr schema.GroupVersionResource, u *unstructured.Unstructured, st map[string]any) {
	if st["phase"] == PhaseDone || st["phase"] == PhaseRefused || (gvr != GVRDurableRun && st["phase"] == PhaseAccepted) {
		st["settledAt"] = time.Now().UTC().Format(time.RFC3339)
	}
	for i := 0; i < 3; i++ {
		cur, err := w.A.Dynamic.Resource(gvr).Namespace(w.A.Namespace).Get(ctx, u.GetName(), metav1.GetOptions{})
		if err != nil || cur.GetUID() != u.GetUID() {
			return
		}
		old, _, _ := unstructured.NestedMap(cur.Object, "status")
		merged := map[string]any{}
		for k, v := range old {
			merged[k] = v
		}
		for k, v := range st {
			merged[k] = v
		}
		cur.Object["status"] = merged
		if _, err = w.A.Dynamic.Resource(gvr).Namespace(w.A.Namespace).UpdateStatus(ctx, cur, metav1.UpdateOptions{}); err == nil {
			return
		}
	}
}

func (w *Watcher) refuse(ctx context.Context, gvr schema.GroupVersionResource, u *unstructured.Unstructured, reason, msg string) {
	requestsTotal.WithLabelValues(gvr.Resource, "refused").Inc()
	w.Log.Info("request refused", "kind", gvr.Resource, "name", u.GetName(), "reason", reason, "message", msg)
	w.setStatus(ctx, gvr, u, map[string]any{"phase": PhaseRefused, "reason": reason, "message": truncateTail(msg, 2048)})
}

// handleRun starts a DurableRun once, and watches it to completion.
func (w *Watcher) handleRun(ctx, life context.Context, u *unstructured.Unstructured) {
	switch phase(u) {
	case PhaseDone, PhaseRefused:
		return
	case PhaseAccepted:
		wid, _, _ := unstructured.NestedString(u.Object, "status", "workflowId")
		runID, _, _ := unstructured.NestedString(u.Object, "status", "runId")
		tns, _, _ := unstructured.NestedString(u.Object, "status", "temporalNamespace")
		w.await(life, u, wid, runID, tns)
		return
	}
	uid := string(u.GetUID())
	actor, _, _ := unstructured.NestedString(u.Object, "spec", "actor", "username")
	if def, ok, _ := unstructured.NestedString(u.Object, "spec", "definition", "name"); ok && def != "" {
		if _, has := u.Object["spec"].(map[string]any)["input"]; has {
			w.refuse(ctx, GVRDurableRun, u, "InvalidRequest", "a canvas run takes parameters, not input")
			return
		}
		hash, _, _ := unstructured.NestedString(u.Object, "spec", "definition", "specHash")
		params, _, _ := unstructured.NestedStringMap(u.Object, "spec", "parameters")
		prov := ProvenanceUser
		if strings.HasPrefix(actor, "system:serviceaccount:") {
			prov = ProvenanceServiceAccount
		}
		wid := def + "-" + ShortHash(uid, 8)
		run, err := w.A.Canvas.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			ID: wid, TaskQueue: TaskQueue,
			WorkflowIDReusePolicy:                    enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
			WorkflowExecutionErrorWhenAlreadyStarted: false,
			TypedSearchAttributes: temporal.NewSearchAttributes(
				temporal.NewSearchAttributeKeyKeyword(SADefinition).ValueSet(def),
				temporal.NewSearchAttributeKeyKeyword(SASpecHash).ValueSet(hash),
				temporal.NewSearchAttributeKeyKeyword(SASubmitter).ValueSet(actor),
				temporal.NewSearchAttributeKeyKeyword(SAProvenance).ValueSet(prov),
			),
		}, WorkflowType, RunInput{Ref: DefinitionRef{Name: def}, Request: &RequestRef{Name: u.GetName(), UID: uid}, Parameters: params, Trigger: TriggerRequest})
		if err != nil {
			requestErrors.WithLabelValues("durableruns").Inc()
			w.Log.Error("starting a run", "run", u.GetName(), "err", err)
			return // retried on the next resync
		}
		requestsTotal.WithLabelValues("durableruns", "accepted").Inc()
		w.setStatus(ctx, GVRDurableRun, u, map[string]any{"phase": PhaseAccepted, "workflowId": run.GetID(), "runId": run.GetRunID(), "temporalNamespace": CanvasNamespace(w.A.Namespace)})
		w.await(life, u, run.GetID(), run.GetRunID(), CanvasNamespace(w.A.Namespace))
		return
	}
	// A code-first type, declared by a DurableWorker in this namespace (D-32).
	typ, _, _ := unstructured.NestedString(u.Object, "spec", "workflow", "type")
	tq, _, _ := unstructured.NestedString(u.Object, "spec", "workflow", "taskQueue")
	entry, err := w.catalog(ctx, typ, tq)
	if err != nil {
		requestErrors.WithLabelValues("durableruns").Inc()
		return
	}
	if entry == nil {
		w.refuse(ctx, GVRDurableRun, u, ReasonNotDeclared, fmt.Sprintf("no DurableWorker in %s declares workflow type %q", w.A.Namespace, typ))
		return
	}
	queue := entry.Queue
	input, _, _ := unstructured.NestedMap(u.Object, "spec", "input")
	if b, _ := json.Marshal(input); len(b) > MaxInputBytes {
		w.refuse(ctx, GVRDurableRun, u, ReasonInvalidRequest, fmt.Sprintf("input is %d bytes; the cap is %d", len(b), MaxInputBytes))
		return
	}
	// The input is validated against the schema the worker declares (§6.6).
	if entry.Input != nil && input != nil {
		if m, _ := jsonObject(input); m != nil {
			if err := checkSchema(entry.resolve(entry.Input), m); err != nil {
				w.refuse(ctx, GVRDurableRun, u, ReasonInvalidRequest, fmt.Sprintf("input does not fit the schema DurableWorker %s declares for %s: %v", entry.Worker, typ, err))
				return
			}
		}
	}
	var args []any
	if input != nil {
		args = append(args, input)
	}
	run, err := w.A.Code.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: strings.ToLower(typ) + "-" + ShortHash(uid, 8), TaskQueue: queue,
		WorkflowIDReusePolicy:                    enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
		WorkflowExecutionErrorWhenAlreadyStarted: false,
		TypedSearchAttributes:                    temporal.NewSearchAttributes(temporal.NewSearchAttributeKeyKeyword(SASubmitter).ValueSet(actor)),
	}, typ, args...)
	if err != nil {
		requestErrors.WithLabelValues("durableruns").Inc()
		w.Log.Error("starting a code run", "run", u.GetName(), "err", err)
		return
	}
	requestsTotal.WithLabelValues("durableruns", "accepted").Inc()
	w.setStatus(ctx, GVRDurableRun, u, map[string]any{"phase": PhaseAccepted, "workflowId": run.GetID(), "runId": run.GetRunID(), "temporalNamespace": w.A.Namespace})
	w.await(life, u, run.GetID(), run.GetRunID(), w.A.Namespace)
}

// await settles a run's DurableRun when its execution closes.
func (w *Watcher) await(life context.Context, u *unstructured.Unstructured, wid, runID, tns string) {
	uid := string(u.GetUID())
	w.mu.Lock()
	if w.waiting[uid] || wid == "" {
		w.mu.Unlock()
		return
	}
	w.waiting[uid] = true
	w.mu.Unlock()
	c := w.A.Canvas
	if tns == w.A.Namespace {
		c = w.A.Code
	}
	go func() {
		defer func() { w.mu.Lock(); delete(w.waiting, uid); w.mu.Unlock() }()
		err := c.GetWorkflow(life, wid, runID).Get(life, nil)
		if life.Err() != nil {
			return
		}
		reason, msg := "Succeeded", ""
		var canceled *temporal.CanceledError
		var terminated *temporal.TerminatedError
		var timeout *temporal.TimeoutError
		switch {
		case err == nil:
		case errors.As(err, &canceled):
			reason = "Cancelled"
		case errors.As(err, &terminated):
			reason = "Terminated"
		case errors.As(err, &timeout):
			reason = "TimedOut"
		default:
			reason, msg = "Failed", err.Error()
		}
		ctx, cancel := context.WithTimeout(life, time.Minute)
		defer cancel()
		w.setStatus(ctx, GVRDurableRun, u, map[string]any{"phase": PhaseDone, "reason": reason, "message": truncateTail(msg, 2048)})
	}()
}

// handleApproval carries a DurableApproval to Update adhar.decide (a canvas
// run) or to the Update a code-first run's worker declares (codefirst.go); the
// Update id is the object's uid either way, so a retry is deduplicated by the
// server.
func (w *Watcher) handleApproval(ctx context.Context, u *unstructured.Unstructured) {
	if phase(u) != "" && phase(u) != PhasePending {
		return
	}
	scope, _, _ := unstructured.NestedString(u.Object, "spec", "run", "scope")
	if scope == "code" {
		// A code-first run: the Update its worker declares (T4, §7.6).
		w.handleCodeApproval(ctx, u)
		return
	}
	wid, _, _ := unstructured.NestedString(u.Object, "spec", "run", "workflowId")
	runID, _, _ := unstructured.NestedString(u.Object, "spec", "run", "runId")
	h, err := w.A.Canvas.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		UpdateID: string(u.GetUID()), WorkflowID: wid, RunID: runID, UpdateName: UpdateDecide,
		Args:         []any{DecideArgs{ApprovalName: u.GetName(), ApprovalUID: string(u.GetUID())}},
		WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	var node string
	if err == nil {
		err = h.Get(ctx, &node)
	}
	if w.transient(err) {
		requestErrors.WithLabelValues("durableapprovals").Inc()
		return
	}
	if err != nil {
		w.refuse(ctx, GVRDurableApproval, u, "Refused", cause(err))
		return
	}
	requestsTotal.WithLabelValues("durableapprovals", "accepted").Inc()
	w.setStatus(ctx, GVRDurableApproval, u, map[string]any{"phase": PhaseAccepted, "workflowId": wid, "temporalNamespace": CanvasNamespace(w.A.Namespace), "reason": "Recorded", "message": "decision recorded on node " + node})
}

// transient is an error worth retrying on the next resync (not a refusal).
func (w *Watcher) transient(err error) bool {
	if err == nil {
		return false
	}
	var unavailable *serviceerror.Unavailable
	var deadline *serviceerror.DeadlineExceeded
	var updateTimeout *client.WorkflowUpdateServiceTimeoutOrCanceledError
	var later retryLater
	return errors.As(err, &later) || errors.As(err, &unavailable) || errors.As(err, &deadline) || errors.As(err, &updateTimeout) || errors.Is(err, context.DeadlineExceeded)
}

func cause(err error) string {
	var ae *temporal.ApplicationError
	if errors.As(err, &ae) {
		return ae.Message()
	}
	return err.Error()
}

// handleAction carries out a DurableRunAction: signal, cancel, terminate, reset.
func (w *Watcher) handleAction(ctx context.Context, u *unstructured.Unstructured) {
	if phase(u) != "" && phase(u) != PhasePending {
		return
	}
	act, _, _ := unstructured.NestedString(u.Object, "spec", "action")
	scope, _, _ := unstructured.NestedString(u.Object, "spec", "run", "scope")
	wid, _, _ := unstructured.NestedString(u.Object, "spec", "run", "workflowId")
	runID, _, _ := unstructured.NestedString(u.Object, "spec", "run", "runId")
	actor, _, _ := unstructured.NestedString(u.Object, "spec", "actor", "username")
	reason, _, _ := unstructured.NestedString(u.Object, "spec", "reason")
	c, tns := w.A.Canvas, CanvasNamespace(w.A.Namespace)
	if scope == "code" {
		c, tns = w.A.Code, w.A.Namespace
	}
	why := fmt.Sprintf("%s by %s (DurableRunAction %s)", act, actor, u.GetName())
	if reason != "" {
		why += ": " + reason
	}
	var err error
	switch act {
	case "signal":
		name, _, _ := unstructured.NestedString(u.Object, "spec", "signal", "name")
		payload, _, _ := unstructured.NestedMap(u.Object, "spec", "signal", "payload")
		if scope == "code" {
			err = w.codeSignal(ctx, u, wid, runID, name, payload, why)
			break
		}
		var h client.WorkflowUpdateHandle
		h, err = c.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
			UpdateID: string(u.GetUID()), WorkflowID: wid, RunID: runID, UpdateName: UpdateSignal,
			Args:         []any{SignalArgs{Name: name, Payload: payload, RequestUID: string(u.GetUID()), Actor: actor}},
			WaitForStage: client.WorkflowUpdateStageCompleted,
		})
		if err == nil {
			err = h.Get(ctx, nil)
		}
	case "cancel":
		err = cancelRun(ctx, c, tns, wid, runID, string(u.GetUID()), why)
	case "terminate":
		if err = c.TerminateWorkflow(ctx, wid, runID, why); err == nil && scope != "code" {
			w.terminated(ctx, c, wid, runID, actor, reason)
		}
	case "reset":
		err = w.reset(ctx, c, tns, u, wid, runID, why)
	default:
		w.refuse(ctx, GVRDurableRunAction, u, "InvalidRequest", "unknown action "+act)
		return
	}
	if w.transient(err) {
		requestErrors.WithLabelValues("durablerunactions").Inc()
		return
	}
	var rf *refusal
	if errors.As(err, &rf) {
		w.refuse(ctx, GVRDurableRunAction, u, rf.reason, rf.msg)
		return
	}
	if err != nil {
		w.refuse(ctx, GVRDurableRunAction, u, "Refused", cause(err))
		return
	}
	requestsTotal.WithLabelValues("durablerunactions", "accepted").Inc()
	w.setStatus(ctx, GVRDurableRunAction, u, map[string]any{"phase": PhaseAccepted, "workflowId": wid, "temporalNamespace": tns, "reason": "Done", "message": why})
}

// reset resets a run to its first or last completed workflow task, or to an
// event, with the object's uid as the request id.
func (w *Watcher) reset(ctx context.Context, c client.Client, tns string, u *unstructured.Unstructured, wid, runID, why string) error {
	to, _, _ := unstructured.NestedString(u.Object, "spec", "reset", "to")
	eventID, _, _ := unstructured.NestedInt64(u.Object, "spec", "reset", "eventId")
	exclude, _, _ := unstructured.NestedBool(u.Object, "spec", "reset", "excludeSignals")
	if to != "event" {
		it := c.GetWorkflowHistory(ctx, wid, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		eventID = 0
		for it.HasNext() {
			ev, err := it.Next()
			if err != nil {
				return err
			}
			if ev.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED {
				eventID = ev.GetEventId()
				if to == "first" || to == "" {
					break
				}
			}
		}
	}
	if eventID == 0 {
		return temporal.NewNonRetryableApplicationError("no workflow task to reset to", ErrRefused, nil)
	}
	if runID == "" {
		d, err := c.DescribeWorkflowExecution(ctx, wid, "")
		if err != nil {
			return err
		}
		runID = d.GetWorkflowExecutionInfo().GetExecution().GetRunId()
	}
	req := resetRequest(tns, wid, runID, why, eventID, string(u.GetUID()), exclude)
	_, err := c.ResetWorkflowExecution(ctx, req)
	return err
}

// terminated publishes run.terminated (§11.6): Terminate runs no workflow code,
// so the interpreter cannot announce it itself. Same id scheme as the run's
// other events, so a retried action is the same event.
func (w *Watcher) terminated(ctx context.Context, c client.Client, wid, runID, actor, reason string) {
	if w.A.Events == nil {
		return
	}
	if runID == "" {
		d, err := c.DescribeWorkflowExecution(ctx, wid, "")
		if err != nil || d.GetWorkflowExecutionInfo() == nil {
			return
		}
		runID = d.GetWorkflowExecutionInfo().GetExecution().GetRunId()
	}
	data, _ := json.Marshal(map[string]any{"namespace": w.A.Namespace, "workflowId": wid, "runId": runID,
		"phase": NodeFailed, "terminatedBy": actor, "reason": reason})
	w.A.Events.Publish(ctx, events.Event{
		ID: EventID(runID, "", "terminated"), Type: events.TypeWorkflowRunTerminated,
		Subject: EventSubject(w.A.Namespace, wid, runID, ""), DataContentType: "application/json", Data: data,
		Engine: events.EngineTemporal, Correlation: wid,
	})
}
