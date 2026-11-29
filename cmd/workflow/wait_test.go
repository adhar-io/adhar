/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"adhar-io/adhar/cmd/helpers"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// `adhar workflow wait` is what adhar-steps/wait-healthy runs (design 0026
// §5.7). Its exit code IS the step's verdict, so these pin both halves of it:
// what counts as healthy per kind, and that a workload which can no longer get
// there fails at once instead of running the step's clock down.

func obj(apiVersion, kind, name string, generation int64, spec, status map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]interface{}{"name": name, "namespace": "shop-dev", "generation": generation},
	}}
	if spec != nil {
		u.Object["spec"] = spec
	}
	if status != nil {
		u.Object["status"] = status
	}
	return u
}

func forbidden(resource, name string) error {
	return apierrors.NewForbidden(schema.GroupResource{Group: "batch", Resource: resource}, name, nil)
}

func cond(typ, status, reason, msg string) map[string]interface{} {
	return map[string]interface{}{"type": typ, "status": status, "reason": reason, "message": msg}
}

func conds(c ...map[string]interface{}) []interface{} {
	out := make([]interface{}, len(c))
	for i := range c {
		out[i] = c[i]
	}
	return out
}

func TestWaitAssessesEachKindAsItsRolloutStatus(t *testing.T) {
	cases := []struct {
		name, kind, want string
		o                *unstructured.Unstructured
	}{
		// Deployment — kubectl rollout status.
		{"deployment rolled out", "Deployment", healthHealthy,
			obj("apps/v1", "Deployment", "api", 3, map[string]interface{}{"replicas": int64(2)},
				map[string]interface{}{"observedGeneration": int64(3), "replicas": int64(2), "updatedReplicas": int64(2), "availableReplicas": int64(2)})},
		{"deployment spec not yet observed", "Deployment", healthProgressing,
			obj("apps/v1", "Deployment", "api", 4, map[string]interface{}{"replicas": int64(2)},
				map[string]interface{}{"observedGeneration": int64(3), "replicas": int64(2), "updatedReplicas": int64(2), "availableReplicas": int64(2)})},
		{"deployment half updated", "Deployment", healthProgressing,
			obj("apps/v1", "Deployment", "api", 3, map[string]interface{}{"replicas": int64(2)},
				map[string]interface{}{"observedGeneration": int64(3), "replicas": int64(3), "updatedReplicas": int64(1), "availableReplicas": int64(2)})},
		{"deployment old replicas terminating", "Deployment", healthProgressing,
			obj("apps/v1", "Deployment", "api", 3, map[string]interface{}{"replicas": int64(2)},
				map[string]interface{}{"observedGeneration": int64(3), "replicas": int64(3), "updatedReplicas": int64(2), "availableReplicas": int64(2)})},
		{"deployment updated but not available", "Deployment", healthProgressing,
			obj("apps/v1", "Deployment", "api", 3, map[string]interface{}{"replicas": int64(2)},
				map[string]interface{}{"observedGeneration": int64(3), "replicas": int64(2), "updatedReplicas": int64(2), "availableReplicas": int64(1)})},
		{"deployment defaults to one replica", "Deployment", healthProgressing,
			obj("apps/v1", "Deployment", "api", 1, map[string]interface{}{},
				map[string]interface{}{"observedGeneration": int64(1)})},
		{"deployment past its progress deadline", "Deployment", healthUnhealthy,
			obj("apps/v1", "Deployment", "api", 3, map[string]interface{}{"replicas": int64(2)},
				map[string]interface{}{"observedGeneration": int64(3), "replicas": int64(2), "updatedReplicas": int64(1),
					"conditions": conds(cond("Progressing", "False", "ProgressDeadlineExceeded", `ReplicaSet "api-7d" has timed out progressing.`))})},
		// StatefulSet.
		{"statefulset on the latest revision", "StatefulSet", healthHealthy,
			obj("apps/v1", "StatefulSet", "db", 2, map[string]interface{}{"replicas": int64(3)},
				map[string]interface{}{"observedGeneration": int64(2), "readyReplicas": int64(3), "updatedReplicas": int64(3), "currentRevision": "db-2", "updateRevision": "db-2"})},
		{"statefulset rolling", "StatefulSet", healthProgressing,
			obj("apps/v1", "StatefulSet", "db", 2, map[string]interface{}{"replicas": int64(3)},
				map[string]interface{}{"observedGeneration": int64(2), "readyReplicas": int64(3), "updatedReplicas": int64(1), "currentRevision": "db-1", "updateRevision": "db-2"})},
		{"statefulset not ready", "StatefulSet", healthProgressing,
			obj("apps/v1", "StatefulSet", "db", 2, map[string]interface{}{"replicas": int64(3)},
				map[string]interface{}{"observedGeneration": int64(2), "readyReplicas": int64(2), "currentRevision": "db-2", "updateRevision": "db-2"})},
		{"statefulset partition reached", "StatefulSet", healthHealthy,
			obj("apps/v1", "StatefulSet", "db", 2, map[string]interface{}{"replicas": int64(3),
				"updateStrategy": map[string]interface{}{"type": "RollingUpdate", "rollingUpdate": map[string]interface{}{"partition": int64(2)}}},
				map[string]interface{}{"observedGeneration": int64(2), "readyReplicas": int64(3), "updatedReplicas": int64(1), "currentRevision": "db-1", "updateRevision": "db-2"})},
		// Job.
		{"job complete", "Job", healthHealthy,
			obj("batch/v1", "Job", "migrate", 1, nil,
				map[string]interface{}{"succeeded": int64(1), "conditions": conds(cond("SuccessCriteriaMet", "True", "", ""), cond("Complete", "True", "", ""))})},
		{"job running", "Job", healthProgressing,
			obj("batch/v1", "Job", "migrate", 1, nil, map[string]interface{}{"active": int64(1)})},
		{"job failed", "Job", healthUnhealthy,
			obj("batch/v1", "Job", "migrate", 1, nil,
				map[string]interface{}{"failed": int64(1), "conditions": conds(cond("FailureTarget", "True", "BackoffLimitExceeded", ""), cond("Failed", "True", "BackoffLimitExceeded", "Job has reached the specified backoff limit"))})},
		// Argo Rollout: observedGeneration is a STRING there.
		{"rollout healthy", "Rollout", healthHealthy,
			obj("argoproj.io/v1alpha1", "Rollout", "api", 5, nil, map[string]interface{}{"observedGeneration": "5", "phase": "Healthy"})},
		{"rollout healthy for an older spec", "Rollout", healthProgressing,
			obj("argoproj.io/v1alpha1", "Rollout", "api", 6, nil, map[string]interface{}{"observedGeneration": "5", "phase": "Healthy"})},
		{"rollout paused at a canary step", "Rollout", healthProgressing,
			obj("argoproj.io/v1alpha1", "Rollout", "api", 5, nil, map[string]interface{}{"observedGeneration": "5", "phase": "Paused", "message": "CanaryPauseStep"})},
		{"rollout aborted", "Rollout", healthUnhealthy,
			obj("argoproj.io/v1alpha1", "Rollout", "api", 5, nil, map[string]interface{}{"observedGeneration": "5", "phase": "Degraded", "message": "RolloutAborted: metric error-rate assessed Failed"})},
	}
	for _, tc := range cases {
		got, msg := assessHealth(tc.kind, tc.o)
		if got != tc.want {
			t.Errorf("%s: %s (%s), want %s", tc.name, got, msg, tc.want)
		}
		if msg == "" {
			t.Errorf("%s: no reason given", tc.name)
		}
	}
}

