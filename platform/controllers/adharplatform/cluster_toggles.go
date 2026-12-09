package adharplatform

import (
	"context"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"adhar-io/adhar/globals"
)

// MetricsServerAppSetElement is the ApplicationSet element of the platform's
// metrics-server package.
const MetricsServerAppSetElement = "metrics-server"

// metricsAPIService is the APIService a metrics-server registers.
const metricsAPIService = "v1beta1.metrics.k8s.io"

var apiServiceGVK = schema.GroupVersionKind{Group: "apiregistration.k8s.io", Version: "v1", Kind: "APIService"}

// A managed cluster that already serves the resource-metrics API keeps it.
//
// GKE ships metrics-server as an add-on, in kube-system, under the same
// names the upstream chart uses (`metrics-server-auth-reader`,
// `system:metrics-server`, `v1beta1.metrics.k8s.io`), and its addon-manager
// runs them in `Reconcile` mode. On the first GKE run the platform's package
// was applied over them: Argo CD and the addon-manager took turns rewriting the
// same RoleBinding and APIService, the RoleBinding ended up naming GKE's
// ServiceAccount, and the platform's metrics-server crash-looped on
// `cannot get resource "configmaps" … extension-apiserver-authentication`
// while GKE's own served the API. AKS and k3s ship one the same way.
//
// Detected, not assumed: when the metrics APIService is served by a Service
// OUTSIDE the platform namespace, the cluster brought its own and the package
// is switched off. When it is absent, or is the platform's own (served from
// adhar-system, as on Kind once the package has synced), nothing is forced.
// Guard: TestAClusterThatServesMetricsKeepsItsOwnMetricsServer.
func clusterServesItsOwnMetrics(ctx context.Context, c client.Reader) bool {
	if c == nil {
		return false
	}
	svc := &unstructured.Unstructured{}
	svc.SetGroupVersionKind(apiServiceGVK)
	if err := c.Get(ctx, client.ObjectKey{Name: metricsAPIService}, svc); err != nil {
		return false
	}
	ns, found, _ := unstructured.NestedString(svc.Object, "spec", "service", "namespace")
	return found && ns != "" && ns != globals.AdharSystemNamespace
}

// PlatformAppSetToggles are the ApplicationSet elements decided for this
// platform rather than by the profile file: the AI settings' (see
// AIAppSetToggles) and what the cluster already provides. Nil when nothing is
// forced.
func (r *AdharPlatformReconciler) PlatformAppSetToggles(ctx context.Context) map[string]bool {
	toggles := AIAppSetToggles(r.Config)
	if clusterServesItsOwnMetrics(ctx, r.Client) {
		if toggles == nil {
			toggles = map[string]bool{}
		}
		toggles[MetricsServerAppSetElement] = false
	}
	return toggles
}
