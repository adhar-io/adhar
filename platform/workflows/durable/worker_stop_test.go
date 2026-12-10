package durable

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kfake "k8s.io/client-go/kubernetes/fake"
)

// §7.11 and T1 acceptance 4: killing the interpreter mid-step must not run the
// step twice. The SDK cancels every running activity's context when the worker
// stops; the step activity used to read that as the run being cancelled and
// deleted the Job, so the retried activity created it again and the step's
// container ran a second time (EKS, 2026-12-10). A real cancel still deletes it.
func TestAStoppingInterpreterLeavesTheRunningStepAlone(t *testing.T) {
	s := JobStep{WorkflowID: "release-check-1a2b3c4d", NodePath: "main/migrate", Kind: "container",
		Image: "busybox:1.36", Command: []string{"sleep", "60"}, Resources: Resources{Requests: map[string]string{"cpu": "10m"}}}
	for _, tc := range []struct {
		name     string
		stopping bool
		kept     bool
	}{
		{"worker stopping", true, true},
		{"activity cancelled", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			running, _ := BuildJob("shop-dev", "img", s) // no conditions: still running
			kube := kfake.NewSimpleClientset(running)
			a := &Activities{Namespace: "shop-dev", Kube: kube, PollInterval: time.Millisecond}
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestActivityEnvironment()
			env.RegisterActivityWithOptions(a.Job, activityOpts(ActivityJob))
			if tc.stopping {
				stop := make(chan struct{})
				close(stop)
				env.SetWorkerStopChannel(stop)
			}
			// The activity's context derives from this root: ending it is what the
			// SDK does to running activities when the worker stops or cancels.
			root, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			env.SetWorkerOptions(worker.Options{BackgroundActivityContext: root})
			_, err := env.ExecuteActivity(ActivityJob, s)
			if err == nil {
				t.Fatal("a running step returned no error when its context ended")
			}
			_, getErr := kube.BatchV1().Jobs("shop-dev").Get(context.Background(), running.Name, metav1.GetOptions{})
			if kept := getErr == nil; kept != tc.kept {
				t.Fatalf("Job kept = %v, want %v (stopping=%v)", kept, tc.kept, tc.stopping)
			}
		})
	}
}

// cancelRecorder is a code client that records cancellations.
type cancelRecorder struct {
	*fakeTemporal
	cancelled []string
}

func (c *cancelRecorder) CancelWorkflow(_ context.Context, wid, _ string) error {
	c.cancelled = append(c.cancelled, wid)
	return nil
}

// The same for a code-first step: a stopping interpreter must not cancel the
// team's code run, and the context ending must never read as the code
// workflow failing (a non-retryable StepFailed would fail the step for good).
func TestAStoppingInterpreterLeavesTheCodeRunAlone(t *testing.T) {
	s := CodeStep{WorkflowID: "orderfulfilment-1a2b3c4d", Type: "OrderFulfilment", TaskQueue: "orders"}
	for _, tc := range []struct {
		name      string
		stopping  bool
		cancelled int
	}{
		{"worker stopping", true, 0},
		{"activity cancelled", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := &cancelRecorder{fakeTemporal: &fakeTemporal{svc: &fakeService{}}}
			a := &Activities{Namespace: "shop-dev", Code: code}
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestActivityEnvironment()
			env.RegisterActivityWithOptions(a.CodeWorkflow, activityOpts(ActivityCodeWorkflow))
			if tc.stopping {
				stop := make(chan struct{})
				close(stop)
				env.SetWorkerStopChannel(stop)
			}
			root, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			env.SetWorkerOptions(worker.Options{BackgroundActivityContext: root})
			for i := 0; i < 20; i++ { // the select race: run it often enough to lose it
				code.cancelled = nil
				_, err := env.ExecuteActivity(ActivityCodeWorkflow, s)
				var ae *temporal.ApplicationError
				if errors.As(err, &ae) && ae.Type() == StepFailed {
					t.Fatalf("the context ending was reported as the code workflow failing: %v", err)
				}
				if len(code.cancelled) != tc.cancelled {
					t.Fatalf("code run cancelled %d times, want %d", len(code.cancelled), tc.cancelled)
				}
			}
		})
	}
}