// waitHarness runs `adhar workflow wait` against fake workloads. The fake
// dynamic client serves the four kinds; reactors script a sequence of reads.
type waitHarness struct {
	h *harness
}

func newWaitHarness(t *testing.T, objs ...runtime.Object) *waitHarness {
	t.Helper()
	h := newHarness(t, "system:serviceaccount:shop-dev:adhar-workflow", nil)
	lists := map[schema.GroupVersionResource]string{}
	for k, gvr := range waitKinds {
		lists[gvr] = k + "List"
	}
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists, objs...)
	h.dc = dc
	h.cl.dc = dc
	h.cl.cs = kfake.NewSimpleClientset()
	resetWaitFlags()
	t.Cleanup(resetWaitFlags)
	return &waitHarness{h: h}
}

func resetWaitFlags() {
	waitKind, waitName, waitFor, waitTimeout = "", "", "Healthy", 10*time.Minute
}

func (w *waitHarness) run(t *testing.T, args ...string) error {
	t.Helper()
	resetWaitFlags()
	return w.h.execute(t, append([]string{"wait"}, args...)...)
}

func exitOf(err error) int {
	if err == nil {
		return 0
	}
	if c, ok := helpers.ExitCodeOf(err); ok {
		return c
	}
	return -1
}

func TestWaitExitsWithTheVerdict(t *testing.T) {
	healthy := obj("apps/v1", "Deployment", "api", 1, map[string]interface{}{"replicas": int64(1)},
		map[string]interface{}{"observedGeneration": int64(1), "replicas": int64(1), "updatedReplicas": int64(1), "availableReplicas": int64(1)})
	failed := obj("batch/v1", "Job", "migrate", 1, nil,
		map[string]interface{}{"conditions": conds(cond("Failed", "True", "BackoffLimitExceeded", ""))})
	stuck := obj("argoproj.io/v1alpha1", "Rollout", "web", 2, nil, map[string]interface{}{"observedGeneration": "2", "phase": "Paused"})
	w := newWaitHarness(t, healthy, failed, stuck)

	if err := w.run(t, "--kind", "Deployment", "--name", "api", "-n", "shop-dev"); err != nil {
		t.Errorf("a healthy Deployment must end wait with exit 0: %v", err)
	}
	if err := w.run(t, "--kind", "job", "--name", "migrate", "-n", "shop-dev"); exitOf(err) != waitExitUnhealthy {
		t.Errorf("a failed Job must end wait at once with exit %d, got %v", waitExitUnhealthy, err)
	}
	start := time.Now()
	err := w.run(t, "--kind", "Rollout", "--name", "web", "-n", "shop-dev", "--timeout", "50ms", "-o", "json")
	if exitOf(err) != waitExitTimedOut {
		t.Errorf("a Rollout still paused when the timeout passes must exit %d, got %v", waitExitTimedOut, err)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("wait did not honour --timeout")
	}
	var res waitResult
	// stdout is the step's outputs.result: it must open with the JSON
	// document (the harness also collects cobra's error line after it).
	if jerr := json.NewDecoder(strings.NewReader(w.h.out.String())).Decode(&res); jerr != nil {
		t.Fatalf("-o json must print the result as one JSON document: %v\n%s", jerr, w.h.out.String())
	}
	if !strings.HasPrefix(strings.TrimSpace(w.h.out.String()), "{") {
		t.Errorf("-o json printed progress lines before the result:\n%s", w.h.out.String())
	}
	if res.State != healthTimedOut || res.Kind != "Rollout" || res.Namespace != "shop-dev" || res.Name != "web" {
		t.Errorf("-o json = %+v", res)
	}
}

