/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"context"
	"fmt"

	"adhar-io/adhar/platform/workflows"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var (
	retryRestartSuccessful bool
	retryNodeSelector      string
	retryParams            []string

	resubmitMemoized bool
	resubmitParams   []string
)

var retryCmd = &cobra.Command{
	Use:   "retry <run>",
	Short: "Retry a failed run in place (failed steps only, unless asked)",
	Long: `Retry a run that ended Failed or Error — including one that was stopped or
terminated: the same run object continues, re-running the steps that failed and
keeping the ones that succeeded. --restart-successful together with
--node-field-selector (for example templateName=deploy) re-runs succeeded steps
that match as well, and is how a succeeded run is retried. A run that has not
ended is refused. The selector names ONE step (id, name, displayName or
templateName); a selector matching several is refused with their ids.

argo-server serves this; the CLI asks the console for it with your platform
sign-in, and the console checks that you may update runs in the namespace.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkOutput(); err != nil {
			return err
		}
		params, err := workflows.ParseParams(retryParams)
		if err != nil {
			return err
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns, name := parseRef(args[0], c.namespaceOf())
		wf, err := retry(ctx(cmd), c, ns, name, workflows.RetryOptions{RestartSuccessful: retryRestartSuccessful, NodeFieldSelector: retryNodeSelector, Parameters: params})
		if err != nil {
			return err
		}
		if machineReadable() {
			return printMachine(workflows.Summarize(wf))
		}
		say("Retrying %s/%s.", ns, name)
		say("  adhar workflow watch %s/%s", ns, name)
		return nil
	},
}

var resubmitCmd = &cobra.Command{
	Use:   "resubmit <run>",
	Short: "Start a new run with the same source and arguments",
	Long: `Start a NEW run from what an earlier run was started from, with its arguments
(each -p overrides one), labelled as resubmitted from it. The earlier run is
untouched. --memoized reuses the cached outputs of steps that declare
memoization (the adhar-workflow-memo cache every environment namespace has);
only argo-server can do that, so the CLI asks the console for it with your
platform sign-in. The plain resubmit is a create made with your kubeconfig.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkOutput(); err != nil {
			return err
		}
		params, err := workflows.ParseParams(resubmitParams)
		if err != nil {
			return err
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns, name := parseRef(args[0], c.namespaceOf())
		wf, err := resubmit(ctx(cmd), c, ns, name, resubmitMemoized, params)
		if err != nil {
			return err
		}
		if machineReadable() {
			return printMachine(workflows.Summarize(wf))
		}
		warn(wf)
		say("Resubmitted %s/%s as %s.", ns, name, wf.GetName())
		say("  adhar workflow watch %s/%s", wf.GetNamespace(), wf.GetName())
		return nil
	},
}

func init() {
	retryCmd.Flags().BoolVar(&retryRestartSuccessful, "restart-successful", false, "Also re-run succeeded steps matching --node-field-selector")
	retryCmd.Flags().StringVar(&retryNodeSelector, "node-field-selector", "", "Which steps to re-run (e.g. templateName=deploy, displayName=build)")
	retryCmd.Flags().StringArrayVarP(&retryParams, "parameter", "p", nil, "Override a global parameter, key=value (repeatable)")
	resubmitCmd.Flags().BoolVar(&resubmitMemoized, "memoized", false, "Reuse memoized step outputs (through argo-server)")
	resubmitCmd.Flags().StringArrayVarP(&resubmitParams, "parameter", "p", nil, "Override a parameter, key=value (repeatable)")
}

func retry(c context.Context, cl *clients, ns, name string, o workflows.RetryOptions) (*unstructured.Unstructured, error) {
	if o.RestartSuccessful && o.NodeFieldSelector == "" {
		return nil, fmt.Errorf("--restart-successful re-runs the succeeded steps --node-field-selector names; give one")
	}
	wf, err := getRun(c, cl.dc, ns, name)
	if err != nil {
		return nil, err
	}
	if err := retryable(wf, o); err != nil {
		return nil, fmt.Errorf("%s/%s %w", ns, name, err)
	}
	if o, err = byNodeID(wf, o); err != nil {
		return nil, err
	}
	a, err := cl.argoGate(c)
	if err != nil {
		return nil, cl.argoFail(c, err)
	}
	out, err := a.Retry(c, ns, name, o)
	if err != nil {
		return nil, cl.argoFail(c, fmt.Errorf("retrying %s/%s: %w", ns, name, err))
	}
	return cl.reread(c, out), nil
}

