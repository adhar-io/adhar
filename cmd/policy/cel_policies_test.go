package policy

// `adhar policy list|delete|export` read the CEL policy types (policies.kyverno.io)
// since the Kyverno 1.20 migration: 1.20 deleted the legacy engine, so a
// kyverno.io ClusterPolicy is accepted and enforces nothing, and a CLI that kept
// listing ClusterPolicies would show an empty (or a stale, inert) set on a cluster
// that is in fact guarded. Mutation-tested: listing clusterpolicies again, dropping
// the legacy note, and deleting the first match instead of refusing two each fail
// a test here.

import (
	"context"
	"strings"
	"testing"

	"adhar-io/adhar/cmd/helpers"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func policyObj(apiVersion, kind, ns, name string, spec, status map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]interface{}{"name": name},
		"spec":     spec,
	}}
	if ns != "" {
		u.SetNamespace(ns)
	}
	if status != nil {
		u.Object["status"] = status
	}
	return u
}

func fakePolicyCluster(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	lists := map[schema.GroupVersionResource]string{}
	for _, k := range append(append([]helpers.KyvernoPolicyKind{}, helpers.KyvernoPolicyKinds...), helpers.LegacyKyvernoPolicyKinds...) {
		lists[k.GVR] = k.Kind + "List"
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists, objs...)
}

const celAPI = "policies.kyverno.io/v1"

func cluster() *dynamicfake.FakeDynamicClient {
	ready := map[string]interface{}{"conditionStatus": map[string]interface{}{"ready": true}}
	return fakePolicyCluster(
		policyObj(celAPI, "ValidatingPolicy", "", "baseline-require-limits", map[string]interface{}{
			"validationActions": []interface{}{"Deny"},
			"validations":       []interface{}{map[string]interface{}{"expression": "true"}},
		}, ready),
		policyObj(celAPI, "MutatingPolicy", "", "adhar-local-probe-budget", map[string]interface{}{
			"mutations": []interface{}{map[string]interface{}{}},
		}, nil),
		policyObj(celAPI, "NamespacedValidatingPolicy", "team-a", "team-quota", map[string]interface{}{
			"validationActions": []interface{}{"Audit"},
		}, map[string]interface{}{"conditionStatus": map[string]interface{}{"ready": false}}),
		policyObj("kyverno.io/v1", "ClusterPolicy", "", "old-require-limits", map[string]interface{}{
			"validationFailureAction": "Enforce", "rules": []interface{}{map[string]interface{}{}},
		}, nil),
	)
}

