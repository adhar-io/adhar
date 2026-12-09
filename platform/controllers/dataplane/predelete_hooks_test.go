package dataplane

import (
	"context"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"adhar-io/adhar/api/v1alpha1"
)

// Deleting vc-aks hung on its Kyverno app: the chart's PreDelete hooks run as a
// ServiceAccount the unfinished install never created (AKS, 2026-12-10). A
// plane whose cluster goes with it must not wait for hooks; an adopted
// cluster, which outlives its plane, still must.
func TestRetiringAPlaneWaitsForPreDeleteHooksOnlyWhereTheClusterSurvives(t *testing.T) {
	hooks := []string{"resources-finalizer.argocd.argoproj.io", "pre-delete-finalizer.argocd.argoproj.io", "pre-delete-finalizer.argocd.argoproj.io/cleanup"}
	for mode, wantHooks := range map[v1alpha1.DataPlaneInfraMode]bool{
		v1alpha1.InfraModeVCluster:  false,
		v1alpha1.InfraModeComposite: false,
		v1alpha1.InfraModeAdopt:     true,
	} {
		s := identityScheme(t)
		dp := compositePlane("azure")
		dp.Name = "vc-aks"
		dp.Spec.Infrastructure.Mode = mode
		app := workloadApp("vc-aks-kyverno", "https://vc-aks.dp-vc-aks.svc.cluster.local", "Missing")
		app.SetLabels(map[string]string{clusterLabelKey: dp.Name})
		app.SetFinalizers(hooks)
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(dp, app).Build()
		r := &DataPlaneReconciler{Client: c, Scheme: s}

		if _, err := r.deletePlacedApps(context.Background(), dp); err != nil {
			t.Fatal(err)
		}
		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(app.GroupVersionKind())
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(app), got); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		fin := got.GetFinalizers()
		if !slices.Contains(fin, "resources-finalizer.argocd.argoproj.io") {
			t.Errorf("%s: the resources finalizer was dropped (%v); the app must still delete what it placed", mode, fin)
		}
		if has := slices.Contains(fin, "pre-delete-finalizer.argocd.argoproj.io"); has != wantHooks {
			t.Errorf("%s: PreDelete hooks kept = %v, want %v (finalizers %v)", mode, has, wantHooks, fin)
		}
		if got.GetDeletionTimestamp().IsZero() {
			t.Errorf("%s: the app was not deleted", mode)
		}
	}
}

// Argo CD does not delete an Application while its sync retries, and a
// plane's agents retry without limit (vc-aks-kyverno-policies, AKS 2026-12-10).
func TestRetiringAPlaneEndsTheSyncsStillInFlight(t *testing.T) {
	s := identityScheme(t)
	dp := compositePlane("azure")
	dp.Name = "vc-aks"
	stuck := workloadApp("vc-aks-kyverno-policies", "https://vc-aks.dp-vc-aks.svc.cluster.local", "Healthy")
	done := workloadApp("vc-aks-alloy", "https://vc-aks.dp-vc-aks.svc.cluster.local", "Healthy")
	_ = unstructured.SetNestedField(stuck.Object, "Running", "status", "operationState", "phase")
	_ = unstructured.SetNestedField(done.Object, "Succeeded", "status", "operationState", "phase")
	for _, a := range []*unstructured.Unstructured{stuck, done} {
		a.SetLabels(map[string]string{clusterLabelKey: dp.Name})
		a.SetFinalizers([]string{"resources-finalizer.argocd.argoproj.io"})
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(dp, stuck, done).Build()
	r := &DataPlaneReconciler{Client: c, Scheme: s}
	if _, err := r.deletePlacedApps(context.Background(), dp); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"vc-aks-kyverno-policies": "Terminating", "vc-aks-alloy": "Succeeded"} {
		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(stuck.GroupVersionKind())
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: controlPlaneNamespace, Name: name}, got); err != nil {
			t.Fatal(err)
		}
		if phase, _, _ := unstructured.NestedString(got.Object, "status", "operationState", "phase"); phase != want {
			t.Errorf("%s: operation phase %q, want %q", name, phase, want)
		}
	}
}
