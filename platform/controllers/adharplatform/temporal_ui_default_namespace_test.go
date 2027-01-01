package adharplatform

import (
	"path/filepath"
	"testing"
)

// The Temporal UI opens namespace `default` unless TEMPORAL_DEFAULT_NAMESPACE
// names another, and this platform never creates `default` (namespaces come
// only from the TemporalNamespace composition; the chart's namespace creation
// is off). Without it every page opened on "Unable to fetch namespace" while
// the namespace list itself loaded fine. The default must be the code
// namespace of the stack's own Project — the one namespace that exists on
// every cluster running this package.
func TestTemporalUIOpensANamespaceThePlatformCreates(t *testing.T) {
	var project string
	for _, d := range yamlDocs(t, filepath.Join(stackRoot(t), "packages", "application",
		"adhar-supply-chain", "manifests", "95-default-tenancy.yaml")) {
		if d["kind"] == "Project" {
			project, _ = dig(d, "spec", "parameters", "name").(string)
		}
	}
	if project == "" {
		t.Fatal("95-default-tenancy.yaml declares no Project with spec.parameters.name")
	}

	spec, ok := temporalPodSpecs(t)["Deployment/temporal-web"]
	if !ok {
		t.Fatal("the temporal package ships no Deployment/temporal-web")
	}
	var got string
	var set bool
	for _, c := range temporalContainers(spec) {
		env, _ := c["env"].([]any)
		for _, e := range env {
			m, _ := e.(map[string]any)
			if m["name"] == "TEMPORAL_DEFAULT_NAMESPACE" {
				got, _ = m["value"].(string)
				set = true
			}
		}
	}
	if !set {
		t.Fatal("temporal-web sets no TEMPORAL_DEFAULT_NAMESPACE: the UI then opens `default`, which " +
			"the platform never creates, and shows \"Unable to fetch namespace\"")
	}
	if got != project {
		t.Errorf("TEMPORAL_DEFAULT_NAMESPACE = %q, want %q: the code namespace of the stack's own "+
			"Project, the one every cluster running Temporal has", got, project)
	}
}
