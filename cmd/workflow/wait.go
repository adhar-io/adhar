/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"adhar-io/adhar/cmd/helpers"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// `adhar workflow wait` is the step adhar-steps/wait-healthy runs (design 0026
// §5.7, W2): it waits until one workload is healthy, and says so as an exit
// code, because the step runs on the distroless platform image where nothing
// else could read the answer. It is also a plain CLI verb, for a script that
// waits after `kubectl apply`.
//
// Healthy means what `kubectl rollout status` means for a rollout and what Argo
// CD's health checks mean for a Job and an Argo Rollout — the controller has
// seen the latest spec, and every replica of it is updated and available — and
// the command fails AT ONCE when the object can no longer get there (a failed
// Job, a Deployment past its progress deadline, an aborted Rollout) rather than
// running down the clock. An object that does not exist yet is waited for: a
// workflow often creates it in the step before.

// Exit codes of `adhar workflow wait`.
const (
	waitExitUnhealthy = 1 // it can no longer become healthy
	waitExitTimedOut  = 2 // still progressing when the timeout passed
)

var (
	waitKind    string
	waitName    string
	waitFor     string
	waitTimeout time.Duration
)

// The four kinds wait understands, with the resource each is read through.
var waitKinds = map[string]schema.GroupVersionResource{
	"Deployment":  {Group: "apps", Version: "v1", Resource: "deployments"},
	"StatefulSet": {Group: "apps", Version: "v1", Resource: "statefulsets"},
	"Job":         {Group: "batch", Version: "v1", Resource: "jobs"},
	"Rollout":     {Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"},
}

// waitAliases are the spellings kubectl accepts for the same kinds.
var waitAliases = map[string]string{
	"deployment": "Deployment", "deployments": "Deployment", "deploy": "Deployment",
	"statefulset": "StatefulSet", "statefulsets": "StatefulSet", "sts": "StatefulSet",
	"job": "Job", "jobs": "Job",
	"rollout": "Rollout", "rollouts": "Rollout", "ro": "Rollout",
}

var waitCmd = &cobra.Command{
	Use:   "wait",
	Short: "Wait until a Deployment, StatefulSet, Argo Rollout or Job is healthy",
	Long: `Wait until one workload in a namespace is healthy: a Deployment or StatefulSet
whose every replica runs the latest spec and is available, an Argo Rollout whose
phase is Healthy, or a Job that completed. It fails at once when the workload can
no longer become healthy (a Job that failed, a Deployment past its progress
deadline, an aborted Rollout), and waits for one that does not exist yet.

This is the platform step adhar-steps/wait-healthy (design 0026 §5.7), which a
workflow calls by templateRef; it reads the object as the workflow's own
identity, so it can wait only on what that identity may read.

Exit codes: 0 healthy, 1 it cannot become healthy (or the object cannot be
read), 2 still progressing when --timeout passed.

Examples:
  adhar workflow wait --kind Deployment --name api -n shop-dev
  adhar workflow wait --kind Rollout --name api -n shop-test --timeout 15m
  adhar workflow wait --kind Job --name migrate -n shop-dev -o json`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		cmd.SilenceUsage = true
		return runWait(cmd)
	},
}

func init() {
	waitCmd.Flags().StringVar(&waitKind, "kind", "", "Deployment, StatefulSet, Rollout or Job")
	waitCmd.Flags().StringVar(&waitName, "name", "", "The object's name")
	waitCmd.Flags().StringVar(&waitFor, "for", "Healthy", "The condition to wait for (Healthy)")
	waitCmd.Flags().DurationVar(&waitTimeout, "timeout", 10*time.Minute, "Give up after this long (0: no limit)")
	_ = waitCmd.MarkFlagRequired("kind")
	_ = waitCmd.MarkFlagRequired("name")
	WorkflowCmd.AddCommand(waitCmd)
}

// waitResult is what -o json prints, and what the step's outputs.result holds.
type waitResult struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// State is Healthy, Unhealthy or TimedOut.
	State   string `json:"state"`
	Message string `json:"message"`
}

func canonicalWaitKind(k string) (string, bool) {
	if _, ok := waitKinds[k]; ok {
		return k, true
	}
	c, ok := waitAliases[strings.ToLower(strings.TrimSpace(k))]
	return c, ok
}

