/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	sdklog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"adhar-io/adhar/platform/events"
)

type recorder struct {
	mu  sync.Mutex
	evs []events.Event
}

func (r *recorder) Publish(_ context.Context, e events.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evs = append(r.evs, e)
}

func (r *recorder) types() []string {
	var out []string
	for _, e := range r.evs {
		out = append(out, strings.TrimPrefix(e.Type, "io.adhar.workflow."))
	}
	return out
}

// eventsEnv is newEnv with the interpreter registered as NewWorker registers it.
func eventsEnv(t *testing.T, rec *recorder) *testsuite.TestWorkflowEnvironment {
	t.Helper()
	var s testsuite.WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(interpreterWithEvents(rec), workflow.RegisterOptions{Name: WorkflowType})
	a := &Activities{}
	env.RegisterActivityWithOptions(a.Start, activity.RegisterOptions{Name: ActivityStart})
	env.RegisterActivityWithOptions(a.ReadApproval, activity.RegisterOptions{Name: ActivityReadApproval})
	env.RegisterActivityWithOptions(a.Job, activity.RegisterOptions{Name: ActivityJob})
	return env
}

// §11.6: a run announces its start, each approval's request and decision, and
// how it ended — each once, as engine `temporal`, on topic adhar.workflow,
// with the deterministic id sha256(rid:node:transition)[0:32] and the subject
// <ns>/<wid>/<rid>[/<node>], and each a valid CloudEvent once the publisher
// fills source/specversion.
func TestRunAndApprovalEventsArePublished(t *testing.T) {
	rec := &recorder{}
	env := eventsEnv(t, rec)
	started(env, doc(t, approvalDoc), "alice")
	ap := Approval{Name: "a1", UID: "uid-1", Node: "approve", Decision: "approve", WorkflowID: "default-test-workflow-id",
		Actor: Actor{Username: "bob", Groups: []string{"/org-acme-admin"}}}
	env.OnActivity(ActivityReadApproval, mock.Anything, mock.Anything).Return(&ap, nil)
	res := &updateResult{}
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflow(UpdateDecide, ap.UID, res.callbacks(), DecideArgs{ApprovalName: ap.Name, ApprovalUID: ap.UID})
	}, time.Minute)
	env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r", UID: "u"}})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	want := []string{"run.started", "approval.requested", "approval.decided", "run.succeeded"}
	if got := rec.types(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("events %v, want %v", got, want)
	}
	transitions := []string{"started", "requested", "decided", "succeeded"}
	for i, e := range rec.evs {
		node := ""
		if strings.Contains(e.Type, "approval") {
			node = "main/approve"
		}
		var d map[string]any
		_ = json.Unmarshal(e.Data, &d)
		rid, _ := d["runId"].(string)
		if rid == "" || e.ID != EventID(rid, node, transitions[i]) || e.Subject != EventSubject(d["namespace"].(string), "default-test-workflow-id", rid, node) {
			t.Errorf("%s: id %s subject %s (data %v)", e.Type, e.ID, e.Subject, d)
		}
		if e.Engine != events.EngineTemporal || e.Time == "" {
			t.Errorf("%s: engine %q time %q", e.Type, e.Engine, e.Time)
		}
		if topic, ok := events.TopicFor(e.Type); !ok || topic != events.TopicWorkflow {
			t.Errorf("%s routes to %q", e.Type, topic)
		}
		e.SpecVersion, e.Source = events.SpecVersion, "/adhar/test/"+EventComponent
		if err := e.Validate(); err != nil {
			t.Errorf("%s: %v", e.Type, err)
		}
		if d["submitter"] != "alice" || d["definition"] != "wf" {
			t.Errorf("%s: data %v", e.Type, d)
		}
	}
	// The id is the contract's (CONTRACT.md, taxonomy.go): sha256(rid:node:transition)[0:32].
	if sum := sha256.Sum256([]byte("rid-1:main/approve:decided")); EventID("rid-1", "main/approve", "decided") != hex.EncodeToString(sum[:])[:32] {
		t.Error("EventID is not sha256(rid:node:transition)[0:32]")
	}
	var dec map[string]any
	_ = json.Unmarshal(rec.evs[2].Data, &dec)
	if dec["decision"] != "approve" || dec["approver"] != "bob" {
		t.Errorf("approval.decided data %v", dec)
	}
}

