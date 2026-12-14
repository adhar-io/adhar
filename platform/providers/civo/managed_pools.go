package civo

import (
	"fmt"
	"sort"
	"strings"

	"github.com/civo/civogo"
	corev1 "k8s.io/api/core/v1"

	"adhar-io/adhar/globals"
)

// Node groups on a MANAGED Civo cluster.
//
// Everything above the provider names a node group the way the configuration
// does — "workers" (or the environment's autoscaling.nodeGroup), "models",
// "batch" — while Civo addresses a pool only by its UUID. Passing the name
// through as the pool id made EVERY managed scale-up fail with
// `DatabaseClusterPoolNotFound` (mum1, 2026-12-12): the autoscaler decided
// correctly every three minutes, Civo refused each time, and the cluster sat
// at its two starting workers with 83 pods Pending for memory.
//
// A dedicated pool is created carrying its `adhar.io/node-pool` label
// (buildCivoPools), and Civo returns that label on the pools endpoint; the
// general pool carries none. So a name resolves to: the pool whose id it is,
// else the pool labelled with it, else — for any name that is not a dedicated
// pool's — the one pool without the label.

// civoPoolFor resolves a node-group name to the cluster's Civo pool.
func civoPoolFor(pools []civogo.KubernetesPool, name string) (*civogo.KubernetesPool, error) {
	for i := range pools {
		if pools[i].ID == name {
			return &pools[i], nil
		}
	}
	var labelled, general []*civogo.KubernetesPool
	for i := range pools {
		switch v := pools[i].Labels[globals.BatchNodePoolLabel]; {
		case v == name:
			labelled = append(labelled, &pools[i])
		case v == "":
			general = append(general, &pools[i])
		}
	}
	switch {
	case len(labelled) == 1:
		return labelled[0], nil
	case len(labelled) > 1:
		return nil, fmt.Errorf("%d Civo pools are labelled %s=%s (%s); cannot tell which one to scale",
			len(labelled), globals.BatchNodePoolLabel, name, poolIDs(labelled))
	}
	if name == globals.ModelNodePoolValue || name == globals.BatchNodePoolValue {
		return nil, fmt.Errorf("no Civo pool is labelled %s=%s (pools: %s)", globals.BatchNodePoolLabel, name, poolSummary(pools))
	}
	if len(general) != 1 {
		return nil, fmt.Errorf("node group %q is the general worker pool, and the cluster has %d Civo pools without a %s label (pools: %s)",
			name, len(general), globals.BatchNodePoolLabel, poolSummary(pools))
	}
	return general[0], nil
}

func poolIDs(pools []*civogo.KubernetesPool) string {
	ids := make([]string, 0, len(pools))
	for _, p := range pools {
		ids = append(ids, p.ID)
	}
	sort.Strings(ids)
	return strings.Join(ids, ", ")
}

func poolSummary(pools []civogo.KubernetesPool) string {
	if len(pools) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(pools))
	for _, p := range pools {
		label := p.Labels[globals.BatchNodePoolLabel]
		if label == "" {
			label = "general"
		}
		parts = append(parts, fmt.Sprintf("%s=%s×%d", label, p.ID, p.Count))
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

// managedPool resolves the named node group of a managed cluster through the
// pools endpoint (the cluster endpoint omits pool labels).
func (p *Provider) managedPool(clusterID, name string) (*civogo.KubernetesPool, error) {
	pools, err := p.client.ListKubernetesClusterPools(clusterID)
	if err != nil {
		return nil, fmt.Errorf("failed to list node pools for Civo cluster %s: %w", clusterID, err)
	}
	return civoPoolFor(pools, name)
}

// civoPoolCountUpdate changes a pool's count and NOTHING else. civogo's update
// body serialises `taints` without omitempty, so a count-only update sent
// "taints": null — on the models pool, whose NoSchedule taint (and label) is
// what keeps platform pods off the model server's node. Every update therefore
// carries the pool's own labels and taints, as the /pools listing returns them.
func civoPoolCountUpdate(pool civogo.KubernetesPool, count int, region string) *civogo.KubernetesClusterPoolUpdateConfig {
	taints := pool.Taints
	if taints == nil {
		taints = []corev1.Taint{}
	}
	return &civogo.KubernetesClusterPoolUpdateConfig{
		Count:  &count,
		Labels: pool.Labels,
		Taints: taints,
		Region: region,
	}
}
