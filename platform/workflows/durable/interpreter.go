/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"adhar-io/adhar/platform/events"
)

// Activity names (registered by the worker, §7.12).
const (
	ActivityStart        = "adhar.start"
	ActivityReadApproval = "adhar.read-approval"
	ActivityVerifyParent = "adhar.verify-parent"
	ActivityJob          = "adhar.step.job"
	ActivityCodeWorkflow = "adhar.step.codeworkflow"
)

// Failure types the start activity raises; none is retried.
const (
	ErrInvalidDefinition    = "InvalidDefinition"
	ErrDefinitionChanged    = "DefinitionChanged"
	ErrProvenanceUnverified = "ProvenanceUnverified"
	ErrNotFound             = "NotFound"
	ErrRefused              = "Refused"
)

// Result is the interpreter's result.
type Result struct {
	Phase   string                 `json:"phase"`
	Nodes   map[string]TaskOutputs `json:"nodes,omitempty"`
	Message string                 `json:"message,omitempty"`
}

// State is what Query adhar.state returns (on demand, run as the user).
type State struct {
	Nodes            map[string]TaskOutputs `json:"nodes"`
	PendingApprovals []PendingApproval      `json:"pendingApprovals,omitempty"`
	WaitingSignals   []string               `json:"waitingSignals,omitempty"`
	Compensations    []string               `json:"compensations,omitempty"`
	Submitter        string                 `json:"submitter"`
	Provenance       string                 `json:"provenance"`
}

// PendingApproval is an approval node that is waiting, with its FROZEN approvers.
type PendingApproval struct {
	Node               string   `json:"node"`
	Approvers          []string `json:"approvers"`
	ForbidSelfApproval bool     `json:"forbidSelfApproval"`
}

type pending struct {
	path     string
	task     string
	spec     approvalSpec
	decided  bool
	approved bool
	approval Approval
}

type compensation struct {
	path string
	tmpl *Template
	in   map[string]string
}

// run is one execution's in-memory state. It is rebuilt by replay; nothing in
// it is read from outside the workflow.
type run struct {
	start     *StartResult
	spec      *Spec
	wid       string
	nodes     map[string]TaskOutputs
	approvals map[string]*pending // by path
	seen      map[string]bool     // request uids already decided or signalled (replays refused)
	signals   map[string][]map[string]any
	waiting   map[string]int
	comps     []compensation
	running   int
	limit     int
	// in is the execution's input; segment and carried are set when it
	// continued another (§7.8).
	in      RunInput
	segment int
	carried map[string]CarriedTask
}

// Interpreter is the workflow `adhar.interpreter` (§7.4).
func Interpreter(ctx workflow.Context, in RunInput) (Result, error) {
	info := workflow.GetInfo(ctx)
	r := &run{
		wid:       info.WorkflowExecution.ID,
		nodes:     map[string]TaskOutputs{},
		approvals: map[string]*pending{},
		seen:      map[string]bool{},
		signals:   map[string][]map[string]any{},
		waiting:   map[string]int{},
		in:        in,
	}
	var start *StartResult
	var err error
	if in.Carry != nil {
		start, err = carriedStart(ctx, in)
	} else {
		start, err = begin(ctx, in)
	}
	if err != nil {
		return Result{Phase: NodeFailed, Message: err.Error()}, err
	}
	r.start, r.spec = start, start.Snapshot.Spec
	if in.Carry != nil {
		r.restore(in.Carry)
	}
	if err := r.registerHandlers(ctx); err != nil {
		return Result{Phase: NodeErrored}, err
	}
	if in.Carry == nil { // a continued segment is the same run, already announced
		r.emit(ctx, events.TypeWorkflowRunStarted, "", "started", nil)
	}

	entry := r.spec.Template(r.spec.Entrypoint)
	out, runErr := r.runTemplate(ctx, entry, start.Parameters, "main", Scope{Workflow: start.Parameters})
	if workflow.IsContinueAsNewError(runErr) {
		// The next segment carries the saga and runs the exit handler.
		return Result{Phase: NodeRunning}, runErr
	}
	r.nodes["main"] = out

	// Compensation and the exit handler run on a disconnected context, so a
	// cancelled run still unwinds its saga and notifies (Terminate kills without
	// running code — Temporal's own semantics).
	if runErr != nil && len(r.comps) > 0 {
		dctx, _ := workflow.NewDisconnectedContext(ctx)
		r.compensate(dctx)
	}
	if r.spec.OnExit != "" {
		dctx, _ := workflow.NewDisconnectedContext(ctx)
		if t := r.spec.Template(r.spec.OnExit); t != nil {
			status := NodeSucceeded
			if runErr != nil {
				status = NodeFailed
			}
			params := copyMap(start.Parameters)
			ex, _ := r.runTemplate(dctx, t, nil, "onExit", Scope{Workflow: withStatus(params, status)})
			r.nodes["onExit"] = ex
		}
	}
	// Never return with an Update half-handled (an approval mid-read).
	_ = workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) })

	res := Result{Phase: out.Phase, Nodes: r.nodes}
	r.endEvent(ctx, out.Phase, runErr)
	if runErr != nil {
		res.Message = runErr.Error()
		return res, runErr
	}
	return res, nil
}

