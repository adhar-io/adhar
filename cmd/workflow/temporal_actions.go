/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/workflows"
	"adhar-io/adhar/platform/workflows/durable"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Writes of durable runs: request objects created as the caller (§7.6). The
// interpreter carries each out with its own client and writes its status.

// settleBudget is how long a command waits to report what the interpreter
// made of a request before saying it is still pending.
var settleBudget = 30 * time.Second

func paramsAny(pairs []string) (map[string]any, error) {
	p, err := workflows.ParseParams(pairs)
	if err != nil || len(p) == 0 {
		return nil, err
	}
	out := make(map[string]any, len(p))
	for k, v := range p {
		out[k] = v
	}
	return out, nil
}

// submitParamsJSON is --parameters-json: what an Argo step can pass in one
// argument (its image has no shell to expand a list into repeated -p).
var submitParamsJSON string

// mergeParamsJSON adds a JSON object of string parameters to the -p ones. A
// key in both is refused rather than one silently winning.
func mergeParamsJSON(params map[string]any, raw string) (map[string]any, error) {
	if strings.TrimSpace(raw) == "" {
		return params, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("--parameters-json: a JSON object of strings: %w", err)
	}
	if params == nil {
		params = map[string]any{}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v, ok := m[k].(string)
		if !ok {
			return nil, fmt.Errorf("--parameters-json: %q is not a string (a DurableRun's parameters are strings)", k)
		}
		if _, dup := params[k]; dup {
			return nil, fmt.Errorf("parameter %q is given by both -p and --parameters-json", k)
		}
		params[k] = v
	}
	if len(params) == 0 {
		return nil, nil
	}
	return params, nil
}

// runSpecFor is a DurableRun spec for a definition as it stands now: the
// interpreter refuses the run (DefinitionChanged) if it changes before start.
func runSpecFor(cmd *cobra.Command, c *clients, ns, name string, params map[string]any) (map[string]any, error) {
	def, err := c.dc.Resource(durable.GVRDurableWorkflow).Namespace(ns).Get(ctx(cmd), name, metav1.GetOptions{})
	if err != nil {
		return nil, kubeErr(err, "durableworkflow", ns, name)
	}
	spec, ok := def.Object["spec"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("DurableWorkflow %s/%s has no spec", ns, name)
	}
	hash, err := durable.SpecHash(spec)
	if err != nil {
		return nil, err
	}
	s := map[string]any{"definition": map[string]any{"name": name, "specHash": hash}}
	if len(params) > 0 {
		s["parameters"] = params
	}
	return s, nil
}

func runTemporalSubmit(cmd *cobra.Command, _ []string) error {
	c, err := connect(cmd)
	if err != nil {
		return err
	}
	ns := c.namespaceOf()
	var spec map[string]any
	switch {
	case submitType != "":
		if submitFrom != "" {
			return errors.New("--from and --type are exclusive: a canvas definition or a code-first type")
		}
		w := map[string]any{"type": submitType}
		if submitQueue != "" {
			w["taskQueue"] = submitQueue
		}
		spec = map[string]any{"workflow": w}
		in, err := jsonArg(submitData)
		if err != nil {
			return fmt.Errorf("--data: %w", err)
		}
		if in != nil {
			spec["input"] = in
		}
	case strings.HasPrefix(submitFrom, "durable/"):
		params, err := paramsAny(submitParams)
		if err != nil {
			return err
		}
		if params, err = mergeParamsJSON(params, submitParamsJSON); err != nil {
			return err
		}
		if spec, err = runSpecFor(cmd, c, ns, strings.TrimPrefix(submitFrom, "durable/"), params); err != nil {
			return err
		}
	default:
		return errors.New("a durable run is --from durable/NAME or --type TYPE --task-queue Q")
	}
	return createRun(cmd, c, ns, spec, submitWait || submitWatch, submitTimeout)
}

// createRun creates a DurableRun, then reports where it runs — or, with
// wait, waits for it to settle and exits with its outcome.
func createRun(cmd *cobra.Command, c *clients, ns string, spec map[string]any, wait bool, timeout time.Duration) error {
	u, err := createRequest(ctx(cmd), c, durable.GVRDurableRun, "DurableRun", ns, "run", spec)
	if err != nil {
		return err
	}
	until := decided
	budget := settleBudget
	if wait {
		until = func(p string) bool { return p == durable.PhaseDone || p == durable.PhaseRefused }
		budget = timeout
		if budget == 0 {
			budget = 100 * 365 * 24 * time.Hour
		}
	}
	u, err = settle(ctx(cmd), c, durable.GVRDurableRun, ns, u.GetName(), budget, until)
	if err != nil {
		return err
	}
	phase, _, _ := requestPhase(u)
	if wait && (phase == durable.PhaseDone || phase == durable.PhaseRefused) {
		if machineReadable() {
			_ = printMachine(u.Object)
		}
		return runExit(u)
	}
	if err := reportRequest(u, "DurableRun"); err != nil {
		return err
	}
	if wid, _, _ := unstructured.NestedString(u.Object, "status", "workflowId"); wid != "" && !machineReadable() {
		scope := workflows.ScopeCanvas
		if _, code := spec["workflow"]; code {
			scope = workflows.ScopeCode
		}
		say("run: %s", workflows.TemporalRef{Namespace: ns, Scope: scope, WorkflowID: wid}.String())
	}
	return nil
}

