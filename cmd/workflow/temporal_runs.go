/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/workflows"
	"adhar-io/adhar/platform/workflows/durable"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Reads of durable runs: the console's read routes, as the caller (§8.9).

func temporalNamespace(cmd *cobra.Command) (string, *clients, error) {
	if listAll && cmd == listCmd {
		return "", nil, errNeedsNamespace
	}
	c, err := connect(cmd)
	if err != nil {
		return "", nil, err
	}
	return c.namespaceOf(), c, nil
}

func runTemporalList(cmd *cobra.Command, _ []string) error {
	ns, c, err := temporalNamespace(cmd)
	if err != nil {
		return err
	}
	b, err := connectBFF(cmd)
	if err != nil {
		return err
	}
	scope := workflows.ScopeCanvas
	if listCode {
		scope = workflows.ScopeCode
	}
	f := workflows.RunFilter{Status: listStatus, Definition: listDefinition, Since: listSince}
	if f.Status == "" {
		f.Status = listPhase
	}
	if listMine {
		who, err := whoAmI(ctx(cmd), c.cs)
		if err != nil {
			return err
		}
		f.Submitter = who.Username
	}
	var runs []workflows.TemporalRun
	for {
		page, err := b.ListRuns(ctx(cmd), ns, scope, f)
		if err != nil {
			return err
		}
		runs = append(runs, page.Runs...)
		if page.NextPageToken == "" || (listLimit > 0 && len(runs) >= listLimit) {
			break
		}
		f.PageToken = page.NextPageToken
	}
	if listLimit > 0 && len(runs) > listLimit {
		runs = runs[:listLimit]
	}
	if machineReadable() {
		return printMachine(runs)
	}
	if len(runs) == 0 {
		say("%s", helpers.MutedStyle.Render(fmt.Sprintf("No durable %s runs in %s match.", scope, ns)))
		return nil
	}
	t := helpers.NewTable("RUN", "STATUS", "DEFINITION", "SUBMITTER", "STARTED", "WAITING FOR")
	for _, r := range runs {
		what := r.Definition
		if what == "" {
			what = r.Type
		}
		t.Row(workflows.TemporalRef{Namespace: ns, Scope: scope, WorkflowID: r.WorkflowID}.String(), r.Status, dash(what), dash(r.Submitter),
			dash(startedAgo(r.StartTime)), dash(strings.Join(r.Awaiting, ", ")))
	}
	_, _ = fmt.Fprintln(stdout, t.Render())
	return nil
}

func startedAgo(ts string) string {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ts
	}
	return since(t)
}

func runTemporalGet(cmd *cobra.Command, args []string) error {
	r, err := temporalRef(args[0])
	if err != nil {
		return err
	}
	b, err := connectBFF(cmd)
	if err != nil {
		return err
	}
	run, err := b.GetRun(ctx(cmd), r)
	if err != nil {
		return err
	}
	var state json.RawMessage
	if r.Scope == workflows.ScopeCanvas {
		// The frozen approvers and waiting signals (Query adhar.state, a read).
		state, _ = b.Query(ctx(cmd), r, durable.QueryState)
	}
	if machineReadable() {
		out := map[string]any{"run": run}
		if len(state) > 0 {
			out["state"] = state
		}
		return printMachine(out)
	}
	t := helpers.NewTable("FIELD", "VALUE")
	keys := make([]string, 0, len(run))
	for k := range run {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := run[k]
		switch v.(type) {
		case map[string]any, []any:
			b, _ := json.Marshal(v)
			t.Row(k, oneLine(string(b)))
		default:
			t.Row(k, fmt.Sprint(v))
		}
	}
	_, _ = fmt.Fprintln(stdout, t.Render())
	if len(state) > 0 {
		var s durable.State
		if json.Unmarshal(state, &s) == nil {
			for _, p := range s.PendingApprovals {
				say("waiting for approval at %s by %s", p.Node, strings.Join(p.Approvers, ", "))
			}
			for _, w := range s.WaitingSignals {
				say("waiting for signal %s", w)
			}
		}
	}
	return nil
}

