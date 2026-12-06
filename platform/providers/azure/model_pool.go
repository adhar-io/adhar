package azure

import (
	"context"
	"fmt"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute"

	"adhar-io/adhar/globals"
	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// The models node pool on Azure (platform/providers/model_pool.go).

// azureModelPoolDisk is the OS disk of a VM by its name and size: a models-pool
// VM (`<cluster>-models-<n>`, `<cluster>-worker-models-<n>` on a cluster built
// before simple names) gets at least the pool's size for its VM
// size (a GPU VM's is larger: provider.ModelPoolDisk) on Premium SSD; every
// other VM keeps the provider's.
func azureModelPoolDisk(vmName, vmSize string, size int32, diskType string) (int32, string) {
	if !provider.IsModelPoolMachine(vmName) {
		return size, diskType
	}
	gb, dt, ok := provider.ModelPoolDisk("azure", globals.ModelNodeGroupName, vmSize)
	if !ok {
		return size, diskType
	}
	if size < gb {
		size = gb
	}
	// Standard_LRS is an HDD; StandardSSD/Premium/UltraSSD are SSD-class and
	// stay as configured.
	if strings.EqualFold(diskType, "Standard_LRS") || diskType == "" {
		diskType = dt
	}
	return size, diskType
}

// usagesNamed keeps the usages whose quota name is `name`.
func usagesNamed(usages []*armcompute.Usage, name string) []*armcompute.Usage {
	var out []*armcompute.Usage
	for _, u := range usages {
		if u != nil && u.Name != nil && u.Name.Value != nil && strings.EqualFold(*u.Name.Value, name) {
			out = append(out, u)
		}
	}
	return out
}

// otherFamilyVCPUs is the vCPU the spec's GPU node groups add: metered by
// their own family (StandardNCADSA100v4Family…), so not by the worker size's.
// Read from the models-pool table, which has no API dependency.
func (p *Provider) otherFamilyVCPUs(_ context.Context, spec *types.ClusterSpec) int {
	if spec == nil {
		return 0
	}
	total := 0
	for _, ng := range spec.NodeGroups {
		m, ok := provider.ModelMachineFor("azure", p.config.workerSize(ng.InstanceType, "", false))
		if !ok || !m.IsGPU() {
			continue
		}
		n := ng.Replicas
		if a := ng.AutoScaling.MaxReplicas; a > n {
			n = a
		}
		total += n * m.VCPU
	}
	return total
}

// azureGPUQuotaInputs is what the probe read.
type azureGPUQuotaInputs struct {
	location string
	// usages are the compute usages of the location; nil = unreadable.
	usages []*armcompute.Usage
	// offered: the location lists the size; offeredKnown false = unread.
	offered, offeredKnown bool
}

// azureGPUQuotaVerdict decides from what was read: the location must offer
// the size, and BOTH its family quota and Total Regional vCPUs must have room.
func azureGPUQuotaVerdict(m provider.ModelMachine, nodes int, in azureGPUQuotaInputs) provider.GPUQuota {
	need := int64(provider.QuotaUnits("azure", m, nodes))
	if in.offeredKnown && !in.offered {
		return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: m.Quota,
			Detail: fmt.Sprintf("%s is not offered in %s", m.Type, in.location)}
	}
	if in.usages == nil {
		return provider.GPUQuota{Status: provider.GPUQuotaUnknown, Quota: m.Quota, Detail: "could not read compute usages in " + in.location}
	}
	foundFamily := false
	for _, u := range in.usages {
		if u == nil || u.Name == nil || u.Name.Value == nil || u.Limit == nil || u.CurrentValue == nil {
			continue
		}
		name := *u.Name.Value
		isFamily := strings.EqualFold(name, m.Quota)
		if !isFamily && !strings.EqualFold(name, "cores") {
			continue
		}
		foundFamily = foundFamily || isFamily
		if avail := *u.Limit - int64(*u.CurrentValue); avail < need {
			q := m.Quota
			if !isFamily {
				q = "Total Regional vCPUs"
			}
			return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: q,
				Detail: fmt.Sprintf("%s: %d of %d vCPU available in %s, need %d", q, avail, *u.Limit, in.location, need)}
		}
	}
	if !foundFamily {
		return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: m.Quota,
			Detail: fmt.Sprintf("%s has no %s quota (the size is not sold to this subscription there)", in.location, m.Quota)}
	}
	return provider.GPUQuota{Status: provider.GPUQuotaAvailable, Quota: m.Quota,
		Detail: fmt.Sprintf("%s has room for %d vCPU in %s", m.Quota, need, in.location)}
}

// ProbeGPUQuota implements provider.GPUQuotaProber. Read-only: the compute
// usages and the VM sizes of the location.
func (p *Provider) ProbeGPUQuota(ctx context.Context, m provider.ModelMachine, nodes int) provider.GPUQuota {
	in := azureGPUQuotaInputs{location: p.config.Location}
	if p.vmSizesClient != nil {
		in.offered = p.vmSizeCores(ctx, p.config.Location, m.Type) > 0
		in.offeredKnown = in.offered // a 0 may be a read failure; only a hit is proof
		if !in.offered {
			in.offeredKnown = p.vmSizesReadable(ctx)
		}
	}
	if p.usageClient != nil {
		var usages []*armcompute.Usage
		pager := p.usageClient.NewListPager(p.config.Location, nil)
		ok := true
		for pager.More() {
			page, err := pager.NextPage(ctx)
			if err != nil {
				ok = false
				break
			}
			usages = append(usages, page.Value...)
		}
		if ok {
			in.usages = usages
			if in.usages == nil {
				in.usages = []*armcompute.Usage{}
			}
		}
	}
	return azureGPUQuotaVerdict(m, nodes, in)
}

// vmSizesReadable reports whether the location's VM size list can be read at
// all, so a size missing from it means "not offered" rather than "unread".
func (p *Provider) vmSizesReadable(ctx context.Context) bool {
	pager := p.vmSizesClient.NewListPager(p.config.Location, nil)
	if !pager.More() {
		return false
	}
	_, err := pager.NextPage(ctx)
	return err == nil
}

// ProbeClusterQuota implements provider.ClusterQuotaProber: the preflight's
// vCPU quota check (Total Regional vCPUs and the worker family) on a spec,
// read-only.
func (p *Provider) ProbeClusterQuota(ctx context.Context, spec *types.ClusterSpec) provider.GPUQuota {
	return provider.QuotaAnswerFromCheck(p.preflightQuota(ctx, spec))
}