func withStatus(m map[string]string, status string) map[string]string {
	m["status"] = status
	return m
}

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// begin runs the start activity (a fresh run) or verifies a parent start.
func begin(ctx workflow.Context, in RunInput) (*StartResult, error) {
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: 30 * time.Second, MaximumAttempts: 10,
			NonRetryableErrorTypes: []string{ErrInvalidDefinition, ErrDefinitionChanged, ErrProvenanceUnverified, ErrNotFound},
		},
	})
	if in.Trigger == TriggerParent {
		// The parent is attested by the server (workflow info), and confirmed with
		// the interpreter's own credential to be an interpreter run in this
		// namespace (§7.5); its snapshot was resolved and frozen by ITS start.
		parent := workflow.GetInfo(ctx).ParentWorkflowExecution
		if in.Parent == nil || in.Parent.Snapshot == nil || parent == nil || parent.ID != in.Parent.WorkflowID {
			return nil, temporal.NewNonRetryableApplicationError("a child run must be started by the interpreter run it names", ErrProvenanceUnverified, nil)
		}
		if err := workflow.ExecuteActivity(actx, ActivityVerifyParent, parent.ID, parent.RunID).Get(ctx, nil); err != nil {
			return nil, err
		}
		params, err := ResolveParameters(in.Parent.Snapshot.Spec, in.Parameters)
		if err != nil {
			return nil, temporal.NewNonRetryableApplicationError(err.Error(), ErrInvalidDefinition, nil)
		}
		return &StartResult{Snapshot: in.Parent.Snapshot, Parameters: params, Provenance: ProvenanceParent,
			Submitter: in.Parent.Submitter, Groups: in.Parent.Groups, RuleSet: RuleSet}, nil
	}
	var res StartResult
	if err := workflow.ExecuteActivity(actx, ActivityStart, in).Get(ctx, &res); err != nil {
		return nil, err
	}
	if res.Snapshot == nil || res.Snapshot.Spec == nil {
		return nil, temporal.NewNonRetryableApplicationError("the start activity returned no snapshot", ErrInvalidDefinition, nil)
	}
	return &res, nil
}

func (r *run) registerHandlers(ctx workflow.Context) error {
	if err := workflow.SetQueryHandler(ctx, QueryState, func() (State, error) { return r.state(), nil }); err != nil {
		return err
	}
	if err := workflow.SetUpdateHandlerWithOptions(ctx, UpdateDecide, r.decide, workflow.UpdateHandlerOptions{
		Validator: func(ctx workflow.Context, a DecideArgs) error {
			if a.ApprovalUID == "" || a.ApprovalName == "" {
				return errors.New("an approval names its object and uid")
			}
			if r.seen[a.ApprovalUID] {
				return fmt.Errorf("approval %s was already decided", a.ApprovalName)
			}
			for _, p := range r.sortedApprovals() {
				if !p.decided {
					return nil
				}
			}
			return errors.New("no approval of this run is waiting")
		},
	}); err != nil {
		return err
	}
	return workflow.SetUpdateHandlerWithOptions(ctx, UpdateSignal, r.signal, workflow.UpdateHandlerOptions{
		Validator: func(ctx workflow.Context, a SignalArgs) error {
			if a.RequestUID == "" {
				return errors.New("a signal carries its request uid")
			}
			if r.seen[a.RequestUID] {
				return fmt.Errorf("request %s was already delivered", a.RequestUID)
			}
			var decl *SignalDecl
			for i := range r.spec.Signals {
				if r.spec.Signals[i].Name == a.Name {
					decl = &r.spec.Signals[i]
				}
			}
			if decl == nil {
				return fmt.Errorf("signal %q is not declared by this run's definition", a.Name)
			}
			b, _ := json.Marshal(a.Payload)
			if len(b) > MaxSignalPayloadBytes {
				return fmt.Errorf("the payload is %d bytes; the cap is %d", len(b), MaxSignalPayloadBytes)
			}
			return checkSchema(decl.Schema, a.Payload)
		},
	})
}

func (r *run) sortedApprovals() []*pending {
	keys := make([]string, 0, len(r.approvals))
	for k := range r.approvals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*pending, 0, len(keys))
	for _, k := range keys {
		out = append(out, r.approvals[k])
	}
	return out
}

