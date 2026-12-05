package gcp

import (
	"context"
	"fmt"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	container "google.golang.org/api/container/v1"

	"adhar-io/adhar/globals"
	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// The models node pool on GCP (platform/providers/model_pool.go).

// gcpModelPoolDisk is the boot disk of a models-pool instance, by its name
// (`<cluster>-worker-models-<n>`, the create and the scale path alike).
func gcpModelPoolDisk(instanceName string) (int32, string, bool) {
	if !provider.IsModelPoolMachine(instanceName) {
		return 0, "", false
	}
	return provider.ModelPoolDisk("gcp", globals.ModelNodeGroupName)
}

// gcpMachineHasGPU reports whether a machine type carries a GPU: the
// models-pool table's GPU types, and every accelerator-optimised family
// (a2, a3, a4, g2), whose GPUs are implied by the type.
func gcpMachineHasGPU(machineType string) bool {
	if provider.IsGPUMachineType("gcp", machineType) {
		return true
	}
	for _, family := range []string{"a2-", "a3-", "a4-", "g2-"} {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(machineType)), family) {
			return true
		}
	}
	return false
}

// gcpGPUScheduling is the scheduling block of an instance: nil for a CPU
// machine (GCE's defaults), TERMINATE-on-maintenance with automatic restart for
// a GPU one, which GCE refuses to create otherwise ("VMs with GPUs can't live
// migrate").
func gcpGPUScheduling(machineType string) *computepb.Scheduling {
	if !gcpMachineHasGPU(machineType) {
		return nil
	}
	terminate := computepb.Scheduling_TERMINATE.String()
	restart := true
	return &computepb.Scheduling{OnHostMaintenance: &terminate, AutomaticRestart: &restart}
}

// gcpGPUsAllRegions is the project-wide GPU cap — 0 on a new project, which
// is why most first GPU requests fail on IT rather than on the regional quota.
const gcpGPUsAllRegions = "GPUS_ALL_REGIONS"

// gcpQuota is one metric's limit and usage.
type gcpQuota struct{ limit, usage float64 }

// gcpGPUQuotaInputs is what the probe read from GCP.
type gcpGPUQuotaInputs struct {
	region, zone string
	// regional and project are the quotas by metric; a nil map was unreadable.
	regional, project map[string]gcpQuota
	// offered: the zone sells the machine type; offeredKnown false = unread.
	offered, offeredKnown bool
}

// gcpGPUQuotaVerdict decides from what was read: the zone must sell the type,
// and BOTH the regional GPU metric and GPUS_ALL_REGIONS must have room for
// `nodes` nodes' GPUs.
func gcpGPUQuotaVerdict(m provider.ModelMachine, nodes int, in gcpGPUQuotaInputs) provider.GPUQuota {
	need := float64(provider.QuotaUnits("gcp", m, nodes))
	if in.offeredKnown && !in.offered {
		return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: m.Quota,
			Detail: fmt.Sprintf("zone %s does not offer %s (no %s in this zone)", in.zone, m.Type, m.GPUModel)}
	}
	if in.regional == nil {
		return provider.GPUQuota{Status: provider.GPUQuotaUnknown, Quota: m.Quota,
			Detail: "could not read the quotas of region " + in.region}
	}
	q, ok := in.regional[m.Quota]
	if !ok {
		return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: m.Quota,
			Detail: fmt.Sprintf("region %s has no %s quota (the GPU is not sold there)", in.region, m.Quota)}
	}
	if avail := q.limit - q.usage; avail < need {
		return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: m.Quota,
			Detail: fmt.Sprintf("%s: %.0f of %.0f available in %s, need %.0f", m.Quota, avail, q.limit, in.region, need)}
	}
	if in.project != nil {
		if g, ok := in.project[gcpGPUsAllRegions]; ok {
			if avail := g.limit - g.usage; avail < need {
				return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: gcpGPUsAllRegions,
					Detail: fmt.Sprintf("%s: %.0f of %.0f available (project-wide), need %.0f", gcpGPUsAllRegions, avail, g.limit, need)}
			}
		}
	}
	return provider.GPUQuota{Status: provider.GPUQuotaAvailable, Quota: m.Quota,
		Detail: fmt.Sprintf("%s: room for %.0f in %s", m.Quota, need, in.region)}
}

