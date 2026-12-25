package adharplatform

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Enabling adhar-scorecards published nothing for up to 30 minutes: the
// scorer is a CronJob on */30, and until its first tick writes
// adhar-system/adhar-scorecards the Console says "Not available — scores are
// catalog-derived" about a package that is installed and Healthy (Kind,
// 2026-12-25: enabled 17:43, first score 18:00). A PostSync Job runs the same
// scorer as soon as the package syncs.
//
// The Job is a copy of the CronJob's pod, and a copy drifts: a new env var, a
// bumped image or a tighter limit lands in one and not the other, and the
// first score is computed differently from every later one. So the two pod
// specs must be identical apart from the command, and the command must not be
// able to fail the sync — a PostSync hook that fails holds the app Degraded,
// over a score the CronJob will produce anyway.
func TestScorecardFirstRunMatchesTheCronJob(t *testing.T) {
	file := filepath.Join(stackPackagesDir(t), "application", "adhar-scorecards", "manifests", "scorer-cronjob.yaml")
	var cron, job map[string]any
	for _, doc := range yamlDocs(t, file) {
		md, _ := doc["metadata"].(map[string]any)
		switch {
		case doc["kind"] == "CronJob" && md["name"] == "adhar-scorecard-scorer":
			cron = doc
		case doc["kind"] == "Job" && md["name"] == "adhar-scorecard-first-score":
			job = doc
		}
	}
	if cron == nil {
		t.Fatal("CronJob adhar-scorecard-scorer not found")
	}
	if job == nil {
		t.Fatal("Job adhar-scorecard-first-score not found: without it the Console has no scores for up to 30 minutes after the package is enabled")
	}

	ann, _ := job["metadata"].(map[string]any)["annotations"].(map[string]any)
	if ann["argocd.argoproj.io/hook"] != "PostSync" {
		t.Errorf("the first-score Job must be a PostSync hook (it needs the script and config ConfigMaps and the RBAC applied first), got %v", ann["argocd.argoproj.io/hook"])
	}
	if ann["argocd.argoproj.io/hook-delete-policy"] != "BeforeHookCreation" {
		t.Errorf("hook-delete-policy must be BeforeHookCreation, or the next sync cannot create the Job again: got %v", ann["argocd.argoproj.io/hook-delete-policy"])
	}

	cronPod := deepCopyMap(digMap(cron, "spec", "jobTemplate", "spec", "template", "spec"))
	jobPod := deepCopyMap(digMap(job, "spec", "template", "spec"))
	if cronPod == nil || jobPod == nil {
		t.Fatal("could not read the pod specs")
	}

	command := func(pod map[string]any) []any {
		cs, _ := pod["containers"].([]any)
		if len(cs) != 1 {
			t.Fatalf("expected one container, got %d", len(cs))
		}
		c := cs[0].(map[string]any)
		cmd, _ := c["command"].([]any)
		delete(c, "command")
		return cmd
	}
	cronCmd, jobCmd := command(cronPod), command(jobPod)
	if !reflect.DeepEqual(cronPod, jobPod) {
		t.Errorf("the first-score Job's pod differs from the CronJob's beyond the command — the first score would be computed differently:\nCronJob: %v\nJob:     %v", cronPod, jobPod)
	}

	joined := ""
	for _, a := range jobCmd {
		joined += a.(string) + " "
	}
	script := ""
	if len(cronCmd) == 2 {
		script, _ = cronCmd[1].(string)
	}
	if script == "" || !strings.Contains(joined, script) {
		t.Errorf("the first-score Job must run the CronJob's script %q, got %q", script, joined)
	}
	if !strings.Contains(joined, "||") {
		t.Errorf("a failed first score must not fail the PostSync hook (the app would read Degraded); got %q", joined)
	}
}

// digMap walks nested maps; nil when any step is missing.
func digMap(m map[string]any, path ...string) map[string]any {
	for _, p := range path {
		m, _ = m[p].(map[string]any)
	}
	return m
}

func deepCopyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = deepCopyAny(v)
	}
	return out
}

func deepCopyAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return deepCopyMap(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = deepCopyAny(e)
		}
		return out
	default:
		return x
	}
}
