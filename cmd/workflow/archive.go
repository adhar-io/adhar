/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"fmt"
	"strings"
	"time"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/workflows"

	"github.com/spf13/cobra"
)

var (
	archiveSince    string
	archiveTemplate string
	archivePhase    string
	archiveLimit    int
	archiveContinue string
)

var archiveCmd = &cobra.Command{
	Use:   "archive",
	Short: "Read finished runs from argo-server's archive",
	Long: `Finished runs are archived for 60 days; the live objects are deleted a day after
success and three days after a failure. The archive is served by argo-server,
which the CLI asks through the console with your platform sign-in, ONE
namespace at a time: the console checks that you may list runs there, never
forwards a field selector, and a run is shown only from the namespace it
belongs to.`,
}

var archiveListCmd = &cobra.Command{
	Use:   "list [-n NS] [--since 7d]",
	Short: "List archived runs of a namespace",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := checkOutput(); err != nil {
			return err
		}
		labels := map[string]string{}
		if archiveTemplate != "" {
			labels[workflows.LabelWorkflowTemplate] = archiveTemplate
		}
		if archivePhase != "" {
			p, ok := argoPhases[strings.ToLower(archivePhase)]
			if !ok {
				return fmt.Errorf("--phase %q: expected Succeeded, Failed or Error", archivePhase)
			}
			labels[workflows.LabelPhase] = p
		}
		var window time.Duration
		if archiveSince != "" {
			var err error
			if window, err = parseSince(archiveSince); err != nil {
				return err
			}
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns := c.namespaceOf()
		a, err := c.argoGate(ctx(cmd))
		if err != nil {
			return c.argoFail(ctx(cmd), err)
		}
		q := workflows.ArchiveQuery{Namespace: ns, Labels: labels, Limit: archiveLimit, Continue: archiveContinue}
		if window > 0 {
			q.Since = now().Add(-window)
		}
		items, cont, err := a.ArchiveList(ctx(cmd), q)
		if err != nil {
			return c.argoFail(ctx(cmd), fmt.Errorf("reading the archive of %s: %w", ns, err))
		}
		var rows []workflows.Summary
		for i := range items {
			s := workflows.Summarize(&items[i])
			s.Archived = true
			if window > 0 && now().Sub(s.Created) > window {
				continue
			}
			rows = append(rows, s)
		}
		if machineReadable() {
			return printMachine(map[string]interface{}{"items": rows, "continue": cont})
		}
		if len(rows) == 0 {
			say("%s", helpers.MutedStyle.Render("No archived runs in "+ns+" match."))
			return nil
		}
		t := helpers.NewTable("NAME", "UID", "STATE", "FROM", "STARTED", "DURATION")
		for _, r := range rows {
			started := "—"
			if !r.StartedAt.IsZero() {
				started = r.StartedAt.Local().Format("2006-01-02 15:04")
			}
			t.Row(r.Name, r.UID, stateCell(r.State), dash(r.From), started, runDuration(r))
		}
		_, _ = fmt.Fprintln(stdout, t.Render())
		if cont != "" {
			say("%s", helpers.MutedStyle.Render("More: --continue "+cont))
		}
		return nil
	},
}

var archiveGetCmd = &cobra.Command{
	Use:   "get <uid> [-n NS]",
	Short: "Show an archived run as a tree",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if outputFlag != "tree" {
			if err := checkOutput(); err != nil {
				return err
			}
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns, uid := parseRef(args[0], c.namespaceOf())
		a, err := c.argoGate(ctx(cmd))
		if err != nil {
			return c.argoFail(ctx(cmd), err)
		}
		wf, err := a.ArchiveGet(ctx(cmd), ns, uid)
		if err != nil {
			return c.argoFail(ctx(cmd), fmt.Errorf("reading archived run %s in %s: %w", uid, ns, err))
		}
		if machineReadable() {
			return printMachine(hydrated(wf).Object)
		}
		_, _ = fmt.Fprintln(stdout, renderRun(wf))
		return nil
	},
}

var (
	archiveRetryRestartSuccessful bool
	archiveRetryNodeSelector      string
	archiveRetryParams            []string
	archiveResubmitMemoized       bool
	archiveResubmitParams         []string
)

