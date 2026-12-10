package adharplatform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// Local–production parity is structural (pillar 4, ADR-0015): both
// ApplicationSets must wire the identical package set — same names,
// namespaces, categories and manifest paths — differing ONLY in enablement
// (a single Kind node cannot run the full catalog). Each environment config
// must mirror its ApplicationSet exactly. These tests keep that invariant
// from drifting.

type appSetElement struct {
	Name         string `json:"name"`
	Enabled      string `json:"enabled"`
	Namespace    string `json:"namespace"`
	Category     string `json:"category"`
	ManifestPath string `json:"manifestPath"`
}

func loadAppSetElements(t *testing.T, file string) []appSetElement {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "stack", file))
	if err != nil {
		t.Fatalf("reading %s: %v", file, err)
	}
	var doc struct {
		Spec struct {
			Generators []struct {
				List struct {
					Elements []appSetElement `json:"elements"`
				} `json:"list"`
			} `json:"generators"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parsing %s: %v", file, err)
	}
	if len(doc.Spec.Generators) == 0 || len(doc.Spec.Generators[0].List.Elements) == 0 {
		t.Fatalf("%s: no generator elements found", file)
	}
	return doc.Spec.Generators[0].List.Elements
}

func loadEnvPackages(t *testing.T, env string) []appSetElement {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "stack", "environments", env, "config.yaml"))
	if err != nil {
		t.Fatalf("reading %s config: %v", env, err)
	}
	var doc struct {
		Packages []appSetElement `json:"packages"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parsing %s config: %v", env, err)
	}
	return doc.Packages
}

// wiring is the identity of a package entry, everything except enablement.
func wiring(e appSetElement) [4]string {
	return [4]string{e.Name, e.Namespace, e.Category, e.ManifestPath}
}

// overlayBase maps a local overlay (<pkg>/local, a kustomization over
// ../manifests) to the base it patches, which is what production deploys: the
// same package, wired the same way, sized for one node
// (local_profile_overlays_test.go pins what each overlay may change).
func overlayBase(t *testing.T, e appSetElement) appSetElement {
	t.Helper()
	if !strings.HasSuffix(e.ManifestPath, "/local") {
		return e
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "stack", "packages", e.ManifestPath, "kustomization.yaml"))
	if err != nil || !strings.Contains(string(raw), "\n  - ../manifests\n") {
		t.Errorf("%s points at %s, which is not a kustomize overlay over ../manifests", e.Name, e.ManifestPath)
		return e
	}
	e.ManifestPath = strings.TrimSuffix(e.ManifestPath, "/local") + "/manifests"
	return e
}

// haOverlayBase maps a production HA overlay (<pkg>/manifests/ha, a
// kustomization over ../platform: the same objects with more replicas and
// disruption budgets) to the base the local profile deploys. Only production
// points at one (application/temporal, design 0029 T6-5).
func haOverlayBase(t *testing.T, e appSetElement) appSetElement {
	t.Helper()
	if !strings.HasSuffix(e.ManifestPath, "/manifests/ha") {
		return e
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "stack", "packages", e.ManifestPath, "kustomization.yaml"))
	if err != nil || !strings.Contains(string(raw), "\n  - ../platform\n") {
		t.Errorf("%s points at %s, which is not a kustomize overlay over ../platform", e.Name, e.ManifestPath)
		return e
	}
	e.ManifestPath = strings.TrimSuffix(e.ManifestPath, "/ha") + "/platform"
	return e
}

func TestLocalProductionAppSetParity(t *testing.T) {
	local := loadAppSetElements(t, "adhar-appset-local.yaml")
	prod := loadAppSetElements(t, "adhar-appset-production.yaml")

	lset := map[[4]string]bool{}
	for _, e := range local {
		lset[wiring(overlayBase(t, e))] = true
	}
	pset := map[[4]string]bool{}
	for _, e := range prod {
		pset[wiring(haOverlayBase(t, e))] = true
	}
	for w := range lset {
		if !pset[w] {
			t.Errorf("wired locally but missing from production appset: %v", w)
		}
	}
	for w := range pset {
		if !lset[w] {
			t.Errorf("wired in production but missing from local appset: %v", w)
		}
	}

	// Every package enabled locally must be enabled in production too — the
	// curated local core is a subset of production, never a divergence.
	prodEnabled := map[string]bool{}
	for _, e := range prod {
		prodEnabled[e.Name] = e.Enabled == "true"
	}
	// The only exceptions: packages that exist BECAUSE the local cluster is a
	// single small node, and would be wrong anywhere else.
	localOnly := map[string]bool{
		// Caps CPU requests at 20m so the platform schedules on one 4-vCPU
		// Kind node; on a cloud cluster requests drive the autoscaler.
		"adhar-local-budget": true,
	}
	for _, e := range local {
		if e.Enabled == "true" && !prodEnabled[e.Name] && !localOnly[e.Name] {
			t.Errorf("package %q enabled locally but disabled in production — local must stay a subset", e.Name)
		}
	}

	// Every enabled package must have manifests on disk.
	for _, set := range [][]appSetElement{local, prod} {
		for _, e := range set {
			if e.Enabled != "true" {
				continue
			}
			dir := filepath.Join("..", "..", "stack", "packages", e.ManifestPath)
			if st, err := os.Stat(dir); err != nil || !st.IsDir() {
				t.Errorf("package %q enabled but manifests missing at %s", e.Name, e.ManifestPath)
			}
		}
	}
}

func TestEnvironmentConfigsMatchAppSets(t *testing.T) {
	// `env` is a directory in the environments repo; `appset` is a PROFILE.
	// They are different vocabularies: the profile is "local Kind" versus "any
	// cloud", the environment is where a team's software runs. The cloud
	// profile deploys the platform that the prod environment lives on, so
	// those two pair up — but prod is spelled `prod`, like the namespace
	// `adhar up` creates and the Kargo stage that promotes into it. This read
	// `production` until the environments repo was brought in line with the
	// rest of the platform (2026-10-04); see environment_model_test.go.
	cases := []struct {
		env    string
		appset string
	}{
		{"local", "adhar-appset-local.yaml"},
		{"prod", "adhar-appset-production.yaml"},
	}
	for _, tc := range cases {
		elements := loadAppSetElements(t, tc.appset)
		packages := loadEnvPackages(t, tc.env)

		want := map[[4]string]string{}
		for _, e := range elements {
			want[wiring(e)] = e.Enabled
		}
		got := map[[4]string]string{}
		for _, p := range packages {
			got[wiring(p)] = p.Enabled
		}
		for w, enabled := range want {
			if got[w] != enabled {
				t.Errorf("%s: %v enabled=%q in appset but %q in environments/%s/config.yaml", tc.env, w[0], enabled, got[w], tc.env)
			}
		}
		if len(got) != len(want) {
			t.Errorf("%s: appset wires %d packages, config lists %d — keep them in sync", tc.env, len(want), len(got))
		}
	}
}
