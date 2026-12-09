package gcp

import (
	"os"
	"strings"
	"testing"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// The first managed GKE run had SSD_TOTAL_GB 500: the workers' boot disks
// went to pd-standard, and the platform's volumes on GKE's pd-balanced default
// class then ran the quota out with console-db Pending. The preflight must say
// so before the create, with the number to raise it to.
func TestAManagedClusterIsRefusedWithoutSSDForItsVolumes(t *testing.T) {
	spec := &types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{
		{Name: "workers", Replicas: 4},
		{Name: "models", Replicas: 1, DiskType: "pd-balanced", DiskSizeGB: 100},
		{Name: "batch", Replicas: 1, DiskType: "pd-standard", DiskSizeGB: 500}, // HDD: no SSD quota
	}}
	limits := map[string]float64{"SSD_TOTAL_GB": 500}
	usage := map[string]float64{"SSD_TOTAL_GB": 0}

	c, ok := volumeQuotaCheck(true, spec, 100, limits, usage, true, "asia-southeast1")
	if !ok || c.Status != provider.CheckFail {
		t.Fatalf("500 GB of SSD passed for a managed platform: %+v", c)
	}
	// 600 volumes + 100 models disk + 50 CI = 750.
	if !strings.Contains(c.Fix, "at least 750 GB") || !strings.Contains(c.Fix, "SSD-TOTAL-GB-per-project-region") {
		t.Errorf("the fix does not name the quota and the number to raise it to: %s", c.Fix)
	}

	limits["SSD_TOTAL_GB"] = 800
	if c, _ := volumeQuotaCheck(true, spec, 100, limits, usage, true, "asia-southeast1"); c.Status != provider.CheckPass {
		t.Errorf("800 GB holds the platform, got %s: %s", c.Status, c.Detail)
	}
	usage["SSD_TOTAL_GB"] = 100 // someone else's disks in the region
	if c, _ := volumeQuotaCheck(true, spec, 100, limits, usage, true, "asia-southeast1"); c.Status != provider.CheckFail {
		t.Errorf("the check ignored SSD already in use in the region: %s", c.Detail)
	}
	if c, _ := volumeQuotaCheck(true, spec, 100, nil, nil, false, "asia-southeast1"); c.Status != provider.CheckWarn {
		t.Errorf("an unreadable quota must warn, not pass or fail: %s", c.Status)
	}
	if _, ok := volumeQuotaCheck(false, spec, 100, limits, usage, true, "asia-southeast1"); ok {
		t.Error("compute mode's volumes are node-local; the check must not run there")
	}

	// auto gives boot disks only the SSD the volumes leave.
	if got := withVolumeReservation(true, map[string]float64{"SSD_TOTAL_GB": 10})["SSD_TOTAL_GB"]; got != 10+gkeVolumeSSDGB {
		t.Errorf("managed reservation = %v, want %v", got, 10+gkeVolumeSSDGB)
	}
	in := map[string]float64{"SSD_TOTAL_GB": 10}
	_ = withVolumeReservation(true, in)
	if in["SSD_TOTAL_GB"] != 10 {
		t.Error("the reservation changed the caller's quota map")
	}
	if got := withVolumeReservation(false, map[string]float64{"SSD_TOTAL_GB": 10})["SSD_TOTAL_GB"]; got != 10 {
		t.Errorf("compute mode reserved SSD for node-local volumes: %v", got)
	}
}

// Both halves are wired: the preflight asks, and auto reserves.
func TestTheVolumeQuotaIsCheckedAndReserved(t *testing.T) {
	for f, want := range map[string]string{
		"preflight.go": "p.volumeCheck(ctx, spec)",
		"disk_auto.go": "usage = withVolumeReservation(p.isManagedMode(), usage)",
	} {
		if b, _ := os.ReadFile(f); !strings.Contains(string(b), want) {
			t.Errorf("%s no longer calls %s", f, want)
		}
	}
}