func runTemporalDecide(decision string) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		r, err := temporalRef(args[0])
		if err != nil {
			return err
		}
		if decideNode == "" {
			return errors.New("--node is required: the approval node (canvas) or the Update the worker declares (code)")
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		spec := map[string]any{"run": runOf(r), "node": decideNode, "decision": decision}
		if decideComment != "" {
			spec["comment"] = decideComment
		}
		return request(cmd, c, r.Namespace, durable.GVRDurableApproval, "DurableApproval", decision, spec)
	}
}

func runOf(r workflows.TemporalRef) map[string]any {
	m := map[string]any{"scope": r.Scope, "workflowId": r.WorkflowID}
	if r.RunID != "" {
		m["runId"] = r.RunID
	}
	return m
}

// request creates a request and reports what the interpreter made of it.
func request(cmd *cobra.Command, c *clients, ns string, gvr schema.GroupVersionResource, kind, prefix string, spec map[string]any) error {
	u, err := createRequest(ctx(cmd), c, gvr, kind, ns, prefix, spec)
	if err != nil {
		return err
	}
	if u, err = settle(ctx(cmd), c, gvr, ns, u.GetName(), settleBudget, decided); err != nil {
		return err
	}
	return reportRequest(u, kind)
}

func runTemporalAction(action string) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		r, err := temporalRef(args[0])
		if err != nil {
			return err
		}
		if action == "terminate" && !terminateYes {
			return errors.New("terminate stops the run without compensation or its exit handler; confirm with --yes (or use cancel)")
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		spec := map[string]any{"run": runOf(r), "action": action}
		if actionReason != "" {
			spec["reason"] = actionReason
		}
		return request(cmd, c, r.Namespace, durable.GVRDurableRunAction, "DurableRunAction", action, spec)
	}
}

var (
	actionReason string
	signalData   string
	resetTo      string
	resetExclude bool
)

var temporalSignalCmd = &cobra.Command{
	Use:   "signal temporal:NS/SCOPE/WID NAME [-d @payload.json]",
	Short: "Send a durable run a signal its definition declares (Temporal only)",
	Long: `signal creates a DurableRunAction as you; the namespace's interpreter checks
the signal is declared and the payload fits its schema, then delivers it with
the object's uid as the request id (a retry is deduplicated). Signals carry no
authority: a signal never completes an approval.`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := temporalRef(args[0])
		if err != nil {
			return err
		}
		payload, err := jsonArg(signalData)
		if err != nil {
			return fmt.Errorf("--data: %w", err)
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		sig := map[string]any{"name": args[1]}
		if payload != nil {
			sig["payload"] = payload
		}
		spec := map[string]any{"run": runOf(r), "action": "signal", "signal": sig}
		if actionReason != "" {
			spec["reason"] = actionReason
		}
		return request(cmd, c, r.Namespace, durable.GVRDurableRunAction, "DurableRunAction", "signal", spec)
	},
}

var temporalCancelCmd = &cobra.Command{
	Use:   "cancel <run>|temporal:NS/SCOPE/WID",
	Short: "Cancel a run: compensation and exit handlers still run (Argo: stop)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if eng, err := engineOf(cmd, args); err != nil {
			return err
		} else if eng == engineArgo {
			return stopCmd.RunE(cmd, args)
		}
		return runTemporalAction("cancel")(cmd, args)
	},
}

var temporalResetCmd = &cobra.Command{
	Use:   "reset temporal:NS/SCOPE/WID --to first|last-completed|EVENT_ID [--exclude-signals]",
	Short: "Reset a durable run to an earlier workflow task (Temporal only)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := temporalRef(args[0])
		if err != nil {
			return err
		}
		reset := map[string]any{}
		switch resetTo {
		case "first", "last-completed":
			reset["to"] = resetTo
		default:
			id, err := strconv.ParseInt(resetTo, 10, 64)
			if err != nil || id <= 0 {
				return fmt.Errorf("--to %q is neither first, last-completed nor an event id", resetTo)
			}
			reset["to"], reset["eventId"] = "event", id
		}
		if resetExclude {
			reset["excludeSignals"] = true
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		spec := map[string]any{"run": runOf(r), "action": "reset", "reset": reset}
		if actionReason != "" {
			spec["reason"] = actionReason
		}
		return request(cmd, c, r.Namespace, durable.GVRDurableRunAction, "DurableRunAction", "reset", spec)
	},
}

