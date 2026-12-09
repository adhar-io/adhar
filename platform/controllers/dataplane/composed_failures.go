package dataplane

import (
	"context"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// composedFailures names the composed resources of a plane's Cluster XR that
// the cloud is refusing, with the cloud's own words.
//
// Until the kubeconfig exists the only other thing a DataPlane could say was
// "the composition has not published <dp>-kubeconfig yet" — which is also what
// it says while Azure answers every call with 403 AuthorizationFailed because
// the Crossplane credential cannot create a resource group (first composite
// AKS plane, 2026-12-10). A refusal reads as provisioning, for ever. Best
// effort: anything that cannot be read is left out, never an error.
func (r *DataPlaneReconciler) composedFailures(ctx context.Context, xrName string) string {
	xr := &unstructured.Unstructured{}
	xr.SetGroupVersionKind(clusterGVK)
	if err := r.Get(ctx, client.ObjectKey{Namespace: controlPlaneNamespace, Name: xrName}, xr); err != nil {
		return ""
	}
	refs, _, _ := unstructured.NestedSlice(xr.Object, "spec", "crossplane", "resourceRefs")
	var out []string
	for _, ref := range refs {
		m, ok := ref.(map[string]interface{})
		if !ok {
			continue
		}
		apiVersion, _ := m["apiVersion"].(string)
		kind, _ := m["kind"].(string)
		name, _ := m["name"].(string)
		gv, err := schema.ParseGroupVersion(apiVersion)
		if err != nil || kind == "" || name == "" {
			continue
		}
		mr := &unstructured.Unstructured{}
		mr.SetGroupVersionKind(gv.WithKind(kind))
		if err := r.Get(ctx, client.ObjectKey{Namespace: controlPlaneNamespace, Name: name}, mr); err != nil {
			continue
		}
		conds, _, _ := unstructured.NestedSlice(mr.Object, "status", "conditions")
		for _, c := range conds {
			cm, ok := c.(map[string]interface{})
			if !ok || cm["type"] != "Synced" || cm["status"] != "False" {
				continue
			}
			msg, _ := cm["message"].(string)
			if len(msg) > 300 {
				msg = msg[:300] + "…"
			}
			out = append(out, fmt.Sprintf("%s %s: %s", kind, name, msg))
		}
	}
	return strings.Join(out, "; ")
}
