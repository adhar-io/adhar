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
	"io"
	"log/slog"
	"strings"
	"testing"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	updatepb "go.temporal.io/api/update/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/grpc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"
)

// fakeTemporal is the interpreter's code client (`<ns>`). Only what a test sets
// up exists: any other call panics on the nil embedded interface, which is how
// a test notices a call it did not expect (the canvas client in a code-first
// test is a bare fakeTemporal for exactly that reason).
type fakeTemporal struct {
	client.Client
	status      enumspb.WorkflowExecutionStatus
	typ, queue  string
	runID       string
	describeErr error
	updates     []client.UpdateWorkflowOptions
	answer      any
	updateErr   error
	sendErr     error
	history     []*historypb.HistoryEvent
	svc         *fakeService
	started     []client.StartWorkflowOptions
}

func (f *fakeTemporal) DescribeWorkflowExecution(_ context.Context, wid, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
	if f.describeErr != nil {
		return nil, f.describeErr
	}
	return &workflowservice.DescribeWorkflowExecutionResponse{WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{
		Execution: &commonpb.WorkflowExecution{WorkflowId: wid, RunId: f.runID},
		Type:      &commonpb.WorkflowType{Name: f.typ}, TaskQueue: f.queue, Status: f.status,
	}}, nil
}

func (f *fakeTemporal) UpdateWorkflow(_ context.Context, o client.UpdateWorkflowOptions) (client.WorkflowUpdateHandle, error) {
	f.updates = append(f.updates, o)
	if f.sendErr != nil {
		return nil, f.sendErr
	}
	return &fakeHandle{val: f.answer, err: f.updateErr}, nil
}

func (f *fakeTemporal) GetWorkflowHistory(context.Context, string, string, bool, enumspb.HistoryEventFilterType) client.HistoryEventIterator {
	return &fakeIter{evs: f.history}
}

func (f *fakeTemporal) WorkflowService() workflowservice.WorkflowServiceClient { return f.svc }

func (f *fakeTemporal) ExecuteWorkflow(_ context.Context, o client.StartWorkflowOptions, _ any, _ ...any) (client.WorkflowRun, error) {
	f.started = append(f.started, o)
	return &fakeRun{id: o.ID, runID: "r-new"}, nil
}

func (f *fakeTemporal) GetWorkflow(_ context.Context, wid, runID string) client.WorkflowRun {
	return &fakeRun{id: wid, runID: runID}
}

type fakeRun struct {
	client.WorkflowRun
	id, runID string
}

func (r *fakeRun) GetID() string    { return r.id }
func (r *fakeRun) GetRunID() string { return r.runID }
func (r *fakeRun) Get(ctx context.Context, _ any) error {
	<-ctx.Done()
	return ctx.Err()
}

type fakeHandle struct {
	client.WorkflowUpdateHandle
	val any
	err error
}

func (h *fakeHandle) Get(_ context.Context, ptr any) error {
	if h.err != nil {
		return h.err
	}
	b, _ := json.Marshal(h.val)
	return json.Unmarshal(b, ptr)
}

type fakeIter struct {
	evs []*historypb.HistoryEvent
	i   int
}

func (it *fakeIter) HasNext() bool { return it.i < len(it.evs) }
func (it *fakeIter) Next() (*historypb.HistoryEvent, error) {
	it.i++
	return it.evs[it.i-1], nil
}

type fakeService struct {
	workflowservice.WorkflowServiceClient
	signals []*workflowservice.SignalWorkflowExecutionRequest
	cancels []*workflowservice.RequestCancelWorkflowExecutionRequest
}

func (s *fakeService) SignalWorkflowExecution(_ context.Context, in *workflowservice.SignalWorkflowExecutionRequest, _ ...grpc.CallOption) (*workflowservice.SignalWorkflowExecutionResponse, error) {
	s.signals = append(s.signals, in)
	return &workflowservice.SignalWorkflowExecutionResponse{}, nil
}

func (s *fakeService) RequestCancelWorkflowExecution(_ context.Context, in *workflowservice.RequestCancelWorkflowExecutionRequest, _ ...grpc.CallOption) (*workflowservice.RequestCancelWorkflowExecutionResponse, error) {
	s.cancels = append(s.cancels, in)
	return &workflowservice.RequestCancelWorkflowExecutionResponse{}, nil
}

