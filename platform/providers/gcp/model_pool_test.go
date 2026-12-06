package gcp

import (
	"strings"
	"testing"

	"cloud.google.com/go/compute/apiv1/computepb"

	"adhar-io/adhar/globals"
	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

func a2(t *testing.T) provider.ModelMachine {
	t.Helper()
	m, ok := provider.ModelMachineFor("gcp", "a2-ultragpu-1g")
	if !ok {
		t.Fatal("a2-ultragpu-1g is not in the table")
	}
	return m
}

func TestGCPGPUQuotaVerdict(t *testing.T) {
	m := a2(t)
	ok := gcpGPUQuotaInputs{region: "us-central1", zone: "us-central1-a", offered: true, offeredKnown: true,
		regional: map[string]gcpQuota{"NVIDIA_A100_80GB_GPUS": {limit: 4}},
		project:  map[string]gcpQuota{gcpGPUsAllRegions: {limit: 4}}}
	if q := gcpGPUQuotaVerdict(m, 1, ok); q.Status != provider.GPUQuotaAvailable {
		t.Fatalf("room everywhere: %+v", q)
	}
	for name, tc := range map[string]struct {
		mutate func(*gcpGPUQuotaInputs)
		status provider.GPUQuotaStatus
		quota  string
	}{
		"zone does not sell it": {func(in *gcpGPUQuotaInputs) { in.offered = false }, provider.GPUQuotaUnavailable, "NVIDIA_A100_80GB_GPUS"},
		"regional quota 0":      {func(in *gcpGPUQuotaInputs) { in.regional["NVIDIA_A100_80GB_GPUS"] = gcpQuota{limit: 0} }, provider.GPUQuotaUnavailable, "NVIDIA_A100_80GB_GPUS"},
		"regional quota in use": {func(in *gcpGPUQuotaInputs) { in.regional["NVIDIA_A100_80GB_GPUS"] = gcpQuota{limit: 1, usage: 1} }, provider.GPUQuotaUnavailable, "NVIDIA_A100_80GB_GPUS"},
		"no such metric":        {func(in *gcpGPUQuotaInputs) { delete(in.regional, "NVIDIA_A100_80GB_GPUS") }, provider.GPUQuotaUnavailable, "NVIDIA_A100_80GB_GPUS"},
		// The new-project trap: the regional quota has room, the project-wide one is 0.
		"GPUS_ALL_REGIONS 0": {func(in *gcpGPUQuotaInputs) { in.project[gcpGPUsAllRegions] = gcpQuota{limit: 0} }, provider.GPUQuotaUnavailable, gcpGPUsAllRegions},
		"unreadable":         {func(in *gcpGPUQuotaInputs) { in.regional = nil }, provider.GPUQuotaUnknown, "NVIDIA_A100_80GB_GPUS"},
	} {
		in := ok
		in.regional = map[string]gcpQuota{"NVIDIA_A100_80GB_GPUS": {limit: 4}}
		in.project = map[string]gcpQuota{gcpGPUsAllRegions: {limit: 4}}
		tc.mutate(&in)
		q := gcpGPUQuotaVerdict(m, 1, in)
		if q.Status != tc.status || q.Quota != tc.quota {
			t.Errorf("%s: %+v, want %s naming %s", name, q, tc.status, tc.quota)
		}
	}
	// Two nodes need two GPUs.
	in := ok
	in.regional = map[string]gcpQuota{"NVIDIA_A100_80GB_GPUS": {limit: 1}}
	if q := gcpGPUQuotaVerdict(m, 2, in); q.Status != provider.GPUQuotaUnavailable || !strings.Contains(q.Detail, "need 2") {
		t.Errorf("two nodes on a 1-GPU quota: %+v", q)
	}
}

func TestGCPGPUInstancesTerminateOnMaintenance(t *testing.T) {
	for _, mt := range []string{"a2-ultragpu-1g", "a2-ultragpu-8g", "a3-highgpu-8g", "g2-standard-8"} {
		s := gcpGPUScheduling(mt)
		if s == nil || s.GetOnHostMaintenance() != computepb.Scheduling_TERMINATE.String() || !s.GetAutomaticRestart() {
			t.Errorf("%s scheduling = %+v, want TERMINATE + restart", mt, s)
		}
	}
	for _, mt := range []string{"n2-highmem-8", "e2-standard-4"} {
		if gcpGPUScheduling(mt) != nil {
			t.Errorf("%s (no GPU) got GPU scheduling", mt)
		}
	}
	if acc := gkeAccelerator("a2-ultragpu-1g", 1); acc == nil || acc.AcceleratorType != "nvidia-a100-80gb" || acc.AcceleratorCount != 1 ||
		acc.GpuDriverInstallationConfig == nil || acc.GpuDriverInstallationConfig.GpuDriverVersion != "DEFAULT" {
		t.Errorf("GKE accelerator: %+v", acc)
	}
	if gkeAccelerator("n2-highmem-8", 0) != nil {
		t.Error("a CPU GKE pool got an accelerator")
	}
}

func TestTheModelsNodeDiskIsPdBalancedAndCountsAgainstSSDQuota(t *testing.T) {
	gb, dt, ok := gcpModelPoolDisk("adhar-worker-models-0", "a2-ultragpu-1g")
	if !ok || gb != 200 || dt != "pd-balanced" {
		t.Fatalf("GPU models disk = %d %q %v", gb, dt, ok)
	}
	// A CPU models node holds GGUF weights, not a GPU checkpoint: half the SSD.
	if gb, dt, ok := gcpModelPoolDisk("adhar-worker-models-0", "n2-highmem-8"); !ok || gb != 100 || dt != "pd-balanced" {
		t.Fatalf("CPU models disk = %d %q %v", gb, dt, ok)
	}
	if _, _, ok := gcpModelPoolDisk("adhar-worker-workers-0", "e2-highmem-8"); ok {
		t.Error("a general worker got the models disk")
	}
	spec := &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 1}, NodeGroups: []types.NodeGroupSpec{
		{Name: "workers", Replicas: 2},
		{Name: globals.ModelNodeGroupName, Replicas: 1, DiskSizeGB: 200, DiskType: "pd-balanced"},
	}}
	needs := gcpDiskNeeds(spec, 256, 256, "pd-standard", "pd-standard")
	if needs["DISKS_TOTAL_GB"] != 3*256 || needs["SSD_TOTAL_GB"] != 200 {
		t.Errorf("disk needs = %v, want 768 GB standard + 200 GB SSD", needs)
	}
	if got := gcpDiskShape(spec, 256, 256, "pd-standard", "pd-standard", "SSD_TOTAL_GB"); !strings.Contains(got, "200 GB pd-balanced (models)") {
		t.Errorf("SSD shape = %q", got)
	}
}

