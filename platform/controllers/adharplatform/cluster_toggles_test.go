package adharplatform

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func metricsAPIServiceIn(ns string) client.Object {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(apiServiceGVK)
	u.SetName(metricsAPIService)
	_ = unstructured.SetNestedField(u.Object, map[string]any{"name": "metrics-server", "namespace": ns, "port": int64(443)}, "spec", "service")
	return u
}

// GKE (and AKS, k3s) serve the resource-metrics API with their own
// metrics-server under the upstream chart's names; deploying the platform's on
// top makes Argo CD and the cluster's addon-manager fight over the same
// RoleBinding and APIService.
func TestAClusterThatServesMetricsKeepsItsOwnMetricsServer(t *testing.T) {
	ctx := context.Background()
	if apiServiceGVK.String() != "apiregistration.k8s.io/v1, Kind=APIService" || metricsAPIService != "v1beta1.metrics.k8s.io" {
		t.Fatalf("the metrics API is looked up as %s %q, not the real APIService", apiServiceGVK, metricsAPIService)
	}
	for _, tc := range []struct {
		name    string
		objs    []client.Object
		enabled bool
	}{
		{"GKE's add-on in kube-system", []client.Object{metricsAPIServiceIn("kube-system")}, false},
		{"the platform's own (Kind, after sync)", []client.Object{metricsAPIServiceIn("adhar-system")}, true},
		{"no metrics API yet (fresh kubeadm/Kind)", nil, true},
	} {
		c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(tc.objs...).Build()
		r := &AdharPlatformReconciler{Client: c}
		toggles := r.PlatformAppSetToggles(ctx)
		on, forced := toggles[MetricsServerAppSetElement]
		if tc.enabled && forced {
			t.Errorf("%s: metrics-server forced to %v; nothing should be forced", tc.name, on)
		}
		if !tc.enabled && (!forced || on) {
			t.Errorf("%s: metrics-server not switched off (%v, forced=%v)", tc.name, on, forced)
		}
	}

	// The element name is the one both profiles declare, and the toggle flips it.
	for _, f := range []string{"adhar-appset-production.yaml", "adhar-appset-local.yaml"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "stack", f))
		if err != nil {
			t.Fatal(err)
		}
		out := string(withAppSetToggles(b, map[string]bool{MetricsServerAppSetElement: false}))
		i := strings.Index(out, `- name: "`+MetricsServerAppSetElement+`"`)
		if i < 0 {
			t.Fatalf("%s declares no %q element", f, MetricsServerAppSetElement)
		}
		end := strings.Index(out[i+1:], "- name: ")
		if end < 0 {
			end = len(out) - i - 1
		}
		if !strings.Contains(out[i:i+1+end], `enabled: "false"`) {
			t.Errorf("%s: the toggle left metrics-server enabled", f)
		}
	}

	// Every path that writes the ApplicationSet asks the cluster, not only the AI settings.
	for _, f := range []string{"controller.go", filepath.Join("..", "..", "..", "cmd", "upgrade", "upgrade.go")} {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(src), "AIAppSetToggles(") {
			t.Errorf("%s still passes AIAppSetToggles directly; use PlatformAppSetToggles", f)
		}
		if !strings.Contains(string(src), "PlatformAppSetToggles(ctx)") {
			t.Errorf("%s never asks PlatformAppSetToggles", f)
		}
	}
}
