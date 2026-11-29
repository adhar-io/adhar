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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// The workflow-level controls are patches of the run's spec, made with the
// caller's kubeconfig (design 0026 §4.4): what a person may do to a run is
// exactly what their RBAC lets them patch.
var (
	terminateYes bool
)

var stopCmd = &cobra.Command{
	Use:   "stop <run>",
	Short: "Stop a run; its exit handlers still run",
	Long: `Stop a run: no new step starts, running steps are stopped, and the run's exit
handler still runs — which is what reverts a game day's faults and releases what
a run holds. This is the default way to end a run early.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error { return control(cmd, args[0], "stop") },
}

var terminateCmd = &cobra.Command{
	Use:   "terminate <run> --yes",
	Short: "Terminate a run immediately, skipping its exit handlers",
	Long: `Terminate a run: everything stops at once and the exit handler does NOT run, so
nothing the run set up is cleaned up. Prefer stop. Refused for game-day runs,
whose exit handler is what reverts the faults (INV-8).`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error { return control(cmd, args[0], "terminate") },
}

var suspendCmd = &cobra.Command{
	Use:   "suspend <run>",
	Short: "Pause a run before its next step",
	Args:  cobra.ExactArgs(1),
	RunE:  func(cmd *cobra.Command, args []string) error { return control(cmd, args[0], "suspend") },
}

var resumeCmd = &cobra.Command{
	Use:   "resume <run>",
	Short: "Resume a suspended run",
	Long: `Resume a run paused with suspend. A step waiting for an approval is not resumed
by this: decide it with approve or reject, which records who decided.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error { return control(cmd, args[0], "resume") },
}

var deleteCmd = &cobra.Command{
	Use:     "delete <run>",
	Aliases: []string{"rm"},
	Short:   "Delete a run (its archived copy stays)",
	Long: `Delete a run. Its archived copy stays. A game day that has not ended is
refused: stop it first, so its exit handler reverts the faults (INV-8).`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error { return control(cmd, args[0], "delete") },
}

func init() {
	terminateCmd.Flags().BoolVar(&terminateYes, "yes", false, "Confirm: terminate without running exit handlers")
}

func control(cmd *cobra.Command, ref, action string) error {
	if err := checkOutput(); err != nil {
		return err
	}
	c, err := connect(cmd)
	if err != nil {
		return err
	}
	ns, name := parseRef(ref, c.namespaceOf())
	wf, err := applyControl(ctx(cmd), c, ns, name, action)
	if err != nil {
		return err
	}
	if machineReadable() {
		if wf == nil {
			return printMachine(map[string]string{"namespace": ns, "name": name, "deleted": "true"})
		}
		return printMachine(workflows.Summarize(wf))
	}
	switch action {
	case "stop":
		say("Stopping %s/%s; its exit handler runs before it ends.", ns, name)
	case "terminate":
		say("Terminating %s/%s.", ns, name)
	case "suspend":
		say("Suspended %s/%s; `adhar workflow resume %s/%s` continues it.", ns, name, ns, name)
	case "resume":
		say("Resumed %s/%s.", ns, name)
	case "delete":
		say("Deleted %s/%s.", ns, name)
	}
	return nil
}

// applyControl checks the action makes sense for the run as it is, then
// patches (or deletes) it. It returns the patched run (nil after delete).
func applyControl(c context.Context, cl *clients, ns, name, action string) (*unstructured.Unstructured, error) {
	wf, err := getRun(c, cl.dc, ns, name)
	if err != nil {
		return nil, err
	}
	state := workflows.StateOf(wf)
	ri := cl.dc.Resource(workflows.WorkflowGVR).Namespace(ns)
	var patch string
	switch action {
	case "delete":
		if workflows.IsGameDay(wf) && !state.Finished() {
			// Deleting a running run takes its pods with it and its exit
			// handler never runs: for a game day that leaves the faults in,
			// exactly what terminate is refused for (INV-8).
			return nil, fmt.Errorf("%s/%s is a game day that has not ended: deleting it would skip the exit handler that reverts its faults; `adhar workflow stop %s/%s` first, then delete it", ns, name, ns, name)
		}
		if err := ri.Delete(c, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("deleting %s/%s: %w", ns, name, err)
		}
		return nil, nil
	case "stop", "terminate":
		if state.Finished() {
			return nil, fmt.Errorf("%s/%s has already ended (%s)", ns, name, state)
		}
		if action == "terminate" {
			if workflows.IsGameDay(wf) {
				return nil, fmt.Errorf("%s/%s is a game day: terminating it would skip the exit handler that reverts its faults; use `adhar workflow stop`", ns, name)
			}
			if !terminateYes {
				return nil, fmt.Errorf("terminate skips the run's exit handler; confirm with --yes, or use `adhar workflow stop`")
			}
			patch = `{"spec":{"shutdown":"Terminate"}}`
		} else {
			patch = `{"spec":{"shutdown":"Stop"}}`
		}
	case "suspend":
		if state.Finished() {
			return nil, fmt.Errorf("%s/%s has already ended (%s)", ns, name, state)
		}
		if state == workflows.StateSuspended {
			return wf, nil
		}
		patch = `{"spec":{"suspend":true}}`
	case "resume":
		if suspended, _, _ := unstructured.NestedBool(wf.Object, "spec", "suspend"); !suspended {
			if state == workflows.StateWaiting {
				return nil, fmt.Errorf("%s/%s is not suspended; a step is waiting for a decision — `adhar workflow get %s/%s` shows it, approve or reject decides it", ns, name, ns, name)
			}
			return nil, fmt.Errorf("%s/%s is not suspended (%s)", ns, name, state)
		}
		patch = `{"spec":{"suspend":null}}`
	default:
		return nil, fmt.Errorf("unknown action %q", action)
	}
	out, err := ri.Patch(c, name, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	if err != nil {
		if apierrors.IsForbidden(err) {
			return nil, fmt.Errorf("you may not %s runs in %s: %w", action, ns, err)
		}
		return nil, fmt.Errorf("%s %s/%s: %w", action, ns, name, err)
	}
	return out, nil
}
