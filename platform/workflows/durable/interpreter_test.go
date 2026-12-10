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
	"github.com/prometheus/client_golang/prometheus/testutil"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"sigs.k8s.io/yaml"
)

// doc parses a YAML spec into a Spec (and fails the test on a validation error).
func doc(t *testing.T, y string) *Spec {
	t.Helper()
	var m map[string]any
	if err := yaml.Unmarshal([]byte(y), &m); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	s, raw, err := ParseSpec(b)
	if err != nil {
		t.Fatal(err)
	}
	if v := Validate(s, raw); !v.OK() {
		t.Fatalf("fixture is invalid: %s", v.Error())
	}
	return s
}

func newEnv(t *testing.T) *testsuite.TestWorkflowEnvironment {
	t.Helper()
	var s testsuite.WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	RegisterWorkflow(env)
	a := &Activities{}
	env.RegisterActivityWithOptions(a.Start, activity.RegisterOptions{Name: ActivityStart})
	env.RegisterActivityWithOptions(a.ReadApproval, activity.RegisterOptions{Name: ActivityReadApproval})
	env.RegisterActivityWithOptions(a.VerifyParent, activity.RegisterOptions{Name: ActivityVerifyParent})
	env.RegisterActivityWithOptions(a.Job, activity.RegisterOptions{Name: ActivityJob})
	env.RegisterActivityWithOptions(a.CodeWorkflow, activity.RegisterOptions{Name: ActivityCodeWorkflow})
	return env
}

func started(env *testsuite.TestWorkflowEnvironment, s *Spec, submitter string) {
	env.OnActivity(ActivityStart, mock.Anything, mock.Anything).Return(&StartResult{
		Snapshot: &Snapshot{Name: "wf", SpecHash: "sha256:x", Spec: s}, Parameters: map[string]string{},
		Provenance: ProvenanceUser, Submitter: submitter, Groups: []string{"oidc:ws-team-acme.shop"}, RuleSet: RuleSet,
	}, nil)
}

const approvalDoc = `
contract: 1
entrypoint: main
templates:
  - name: main
    dag:
      tasks:
        - name: approve
          templateRef: {name: adhar-steps, template: approval, clusterScope: true}
          arguments:
            parameters:
              - {name: approvers, value: "org-acme-admin"}
              - {name: forbidSelfApproval, value: "true"}
              - {name: timeout, value: 1h}
`

type updateResult struct {
	accepted, rejected bool
	err                error
}

func (u *updateResult) callbacks() *testsuite.TestUpdateCallback {
	return &testsuite.TestUpdateCallback{
		OnAccept:   func() { u.accepted = true },
		OnReject:   func(err error) { u.rejected, u.err = true, err },
		OnComplete: func(_ any, err error) { u.err = err },
	}
}

// decideWith runs an approval run and sends one adhar.decide whose object (as
// the read-approval activity returns it) is ap.
func decideWith(t *testing.T, ap Approval, submitter string) (*updateResult, error) {
	env := newEnv(t)
	started(env, doc(t, approvalDoc), submitter)
	ap.WorkflowID = "default-test-workflow-id"
	env.OnActivity(ActivityReadApproval, mock.Anything, mock.Anything).Return(&ap, nil)
	res := &updateResult{}
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflow(UpdateDecide, ap.UID, res.callbacks(), DecideArgs{ApprovalName: ap.Name, ApprovalUID: ap.UID})
	}, time.Minute)
	env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r", UID: "u"}})
	return res, env.GetWorkflowError()
}

// INV-T5: an approver must be in a group the FROZEN run names.
func TestApprovalFromAnUnlistedGroupIsRefused(t *testing.T) {
	res, wfErr := decideWith(t, Approval{Name: "a1", UID: "uid-1", Node: "approve", Decision: "approve",
		Actor: Actor{Username: "mallory", Groups: []string{"oidc:ws-team-acme.shop"}}}, "alice")
	if res.err == nil || !strings.Contains(res.err.Error(), "none of this approval's approver groups") {
		t.Fatalf("an approval from a group the run does not name was not refused: %+v", res)
	}
	if wfErr == nil {
		t.Fatal("the run should end rejected-by-timeout, since no valid decision arrived")
	}
}

