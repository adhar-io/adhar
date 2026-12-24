package adharplatform

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// KubePodNotReady fired on every Tekton task pod that lived longer than 15
// minutes: a task runs its steps as containers one after another, an exited
// container is not ready, so the pod reads Ready=False from its first finished
// step on. Every app-ci run that waited in scan-gate for a reviewer raised a
// warning alert and a Notification Center entry about a pod working as designed
// (2026-12-24). The chart's rule exempts Job-owned pods only, so the package
// switches it off and ships its own copy that exempts TaskRun-owned pods too.
//
// These guards hold the two halves together: the chart's copy off (or there
// are two alerts, one still firing on task pods), exactly one KubePodNotReady
// in the package, and that one exempting TaskRun.
func TestKubePodNotReadyExemptsTektonTaskPods(t *testing.T) {
	dir := filepath.Join(stackPackagesDir(t), "observability", "kube-prometheus")

	var values struct {
		DefaultRules struct {
			Disabled map[string]bool `json:"disabled"`
		} `json:"defaultRules"`
	}
	raw, err := os.ReadFile(filepath.Join(dir, "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatalf("values.yaml: %v", err)
	}
	if !values.DefaultRules.Disabled["KubePodNotReady"] {
		t.Error("values.yaml must set defaultRules.disabled.KubePodNotReady: true — the chart's copy fires on every Tekton task pod")
	}

	files, err := filepath.Glob(filepath.Join(dir, "manifests", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	type found struct{ file, expr string }
	var rules []found
	for _, f := range files {
		for _, doc := range yamlDocs(t, f) {
			if doc["kind"] != "PrometheusRule" {
				continue
			}
			spec, _ := doc["spec"].(map[string]any)
			groups, _ := spec["groups"].([]any)
			for _, g := range groups {
				gm, _ := g.(map[string]any)
				rs, _ := gm["rules"].([]any)
				for _, r := range rs {
					rm, _ := r.(map[string]any)
					if rm["alert"] == "KubePodNotReady" {
						expr, _ := rm["expr"].(string)
						rules = append(rules, found{filepath.Base(f), expr})
					}
				}
			}
		}
	}
	if len(rules) != 1 {
		t.Fatalf("want exactly one KubePodNotReady in the kube-prometheus package, found %d: %v (regenerate install.yaml with generate-manifests.sh after changing values.yaml)", len(rules), rules)
	}
	if rules[0].file != "kube-pod-not-ready.yaml" {
		t.Errorf("KubePodNotReady comes from %s, want kube-pod-not-ready.yaml", rules[0].file)
	}

	m := regexp.MustCompile(`kube_pod_owner\{owner_kind!~"([^"]*)"\}`).FindStringSubmatch(rules[0].expr)
	if m == nil {
		t.Fatalf("KubePodNotReady must exclude owners with kube_pod_owner{owner_kind!~\"…\"}; expr:\n%s", rules[0].expr)
	}
	exempt := map[string]bool{}
	for _, k := range strings.Split(m[1], "|") {
		exempt[k] = true
	}
	for _, k := range []string{"Job", "TaskRun"} {
		if !exempt[k] {
			t.Errorf("KubePodNotReady must exempt %s-owned pods; it exempts %q", k, m[1])
		}
	}
}