func TestOnlyE2AndN1CountAgainstRegionalCPUS(t *testing.T) {
	cfg := &Config{}
	spec := &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 1, InstanceType: "e2-standard-4"}, NodeGroups: []types.NodeGroupSpec{
		{Name: "workers", Replicas: 2, InstanceType: "e2-standard-4"},
		{Name: globals.ModelNodeGroupName, Replicas: 1, InstanceType: "a2-ultragpu-1g"},
	}}
	if got := cfg.regionalCPUs(spec); got != 12 {
		t.Errorf("regional CPUS = %d, want 12 (the a2's vCPUs are A2_CPUS)", got)
	}
	if all, _, ok := cfg.plannedCPUs(spec); !ok || all != 24 {
		t.Errorf("CPUS_ALL_REGIONS need = %d (ok=%v), want 24 (every vCPU)", all, ok)
	}
}

// The GCP trap the skip exists for: a new project's CPUS_ALL_REGIONS is 12, and
// 1 + 2 e2-standard-4 already use all 12 — a models node does not fit beside
// them, and `placement: auto` must skip it rather than fail `adhar up`.
func TestGCPClusterQuotaShortWithTheModelsNodeSkipsThePool(t *testing.T) {
	cfg := &Config{DiskSize: 256, DiskType: "pd-standard"}
	base := &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 1, InstanceType: "e2-standard-4"},
		NodeGroups: []types.NodeGroupSpec{{Name: "workers", Replicas: 2, InstanceType: "e2-standard-4"}}}
	limits := map[string]float64{"CPUS_ALL_REGIONS": 12, "CPUS": 24, "N2_CPUS": 24, "SSD_TOTAL_GB": 250, "DISKS_TOTAL_GB": 4096}
	usage := map[string]float64{}
	if got := cfg.quotaProblems(base, limits, usage); len(got) != 0 {
		t.Fatalf("the general cluster alone should fit: %v", got)
	}
	withModels := *base
	withModels.NodeGroups = append(append([]types.NodeGroupSpec(nil), base.NodeGroups...),
		types.NodeGroupSpec{Name: globals.ModelNodeGroupName, Replicas: 1, InstanceType: "n2-highmem-8", DiskSizeGB: 200, DiskType: "pd-balanced"})
	q := clusterQuotaFromProblems(cfg.quotaProblems(&withModels, limits, usage))
	if q.Status != provider.GPUQuotaUnavailable || q.Quota != "CPUS_ALL_REGIONS" || !strings.Contains(q.Detail, "need 20 vCPU") ||
		!strings.Contains(q.Detail, "12 available") || strings.Contains(q.Detail, " — ") {
		t.Errorf("CPUS_ALL_REGIONS answer: %+v", q)
	}
	// The SSD trap and N2_CPUS are in the same sum.
	limits = map[string]float64{"CPUS_ALL_REGIONS": 100, "SSD_TOTAL_GB": 100, "N2_CPUS": 4}
	got := strings.Join(cfg.quotaProblems(&withModels, limits, usage), "\n")
	for _, want := range []string{"SSD_TOTAL_GB: need 200 GB", "N2_CPUS: need 8 vCPU"} {
		if !strings.Contains(got, want) {
			t.Errorf("problems lack %q:\n%s", want, got)
		}
	}
	if q := clusterQuotaFromProblems(nil); q.Status != provider.GPUQuotaAvailable {
		t.Errorf("no problems: %+v", q)
	}
}
