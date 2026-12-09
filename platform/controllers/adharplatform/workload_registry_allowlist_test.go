package adharplatform

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// A vcluster's pods run on the HOST, in `dp-<name>`, so the host's admission
// policies judge every agent the workload ApplicationSet installs on a plane —
// and `dp-<name>` is not a platform namespace. The registry allowlist did not
// carry `reg.kyverno.io`, where Kyverno 1.20 publishes its images, so on AKS
// (2026-12-10) the enforce stage refused the plane's Kyverno PreSync hook pod,
// the hook timed out, and the plane never reached AgentsReady. Every image the
// workload ApplicationSet places must pass both stages of the allowlist.
func TestWorkloadPlaneImagesPassTheRegistryAllowlist(t *testing.T) {
	root := stackRoot(t)
	allow := map[string]map[string]bool{}
	for _, stage := range []string{"audit", "enforce"} {
		allow[stage] = registryAllowlist(t, filepath.Join(root, "packages/security/adhar-supply-chain-policies/manifests", stage, "restrict-image-registries.yaml"))
	}

	raw, err := os.ReadFile(filepath.Join(root, "adhar-appset-workload.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	imageLine := regexp.MustCompile(`(?m)^\s*(?:-\s*)?image:\s*"?([^"\s{}]+)"?\s*$`)
	seen := 0
	for _, p := range regexp.MustCompile(`(?m)^\s*manifestPath:\s*"?([^"\s]+)"?\s*$`).FindAllStringSubmatch(string(raw), -1) {
		dir := filepath.Join(root, "packages", p[1])
		files, _ := filepath.Glob(filepath.Join(dir, "*.yaml"))
		for _, f := range files {
			body, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range imageLine.FindAllStringSubmatch(string(body), -1) {
				seen++
				reg := imageRegistry(m[1])
				for stage, ok := range allow {
					if !ok[reg] {
						t.Errorf("%s places %s, whose registry %q the %s stage of restrict-image-registries refuses", p[1], m[1], reg, stage)
					}
				}
			}
		}
	}
	if seen < 10 {
		t.Fatalf("found %d images across the workload packages; the pattern no longer reads them", seen)
	}
}

func registryAllowlist(t *testing.T, path string) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Spec struct {
			Variables []struct {
				Name       string `json:"name"`
				Expression string `json:"expression"`
			} `json:"variables"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, v := range doc.Spec.Variables {
		if v.Name == "allowedRegistries" {
			for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(v.Expression, -1) {
				out[m[1]] = true
			}
		}
	}
	if len(out) == 0 {
		t.Fatalf("%s: no allowedRegistries variable", path)
	}
	return out
}

// imageRegistry normalises a reference the way Kyverno's
// parseImageReference(...).registry() does: a first path segment that looks
// like a host (a dot, a port, or localhost) is the registry, anything else is
// Docker Hub.
func imageRegistry(ref string) string {
	first, _, found := strings.Cut(ref, "/")
	if found && (strings.ContainsAny(first, ".:") || first == "localhost") {
		return first
	}
	return "docker.io"
}
