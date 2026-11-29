package adharplatform

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The ai-workload-isolation MutatingPolicy finds the adhar-gpu-passthrough
// ConfigMap with resource.List by LABEL, then by name, because resource.Get
// errors on a missing ConfigMap and an error discards every mutation of the
// policy (Kyverno 1.20 migration, 2026-11-28). That makes the ConfigMap's label
// part of the contract between two packages: drop it from gpu-operator's
// passthrough.yaml, or change the selector in the policy, and the lookup finds
// nothing, which reads exactly like "not configured" — microVM GPU pods keep
// asking for nvidia.com/gpu and stay Pending on every passthrough node.
func TestTheGpuPassthroughConfigMapCarriesTheLabelTheIsolationPolicyReads(t *testing.T) {
	pol, err := os.ReadFile(filepath.Join(pkgs, "security", "adhar-kyverno-policies", "manifests", "ai-workload-isolation.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	// resource.List('v1', 'configmaps', '<ns>', {'<k>': '<v>', ...}) ... cm.metadata.name == '<name>'
	call := regexp.MustCompile(`resource\.List\(\s*'v1',\s*'configmaps',\s*'([^']+)',\s*\{([^}]*)\}\)`).FindSubmatch(pol)
	if call == nil {
		t.Fatal("ai-workload-isolation no longer lists the passthrough ConfigMap with resource.List('v1', 'configmaps', <ns>, {<labels>})")
	}
	name := regexp.MustCompile(`cm\.metadata\.name\s*==\s*'([^']+)'`).FindSubmatch(pol)
	if name == nil {
		t.Fatal("ai-workload-isolation no longer picks the passthrough ConfigMap by name")
	}
	selector := map[string]string{}
	for _, kv := range regexp.MustCompile(`'([^']+)'\s*:\s*'([^']*)'`).FindAllSubmatch(call[2], -1) {
		selector[string(kv[1])] = string(kv[2])
	}
	if len(selector) == 0 {
		t.Fatal("the passthrough lookup has an empty label selector: it would list every ConfigMap in the namespace on each admission")
	}

	raw, err := os.ReadFile(filepath.Join(pkgs, "infrastructure", "gpu-operator", "manifests", "passthrough.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, doc := range strings.Split(string(raw), "\n---") {
		var cm struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name      string            `json:"name"`
				Namespace string            `json:"namespace"`
				Labels    map[string]string `json:"labels"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(doc), &cm); err != nil {
			t.Fatal(err)
		}
		if cm.Kind != "ConfigMap" || cm.Metadata.Name != string(name[1]) {
			continue
		}
		found = true
		if cm.Metadata.Namespace != string(call[1]) {
			t.Errorf("ConfigMap %s ships in %q; the policy lists %q", cm.Metadata.Name, cm.Metadata.Namespace, call[1])
		}
		for k, v := range selector {
			if cm.Metadata.Labels[k] != v {
				t.Errorf("ConfigMap %s lacks the label %s=%s the isolation policy selects it by", cm.Metadata.Name, k, v)
			}
		}
	}
	if !found {
		t.Errorf("gpu-operator ships no ConfigMap %s, the one the isolation policy reads", name[1])
	}
}
