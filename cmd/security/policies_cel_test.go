package security

// `adhar security policies` lists the CEL policy types since the Kyverno 1.20
// migration (a kyverno.io ClusterPolicy enforces nothing there); the columns are
// read from the CEL shape. Mutation-tested: the rule count read from spec.rules
// again fails this test; listing a legacy ClusterPolicy as a row, a namespaced
// kind as a cluster-wide one, or dropping the legacy count each fail
// TestSecurityPoliciesListTheCELPoliciesAndCountTheLegacyOnes.

import (
	"context"
	"testing"
	"time"

	"adhar-io/adhar/cmd/helpers"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestSecurityPolicyRowReadsACELPolicy(t *testing.T) {
	obj := map[string]interface{}{
		"spec": map[string]interface{}{
			"validationActions": []interface{}{"Deny"},
			"evaluation":        map[string]interface{}{"background": map[string]interface{}{"enabled": true}},
			"validations":       []interface{}{map[string]interface{}{}, map[string]interface{}{}},
		},
		"status": map[string]interface{}{"conditionStatus": map[string]interface{}{"ready": true}},
	}
	r := securityPolicyRowFrom("ValidatingPolicy", obj, "baseline-require-limits", time.Now())
	if r.Kind != "ValidatingPolicy" || r.Action != "Deny" || r.Rules != 2 || !r.Background || r.Ready != "✓" {
		t.Errorf("row %+v; want ValidatingPolicy Deny, 2 rules, background, ready", r)
	}
}

func TestSecurityPoliciesListTheCELPoliciesAndCountTheLegacyOnes(t *testing.T) {
	obj := func(apiVersion, kind, ns, name string, spec map[string]interface{}) runtime.Object {
		u := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": apiVersion, "kind": kind,
			"metadata": map[string]interface{}{"name": name}, "spec": spec,
		}}
		if ns != "" {
			u.SetNamespace(ns)
		}
		return u
	}
	lists := map[schema.GroupVersionResource]string{}
	for _, k := range append(append([]helpers.KyvernoPolicyKind{}, helpers.KyvernoPolicyKinds...), helpers.LegacyKyvernoPolicyKinds...) {
		lists[k.GVR] = k.Kind + "List"
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists,
		obj("policies.kyverno.io/v1", "ValidatingPolicy", "", "baseline-require-limits", map[string]interface{}{"validationActions": []interface{}{"Deny"}}),
		obj("policies.kyverno.io/v1", "ImageValidatingPolicy", "", "verify-images", map[string]interface{}{"validationActions": []interface{}{"Audit"}}),
		obj("policies.kyverno.io/v1", "NamespacedValidatingPolicy", "team-a", "team-quota", map[string]interface{}{}),
		obj("kyverno.io/v1", "ClusterPolicy", "", "old-require-limits", map[string]interface{}{"validationFailureAction": "Enforce"}),
	)
	rows, legacy, installed, err := collectSecurityPolicies(context.Background(), dyn)
	if err != nil || !installed {
		t.Fatalf("collectSecurityPolicies: installed %t, %v", installed, err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, r.Kind+"/"+r.Name+"/"+r.Action)
	}
	want := []string{"ValidatingPolicy/baseline-require-limits/Deny", "ImageValidatingPolicy/verify-images/Audit"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("adhar security policies lists %v; want %v (cluster-wide CEL policies only, by name)", got, want)
	}
	if legacy != 1 {
		t.Errorf("counted %d legacy ClusterPolicies; want 1, so the note says the cluster holds guardrails Kyverno 1.20 ignores", legacy)
	}
}