func TestSelfApprovalIsRefused(t *testing.T) {
	res, _ := decideWith(t, Approval{Name: "a1", UID: "uid-1", Node: "approve", Decision: "approve",
		Actor: Actor{Username: "alice", Groups: []string{"oidc:org-acme-admin"}}}, "alice")
	if res.err == nil || !strings.Contains(res.err.Error(), "forbidSelfApproval") {
		t.Fatalf("the submitter approved their own run: %+v", res)
	}
}

func TestAnApproverInTheFrozenGroupsIsAccepted(t *testing.T) {
	res, wfErr := decideWith(t, Approval{Name: "a1", UID: "uid-1", Node: "approve", Decision: "approve",
		Actor: Actor{Username: "bob", Groups: []string{"/org-acme-admin"}}}, "alice")
	if res.err != nil || !res.accepted {
		t.Fatalf("a valid approver was refused: %+v", res)
	}
	if wfErr != nil {
		t.Fatalf("the run failed after a valid approval: %v", wfErr)
	}
}

// The approvers are read from the run's snapshot, never from the current
// object: the read-approval activity returns only the DECISION object, and a
// group added to the definition after the start is not consulted (the Start
// activity runs exactly once).
func TestApproversAreReadFromTheFrozenRun(t *testing.T) {
	env := newEnv(t)
	s := doc(t, approvalDoc)
	starts := 0
	env.OnActivity(ActivityStart, mock.Anything, mock.Anything).Return(func(ctx context.Context, in RunInput) (*StartResult, error) {
		starts++
		return &StartResult{Snapshot: &Snapshot{Name: "wf", Spec: s}, Parameters: map[string]string{}, Submitter: "alice", RuleSet: RuleSet}, nil
	})
	ap := Approval{Name: "a1", UID: "uid-1", Node: "approve", Decision: "approve", WorkflowID: "default-test-workflow-id",
		Actor: Actor{Username: "bob", Groups: []string{"oidc:ws-team-acme.shop"}}}
	env.OnActivity(ActivityReadApproval, mock.Anything, mock.Anything).Return(&ap, nil)
	res := &updateResult{}
	env.RegisterDelayedCallback(func() {
		// Mid-run, someone adds the team to the definition's approvers.
		s.Templates[0].DAG.Tasks[0].Arguments.Parameters[0].Value = ptrTo("org-acme-admin,ws-team-acme.shop")
		env.UpdateWorkflow(UpdateDecide, ap.UID, res.callbacks(), DecideArgs{ApprovalName: ap.Name, ApprovalUID: ap.UID})
	}, time.Minute)
	env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r", UID: "u"}})
	if starts != 1 {
		t.Fatalf("the start activity ran %d times; the snapshot must be read once and frozen", starts)
	}
	if res.err == nil {
		t.Fatal("an approver added after the start approved the run")
	}
}

func ptrTo(s string) *string { return &s }

// D-18: the Update id is the object's uid, and a uid already seen is refused by
// the validator (it writes nothing to history).
func TestReplayedApprovalIsRefused(t *testing.T) {
	env := newEnv(t)
	started(env, doc(t, approvalDoc), "alice")
	ap := Approval{Name: "a1", UID: "uid-1", Node: "approve", Decision: "reject", WorkflowID: "default-test-workflow-id",
		Actor: Actor{Username: "mallory", Groups: []string{"oidc:nobody"}}}
	env.OnActivity(ActivityReadApproval, mock.Anything, mock.Anything).Return(&ap, nil)
	first, second := &updateResult{}, &updateResult{}
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflow(UpdateDecide, "u1", first.callbacks(), DecideArgs{ApprovalName: "a1", ApprovalUID: "uid-1"})
	}, time.Minute)
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflow(UpdateDecide, "u2", second.callbacks(), DecideArgs{ApprovalName: "a1", ApprovalUID: "uid-1"})
	}, 2*time.Minute)
	env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r", UID: "u"}})
	if !second.rejected || second.err == nil || !strings.Contains(second.err.Error(), "already decided") {
		t.Fatalf("the same approval object was judged twice: %+v", second)
	}
}