// runTemporalResubmit starts a new run of a canvas run's definition with the
// same parameters (overridden by -p), as the caller: it finds the DurableRun
// that started the run and copies its definition and parameters.
func runTemporalResubmit(cmd *cobra.Command, args []string) error {
	r, err := temporalRef(args[0])
	if err != nil {
		return err
	}
	if r.Scope != workflows.ScopeCanvas {
		return errors.New("resubmit is for canvas runs; start a code-first type again with submit --type")
	}
	c, err := connect(cmd)
	if err != nil {
		return err
	}
	l, err := c.dc.Resource(durable.GVRDurableRun).Namespace(r.Namespace).List(ctx(cmd), metav1.ListOptions{})
	if err != nil {
		return kubeErr(err, "durableruns", r.Namespace, "")
	}
	for _, u := range l.Items {
		if wid, _, _ := unstructured.NestedString(u.Object, "status", "workflowId"); wid != r.WorkflowID {
			continue
		}
		def, _, _ := unstructured.NestedString(u.Object, "spec", "definition", "name")
		prev, _, _ := unstructured.NestedStringMap(u.Object, "spec", "parameters")
		over, err := workflows.ParseParams(resubmitParams)
		if err != nil {
			return err
		}
		params := map[string]any{}
		for k, v := range prev {
			params[k] = v
		}
		for k, v := range over {
			params[k] = v
		}
		spec, err := runSpecFor(cmd, c, r.Namespace, def, params)
		if err != nil {
			return err
		}
		return createRun(cmd, c, r.Namespace, spec, false, 0)
	}
	return fmt.Errorf("no DurableRun in %s started %s (it was settled more than a week ago, or started by a schedule or a parent)", r.Namespace, r.WorkflowID)
}

var temporalScheduleTriggerCmd = &cobra.Command{
	Use:   "trigger ID [-n NS] [--wait]",
	Short: "Start a run of a scheduled definition now, as you",
	Long: `trigger finds the DurableWorkflow that declares schedule ID
(adhar-<definition>-<schedule>) and creates a DurableRun of it as you, with the
schedule's parameters. The run's provenance is you, not the schedule: a person
triggering it is what happened.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns := c.namespaceOf()
		l, err := c.dc.Resource(durable.GVRDurableWorkflow).Namespace(ns).List(ctx(cmd), metav1.ListOptions{})
		if err != nil {
			return kubeErr(err, "durableworkflows", ns, "")
		}
		for _, u := range l.Items {
			raw, _, _ := unstructured.NestedSlice(u.Object, "spec", "schedules")
			for _, e := range raw {
				m, _ := e.(map[string]any)
				name, _ := m["name"].(string)
				if durable.ScheduleID(u.GetName(), name) != args[0] {
					continue
				}
				params := map[string]any{}
				if p, ok := m["parameters"].(map[string]any); ok {
					params = p
				}
				spec, err := runSpecFor(cmd, c, ns, u.GetName(), params)
				if err != nil {
					return err
				}
				return createRun(cmd, c, ns, spec, triggerWait, 0)
			}
		}
		return helpers.ExitCode(2, fmt.Errorf("no DurableWorkflow in %s declares schedule %s", ns, args[0]))
	},
}

var triggerWait bool

func init() {
	temporalSignalCmd.Flags().StringVarP(&signalData, "data", "d", "", "The payload, JSON or @file.json")
	for _, c := range []*cobra.Command{temporalSignalCmd, temporalCancelCmd, temporalResetCmd} {
		c.Flags().StringVar(&actionReason, "reason", "", "Why; recorded on the request and in the run's history")
	}
	addFlag(terminateCmd, "reason", func() {
		terminateCmd.Flags().StringVar(&actionReason, "reason", "", "Temporal: why; recorded in the run's history")
	})
	temporalCancelCmd.Flags().StringVar(&engineFlag, "engine", "", "argo or temporal (default: from the reference, else argo)")
	temporalResetCmd.Flags().StringVar(&resetTo, "to", "last-completed", "first, last-completed, or an event id")
	temporalResetCmd.Flags().BoolVar(&resetExclude, "exclude-signals", false, "Do not re-apply signals received after the reset point")
	temporalScheduleTriggerCmd.Flags().BoolVar(&triggerWait, "wait", false, "Wait for the run to end and exit with its outcome")
	WorkflowCmd.AddCommand(temporalSignalCmd, temporalCancelCmd, temporalResetCmd)
}
