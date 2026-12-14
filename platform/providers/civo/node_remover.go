package civo

import (
	"context"
	"fmt"
	"log"

	"github.com/civo/civogo"

	provider "adhar-io/adhar/platform/providers"
)

// RemoveWorkerNode implements provider.NodeRemover: it removes the ONE node the
// caller drained, never "whichever instance a smaller count leaves out". The
// node autoscaler needs it to scale down at all — without it every idle
// cooldown on Civo ended in ScaleDownFailed and the cluster stayed at its
// high-water mark.
//
// Compute: retire the worker over SSH (drain + delete the Node) and delete its
// instance. Managed: delete the pool instance whose hostname is the node
// (Civo's per-instance pool delete, which DOKS has no equivalent of), never
// the node at master_ip: it runs `k3s agent` like the rest, but its public IP
// is the cluster's api_endpoint, the address every kubeconfig dials.
func (p *Provider) RemoveWorkerNode(ctx context.Context, clusterID, nodeName string) error {
	if p.isComputeCluster(clusterID) {
		return p.removeComputeWorker(clusterID, nodeName)
	}
	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return err
	}
	cluster, err := p.client.GetKubernetesCluster(id)
	if err != nil {
		return fmt.Errorf("reading Civo cluster %s: %w", clusterID, err)
	}
	pools, err := p.client.ListKubernetesClusterPools(id)
	if err != nil {
		return fmt.Errorf("listing node pools of Civo cluster %s: %w", clusterID, err)
	}
	pool, inst := civoPoolInstanceForNode(pools, nodeName)
	if inst == nil {
		// Already gone (a retry after a partial removal): nothing to delete,
		// and the caller removes the leftover Node object.
		log.Printf("Node %q is in no pool of Civo cluster %s; nothing to remove", nodeName, clusterID)
		return nil
	}
	if cluster.MasterIP != "" && inst.PublicIP == cluster.MasterIP {
		return fmt.Errorf("node %q holds the public address of Civo cluster %s (its API endpoint); it is never removed", nodeName, clusterID)
	}
	if pool.Count <= 1 {
		return fmt.Errorf("node %q is the last node of pool %s; Civo refuses an empty pool", nodeName, pool.ID)
	}
	log.Printf("Removing node %q (instance %s) from pool %s of Civo cluster %s", nodeName, inst.ID, pool.ID, clusterID)
	if _, err := p.client.DeleteKubernetesClusterPoolInstance(id, pool.ID, inst.ID); err != nil && !civoNotFound(err) {
		return fmt.Errorf("deleting pool instance %s of Civo cluster %s: %w", inst.ID, clusterID, err)
	}
	p.clearClustersFromCache(clusterID)

	// Civo documents neither whether that delete lowers the pool's count nor
	// that it does not — and the pool's count is desired state Civo reconciles
	// to, so an unchanged count would bring a replacement node back and the
	// scale-down would save nothing. Pin the count to one less than it was;
	// when Civo already lowered it this is the no-op the scale path skips.
	want := pool.Count - 1
	after, err := p.client.ListKubernetesClusterPools(id)
	if err != nil {
		return fmt.Errorf("node %q removed, but re-reading pool %s failed (its count may bring a replacement back): %w", nodeName, pool.ID, err)
	}
	for _, ap := range after {
		if ap.ID != pool.ID || ap.Count <= want {
			continue
		}
		if _, err := p.client.UpdateKubernetesClusterPool(id, pool.ID, civoPoolCountUpdate(ap, want, p.config.Region)); err != nil {
			return fmt.Errorf("node %q removed, but lowering pool %s to %d failed (Civo may replace the node): %w", nodeName, pool.ID, want, err)
		}
	}
	return nil
}

// civoPoolInstanceForNode finds the pool instance a node runs on. On Civo
// managed k3s a node is named after its instance's hostname.
func civoPoolInstanceForNode(pools []civogo.KubernetesPool, nodeName string) (*civogo.KubernetesPool, *civogo.KubernetesInstance) {
	short := provider.ShortNodeName(nodeName)
	for i := range pools {
		for j := range pools[i].Instances {
			h := pools[i].Instances[j].Hostname
			if h != "" && (h == nodeName || h == short) {
				return &pools[i], &pools[i].Instances[j]
			}
		}
	}
	return nil, nil
}

func (p *Provider) removeComputeWorker(clusterID, nodeName string) error {
	name := computeClusterName(clusterID)
	instances, err := p.computeClusterInstances(name)
	if err != nil {
		return err
	}
	masterIP, err := p.computeMasterIP(name)
	if err != nil {
		return err
	}
	signer, err := provider.LoadClusterSSHKey(name)
	if err != nil {
		return err
	}
	joined := provider.KubeadmJoinedNodes(signer, computeSSHUser, masterIP)
	target := civoComputeRemovalTarget(instances, nodeName, joined)
	if target == nil {
		log.Printf("Worker %q not found in cluster %q; nothing to remove", nodeName, name)
		return nil
	}
	log.Printf("Removing worker %q (instance %s) from cluster %q", nodeName, target.Hostname, name)
	if err := provider.RetireWorker(signer, computeSSHUser, masterIP, civoInstanceNodeName(*target, joined)); err != nil {
		log.Printf("Warning: %v", err)
	}
	if _, err := p.client.DeleteInstance(target.ID); err != nil && !civoNotFound(err) {
		return fmt.Errorf("deleting instance %s: %w", target.Hostname, err)
	}
	p.clearClustersFromCache(clusterID)
	return nil
}

// civoComputeRemovalTarget is the WORKER instance a node runs on; the control
// plane is never a target.
func civoComputeRemovalTarget(instances []civogo.Instance, nodeName string, joined provider.JoinedNodes) *civogo.Instance {
	short := provider.ShortNodeName(nodeName)
	for i := range instances {
		inst := instances[i]
		if isComputeMaster(&inst) || !hasTag(inst.Tags, computeWorkerTag) {
			continue
		}
		if inst.Hostname == nodeName || inst.Hostname == short || civoInstanceNodeName(inst, joined) == nodeName {
			return &instances[i]
		}
	}
	return nil
}

func hasTag(tags []string, want string) bool {
	for _, t := range tags {
		if t == want {
			return true
		}
	}
	return false
}
