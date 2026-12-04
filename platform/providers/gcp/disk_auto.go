package gcp

import (
	"context"
	"fmt"
	"strings"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/logger"
	"adhar-io/adhar/platform/types"
)

// `disk_type: auto` — the boot-disk default since 2026-12-05.
//
// Why: on the live GCP cluster (2026-12-04) a worker's 100 GB pd-standard boot
// disk saturated under CI load. pd-standard caps at ~12-15 MB/s; the disk sat
// at 79% busy with I/O PSI "full" at 37%, containerd stalled
// (`ContainerGCFailed: context deadline exceeded`), the node went NotReady
// twice, and the Tekton interceptor pod on it took twelve webhook deliveries —
// three app builds — down with it. The kubelet reservations were fine; it was
// the disk.
//
// Why not simply pd-balanced: it counts against the region's SSD_TOTAL_GB
// quota (250 GB by default in many regions), which a five-node cluster exceeds,
// and the create then fails with QUOTA_EXCEEDED. So `auto` reads SSD_TOTAL_GB
// at create time and takes pd-balanced where it fits:
//
//   - the workers at their FULL size (maxWorkers — every worker the autoscaler
//     will add gets the same disk) plus the models pool's disk (already on SSD)
//     plus the SSD already in use fit: workers get pd-balanced, and the control
//     plane too if it also fits;
//   - otherwise every boot disk stays pd-standard, with a WARNING naming
//     SSD_TOTAL_GB have vs need, the number to raise it to, and the explicit
//     alternative;
//   - a quota that cannot be read keeps pd-standard and warns. auto never fails.
//
// An explicit disk_type is honoured exactly as before (including the quota
// refusal for an explicit SSD type that does not fit). The resolved type is
// stamped on every instance (label adhar-boot-disk) and read back by the scale
// paths — `adhar cluster scale` and the in-cluster node autoscaler build their
// provider from a config that still says `auto` and never resolve it again — so
// a scaled worker gets the disk its cluster runs, never a different one.

// DiskTypeAuto is the disk_type that resolves at create time.
const DiskTypeAuto = "auto"

const (
	diskPdStandard = "pd-standard"
	diskPdBalanced = "pd-balanced"
	// bootDiskLabel records an instance's boot-disk type for the scale paths.
	bootDiskLabel = "adhar-boot-disk"
)

// isAutoDiskType reports whether the boot disk resolves at create time.
func (c *Config) isAutoDiskType() bool {
	t := strings.TrimSpace(c.DiskType)
	return t == "" || strings.EqualFold(t, DiskTypeAuto)
}

// workerDiskType is a worker's boot-disk type: the configured one, else what
// auto resolved (or a scale path inherited), else pd-standard.
func (c *Config) workerDiskType() string {
	if !c.isAutoDiskType() {
		return c.DiskType
	}
	if c.resolvedWorkerDiskType != "" {
		return c.resolvedWorkerDiskType
	}
	return diskPdStandard
}

// controlPlaneDiskType is the control plane's boot-disk type, likewise.
func (c *Config) controlPlaneDiskType() string {
	if !c.isAutoDiskType() {
		return c.DiskType
	}
	if c.resolvedCPDiskType != "" {
		return c.resolvedCPDiskType
	}
	return diskPdStandard
}

// autoDiskDecision is what `auto` resolved to, and the warning (if any).
type autoDiskDecision struct {
	controlPlane, workers string
	warning              string
}

