package release

import (
	"strings"
	"testing"

	"adhar-io/adhar/cmd/helpers"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// `adhar release create` is the paved-road way to promote into prod (2026-12-02):
// a Release in the project's namespace carrying exactly the XRD's required fields.
func TestAReleaseRequestCarriesWhatTheXRDRequires(t *testing.T) {
	project, application, environment, freight, reason, namespace = "shop", "shop-api", "prod", "f7c9e2", "CHANGE-1", ""
	defer func() { project, application, environment, freight, reason, namespace = "", "", "prod", "", "", "" }()
	spec, err := releaseSpec()
	if err != nil {
		t.Fatal(err)
	}
	where, _ := ns()
	if where != "shop" {
		t.Errorf("a release defaults to namespace %q; want the project's", where)
	}
	obj := helpers.NewDefaultXR(xrKind, "shop-api-v42", where, spec)
	if obj.GetKind() != "Release" {
		t.Errorf("kind %s", obj.GetKind())
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "crossplane"); found {
		t.Error("the request names a composition; Release has one, its default")
	}
	p, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters")
	for k, v := range map[string]string{"project": "shop", "application": "shop-api", "environment": "prod", "freight": "f7c9e2", "reason": "CHANGE-1"} {
		if p[k] != v {
			t.Errorf("parameters.%s = %v, want %s", k, p[k], v)
		}
	}
	environment = "staging"
	if _, err := releaseSpec(); err == nil || !strings.Contains(err.Error(), "dev, test and prod") {
		t.Errorf("an environment outside dev/test/prod was accepted: %v", err)
	}
	environment, freight, application = "prod", "", ""
	if _, err := releaseSpec(); err == nil || !strings.Contains(err.Error(), "--app, --freight") {
		t.Errorf("missing flags not named: %v", err)
	}
}