// ProbeGPUQuota implements provider.GPUQuotaProber. Read-only: regions.get,
// projects.get and machineTypes.get.
func (p *Provider) ProbeGPUQuota(ctx context.Context, m provider.ModelMachine, nodes int) provider.GPUQuota {
	in := gcpGPUQuotaInputs{region: p.config.Region, zone: p.config.Zone}
	if p.regionsClient != nil {
		if r, err := p.regionsClient.Get(ctx, &computepb.GetRegionRequest{Project: p.config.ProjectID, Region: p.config.Region}); err == nil {
			in.regional = map[string]gcpQuota{}
			for _, q := range r.GetQuotas() {
				in.regional[q.GetMetric()] = gcpQuota{q.GetLimit(), q.GetUsage()}
			}
		}
	}
	if p.projectsClient != nil {
		if pr, err := p.projectsClient.Get(ctx, &computepb.GetProjectRequest{Project: p.config.ProjectID}); err == nil {
			in.project = map[string]gcpQuota{}
			for _, q := range pr.GetQuotas() {
				in.project[q.GetMetric()] = gcpQuota{q.GetLimit(), q.GetUsage()}
			}
		}
	}
	if p.machineTypesClient != nil && p.config.Zone != "" {
		_, err := p.machineTypesClient.Get(ctx, &computepb.GetMachineTypeRequest{
			Project: p.config.ProjectID, Zone: p.config.Zone, MachineType: m.Type})
		switch {
		case err == nil:
			in.offered, in.offeredKnown = true, true
		case strings.Contains(err.Error(), "404") || strings.Contains(strings.ToLower(err.Error()), "notfound") ||
			strings.Contains(strings.ToLower(err.Error()), "not found"):
			in.offered, in.offeredKnown = false, true
		}
	}
	return gcpGPUQuotaVerdict(m, nodes, in)
}

// gcpDiskNeeds is the boot-disk GB a spec needs per quota metric: each group's
// own disk (the models pool's pd-balanced, whatever the provider's) against
// the metric its type counts toward — only pd-standard is DISKS_TOTAL_GB,
// everything else (pd-balanced, pd-ssd) is SSD_TOTAL_GB. The control plane
// takes the provider's disk at cpGB (a pd-standard disk `auto` chose is larger
// than the configured size, disk_auto.go).
func gcpDiskNeeds(spec *types.ClusterSpec, cpGB, defaultGB int64, cpType, defaultType string) map[string]int64 {
	out := map[string]int64{}
	add := func(n int, gb int64, diskType string) {
		if n <= 0 {
			return
		}
		out[gcpDiskMetric(diskType)] += int64(n) * gb
	}
	cp := spec.ControlPlane.Replicas
	if cp <= 0 {
		cp = 1
	}
	add(cp, cpGB, cpType)
	for _, g := range spec.NodeGroups {
		gb, dt := defaultGB, defaultType
		if g.DiskSizeGB > 0 {
			gb = int64(g.DiskSizeGB)
		}
		if g.DiskType != "" {
			dt = g.DiskType
		}
		add(g.Replicas, gb, dt)
	}
	return out
}

// gcpDiskMetric is the quota a disk type counts against.
func gcpDiskMetric(diskType string) string {
	if diskType == "" || diskType == "pd-standard" {
		return "DISKS_TOTAL_GB"
	}
	return "SSD_TOTAL_GB"
}

// gcpRegionalCPUs is the vCPU total that counts against the regional CPUS
// metric: E2/N1 machines. N2 counts against N2_CPUS and the accelerator
// families against their own (A2_CPUS…), so the models pool's n2-highmem-8 or
// a2-ultragpu-1g must not be charged to CPUS — though every vCPU still counts
// against CPUS_ALL_REGIONS.
func gcpCountsAgainstRegionalCPUS(machineType string) bool {
	t := strings.ToLower(strings.TrimSpace(machineType))
	return strings.HasPrefix(t, "e2-") || strings.HasPrefix(t, "n1-") || strings.HasPrefix(t, "custom-")
}

// gcpDiskShape says which nodes make up a disk metric's need ("3 x 256 GB
// pd-standard"), for the quota message.
func gcpDiskShape(spec *types.ClusterSpec, cpGB, defaultGB int64, cpType, defaultType, metric string) string {
	var parts []string
	add := func(n int, gb int64, dt, what string) {
		if n > 0 && gcpDiskMetric(dt) == metric {
			if dt == "" {
				dt = "pd-standard"
			}
			parts = append(parts, fmt.Sprintf("%d x %d GB %s (%s)", n, gb, dt, what))
		}
	}
	cp := spec.ControlPlane.Replicas
	if cp <= 0 {
		cp = 1
	}
	add(cp, cpGB, cpType, "control plane")
	for _, g := range spec.NodeGroups {
		gb, dt := defaultGB, defaultType
		if g.DiskSizeGB > 0 {
			gb = int64(g.DiskSizeGB)
		}
		if g.DiskType != "" {
			dt = g.DiskType
		}
		add(g.Replicas, gb, dt, g.Name)
	}
	return strings.Join(parts, " + ")
}

