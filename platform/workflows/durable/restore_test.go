package durable

import (
	"context"
	"testing"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

// goneTemporal is the server after a point-in-time restore to before the run
// started: the execution the DurableRun's status names does not exist.
type goneTemporal struct {
	*fakeTemporal
	asked []string
}

func (g *goneTemporal) GetWorkflow(_ context.Context, wid, runID string) client.WorkflowRun {
	g.asked = append(g.asked, wid+"/"+runID)
	return &goneRun{fakeRun: fakeRun{id: wid, runID: runID}}
}

type goneRun struct{ fakeRun }

func (r *goneRun) Get(context.Context, any) error {
	return serviceerror.NewNotFound("workflow execution not found for workflow ID " + r.id)
}

// T6-12 / §5.4 (README "Point-in-time restore"): a DurableRun accepted after
// the restore point names an execution that no longer exists. The watcher
// must SETTLE it as failed with the server's reason — never leave it Accepted
// for ever, and never start the run again on its own (the request was carried
// out once; repeating it is the operator's decision).
func TestARunLostToARestoreSettlesAsFailed(t *testing.T) {
	run := obj(t, `
apiVersion: workflows.adhar.io/v1alpha1
kind: DurableRun
metadata: {name: lost, namespace: shop-dev}
spec:
  actor: {username: "oidc:alice@example.com"}
  definition: {name: release, specHash: abc}
status: {phase: Accepted, workflowId: release-1a2b3c4d, runId: r-9, temporalNamespace: shop-dev.adhar}
`, "uid-lost")
	r := rig(t, run)
	gone := &goneTemporal{fakeTemporal: &fakeTemporal{}}
	r.w.A.Canvas = gone
	r.w.waiting = map[string]bool{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.w.handleRun(ctx, ctx, run.DeepCopy())

	deadline := time.Now().Add(5 * time.Second)
	var st map[string]any
	for time.Now().Before(deadline) {
		if st = r.status(t, GVRDurableRun, "lost"); st["phase"] == PhaseDone {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st["phase"] != PhaseDone || st["reason"] != "Failed" {
		t.Fatalf("a run whose execution is gone must settle Done/Failed, got %v", st)
	}
	if msg, _ := st["message"].(string); msg == "" {
		t.Fatalf("the settled run must say why: %v", st)
	}
	if len(gone.asked) != 1 || gone.asked[0] != "release-1a2b3c4d/r-9" {
		t.Fatalf("the watcher must wait on the execution the status names: %v", gone.asked)
	}
	if len(gone.started) != 0 {
		t.Fatalf("a lost run must not be started again by the watcher: %+v", gone.started)
	}
}