func TestPolicyListShowsTheCELPoliciesKyvernoEnforces(t *testing.T) {
	rows, notes, err := collectPolicyRows(context.Background(), cluster(), listedKinds(""), "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]policyRow{}
	for _, r := range rows {
		got[r.Kind+"/"+r.Name] = r
	}
	want := map[string][2]string{ // kind/name -> action, ready
		"ValidatingPolicy/baseline-require-limits": {"Deny", "✓"},
		"MutatingPolicy/adhar-local-probe-budget":  {"-", "◍"},
		"NamespacedValidatingPolicy/team-quota":    {"Audit", "✖"},
	}
	for key, w := range want {
		r, ok := got[key]
		if !ok {
			t.Errorf("adhar policy list does not show %s", key)
			continue
		}
		if r.Action != w[0] || r.Ready != w[1] {
			t.Errorf("%s: action %q ready %q, want %q %q", key, r.Action, r.Ready, w[0], w[1])
		}
	}
	if len(rows) != len(want) {
		t.Errorf("adhar policy list shows %d policies %v, want %d (a legacy ClusterPolicy is not one Kyverno enforces)", len(rows), got, len(want))
	}
	if got["NamespacedValidatingPolicy/team-quota"].Namespace != "team-a" {
		t.Error("a namespaced policy is listed without its namespace")
	}
	if !strings.Contains(strings.Join(notes, "\n"), "1 legacy kyverno.io") {
		t.Errorf("notes %q do not say a legacy ClusterPolicy remains unenforced", notes)
	}

	// --type narrows by policy type, both scopes.
	var kinds []string
	for _, k := range listedKinds("validating") {
		kinds = append(kinds, k.Kind)
	}
	if strings.Join(kinds, ",") != "ValidatingPolicy,NamespacedValidatingPolicy" {
		t.Errorf("--type=validating lists %v", kinds)
	}
	if len(listedKinds("clusterpolicy")) != 0 {
		t.Error("--type=clusterpolicy lists something; the legacy kinds are not listed")
	}
}

func TestPolicyDeleteFindsTheOneCELPolicyOfThatName(t *testing.T) {
	ctx := context.Background()
	dyn := cluster()
	k, _, err := resolvePolicyForDelete(ctx, dyn, "baseline-require-limits", "", "")
	if err != nil || k.Kind != "ValidatingPolicy" {
		t.Fatalf("resolved %v, %v; want the ValidatingPolicy", k.Kind, err)
	}
	if _, _, err := resolvePolicyForDelete(ctx, dyn, "old-require-limits", "", ""); err == nil || !strings.Contains(err.Error(), "--kind=ClusterPolicy") {
		t.Errorf("a name only a legacy ClusterPolicy carries: %v; want a pointer to --kind=ClusterPolicy", err)
	}
	if k, _, err := resolvePolicyForDelete(ctx, dyn, "old-require-limits", "clusterpolicy", ""); err != nil || k.GVR.Group != "kyverno.io" {
		t.Errorf("--kind=clusterpolicy resolved %v, %v", k, err)
	}
	if k, ns, err := resolvePolicyForDelete(ctx, dyn, "team-quota", "NamespacedValidatingPolicy", "team-a"); err != nil || !k.Namespaced || ns != "team-a" {
		t.Errorf("--kind=NamespacedValidatingPolicy resolved %v in %q, %v", k, ns, err)
	}
	if _, _, err := resolvePolicyForDelete(ctx, dyn, "nothing", "", ""); err == nil {
		t.Error("an unknown name resolved to something")
	}

	// Two kinds sharing a name: refuse, never guess.
	twin := fakePolicyCluster(
		policyObj(celAPI, "ValidatingPolicy", "", "shared", map[string]interface{}{}, nil),
		policyObj(celAPI, "MutatingPolicy", "", "shared", map[string]interface{}{}, nil),
	)
	if _, _, err := resolvePolicyForDelete(ctx, twin, "shared", "", ""); err == nil || !strings.Contains(err.Error(), "--kind") {
		t.Errorf("two kinds named shared: %v; want a refusal naming --kind", err)
	}
}

func TestPolicyExportReadsTheCELPolicies(t *testing.T) {
	ctx := context.Background()
	items, err := exportedPolicies(ctx, cluster(), "")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, i := range items {
		names = append(names, i.GetKind()+"/"+i.GetName())
	}
	if strings.Join(names, ",") != "ValidatingPolicy/baseline-require-limits,MutatingPolicy/adhar-local-probe-budget" {
		t.Errorf("export --all exported %v; want the cluster-wide CEL policies only", names)
	}
	if _, err := exportedPolicies(ctx, cluster(), "old-require-limits"); err == nil {
		t.Error("exporting a legacy ClusterPolicy by name succeeded; re-applying it would restore nothing")
	}
	twin, err := exportedPolicies(ctx, fakePolicyCluster(
		policyObj(celAPI, "ValidatingPolicy", "", "shared", map[string]interface{}{}, nil),
		policyObj(celAPI, "MutatingPolicy", "", "shared", map[string]interface{}{}, nil),
	), "shared")
	if err != nil || len(twin) != 2 {
		t.Fatalf("export shared: %d items, %v", len(twin), err)
	}
	if a, b := exportFileName(twin, 0), exportFileName(twin, 1); a == b {
		t.Errorf("two policies named shared export to the same file %s", a)
	}
	if got := exportFileName(items, 0); got != "baseline-require-limits.yaml" {
		t.Errorf("a uniquely named policy exports to %s", got)
	}
}

func TestPolicyApplyWarnsOnALegacyPolicy(t *testing.T) {
	legacy := policyObj("kyverno.io/v1", "ClusterPolicy", "", "x", map[string]interface{}{}, nil)
	if w := legacyKyvernoWarning(legacy); !strings.Contains(w, "enforces NOTHING") {
		t.Errorf("no warning for a legacy ClusterPolicy: %q", w)
	}
	if w := legacyKyvernoWarning(policyObj(celAPI, "ValidatingPolicy", "", "x", map[string]interface{}{}, nil)); w != "" {
		t.Errorf("a ValidatingPolicy is warned about: %q", w)
	}
}
