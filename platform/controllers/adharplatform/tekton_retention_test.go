package adharplatform

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// PipelineRun retention is ONE policy, counted per pipeline AND application
// (2026-12-17). Every service builds through the single `app-ci` pipeline, and
// a second pruner kept only the newest 3 finished runs per PIPELINE: on the
// DigitalOcean cluster the runs of reactapp, batch-job and transaction-service
// were deleted within the hour because three other services had built after
// them, and those services looked as if CI had never been triggered. The
// EventListener log showed a PipelineRun created for every push.

var deletesPipelineRuns = regexp.MustCompile(`delete["',\s]+pipelineruns?\b`)

func TestOnlyOnePrunerDeletesPipelineRuns(t *testing.T) {
	root := filepath.Join(stackRoot(t), "packages")
	var pruners []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !(strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yaml.tmpl")) {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, raw := range strings.Split(string(b), "\n---") {
			var doc map[string]any
			if yaml.Unmarshal([]byte(raw), &doc) != nil || doc["kind"] != "CronJob" {
				continue
			}
			// The raw document: a pruner may call kubectl from shell or from
			// an embedded script (python's ["kubectl", "delete", "pipelinerun"]).
			if deletesPipelineRuns.MatchString(raw) {
				rel, _ := filepath.Rel(root, path)
				pruners = append(pruners, fmt.Sprintf("%s (%s)", sgDig(doc, "metadata", "name"), rel))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"tekton-pipelinerun-pruner (application/tekton/manifests/pruner.yaml)"}
	if !slices.Equal(pruners, want) {
		t.Errorf("CronJobs that delete PipelineRuns: %v, want only %v; a second, shorter policy erases the "+
			"history the first one keeps, and a service whose runs it deleted looks as if CI never ran", pruners, want)
	}
}

type synthRun struct {
	name, pipeline, app, status string
	age                         time.Duration
}

func TestThePrunerKeepsEachApplicationsHistory(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed")
	}
	cj := findDoc(t, docsOf(t, "application/tekton/manifests/pruner.yaml"), "CronJob", "tekton-pipelinerun-pruner")
	script, _ := sgDig(cj, "spec", "jobTemplate", "spec", "template", "spec", "containers", 0, "args", 0).(string)
	m := regexp.MustCompile(`(?s)--argjson days "\$KEEP_DAYS" '(.*?)'\s*> /tmp/doomed`).FindStringSubmatch(script)
	if m == nil {
		t.Fatal("cannot find the pruner's jq program in tekton-pipelinerun-pruner")
	}
	env := map[string]string{}
	for _, e := range sgDig(cj, "spec", "jobTemplate", "spec", "template", "spec", "containers", 0, "env").([]any) {
		em := e.(map[string]any)
		env[fmt.Sprint(em["name"])] = fmt.Sprint(em["value"])
	}

	day := 24 * time.Hour
	var runs []synthRun
	// A busy service: 30 green runs, all past the 7-day floor.
	for i := 0; i < 30; i++ {
		runs = append(runs, synthRun{fmt.Sprintf("app-ci-busy-%02d", i), "app-ci", "busy", "True", 8*day + time.Duration(i)*time.Hour})
	}
	// Five quiet services, one old run each, built BEFORE the busy one.
	for _, a := range []string{"reactapp", "batch-job", "transaction-service", "workflow", "qua-service"} {
		runs = append(runs, synthRun{"app-ci-" + a, "app-ci", a, "True", 20 * day})
	}
	// A quiet service's old failure, and a run still executing.
	runs = append(runs,
		synthRun{"app-ci-node-func-failed", "app-ci", "node-func", "False", 30 * day},
		synthRun{"app-ci-node-func-running", "app-ci", "node-func", "Unknown", 40 * day})

	var items []any
	now := time.Now().UTC()
	for _, r := range runs {
		labels := map[string]any{"tekton.dev/pipeline": r.pipeline}
		if r.app != "" {
			labels["adhar.io/app"] = r.app
		}
		at := now.Add(-r.age).Format(time.RFC3339)
		items = append(items, map[string]any{
			"metadata": map[string]any{"name": r.name, "labels": labels, "creationTimestamp": at},
			"status": map[string]any{"completionTime": at,
				"conditions": []any{map[string]any{"type": "Succeeded", "status": r.status}}},
		})
	}
	in, _ := json.Marshal(map[string]any{"items": items})
	cmd := exec.Command("jq", "-r", "--argjson", "keep", env["KEEP_PER_PIPELINE"],
		"--argjson", "keepFailed", env["KEEP_FAILED_PER_PIPELINE"], "--argjson", "days", env["KEEP_DAYS"], m[1])
	cmd.Stdin = strings.NewReader(string(in))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("running the pruner's jq program: %v\n%s", err, out)
	}
	var doomed []string
	for _, l := range strings.Fields(string(out)) {
		doomed = append(doomed, l)
	}
	slices.Sort(doomed)
	var want []string
	for i := 20; i < 30; i++ { // the busy service keeps its newest 20
		want = append(want, fmt.Sprintf("app-ci-busy-%02d", i))
	}
	if !slices.Equal(doomed, want) {
		t.Errorf("the pruner deletes %v, want only the busy service's runs beyond its 20 (%v); every other "+
			"service's last run must survive however busy the shared app-ci pipeline is", doomed, want)
	}
}
