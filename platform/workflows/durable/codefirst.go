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
	"sort"
	"strings"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Code-first requests (§6.5, §7.6, T4). A DurableApproval or a DurableRunAction
// `signal` whose spec.run.scope is `code` acts on a run in the team's own
// Temporal namespace `<ns>` — never `<ns>.adhar` — with the namespace
// interpreter's client, and only through what the run's worker DECLARES in its
// DurableWorker catalogue: an approval becomes the Update named by spec.node,
// with {actor, decision, comment} as its one argument; a signal must be a
// declared signal whose payload fits its schema. The run's type and task queue
// are read from the server (DescribeWorkflowExecution), never from the request,
// so a request cannot steer a decision into an Update another type declares.
//
// Who may decide is the workflow's own business (its Update validator): the
// platform hands it the ADMITTED actor (P5: spec.actor == request.userInfo at
// creation; spec immutable) and attests the run's creator in AdharSubmitter.

// Refusal reasons a code-first request can settle with (status.reason).
const (
	ReasonNotDeclared        = "NotDeclared"        // the catalogue declares no such type, update or signal
	ReasonInvalidRequest     = "InvalidRequest"     // the argument or payload does not fit the declared schema
	ReasonRunNotRunning      = "RunNotRunning"      // the run has closed: nothing in it can be decided any more
	ReasonNotFound           = "NotFound"           // no such run in this namespace
	ReasonRejectedByWorkflow = "RejectedByWorkflow" // the Update's validator refused it: NOTHING was recorded
	ReasonUpdateFailed       = "UpdateFailed"       // the Update was accepted (it is in history) and its handler failed
	ReasonRecorded           = "Recorded"
)

// refusal is a final answer to a request (status Refused, with this reason),
// as opposed to a transient error the next resync retries.
type refusal struct{ reason, msg string }

func (r *refusal) Error() string { return r.msg }

func refused(reason, f string, a ...any) error {
	return &refusal{reason: reason, msg: fmt.Sprintf(f, a...)}
}

// retryLater wraps an error reading what a request depends on (the catalogue,
// the run's description): the request stays Pending and the next resync tries
// again, instead of settling on an outage.
type retryLater struct{ error }

func (r retryLater) Unwrap() error { return r.error }

// catalogMethod is a declared signal or update.
type catalogMethod struct {
	Name   string
	Schema map[string]any
}

// catalogType is one workflow type a DurableWorker in the namespace declares
// (D-32), with the worker's named schemas for `$ref: "#/schemas/<name>"`.
type catalogType struct {
	Worker  string
	Name    string
	Queue   string
	Input   map[string]any
	Signals []catalogMethod
	Updates []catalogMethod
	schemas map[string]any
}

func (c *catalogType) find(list []catalogMethod, name string) *catalogMethod {
	for i := range list {
		if list[i].Name == name {
			return &list[i]
		}
	}
	return nil
}

func names(list []catalogMethod) string {
	if len(list) == 0 {
		return "none"
	}
	out := make([]string, len(list))
	for i, m := range list {
		out[i] = m.Name
	}
	return strings.Join(out, ", ")
}

// resolve follows a top-level `$ref: "#/schemas/<name>"` into the worker's
// schemas; any other reference is left as is (checkSchema then ignores it).
func (c *catalogType) resolve(schema map[string]any) map[string]any {
	for i := 0; i < 8; i++ {
		ref, ok := schema["$ref"].(string)
		if !ok || !strings.HasPrefix(ref, "#/schemas/") {
			return schema
		}
		next, ok := c.schemas[strings.TrimPrefix(ref, "#/schemas/")].(map[string]any)
		if !ok {
			return schema
		}
		schema = next
	}
	return schema
}