// decide is Update adhar.decide (D-18, INV-T5): the object is read in a
// recorded activity, then judged against the FROZEN snapshot — a group added
// to the definition's approvers after the start never counts.
func (r *run) decide(ctx workflow.Context, a DecideArgs) (string, error) {
	r.seen[a.ApprovalUID] = true
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 5, NonRetryableErrorTypes: []string{ErrNotFound, ErrRefused}},
	})
	var ap Approval
	if err := workflow.ExecuteActivity(actx, ActivityReadApproval, a).Get(ctx, &ap); err != nil {
		return "", err
	}
	if ap.WorkflowID != r.wid {
		return "", temporal.NewNonRetryableApplicationError(fmt.Sprintf("approval %s names run %s, not this one", ap.Name, ap.WorkflowID), ErrRefused, nil)
	}
	var target *pending
	for _, p := range r.sortedApprovals() {
		if !p.decided && (p.path == ap.Node || p.task == ap.Node) {
			if target != nil && p.path != ap.Node {
				return "", temporal.NewNonRetryableApplicationError(fmt.Sprintf("node %q is ambiguous; name the exact node path", ap.Node), ErrRefused, nil)
			}
			target = p
		}
	}
	if target == nil {
		return "", temporal.NewNonRetryableApplicationError(fmt.Sprintf("node %q is not waiting for an approval", ap.Node), ErrRefused, nil)
	}
	if reason := judge(target.spec, ap, r.start.Submitter); reason != "" {
		return "", temporal.NewNonRetryableApplicationError(reason, ErrRefused, nil)
	}
	target.decided, target.approved, target.approval = true, ap.Decision == "approve", ap
	return target.path, nil
}

// judge is the approval check against the frozen approvers (pure).
func judge(spec approvalSpec, ap Approval, submitter string) string {
	if ap.Decision != "approve" && ap.Decision != "reject" {
		return fmt.Sprintf("decision %q is neither approve nor reject", ap.Decision)
	}
	member := false
	for _, g := range ap.Actor.Groups {
		for _, want := range spec.Approvers {
			if normaliseGroup(g) == want {
				member = true
			}
		}
	}
	if !member {
		return fmt.Sprintf("%s is in none of this approval's approver groups (%s)", ap.Actor.Username, strings.Join(spec.Approvers, ", "))
	}
	if spec.ForbidSelfApproval && ap.Actor.Username == submitter {
		return fmt.Sprintf("%s started this run and may not approve it (forbidSelfApproval)", ap.Actor.Username)
	}
	return ""
}

// signal is Update adhar.signal: validated (declared, sized, schema) before it
// is accepted, so a refused signal writes nothing to history and its requester
// is told why. Signals carry no authority: they never complete an approval.
func (r *run) signal(ctx workflow.Context, a SignalArgs) error {
	r.seen[a.RequestUID] = true
	r.signals[a.Name] = append(r.signals[a.Name], a.Payload)
	return nil
}

