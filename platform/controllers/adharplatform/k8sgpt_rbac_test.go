package adharplatform

import (
	"fmt"
	"slices"
	"testing"

	"adhar-io/adhar/api/v1alpha1"
)

// Every analyzer the K8sGPT CR enables must be able to LIST what it walks, or
// it reports nothing and says so only in the scanner's log. The Security
// analyzer lists RoleBindings at the cluster scope; the scanner logged
// `cannot list resource "rolebindings"` on every run of the first GCP
// bring-up (2026-12-05). And k8sgpt reads, never Secrets.
func TestK8sGPTAnalyzersCanReadWhatTheyWalk(t *testing.T) {
	docs := renderedStackDocs(t, "ai/k8sgpt/manifests/k8sgpt.yaml.tmpl", v1alpha1.BuildCustomizationSpec{AIConfigured: true, AIModelsEnabled: true})
	var rules []any
	var filters []string
	for _, d := range docs {
		switch {
		case d["kind"] == "ClusterRole" && dig(d, "metadata", "name") == "k8sgpt-analyzers":
			rules = toSlice(d["rules"])
		case d["kind"] == "K8sGPT":
			filters = toStrings(dig(d, "spec", "filters"))
		}
	}
	if rules == nil {
		t.Fatal("no ClusterRole k8sgpt-analyzers")
	}
	grants := func(group, resource string) bool {
		for _, r := range rules {
			m := r.(map[string]any)
			if !slices.Contains(toStrings(m["apiGroups"]), group) {
				continue
			}
			res := toStrings(m["resources"])
			if (slices.Contains(res, resource) || slices.Contains(res, "*")) && slices.Contains(toStrings(m["verbs"]), "list") {
				return true
			}
		}
		return false
	}
	if slices.Contains(filters, "Security") {
		for _, res := range []string{"roles", "rolebindings", "clusterroles", "clusterrolebindings"} {
			if !grants("rbac.authorization.k8s.io", res) {
				t.Errorf("the Security analyzer is enabled but k8sgpt-analyzers cannot list %s", res)
			}
		}
	}
	for _, r := range rules {
		m := r.(map[string]any)
		if slices.Contains(toStrings(m["apiGroups"]), "") && slices.Contains(toStrings(m["resources"]), "secrets") {
			t.Errorf("k8sgpt must never read Secrets: %v", m)
		}
		for _, v := range toStrings(m["verbs"]) {
			if !slices.Contains([]string{"get", "list", "watch"}, v) {
				t.Errorf("k8sgpt-analyzers is read-only; rule %s grants %q", fmt.Sprint(m["resources"]), v)
			}
		}
	}
}