func runWait(cmd *cobra.Command) error {
	if err := checkOutput(); err != nil {
		return err
	}
	kind, ok := canonicalWaitKind(waitKind)
	if !ok {
		return fmt.Errorf("--kind %q: expected Deployment, StatefulSet, Rollout or Job", waitKind)
	}
	if !strings.EqualFold(strings.TrimSpace(waitFor), "Healthy") {
		return fmt.Errorf("--for %q: only Healthy is supported", waitFor)
	}
	name := strings.TrimSpace(waitName)
	if name == "" {
		return errors.New("--name is required")
	}
	if waitTimeout < 0 {
		return fmt.Errorf("--timeout %s: must not be negative", waitTimeout)
	}
	c, err := connect(cmd)
	if err != nil {
		return err
	}
	ns := c.namespaceOf()
	res, err := waitHealthy(ctx(cmd), c, kind, ns, name, waitTimeout)
	if err != nil {
		return err
	}
	if machineReadable() {
		if perr := printMachine(res); perr != nil {
			return perr
		}
	} else {
		say("%s %s/%s: %s — %s", kind, ns, name, res.State, res.Message)
	}
	switch res.State {
	case healthHealthy:
		return nil
	case healthUnhealthy:
		return helpers.ExitCode(waitExitUnhealthy, nil)
	}
	return helpers.ExitCode(waitExitTimedOut, nil)
}

// The three answers an assessment gives.
const (
	healthHealthy     = "Healthy"
	healthProgressing = "Progressing"
	healthUnhealthy   = "Unhealthy"
	healthTimedOut    = "TimedOut"
)

// waitHealthy re-reads the object every pollInterval until it is healthy or
// can no longer become so, or until timeout. A read that is refused (or a kind
// the cluster does not serve) is an error at once: waiting would not change it.
func waitHealthy(c context.Context, cl *clients, kind, ns, name string, timeout time.Duration) (waitResult, error) {
	res := waitResult{Kind: kind, Namespace: ns, Name: name}
	var deadline <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		deadline = t.C
	}
	gvr := waitKinds[kind]
	last := ""
	for {
		state, msg, err := readHealth(c, cl, gvr, kind, ns, name)
		if err != nil {
			return res, err
		}
		res.State, res.Message = state, msg
		if state == healthHealthy || state == healthUnhealthy {
			return res, nil
		}
		if msg != last && !machineReadable() {
			say("%s %s/%s: %s", kind, ns, name, msg)
		}
		last = msg
		select {
		case <-c.Done():
			res.State = healthTimedOut
			return res, nil
		case <-deadline:
			res.State = healthTimedOut
			res.Message = fmt.Sprintf("still not healthy after %s: %s", timeout, msg)
			return res, nil
		case <-time.After(pollInterval):
		}
	}
}

func readHealth(c context.Context, cl *clients, gvr schema.GroupVersionResource, kind, ns, name string) (string, string, error) {
	obj, err := cl.dc.Resource(gvr).Namespace(ns).Get(c, name, metav1.GetOptions{})
	switch {
	case err == nil:
		state, msg := assessHealth(kind, obj)
		return state, msg, nil
	case apierrors.IsNotFound(err) && isNoKind(err):
		return "", "", fmt.Errorf("this cluster does not serve %s (%s)", kind, gvr.GroupResource())
	case apierrors.IsNotFound(err):
		return healthProgressing, "does not exist yet", nil
	case apierrors.IsForbidden(err):
		return "", "", fmt.Errorf("you may not read %s %s in %s: %w", kind, name, ns, err)
	}
	if c.Err() != nil {
		return healthProgressing, "could not be read before the timeout", nil
	}
	// A transient read error (an API server restart, a dropped connection) is
	// not an answer about the workload; read again on the next poll.
	return healthProgressing, "could not be read: " + err.Error(), nil
}

// assessHealth answers Healthy, Progressing or Unhealthy for one object, with
// the reason in words.
func assessHealth(kind string, obj *unstructured.Unstructured) (string, string) {
	switch kind {
	case "Deployment":
		return deploymentHealth(obj)
	case "StatefulSet":
		return statefulSetHealth(obj)
	case "Job":
		return jobHealth(obj)
	case "Rollout":
		return rolloutHealth(obj)
	}
	return healthUnhealthy, "unknown kind " + kind
}

// observed reports whether the controller has seen the latest spec.
func observed(obj *unstructured.Unstructured) (bool, string) {
	gen := obj.GetGeneration()
	og, ok := intField(obj.Object, "status", "observedGeneration")
	if !ok || og < gen {
		return false, fmt.Sprintf("waiting for the controller to observe generation %d", gen)
	}
	return true, ""
}

// intField reads an integer that may be stored as a number or, as Argo
// Rollouts stores observedGeneration, as a string.
func intField(m map[string]interface{}, path ...string) (int64, bool) {
	v, found, err := unstructured.NestedFieldNoCopy(m, path...)
	if err != nil || !found || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case int64:
		return n, true
	case int32:
		return int64(n), true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	case string:
		i, err := strconv.ParseInt(n, 10, 64)
		return i, err == nil
	}
	return 0, false
}

func intOr(m map[string]interface{}, def int64, path ...string) int64 {
	if v, ok := intField(m, path...); ok {
		return v
	}
	return def
}

// condition returns the status, reason and message of a status condition.
func condition(obj *unstructured.Unstructured, typ string) (status, reason, message string) {
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, raw := range conds {
		m, ok := raw.(map[string]interface{})
		if !ok || m["type"] != typ {
			continue
		}
		s, _ := m["status"].(string)
		r, _ := m["reason"].(string)
		msg, _ := m["message"].(string)
		return s, r, msg
	}
	return "", "", ""
}

