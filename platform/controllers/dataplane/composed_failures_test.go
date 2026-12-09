package dataplane

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// While Azure refused every call with 403, the first composite AKS plane said
// only "the composition has not published aks-cin-kubeconfig yet" (2026-12-10).
// The wait must name the refused resource and carry the cloud's words.
func TestACompositePlaneSaysWhatTheCloudRefuses(t *testing.T) {
	s := identityScheme(t)
	rgGVK := schema.GroupVersionKind{Group: "azure.m.upbound.io", Version: "v1beta1", Kind: "ResourceGroup"}
	aksGVK := schema.GroupVersionKind{Group: "containerservice.azure.m.upbound.io", Version: "v1beta1", Kind: "KubernetesCluster"}
	for _, gvk := range []schema.GroupVersionKind{clusterGVK, rgGVK, aksGVK} {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	obj := func(gvk schema.GroupVersionKind, name string, fields map[string]interface{}) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: fields}
		u.SetGroupVersionKind(gvk)
		u.SetName(name)
		u.SetNamespace(controlPlaneNamespace)
		return u
	}
	xr := obj(clusterGVK, "aks-cin", map[string]interface{}{"spec": map[string]interface{}{"crossplane": map[string]interface{}{"resourceRefs": []interface{}{
		map[string]interface{}{"apiVersion": "azure.m.upbound.io/v1beta1", "kind": "ResourceGroup", "name": "aks-cin-rg1"},
		map[string]interface{}{"apiVersion": "containerservice.azure.m.upbound.io/v1beta1", "kind": "KubernetesCluster", "name": "aks-cin-k1"},
	}}}})
	refused := obj(rgGVK, "aks-cin-rg1", map[string]interface{}{"status": map[string]interface{}{"conditions": []interface{}{
		map[string]interface{}{"type": "Synced", "status": "False", "reason": "ReconcileError", "message": "observe failed: 403 AuthorizationFailed"},
	}}})
	healthy := obj(aksGVK, "aks-cin-k1", map[string]interface{}{"status": map[string]interface{}{"conditions": []interface{}{
		map[string]interface{}{"type": "Synced", "status": "True"},
		map[string]interface{}{"type": "Ready", "status": "False", "reason": "Creating"},
	}}})
	dp := compositePlane("azure")
	dp.Name = "aks-cin"
	r := &DataPlaneReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(dp, xr, refused, healthy).Build(), Scheme: s}

	got := r.composedFailures(context.Background(), "aks-cin")
	if !strings.Contains(got, "ResourceGroup aks-cin-rg1") || !strings.Contains(got, "403 AuthorizationFailed") {
		t.Fatalf("composedFailures = %q; want the refused ResourceGroup and the cloud's message", got)
	}
	if strings.Contains(got, "aks-cin-k1") {
		t.Fatalf("a resource that is only still creating was reported as refused: %q", got)
	}

	_, _, err := r.ensureComposite(context.Background(), dp)
	reason, waiting := asWaiting(err)
	if !waiting || !strings.Contains(reason, "not published") || !strings.Contains(reason, "403 AuthorizationFailed") {
		t.Fatalf("the DataPlane would say %q (waiting=%v, err=%v); want the wait AND the refusal", reason, waiting, err)
	}
}