// An object a workflow creates in the step before may not exist yet; a read
// the identity is refused is not something waiting can change.
func TestWaitWaitsForWhatDoesNotExistAndRefusesWhatItCannotRead(t *testing.T) {
	w := newWaitHarness(t)
	reads := 0
	w.h.dc.PrependReactor("get", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		reads++
		if reads < 3 {
			return false, nil, nil // the fake answers NotFound
		}
		return true, obj("apps/v1", "Deployment", "api", 1, map[string]interface{}{"replicas": int64(1)},
			map[string]interface{}{"observedGeneration": int64(1), "replicas": int64(1), "updatedReplicas": int64(1), "availableReplicas": int64(1)}), nil
	})
	if err := w.run(t, "--kind", "deploy", "--name", "api", "-n", "shop-dev", "--timeout", "5s"); err != nil {
		t.Errorf("wait must wait for a Deployment that appears later: %v", err)
	}
	if reads < 3 {
		t.Errorf("wait read the Deployment %d times; it must keep polling while it does not exist", reads)
	}

	w.h.dc.PrependReactor("get", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, forbidden("jobs", "migrate")
	})
	err := w.run(t, "--kind", "Job", "--name", "migrate", "-n", "shop-dev", "--timeout", "5s")
	if err == nil || exitOf(err) == waitExitTimedOut || !strings.Contains(err.Error(), "may not read") {
		t.Errorf("a refused read must fail at once, not time out: %v", err)
	}
}

func TestWaitRefusesWhatItDoesNotUnderstand(t *testing.T) {
	w := newWaitHarness(t)
	for _, args := range [][]string{
		{"--kind", "DaemonSet", "--name", "x"},
		{"--kind", "Deployment", "--name", "x", "--for", "Ready"},
		{"--kind", "Deployment", "--name", " "},
	} {
		if err := w.run(t, args...); err == nil || exitOf(err) != -1 {
			t.Errorf("wait %v must be refused as a usage error, got %v", args, err)
		}
	}
}

// The step's command line is the CLI's: every flag adhar-steps/wait-healthy
// passes exists here (TestPlatformStepsWaitHealthyRunsTheCLIContract pins the
// template side).
func TestWaitAcceptsTheCatalogueStepsFlags(t *testing.T) {
	var wait *cobra.Command
	for _, c := range WorkflowCmd.Commands() {
		if c.Name() == "wait" {
			wait = c
		}
	}
	if wait == nil {
		t.Fatal("adhar workflow has no wait verb; adhar-steps/wait-healthy runs it")
	}
	for _, f := range []string{"kind", "name", "for", "timeout"} {
		if wait.Flags().Lookup(f) == nil {
			t.Errorf("adhar workflow wait lacks --%s", f)
		}
	}
	for _, f := range []string{"namespace", "output"} {
		if wait.InheritedFlags().Lookup(f) == nil {
			t.Errorf("adhar workflow wait does not inherit --%s", f)
		}
	}
}
