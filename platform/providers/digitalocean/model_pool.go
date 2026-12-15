package digitalocean

import (
	"context"
	"fmt"
	"strings"

	"github.com/digitalocean/godo"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// The models node pool on DigitalOcean (platform/providers/model_pool.go).
// DigitalOcean publishes no GPU quota: a GPU droplet size is usable when the
// size list THIS ACCOUNT sees has it, available, in the cluster's region —
// GPU droplets exist only in NYC2, AMS3 and TOR1, so a cluster in nyc1 cannot
// have one in its VPC and the pool falls back to CPU (placement auto).

// doGPUQuotaVerdict decides from the account's size list (nil = unreadable).
func doGPUQuotaVerdict(m provider.ModelMachine, region string, sizes map[string]godo.Size) provider.GPUQuota {
	if sizes == nil {
		return provider.GPUQuota{Status: provider.GPUQuotaUnknown, Quota: m.Quota, Detail: "could not list droplet sizes"}
	}
	s, ok := sizes[m.Type]
	if !ok {
		return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: m.Quota,
			Detail: fmt.Sprintf("this account is not offered %s (GPU droplets not enabled)", m.Type)}
	}
	if !s.Available {
		return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: m.Quota,
			Detail: fmt.Sprintf("%s is currently unavailable", m.Type)}
	}
	for _, r := range s.Regions {
		if strings.EqualFold(r, region) {
			return provider.GPUQuota{Status: provider.GPUQuotaAvailable, Quota: m.Quota,
				Detail: fmt.Sprintf("%s is offered in %s", m.Type, region)}
		}
	}
	return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: m.Quota,
		Detail: fmt.Sprintf("%s is offered only in %s, not in the cluster's region %s",
			m.Type, strings.Join(s.Regions, ", "), region)}
}

// ProbeGPUQuota implements provider.GPUQuotaProber. Read-only: GET /v2/sizes.
func (p *Provider) ProbeGPUQuota(ctx context.Context, m provider.ModelMachine, _ int) provider.GPUQuota {
	var sizes map[string]godo.Size
	if p.client != nil {
		if s, err := p.sizesBySlug(ctx); err == nil {
			sizes = s
		}
	}
	return doGPUQuotaVerdict(m, p.config.Region, sizes)
}

// doDropletQuota is the account's droplet limit against what a cluster adds.
// DigitalOcean meters accounts by droplet COUNT (not vCPU), and a DOKS node is
// a droplet too. known false = the limit or the droplets could not be read.
func doDropletQuota(limit, existing, need int, known bool) provider.GPUQuota {
	if !known || limit <= 0 {
		return provider.GPUQuota{Status: provider.GPUQuotaUnknown, Quota: "droplet limit", Detail: "could not read the account's droplet limit"}
	}
	if avail := limit - existing; need > avail {
		return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: "droplet limit",
			Detail: fmt.Sprintf("droplet limit: need %d droplets, %d of %d available", need, avail, limit)}
	}
	return provider.GPUQuota{Status: provider.GPUQuotaAvailable, Quota: "droplet limit",
		Detail: fmt.Sprintf("%d droplets fit the limit of %d (%d in use)", need, limit, existing)}
}

// specDroplets is how many droplets a spec creates: the control plane in
// compute mode, plus every node group.
func specDroplets(spec *types.ClusterSpec, managed bool) int {
	n := 0
	if !managed {
		// Every control plane: a highly available cluster has several, and a
		// spec may ask for HA without a count (provider.ControlPlaneCount).
		n = provider.ControlPlaneCount(spec)
	}
	for _, g := range spec.NodeGroups {
		if g.Replicas > 0 {
			n += g.Replicas
		}
	}
	return n
}

// ProbeClusterQuota implements provider.ClusterQuotaProber. Read-only:
// GET /v2/account and the droplet list.
func (p *Provider) ProbeClusterQuota(ctx context.Context, spec *types.ClusterSpec) provider.GPUQuota {
	if p.client == nil || spec == nil {
		return doDropletQuota(0, 0, 0, false)
	}
	acct, _, err := p.client.Account.Get(ctx)
	if err != nil || acct == nil {
		return doDropletQuota(0, 0, 0, false)
	}
	droplets, err := allDroplets(ctx, p.client)
	if err != nil {
		return doDropletQuota(0, 0, 0, false)
	}
	managed := provider.ClusterModeIsManaged(p.config.ClusterMode)
	return doDropletQuota(acct.DropletLimit, len(droplets), specDroplets(spec, managed), true)
}
