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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

var cronAll bool

var cronCmd = &cobra.Command{
	Use:     "cron",
	Aliases: []string{"crons", "schedule", "schedules"},
	Short:   "List, suspend and resume workflow schedules (CronWorkflows)",
	Long: `Schedules are CronWorkflows declared in Git. This lists them and pauses or
resumes one without a commit (spec.suspend), as the console's Schedules page
does. A run of a schedule right now is ` + "`adhar workflow submit --from cron/NAME`" + `.`,
}

var cronListCmd = &cobra.Command{
	Use:     "list [-n NS | -A]",
	Aliases: []string{"ls"},
	Short:   "List schedules",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := checkOutput(); err != nil {
			return err
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns := c.namespaceOf()
		if cronAll {
			ns = ""
		}
		rows, err := listCrons(ctx(cmd), c, ns)
		if err != nil {
			return err
		}
		if machineReadable() {
			return printMachine(rows)
		}
		if len(rows) == 0 {
			say("%s", helpers.MutedStyle.Render("No schedules here."))
			return nil
		}
		h := []string{"NAME", "SCHEDULES", "TIMEZONE", "STATE", "RUNS", "LAST RUN", "FROM"}
		if ns == "" {
			h = append([]string{"NAMESPACE"}, h...)
		}
		t := helpers.NewTable(h...)
		for _, r := range rows {
			state := helpers.StateReady("Active")
			if r.Suspended {
				state = helpers.StateDisabled("Suspended")
			}
			runs := fmt.Sprintf("%d active · %d ok · %d failed", r.Active, r.Succeeded, r.Failed)
			last := "—"
			if !r.LastScheduled.IsZero() {
				last = since(r.LastScheduled) + " ago"
			}
			cells := []string{r.Name, strings.Join(r.Schedules, "; "), dash(r.TimeZone), state, runs, last, dash(r.From)}
			if ns == "" {
				cells = append([]string{r.Namespace}, cells...)
			}
			t.Row(cells...)
		}
		_, _ = fmt.Fprintln(stdout, t.Render())
		return nil
	},
}

var cronSuspendCmd = &cobra.Command{
	Use:   "suspend <cron>",
	Short: "Pause a schedule (no new runs start)",
	Args:  cobra.ExactArgs(1),
	RunE:  func(cmd *cobra.Command, args []string) error { return cronSuspend(cmd, args[0], true) },
}

var cronResumeCmd = &cobra.Command{
	Use:   "resume <cron>",
	Short: "Resume a paused schedule",
	Args:  cobra.ExactArgs(1),
	RunE:  func(cmd *cobra.Command, args []string) error { return cronSuspend(cmd, args[0], false) },
}

func init() {
	cronListCmd.Flags().BoolVarP(&cronAll, "all-namespaces", "A", false, "Schedules in every namespace you can read")
	cronCmd.AddCommand(cronListCmd, cronSuspendCmd, cronResumeCmd)
}

// CronRow is one schedule as listed.
type CronRow struct {
	Namespace     string    `json:"namespace"`
	Name          string    `json:"name"`
	Schedules     []string  `json:"schedules"`
	TimeZone      string    `json:"timezone,omitempty"`
	Suspended     bool      `json:"suspended"`
	Active        int       `json:"active"`
	Succeeded     int64     `json:"succeeded"`
	Failed        int64     `json:"failed"`
	LastScheduled time.Time `json:"lastScheduled,omitempty"`
	From          string    `json:"from,omitempty"`
}

func listCrons(c context.Context, cl *clients, ns string) ([]CronRow, error) {
	list, err := cl.dc.Resource(workflows.CronWorkflowGVR).Namespace(ns).List(c, metav1.ListOptions{})
	if err != nil {
		return nil, kubeErr(err, "schedules", dash(ns), "")
	}
	var rows []CronRow
	for i := range list.Items {
		rows = append(rows, cronRowOf(&list.Items[i]))
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Namespace != rows[j].Namespace {
			return rows[i].Namespace < rows[j].Namespace
		}
		return rows[i].Name < rows[j].Name
	})
	return rows, nil
}

// cronRowOf reads a CronWorkflow. v4 has only spec.schedules; a v3 object
// with the removed singular spec.schedule is still shown, not dropped.
func cronRowOf(u *unstructured.Unstructured) CronRow {
	r := CronRow{Namespace: u.GetNamespace(), Name: u.GetName()}
	r.Schedules, _, _ = unstructured.NestedStringSlice(u.Object, "spec", "schedules")
	if len(r.Schedules) == 0 {
		if s, _, _ := unstructured.NestedString(u.Object, "spec", "schedule"); s != "" {
			r.Schedules = []string{s}
		}
	}
	r.TimeZone, _, _ = unstructured.NestedString(u.Object, "spec", "timezone")
	r.Suspended, _, _ = unstructured.NestedBool(u.Object, "spec", "suspend")
	active, _, _ := unstructured.NestedSlice(u.Object, "status", "active")
	r.Active = len(active)
	r.Succeeded, _, _ = unstructured.NestedInt64(u.Object, "status", "succeeded")
	r.Failed, _, _ = unstructured.NestedInt64(u.Object, "status", "failed")
	if s, _, _ := unstructured.NestedString(u.Object, "status", "lastScheduledTime"); s != "" {
		r.LastScheduled, _ = time.Parse(time.RFC3339, s)
	}
	if ref, ok, _ := unstructured.NestedMap(u.Object, "spec", "workflowSpec", "workflowTemplateRef"); ok {
		name, _ := ref["name"].(string)
		if cs, _ := ref["clusterScope"].(bool); cs {
			r.From = "cluster-template/" + name
		} else {
			r.From = "template/" + name
		}
	}
	return r
}

func cronSuspend(cmd *cobra.Command, ref string, suspend bool) error {
	if err := checkOutput(); err != nil {
		return err
	}
	c, err := connect(cmd)
	if err != nil {
		return err
	}
	ns, name := parseRef(ref, c.namespaceOf())
	row, err := setCronSuspended(ctx(cmd), c, ns, name, suspend)
	if err != nil {
		return err
	}
	if machineReadable() {
		return printMachine(row)
	}
	if suspend {
		say("Suspended schedule %s/%s; no new run starts until `adhar workflow cron resume %s/%s`.", ns, name, ns, name)
	} else {
		say("Resumed schedule %s/%s.", ns, name)
	}
	return nil
}

func setCronSuspended(c context.Context, cl *clients, ns, name string, suspend bool) (CronRow, error) {
	patch := `{"spec":{"suspend":true}}`
	if !suspend {
		patch = `{"spec":{"suspend":false}}`
	}
	out, err := cl.dc.Resource(workflows.CronWorkflowGVR).Namespace(ns).Patch(c, name, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return CronRow{}, kubeErr(err, "schedule", ns, name)
		}
		return CronRow{}, fmt.Errorf("updating schedule %s/%s: %w", ns, name, err)
	}
	return cronRowOf(out), nil
}