// The template's DurableWorker (springboot-temporal-worker), as a team commits it.
const ordersWorker = `
apiVersion: platform.adhar.io/v1alpha1
kind: DurableWorker
metadata: {name: orders, namespace: shop-dev}
spec:
  parameters:
    application: orders
    taskQueue: orders
    workflowTypes:
      - name: OrderFulfilment
        input: {$ref: "#/schemas/OrderRequest"}
        signals:
          - name: cancelOrder
            schema: {type: object, properties: {reason: {type: string, maxLength: 500}}}
        updates:
          - name: approveOrder
            schema:
              type: object
              required: [actor, decision]
              properties:
                actor: {type: object, required: [username]}
                decision: {type: string, enum: [approve, reject]}
                comment: {type: string}
    schemas:
      OrderRequest:
        type: object
        required: [orderId, customerId, sku, quantity, amount]
        properties:
          orderId: {type: string}
          customerId: {type: string}
          sku: {type: string}
          quantity: {type: integer}
          amount: {type: number}
`

func obj(t *testing.T, y, uid string) *unstructured.Unstructured {
	t.Helper()
	var m map[string]any
	if err := yaml.Unmarshal([]byte(y), &m); err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{Object: m}
	u.SetUID(types.UID(uid))
	return u
}

func approvalObj(t *testing.T, node, decision, actor string, status string) *unstructured.Unstructured {
	y := `
apiVersion: workflows.adhar.io/v1alpha1
kind: DurableApproval
metadata: {name: ap1, namespace: shop-dev}
spec:
  actor: {username: "` + actor + `", groups: ["oidc:org-acme-admin", "system:authenticated"]}
  run: {scope: code, workflowId: orderfulfilment-1a2b3c4d}
  node: ` + node + `
  decision: ` + decision + `
  comment: looks fine
` + status
	return obj(t, y, "uid-ap1")
}

type watcherRig struct {
	w      *Watcher
	code   *fakeTemporal
	canvas *fakeTemporal
}