// INV-T4/T-6: a run claiming a parent the server does not attest is refused,
// and a schedule start is refused until schedules are verified (T5).
func TestParentProvenanceIsVerified(t *testing.T) {
	env := newEnv(t)
	env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerParent,
		Parent: &ParentInput{WorkflowID: "forged-parent", Snapshot: &Snapshot{Spec: doc(t, approvalDoc)}, Submitter: "admin"}})
	err := env.GetWorkflowError()
	var ae *temporal.ApplicationError
	if !errors.As(err, &ae) || ae.Type() != ErrProvenanceUnverified {
		t.Fatalf("a child naming a parent the server does not attest started: %v", err)
	}
}

func TestScheduleProvenanceIsVerified(t *testing.T) {
	ctx := context.Background()
	spec := jsonRoundTrip(map[string]any{"contract": 1, "entrypoint": "main",
		"arguments": map[string]any{"parameters": []any{map[string]any{"name": "env", "value": "dev"}}},
		"schedules": []any{map[string]any{"name": "nightly", "cron": []any{"0 2 * * *"}, "parameters": map[string]any{"env": "prod"}}},
		"templates": []any{map[string]any{"name": "main", "suspend": map[string]any{"duration": "1s"}}}})
	id := ScheduleID("wf", "nightly")
	in := RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerSchedule, ScheduleID: id,
		Parameters: map[string]string{"env": "forged"}}
	genuine := DesiredSchedule{ID: id, Definition: "wf", Decl: ScheduleDecl{Name: "nightly"}}
	opts, _ := genuine.Options()
	start := func(api *fakeSchedules, s map[string]any, in RunInput) (*StartResult, error) {
		a := &Activities{Namespace: "shop-dev", Dynamic: fakeDynamic(durableWorkflow("wf", s)), Schedules: api}
		return a.Start(ctx, in)
	}
	refused := func(what string, err error) {
		t.Helper()
		var ae *temporal.ApplicationError
		if !errors.As(err, &ae) || ae.Type() != ErrProvenanceUnverified {
			t.Errorf("%s: not refused ProvenanceUnverified: %v", what, err)
		}
	}

	// A start that names a schedule nobody created (TemporalScheduledById is
	// client-settable, F-11) is refused.
	_, err := start(newFakeSchedules(), spec, in)
	refused("no such schedule", err)

	// A schedule that starts another definition, or as another schedule.
	other := DesiredSchedule{ID: id, Definition: "other", Decl: ScheduleDecl{Name: "nightly"}}
	oo, _ := other.Options()
	_, err = start(newFakeSchedules(oo), spec, in)
	refused("a schedule starting another definition", err)

	// The genuine schedule: provenance schedule, parameters from the CURRENT
	// declaration, never from the firing's input.
	res, err := start(newFakeSchedules(opts), spec, in)
	if err != nil {
		t.Fatalf("the genuine schedule was refused: %v", err)
	}
	if res.Provenance != ProvenanceSchedule || res.Submitter != "schedule:"+id || res.Parameters["env"] != "prod" {
		t.Errorf("start result %+v", res)
	}

	// The definition no longer declares it: refused, and counted for
	// DurableScheduleDefinitionChanged.
	before := testutil.ToFloat64(scheduleStartsRefused.WithLabelValues("shop-dev", id, ErrProvenanceUnverified))
	undeclared := jsonRoundTrip(spec)
	delete(undeclared, "schedules")
	_, err = start(newFakeSchedules(opts), undeclared, in)
	refused("a schedule the definition no longer declares", err)
	if after := testutil.ToFloat64(scheduleStartsRefused.WithLabelValues("shop-dev", id, ErrProvenanceUnverified)); after != before+1 {
		t.Errorf("refusal not counted: %v → %v", before, after)
	}

	// An id outside the definition's prefix is refused before Temporal is asked.
	_, err = start(newFakeSchedules(opts), spec, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerSchedule, ScheduleID: "adhar-other-nightly"})
	refused("an id of another definition", err)
}

