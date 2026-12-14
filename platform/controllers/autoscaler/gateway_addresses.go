package autoscaler

import (
	"context"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"adhar-io/adhar/globals"
	pfactory "adhar-io/adhar/platform/providers"
)

// refreshGatewayAddresses re-records the edge addresses after the node set
// changed, on a cluster whose edge is its nodes (host-network Gateway, no load
// balancer: Civo compute, the custom provider).
//
// The CLI recorded them once at bootstrap and the platform controller stamps
// that list on the Gateway for external-dns, so every scale left it stale: a
// removed node's public IP stayed in the round-robin A records (requests to it
// failed, and the cloud can hand that IP to someone else), and an added node
// never served the edge. Best effort — a failure leaves the old list, which is
// what happened before.
func (r *Reconciler) refreshGatewayAddresses(ctx context.Context, prov pfactory.Provider, clusterID string) {
	gp, ok := prov.(pfactory.GatewayAddressProvider)
	if !ok {
		return
	}
	logger := log.FromContext(ctx)
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Name: globals.ClusterSpecConfigMapName, Namespace: r.Namespace}, cm); err != nil {
		return
	}
	current := cm.Data[globals.ClusterSpecGatewayAddressesKey]
	if strings.TrimSpace(current) == "" {
		// Nothing recorded: the edge is a load balancer, not the nodes.
		return
	}
	addrs, err := gp.GatewayAddresses(ctx, clusterID)
	if err != nil || len(addrs) == 0 {
		logger.Info("could not refresh the edge addresses after scaling; keeping the recorded ones", "error", err)
		return
	}
	next := strings.Join(addrs, ",")
	if next == current {
		return
	}
	patch := client.MergeFrom(cm.DeepCopy())
	cm.Data[globals.ClusterSpecGatewayAddressesKey] = next
	if err := r.Patch(ctx, cm, patch); err != nil {
		logger.Info("could not record the new edge addresses", "error", err)
		return
	}
	logger.Info("edge addresses follow the node set", "from", current, "to", next)
}