func rig(t *testing.T, objs ...runtime.Object) *watcherRig {
	t.Helper()
	code := &fakeTemporal{status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, typ: "OrderFulfilment", queue: "orders", runID: "r-1", svc: &fakeService{}}
	canvas := &fakeTemporal{} // any call on it panics: code-first requests never reach <ns>.adhar
	all := append([]runtime.Object{obj(t, ordersWorker, "uid-dw")}, objs...)
	a := &Activities{Namespace: "shop-dev", Dynamic: fakeDynamic(all...), Canvas: canvas, Code: code}
	return &watcherRig{w: &Watcher{A: a, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, code: code, canvas: canvas}
}

func (r *watcherRig) status(t *testing.T, gvr schemaGVR, name string) map[string]any {
	t.Helper()
	u, err := r.w.A.Dynamic.Resource(gvr).Namespace("shop-dev").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	st, _, _ := unstructured.NestedMap(u.Object, "status")
	return st
}

func (r *watcherRig) approve(t *testing.T, u *unstructured.Unstructured) map[string]any {
	t.Helper()
	r.w.handleApproval(context.Background(), u.DeepCopy())
	return r.status(t, GVRDurableApproval, u.GetName())
}

// T4 (§7.6): a DurableApproval of a code-first run becomes the Update its
// worker DECLARES, named by spec.node, with the admitted actor, the decision
// and the comment as its one argument; the Update id is the object's uid, the
// run is pinned to the one the server described, and nothing touches the
// interpreter's own namespace.
func TestCodeApprovalReachesTheDeclaredUpdateWithTheAdmittedActor(t *testing.T) {
	ap := approvalObj(t, "approveOrder", "approve", "oidc:bob@example.com", "")
	r := rig(t, ap)
	r.code.answer = "CHARGING"
	st := r.approve(t, ap)
	if len(r.code.updates) != 1 {
		t.Fatalf("%d updates sent; want exactly one", len(r.code.updates))
	}
	o := r.code.updates[0]
	if o.UpdateName != "approveOrder" || o.UpdateID != "uid-ap1" || o.WorkflowID != "orderfulfilment-1a2b3c4d" || o.RunID != "r-1" ||
		o.WaitForStage != client.WorkflowUpdateStageCompleted {
		t.Fatalf("update %+v; want approveOrder, id = the object's uid, run pinned to the described run, waited to completion", o)
	}
	want := CodeDecision{Actor: Actor{Username: "oidc:bob@example.com", Groups: []string{"oidc:org-acme-admin", "system:authenticated"}}, Decision: "approve", Comment: "looks fine"}
	got, ok := o.Args[0].(CodeDecision)
	if len(o.Args) != 1 || !ok || got.Actor.Username != want.Actor.Username || strings.Join(got.Actor.Groups, ",") != strings.Join(want.Actor.Groups, ",") ||
		got.Decision != want.Decision || got.Comment != want.Comment {
		t.Fatalf("update args %#v; want exactly %#v", o.Args, want)
	}
	if b, _ := json.Marshal(got); string(b) != `{"actor":{"username":"oidc:bob@example.com","groups":["oidc:org-acme-admin","system:authenticated"]},"decision":"approve","comment":"looks fine"}` {
		t.Fatalf("the argument's JSON is %s; the kit's ApprovalDecision reads {actor:{username,groups},decision,comment}", b)
	}
	if st["phase"] != PhaseAccepted || st["reason"] != ReasonRecorded || st["runId"] != "r-1" || st["temporalNamespace"] != "shop-dev" ||
		!strings.Contains(st["message"].(string), "CHARGING") || st["settledAt"] == nil {
		t.Fatalf("status %v; want Accepted/Recorded in shop-dev with the workflow's answer", st)
	}
}

// The workflow's own validator decides who may decide (here: not the person who
// started the order). Its refusal leaves nothing in history, and the reason
// reaches the object's status; an Update accepted and then failed is reported
// as such, not as a refusal.
func TestCodeApprovalRefusedByTheWorkflowCarriesItsReason(t *testing.T) {
	ap := approvalObj(t, "approveOrder", "approve", "oidc:alice@example.com", "")
	r := rig(t, ap)
	r.code.updateErr = temporal.NewApplicationError("the person who started this order (oidc:alice@example.com) cannot approve it", "java.lang.IllegalArgumentException")
	st := r.approve(t, ap)
	if st["phase"] != PhaseRefused || st["reason"] != ReasonRejectedByWorkflow ||
		!strings.Contains(st["message"].(string), "cannot approve it") || !strings.Contains(st["message"].(string), "nothing was recorded") {
		t.Fatalf("status %v; want Refused/RejectedByWorkflow with the validator's reason", st)
	}

	ap2 := approvalObj(t, "approveOrder", "approve", "oidc:bob@example.com", "")
	r2 := rig(t, ap2)
	r2.code.updateErr = temporal.NewApplicationError("handler blew up", "java.lang.IllegalStateException")
	r2.code.history = []*historypb.HistoryEvent{{
		EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionUpdateAcceptedEventAttributes{WorkflowExecutionUpdateAcceptedEventAttributes: &historypb.WorkflowExecutionUpdateAcceptedEventAttributes{
			ProtocolInstanceId: "uid-ap1", AcceptedRequest: &updatepb.Request{Meta: &updatepb.Meta{UpdateId: "uid-ap1"}},
		}},
	}}
	st = r2.approve(t, ap2)
	if st["phase"] != PhaseRefused || st["reason"] != ReasonUpdateFailed || !strings.Contains(st["message"].(string), "handler blew up") {
		t.Fatalf("status %v; an Update accepted into history and then failed must read UpdateFailed", st)
	}
}

// Only what the run's type declares is ever sent: an undeclared update, a type
// no DurableWorker declares, or a run that has closed is refused by the
// platform WITHOUT a call to the workflow. The type is the server's, never the
// request's.
func TestCodeApprovalOfAnUndeclaredUpdateIsNeverSent(t *testing.T) {
	for name, c := range map[string]struct {
		node   string
		mutate func(*fakeTemporal)
		reason string
	}{
		"undeclared update":       {node: "approveRefund", reason: ReasonNotDeclared},
		"undeclared type":         {node: "approveOrder", mutate: func(f *fakeTemporal) { f.typ = "Payroll" }, reason: ReasonNotDeclared},
		"another task queue":      {node: "approveOrder", mutate: func(f *fakeTemporal) { f.queue = "payroll" }, reason: ReasonNotDeclared},
		"closed run":              {node: "approveOrder", mutate: func(f *fakeTemporal) { f.status = enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED }, reason: ReasonRunNotRunning},
		"no such run":             {node: "approveOrder", mutate: func(f *fakeTemporal) { f.describeErr = serviceerror.NewNotFound("workflow not found") }, reason: ReasonNotFound},
		"a signal, not an update": {node: "cancelOrder", reason: ReasonNotDeclared},
	} {
		t.Run(name, func(t *testing.T) {
			ap := approvalObj(t, c.node, "approve", "oidc:bob@example.com", "")
			r := rig(t, ap)
			if c.mutate != nil {
				c.mutate(r.code)
			}
			st := r.approve(t, ap)
			if len(r.code.updates) != 0 {
				t.Fatalf("an update was sent: %+v", r.code.updates)
			}
			if st["phase"] != PhaseRefused || st["reason"] != c.reason {
				t.Fatalf("status %v; want Refused/%s", st, c.reason)
			}
		})
	}
}

// Idempotency: an outage leaves the object Pending for the next resync, which
// re-sends the SAME Update id (the server answers a redelivery from the first
// outcome); a settled object is never delivered again, whatever its spec says.
func TestCodeApprovalRedeliveryIsHarmless(t *testing.T) {
	ap := approvalObj(t, "approveOrder", "approve", "oidc:bob@example.com", "")
	r := rig(t, ap)
	r.code.sendErr = serviceerror.NewUnavailable("frontend restarting")
	if st := r.approve(t, ap); st["phase"] != nil {
		t.Fatalf("an outage settled the approval: %v", st)
	}
	r.code.sendErr = nil
	r.code.answer = "CHARGING"
	if st := r.approve(t, ap); st["phase"] != PhaseAccepted {
		t.Fatalf("the retry did not settle it: %v", st)
	}
	if len(r.code.updates) != 2 || r.code.updates[0].UpdateID != r.code.updates[1].UpdateID {
		t.Fatalf("a redelivery must carry the same Update id: %+v", r.code.updates)
	}
	settled := approvalObj(t, "approveOrder", "approve", "oidc:bob@example.com", "status: {phase: Accepted}")
	r.w.handleApproval(context.Background(), settled)
	if len(r.code.updates) != 2 {
		t.Fatal("a settled approval was delivered again")
	}
}

func actionObj(t *testing.T, name, uid, body string) *unstructured.Unstructured {
	return obj(t, `
apiVersion: workflows.adhar.io/v1alpha1
kind: DurableRunAction
metadata: {name: `+name+`, namespace: shop-dev}
spec:
  actor: {username: "oidc:carol@example.com", groups: ["oidc:ws-team-acme.shop"]}
  run: {scope: code, workflowId: orderfulfilment-1a2b3c4d}
`+body, uid)
}

// §7.6: a code-first signal must be one the run's type declares, with a payload
// that fits the declared schema; it is sent with the object's uid as the
// request id and names the person in the signal's identity.
func TestCodeSignalsAreCheckedAgainstTheCatalogue(t *testing.T) {
	undeclared := actionObj(t, "x1", "uid-x1", "  action: signal\n  signal: {name: launchMissiles}\n")
	bad := actionObj(t, "x2", "uid-x2", "  action: signal\n  signal: {name: cancelOrder, payload: {reason: 7}}\n")
	good := actionObj(t, "x3", "uid-x3", "  action: signal\n  signal: {name: cancelOrder, payload: {reason: changed my mind}}\n  reason: customer called\n")
	r := rig(t, undeclared, bad, good)
	for _, u := range []*unstructured.Unstructured{undeclared, bad, good} {
		r.w.handleAction(context.Background(), u.DeepCopy())
	}
	if st := r.status(t, GVRDurableRunAction, "x1"); st["phase"] != PhaseRefused || st["reason"] != ReasonNotDeclared {
		t.Fatalf("an undeclared signal: %v", st)
	}
	if st := r.status(t, GVRDurableRunAction, "x2"); st["phase"] != PhaseRefused || st["reason"] != ReasonInvalidRequest {
		t.Fatalf("a payload that does not fit the schema: %v", st)
	}
	if st := r.status(t, GVRDurableRunAction, "x3"); st["phase"] != PhaseAccepted {
		t.Fatalf("a valid signal: %v", st)
	}
	if len(r.code.svc.signals) != 1 {
		t.Fatalf("%d signals sent; only the valid one may be", len(r.code.svc.signals))
	}
	s := r.code.svc.signals[0]
	var payload map[string]any
	if err := converter.GetDefaultDataConverter().FromPayloads(s.Input, &payload); err != nil {
		t.Fatal(err)
	}
	if s.SignalName != "cancelOrder" || s.RequestId != "uid-x3" || s.Namespace != "shop-dev" || s.WorkflowExecution.RunId != "r-1" ||
		payload["reason"] != "changed my mind" || len(payload) != 1 || !strings.Contains(s.Identity, "oidc:carol@example.com") {
		t.Fatalf("signal %+v payload %v; want cancelOrder to r-1 in shop-dev, request id = the uid, the payload as written, the person in the identity", s, payload)
	}
}

// Cancel carries the object's uid as the request id (a redelivery is
// deduplicated) and the person and reason as Temporal's cancel reason.
func TestCancelCarriesTheRequestUID(t *testing.T) {
	cancel := actionObj(t, "c1", "uid-c1", "  action: cancel\n  reason: out of stock\n")
	r := rig(t, cancel)
	r.w.handleAction(context.Background(), cancel.DeepCopy())
	if len(r.code.svc.cancels) != 1 {
		t.Fatalf("%d cancellations requested", len(r.code.svc.cancels))
	}
	c := r.code.svc.cancels[0]
	if c.RequestId != "uid-c1" || c.Namespace != "shop-dev" || c.WorkflowExecution.WorkflowId != "orderfulfilment-1a2b3c4d" ||
		!strings.Contains(c.Reason, "oidc:carol@example.com") || !strings.Contains(c.Reason, "out of stock") {
		t.Fatalf("cancel request %+v", c)
	}
	if st := r.status(t, GVRDurableRunAction, "c1"); st["phase"] != PhaseAccepted {
		t.Fatalf("status %v", st)
	}
}

// §6.6: a code-first DurableRun's input is validated against the schema its
// DurableWorker declares (with `$ref: "#/schemas/…"`), before anything starts.
func TestCodeRunInputIsValidatedAgainstTheDeclaredSchema(t *testing.T) {
	mk := func(name, input string) *unstructured.Unstructured {
		return obj(t, `
apiVersion: workflows.adhar.io/v1alpha1
kind: DurableRun
metadata: {name: `+name+`, namespace: shop-dev}
spec:
  actor: {username: "oidc:alice@example.com"}
  workflow: {type: OrderFulfilment, taskQueue: orders}
  input: `+input+`
`, "uid-"+name)
	}
	bad := mk("bad", "{orderId: o-1, customerId: c-1, sku: S-1, quantity: 1}")
	good := mk("good", "{orderId: o-1, customerId: c-1, sku: S-1, quantity: 2, amount: 1500}")
	r := rig(t, bad, good)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.w.waiting = map[string]bool{}
	r.w.handleRun(ctx, ctx, bad.DeepCopy())
	if st := r.status(t, GVRDurableRun, "bad"); st["phase"] != PhaseRefused || st["reason"] != ReasonInvalidRequest || !strings.Contains(st["message"].(string), "amount") {
		t.Fatalf("an input without a required property: %v", st)
	}
	r.w.handleRun(ctx, ctx, good.DeepCopy())
	if len(r.code.started) != 1 || r.code.started[0].TaskQueue != "orders" {
		t.Fatalf("a valid input did not start the run once on the declared queue: %+v", r.code.started)
	}
	if st := r.status(t, GVRDurableRun, "good"); st["phase"] != PhaseAccepted {
		t.Fatalf("status %v", st)
	}
}

var _ = errors.New