// byNodeID resolves --node-field-selector against the run to the one step it
// names: the console retries a step by its id only.
func byNodeID(wf *unstructured.Unstructured, o workflows.RetryOptions) (workflows.RetryOptions, error) {
	if o.NodeFieldSelector == "" {
		return o, nil
	}
	nodes, err := workflows.Nodes(wf)
	if err != nil {
		return o, err
	}
	n, err := workflows.ResolveNodeSelector(nodes, o.NodeFieldSelector)
	if err != nil {
		return o, err
	}
	o.NodeFieldSelector = "id=" + n.ID
	return o, nil
}

// retryable is argo-server's own rule (v4.1.6 FormulateRetryWorkflow), read
// before the request so the answer names the run's state: phase Failed or
// Error — which includes a run someone stopped or terminated, since a retry
// clears spec.shutdown — or Succeeded when succeeded steps are re-run by
// --restart-successful with a selector. A run that has not ended is refused.
func retryable(wf *unstructured.Unstructured, o workflows.RetryOptions) error {
	phase, _, _ := unstructured.NestedString(wf.Object, "status", "phase")
	switch phase {
	case workflows.PhaseFailed, workflows.PhaseError:
		return nil
	case workflows.PhaseSucceeded:
		if o.RestartSuccessful && o.NodeFieldSelector != "" {
			return nil
		}
		return fmt.Errorf("succeeded; a succeeded run is retried only with --restart-successful and --node-field-selector naming the steps to re-run (resubmit starts a new run)")
	}
	return fmt.Errorf("is %s; only a run that has ended Failed or Error can be retried (stop it first, or resubmit to start a new run)", workflows.StateOf(wf))
}

func resubmit(c context.Context, cl *clients, ns, name string, memoized bool, params map[string]string) (*unstructured.Unstructured, error) {
	prev, err := getRun(c, cl.dc, ns, name)
	if err != nil {
		return nil, err
	}
	if memoized {
		a, err := cl.argoGate(c)
		if err != nil {
			return nil, cl.argoFail(c, err)
		}
		out, err := a.ResubmitMemoized(c, ns, name, params)
		if err != nil {
			return nil, cl.argoFail(c, fmt.Errorf("resubmitting %s/%s: %w", ns, name, err))
		}
		return cl.reread(c, out), nil
	}
	if err := checkResubmitParams(c, cl, prev, params); err != nil {
		return nil, err
	}
	next, err := workflows.BuildResubmission(prev, params)
	if err != nil {
		return nil, err
	}
	created, err := cl.dc.Resource(workflows.WorkflowGVR).Namespace(ns).Create(c, next, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("creating the resubmitted run: %w", err)
	}
	return created, nil
}

// checkResubmitParams reads the template a run references, as the caller, and
// refuses -p names it does not declare — the check submit makes, which the
// run's own spec cannot (it carries only the arguments it was given).
func checkResubmitParams(c context.Context, cl *clients, prev *unstructured.Unstructured, params map[string]string) error {
	ref, ok, _ := unstructured.NestedMap(prev.Object, "spec", "workflowTemplateRef")
	if !ok || len(params) == 0 {
		return nil
	}
	name, _ := ref["name"].(string)
	if name == "" {
		return nil
	}
	var t *unstructured.Unstructured
	var err error
	if cs, _ := ref["clusterScope"].(bool); cs {
		t, err = cl.dc.Resource(workflows.ClusterWorkflowTemplateGVR).Get(c, name, metav1.GetOptions{})
	} else {
		t, err = cl.dc.Resource(workflows.WorkflowTemplateGVR).Namespace(prev.GetNamespace()).Get(c, name, metav1.GetOptions{})
	}
	if err != nil {
		return fmt.Errorf("reading template %s to check -p: %w", name, kubeErr(err, "template", prev.GetNamespace(), name))
	}
	return workflows.CheckTemplateParams(t, params)
}
