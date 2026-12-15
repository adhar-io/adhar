package gcp

import (
	"context"
	"fmt"
	"strings"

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
//   - the workers at their STARTING size (replicas / minWorkers) plus the
//     models pool's disk (already on SSD) plus the SSD already in use plus
//     ssdHeadroomGB left free fit: workers get pd-balanced, and the control
//     plane too if it also fits. Until 2026-12-05 this counted the workers at
//     maxWorkers, which on the live GCP cluster (maxWorkers 10) denied SSD to
//     every node although the starting four fitted; a DEBUG note now says when
//     maxWorkers does not fit (it is not a problem with this bring-up, and the
//     scale path warns when a worker it adds actually falls back);
//   - otherwise every boot disk stays pd-standard, with a WARNING naming
//     SSD_TOTAL_GB have vs need, the number to raise it to, and the explicit
//     alternative;
//   - a quota that cannot be read keeps pd-standard and warns. auto never fails.
//
// A pd-standard disk auto chooses is sized for throughput (pdStandardFloorGB)
// where DISKS_TOTAL_GB holds it, because pd-standard's MB/s scales with GB.
//
// An explicit disk_type is honoured exactly as before (including the quota
// refusal for an explicit SSD type that does not fit). The resolved type is
// stamped on every instance (label adhar-boot-disk). The scale paths —
// `adhar cluster scale` and the in-cluster node autoscaler, which build their
// provider from a config that still says `auto` — decide for the workers they
// add (resolveScaleDiskType): pd-balanced while SSD_TOTAL_GB holds them,
// pd-standard with a warning once it does not, and the type the group already
// runs (the label) when the quotas cannot be read.

// DiskTypeAuto is the disk_type that resolves at create time.
const DiskTypeAuto = "auto"

// ssdHeadroomGB is the SSD_TOTAL_GB that boot disks never take, at create or at
// scale: what the cluster itself draws at runtime. Every CI workspace is a
// persistent disk of its own on adhar-ci, which is pd-balanced on GCP
// (adharplatform.ciStorageParameters: pd-standard ran the kit's tests
// 100-1000× slower), and Tekton keeps a finished run's workspace until the run
// is pruned. Boot disks that filled the quota to the last GB would leave every
// new CI workspace Pending on QUOTA_EXCEEDED — a build outage that names no
// disk. 50 GB holds a handful of runs; a busy CI needs SSD_TOTAL_GB raised.
const ssdHeadroomGB = 50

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

// bootDiskType is the boot-disk type of a new instance of a role.
func (c *Config) bootDiskType(controlPlane bool) string {
	if controlPlane {
		return c.controlPlaneDiskType()
	}
	return c.workerDiskType()
}

// pdStandardFloorGB is the smallest boot disk `auto` gives a node it puts on
// pd-standard. pd-standard's throughput and IOPS scale with its SIZE (about
// 0.12 MB/s and 0.75 read / 1.5 write IOPS per GB): 100 GB is ~12 MB/s, which
// is what saturated the live GCP workers (2026-12-05: sda 100% busy, I/O PSI
// "full" 28-70%, containerd `failed to delete task: context deadline
// exceeded`, pods stuck Terminating, a 9.5 MB image taking 6 minutes to pull).
// 300 GB is ~36 MB/s and 225/450 IOPS — three times the ceiling for the price
// of 100 GB of pd-balanced — and it counts against DISKS_TOTAL_GB, not
// SSD_TOTAL_GB, so it is applied only where DISKS_TOTAL_GB holds it.
const pdStandardFloorGB = 300

// autoDiskDecision is what `auto` resolved to, and the warning (if any).
// pdStandardGB is the size of the pd-standard disks it chose (0 = keep the
// configured size).
type autoDiskDecision struct {
	controlPlane, workers string
	pdStandardGB          int64
	// warning is a problem with THIS cluster (logged as a warning); note is
	// what may happen later (logged as info).
	warning, note string
}

// startingSize is a node group's size when the cluster is created: its
// replicas, or its autoscaling minimum when that is larger.
func startingSize(g types.NodeGroupSpec) int64 {
	n := int64(g.Replicas)
	if m := int64(g.AutoScaling.MinReplicas); m > n {
		n = m
	}
	return n
}

// fullSize is a node group's size at its autoscaling maximum.
func fullSize(g types.NodeGroupSpec) int64 {
	n := startingSize(g)
	if m := int64(g.AutoScaling.MaxReplicas); m > n {
		n = m
	}
	return n
}

// resolveAutoDiskTypes decides `auto` from the read quotas (ok false = they
// could not be read). Pure, so every branch is a test.
//
// SSD is budgeted at the cluster's STARTING size, not at maxWorkers. Budgeting
// at maxWorkers denied SSD to the whole cluster for nodes the autoscaler might
// never add — on the live GCP cluster (maxWorkers 10, SSD_TOTAL_GB 500, models
// pool 200 GB) every boot disk went pd-standard although the four starting
// workers fitted. A worker added later takes pd-balanced while the quota still
// holds it, and pd-standard with a warning once it does not
// (resolveScaleDiskType). The cluster stays on SSD wherever the quota allows.
//
// cpDiskGB is the control plane's boot disk (control_plane_disk_size_gb; <= 0 =
// diskGB): it holds etcd, the control-plane images and the DaemonSets', not
// node-local volumes, so it can be a fraction of a worker's.
func resolveAutoDiskTypes(spec *types.ClusterSpec, diskGB, cpDiskGB int64, limits, usage map[string]float64, ok bool, region string) autoDiskDecision {
	const consequence = "pd-standard caps at ~12-15 MB/s per 100 GB, which under CI load stalls containerd: slow builds and nodes going NotReady"
	limit, has := limits["SSD_TOTAL_GB"]

	// What is already on SSD whatever auto decides: groups with their own
	// SSD disk (the models pool's pd-balanced). Workers at their starting size
	// (what the create needs) and at full size (what the autoscaler may add).
	var fixed, workers, workersFull, nodesFull int64
	for _, g := range spec.NodeGroups {
		n, full := startingSize(g), fullSize(g)
		if n <= 0 && full <= 0 {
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
		workersFull += full * diskGB
		nodesFull += full
	}
	cp := int64(gcpControlPlaneReplicas(spec))
	if cp <= 0 {
		cp = 1
	}
	if cpDiskGB <= 0 {
		cpDiskGB = diskGB
	}
	cpGB := cp * cpDiskGB

	// Every pd-standard boot disk auto chooses gets the throughput floor when
	// DISKS_TOTAL_GB holds it for every node that could be pd-standard (the
	// control plane and the workers at full size). 0 = keep diskGB.
	pdStandardGB := func() int64 {
		if diskGB >= pdStandardFloorGB || !ok {
			return 0
		}
		dl, has := limits["DISKS_TOTAL_GB"]
		if !has {
			return 0
		}
		if float64((cp+nodesFull)*pdStandardFloorGB) > dl-usage["DISKS_TOTAL_GB"] {
			return 0
		}
		return pdStandardFloorGB
	}
	standard := autoDiskDecision{controlPlane: diskPdStandard, workers: diskPdStandard, pdStandardGB: pdStandardGB()}
	sized := ""
	if standard.pdStandardGB > 0 {
		sized = fmt.Sprintf(" The pd-standard boot disks are %d GB (not %d) so each gets ~%d MB/s.", standard.pdStandardGB, diskGB, standard.pdStandardGB*12/100)
	}

	if !ok || !has {
		standard.warning = fmt.Sprintf("disk_type auto: could not read the SSD_TOTAL_GB quota of region %s, so the boot disks stay pd-standard. "+
			"%s.%s Set disk_type: pd-balanced once SSD_TOTAL_GB is known to hold the cluster", region, consequence, sized)
		return standard
	}
	// The headroom CI workspaces draw at runtime is never given to a boot disk.
	avail := limit - usage["SSD_TOTAL_GB"]
	room := avail - ssdHeadroomGB

	var d autoDiskDecision
	switch {
	case float64(fixed+workers+cpGB) <= room:
		d = autoDiskDecision{controlPlane: diskPdBalanced, workers: diskPdBalanced}
	case float64(fixed+workers) <= room:
		d = autoDiskDecision{controlPlane: diskPdStandard, workers: diskPdBalanced, pdStandardGB: standard.pdStandardGB}
	default:
		need := fixed + workers
		raiseTo := usage["SSD_TOTAL_GB"] + float64(fixed+workersFull+cpGB+ssdHeadroomGB)
		standard.warning = fmt.Sprintf("disk_type auto: SSD_TOTAL_GB in %s has %.0f GB available of %.0f, and pd-balanced workers need %d GB "+
			"(starting workers %d GB + models pool %d GB) with %d GB left free for CI workspaces, so the boot disks stay pd-standard. %s.%s "+
			"Fix: raise SSD_TOTAL_GB to at least %.0f GB (the whole cluster at maxWorkers), lower disk_size_gb, or pass disk_type: pd-balanced once it is raised",
			region, avail, limit, need, workers, fixed, ssdHeadroomGB, consequence, sized, raiseTo)
		return standard
	}
	// The starting cluster fits; note (logAutoDiskDecision) when the
	// autoscaler's full size does not: nothing is wrong with this bring-up, and
	// the scale path warns when a worker it adds actually falls back.
	if float64(fixed+workersFull) > room-float64(boolGB(d.controlPlane == diskPdBalanced, cpGB)) {
		d.note = fmt.Sprintf("disk_type auto: SSD_TOTAL_GB in %s holds the starting workers on pd-balanced but not all %d at maxWorkers; "+
			"workers the autoscaler adds beyond it take pd-standard (warned when it happens). SSD_TOTAL_GB of at least %.0f GB keeps every worker on SSD",
			region, nodesFull, usage["SSD_TOTAL_GB"]+float64(fixed+workersFull+boolGB(d.controlPlane == diskPdBalanced, cpGB)+ssdHeadroomGB))
	}
	return d
}

func boolGB(b bool, gb int64) int64 {
	if b {
		return gb
	}
	return 0
}

// resolveAutoDiskType resolves `auto` once, at create time, and warns through
// the logger (which `adhar up` routes above its checklist). A no-op for an
// explicit disk_type.
func (p *Provider) resolveAutoDiskType(ctx context.Context, spec *types.ClusterSpec) {
	if !p.config.isAutoDiskType() || spec == nil {
		return
	}
	limits, usage, ok := p.readQuotas(ctx)
	// A managed cluster's volumes are on SSD too (volume_quota.go): boot
	// disks get only what they leave.
	usage = withVolumeReservation(p.isManagedMode(), usage)
	d := resolveAutoDiskTypes(spec, p.diskSizeGB(), p.controlPlaneDiskSizeGB(), limits, usage, ok, p.config.Region)
	p.config.resolvedCPDiskType, p.config.resolvedWorkerDiskType = d.controlPlane, d.workers
	p.config.resolvedPdStandardGB = d.pdStandardGB
	logAutoDiskDecision(d)
}

// logAutoDiskDecision reports a decision through the logger (which `adhar up`
// routes above its checklist): a warning only when THIS cluster's boot disks
// fall back to pd-standard. That the autoscaler's workers past the SSD quota
// would fall back is a debug note: the bring-up is fine, and the scale path
// warns when a worker it adds actually does (scaleDiskDecision).
func logAutoDiskDecision(d autoDiskDecision) {
	switch {
	case d.warning != "":
		logger.Warnf("%s", d.warning)
	case d.note != "":
		logger.Debugf("%s", d.note)
	default:
		logger.Debugf("disk_type auto: control plane %s, workers %s (SSD_TOTAL_GB holds them)", d.controlPlane, d.workers)
	}
}

// bootDiskGB is the boot-disk size of a node getting diskType: base, or the
// pd-standard throughput size `auto` chose for a pd-standard disk.
func (c *Config) bootDiskGB(diskType string, base int64) int64 {
	if c.isAutoDiskType() && diskType == diskPdStandard && c.resolvedPdStandardGB > base {
		return c.resolvedPdStandardGB
	}
	return base
}

// scaleDiskDecision decides `auto` for `adding` new workers of a running
// cluster, from the type its workers were created with (inherited) and the
// quotas now. Pure, so every branch is a test:
//
//   - SSD_TOTAL_GB holds the new disks with ssdHeadroomGB still free:
//     pd-balanced — also for a group that started on pd-standard because the
//     quota was short then (raised since);
//   - it does not: pd-standard, at the throughput floor where DISKS_TOTAL_GB
//     holds it, with a warning naming the quota;
//   - the quotas cannot be read: the inherited type at its configured size, as
//     before (a scale is never failed over a quota it could not read).
func scaleDiskDecision(inherited string, adding int, diskGB int64, limits, usage map[string]float64, ok bool, region string) autoDiskDecision {
	keep := autoDiskDecision{workers: inherited}
	if !ok || adding <= 0 {
		return keep
	}
	limit, has := limits["SSD_TOTAL_GB"]
	if !has {
		return keep
	}
	need := int64(adding) * diskGB
	avail := limit - usage["SSD_TOTAL_GB"]
	if float64(need) <= avail-ssdHeadroomGB {
		return autoDiskDecision{workers: diskPdBalanced}
	}
	d := autoDiskDecision{workers: diskPdStandard}
	if diskGB < pdStandardFloorGB {
		if dl, has := limits["DISKS_TOTAL_GB"]; has && float64(int64(adding)*pdStandardFloorGB) <= dl-usage["DISKS_TOTAL_GB"] {
			d.pdStandardGB = pdStandardFloorGB
		}
	}
	size := diskGB
	if d.pdStandardGB > 0 {
		size = d.pdStandardGB
	}
	d.warning = fmt.Sprintf("disk_type auto: SSD_TOTAL_GB in %s has %.0f GB available of %.0f and %d new worker(s) need %d GB with %d GB left free for CI workspaces, "+
		"so they take %d GB pd-standard boot disks (slower: ~%d MB/s each). Raise SSD_TOTAL_GB to at least %.0f GB to keep new workers on SSD",
		region, avail, limit, adding, need, ssdHeadroomGB, size, size*12/100, usage["SSD_TOTAL_GB"]+float64(need+ssdHeadroomGB))
	return d
}

// resolveScaleDiskType gives the `adding` workers a scale path is about to
// create their boot disk under `auto` (scaleDiskDecision), warning through the
// logger. A no-op for an explicit disk_type or a type already resolved by the
// create in this process.
func (p *Provider) resolveScaleDiskType(ctx context.Context, workers []NodeInfo, prefix string, adding int) {
	c := p.config
	if !c.isAutoDiskType() || c.resolvedWorkerDiskType != "" {
		return
	}
	c.inheritAutoDiskType(workers, prefix)
	limits, usage, ok := p.readQuotas(ctx)
	d := scaleDiskDecision(c.resolvedWorkerDiskType, adding, p.diskSizeGB(), limits, usage, ok, c.Region)
	c.resolvedWorkerDiskType, c.resolvedPdStandardGB = d.workers, d.pdStandardGB
	if d.warning != "" {
		logger.Warnf("%s", d.warning)
	}
}

// diskSizeGB is the provider's boot-disk size.
func (p *Provider) diskSizeGB() int64 {
	if p.config.DiskSize > 0 {
		return int64(p.config.DiskSize)
	}
	return 50
}

// controlPlaneDiskSizeGB is the control plane's boot-disk size:
// control_plane_disk_size_gb, else the provider's.
func (p *Provider) controlPlaneDiskSizeGB() int64 {
	return p.config.controlPlaneDiskGB(p.diskSizeGB())
}

// controlPlaneDiskGB is ControlPlaneDiskSize when set, else base.
func (c *Config) controlPlaneDiskGB(base int64) int64 {
	if c.ControlPlaneDiskSize > 0 {
		return int64(c.ControlPlaneDiskSize)
	}
	return base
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
		if prefix == "" && isModelsWorker(n.InstanceName) {
			continue
		}
		return n.DiskType
	}
	return ""
}
