package provider

import (
	"context"
	"strings"
	"testing"

	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/models"
)

// The models pool must hold the WHOLE catalog at once, by what each serving
// container requests — CPU as well as memory. On the first live bring-up (GCP,
// 2026-12-05) every model fitted the n2-highmem-8 on its own, the catalog
// together asked 6 + 2 + 1 CPU of the node's 7.5 allocatable, and qwen4 — the
// default model — sat Pending for 13 hours while the planner had said "fits".

func defaultCatalogNeeds() []ModelNeed { return ModelNeedsFrom(models.Builtin()) }

// The default catalog fits ONE CPU models node on every cloud whose CPU type
// has the memory for qwen4 (Civo's compute g3.2xlarge has 32 GiB and is
// refused on memory, as before).
func TestTheDefaultCatalogFitsEveryCloudsCPUModelsNode(t *testing.T) {
	for _, prov := range []string{"gcp", "aws", "azure", "digitalocean", "civo"} {
		cloud, ok := modelCloudFor(prov)
		if !ok {
			t.Fatalf("no model cloud for %s", prov)
		}
		for _, m := range []ModelMachine{cloud.CPU, cloud.ManagedCPU} {
			if m.Type == "" || m.MemoryGiB < 64 {
				continue
			}
			if mis := cpuMisfits(m, 1, defaultCatalogNeeds()); len(mis) > 0 {
				t.Errorf("%s %s does not hold the default catalog: %v", prov, m.Type, mis)
			}
		}
	}
}

// The catalog that left qwen4 Pending must be refused, naming the model that
// does not pack (first-fit by memory places qwen4 first, so it is fast) and
// the totals, and must fit once the pool has a second node.
func TestTheCatalogMustPackOntoThePoolNotFitModelByModel(t *testing.T) {
	old := models.Builtin()
	for i, cpu := range []string{"6", "2", "1"} {
		r := *old[i].Resources
		req := *r.Requests
		req.CPU = cpu
		r.Requests = &req
		old[i].Resources = &r
	}
	needs := ModelNeedsFrom(old)
	r := req("gcp", "cpu", needs...)
	p := PlanModelPool(context.Background(), r, nil)
	if p.Check.Status != CheckFail {
		t.Fatalf("a catalog asking 9 CPU of an n2-highmem-8 must fail the preflight; got %s: %s", p.Check.Status, p.Summary)
	}
	for _, want := range []string{"fast (requests 2 CPU", "requests 9 CPU / 49 GiB in all", "offer 7 CPU"} {
		if !strings.Contains(p.Check.Detail, want) {
			t.Errorf("the refusal must name %q: %s", want, p.Check.Detail)
		}
	}
	// auto with no GPU quota: the CPU node is not an option, so the pool is
	// skipped rather than built for a model that never schedules.
	a := PlanModelPool(context.Background(), req("gcp", config.AIPlacementAuto, needs...), &fakeProbe{})
	if a.Build && !a.GPU {
		t.Errorf("auto built the CPU node for a catalog it cannot hold: %s", a.Summary)
	}
	// Two nodes hold it.
	r.Nodes = 2
	if p := PlanModelPool(context.Background(), r, nil); !p.Build || p.Check.Status == CheckFail {
		t.Errorf("two n2-highmem-8 hold 6 + 2 + 1 CPU: %s", p.Check.Detail)
	}
	// Memory is summed too: three 25 GiB models do not share one 64 GiB node.
	m := func(n string) ModelNeed {
		return ModelNeed{Name: n, MinMemoryGiB: 25, OnCPUNode: models.HostRequest{CPUMilli: 500, MemoryBytes: 25 << 30}}
	}
	if mis := cpuMisfits(ModelMachine{Type: "x", VCPU: 8, MemoryGiB: 64}, 1, []ModelNeed{m("a"), m("b"), m("c")}); len(mis) == 0 {
		t.Error("75 GiB of requests passed a 64 GiB node")
	}
}

// A GPU node runs the catalog's llama.cpp models on its CPUs beside vLLM: its
// host must hold every model's requests too.
func TestAGPUNodeMustHoldTheCatalogsHostRequests(t *testing.T) {
	needs := defaultCatalogNeeds()
	cloud, _ := modelCloudFor("gcp")
	g := cloud.GPUs[0]
	if mis := packMisfits(g, 1, needs, func(m ModelNeed) models.HostRequest { return m.OnGPUNode }); len(mis) > 0 {
		t.Errorf("%s does not hold the default catalog's host requests: %v", g.Type, mis)
	}
	tiny := ModelMachine{Type: "tiny-gpu", VCPU: 2, MemoryGiB: 16, GPUs: 1, GPUMemoryGiB: 80}
	if mis := packMisfits(tiny, 1, needs, func(m ModelNeed) models.HostRequest { return m.OnGPUNode }); len(mis) == 0 {
		t.Error("a 2-vCPU / 16 GiB GPU host passed a catalog requesting 4.5 CPU / 49 GiB")
	}
}

// The plan, not only the helper: a GPU type whose host cannot hold the
// catalog's requests is passed over for the next one that can.
func TestTheGPUPlanSkipsATypeWhoseHostCannotHoldTheCatalog(t *testing.T) {
	hungry := ModelNeed{Name: "hungry", MinMemoryGiB: 40, MinGPUMemoryGiB: 60,
		OnGPUNode: models.HostRequest{CPUMilli: 16000, MemoryBytes: 64 << 30}}
	probe := &fakeProbe{answers: map[string]GPUQuotaStatus{"a2-ultragpu-1g": GPUQuotaAvailable, "a2-ultragpu-2g": GPUQuotaAvailable}}
	p := PlanModelPool(context.Background(), req("gcp", config.AIPlacementGPU, hungry), probe)
	if !p.Build || p.Machine.Type != "a2-ultragpu-2g" {
		t.Errorf("a model requesting 16 CPU must skip the 12-vCPU a2-ultragpu-1g for a2-ultragpu-2g; got %q: %s", p.Machine.Type, p.Summary)
	}
}