// resolveAutoDiskTypes decides `auto` from the read quotas (ok false = they
// could not be read). Pure, so every branch is a test.
func resolveAutoDiskTypes(spec *types.ClusterSpec, diskGB int64, limits, usage map[string]float64, ok bool, region string) autoDiskDecision {
	standard := autoDiskDecision{controlPlane: diskPdStandard, workers: diskPdStandard}
	const consequence = "pd-standard caps at ~12-15 MB/s, which under CI load stalls containerd: slow builds and nodes going NotReady"
	limit, has := limits["SSD_TOTAL_GB"]
	if !ok || !has {
		standard.warning = fmt.Sprintf("disk_type auto: could not read the SSD_TOTAL_GB quota of region %s, so the boot disks stay pd-standard. "+
			"%s. Set disk_type: pd-balanced once SSD_TOTAL_GB is known to hold the cluster", region, consequence)
		return standard
	}
	avail := limit - usage["SSD_TOTAL_GB"]

	// What is already on SSD whatever auto decides: groups with their own
	// SSD disk (the models pool's pd-balanced).
	var fixed, workers int64
	for _, g := range spec.NodeGroups {
		n := int64(g.Replicas)
		if m := int64(g.AutoScaling.MaxReplicas); m > n {
			n = m
		}
		if n <= 0 {
			continue
		}
		if g.DiskType != "" {
			if gcpDiskMetric(g.DiskType) == "SSD_TOTAL_GB" {
				gb := diskGB
				if g.DiskSizeGB > 0 {
					gb = int64(g.DiskSizeGB)
				}
				fixed += n * gb
			}
			continue
		}
		workers += n * diskGB
	}
	cp := int64(spec.ControlPlane.Replicas)
	if cp <= 0 {
		cp = 1
	}
	cpGB := cp * diskGB

	switch {
	case float64(fixed+workers+cpGB) <= avail:
		return autoDiskDecision{controlPlane: diskPdBalanced, workers: diskPdBalanced}
	case float64(fixed+workers) <= avail:
		return autoDiskDecision{controlPlane: diskPdStandard, workers: diskPdBalanced}
	}
	need := fixed + workers
	raiseTo := usage["SSD_TOTAL_GB"] + float64(need+cpGB)
	standard.warning = fmt.Sprintf("disk_type auto: SSD_TOTAL_GB in %s has %.0f GB available of %.0f, and pd-balanced workers need %d GB "+
		"(workers at full size %d GB + models pool %d GB), so the boot disks stay pd-standard. %s. "+
		"Fix: raise SSD_TOTAL_GB to at least %.0f GB, or pass disk_type: pd-balanced",
		region, avail, limit, need, workers, fixed, consequence, raiseTo)
	return standard
}

// resolveAutoDiskType resolves `auto` once, at create time, and warns through
// the logger (which `adhar up` routes above its checklist). A no-op for an
// explicit disk_type.
func (p *Provider) resolveAutoDiskType(ctx context.Context, spec *types.ClusterSpec) {
	if !p.config.isAutoDiskType() || spec == nil {
		return
	}
	limits, usage, ok := p.readQuotas(ctx)
	d := resolveAutoDiskTypes(spec, p.diskSizeGB(), limits, usage, ok, p.config.Region)
	p.config.resolvedCPDiskType, p.config.resolvedWorkerDiskType = d.controlPlane, d.workers
	if d.warning != "" {
		logger.Warnf("%s", d.warning)
	} else {
		logger.Debugf("disk_type auto: control plane %s, workers %s (SSD_TOTAL_GB holds them)", d.controlPlane, d.workers)
	}
}

// diskSizeGB is the provider's boot-disk size.
func (p *Provider) diskSizeGB() int64 {
	if p.config.DiskSize > 0 {
		return int64(p.config.DiskSize)
	}
	return 50
}

// inheritAutoDiskType gives a scale path the boot disk its cluster runs: under
// `auto`, the type recorded on the group's existing workers (else any general
// worker's), never a fresh resolution; pd-standard when none recorded one (a
// cluster built before auto existed ran pd-standard).
func (c *Config) inheritAutoDiskType(workers []NodeInfo, prefix string) {
	if !c.isAutoDiskType() || c.resolvedWorkerDiskType != "" {
		return
	}
	if t := workersDiskType(workers, prefix); t != "" {
		c.resolvedWorkerDiskType = t
		return
	}
	if t := workersDiskType(workers, ""); t != "" {
		c.resolvedWorkerDiskType = t
		return
	}
	c.resolvedWorkerDiskType = diskPdStandard
}

// workersDiskType is the boot-disk type recorded on the workers with a name
// prefix ("" = any general worker; the models pool's own disk is not a worker
// disk), or "".
func workersDiskType(nodes []NodeInfo, prefix string) string {
	for _, n := range nodes {
		if n.DiskType == "" || !strings.HasPrefix(n.InstanceName, prefix) {
			continue
		}
		if prefix == "" && strings.Contains(n.InstanceName, "-worker-"+globals.ModelNodeGroupName+"-") {
			continue
		}
		return n.DiskType
	}
	return ""
}