func (r *run) state() State {
	s := State{Nodes: r.nodes, Submitter: r.start.Submitter, Provenance: r.start.Provenance}
	for _, p := range r.sortedApprovals() {
		if !p.decided {
			s.PendingApprovals = append(s.PendingApprovals, PendingApproval{Node: p.path, Approvers: p.spec.Approvers, ForbidSelfApproval: p.spec.ForbidSelfApproval})
		}
	}
	names := make([]string, 0, len(r.waiting))
	for k, n := range r.waiting {
		if n > 0 {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	s.WaitingSignals = names
	for i := len(r.comps) - 1; i >= 0; i-- {
		s.Compensations = append(s.Compensations, r.comps[i].path)
	}
	return s
}

// runTemplate runs one template at a node path.
func (r *run) runTemplate(ctx workflow.Context, t *Template, in map[string]string, path string, sc Scope) (TaskOutputs, error) {
	sc.Inputs = in
	switch {
	case t.DAG != nil:
		return r.runDAG(ctx, t, path, sc)
	case t.Container != nil, t.Script != nil, t.HTTP != nil:
		return r.runStep(ctx, t, path, sc)
	case t.Suspend != nil:
		d, _ := argoDuration(t.Suspend.Duration)
		if err := workflow.Sleep(ctx, d); err != nil {
			return TaskOutputs{Phase: NodeFailed}, err
		}
		return TaskOutputs{Phase: NodeSucceeded}, nil
	case t.Signal != nil:
		return r.waitSignal(ctx, t.Signal)
	}
	return TaskOutputs{Phase: NodeErrored}, fmt.Errorf("template %s has no kind", t.Name)
}

func (r *run) waitSignal(ctx workflow.Context, s *SignalWait) (TaskOutputs, error) {
	r.waiting[s.Name]++
	defer func() { r.waiting[s.Name]-- }()
	cond := func() bool { return len(r.signals[s.Name]) > 0 }
	if s.Timeout != "" {
		d, _ := argoDuration(s.Timeout)
		ok, err := workflow.AwaitWithTimeout(ctx, d, cond)
		if err != nil {
			return TaskOutputs{Phase: NodeFailed}, err
		}
		if !ok {
			return TaskOutputs{Phase: NodeFailed}, temporal.NewApplicationError(fmt.Sprintf("signal %s did not arrive within %s", s.Name, s.Timeout), StepFailed)
		}
	} else if err := workflow.Await(ctx, cond); err != nil {
		return TaskOutputs{Phase: NodeFailed}, err
	}
	p := r.signals[s.Name][0]
	r.signals[s.Name] = r.signals[s.Name][1:]
	b, _ := json.Marshal(p)
	return TaskOutputs{Phase: NodeSucceeded, Parameters: map[string]string{"payload": string(b)}}, nil
}

// taskState is the scheduler's view of one task.
type taskState struct {
	task    *Task
	expr    depExpr
	deps    []string
	started bool
	done    bool
	result  TaskResult
	out     TaskOutputs
}

// runDAG is the scheduler (§7.4): ready tasks start in NAME ORDER (never map
// order), each in its own coroutine; completions come back through one channel,
// then the ready set is re-scanned. A dependant whose depends can no longer be
// satisfied is Omitted.
func (r *run) runDAG(ctx workflow.Context, t *Template, path string, sc Scope) (TaskOutputs, error) {
	limit := DefaultMaxParallel
	if t.DAG.MaxParallel != nil {
		limit = *t.DAG.MaxParallel
	}
	sem := &semaphore{limit: limit}
	states := map[string]*taskState{}
	names := make([]string, 0, len(t.DAG.Tasks))
	for i := range t.DAG.Tasks {
		tk := &t.DAG.Tasks[i]
		e, _ := dependsExpr(*tk)
		deps, _ := DependsOn(*tk)
		states[tk.Name] = &taskState{task: tk, expr: e, deps: deps}
		if c, ok := r.carried[tk.Name]; ok && path == "main" {
			// Finished in an earlier segment (continue-as-new).
			states[tk.Name] = &taskState{task: tk, expr: e, deps: deps, started: true, done: true,
				result: TaskResult{Phase: c.Phase, Items: c.Items}, out: c.Output}
		}
		names = append(names, tk.Name)
	}
	sort.Strings(names)
	done := workflow.NewChannel(ctx)
	inFlight := 0
	taskScope := func() Scope {
		s := sc
		s.Tasks = map[string]TaskOutputs{}
		for k, st := range states {
			if st.done {
				s.Tasks[k] = st.out
			}
		}
		return s
	}
	for {
		progressed := true
		for progressed {
			progressed = false
			for _, n := range names {
				st := states[n]
				if st.started {
					continue
				}
				ready := true
				for _, d := range st.deps {
					if !states[d].done {
						ready = false
					}
				}
				if !ready {
					continue
				}
				st.started = true
				results := map[string]TaskResult{}
				for _, d := range st.deps {
					results[d] = states[d].result
				}
				if st.expr != nil && !st.expr.eval(results) {
					st.done, st.result, st.out = true, TaskResult{Phase: NodeOmitted}, TaskOutputs{Phase: NodeOmitted}
					r.nodes[path+"/"+n] = st.out
					progressed = true
					continue
				}
				scope := taskScope()
				if st.task.When != "" {
					ok, err := r.when(st.task.When, scope)
					if err != nil || !ok {
						phase := NodeSkipped
						if err != nil {
							phase = NodeErrored
						}
						st.done, st.result, st.out = true, TaskResult{Phase: phase}, TaskOutputs{Phase: phase}
						r.nodes[path+"/"+n] = st.out
						progressed = true
						continue
					}
				}
				inFlight++
				name := n
				workflow.Go(ctx, func(gctx workflow.Context) {
					res, out := r.runTask(gctx, st.task, path+"/"+name, scope, sem)
					st.result, st.out = res, out
					done.Send(gctx, name)
				})
			}
		}
		if inFlight == 0 {
			break
		}
		var finished string
		done.Receive(ctx, &finished)
		inFlight--
		states[finished].done = true
		r.nodes[path+"/"+finished] = states[finished].out
		if ctx.Err() != nil {
			// Cancelled: let the running tasks settle (their activities delete
			// their Jobs), schedule nothing new.
			dctx, _ := workflow.NewDisconnectedContext(ctx)
			for inFlight > 0 {
				done.Receive(dctx, &finished)
				inFlight--
				states[finished].done = true
				r.nodes[path+"/"+finished] = states[finished].out
			}
			return TaskOutputs{Phase: NodeFailed}, temporal.NewCanceledError()
		}
		// A quiescent point of the entrypoint DAG: nothing in flight. Continue
		// as new here when the segment is over its budget (§7.8).
		if path == "main" && inFlight == 0 && unstarted(states) {
			if err := r.continueAsNew(ctx, r.in, states); err != nil {
				return TaskOutputs{Phase: NodeRunning}, err
			}
		}
	}
	// The DAG fails when a task failed and no dependant declared the failure
	// expected (Argo: `x.Failed`, `x.Errored`, `x.AllFailed`, `x.AnySucceeded`).
	var failed []string
	for _, n := range names {
		st := states[n]
		if st.result.Phase != NodeFailed && st.result.Phase != NodeErrored {
			continue
		}
		handled := false
		for _, m := range names {
			if states[m].expr != nil && handlesFailure(states[m].expr, n) {
				handled = true
			}
		}
		if !handled {
			failed = append(failed, n)
		}
	}
	if len(failed) > 0 {
		return TaskOutputs{Phase: NodeFailed}, temporal.NewApplicationError(fmt.Sprintf("%s: task(s) %s failed", path, strings.Join(failed, ", ")), StepFailed)
	}
	return TaskOutputs{Phase: NodeSucceeded}, nil
}

func unstarted(states map[string]*taskState) bool {
	for _, st := range states {
		if !st.started {
			return true
		}
	}
	return false
}

func (r *run) when(expr string, sc Scope) (bool, error) {
	p, err := CompileWhen(expr)
	if err != nil {
		return false, err
	}
	return EvalWhen(p, sc)
}

// semaphore bounds a DAG's parallel steps (maxParallel), deterministically.
type semaphore struct {
	limit, used int
}

func (s *semaphore) acquire(ctx workflow.Context) error {
	if err := workflow.Await(ctx, func() bool { return s.used < s.limit }); err != nil {
		return err
	}
	s.used++
	return nil
}

func (s *semaphore) release() { s.used-- }

// runTask runs one task, fanned out over withItems when it has them.
func (r *run) runTask(ctx workflow.Context, tk *Task, path string, sc Scope, sem *semaphore) (TaskResult, TaskOutputs) {
	if len(tk.WithItems) == 0 {
		out, err := r.runOne(ctx, tk, path, sc, sem)
		return TaskResult{Phase: phaseOf(out, err)}, withPhase(out, err)
	}
	n := len(tk.WithItems)
	outs := make([]TaskOutputs, n)
	errs := make([]error, n)
	settled := 0
	for i := 0; i < n; i++ {
		i := i
		isc := sc
		isc.Item, isc.HasItem = tk.WithItems[i], true
		workflow.Go(ctx, func(gctx workflow.Context) {
			outs[i], errs[i] = r.runOne(gctx, tk, fmt.Sprintf("%s[%d]", path, i), isc, sem)
			settled++
		})
	}
	dctx, _ := workflow.NewDisconnectedContext(ctx)
	_ = workflow.Await(dctx, func() bool { return settled == n })
	res := TaskResult{Phase: NodeSucceeded, Items: make([]string, n)}
	results := make([]string, n)
	for i := range outs {
		res.Items[i] = phaseOf(outs[i], errs[i])
		results[i] = outs[i].Result
		if res.Items[i] != NodeSucceeded && res.Phase == NodeSucceeded {
			res.Phase = res.Items[i]
		}
	}
	b, _ := json.Marshal(results)
	return res, TaskOutputs{Phase: res.Phase, Result: string(b)}
}

func phaseOf(out TaskOutputs, err error) string {
	if err == nil {
		if out.Phase == "" {
			return NodeSucceeded
		}
		return out.Phase
	}
	var ae *temporal.ApplicationError
	if errors.As(err, &ae) && (ae.Type() == StepErrored || ae.Type() == StepTransient) {
		return NodeErrored
	}
	return NodeFailed
}

func withPhase(out TaskOutputs, err error) TaskOutputs {
	out.Phase = phaseOf(out, err)
	return out
}

// runOne runs a task once (one item).
func (r *run) runOne(ctx workflow.Context, tk *Task, path string, sc Scope, sem *semaphore) (TaskOutputs, error) {
	args := map[string]string{}
	if tk.Arguments != nil {
		for _, a := range tk.Arguments.Parameters {
			if a.Value == nil {
				continue
			}
			v, err := Substitute(*a.Value, sc)
			if err != nil {
				return TaskOutputs{Phase: NodeErrored}, temporal.NewNonRetryableApplicationError(err.Error(), InvalidStep, nil)
			}
			args[a.Name] = v
		}
	}
	switch {
	case IsApproval(tk.TemplateRef):
		return r.approve(ctx, tk, path, args)
	case tk.TemplateRef != nil:
		// Argo delegation (T5): validation admits no other templateRef, and no
		// run recorded before T5 holds one, so this needs no version gate.
		if err := sem.acquire(ctx); err != nil {
			return TaskOutputs{Phase: NodeFailed}, err
		}
		out, err := r.argo(ctx, tk.TemplateRef, path, args)
		sem.release()
		if err == nil && tk.Compensate != nil {
			if ct := r.spec.Template(tk.Compensate.Template); ct != nil {
				r.comps = append(r.comps, compensation{path: path + "~compensate", tmpl: ct, in: args})
			}
		}
		return out, err
	case tk.Workflow != nil:
		if err := sem.acquire(ctx); err != nil {
			return TaskOutputs{Phase: NodeFailed}, err
		}
		defer sem.release()
		return r.codeWorkflow(ctx, tk.Workflow, path, sc)
	case tk.WorkflowRef != nil:
		return r.child(ctx, tk.WorkflowRef, path, args)
	}
	t := r.spec.Template(tk.Template)
	in := map[string]string{}
	if t.Inputs != nil {
		for _, ip := range t.Inputs.Parameters {
			switch {
			case args[ip.Name] != "" || hasKey(args, ip.Name):
				in[ip.Name] = args[ip.Name]
			case ip.Value != nil:
				in[ip.Name] = *ip.Value
			case ip.Default != nil:
				in[ip.Name] = *ip.Default
			}
		}
	}
	isStep := t.Container != nil || t.Script != nil || t.HTTP != nil
	if isStep {
		if err := sem.acquire(ctx); err != nil {
			return TaskOutputs{Phase: NodeFailed}, err
		}
	}
	out, err := r.runTemplate(ctx, t, in, path, Scope{Workflow: sc.Workflow})
	if isStep {
		sem.release()
	}
	if err == nil && tk.Compensate != nil {
		if ct := r.spec.Template(tk.Compensate.Template); ct != nil {
			r.comps = append(r.comps, compensation{path: path + "~compensate", tmpl: ct, in: in})
		}
	}
	return out, err
}

func hasKey(m map[string]string, k string) bool {
	_, ok := m[k]
	return ok
}

// approve waits for a DurableApproval, decided through Update adhar.decide. A
// timeout rejects (as 0026).
func (r *run) approve(ctx workflow.Context, tk *Task, path string, args map[string]string) (TaskOutputs, error) {
	p := &pending{path: path, task: tk.Name, spec: parseApprovalArgs(args)}
	r.approvals[path] = p
	r.upsertAwaiting(ctx)
	r.emit(ctx, events.TypeWorkflowApprovalRequested, path, "requested", map[string]any{
		"node": path, "approvers": p.spec.Approvers, "forbidSelfApproval": p.spec.ForbidSelfApproval, "timeout": p.spec.Timeout.String()})
	ok, err := workflow.AwaitWithTimeout(ctx, p.spec.Timeout, func() bool { return p.decided })
	r.upsertAwaiting(ctx)
	if err != nil {
		return TaskOutputs{Phase: NodeFailed}, err
	}
	if !ok {
		p.decided = true
		r.emit(ctx, events.TypeWorkflowApprovalDecided, path, "decided", map[string]any{"node": path, "decision": "timeout"})
		return TaskOutputs{Phase: NodeFailed, Parameters: map[string]string{"decision": "timeout"}},
			temporal.NewApplicationError(fmt.Sprintf("%s: no decision within %s", path, p.spec.Timeout), StepFailed)
	}
	out := TaskOutputs{Parameters: map[string]string{
		"decision": p.approval.Decision, "approver": p.approval.Actor.Username, "comment": p.approval.Comment}}
	r.emit(ctx, events.TypeWorkflowApprovalDecided, path, "decided", map[string]any{
		"node": path, "decision": p.approval.Decision, "approver": p.approval.Actor.Username})
	if !p.approved {
		out.Phase = NodeFailed
		return out, temporal.NewApplicationError(fmt.Sprintf("%s: rejected by %s", path, p.approval.Actor.Username), StepFailed)
	}
	out.Phase = NodeSucceeded
	return out, nil
}

// upsertAwaiting keeps AdharAwaiting = the nodes waiting for an approval, for
// the console's approvals page.
func (r *run) upsertAwaiting(ctx workflow.Context) {
	var waiting []string
	for _, p := range r.sortedApprovals() {
		if !p.decided {
			waiting = append(waiting, p.path)
		}
	}
	key := temporal.NewSearchAttributeKeyKeywordList(SAAwaiting)
	var upd temporal.SearchAttributeUpdate
	if len(waiting) == 0 {
		upd = key.ValueUnset()
	} else {
		upd = key.ValueSet(waiting)
	}
	_ = workflow.UpsertTypedSearchAttributes(ctx, upd)
}

// runStep runs a container, script or HTTP step with the user's retry loop
// (§7.3): one activity per USER attempt (its id ends @<attempt>), a durable
// timer between attempts. The activity's own retries are infrastructure only
// and never spend the user's.
func (r *run) runStep(ctx workflow.Context, t *Template, path string, sc Scope) (TaskOutputs, error) {
	rs := t.RetryStrategy
	if rs == nil && r.spec.Defaults != nil {
		rs = r.spec.Defaults.RetryStrategy
	}
	plan, err := ResolveRetry(rs, r.start.Parameters)
	if err != nil {
		return TaskOutputs{Phase: NodeErrored}, temporal.NewNonRetryableApplicationError(err.Error(), InvalidStep, nil)
	}
	active := time.Hour
	if t.ActiveDeadlineSeconds != nil {
		active = time.Duration(*t.ActiveDeadlineSeconds) * time.Second
	}
	step, err := r.jobStep(t, path, sc)
	if err != nil {
		return TaskOutputs{Phase: NodeErrored}, temporal.NewNonRetryableApplicationError(err.Error(), InvalidStep, nil)
	}
	first := workflow.Now(ctx)
	for attempt := 0; ; attempt++ {
		elapsed := workflow.Now(ctx).Sub(first)
		deadline := plan.AttemptDeadline(active, elapsed)
		step.UserAttempt = attempt
		step.DeadlineSeconds = int64(deadline / time.Second)
		actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			ActivityID:             fmt.Sprintf("%s@%d", path, attempt),
			ScheduleToCloseTimeout: deadline + 10*time.Minute,
			StartToCloseTimeout:    deadline + 5*time.Minute,
			HeartbeatTimeout:       time.Minute,
			WaitForCancellation:    true,
			RetryPolicy:            InfraRetryPolicy(),
		})
		var res StepResult
		err := workflow.ExecuteActivity(actx, ActivityJob, step).Get(ctx, &res)
		if err == nil {
			return TaskOutputs{Phase: NodeSucceeded, Result: res.Result, Parameters: res.Parameters}, nil
		}
		if temporal.IsCanceledError(err) || ctx.Err() != nil {
			return TaskOutputs{Phase: NodeFailed}, err
		}
		class := StepErrored
		var ae *temporal.ApplicationError
		if errors.As(err, &ae) {
			class = ae.Type()
		}
		if class == InvalidStep || class == Forbidden {
			return TaskOutputs{Phase: NodeErrored}, err
		}
		retry, delay := plan.Next(class, attempt, workflow.Now(ctx).Sub(first))
		if !retry {
			return TaskOutputs{Phase: phaseOf(TaskOutputs{}, err)}, err
		}
		if delay > 0 {
			if err := workflow.Sleep(ctx, delay); err != nil {
				return TaskOutputs{Phase: NodeFailed}, err
			}
		}
	}
}