// INV-T4: the workflow never takes a definition from its input; only the
// start activity's recorded result. A RunInput carrying a body (Parent) on a
// REQUEST start is ignored: the start activity is what runs.
func TestInterpreterRefusesAnInlineDefinition(t *testing.T) {
	env := newEnv(t)
	evil := doc(t, `
contract: 1
entrypoint: main
templates:
  - name: main
    suspend: {duration: 1s}
`)
	called := false
	env.OnActivity(ActivityStart, mock.Anything, mock.Anything).Return(func(ctx context.Context, in RunInput) (*StartResult, error) {
		called = true
		return nil, temporal.NewNonRetryableApplicationError("no such DurableRun", ErrNotFound, nil)
	})
	env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest,
		Parent: &ParentInput{WorkflowID: "x", Snapshot: &Snapshot{Spec: evil}}})
	if !called || env.GetWorkflowError() == nil {
		t.Fatal("a request start ran a definition that did not come from the start activity")
	}
}

const stepsDoc = `
contract: 1
entrypoint: main
templates:
  - name: main
    dag:
      maxParallel: 1
      tasks:
        - {name: c, template: step}
        - {name: a, template: step}
        - {name: b, template: step}
  - name: step
    container: {image: busybox:1.36, command: ["true"], resources: {requests: {cpu: 10m}}}
`

// §7.4: ready tasks start in NAME order, never map order.
func TestReadyTasksStartInNameOrder(t *testing.T) {
	for i := 0; i < 5; i++ {
		env := newEnv(t)
		started(env, doc(t, stepsDoc), "alice")
		var mu sync.Mutex
		var order []string
		env.OnActivity(ActivityJob, mock.Anything, mock.Anything).Return(func(ctx context.Context, s JobStep) (*StepResult, error) {
			mu.Lock()
			order = append(order, s.NodePath)
			mu.Unlock()
			return &StepResult{}, nil
		})
		env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r", UID: "u"}})
		if err := env.GetWorkflowError(); err != nil {
			t.Fatal(err)
		}
		if strings.Join(order, ",") != "main/a,main/b,main/c" {
			t.Fatalf("ready tasks started as %v, not in name order", order)
		}
	}
}

const retryDoc = `
contract: 1
entrypoint: main
templates:
  - name: main
    dag:
      tasks:
        - {name: s, template: step}
  - name: step
    retryStrategy: {limit: 0}
    container: {image: busybox:1.36, command: ["true"], resources: {requests: {cpu: 10m}}}
`

// §7.3: an infrastructure failure (worker restart, heartbeat timeout, API
// hiccup) is retried by the ACTIVITY, inside the same user attempt — it never
// spends a user retry, even with limit 0.
func TestWorkerRestartsDoNotSpendUserRetries(t *testing.T) {
	env := newEnv(t)
	started(env, doc(t, retryDoc), "alice")
	var ids []string
	calls := 0
	env.OnActivity(ActivityJob, mock.Anything, mock.Anything).Return(func(ctx context.Context, s JobStep) (*StepResult, error) {
		calls++
		ids = append(ids, activity.GetInfo(ctx).ActivityID)
		if calls < 3 {
			return nil, errors.New("connection reset by peer") // infrastructure: retryable
		}
		if s.UserAttempt != 0 {
			return nil, errors.New("user attempt moved")
		}
		return &StepResult{Result: "ok"}, nil
	})
	env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r", UID: "u"}})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("infrastructure errors spent the user's retries (limit 0): %v", err)
	}
	for _, id := range ids {
		if id != "main/s@0" {
			t.Fatalf("an infrastructure retry ran as another user attempt: %v", ids)
		}
	}
}

// A StepFailed outcome is the user's: limit 2 → three activities, @0 @1 @2.
func TestUserRetriesFollowTheLimit(t *testing.T) {
	env := newEnv(t)
	started(env, doc(t, strings.Replace(retryDoc, "limit: 0", "limit: 2, backoff: {duration: 5s, factor: 2}", 1)), "alice")
	var attempts []int
	env.OnActivity(ActivityJob, mock.Anything, mock.Anything).Return(func(ctx context.Context, s JobStep) (*StepResult, error) {
		attempts = append(attempts, s.UserAttempt)
		return nil, temporal.NewNonRetryableApplicationError("exit 1", StepFailed, nil)
	})
	env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r", UID: "u"}})
	if env.GetWorkflowError() == nil || len(attempts) != 3 || attempts[2] != 2 {
		t.Fatalf("limit 2 should run exactly three user attempts, ran %v", attempts)
	}
}