// gkeAcceleratorTypes maps a GPU model of the models-pool table onto GKE's
// accelerator type name.
var gkeAcceleratorTypes = map[string]string{
	"A100-80GB": "nvidia-a100-80gb",
	"H100-80GB": "nvidia-h100-80gb",
}

// gkeAccelerator is the accelerator block of a GKE node pool of this machine
// type, nil for a CPU type (or a GPU type the table cannot name, which GKE then
// refuses with its own message). DEFAULT installs the driver version GKE
// pairs with the node image.
func gkeAccelerator(machineType string, gpus int) *container.AcceleratorConfig {
	m, ok := provider.ModelMachineFor("gcp", machineType)
	if !ok || !m.IsGPU() {
		return nil
	}
	acc, ok := gkeAcceleratorTypes[m.GPUModel]
	if !ok {
		return nil
	}
	if gpus <= 0 {
		gpus = m.GPUs
	}
	return &container.AcceleratorConfig{
		AcceleratorType:             acc,
		AcceleratorCount:            int64(gpus),
		GpuDriverInstallationConfig: &container.GPUDriverInstallationConfig{GpuDriverVersion: "DEFAULT"},
	}
}

// gcpFamilyCPUMetric is the regional quota metric a machine family counts
// against besides CPUS_ALL_REGIONS, for the families that have one. E2 and N1
// count against CPUS (regionalCPUs); the accelerator-optimised families'
// vCPUs need no request (Google: "You don't need to request CPU quotas" for
// A2/A3), so they are not listed.
var gcpFamilyCPUMetric = map[string]string{
	"n2-": "N2_CPUS", "n2d-": "N2D_CPUS", "c2-": "C2_CPUS", "c2d-": "C2D_CPUS",
	"c3-": "C3_CPUS", "n4-": "N4_CPUS", "m1-": "M1_CPUS", "m3-": "M3_CPUS",
}

// familyCPUs is the spec's vCPUs by family metric (control plane included).
func (c *Config) familyCPUs(spec *types.ClusterSpec) map[string]int64 {
	out := map[string]int64{}
	add := func(t string, n int) {
		if n <= 0 {
			return
		}
		lt := strings.ToLower(strings.TrimSpace(t))
		for prefix, metric := range gcpFamilyCPUMetric {
			if strings.HasPrefix(lt, prefix) {
				if per, ok := machineTypeCPUs(t); ok {
					out[metric] += int64(n) * per
				}
			}
		}
	}
	cp := spec.ControlPlane.Replicas
	if cp <= 0 {
		cp = 1
	}
	add(c.controlPlaneSize(spec), cp)
	for _, g := range spec.NodeGroups {
		add(c.workerSize(g.InstanceType, "", false), g.Replicas)
	}
	return out
}

// ProbeClusterQuota implements provider.ClusterQuotaProber: the create-time
// quota arithmetic (quotaProblems) on a spec, read-only.
func (p *Provider) ProbeClusterQuota(ctx context.Context, spec *types.ClusterSpec) provider.GPUQuota {
	limits, usage, ok := p.readQuotas(ctx)
	if !ok {
		return provider.GPUQuota{Status: provider.GPUQuotaUnknown, Detail: "could not read the quotas of region " + p.config.Region}
	}
	return clusterQuotaFromProblems(p.config.quotaProblems(spec, limits, usage))
}

// clusterQuotaFromProblems is the answer for a list of quota problems: the
// first metric named is the quota to raise.
func clusterQuotaFromProblems(problems []string) provider.GPUQuota {
	if len(problems) == 0 {
		return provider.GPUQuota{Status: provider.GPUQuotaAvailable}
	}
	quota := problems[0]
	if i := strings.Index(quota, ":"); i > 0 {
		quota = quota[:i]
	}
	short := make([]string, len(problems))
	for i, pr := range problems {
		// The remedy after the dash is the create-time message's; the skip
		// warning carries its own.
		if j := strings.Index(pr, " — "); j > 0 {
			pr = pr[:j]
		}
		short[i] = pr
	}
	return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: quota, Detail: strings.Join(short, "; ")}
}
