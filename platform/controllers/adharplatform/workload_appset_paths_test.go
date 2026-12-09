package adharplatform

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/yaml"
)

// Every package the workload ApplicationSet places on a data plane must exist.
// It sits beside the local and production sets but nothing checked it: when
// security/kyverno-policies was renamed adhar-kyverno-policies (2026-10-24),
// every data plane's policy app failed with "app path does not exist", and the
// first composite plane on GKE (2026-12-09) was the first to show it.
func TestEveryWorkloadPackageExists(t *testing.T) {
	root := stackRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "adhar-appset-workload.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	paths := regexp.MustCompile(`(?m)^\s*manifestPath:\s*"?([^"\s]+)"?\s*$`).FindAllStringSubmatch(string(raw), -1)
	if len(paths) < 5 {
		t.Fatalf("found %d manifestPaths in the workload ApplicationSet; the pattern no longer reads it", len(paths))
	}
	for _, m := range paths {
		if st, err := os.Stat(filepath.Join(root, "packages", m[1])); err != nil || !st.IsDir() {
			t.Errorf("the workload ApplicationSet places %s, which does not exist", m[1])
		}
	}
}

// What each kind of plane receives, read from the ApplicationSet's own cluster
// selectors: every plane gets the four agents, and metrics-server lands only
// where nothing beneath the plane serves metrics.k8s.io.
func TestEachPlaneGetsTheAgentsAndAtMostOneMetricsAPI(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(stackRoot(t), "adhar-appset-workload.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Spec struct {
			Generators []struct {
				Matrix struct {
					Generators []struct {
						Clusters *struct {
							Selector metav1.LabelSelector `json:"selector"`
						} `json:"clusters"`
						List *struct {
							Elements []map[string]string `json:"elements"`
						} `json:"list"`
					} `json:"generators"`
				} `json:"matrix"`
			} `json:"generators"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	placed := func(planeLabels map[string]string) map[string]int {
		got := map[string]int{}
		for _, g := range doc.Spec.Generators {
			var sel labels.Selector
			var pkgs []string
			for _, sub := range g.Matrix.Generators {
				if sub.Clusters != nil {
					s, err := metav1.LabelSelectorAsSelector(&sub.Clusters.Selector)
					if err != nil {
						t.Fatal(err)
					}
					sel = s
				}
				if sub.List != nil {
					for _, e := range sub.List.Elements {
						if e["enabled"] == "true" {
							pkgs = append(pkgs, e["packageName"])
						}
					}
				}
			}
			if sel != nil && sel.Matches(labels.Set(planeLabels)) {
				for _, p := range pkgs {
					got[p]++
				}
			}
		}
		return got
	}
	agents := []string{"kyverno", "kyverno-policies", "alloy", "external-secrets"}
	for name, c := range map[string]struct {
		labels  map[string]string
		metrics int
	}{
		"composite GKE":                        {map[string]string{"adhar.io/cluster": "a", "adhar.io/dataplane-mode": "composite", "adhar.io/metrics-api": "provided"}, 0},
		"composite EKS":                        {map[string]string{"adhar.io/cluster": "a", "adhar.io/dataplane-mode": "composite"}, 1},
		"vcluster":                             {map[string]string{"adhar.io/cluster": "a", "adhar.io/dataplane-mode": "vcluster", "adhar.io/metrics-api": "provided"}, 0},
		"vcluster registered before the label": {map[string]string{"adhar.io/cluster": "a", "adhar.io/dataplane-mode": "vcluster"}, 0},
		"Cluster XR registered by its composition": {map[string]string{"adhar.io/cluster": "a"}, 1},
	} {
		got := placed(c.labels)
		for _, a := range agents {
			if got[a] != 1 {
				t.Errorf("%s: %s placed %d times, want once", name, a, got[a])
			}
		}
		if got["metrics-server"] != c.metrics {
			t.Errorf("%s: metrics-server placed %d times, want %d", name, got["metrics-server"], c.metrics)
		}
	}
	if got := placed(map[string]string{"adhar.io/dataplane-mode": "composite"}); len(got) != 0 {
		t.Errorf("the management cluster (no adhar.io/cluster) was given %v", got)
	}
}

// The workload ApplicationSet reads packages as plain directories, which apply
// every file as an object. A package carrying a kustomization.yaml (the base
// of its local overlay) would be applied as a `Kustomization` object, and the
// sync fails — kyverno on every data plane did, from 2026-12-08.
func TestWorkloadDirectoriesLeaveKustomizationFilesOut(t *testing.T) {
	root := stackRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "adhar-appset-workload.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*exclude:\s*"\{([^}]*)\}"`).FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatal("the workload ApplicationSet has no directory exclude glob")
	}
	excluded := func(name string) bool {
		for _, pat := range regexp.MustCompile(`,`).Split(m[1], -1) {
			if ok, _ := filepath.Match(pat, name); ok {
				return true
			}
		}
		return false
	}
	for _, p := range regexp.MustCompile(`(?m)^\s*manifestPath:\s*"?([^"\s]+)"?\s*$`).FindAllStringSubmatch(string(raw), -1) {
		if _, err := os.Stat(filepath.Join(root, "packages", p[1], "kustomization.yaml")); err == nil && !excluded("kustomization.yaml") {
			t.Errorf("%s carries a kustomization.yaml the workload directory source would apply as an object", p[1])
		}
	}
}
