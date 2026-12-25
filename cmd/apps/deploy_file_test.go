package apps

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func fileApp(t *testing.T, doc map[string]interface{}, over fileOverrides) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{Object: doc}
	fileApplication(obj, "api", over)
	return obj
}

// A project's Application file names its own namespace (adhar-system) and
// takes its environments from the project. The -n default (dev) replaced the
// first and was written in as a destination (2026-12-25), so the deploy
// created a second Application in dev.
func TestAFileKeepsItsNamespaceAndProjectAgainstFlagDefaults(t *testing.T) {
	obj := fileApp(t, map[string]interface{}{
		"metadata": map[string]interface{}{"name": "api", "namespace": "adhar-system"},
		"spec":     map[string]interface{}{"parameters": map[string]interface{}{"project": "shop"}},
	}, fileOverrides{defaultNamespace: "dev"})
	if obj.GetNamespace() != "adhar-system" {
		t.Errorf("namespace %q: the file says adhar-system", obj.GetNamespace())
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "parameters", "destination", "namespace"); found {
		t.Error("a destination namespace was written for a project's Application, whose environments come from the project")
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "crossplane", "compositionSelector"); found {
		t.Error("a project's Application named a composition; the XRD's default (application-multienv) composes its environments")
	}

	// Flags given on the command line still win.
	obj = fileApp(t, map[string]interface{}{
		"metadata": map[string]interface{}{"namespace": "adhar-system"},
		"spec":     map[string]interface{}{"parameters": map[string]interface{}{"project": "shop"}},
	}, fileOverrides{namespace: "shop-dev", defaultNamespace: "dev", destNamespace: "shop-test"})
	if obj.GetNamespace() != "shop-dev" {
		t.Errorf("-n given: namespace %q", obj.GetNamespace())
	}
	if d, _, _ := unstructured.NestedString(obj.Object, "spec", "parameters", "destination", "namespace"); d != "shop-test" {
		t.Errorf("--dest-namespace given: destination %q", d)
	}
}

// A file with no namespace and no project behaves as before: both the
// Application and its workload in the default environment.
func TestAFileWithoutNamespaceOrProjectLandsInTheDefaultEnvironment(t *testing.T) {
	obj := fileApp(t, map[string]interface{}{"kind": "Application"}, fileOverrides{defaultNamespace: "dev"})
	if obj.GetNamespace() != "dev" || obj.GetName() != "api" {
		t.Errorf("%s/%s", obj.GetNamespace(), obj.GetName())
	}
	if d, _, _ := unstructured.NestedString(obj.Object, "spec", "parameters", "destination", "namespace"); d != "dev" {
		t.Errorf("destination %q", d)
	}
	if sel, _, _ := unstructured.NestedMap(obj.Object, "spec", "crossplane", "compositionSelector"); len(sel) == 0 {
		t.Error("no provider-aware composition selector for an application without a project")
	}
	// A file that names a namespace and no project deploys beside itself.
	obj = fileApp(t, map[string]interface{}{"metadata": map[string]interface{}{"namespace": "shop-dev"}}, fileOverrides{defaultNamespace: "dev"})
	if d, _, _ := unstructured.NestedString(obj.Object, "spec", "parameters", "destination", "namespace"); d != "shop-dev" {
		t.Errorf("destination %q", d)
	}
}