// catalog finds the declaration of a workflow type in this namespace: a
// DurableWorker whose catalogue lists it, on the task queue tq when one is
// named (the worker's taskQueue, defaulting to its application). Workers are
// read in name order, so the answer never depends on list order.
func (w *Watcher) catalog(ctx context.Context, typ, tq string) (*catalogType, error) {
	list, err := w.A.Dynamic.Resource(GVRDurableWorker).Namespace(w.A.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	items := list.Items
	sort.Slice(items, func(i, j int) bool { return items[i].GetName() < items[j].GetName() })
	for _, dw := range items {
		p, _, _ := unstructured.NestedMap(dw.Object, "spec", "parameters")
		queue, _ := p["taskQueue"].(string)
		if queue == "" {
			queue, _ = p["application"].(string)
		}
		if tq != "" && tq != queue {
			continue
		}
		schemas, _ := p["schemas"].(map[string]any)
		types, _ := p["workflowTypes"].([]any)
		for _, t := range types {
			m, ok := t.(map[string]any)
			if !ok || m["name"] != typ {
				continue
			}
			c := &catalogType{Worker: dw.GetName(), Name: typ, Queue: queue, schemas: schemas}
			c.Input, _ = m["input"].(map[string]any)
			c.Signals = methods(m["signals"])
			c.Updates = methods(m["updates"])
			return c, nil
		}
	}
	return nil, nil
}

func methods(v any) []catalogMethod {
	list, _ := v.([]any)
	var out []catalogMethod
	for _, x := range list {
		m, ok := x.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		if name == "" {
			continue
		}
		schema, _ := m["schema"].(map[string]any)
		out = append(out, catalogMethod{Name: name, Schema: schema})
	}
	return out
}

// jsonValue is v as JSON decodes it (numbers float64, objects map[string]any),
// the shape checkSchema and the size caps reason about.
func jsonValue(v any) (any, int) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, 0
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out, len(b)
}

func jsonObject(v any) (map[string]any, int) {
	j, n := jsonValue(v)
	m, _ := j.(map[string]any)
	return m, n
}

// codeRun is a code-first run as the server describes it.
type codeRun struct {
	runID   string
	catalog *catalogType
}

// describeCodeRun reads the run from Temporal with the interpreter's code
// client (so only runs in THIS namespace exist for it), requires it to be
// running, and finds its type's declaration.
func (w *Watcher) describeCodeRun(ctx context.Context, wid, runID string) (*codeRun, error) {
	d, err := w.A.Code.DescribeWorkflowExecution(ctx, wid, runID)
	if err != nil {
		var nf *serviceerror.NotFound
		if errors.As(err, &nf) {
			return nil, refused(ReasonNotFound, "there is no run %s in Temporal namespace %s", wid, w.A.Namespace)
		}
		return nil, err
	}
	info := d.GetWorkflowExecutionInfo()
	if st := info.GetStatus(); st != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING {
		return nil, refused(ReasonRunNotRunning, "run %s is %s; nothing in it can be decided or signalled any more",
			wid, strings.ToLower(strings.TrimPrefix(st.String(), "WorkflowExecutionStatus")))
	}
	typ := info.GetType().GetName()
	cat, err := w.catalog(ctx, typ, info.GetTaskQueue())
	if err != nil {
		return nil, err
	}
	if cat == nil {
		return nil, refused(ReasonNotDeclared, "no DurableWorker in %s declares workflow type %q on task queue %q, so the platform delivers nothing to run %s",
			w.A.Namespace, typ, info.GetTaskQueue(), wid)
	}
	return &codeRun{runID: info.GetExecution().GetRunId(), catalog: cat}, nil
}

// requestActor is spec.actor of an admitted request — the ONLY source of the
// person a code-first Update is told about.
func requestActor(u *unstructured.Unstructured) Actor {
	var a Actor
	a.Username, _, _ = unstructured.NestedString(u.Object, "spec", "actor", "username")
	a.Groups, _, _ = unstructured.NestedStringSlice(u.Object, "spec", "actor", "groups")
	return a
}