var archiveRetryCmd = &cobra.Command{
	Use:   "retry <uid> [-n NS]",
	Short: "Retry an archived run whose live object is gone",
	Long: `Retry a finished run from the archive, the console's History → Retry: argo-server
re-creates the run under its old name and re-runs the steps that failed. The
archived run must belong to the namespace you name (it is read first, as you),
and argo-server refuses while a live run of that name still exists — retry that
one with ` + "`adhar workflow retry`" + ` instead.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkOutput(); err != nil {
			return err
		}
		params, err := workflows.ParseParams(archiveRetryParams)
		if err != nil {
			return err
		}
		if archiveRetryRestartSuccessful && archiveRetryNodeSelector == "" {
			return fmt.Errorf("--restart-successful re-runs the succeeded steps --node-field-selector names; give one")
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns, uid := parseRef(args[0], c.namespaceOf())
		a, err := c.argoGate(ctx(cmd))
		if err != nil {
			return c.argoFail(ctx(cmd), err)
		}
		o := workflows.RetryOptions{RestartSuccessful: archiveRetryRestartSuccessful, NodeFieldSelector: archiveRetryNodeSelector, Parameters: params}
		if o.NodeFieldSelector != "" {
			// The selector is resolved against the archived run's own steps.
			prev, err := a.ArchiveGet(ctx(cmd), ns, uid)
			if err != nil {
				return c.argoFail(ctx(cmd), fmt.Errorf("reading archived run %s in %s: %w", uid, ns, err))
			}
			if o, err = byNodeID(prev, o); err != nil {
				return err
			}
		}
		r, err := a.ArchiveRetry(ctx(cmd), ns, uid, o)
		if err != nil {
			return c.argoFail(ctx(cmd), fmt.Errorf("retrying archived run %s in %s: %w", uid, ns, err))
		}
		wf := c.reread(ctx(cmd), r)
		if machineReadable() {
			return printMachine(workflows.Summarize(wf))
		}
		say("Retrying archived run %s as %s/%s.", uid, wf.GetNamespace(), wf.GetName())
		say("  adhar workflow watch %s/%s", wf.GetNamespace(), wf.GetName())
		return nil
	},
}

var archiveResubmitCmd = &cobra.Command{
	Use:   "resubmit <uid> [-n NS] [--memoized] [-p key=value]...",
	Short: "Start a new run from an archived one",
	Long: `Start a NEW run from what an archived run was started from, with its arguments
(each -p overrides one) — the console's History → Resubmit. The archived run
must belong to the namespace you name. --memoized reuses the cached outputs of
steps that declare memoization.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkOutput(); err != nil {
			return err
		}
		params, err := workflows.ParseParams(archiveResubmitParams)
		if err != nil {
			return err
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns, uid := parseRef(args[0], c.namespaceOf())
		a, err := c.argoGate(ctx(cmd))
		if err != nil {
			return c.argoFail(ctx(cmd), err)
		}
		r, err := a.ArchiveResubmit(ctx(cmd), ns, uid, archiveResubmitMemoized, params)
		if err != nil {
			return c.argoFail(ctx(cmd), fmt.Errorf("resubmitting archived run %s in %s: %w", uid, ns, err))
		}
		wf := c.reread(ctx(cmd), r)
		if machineReadable() {
			return printMachine(workflows.Summarize(wf))
		}
		warn(wf)
		say("Resubmitted archived run %s as %s/%s.", uid, wf.GetNamespace(), wf.GetName())
		say("  adhar workflow watch %s/%s", wf.GetNamespace(), wf.GetName())
		return nil
	},
}

func init() {
	archiveRetryCmd.Flags().BoolVar(&archiveRetryRestartSuccessful, "restart-successful", false, "Also re-run succeeded steps matching --node-field-selector")
	archiveRetryCmd.Flags().StringVar(&archiveRetryNodeSelector, "node-field-selector", "", "Which steps to re-run (e.g. templateName=deploy)")
	archiveRetryCmd.Flags().StringArrayVarP(&archiveRetryParams, "parameter", "p", nil, "Override a global parameter, key=value (repeatable)")
	archiveResubmitCmd.Flags().BoolVar(&archiveResubmitMemoized, "memoized", false, "Reuse memoized step outputs")
	archiveResubmitCmd.Flags().StringArrayVarP(&archiveResubmitParams, "parameter", "p", nil, "Override a parameter, key=value (repeatable)")
	archiveCmd.AddCommand(archiveRetryCmd, archiveResubmitCmd)
}

func init() {
	archiveListCmd.Flags().StringVar(&archiveSince, "since", "", "Only runs created within this window (e.g. 7d)")
	archiveListCmd.Flags().StringVar(&archiveTemplate, "template", "", "Only runs of this WorkflowTemplate")
	archiveListCmd.Flags().StringVar(&archivePhase, "phase", "", "Only runs that ended Succeeded, Failed or Error")
	archiveListCmd.Flags().IntVar(&archiveLimit, "limit", 50, "At most this many runs (≤ 100)")
	archiveListCmd.Flags().StringVar(&archiveContinue, "continue", "", "Continue a previous listing")
	archiveCmd.AddCommand(archiveListCmd, archiveGetCmd)
}
