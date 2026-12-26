/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package project

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Project has one composition (project-local) on every platform. A request
// naming a provider-derived selector matched none once ADHAR_PROVIDER named a
// cloud: accepted, and composed nothing. It must name no composition, and carry
// the hierarchy labels the Console stamps.
func TestAProjectRequestUsesTheDefaultCompositionAndTheHierarchyLabels(t *testing.T) {
	t.Setenv("ADHAR_PROVIDER", "aws")
	projOrg, projTeam, projName = "acme", "payments", "shop"
	defer func() { projOrg, projTeam, projName = "", "", "" }()

	xr := projectXR(map[string]interface{}{"name": "shop"})
	if _, found, _ := unstructured.NestedFieldNoCopy(xr.Object, "spec", "crossplane"); found {
		t.Error("the Project request names a composition; on a cloud platform the selector matches nothing")
	}
	want := map[string]string{
		"adhar.io/managed-by":   "adhar-cli",
		"adhar.io/organisation": "acme",
		"adhar.io/team":         "payments",
		"adhar.io/project":      "shop",
	}
	for k, v := range want {
		if xr.GetLabels()[k] != v {
			t.Errorf("label %s = %q, want %q", k, xr.GetLabels()[k], v)
		}
	}
	if xr.GetNamespace() != "adhar-system" || xr.GetKind() != "Project" {
		t.Errorf("got %s in %s", xr.GetKind(), xr.GetNamespace())
	}
}
