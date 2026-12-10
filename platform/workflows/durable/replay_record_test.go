/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/encoding/protojson"
	"sigs.k8s.io/yaml"
)

// TestRecordReplayCorpus records the replay corpus. It is OPT-IN: it downloads
// the Temporal CLI (the SDK's dev-server helper) and runs a real, in-process
// dev server on localhost — no cluster. Run it once per interpreter release,
// from the released code, and commit what it writes:
//
//	ADHAR_RECORD_HISTORIES=v0.1.83 ADHAR_TEMPORAL_CLI_DIR=/some/cache \
//	  go test ./platform/workflows/durable/ -run TestRecordReplayCorpus -count=1
//
// Histories land in testdata/histories/<release>/<workflow id>.json, in the
// JSON shape `temporal workflow show -o json` writes. Never re-record an
// existing release directory: those files ARE the released behaviour.
func TestRecordReplayCorpus(t *testing.T) {
	release := os.Getenv("ADHAR_RECORD_HISTORIES")
	if release == "" {
		t.Skip("set ADHAR_RECORD_HISTORIES=<release> to record the replay corpus")
	}
	dir := filepath.Join("testdata", "histories", release)
	if _, err := os.Stat(dir); err == nil && os.Getenv("ADHAR_RECORD_OVERWRITE") == "" {
		t.Fatalf("%s exists: a released corpus is never re-recorded", dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	// "unreleased" records only the scenarios added since the newest release;
	// a release records every scenario, as that release behaves.
	var scenarios []replayScenario
	for _, sc := range replayScenarios {
		if release != "unreleased" || sc.unreleased {
			scenarios = append(scenarios, sc)
		}
	}
	// One dev server per server-side threshold: a scenario that needs the
	// server to SUGGEST continue-as-new early gets a server configured so.
	groups := map[int][]replayScenario{}
	for _, sc := range scenarios {
		groups[sc.suggestAt] = append(groups[sc.suggestAt], sc)
	}
	for suggestAt, group := range groups {
		recordGroup(ctx, t, dir, group, suggestAt)
	}
}

func recordGroup(ctx context.Context, t *testing.T, dir string, scenarios []replayScenario, suggestAt int) {
	args := []string{"--search-attribute", SAAwaiting + "=KeywordList"}
	if suggestAt > 0 {
		args = append(args, "--dynamic-config-value", fmt.Sprintf("limit.historyCount.suggestContinueAsNew=%d", suggestAt))
	}
	srv, err := testsuite.StartDevServer(ctx, testsuite.DevServerOptions{
		CachedDownload: testsuite.CachedDownload{DestDir: os.Getenv("ADHAR_TEMPORAL_CLI_DIR")},
		LogLevel:       "error",
		// A fixed identity: the default names this machine, and these files are committed.
		ClientOptions: &client.Options{Identity: recorderIdentity},
		ExtraArgs:     args,
	})
	if err != nil {
		t.Fatalf("starting the dev server: %v", err)
	}
	defer func() { _ = srv.Stop() }()
	c := srv.Client()

	fa := &recordingActivities{starts: map[string]*StartResult{}, failFirst: map[string]bool{}}
	for _, sc := range scenarios {
		snap := scenarioSnapshot(t, sc.name, sc.spec, sc.refs)
		params, err := ResolveParameters(snap.Spec, sc.params)
		if err != nil {
			t.Fatalf("%s: %v", sc.name, err)
		}
		fa.starts[replayID(sc.name)] = &StartResult{Snapshot: snap, Parameters: params, Provenance: ProvenanceUser,
			Submitter: "alice", Groups: []string{"oidc:ws-team-acme.shop"}, RuleSet: RuleSet}
		for _, tmpl := range sc.failFirst {
			fa.failFirst[replayID(sc.name)+"/"+tmpl] = true
		}
	}
	w := worker.New(c, TaskQueue, worker.Options{Identity: recorderIdentity})
	RegisterWorkflow(w)
	w.RegisterActivityWithOptions(fa.Start, activity.RegisterOptions{Name: ActivityStart})
	w.RegisterActivityWithOptions(fa.ReadApproval, activity.RegisterOptions{Name: ActivityReadApproval})
	w.RegisterActivityWithOptions(fa.VerifyParent, activity.RegisterOptions{Name: ActivityVerifyParent})
	w.RegisterActivityWithOptions(fa.Job, activity.RegisterOptions{Name: ActivityJob})
	w.RegisterActivityWithOptions(fa.CodeWorkflow, activity.RegisterOptions{Name: ActivityCodeWorkflow})
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()

	for _, sc := range scenarios {
		wid := replayID(sc.name)
		run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: wid, TaskQueue: TaskQueue}, WorkflowType,
			RunInput{Ref: DefinitionRef{Name: sc.name}, Request: &RequestRef{Name: sc.name, UID: "uid-" + sc.name}, Parameters: sc.params, Trigger: TriggerRequest})
		if err != nil {
			t.Fatalf("%s: %v", sc.name, err)
		}
		first := run.GetRunID() // Get follows continue-as-new and moves the handle to the last segment
		drive(ctx, t, c, sc, run)
		runErr := run.Get(ctx, nil)
		if sc.drive != "cancel" && runErr != nil {
			t.Fatalf("%s: the run failed: %v", sc.name, runErr)
		}
		if sc.drive == "cancel" && !temporal.IsCanceledError(errors.Unwrap(runErr)) && !strings.Contains(fmt.Sprint(runErr), "canceled") {
			t.Fatalf("%s: the run should end cancelled: %v", sc.name, runErr)
		}
		// Every segment of a continued run: <wid>.json, then <wid>~2.json, …
		runID, name := first, wid
		for seg := 2; runID != ""; seg++ {
			runID = writeHistory(ctx, t, c, dir, wid, name, runID)
			name = fmt.Sprintf("%s~%d", wid, seg)
		}
		if sc.minSegments > 0 && !fileExists(filepath.Join(dir, fmt.Sprintf("%s~%d.json", wid, sc.minSegments))) {
			t.Fatalf("%s: expected at least %d segments (continue-as-new)", sc.name, sc.minSegments)
		}
		if len(sc.refs) > 0 {
			writeHistory(ctx, t, c, dir, wid+".main.sub", wid+".main.sub", "")
		}
	}
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

const recorderIdentity = "adhar-replay-recorder"

// drive sends the scenario's updates or cancel while the run is open.
func drive(ctx context.Context, t *testing.T, c client.Client, sc replayScenario, run client.WorkflowRun) {
	t.Helper()
	update := func(name, id string, args any) error {
		for i := 0; i < 100; i++ {
			h, err := c.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{UpdateID: id, WorkflowID: run.GetID(), RunID: run.GetRunID(),
				UpdateName: name, Args: []any{args}, WaitForStage: client.WorkflowUpdateStageCompleted})
			if err == nil {
				err = h.Get(ctx, nil)
			}
			if err != nil && (strings.Contains(err.Error(), "is waiting") || strings.Contains(err.Error(), "unknown update")) {
				time.Sleep(200 * time.Millisecond) // not waiting yet, or handlers not yet registered (no history written)
				continue
			}
			return err
		}
		return errors.New("the run never reached its approval")
	}
	switch sc.drive {
	case "approve":
		if err := update(UpdateDecide, "uid-unlisted", DecideArgs{ApprovalName: "a-unlisted", ApprovalUID: "uid-unlisted"}); err == nil {
			t.Fatalf("%s: a decision from an unlisted group was accepted", sc.name)
		}
		if err := update(UpdateDecide, "uid-admin", DecideArgs{ApprovalName: "a-admin", ApprovalUID: "uid-admin"}); err != nil {
			t.Fatalf("%s: the admin's approval was refused: %v", sc.name, err)
		}
	case "signal":
		if err := update(UpdateSignal, "sig-1", SignalArgs{Name: "hold", Payload: map[string]any{"reason": "freeze"}, RequestUID: "sig-1", Actor: "alice"}); err != nil {
			t.Fatalf("%s: %v", sc.name, err)
		}
	case "cancel":
		time.Sleep(3 * time.Second) // reserve completes, hold is sleeping
		if err := c.CancelWorkflow(ctx, run.GetID(), run.GetRunID()); err != nil {
			t.Fatal(err)
		}
	}
}

