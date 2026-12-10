/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"go.temporal.io/sdk/client"
	sdklog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// corpus lists every recorded history: testdata/histories/<release>/<wid>.json.
func corpus(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("testdata", "histories", "*", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	if len(files) == 0 {
		t.Fatal("the replay corpus is empty: record it with TestRecordReplayCorpus (replay_record_test.go)")
	}
	return files
}

// replay re-runs the CURRENT workflow code over one recorded history. The
// workflow id is the file name: the interpreter derives child ids and Job
// names from it, so it must be the one the history was recorded under.
func replay(t *testing.T, file string) error {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h, err := client.HistoryFromJSON(f, client.HistoryJSONOptions{})
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	r := worker.NewWorkflowReplayer()
	RegisterWorkflow(r)
	// <wid>.json, and <wid>~N.json for the Nth segment of a continued run.
	wid, _, _ := strings.Cut(strings.TrimSuffix(filepath.Base(file), ".json"), "~")
	return r.ReplayWorkflowHistoryWithOptions(sdklog.NewStructuredLogger(slog.New(slog.NewTextHandler(io.Discard, nil))), h,
		worker.ReplayWorkflowHistoryOptions{OriginalExecution: workflow.Execution{ID: wid}})
}

// INV-T10, T1 acceptance 7: every history an interpreter release recorded
// replays on the current code. A behavioural change that is not behind
// workflow.GetVersion fails here, not on every open run at the next rollout.
func TestInterpreterReplaysEveryReleasedHistory(t *testing.T) {
	for _, file := range corpus(t) {
		if err := replay(t, file); err != nil {
			t.Errorf("%s no longer replays: %v", file, err)
		}
	}
}

// §7.4: validation is RECORDED (the start activity's result), never replayed.
// A later release that tightens a rule — here, one refusing every definition —
// changes what new runs accept and leaves every recorded run replaying.
func TestTighterRulesDoNotBreakRecordedRuns(t *testing.T) {
	valid := doc(t, stepsDoc)
	tighterRules = func(_ *Spec, v *Verdict) { v.errf("spec", "a rule added after these runs started refuses everything") }
	defer func() { tighterRules = nil }()
	if v := Validate(valid, nil); v.OK() {
		t.Fatal("the tightened rule set is not in force")
	}
	for _, file := range corpus(t) {
		if err := replay(t, file); err != nil {
			t.Errorf("%s does not replay under a tighter rule set: %v", file, err)
		}
	}
}

// The corpus must hold a history for every released behaviour it claims to:
// a scenario that was dropped silently is a behaviour nothing guards.
func TestReplayCorpusCoversEveryScenario(t *testing.T) {
	have := map[string]bool{}
	for _, f := range corpus(t) {
		have[strings.TrimSuffix(filepath.Base(f), ".json")] = true
	}
	for _, sc := range replayScenarios {
		if !sc.unreleased && !have[replayID(sc.name)] {
			t.Errorf("scenario %s has no recorded history", sc.name)
		}
	}
}