// historyLine is one history event, as one line.
func historyLine(raw json.RawMessage) string {
	var e map[string]any
	if json.Unmarshal(raw, &e) != nil {
		return string(raw)
	}
	id, _ := e["eventId"].(string)
	typ, _ := e["eventType"].(string)
	typ = strings.TrimPrefix(typ, "EVENT_TYPE_")
	detail := ""
	for k, v := range e {
		if !strings.HasSuffix(k, "EventAttributes") {
			continue
		}
		if a, ok := v.(map[string]any); ok {
			for _, f := range []string{"activityId", "timerId", "signalName", "workflowId"} {
				if s, ok := a[f].(string); ok && s != "" {
					detail = s
				}
			}
		}
	}
	return strings.TrimSpace(fmt.Sprintf("%5s  %-40s %s", id, typ, detail))
}

var historyFollow bool

var temporalHistoryCmd = &cobra.Command{
	Use:   "history temporal:NS/SCOPE/WID[/RID] [--follow]",
	Short: "A durable run's event history (Temporal only)",
	Long: `history prints a durable run's Temporal history, one line per event, read
through the console as you. With --follow it streams new events until the run
closes. -o json prints the events as Temporal writes them.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := temporalRef(args[0])
		if err != nil {
			return err
		}
		b, err := connectBFF(cmd)
		if err != nil {
			return err
		}
		return b.History(ctx(cmd), r, historyFollow, func(e json.RawMessage) error {
			if machineReadable() {
				_, err := fmt.Fprintln(stdout, string(e))
				return err
			}
			_, err := fmt.Fprintln(stdout, historyLine(e))
			return err
		})
	},
}

func runTemporalWatch(cmd *cobra.Command, args []string) error {
	r, err := temporalRef(args[0])
	if err != nil {
		return err
	}
	b, err := connectBFF(cmd)
	if err != nil {
		return err
	}
	cx := ctx(cmd)
	if watchTimeout > 0 {
		var cancel context.CancelFunc
		cx, cancel = context.WithTimeout(cx, watchTimeout)
		defer cancel()
	}
	if err := b.History(cx, r, true, func(e json.RawMessage) error {
		_, err := fmt.Fprintln(stdout, historyLine(e))
		return err
	}); err != nil {
		return helpers.ExitCode(2, err)
	}
	run, err := b.GetRun(ctx(cmd), r)
	if err != nil {
		return helpers.ExitCode(2, err)
	}
	return statusExit(fmt.Sprint(run["status"]))
}

// statusExit maps a Temporal execution status to the watch exit codes.
func statusExit(status string) error {
	s := strings.ToUpper(strings.TrimPrefix(strings.ToUpper(status), "WORKFLOW_EXECUTION_STATUS_"))
	switch s {
	case "COMPLETED":
		return nil
	case "FAILED", "TIMED_OUT", "TIMEDOUT":
		return helpers.ExitCode(1, fmt.Errorf("run %s", strings.ToLower(s)))
	case "CANCELED", "CANCELLED", "TERMINATED":
		return helpers.ExitCode(4, fmt.Errorf("run %s", strings.ToLower(s)))
	}
	return helpers.ExitCode(2, fmt.Errorf("run is %s", status))
}

var temporalQueryCmd = &cobra.Command{
	Use:   "query temporal:NS/SCOPE/WID NAME",
	Short: "Ask a durable run a query (Temporal only; a read)",
	Long: `query runs a Temporal Query on a durable run through the console, as you. A
canvas run answers adhar.state: the nodes so far, the approvals it waits for
with their frozen approvers, the signals it waits for and the compensation
stack. A code-first run answers the queries its worker declares.`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := temporalRef(args[0])
		if err != nil {
			return err
		}
		b, err := connectBFF(cmd)
		if err != nil {
			return err
		}
		out, err := b.Query(ctx(cmd), r, args[1])
		if err != nil {
			return err
		}
		var v any
		if json.Unmarshal(out, &v) != nil {
			v = string(out)
		}
		if outputFlag == "table" {
			outputFlag = "json"
		}
		return printMachine(v)
	},
}

var requestsPending bool

var temporalRequestsCmd = &cobra.Command{
	Use:   "requests",
	Short: "Durable-run request objects and what became of them",
}

var temporalRequestsListCmd = &cobra.Command{
	Use:   "list [-n NS] [--pending]",
	Short: "DurableRuns, DurableApprovals and DurableRunActions in a namespace, with their status",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns := c.namespaceOf()
		type row struct {
			Kind, Name, Phase, Reason, Actor, Message string
			Created                                   time.Time
		}
		var rows []row
		for _, k := range []struct {
			kind string
			list func() (*unstructured.UnstructuredList, error)
		}{
			{"DurableRun", func() (*unstructured.UnstructuredList, error) {
				return c.dc.Resource(durable.GVRDurableRun).Namespace(ns).List(ctx(cmd), metav1.ListOptions{})
			}},
			{"DurableApproval", func() (*unstructured.UnstructuredList, error) {
				return c.dc.Resource(durable.GVRDurableApproval).Namespace(ns).List(ctx(cmd), metav1.ListOptions{})
			}},
			{"DurableRunAction", func() (*unstructured.UnstructuredList, error) {
				return c.dc.Resource(durable.GVRDurableRunAction).Namespace(ns).List(ctx(cmd), metav1.ListOptions{})
			}},
		} {
			l, err := k.list()
			if err != nil {
				return kubeErr(err, strings.ToLower(k.kind)+"s", ns, "")
			}
			for i := range l.Items {
				u := &l.Items[i]
				p, reason, msg := requestPhase(u)
				if requestsPending && decided(p) {
					continue
				}
				actor, _, _ := unstructured.NestedString(u.Object, "spec", "actor", "username")
				rows = append(rows, row{k.kind, u.GetName(), p, reason, actor, msg, u.GetCreationTimestamp().Time})
			}
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].Created.After(rows[j].Created) })
		if machineReadable() {
			return printMachine(rows)
		}
		if len(rows) == 0 {
			say("%s", helpers.MutedStyle.Render("No durable requests in "+ns+"."))
			return nil
		}
		t := helpers.NewTable("KIND", "NAME", "PHASE", "REASON", "ACTOR", "AGE", "MESSAGE")
		for _, r := range rows {
			p := r.Phase
			if p == "" {
				p = durable.PhasePending
			}
			t.Row(r.Kind, r.Name, p, dash(r.Reason), dash(r.Actor), since(r.Created), dash(oneLine(r.Message)))
		}
		_, _ = fmt.Fprintln(stdout, t.Render())
		return nil
	},
}

var temporalWorkerCmd = &cobra.Command{
	Use:   "worker",
	Short: "Code-first durable workers (DurableWorker) and their task queues",
}

var temporalWorkerListCmd = &cobra.Command{
	Use:   "list [-n NS]",
	Short: "The DurableWorkers of a namespace, the types they declare and their task-queue pollers",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns := c.namespaceOf()
		l, err := c.dc.Resource(durable.GVRDurableWorker).Namespace(ns).List(ctx(cmd), metav1.ListOptions{})
		if err != nil {
			return kubeErr(err, "durableworkers", ns, "")
		}
		if machineReadable() {
			return printMachine(l.Items)
		}
		if len(l.Items) == 0 {
			say("%s", helpers.MutedStyle.Render("No DurableWorkers in "+ns+"."))
			return nil
		}
		b, berr := connectBFF(cmd) // pollers are optional: the list stands without them
		t := helpers.NewTable("WORKER", "TASK QUEUE", "WORKFLOW TYPES", "POLLERS", "READY")
		for _, u := range l.Items {
			queue, _, _ := unstructured.NestedString(u.Object, "spec", "taskQueue")
			var types []string
			cat, _, _ := unstructured.NestedSlice(u.Object, "status", "catalog", "workflows")
			for _, w := range cat {
				if m, ok := w.(map[string]any); ok {
					types = append(types, fmt.Sprint(m["type"]))
				}
			}
			pollers := "-"
			if berr == nil && queue != "" {
				if q, err := b.TaskQueue(ctx(cmd), ns, workflows.ScopeCode, queue); err == nil {
					if p, ok := q["pollers"].([]any); ok {
						pollers = fmt.Sprint(len(p))
					}
				}
			}
			t.Row(u.GetName(), dash(queue), dash(strings.Join(types, ", ")), pollers, readyOf(&u))
		}
		_, _ = fmt.Fprintln(stdout, t.Render())
		return nil
	},
}

func readyOf(u *unstructured.Unstructured) string {
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		if m, ok := c.(map[string]any); ok && m["type"] == "Ready" {
			return fmt.Sprint(m["status"])
		}
	}
	return "-"
}

// Durable schedules hang off the existing `cron` verb, whose aliases are
// `schedule`/`schedules` (§8.10: `schedule list [--engine …] | get ID |
// trigger ID`). They are declared in Git, in their DurableWorkflow's
// spec.schedules, and reconciled by the namespace's interpreter as Temporal
// Schedules adhar-<definition>-<schedule>: read-only here; to change one,
// change the definition. "trigger" starts a run of the definition now, as you.

// runTemporalScheduleList is `cron list --engine temporal`.
func runTemporalScheduleList(cmd *cobra.Command, _ []string) error {
	c, err := connect(cmd)
	if err != nil {
		return err
	}
	b, err := connectBFF(cmd)
	if err != nil {
		return err
	}
	ss, err := b.Schedules(ctx(cmd), c.namespaceOf())
	if err != nil {
		return err
	}
	if machineReadable() {
		return printMachine(ss)
	}
	if len(ss) == 0 {
		say("%s", helpers.MutedStyle.Render("No durable schedules in "+c.namespaceOf()+"."))
		return nil
	}
	t := helpers.NewTable("SCHEDULE", "PAUSED", "NEXT", "RECENT")
	for _, s := range ss {
		t.Row(dash(fmt.Sprint(s["scheduleId"])), dash(fmt.Sprint(s["paused"])), dash(fmt.Sprint(s["nextActionTime"])), dash(fmt.Sprint(s["recentAction"])))
	}
	_, _ = fmt.Fprintln(stdout, t.Render())
	return nil
}

// `cron get` is engine-aware like `cron list`: a CronWorkflow by default, a
// durable schedule (adhar-<definition>-<schedule>) with --engine temporal.
var temporalScheduleGetCmd = &cobra.Command{
	Use:   "get NAME|ID [-n NS] [--engine argo|temporal]",
	Short: "One schedule: a CronWorkflow (argo, default) or a durable schedule (--engine temporal)",
	Args:  cobra.ExactArgs(1),
	RunE:  runArgoCronGet,
}

// runTemporalScheduleGet is `cron get --engine temporal`: one durable
// schedule, as Temporal describes it.
func runTemporalScheduleGet(cmd *cobra.Command, args []string) error {
	c, err := connect(cmd)
	if err != nil {
		return err
	}
	b, err := connectBFF(cmd)
	if err != nil {
		return err
	}
	s, err := b.Schedule(ctx(cmd), c.namespaceOf(), args[0])
	if err != nil {
		return err
	}
	if outputFlag == "table" {
		outputFlag = "yaml"
	}
	return printMachine(s)
}

func init() {
	temporalHistoryCmd.Flags().BoolVar(&historyFollow, "follow", false, "Stream new events until the run closes")
	temporalRequestsListCmd.Flags().BoolVar(&requestsPending, "pending", false, "Only requests the interpreter has not acted on")
	temporalRequestsCmd.AddCommand(temporalRequestsListCmd)
	temporalWorkerCmd.AddCommand(temporalWorkerListCmd)
	addFlag(cronListCmd, "engine", func() {
		cronListCmd.Flags().StringVar(&engineFlag, "engine", "", "argo or temporal (default argo)")
	})
	wrapEngine(cronListCmd, runTemporalScheduleList)
	addFlag(temporalScheduleGetCmd, "engine", func() {
		temporalScheduleGetCmd.Flags().StringVar(&engineFlag, "engine", "", "argo or temporal (default argo)")
	})
	wrapEngine(temporalScheduleGetCmd, runTemporalScheduleGet)
	cronCmd.AddCommand(temporalScheduleGetCmd, temporalScheduleTriggerCmd)
	WorkflowCmd.AddCommand(temporalHistoryCmd, temporalQueryCmd, temporalRequestsCmd, temporalWorkerCmd)
}
