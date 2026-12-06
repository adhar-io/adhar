package provider

import (
	"context"
	"strings"
	"testing"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/models"
)

// The models node's disk follows the node (2026-12-06). One 200 GB size for
// every placement spent 100 GB of GCP's SSD_TOTAL_GB on a CPU node that holds
// ~37 GB of GGUF weights, and on a 500 GB quota that alone pushed every other
// boot disk off SSD: "pd-balanced workers need 1400 GB (starting workers 1200
// GB + models pool 200 GB), so the boot disks stay pd-standard".
func TestTheModelsDiskIsSizedByPlacement(t *testing.T) {
	for prov, want := range map[string][2]int32{"gcp": {100, 200}, "aws": {100, 200}, "azure": {128, 256}} {
		cpu := PlanModelPool(context.Background(), req(prov, config.AIPlacementCPU, defaultCatalogNeeds()...), nil)
		gpuProbe := &fakeProbe{answers: map[string]GPUQuotaStatus{}}
		cloud, _ := modelCloudFor(prov)
		for _, g := range cloud.GPUs {
			gpuProbe.answers[g.Type] = GPUQuotaAvailable
		}
		gpu := PlanModelPool(context.Background(), req(prov, config.AIPlacementGPU, defaultCatalogNeeds()...), gpuProbe)
		if !cpu.Build || cpu.GPU || cpu.DiskGB != want[0] {
			t.Errorf("%s CPU models node: %d GB (%s), want %d", prov, cpu.DiskGB, cpu.Summary, want[0])
		}
		if !gpu.Build || !gpu.GPU || gpu.DiskGB != want[1] {
			t.Errorf("%s GPU models node: %d GB (%s), want %d", prov, gpu.DiskGB, gpu.Summary, want[1])
		}
		// The plan budgets exactly the disk the create path builds for that
		// machine (GCP's SSD_TOTAL_GB arithmetic counts the plan's).
		for _, p := range []ModelPoolPlan{cpu, gpu} {
			if gb, dt, _ := ModelPoolDisk(prov, globals.ModelNodeGroupName, p.Machine.Type); gb != p.DiskGB || dt != p.DiskType {
				t.Errorf("%s %s: plan says %d GB %s, the create path builds %d GB %s", prov, p.Machine.Type, p.DiskGB, p.DiskType, gb, dt)
			}
		}
	}
}

// Each size holds the catalog it serves, by the rule CatalogDiskGB applies to
// the catalog's own weight-derived floors: the default catalog on every cloud,
// CPU and GPU, with no warning.
func TestModelsDiskHoldsTheCatalogItServes(t *testing.T) {
	needs := defaultCatalogNeeds()
	cpuNeed, gpuNeed := CatalogDiskGB(needs, false), CatalogDiskGB(needs, true)
	// qwen4 + fast + embedding: 40 + 6 + 3 GiB of GGUF floors on a CPU node,
	// 80 + 6 + 3 GiB on a GPU node (qwen4 by vLLM).
	if cpuNeed != 100 || gpuNeed != 170 {
		t.Errorf("the default catalog needs %d GB on a CPU node and %d GB on a GPU node; the sizes below were chosen for 100 / 170", cpuNeed, gpuNeed)
	}
	for prov, cloud := range modelClouds {
		if cloud.CPUDiskGB == 0 && cloud.GPUDiskGB == 0 {
			continue // the machine's own disk (DigitalOcean, Civo)
		}
		if int(cloud.CPUDiskGB) < cpuNeed || int(cloud.GPUDiskGB) < gpuNeed {
			t.Errorf("%s: models disks %d / %d GB do not hold the default catalog (%d / %d GB)", prov, cloud.CPUDiskGB, cloud.GPUDiskGB, cpuNeed, gpuNeed)
		}
		if cloud.CPUDiskGB >= cloud.GPUDiskGB {
			t.Errorf("%s: a CPU models node's disk (%d GB) is not smaller than a GPU node's (%d GB)", prov, cloud.CPUDiskGB, cloud.GPUDiskGB)
		}
	}
	if p := PlanModelPool(context.Background(), req("gcp", config.AIPlacementCPU, needs...), nil); p.Check.Status != CheckPass {
		t.Errorf("the default catalog on the GCP CPU node is not a clean pass: %s", p.Check.Detail)
	}
}

// A catalog bigger than the node's disk is said at plan time — not found an
// hour later as an evicted model pod — and names the way out.
func TestACatalogBiggerThanTheModelsDiskIsSaid(t *testing.T) {
	// One model that fits the node's memory (55 of 57.6 GiB) but not its disk.
	big := models.Spec{Name: "huge", Engine: models.EngineLlamaCpp, MinMemory: "55Gi", CacheSize: "300Gi",
		Resources: &models.Resources{Requests: &models.ResourceList{CPU: "1", Memory: "55Gi"}}}
	needs := ModelNeedsFrom([]models.Spec{big})
	p := PlanModelPool(context.Background(), req("gcp", config.AIPlacementCPU, needs...), nil)
	if !p.Build || p.Check.Status != CheckWarn {
		t.Fatalf("a catalog needing %d GB of a 100 GB disk planned as %s: %s", CatalogDiskGB(needs, false), p.Check.Status, p.Check.Detail)
	}
	for _, want := range []string{"of the node's 100 GB disk", "cacheStorageClass: " + globals.BlockStorageClass} {
		if !strings.Contains(p.Check.Detail, want) {
			t.Errorf("the warning lacks %q: %s", want, p.Check.Detail)
		}
	}
}

// A machine the table does not list is placed by its family's name, so an
// operator's gpuMachineType gets the GPU disk on every path.
func TestModelMachinesAreRecognisedAsGPUByFamily(t *testing.T) {
	for _, c := range []struct {
		prov, machine string
		gpu           bool
	}{
		{"gcp", "a2-ultragpu-1g", true}, {"gcp", "g2-standard-48", true}, {"gcp", "n2-highmem-8", false}, {"gcp", "e2-highmem-8", false},
		{"aws", "g6.12xlarge", true}, {"aws", "p5.4xlarge", true}, {"aws", "r6i.2xlarge", false},
		{"azure", "Standard_NC24ads_A100_v4", true}, {"azure", "Standard_NV36ads_A10_v5", true}, {"azure", "Standard_E8bds_v5", false},
		{"digitalocean", "gpu-h100x1-80gb", true}, {"digitalocean", "m-8vcpu-64gb", false},
		{"gcp", "", false},
	} {
		if got := ModelMachineIsGPU(c.prov, c.machine); got != c.gpu {
			t.Errorf("ModelMachineIsGPU(%s, %q) = %v, want %v", c.prov, c.machine, got, c.gpu)
		}
	}
}
