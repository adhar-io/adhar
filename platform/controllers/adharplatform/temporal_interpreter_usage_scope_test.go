package adharplatform

import "testing"

// function-go-templating v0.12.1 drops `namespace:` from a matchLabels
// requirement, so the DurableWorkflow/DurableWorker lists arrive cluster-wide.
// On AWS (2026-12-10) one DurableWorkflow in vt-pay-dev made all eight
// TemporalNamespaces, the platform's adhar/dev/test/prod included, deploy an
// interpreter, and `interpreter: auto` keeps them. Only what lives in the
// namespace counts.
func TestOnlyTheNamespacesOwnWorkflowsWantAnInterpreter(t *testing.T) {
	s := tnDefault()
	hasInterp := func(cluster map[string][]map[string]any) bool {
		for _, d := range tnMustRender(t, s, cluster, nil) {
			if dig(d, "metadata", "annotations", "gotemplating.fn.crossplane.io/composition-resource-name") == "interp-deployment" {
				return true
			}
		}
		return false
	}
	if !hasInterp(tnCluster(s)) {
		t.Fatal("a DurableWorkflow in the namespace does not bring up its interpreter")
	}
	elsewhere := tnCluster(s)
	elsewhere["durableWorkflows"] = []map[string]any{{"apiVersion": "workflows.adhar.io/v1alpha1", "kind": "DurableWorkflow",
		"metadata": map[string]any{"name": "release-check", "namespace": "other-dev"}}}
	if hasInterp(elsewhere) {
		t.Error("a DurableWorkflow in another namespace brings up this namespace's interpreter")
	}
	elsewhere["durableWorkflows"] = nil
	elsewhere["durableWorkers"] = []map[string]any{{"apiVersion": "platform.adhar.io/v1alpha1", "kind": "DurableWorker",
		"metadata": map[string]any{"name": "orders", "namespace": "other-dev"}}}
	if hasInterp(elsewhere) {
		t.Error("a DurableWorker in another namespace brings up this namespace's interpreter")
	}
	elsewhere["durableWorkers"][0]["metadata"].(map[string]any)["namespace"] = s.ns
	if !hasInterp(elsewhere) {
		t.Error("a DurableWorker in the namespace does not bring up its interpreter")
	}
}
