package up

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"adhar-io/adhar/globals"
	pfactory "adhar-io/adhar/platform/providers"
)

// A provided cluster's `edge:` reaches the controllers through adhar-cluster-spec:
// nothing inside the cluster can tell whether it has a load-balancer
// implementation, so the operator's answer is recorded, and a provided cluster
// that said nothing is recorded as loadBalancer (never left for the controller
// to guess from the provider name).
func TestTheClusterSpecRecordsAProvidedClustersEdge(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, tc := range []struct{ edge, want string }{
		{"hostNetwork", pfactory.GatewayExposureHostNetwork},
		{"", pfactory.GatewayExposureLoadBalancer},
	} {
		scheme := runtime.NewScheme()
		_ = corev1.AddToScheme(scheme)
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		env := installIDEnv()
		env.ProviderConfig.ClusterMode = pfactory.ClusterModeProvided
		env.ProviderConfig.Edge = tc.edge
		if err := ensureClusterSpecConfigMap(context.Background(), c, env, "adhar", nil); err != nil {
			t.Fatal(err)
		}
		cm := &corev1.ConfigMap{}
		if err := c.Get(context.Background(), client.ObjectKey{Name: globals.ClusterSpecConfigMapName, Namespace: globals.AdharSystemNamespace}, cm); err != nil {
			t.Fatal(err)
		}
		if got := cm.Data[globals.ClusterSpecGatewayExposureKey]; got != tc.want {
			t.Errorf("edge %q recorded as %q, want %q", tc.edge, got, tc.want)
		}
	}
}
