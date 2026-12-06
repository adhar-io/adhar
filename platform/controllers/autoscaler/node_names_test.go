package autoscaler

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"adhar-io/adhar/globals"
)

// Compute-mode nodes are named <cluster>-cp-<n> / <cluster>-<group>-<n> on new
// clusters and keep their old names (`<c>-master-0.<zone>.c.<project>.internal`,
// `<c>-worker-workers-0…`, `ip-10-0-1-5.<region>.compute.internal`) on clusters
// built before; a cluster may hold both after a scale-up. The autoscaler must
// classify every node by its LABELS, so neither form is mistaken for the other
// role or pool: a control plane counted as a worker would be offered for
// scale-down, a models node counted as a general worker would be drained for
// utilisation it was built to hold.
func TestNodesAreClassifiedByLabelUnderEitherNamingScheme(t *testing.T) {
	node := func(name string, labels map[string]string) corev1.Node {
		return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	}
	cp := map[string]string{controlPlaneLabel: ""}
	models := map[string]string{globals.BatchNodePoolLabel: globals.ModelNodePoolValue}
	batch := map[string]string{globals.BatchNodePoolLabel: globals.BatchNodePoolValue}

	for _, n := range []corev1.Node{
		node("adhar-cp-0", cp),
		node("adhar-master-0.asia-southeast1-a.c.adhar-cloud.internal", cp),
		node("ip-10-0-1-80.ap-southeast-1.compute.internal", cp),
	} {
		if IsWorker(n) {
			t.Errorf("%s is the control plane, not a worker", n.Name)
		}
	}
	for _, n := range []corev1.Node{
		node("adhar-workers-0", nil),
		node("adhar-worker-workers-0.asia-southeast1-a.c.adhar-cloud.internal", nil),
		// Named like a control plane or a pool, labelled as neither: a worker.
		node("adhar-cp-7", nil),
		node("adhar-models-0", nil),
	} {
		if !IsWorker(n) || isModelPoolNode(n) || isPoolNode(n) {
			t.Errorf("%s is a general worker", n.Name)
		}
	}
	for _, n := range []corev1.Node{node("adhar-models-0", models), node("adhar-worker-models-0.asia-southeast1-a.c.adhar-cloud.internal", models)} {
		if !isModelPoolNode(n) || isPoolNode(n) {
			t.Errorf("%s is a models-pool node", n.Name)
		}
	}
	for _, n := range []corev1.Node{node("adhar-batch-0", batch), node("adhar-worker-batch-0", batch)} {
		if !isPoolNode(n) || isModelPoolNode(n) {
			t.Errorf("%s is a batch-pool node", n.Name)
		}
	}
}
