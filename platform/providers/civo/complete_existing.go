package civo

import (
	"context"
	"fmt"
	"log"

	"adhar-io/adhar/platform/types"
)

// CompleteExistingCluster implements provider.ExistingClusterCompleter.
//
// `adhar up` reuses a cluster of the same name, and without this the reuse was
// all it did: a re-run after a failed `kubeadm init` or worker join "reused" a
// compute cluster with no admin.conf (GetKubeconfig failed) or no default
// StorageClass (cloud integration runs last, so every PVC stayed Pending), and
// a managed cluster still BUILDING was reused before Civo had a kubeconfig.
// Compute re-enters the idempotent build, adopting every instance that exists;
// managed waits for the cluster to be ACTIVE and keeps its kubeconfig.
func (p *Provider) CompleteExistingCluster(ctx context.Context, spec *types.ClusterSpec, cluster *types.Cluster) error {
	if spec == nil {
		return nil
	}
	if p.isComputeCluster(spec.Name) {
		_, err := p.buildComputeCluster(ctx, spec, true)
		return err
	}
	id := spec.Name
	if cluster != nil && cluster.ID != "" {
		id = cluster.ID
	}
	id, err := p.resolveCivoClusterID(id)
	if err != nil {
		return err
	}
	ready, err := p.waitForCivoClusterReady(ctx, id)
	if err != nil {
		return fmt.Errorf("Civo cluster %s did not become ready: %w", spec.Name, err)
	}
	if ready.KubeConfig != "" {
		if err := p.saveKubeconfig(spec.Name, ready.KubeConfig); err != nil {
			log.Printf("Warning: failed to save kubeconfig: %v", err)
		}
	}
	p.clusters[ready.ID] = p.civoToCluster(ready)
	return nil
}
