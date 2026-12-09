package adharplatform

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"sigs.k8s.io/yaml"
)

// AKS's Admissions Enforcer rewrites every admission webhook's namespaceSelector
// as field manager `admissionsenforcer`; without an ignore rule for that manager
// five applications stayed OutOfSync for ever on the first managed AKS run
// (2026-12-09). The rule must be in BOTH generated manifests — what runs — and
// both values files — what the next render keeps.
func TestArgoCDIgnoresTheAKSAdmissionsEnforcer(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{
		"resource.customizations.ignoreDifferences.admissionregistration.k8s.io_MutatingWebhookConfiguration",
		"resource.customizations.ignoreDifferences.admissionregistration.k8s.io_ValidatingWebhookConfiguration",
	}
	check := func(where string, data map[string]string) {
		for _, k := range keys {
			var rule struct {
				ManagedFieldsManagers []string `json:"managedFieldsManagers"`
			}
			if err := yaml.Unmarshal([]byte(data[k]), &rule); err != nil || !slices.Contains(rule.ManagedFieldsManagers, "admissionsenforcer") {
				t.Errorf("%s: %s does not ignore the admissionsenforcer manager (%q)", where, k, data[k])
			}
		}
	}
	for _, rel := range []string{
		"platform/controllers/adharplatform/resources/argocd/install.yaml",
		"platform/controllers/adharplatform/resources/argocd/install-ha.yaml",
	} {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		var found map[string]string
		for _, doc := range bytes.Split(b, []byte("\n---")) {
			var cm struct {
				Kind     string                `json:"kind"`
				Metadata struct{ Name string } `json:"metadata"`
				Data     map[string]string     `json:"data"`
			}
			if yaml.Unmarshal(doc, &cm) == nil && cm.Kind == "ConfigMap" && cm.Metadata.Name == "argocd-cm" {
				found = cm.Data
			}
		}
		if found == nil {
			t.Fatalf("%s: no argocd-cm", rel)
		}
		check(rel, found)
	}
	for _, rel := range []string{"hack/argocd/values.yaml", "hack/argocd/values-ha.yaml"} {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		var v struct {
			Configs struct {
				CM map[string]any `json:"cm"`
			} `json:"configs"`
		}
		if err := yaml.Unmarshal(b, &v); err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		data := map[string]string{}
		for k, val := range v.Configs.CM {
			if s, ok := val.(string); ok {
				data[k] = s
			}
		}
		check(rel, data)
	}
}
