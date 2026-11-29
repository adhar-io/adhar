/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"context"
	"fmt"
	"time"

	"adhar-io/adhar/platform/workflows"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var (
	submitFrom    string
	submitParams  []string
	submitWait    bool
	submitWatch   bool
	submitTimeout time.Duration
)

var submitCmd = &cobra.Command{
	Use:   "submit --from template/NAME|cluster-template/NAME|cron/NAME [-p key=value]...",
	Short: "Start a run from a saved template or schedule",
	Long: `Start a run from a WorkflowTemplate (template/NAME, or just NAME), a platform
ClusterWorkflowTemplate (cluster-template/NAME) or a CronWorkflow (cron/NAME,
run now with its own spec).

The run REFERENCES the template; it never copies it in and never chooses the
service account its pods run as — the template's or the namespace's
adhar-workflow applies. Parameters the template does not declare, and values
outside a declared enum, are refused before anything is created. Who submitted
the run is recorded by the platform's admission policy, not by this command.

--wait waits for the run to end and exits with its outcome (0 succeeded,
1 failed, 2 error, 4 stopped); --watch does the same with the live tree.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := checkOutput(); err != nil {
			return err
		}
		if submitFrom == "" {
			return fmt.Errorf("--from is required: template/NAME, cluster-template/NAME or cron/NAME")
		}
		src, err := workflows.ParseSource(submitFrom)
		if err != nil {
			return err
		}
		params, err := workflows.ParseParams(submitParams)
		if err != nil {
			return err
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns := c.namespaceOf()
		created, err := submit(ctx(cmd), c, ns, src, params)
		if err != nil {
			return err
		}
		if !submitWait && !submitWatch {
			if machineReadable() {
				return printMachine(workflows.Summarize(created))
			}
			say("Submitted %s/%s from %s", created.GetNamespace(), created.GetName(), src)
			say("  adhar workflow watch %s/%s", created.GetNamespace(), created.GetName())
			return nil
		}
		if !machineReadable() {
			say("Submitted %s/%s from %s", created.GetNamespace(), created.GetName(), src)
		}
		wf, err := follow(ctx(cmd), c, created.GetNamespace(), created.GetName(), submitWatch, submitTimeout)
		if err != nil {
			return err
		}
		return outcome(wf)
	},
}

func init() {
	submitCmd.Flags().StringVar(&submitFrom, "from", "", "What to run: template/NAME, cluster-template/NAME or cron/NAME")
	submitCmd.Flags().StringArrayVarP(&submitParams, "parameter", "p", nil, "A parameter, key=value (repeatable)")
	submitCmd.Flags().BoolVar(&submitWait, "wait", false, "Wait for the run to end and exit with its outcome")
	submitCmd.Flags().BoolVar(&submitWatch, "watch", false, "Follow the run live until it ends")
	submitCmd.Flags().DurationVar(&submitTimeout, "timeout", 0, "With --wait/--watch: give up after this long")
}

// submit reads the source as the caller and creates the run.
func submit(c context.Context, cl *clients, ns string, src workflows.Source, params map[string]string) (*unstructured.Unstructured, error) {
	ri := cl.dc.Resource(gvrFor(src.Kind))
	var source *unstructured.Unstructured
	var err error
	if src.Kind == "cluster-template" {
		source, err = ri.Get(c, src.Name, metav1.GetOptions{})
	} else {
		source, err = ri.Namespace(ns).Get(c, src.Name, metav1.GetOptions{})
	}
	if err != nil {
		if apierrors.IsNotFound(err) && !isNoKind(err) {
			return nil, fmt.Errorf("%s was not found in %s (name the namespace with -n; `adhar workflow cron list` lists the schedules)", src, ns)
		}
		return nil, kubeErr(err, src.Kind, ns, src.Name)
	}
	wf, err := workflows.BuildSubmission(src, ns, source, params)
	if err != nil {
		return nil, err
	}
	created, err := cl.dc.Resource(workflows.WorkflowGVR).Namespace(ns).Create(c, wf, metav1.CreateOptions{})
	if err != nil {
		if apierrors.IsForbidden(err) {
			return nil, fmt.Errorf("the run was refused: %w", err)
		}
		return nil, fmt.Errorf("creating the run: %w", err)
	}
	return created, nil
}