// jobStep builds a step activity's input from the template, with every token
// resolved in workflow code (deterministic, from recorded values).
func (r *run) jobStep(t *Template, path string, sc Scope) (JobStep, error) {
	s := JobStep{WorkflowID: r.wid, NodePath: path, Template: t.Name}
	sub := func(xs []string) ([]string, error) {
		out := make([]string, len(xs))
		for i, x := range xs {
			v, err := Substitute(x, sc)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, nil
	}
	env := func(in []EnvVar) ([]EnvVar, error) {
		out := make([]EnvVar, 0, len(in))
		for _, e := range in {
			if e.Value != nil {
				v, err := Substitute(*e.Value, sc)
				if err != nil {
					return nil, err
				}
				e.Value = &v
			}
			out = append(out, e)
		}
		return out, nil
	}
	var err error
	switch {
	case t.Container != nil:
		c := t.Container
		s.Kind, s.Image, s.Resources, s.WorkingDir = "container", c.Image, c.Resources, c.WorkingDir
		if s.Command, err = sub(c.Command); err != nil {
			return s, err
		}
		if s.Args, err = sub(c.Args); err != nil {
			return s, err
		}
		if s.Env, err = env(c.Env); err != nil {
			return s, err
		}
	case t.Script != nil:
		c := t.Script
		s.Kind, s.Image, s.Resources, s.Source, s.WorkingDir = "script", c.Image, c.Resources, c.Source, c.WorkingDir
		s.Command = c.Command
		if s.Env, err = env(c.Env); err != nil {
			return s, err
		}
		// Inputs reach a script as PARAM_<NAME>, never spliced into its source.
		keys := make([]string, 0, len(sc.Inputs))
		for k := range sc.Inputs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := sc.Inputs[k]
			s.Env = append(s.Env, EnvVar{Name: "PARAM_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(k)), Value: &v})
		}
	case t.HTTP != nil:
		h := *t.HTTP
		s.Kind = "http"
		if h.URL, err = Substitute(h.URL, sc); err != nil {
			return s, err
		}
		if h.Body, err = Substitute(h.Body, sc); err != nil {
			return s, err
		}
		if h.Headers, err = env(h.Headers); err != nil {
			return s, err
		}
		s.HTTP = &h
		if h.Resources != nil {
			s.Resources = *h.Resources
		} else {
			s.Resources = Resources{Requests: map[string]string{"cpu": "10m", "memory": "32Mi"}, Limits: map[string]string{"memory": "64Mi"}}
		}
	}
	if t.Outputs != nil {
		for _, o := range t.Outputs.Parameters {
			s.Outputs = append(s.Outputs, OutputPath{Name: o.Name, Path: o.ValueFrom.Path})
		}
	}
	return s, nil
}

// VersionCodeInputTokens is the workflow.GetVersion change id of T4's token
// substitution in a code workflow's input (INV-T10): a run recorded before it
// replays with its input as written, a new run gets the tokens resolved.
const VersionCodeInputTokens = "adhar.code-workflow-input-tokens"

// codeWorkflow starts a declared code-first type in `<ns>` and waits for it.
// Its input is the task's `workflow.input` with every {{…}} token in a string
// resolved from the task's scope — run parameters, the outputs of tasks it
// depends on, the item — exactly as a step's arguments are; values stay the
// JSON types they were written as (SubstituteValue).
func (r *run) codeWorkflow(ctx workflow.Context, w *CodeWorkflow, path string, sc Scope) (TaskOutputs, error) {
	timeout := 24 * time.Hour
	if d, err := argoDuration(w.Timeout); err == nil && d > 0 {
		timeout = d
	}
	input := w.Input
	// Only an input that holds a token asks for the version: the snapshot is
	// frozen, so the question is asked identically on every replay.
	if w.Input != nil && hasToken(w.Input) &&
		workflow.GetVersion(ctx, VersionCodeInputTokens, workflow.DefaultVersion, 1) >= 1 {
		v, err := SubstituteValue(w.Input, sc)
		if err != nil {
			return TaskOutputs{Phase: NodeErrored}, temporal.NewNonRetryableApplicationError(fmt.Sprintf("%s: workflow.input: %v", path, err), InvalidStep, nil)
		}
		input, _ = v.(map[string]any)
		if b, _ := json.Marshal(input); len(b) > MaxInputBytes {
			return TaskOutputs{Phase: NodeErrored}, temporal.NewNonRetryableApplicationError(fmt.Sprintf("%s: workflow.input is %d bytes once resolved; the cap is %d", path, len(b), MaxInputBytes), InvalidStep, nil)
		}
	}
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		ActivityID:          path + "@0",
		StartToCloseTimeout: timeout + time.Minute,
		HeartbeatTimeout:    time.Minute,
		WaitForCancellation: true,
		RetryPolicy:         InfraRetryPolicy(),
	})
	var res StepResult
	err := workflow.ExecuteActivity(actx, ActivityCodeWorkflow, CodeStep{
		WorkflowID: r.wid + "." + strings.NewReplacer("/", ".", "[", ".", "]", "").Replace(path),
		Type:       w.Type, TaskQueue: w.TaskQueue, Input: input, Submitter: r.start.Submitter,
	}).Get(ctx, &res)
	if err != nil {
		return TaskOutputs{Phase: phaseOf(TaskOutputs{}, err)}, err
	}
	return TaskOutputs{Phase: NodeSucceeded, Result: res.Result}, nil
}

