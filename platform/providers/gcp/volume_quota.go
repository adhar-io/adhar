package gcp

import (
	"context"
	"fmt"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// gkeVolumeSSDGB is what the platform's volumes take from SSD_TOTAL_GB on a
// managed GKE cluster.
//
// A kubeadm cluster's default StorageClass is node-local (adhar-local), so its
// ~90 claims live on the boot disks and draw no quota. GKE's default is
// `standard-rwo`, a pd-balanced disk per claim, and every pd-balanced GB
// counts against SSD_TOTAL_GB. The four big stores are moved to pd-standard
// (adhar-block, gke_storage.go); everything else stays on SSD, where
// databases belong. Measured on the first managed GKE run (2026-12-09,
// production profile with the models on): 52 bound claims holding 389 GiB and
// 10 more Pending at 203 GiB — 592 GiB — when the region's 500 GB ran out. The
// Pending ones included console-db, so the console never came up, and nothing
// before the create had said the quota could not hold the platform.
const gkeVolumeSSDGB = 600

// ssdFixedGB is what node groups with their own SSD disk take at their
// starting size (the models pool's pd-balanced boot disk).
func ssdFixedGB(spec *types.ClusterSpec, diskGB int64) int64 {
	if spec == nil {
		return 0
	}
	var fixed int64
	for _, g := range spec.NodeGroups {
		if g.DiskType == "" || gcpDiskMetric(g.DiskType) != "SSD_TOTAL_GB" {
			continue
		}
		gb := diskGB
		if g.DiskSizeGB > 0 {
			gb = int64(g.DiskSizeGB)
		}
		fixed += startingSize(g) * gb
	}
	return fixed
}

// volumeQuotaCheck is the preflight answer to "can this region hold the
// platform's volumes?" — managed mode only. Pure, so every branch is a test.
func volumeQuotaCheck(managed bool, spec *types.ClusterSpec, diskGB int64, limits, usage map[string]float64, ok bool, region string) (provider.Check, bool) {
	if !managed {
		return provider.Check{}, false
	}
	const name = "SSD quota for platform volumes"
	limit, has := limits["SSD_TOTAL_GB"]
	if !ok || !has {
		return provider.Check{Name: name, Status: provider.CheckWarn,
			Detail: fmt.Sprintf("could not read SSD_TOTAL_GB in %s; the platform's volumes need about %d GB of it on GKE", region, gkeVolumeSSDGB)}, true
	}
	need := gkeVolumeSSDGB + ssdFixedGB(spec, diskGB) + ssdHeadroomGB
	avail := limit - usage["SSD_TOTAL_GB"]
	if float64(need) <= avail {
		return provider.Check{Name: name, Status: provider.CheckPass,
			Detail: fmt.Sprintf("SSD_TOTAL_GB in %s has %.0f GB free; the platform needs about %d GB", region, avail, need)}, true
	}
	raiseTo := usage["SSD_TOTAL_GB"] + float64(need)
	return provider.Check{Name: name, Status: provider.CheckFail,
		Detail: fmt.Sprintf("SSD_TOTAL_GB in %s has %.0f GB free of %.0f, and the platform needs about %d GB on SSD "+
			"(%d GB of volumes on GKE's pd-balanced default class, %d GB of SSD node disks, %d GB for CI workspaces). "+
			"Volumes past the quota stay Pending on QUOTA_EXCEEDED, the console's database among them",
			region, avail, limit, need, gkeVolumeSSDGB, ssdFixedGB(spec, diskGB), ssdHeadroomGB),
		Fix: fmt.Sprintf("raise SSD_TOTAL_GB in %s to at least %.0f GB (IAM & Admin → Quotas, or `gcloud beta quotas preferences create "+
			"--service=compute.googleapis.com --quota-id=SSD-TOTAL-GB-per-project-region --dimensions=region=%s --preferred-value=%.0f`), "+
			"or use clusterMode: compute, whose volumes are node-local", region, raiseTo, region, raiseTo)}, true
}

// volumeCheck reads the quotas and runs volumeQuotaCheck.
func (p *Provider) volumeCheck(ctx context.Context, spec *types.ClusterSpec) (provider.Check, bool) {
	if !p.isManagedMode() {
		return provider.Check{}, false
	}
	limits, usage, ok := p.readQuotas(ctx)
	return volumeQuotaCheck(true, spec, p.diskSizeGB(), limits, usage, ok, p.config.Region)
}

// withVolumeReservation counts the platform's volumes as already used, so a
// managed cluster's boot disks are only given SSD that the volumes leave.
func withVolumeReservation(managed bool, usage map[string]float64) map[string]float64 {
	if !managed {
		return usage
	}
	out := make(map[string]float64, len(usage)+1)
	for k, v := range usage {
		out[k] = v
	}
	out["SSD_TOTAL_GB"] += gkeVolumeSSDGB
	return out
}