// handleCodeApproval carries a DurableApproval of a code-first run to the
// Update its worker declares under spec.node, with the object's uid as the
// Update id: a redelivery (a crash before the status write, a resync) is
// answered by the server from the first outcome, never applied twice.
func (w *Watcher) handleCodeApproval(ctx context.Context, u *unstructured.Unstructured) {
	gvr := GVRDurableApproval
	uid := string(u.GetUID())
	wid, _, _ := unstructured.NestedString(u.Object, "spec", "run", "workflowId")
	runID, _, _ := unstructured.NestedString(u.Object, "spec", "run", "runId")
	node, _, _ := unstructured.NestedString(u.Object, "spec", "node")
	decision, _, _ := unstructured.NestedString(u.Object, "spec", "decision")
	comment, _, _ := unstructured.NestedString(u.Object, "spec", "comment")
	actor := requestActor(u)
	if actor.Username == "" {
		w.refuse(ctx, gvr, u, ReasonInvalidRequest, "the approval names no actor")
		return
	}
	if decision != "approve" && decision != "reject" {
		w.refuse(ctx, gvr, u, ReasonInvalidRequest, fmt.Sprintf("decision %q is neither approve nor reject", decision))
		return
	}
	run, err := w.describeCodeRun(ctx, wid, runID)
	if w.settleOrRetry(ctx, gvr, u, err) {
		return
	}
	upd := run.catalog.find(run.catalog.Updates, node)
	if upd == nil {
		w.refuse(ctx, gvr, u, ReasonNotDeclared, fmt.Sprintf("workflow type %q (DurableWorker %s) declares no update %q; its updates: %s",
			run.catalog.Name, run.catalog.Worker, node, names(run.catalog.Updates)))
		return
	}
	arg := CodeDecision{Actor: actor, Decision: decision, Comment: comment}
	if m, _ := jsonObject(arg); upd.Schema != nil {
		if err := checkSchema(run.catalog.resolve(upd.Schema), m); err != nil {
			w.refuse(ctx, gvr, u, ReasonInvalidRequest, fmt.Sprintf("update %q of %q declares a schema the platform's {actor, decision, comment} does not fit: %v", node, run.catalog.Name, err))
			return
		}
	}
	h, err := w.A.Code.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		UpdateID: uid, WorkflowID: wid, RunID: run.runID, UpdateName: node,
		Args:         []any{arg},
		WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	var answer any
	if err == nil {
		err = h.Get(ctx, &answer)
	}
	if w.transient(err) {
		requestErrors.WithLabelValues(gvr.Resource).Inc()
		return
	}
	if err != nil {
		// The Update came back with a failure. Either its validator refused it —
		// then NOTHING is in the run's history — or the workflow accepted it and
		// its handler failed. Only the history can tell them apart.
		accepted, herr := w.updateAccepted(ctx, wid, run.runID, uid)
		if herr != nil {
			requestErrors.WithLabelValues(gvr.Resource).Inc()
			w.Log.Error("reading a run's history after a failed update", "approval", u.GetName(), "err", herr)
			return // retried; the Update id makes the redelivery harmless
		}
		if accepted {
			w.refuse(ctx, gvr, u, ReasonUpdateFailed, fmt.Sprintf("the workflow accepted the %s and its %s handler failed: %s", decision, node, cause(err)))
		} else {
			w.refuse(ctx, gvr, u, ReasonRejectedByWorkflow, fmt.Sprintf("the workflow refused the %s (nothing was recorded): %s", decision, cause(err)))
		}
		return
	}
	requestsTotal.WithLabelValues(gvr.Resource, "accepted").Inc()
	b, _ := json.Marshal(answer)
	w.setStatus(ctx, gvr, u, map[string]any{
		"phase": PhaseAccepted, "workflowId": wid, "runId": run.runID, "temporalNamespace": w.A.Namespace,
		"reason":  ReasonRecorded,
		"message": truncateTail(fmt.Sprintf("%s by %s delivered as update %s; the workflow answered %s", decision, actor.Username, node, b), 2048),
	})
}