// hasToken reports whether any string of v holds a {{…}} token.
func hasToken(v any) bool {
	for _, s := range stringsIn(v) {
		if tokenRE.MatchString(s) {
			return true
		}
	}
	return false
}

// child runs another DurableWorkflow as a child interpreter run, with the
// snapshot the start activity resolved (never re-read).
func (r *run) child(ctx workflow.Context, ref *WorkflowRef, path string, args map[string]string) (TaskOutputs, error) {
	snap := r.start.Snapshot.Refs[ref.Name]
	if snap == nil {
		return TaskOutputs{Phase: NodeErrored}, temporal.NewNonRetryableApplicationError(fmt.Sprintf("workflowRef %s was not resolved at start", ref.Name), InvalidStep, nil)
	}
	cctx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
		WorkflowID: r.wid + "." + strings.NewReplacer("/", ".", "[", ".", "]", "").Replace(path),
		TaskQueue:  TaskQueue,
	})
	var res Result
	err := workflow.ExecuteChildWorkflow(cctx, WorkflowType, RunInput{
		Ref: DefinitionRef{Name: ref.Name}, Trigger: TriggerParent, Parameters: args,
		Parent: &ParentInput{WorkflowID: r.wid, Snapshot: snap, Submitter: r.start.Submitter, Groups: r.start.Groups, Provenance: r.start.Provenance},
	}).Get(ctx, &res)
	if err != nil {
		return TaskOutputs{Phase: NodeFailed}, err
	}
	return TaskOutputs{Phase: NodeSucceeded}, nil
}