// deploymentHealth is `kubectl rollout status deployment`.
func deploymentHealth(obj *unstructured.Unstructured) (string, string) {
	if _, reason, msg := condition(obj, "Progressing"); reason == "ProgressDeadlineExceeded" {
		return healthUnhealthy, "progress deadline exceeded: " + msg
	}
	if ok, msg := observed(obj); !ok {
		return healthProgressing, msg
	}
	if paused, _, _ := unstructured.NestedBool(obj.Object, "spec", "paused"); paused {
		return healthProgressing, "paused"
	}
	want := intOr(obj.Object, 1, "spec", "replicas")
	updated := intOr(obj.Object, 0, "status", "updatedReplicas")
	total := intOr(obj.Object, 0, "status", "replicas")
	available := intOr(obj.Object, 0, "status", "availableReplicas")
	switch {
	case updated < want:
		return healthProgressing, fmt.Sprintf("%d of %d replicas updated", updated, want)
	case total > updated:
		return healthProgressing, fmt.Sprintf("%d old replicas are pending termination", total-updated)
	case available < updated:
		return healthProgressing, fmt.Sprintf("%d of %d updated replicas available", available, updated)
	}
	return healthHealthy, fmt.Sprintf("%d of %d replicas updated and available", available, want)
}

// statefulSetHealth is `kubectl rollout status statefulset`.
func statefulSetHealth(obj *unstructured.Unstructured) (string, string) {
	if ok, msg := observed(obj); !ok {
		return healthProgressing, msg
	}
	want := intOr(obj.Object, 1, "spec", "replicas")
	ready := intOr(obj.Object, 0, "status", "readyReplicas")
	if ready < want {
		return healthProgressing, fmt.Sprintf("%d of %d replicas ready", ready, want)
	}
	strategy, _, _ := unstructured.NestedString(obj.Object, "spec", "updateStrategy", "type")
	if strategy == "OnDelete" {
		// Pods are replaced only when someone deletes them; ready is all a
		// rollout of this strategy ever promises.
		return healthHealthy, fmt.Sprintf("%d of %d replicas ready (OnDelete)", ready, want)
	}
	updated := intOr(obj.Object, 0, "status", "updatedReplicas")
	if partition := intOr(obj.Object, 0, "spec", "updateStrategy", "rollingUpdate", "partition"); partition > 0 {
		if updated < want-partition {
			return healthProgressing, fmt.Sprintf("%d of %d replicas above partition %d updated", updated, want-partition, partition)
		}
		return healthHealthy, fmt.Sprintf("%d replicas above partition %d updated, %d ready", updated, partition, ready)
	}
	current, _, _ := unstructured.NestedString(obj.Object, "status", "currentRevision")
	update, _, _ := unstructured.NestedString(obj.Object, "status", "updateRevision")
	if update != "" && current != update {
		return healthProgressing, fmt.Sprintf("%d of %d replicas on revision %s", updated, want, update)
	}
	return healthHealthy, fmt.Sprintf("%d of %d replicas ready on the latest revision", ready, want)
}

// jobHealth: Complete is healthy, Failed is final.
func jobHealth(obj *unstructured.Unstructured) (string, string) {
	if s, reason, msg := condition(obj, "Failed"); s == "True" {
		return healthUnhealthy, strings.TrimSpace("failed: " + reason + " " + msg)
	}
	if s, _, _ := condition(obj, "Complete"); s == "True" {
		return healthHealthy, fmt.Sprintf("completed (%d succeeded)", intOr(obj.Object, 0, "status", "succeeded"))
	}
	if s, _, _ := condition(obj, "Suspended"); s == "True" {
		return healthProgressing, "suspended"
	}
	return healthProgressing, fmt.Sprintf("%d active, %d succeeded, %d failed",
		intOr(obj.Object, 0, "status", "active"), intOr(obj.Object, 0, "status", "succeeded"), intOr(obj.Object, 0, "status", "failed"))
}

// rolloutHealth reads the phase Argo Rollouts computes (status.phase), as Argo
// CD's health check does. Degraded is an aborted rollout or one past its
// progress deadline: it does not recover without a person.
func rolloutHealth(obj *unstructured.Unstructured) (string, string) {
	if ok, msg := observed(obj); !ok {
		return healthProgressing, msg
	}
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	msg, _, _ := unstructured.NestedString(obj.Object, "status", "message")
	switch phase {
	case "Healthy":
		return healthHealthy, "healthy"
	case "Degraded":
		return healthUnhealthy, strings.TrimSpace("degraded: " + msg)
	case "":
		return healthProgressing, "no phase reported yet"
	}
	if msg != "" {
		return healthProgressing, strings.ToLower(phase) + ": " + msg
	}
	return healthProgressing, strings.ToLower(phase)
}
