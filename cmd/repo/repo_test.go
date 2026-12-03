package repo

import (
	"testing"

	"adhar-io/adhar/cmd/helpers"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// `adhar repo` asks for a Repository (2026-12-02): private by default, owned by a
// team, and naming an organisation only where the composition lets it.
func TestARepoRequestIsAPrivateRepositoryOfItsTeam(t *testing.T) {
	team, public, packages = "payments", false, []string{"NPM", "maven2"}
	defer func() { team, public, packages, organisation = "", false, nil, "" }()
	spec, err := repoSpec("shop-dev")
	if err != nil {
		t.Fatal(err)
	}
	obj := helpers.NewDefaultXR(xrKind, "payments-api", "shop-dev", spec)
	if obj.GetKind() != "Repository" || xrPlural != "repositories" {
		t.Errorf("the request is a %s (%s)", obj.GetKind(), xrPlural)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "crossplane"); found {
		t.Error("the request names a composition; Repository has one, its default")
	}
	p, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters")
	if p["private"] != true || p["team"] != "payments" {
		t.Errorf("parameters %v: want private and owned by payments", p)
	}
	if _, ok := p["organisation"]; ok {
		t.Error("a team-namespace request names an organisation; the composition takes it from the namespace")
	}
	if f, _, _ := unstructured.NestedSlice(spec, "parameters", "packages", "formats"); len(f) != 2 || f[0] != "npm" {
		t.Errorf("package formats %v", f)
	}
	organisation = "globex"
	if _, err := repoSpec("shop-dev"); err == nil {
		t.Error("--organisation accepted in a team namespace, where the composition refuses it")
	}
	if _, err := repoSpec("adhar-system"); err != nil {
		t.Errorf("--organisation refused in the platform namespace: %v", err)
	}
	organisation, packages = "", []string{"cargo"}
	if _, err := repoSpec("shop-dev"); err == nil {
		t.Error("an unknown package format was accepted")
	}
}