// compensate runs the saga's compensations in reverse completion order.
func (r *run) compensate(ctx workflow.Context) {
	sem := &semaphore{limit: 1}
	for i := len(r.comps) - 1; i >= 0; i-- {
		c := r.comps[i]
		_ = sem.acquire(ctx)
		out, _ := r.runTemplate(ctx, c.tmpl, c.in, c.path, Scope{Workflow: r.start.Parameters})
		sem.release()
		r.nodes[c.path] = out
	}
}

// checkSchema is the minimal JSON-schema check of a signal payload: type
// object, required, and the declared type of each property.
func checkSchema(schema map[string]any, payload map[string]any) error {
	if len(schema) == 0 {
		return nil
	}
	if req, ok := schema["required"].([]any); ok {
		for _, k := range req {
			if _, ok := payload[fmt.Sprint(k)]; !ok {
				return fmt.Errorf("the payload lacks required property %q", k)
			}
		}
	}
	props, _ := schema["properties"].(map[string]any)
	keys := make([]string, 0, len(payload))
	for k := range payload {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		p, ok := props[k].(map[string]any)
		if !ok {
			if ap, ok := schema["additionalProperties"].(bool); ok && !ap {
				return fmt.Errorf("property %q is not declared", k)
			}
			continue
		}
		want, _ := p["type"].(string)
		if want != "" && !jsonType(payload[k], want) {
			return fmt.Errorf("property %q is not of type %s", k, want)
		}
	}
	return nil
}

func jsonType(v any, want string) bool {
	switch want {
	case "string":
		_, ok := v.(string)
		return ok
	case "number":
		_, ok := v.(float64)
		return ok
	case "integer":
		f, ok := v.(float64)
		return ok && f == float64(int64(f))
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "null":
		return v == nil
	}
	return true
}