const sagaDoc = `
contract: 1
entrypoint: main
onExit: notify
templates:
  - name: main
    dag:
      tasks:
        - {name: reserve, template: step, compensate: {template: undo}}
        - {name: wait, template: hold, depends: reserve}
  - name: step
    container: {image: busybox:1.36, command: ["true"], resources: {requests: {cpu: 10m}}}
  - name: undo
    container: {image: busybox:1.36, command: ["true"], resources: {requests: {cpu: 10m}}}
  - name: notify
    container: {image: busybox:1.36, command: ["true"], resources: {requests: {cpu: 10m}}}
  - name: hold
    suspend: {duration: 1h}
`

// Cancel mid-run: the compensation of every completed step runs, then onExit.
func TestCancelRunsCompensationAndExit(t *testing.T) {
	env := newEnv(t)
	started(env, doc(t, sagaDoc), "alice")
	var ran []string
	env.OnActivity(ActivityJob, mock.Anything, mock.Anything).Return(func(ctx context.Context, s JobStep) (*StepResult, error) {
		ran = append(ran, s.Template)
		return &StepResult{}, nil
	})
	env.RegisterDelayedCallback(env.CancelWorkflow, 10*time.Minute)
	env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r", UID: "u"}})
	if !temporal.IsCanceledError(env.GetWorkflowError()) {
		t.Fatalf("the run should end cancelled, got %v", env.GetWorkflowError())
	}
	if strings.Join(ran, ",") != "step,undo,notify" {
		t.Fatalf("cancel ran %v; want the step, its compensation, then the exit handler", ran)
	}
}

const signalDoc = `
contract: 1
entrypoint: main
signals:
  - name: hold
    schema: {type: object, required: [reason], properties: {reason: {type: string}}}
templates:
  - name: main
    dag:
      tasks:
        - {name: wait, template: wait}
  - name: wait
    signal: {name: hold, timeout: 1h}
`

// Signals are Updates validated against the declared schema; a refusal leaves
// no trace and the requester learns why. A valid one releases the waiting node.
func TestSignalsAreValidatedAgainstTheirDeclaration(t *testing.T) {
	env := newEnv(t)
	started(env, doc(t, signalDoc), "alice")
	bad, undeclared, good := &updateResult{}, &updateResult{}, &updateResult{}
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflow(UpdateSignal, "s1", bad.callbacks(), SignalArgs{Name: "hold", Payload: map[string]any{"reason": 7.0}, RequestUID: "r1"})
		env.UpdateWorkflow(UpdateSignal, "s2", undeclared.callbacks(), SignalArgs{Name: "launch", RequestUID: "r2"})
		env.UpdateWorkflow(UpdateSignal, "s3", good.callbacks(), SignalArgs{Name: "hold", Payload: map[string]any{"reason": "freeze"}, RequestUID: "r3"})
	}, time.Minute)
	env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r", UID: "u"}})
	if !bad.rejected || !undeclared.rejected {
		t.Fatalf("an invalid or undeclared signal was accepted: bad=%+v undeclared=%+v", bad, undeclared)
	}
	if !good.accepted || env.GetWorkflowError() != nil {
		t.Fatalf("a valid signal did not release the run: %+v %v", good, env.GetWorkflowError())
	}
	var res Result
	_ = env.GetWorkflowResult(&res)
	if res.Nodes["main/wait"].Parameters["payload"] != `{"reason":"freeze"}` {
		t.Fatalf("the signal payload is not the node's output: %+v", res.Nodes["main/wait"])
	}
}

// Determinism of the scheduler and its handlers is checked by replaying a
// recorded execution (workflow.GetVersion discipline, INV-T10); here we only
// make sure the workflow function is registered under its fixed name.
func TestInterpreterIsRegisteredUnderItsFixedName(t *testing.T) {
	var s testsuite.WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	RegisterWorkflow(env)
	env.ExecuteWorkflow(WorkflowType, RunInput{Trigger: TriggerParent})
	if env.GetWorkflowError() == nil {
		t.Fatal("expected a refusal")
	}
	_ = workflow.GetInfo
}