// writeHistory writes one run's history as <name>.json and returns the run
// it continued as new into ("" when it closed).
func writeHistory(ctx context.Context, t *testing.T, c client.Client, dir, wid, name, runID string) string {
	t.Helper()
	var h historypb.History
	next := ""
	it := c.GetWorkflowHistory(ctx, wid, runID, false, 0)
	for it.HasNext() {
		ev, err := it.Next()
		if err != nil {
			t.Fatalf("%s: %v", wid, err)
		}
		if a := ev.GetWorkflowExecutionContinuedAsNewEventAttributes(); a != nil {
			next = a.GetNewExecutionRunId()
		}
		h.Events = append(h.Events, ev)
	}
	b, err := protojson.MarshalOptions{Multiline: true, Indent: "  "}.Marshal(&h)
	if err != nil {
		t.Fatal(err)
	}
	// The sticky task queue is named after the host: scrub it, these files are committed.
	if host, _ := os.Hostname(); host != "" {
		b = bytes.ReplaceAll(b, []byte(host), []byte(recorderIdentity))
	}
	if err := os.WriteFile(filepath.Join(dir, name+".json"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("recorded %s: %d events", name, len(h.Events))
	return next
}

func scenarioSnapshot(t *testing.T, name, spec string, refs map[string]string) *Snapshot {
	t.Helper()
	var m map[string]any
	if err := yaml.Unmarshal([]byte(spec), &m); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	b, _ := json.Marshal(m)
	s, raw, err := ParseSpec(b)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if v := Validate(s, raw); !v.OK() {
		t.Fatalf("%s is not a valid definition: %s", name, v.Error())
	}
	hash, _ := SpecHash(m)
	snap := &Snapshot{Name: name, SpecHash: hash, Spec: s}
	for rn, rs := range refs {
		if snap.Refs == nil {
			snap.Refs = map[string]*Snapshot{}
		}
		snap.Refs[rn] = scenarioSnapshot(t, rn, rs, nil)
	}
	return snap
}

// recordingActivities return results of the real activities' shape.
type recordingActivities struct {
	starts    map[string]*StartResult
	failFirst map[string]bool
}

func (f *recordingActivities) Start(ctx context.Context, in RunInput) (*StartResult, error) {
	if r := f.starts[activity.GetInfo(ctx).WorkflowExecution.ID]; r != nil {
		return r, nil
	}
	return nil, temporal.NewNonRetryableApplicationError("no such scenario", ErrNotFound, nil)
}

func (f *recordingActivities) ReadApproval(ctx context.Context, a DecideArgs) (*Approval, error) {
	ap := &Approval{Name: a.ApprovalName, UID: a.ApprovalUID, Node: "approve", Decision: "approve",
		WorkflowID: activity.GetInfo(ctx).WorkflowExecution.ID, Actor: Actor{Username: "bob", Groups: []string{"oidc:org-acme-admin"}}}
	if a.ApprovalUID == "uid-unlisted" {
		ap.Actor = Actor{Username: "mallory", Groups: []string{"oidc:ws-team-acme.shop"}}
	}
	return ap, nil
}

func (f *recordingActivities) VerifyParent(context.Context, string, string) error { return nil }

func (f *recordingActivities) Job(ctx context.Context, s JobStep) (*StepResult, error) {
	if s.UserAttempt == 0 && f.failFirst[s.WorkflowID+"/"+s.Template] {
		return nil, temporal.NewNonRetryableApplicationError("exit code 1", StepFailed, nil)
	}
	res := &StepResult{Result: "ok " + s.NodePath}
	for _, o := range s.Outputs {
		if res.Parameters == nil {
			res.Parameters = map[string]string{}
		}
		res.Parameters[o.Name] = "1.2.3"
	}
	return res, nil
}

func (f *recordingActivities) CodeWorkflow(_ context.Context, s CodeStep) (*StepResult, error) {
	b, _ := json.Marshal(s.Input)
	return &StepResult{Result: string(b)}, nil
}