// settleOrRetry settles a request on a refusal, counts any other error for the
// next resync, and reports whether the caller must stop.
func (w *Watcher) settleOrRetry(ctx context.Context, gvr schema.GroupVersionResource, u *unstructured.Unstructured, err error) bool {
	if err == nil {
		return false
	}
	var rf *refusal
	if errors.As(err, &rf) {
		w.refuse(ctx, gvr, u, rf.reason, rf.msg)
		return true
	}
	requestErrors.WithLabelValues(gvr.Resource).Inc()
	w.Log.Error("carrying out a request", "kind", gvr.Resource, "name", u.GetName(), "err", err)
	return true
}

// updateAccepted reports whether the run's history records an accepted Update
// with this id (a validator's refusal never reaches history).
func (w *Watcher) updateAccepted(ctx context.Context, wid, runID, updateID string) (bool, error) {
	it := w.A.Code.GetWorkflowHistory(ctx, wid, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for it.HasNext() {
		ev, err := it.Next()
		if err != nil {
			return false, err
		}
		if a := ev.GetWorkflowExecutionUpdateAcceptedEventAttributes(); a != nil &&
			(a.GetProtocolInstanceId() == updateID || a.GetAcceptedRequest().GetMeta().GetUpdateId() == updateID) {
			return true, nil
		}
	}
	return false, nil
}

// codeSignal delivers a DurableRunAction `signal` to a code-first run: the
// signal must be declared for the run's type and its payload must fit the
// declared schema, and the object's uid is the request id (a redelivery is
// deduplicated by the server). The person is recorded as the signal's identity
// in the run's history; the payload is the team's, untouched.
func (w *Watcher) codeSignal(ctx context.Context, u *unstructured.Unstructured, wid, runID, name string, payload map[string]any, why string) error {
	run, err := w.describeCodeRun(ctx, wid, runID)
	if err != nil {
		var rf *refusal
		if !errors.As(err, &rf) {
			return retryLater{err}
		}
		return err
	}
	decl := run.catalog.find(run.catalog.Signals, name)
	if decl == nil {
		return refused(ReasonNotDeclared, "workflow type %q (DurableWorker %s) declares no signal %q; its signals: %s",
			run.catalog.Name, run.catalog.Worker, name, names(run.catalog.Signals))
	}
	p, size := jsonObject(payload)
	if size > MaxSignalPayloadBytes {
		return refused(ReasonInvalidRequest, "the payload is %d bytes; the cap is %d", size, MaxSignalPayloadBytes)
	}
	if decl.Schema != nil {
		if err := checkSchema(run.catalog.resolve(decl.Schema), p); err != nil {
			return refused(ReasonInvalidRequest, "signal %q: %v", name, err)
		}
	}
	var input *commonpb.Payloads
	if p != nil {
		if input, err = converter.GetDefaultDataConverter().ToPayloads(p); err != nil {
			return refused(ReasonInvalidRequest, "signal %q: the payload does not encode: %v", name, err)
		}
	}
	_, err = w.A.Code.WorkflowService().SignalWorkflowExecution(ctx, &workflowservice.SignalWorkflowExecutionRequest{
		Namespace:         w.A.Namespace,
		WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: wid, RunId: run.runID},
		SignalName:        name,
		Input:             input,
		Identity:          requestIdentity(w.A.Namespace, why),
		RequestId:         string(u.GetUID()),
	})
	return err
}

// requestIdentity is the identity a request's Temporal call carries: the
// namespace's interpreter (the caller Temporal authenticated) and the request
// it carries out, so the run's history names the person too.
func requestIdentity(ns, why string) string {
	return truncateHead("adhar-interpreter/"+ns+": "+why, 512)
}

func truncateHead(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// cancelRun requests a run's cancellation with the object's uid as the request
// id (a redelivery is deduplicated) and the request as the reason.
func cancelRun(ctx context.Context, c client.Client, tns, wid, runID, uid, why string) error {
	_, err := c.WorkflowService().RequestCancelWorkflowExecution(ctx, &workflowservice.RequestCancelWorkflowExecutionRequest{
		Namespace:         tns,
		WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: wid, RunId: runID},
		Identity:          requestIdentity(tns, why),
		RequestId:         uid,
		Reason:            truncateHead(why, 2048),
	})
	return err
}
