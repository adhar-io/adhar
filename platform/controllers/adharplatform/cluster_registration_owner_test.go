package adharplatform

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A Cluster XR the DataPlane controller created is registered with Argo CD by
// that controller, with a ServiceAccount token of its own on the plane. If the
// composition registered it as well, two cluster Secrets would carry the same
// server and the same adhar.io/cluster label, and the workload ApplicationSet
// would generate every app twice under one name.
func TestADataPlaneClusterIsRegisteredOnlyByTheDataPlane(t *testing.T) {
	params := `
    provider: GCP_GKE
    region: asia-southeast2-a
    version: "1.36"
    nodePools: [{name: default, instanceType: e2-standard-4, count: 1}]`
	registrations := func(req map[string]any) int {
		n := 0
		for _, d := range renderCompositionSteps(t, req, "compositions", "cluster", "gcp-gke.yaml") {
			if m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any); m != nil && m["kind"] == "Secret" {
				n++
			}
		}
		return n
	}
	if got := registrations(gkeClusterRequest(params, true)); got != 1 {
		t.Fatalf("a Cluster nobody else registers composed %d Argo CD registrations, want 1", got)
	}
	owned := gkeClusterRequest(params, true)
	xr := dig(owned, "observed", "composite", "resource").(map[string]any)
	xr["metadata"].(map[string]any)["labels"] = map[string]any{"adhar.io/dataplane": "gke-jkt"}
	if got := registrations(owned); got != 0 {
		t.Errorf("a DataPlane's Cluster composed %d Argo CD registrations of its own, want 0", got)
	}
}

// Every cloud's register-argocd step must honour the same ownership rule.
func TestEveryClusterCompositionLeavesADataPlanesRegistrationToIt(t *testing.T) {
	dir := filepath.Join(controlPlaneDir(t), "compositions", "cluster")
	reads := regexp.MustCompile(`\$dataPlane := dig "metadata" "labels" "adhar\.io/dataplane" "" \$xr`)
	gate := regexp.MustCompile(`\{\{- if and [^}]*\(not \$dataPlane\) \}\}\n(?:.*\n){0,12}.*composition-resource-name: argocd-cluster-registration`)
	files, _ := filepath.Glob(filepath.Join(dir, "*.yaml"))
	checked := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		if !strings.Contains(s, "argocd-cluster-registration") {
			continue
		}
		checked++
		if !reads.MatchString(s) || !gate.MatchString(s) {
			t.Errorf("%s registers the cluster with Argo CD without skipping a DataPlane's Cluster", filepath.Base(f))
		}
	}
	if checked < 5 {
		t.Fatalf("checked %d registering compositions, want the five clouds", checked)
	}
}
