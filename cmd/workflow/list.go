/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/workflows"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var (
	listAll      bool
	listTemplate string
	listPhase    string
	listMine     bool
	listArchived bool
	listLimit    int
	listSince    string
)

var listCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List runs",
	Long: `List workflow runs, newest first.

--phase takes Argo's phases (Pending, Running, Succeeded, Failed, Error) and the
states this CLI adds: Waiting (a suspend node waits for a decision),
Suspended, Stopped and Terminated. --mine keeps the runs the platform recorded
as submitted by you (adhar.io/submitted-by, stamped by admission, not by a
client). --archived adds finished runs from argo-server's archive, which keeps
them 60 days after the live objects are gone; it reads one namespace at a time.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := checkOutput(); err != nil {
			return err
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns := c.namespaceOf()
		if listAll {
			ns = ""
		}
		var window time.Duration
		if listSince != "" {
			if window, err = parseSince(listSince); err != nil {
				return err
			}
		}
		rows, err := listRuns(ctx(cmd), c, ns, window)
		if err != nil {
			return err
		}
		if machineReadable() {
			return printMachine(rows)
		}
		if len(rows) == 0 {
			where := "in " + ns
			if ns == "" {
				where = "in any namespace you can read"
			}
			say("%s", helpers.MutedStyle.Render("No runs "+where+" match."))
			return nil
		}
		t := helpers.NewTable(listHeaders(ns == "")...)
		for _, r := range rows {
			cells := []string{r.Name, stateCell(r.State), dash(r.From), dash(r.Progress), since(r.Created), runDuration(r), dash(oneLine(r.Message))}
			if r.Archived {
				cells[0] += " (archived)"
			}
			if ns == "" {
				cells = append([]string{r.Namespace}, cells...)
			}
			t.Row(cells...)
		}
		_, _ = fmt.Fprintln(stdout, t.Render())
		return nil
	},
}

func init() {
	listCmd.Flags().BoolVarP(&listAll, "all-namespaces", "A", false, "Runs in every namespace you can read")
	listCmd.Flags().StringVar(&listTemplate, "template", "", "Only runs of this WorkflowTemplate")
	listCmd.Flags().StringVar(&listPhase, "phase", "", "Only runs in this phase or state")
	listCmd.Flags().BoolVar(&listMine, "mine", false, "Only runs you submitted")
	listCmd.Flags().BoolVar(&listArchived, "archived", false, "Include archived runs (one namespace)")
	listCmd.Flags().IntVar(&listLimit, "limit", 200, "At most this many runs, newest first (0: all)")
	listCmd.Flags().StringVar(&listSince, "since", "", "Only runs created within this window (e.g. 2h, 7d)")
}

func listHeaders(allNamespaces bool) []string {
	h := []string{"NAME", "STATE", "FROM", "PROGRESS", "AGE", "DURATION", "MESSAGE"}
	if allNamespaces {
		h = append([]string{"NAMESPACE"}, h...)
	}
	return h
}

// argoPhases are the values Argo writes to the phase label.
var argoPhases = map[string]string{
	"pending": workflows.PhasePending, "running": workflows.PhaseRunning,
	"succeeded": workflows.PhaseSucceeded, "failed": workflows.PhaseFailed, "error": workflows.PhaseError,
}

// cliStates are the states that refine a phase and are filtered client side.
var cliStates = map[string]workflows.State{
	"waiting": workflows.StateWaiting, "suspended": workflows.StateSuspended,
	"stopped": workflows.StateStopped, "terminated": workflows.StateTerminated,
}

// listRuns reads, filters and orders the runs the flags ask for.
func listRuns(c context.Context, cl *clients, namespace string, window time.Duration) ([]workflows.Summary, error) {
	labels := map[string]string{}
	if listTemplate != "" {
		labels[workflows.LabelWorkflowTemplate] = listTemplate
	}
	var wantState workflows.State
	if listPhase != "" {
		p := strings.ToLower(listPhase)
		if phase, ok := argoPhases[p]; ok {
			labels[workflows.LabelPhase] = phase
		} else if s, ok := cliStates[p]; ok {
			wantState = s
		} else {
			return nil, fmt.Errorf("--phase %q: expected Pending, Running, Succeeded, Failed, Error, Waiting, Suspended, Stopped or Terminated", listPhase)
		}
	}
	if listArchived && namespace == "" {
		return nil, fmt.Errorf("--archived reads one namespace at a time (the archive is pinned per namespace); drop -A and name it with -n")
	}
	var me string
	if listMine {
		who, err := whoAmI(c, cl.cs)
		if err != nil {
			return nil, err
		}
		me = who.Username
	}
	// Every page is read before anything is cut: the API server returns
	// objects in key (name) order, not newest first, so a limit sent with the
	// request would keep the alphabetically first runs and drop the newest —
	// and the client-side filters (state, --mine, --since) would then search
	// only that arbitrary slice. Run objects are bounded by TTL and
	// retentionPolicy (INV-5); maxListed only stops a runaway.
	var rows []workflows.Summary
	seen := map[string]bool{}
	opts := metav1.ListOptions{LabelSelector: workflows.LabelSelector(labels), Limit: listPage}
	for {
		list, err := cl.dc.Resource(workflows.WorkflowGVR).Namespace(namespace).List(c, opts)
		if err != nil {
			if apierrors.IsForbidden(err) && namespace == "" {
				return nil, fmt.Errorf("you may not list runs in every namespace; name yours with -n (%w)", err)
			}
			return nil, kubeErr(err, "runs", dash(namespace), "")
		}
		for i := range list.Items {
			s := workflows.Summarize(&list.Items[i])
			seen[s.UID] = true
			rows = append(rows, s)
		}
		opts.Continue = list.GetContinue()
		if opts.Continue == "" || len(rows) >= maxListed {
			break
		}
	}
	if listArchived {
		a, err := cl.argoServer()
		if err != nil {
			return nil, cl.argoFail(c, err)
		}
		items, _, err := a.ArchiveList(c, workflows.ArchiveQuery{Namespace: namespace, Labels: labels, Limit: 100})
		if err != nil {
			return nil, cl.argoFail(c, fmt.Errorf("reading the archive: %w", err))
		}
		for i := range items {
			s := workflows.Summarize(&items[i])
			if s.UID != "" && seen[s.UID] {
				continue // still live: the live object is the fresher copy
			}
			s.Archived = true
			rows = append(rows, s)
		}
	}
	out := rows[:0]
	for _, r := range rows {
		if wantState != "" && r.State != wantState {
			continue
		}
		if me != "" && r.SubmittedBy != me {
			continue
		}
		if window > 0 && now().Sub(r.Created) > window {
			continue
		}
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.After(out[j].Created)
		}
		return out[i].Name < out[j].Name
	})
	if listLimit > 0 && len(out) > listLimit {
		out = out[:listLimit]
	}
	return out, nil
}

// listPage is how many runs one list request asks for; maxListed bounds how
// many are read in all.
var (
	listPage  int64 = 250
	maxListed       = 5000
)

// parseSince reads 30m, 12h or 7d.
func parseSince(s string) (time.Duration, error) {
	if strings.HasSuffix(s, "d") {
		var n int
		if _, err := fmt.Sscanf(strings.TrimSuffix(s, "d"), "%d", &n); err != nil || n <= 0 {
			return 0, fmt.Errorf("--since %q: expected a duration such as 30m, 12h or 7d", s)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("--since %q: expected a duration such as 30m, 12h or 7d", s)
	}
	return d, nil
}

func oneLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i] + " …"
	}
	return s
}
