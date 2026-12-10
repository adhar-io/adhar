package civo

import (
	"context"
	"fmt"
	"strings"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// The models node pool on Civo (platform/providers/model_pool.go).
//
// Civo's GPU quota is OFF on a new account and no API reports it: the quota
// endpoint has no GPU field. So a GPU size the account's size list does not
// show is unavailable, and one it does show is UNKNOWN — `placement: auto`
// then takes the CPU node, and `placement: gpu` builds it with a warning that
// the quota could not be checked (enable GPUs through Civo support first).

// civoGPUQuotaVerdict decides from the account's size names (nil = unreadable).
func civoGPUQuotaVerdict(m provider.ModelMachine, sizeNames []string) provider.GPUQuota {
	if sizeNames == nil {
		return provider.GPUQuota{Status: provider.GPUQuotaUnknown, Quota: m.Quota, Detail: "could not list Civo sizes"}
	}
	for _, n := range sizeNames {
		if strings.EqualFold(n, m.Type) {
			return provider.GPUQuota{Status: provider.GPUQuotaUnknown, Quota: m.Quota,
				Detail: fmt.Sprintf("%s is listed, but Civo publishes no GPU quota (off by default; ask Civo support)", m.Type)}
		}
	}
	return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: m.Quota,
		Detail: fmt.Sprintf("%s is not in this account's size list", m.Type)}
}

// ProbeGPUQuota implements provider.GPUQuotaProber. Read-only: the size list.
func (p *Provider) ProbeGPUQuota(_ context.Context, m provider.ModelMachine, _ int) provider.GPUQuota {
	var names []string
	if p.client != nil {
		if sizes, err := p.client.ListInstanceSizes(); err == nil {
			names = []string{}
			for _, s := range sizes {
				names = append(names, s.Name)
			}
		}
	}
	return civoGPUQuotaVerdict(m, names)
}

// civoClusterQuota is the answer for a plan's quota shortfalls; phantom usage
// (quota reports use, the account holds nothing) is Unknown, as the create
// path treats it.
func civoClusterQuota(shortfalls []string, phantom bool) provider.GPUQuota {
	switch {
	case len(shortfalls) == 0:
		return provider.GPUQuota{Status: provider.GPUQuotaAvailable, Quota: "Civo account quota"}
	case phantom:
		return provider.GPUQuota{Status: provider.GPUQuotaUnknown, Quota: "Civo account quota",
			Detail: "the quota reports usage the account does not hold: " + strings.Join(shortfalls, "; ")}
	default:
		return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: "Civo account quota",
			Detail: "Civo account quota: " + strings.Join(shortfalls, "; ")}
	}
}

// civoSpecPlan is the instance sizes a spec creates, the way each create path
// lists them for its own quota check.
func (p *Provider) civoSpecPlan(spec *types.ClusterSpec) []string {
	if !provider.ClusterModeIsManaged(p.config.ClusterMode) {
		return plannedInstanceSizes(spec, p.config.controlPlaneSize(nil), p.config.workerSize("", "", false), p.config.DefaultNodeCount)
	}
	var plan []string
	for _, pool := range p.buildCivoPools(spec) {
		for i := 0; i < pool.Count; i++ {
			plan = append(plan, pool.Size)
		}
	}
	return plan
}

// ProbeClusterQuota implements provider.ClusterQuotaProber: the create path's
// quota arithmetic on a spec, read-only.
func (p *Provider) ProbeClusterQuota(_ context.Context, spec *types.ClusterSpec) provider.GPUQuota {
	if p.client == nil || spec == nil {
		return provider.GPUQuota{Status: provider.GPUQuotaUnknown, Detail: "no Civo client"}
	}
	q, err := p.client.GetQuota()
	if err != nil {
		return provider.GPUQuota{Status: provider.GPUQuotaUnknown, Detail: "could not read the account quota"}
	}
	plan := p.civoSpecPlan(spec)
	shortfalls := quotaShortfallForPlan(p, q, plan)
	outright := quotaOutright(p, q, plan)
	return civoClusterQuota(shortfalls, quotaUsageIsPhantom(shortfalls, outright, len(shortfalls) > 0 && len(outright) == 0 && p.accountLooksEmpty()))
}
