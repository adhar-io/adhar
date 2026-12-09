package dataplane

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"adhar-io/adhar/api/v1alpha1"
)

func workloadApp(name, server, health string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Application"})
	u.SetName(name)
	u.SetNamespace(controlPlaneNamespace)
	_ = unstructured.SetNestedMap(u.Object, map[string]any{"server": server, "namespace": "adhar-system"}, "spec", "destination")
	_ = unstructured.SetNestedField(u.Object, health, "status", "health", "status")
	return u
}

// The workload ApplicationSet places agents on a plane by SERVER URL and names
// no destination cluster. A plane whose agents are Degraded must not read
// AgentsReady, and the fleet must count what is placed on it.
func TestAPlaneSeesTheAppsTheWorkloadSetPlacesByServer(t *testing.T) {
	dp := compositePlane("gcp")
	dp.Status.ArgoCDCluster = dp.Name
	registration := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: argoClusterSecretName(dp), Namespace: controlPlaneNamespace},
		Data:       map[string][]byte{"name": []byte(dp.Name), "server": []byte("https://34.1.2.3")},
	}
	objs := []client.Object{
		registration,
		workloadApp("gke-jkt-alloy", "https://34.1.2.3", "Healthy"),
		workloadApp("gke-jkt-external-secrets", "https://34.1.2.3/", "Degraded"),
		workloadApp("other-plane-alloy", "https://10.9.9.9", "Healthy"),
	}
	s := identityScheme(t)
	r := &DataPlaneReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build(), Scheme: s}
	ctx := context.Background()

	if n := r.countPlacedApps(ctx, dp, dp.Name); n != 2 {
		t.Errorf("counted %d apps on the plane, want the 2 the workload set placed there", n)
	}
	ready, err := r.ensureAgents(ctx, dp)
	if err != nil {
		t.Fatal(err)
	}
	if ready {
		t.Error("AgentsReady with a Degraded agent on the plane")
	}
}

// A plane whose cloud already serves metrics.k8s.io is labelled so, and the
// workload ApplicationSet installs no second metrics-server there.
func TestARegistrationSaysWhenThePlaneServesTheMetricsAPI(t *testing.T) {
	cases := []struct {
		name string
		dp   func() *v1alpha1.DataPlane
		want string
	}{
		{"composite GKE", func() *v1alpha1.DataPlane { return compositePlane("gcp") }, "provided"},
		{"composite AKS", func() *v1alpha1.DataPlane { return compositePlane("azure") }, "provided"},
		{"composite k3s", func() *v1alpha1.DataPlane { return compositePlane("civo") }, "provided"},
		{"composite EKS", func() *v1alpha1.DataPlane { return compositePlane("aws") }, ""},
		{"composite DOKS", func() *v1alpha1.DataPlane { return compositePlane("digitalocean") }, ""},
		{"vcluster", func() *v1alpha1.DataPlane {
			dp := compositePlane("")
			dp.Spec.Infrastructure.Mode = v1alpha1.InfraModeVCluster
			return dp
		}, "provided"},
		{"adopted, says so itself", func() *v1alpha1.DataPlane {
			dp := testDataPlane()
			dp.Spec.Placement.Labels = map[string]string{metricsAPILabelKey: "provided"}
			return dp
		}, "provided"},
		{"adopted", func() *v1alpha1.DataPlane { return testDataPlane() }, ""},
	}
	for _, c := range cases {
		dp := c.dp()
		s := identityScheme(t)
		kubeconfig := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: controlPlaneNamespace},
			Data:       map[string][]byte{"kubeconfig": []byte(memberKubeconfig)},
		}
		kubeconfig.Name, _ = (&DataPlaneReconciler{}).resolveKubeconfigRef(dp)
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(kubeconfig).Build()
		r := &DataPlaneReconciler{Client: cl, Scheme: s}
		if _, err := r.ensureArgoRegistration(context.Background(), dp, nil); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got := &corev1.Secret{}
		if err := cl.Get(context.Background(), client.ObjectKey{Namespace: controlPlaneNamespace, Name: argoClusterSecretName(dp)}, got); err != nil {
			t.Fatal(err)
		}
		if got.Labels[metricsAPILabelKey] != c.want {
			t.Errorf("%s: %s=%q, want %q", c.name, metricsAPILabelKey, got.Labels[metricsAPILabelKey], c.want)
		}
	}
}
