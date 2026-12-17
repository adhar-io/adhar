package adharplatform

import (
	"testing"
)

// A Project hands its environments two adhar.io labels through the
// Environment's `labels` parameter: adhar.io/project-uid (the TemporalNamespace
// ownership check) and adhar.io/temporal-namespace (what a DurableWorker
// requires of its namespace). The reserved-key filter that stops a TENANT's
// labels speaking for the platform (reserved_labels_test.go) dropped them too,
// so on the DigitalOcean cluster (2026-12-17) no environment namespace was
// wired for Temporal and the `workflow` application's DurableWorker failed to
// compose in dev for hours ("namespace dev is not wired for Temporal").
//
// They are honoured only from the Project that CONTROLS the Environment XR,
// and nothing else the caller says in adhar.io is.

const testProjectUID = "34af0ed6-d2e2-4209-881d-959a5a9759de"

func projectOwnedEnvRequest(xrNamespace string, owners []any, labels map[string]any) map[string]any {
	md := map[string]any{"name": "shop-dev", "namespace": xrNamespace}
	if owners != nil {
		md["ownerReferences"] = owners
	}
	return map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
		"apiVersion": "platform.adhar.io/v1alpha1",
		"kind":       "Environment",
		"metadata":   md,
		"spec": map[string]any{"parameters": map[string]any{
			"name": "dev", "organisation": "adhar", "team": "platform", "project": "shop", "labels": labels,
		}},
	}}}}
}

func projectOwner(apiVersion, kind, uid string, controller bool) []any {
	return []any{map[string]any{"apiVersion": apiVersion, "kind": kind, "name": "shop", "uid": uid, "controller": controller, "blockOwnerDeletion": true}}
}

func renderedEnvNamespaceLabels(t *testing.T, req map[string]any) map[string]any {
	t.Helper()
	docs, err := tryRenderGoTemplate(t, req, "compositions", "env", "local.yaml")
	if err != nil {
		t.Fatalf("rendering the Environment: %v", err)
	}
	for _, d := range docs {
		if m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any); m != nil && m["kind"] == "Namespace" {
			l, _ := dig(m, "metadata", "labels").(map[string]any)
			return l
		}
	}
	t.Fatal("the Environment composes no Namespace")
	return nil
}

func TestAProjectsEnvironmentNamespaceIsWiredForTemporal(t *testing.T) {
	passed := map[string]any{"adhar.io/project-uid": testProjectUID, "adhar.io/temporal-namespace": "dev"}
	got := renderedEnvNamespaceLabels(t, projectOwnedEnvRequest("adhar-system",
		projectOwner("platform.adhar.io/v1alpha1", "Project", testProjectUID, true), passed))
	for k, v := range passed {
		if got[k] != v {
			t.Errorf("the namespace a Project composes carries %s=%v, want %v", k, got[k], v)
		}
	}
	// The worker this broke: a DurableWorker in that namespace composes.
	if _, err := dwRender(t, "workflow", "dev", got); err != nil {
		t.Errorf("a DurableWorker in the Project's dev namespace does not compose: %v", err)
	}
	// The rest of the reserved filter still holds for the same caller.
	hostile := map[string]any{"adhar.io/organisation": "victim", "adhar.io/plane": "platform"}
	for k, v := range passed {
		hostile[k] = v
	}
	got = renderedEnvNamespaceLabels(t, projectOwnedEnvRequest("adhar-system",
		projectOwner("platform.adhar.io/v1alpha1", "Project", testProjectUID, true), hostile))
	if got["adhar.io/organisation"] != "adhar" || got["adhar.io/plane"] != "workload" {
		t.Errorf("a Project-owned Environment let its caller relabel the namespace: %v", got)
	}
}

func TestOnlyTheControllingProjectMayWireAnEnvironmentNamespace(t *testing.T) {
	passed := map[string]any{"adhar.io/project-uid": testProjectUID, "adhar.io/temporal-namespace": "dev"}
	for _, c := range []struct {
		what   string
		xrNS   string
		owners []any
		labels map[string]any
	}{
		{"a standalone Environment (no owner)", "adhar-system", nil, passed},
		{"an Environment in a tenant namespace", "acme", projectOwner("platform.adhar.io/v1alpha1", "Project", testProjectUID, true), passed},
		{"an owner that is not the controller", "adhar-system", projectOwner("platform.adhar.io/v1alpha1", "Project", testProjectUID, false), passed},
		{"a Kargo Project as owner", "adhar-system", projectOwner("kargo.akuity.io/v1alpha1", "Project", testProjectUID, true), passed},
		{"an Organisation as owner", "adhar-system", projectOwner("platform.adhar.io/v1alpha1", "Organisation", testProjectUID, true), passed},
		{"a uid that is not the owner's", "adhar-system", projectOwner("platform.adhar.io/v1alpha1", "Project", "00000000-0000-0000-0000-000000000000", true), passed},
	} {
		got := renderedEnvNamespaceLabels(t, projectOwnedEnvRequest(c.xrNS, c.owners, c.labels))
		for k := range passed {
			if v, ok := got[k]; ok {
				t.Errorf("%s: the namespace carries %s=%v", c.what, k, v)
			}
		}
	}
	// The controlling Project may not point the namespace at another Temporal namespace.
	got := renderedEnvNamespaceLabels(t, projectOwnedEnvRequest("adhar-system",
		projectOwner("platform.adhar.io/v1alpha1", "Project", testProjectUID, true),
		map[string]any{"adhar.io/project-uid": testProjectUID, "adhar.io/temporal-namespace": "prod"}))
	if v, ok := got["adhar.io/temporal-namespace"]; ok {
		t.Errorf("namespace dev was wired to Temporal namespace %v", v)
	}
	if got["adhar.io/project-uid"] != testProjectUID {
		t.Errorf("the owner's uid was dropped with the mismatched temporal namespace: %v", got["adhar.io/project-uid"])
	}
}