// A failed run is run.failed and a cancelled one run.cancelled — exactly one
// end event each.
func TestARunEndsInExactlyOneEvent(t *testing.T) {
	for _, c := range []struct {
		name   string
		cancel bool
		want   string
	}{{"failed", false, "run.failed"}, {"cancelled", true, "run.cancelled"}} {
		rec := &recorder{}
		env := eventsEnv(t, rec)
		started(env, doc(t, minimalDoc), "alice")
		env.OnActivity(ActivityJob, mock.Anything, mock.Anything).Return(func(ctx context.Context, _ JobStep) (*StepResult, error) {
			if c.cancel {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return nil, temporal.NewNonRetryableApplicationError("exit 1", StepFailed, nil)
		})
		if c.cancel {
			env.RegisterDelayedCallback(env.CancelWorkflow, time.Second)
		}
		env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r", UID: "u"}})
		got := rec.types()
		if len(got) != 2 || got[0] != "run.started" || got[1] != c.want {
			t.Errorf("%s: events %v, want [run.started %s]", c.name, got, c.want)
		}
	}
}

const minimalDoc = `
contract: 1
entrypoint: main
templates:
  - name: main
    dag:
      tasks:
        - {name: a, template: step}
  - name: step
    container:
      image: busybox:1.36
      command: ["true"]
      resources: {requests: {cpu: 10m}}
`

// INV-T10: publishing adds nothing to history and never happens on replay —
// every recorded history replays with a publisher in the context, and that
// publisher receives nothing.
func TestReplayPublishesNothing(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("testdata", "histories", "*", "*.json"))
	if len(files) == 0 {
		t.Fatal("no recorded histories")
	}
	rec := &recorder{}
	for _, file := range files {
		f, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		h, err := client.HistoryFromJSON(f, client.HistoryJSONOptions{})
		_ = f.Close()
		if err != nil {
			t.Fatal(err)
		}
		r := worker.NewWorkflowReplayer()
		r.RegisterWorkflowWithOptions(interpreterWithEvents(rec), workflow.RegisterOptions{Name: WorkflowType})
		wid, _, _ := strings.Cut(strings.TrimSuffix(filepath.Base(file), ".json"), "~")
		if err := r.ReplayWorkflowHistoryWithOptions(sdklog.NewStructuredLogger(slog.New(slog.NewTextHandler(io.Discard, nil))), h,
			worker.ReplayWorkflowHistoryOptions{OriginalExecution: workflow.Execution{ID: wid}}); err != nil {
			t.Errorf("%s: %v", file, err)
		}
	}
	if len(rec.evs) != 0 {
		t.Fatalf("replay published %d events: %v", len(rec.evs), rec.types())
	}
}

// Terminate runs no workflow code, so the watcher announces it, with the same
// id scheme (a retried action is the same event).
func TestTerminateIsAnnouncedByTheWatcher(t *testing.T) {
	rec := &recorder{}
	w := &Watcher{A: &Activities{Namespace: "shop-dev", Events: rec}}
	w.terminated(context.Background(), nil, "deploy-1a2b3c4d", "rid-1", "alice", "stuck")
	if len(rec.evs) != 1 {
		t.Fatalf("%d events", len(rec.evs))
	}
	e := rec.evs[0]
	if e.Type != events.TypeWorkflowRunTerminated || e.ID != EventID("rid-1", "", "terminated") ||
		e.Subject != "shop-dev/deploy-1a2b3c4d/rid-1" || e.Engine != events.EngineTemporal {
		t.Fatalf("event %+v", e)
	}
}

// The composed interpreter can reach the bus: the bridge address is in its env
// (the publisher is opt-in, so without it nothing is ever sent) and its
// allow-only egress policy admits the bridge pods on 8080 (without it every
// publish times out and is counted as failed — silently, by design).
func TestTheComposedInterpreterCanReachTheBus(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "controlplane", "configuration", "compositions", "temporalnamespace", "local.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, `{ name: `+events.EnvBridgeURL+`, value: "`+events.DefaultBridgeURL+`" }`) {
		t.Errorf("the interpreter Deployment does not set %s=%s", events.EnvBridgeURL, events.DefaultBridgeURL)
	}
	egress := s[strings.Index(s, "composition-resource-name: interp-egress"):]
	egress = egress[:strings.Index(egress, "ingress:")]
	if !strings.Contains(egress, "strimzi.io/kind: KafkaBridge, strimzi.io/cluster: adhar-events }") ||
		!strings.Contains(egress[strings.Index(egress, "KafkaBridge"):], `port: "8080"`) {
		t.Errorf("the interpreter's egress policy does not admit the event bridge on 8080:\n%s", egress)
	}
}
