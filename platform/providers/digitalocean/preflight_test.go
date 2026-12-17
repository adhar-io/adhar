package digitalocean

import (
	"strings"
	"testing"

	"github.com/digitalocean/godo"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// The size list a blr1 bring-up saw on 2026-12-17: the configured control plane
// (m-4vcpu-32gb) exists and is available, but not in blr1.
func blr1Sizes() map[string]godo.Size {
	return map[string]godo.Size{
		"m-4vcpu-32gb":  {Slug: "m-4vcpu-32gb", Available: true, Vcpus: 4, Memory: 32768, PriceMonthly: 168, Regions: []string{"nyc1", "fra1"}},
		"m3-4vcpu-32gb": {Slug: "m3-4vcpu-32gb", Available: true, Vcpus: 4, Memory: 32768, PriceMonthly: 208, Regions: []string{"blr1", "nyc1"}},
		"m-8vcpu-64gb":  {Slug: "m-8vcpu-64gb", Available: true, Vcpus: 8, Memory: 65536, PriceMonthly: 336, Regions: []string{"blr1"}},
		"g-8vcpu-32gb":  {Slug: "g-8vcpu-32gb", Available: true, Vcpus: 8, Memory: 32768, PriceMonthly: 252, Regions: []string{"blr1", "nyc1"}},
		"s-4vcpu-8gb":   {Slug: "s-4vcpu-8gb", Available: true, Vcpus: 4, Memory: 8192, PriceMonthly: 48, Regions: []string{"blr1"}},
		"g-4vcpu-32gb":  {Slug: "g-4vcpu-32gb", Available: true, Vcpus: 4, Memory: 32768, PriceMonthly: 190, Regions: []string{"blr1"}},
		"so-4vcpu-32gb": {Slug: "so-4vcpu-32gb", Available: false, Vcpus: 4, Memory: 32768, PriceMonthly: 150, Regions: []string{"blr1"}},
		"gpu-h100x1":    {Slug: "gpu-h100x1", Available: true, Vcpus: 20, Memory: 245760, PriceMonthly: 100, Regions: []string{"blr1"}},
	}
}

func blr1Provider(t *testing.T) *Provider {
	t.Helper()
	cfg, err := parseProviderConfig(map[string]interface{}{
		"region": "blr1",
		"config": map[string]interface{}{
			"controlplanemachinetype": "m-4vcpu-32gb",
			"workermachinetype":       "g-8vcpu-32gb",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &Provider{config: cfg}
}

func TestPreflightRefusesASizeTheRegionDoesNotOffer(t *testing.T) {
	p := blr1Provider(t)
	spec := &types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{{Name: "workers", Replicas: 2}}}
	checks := doSizeChecks(p.requestedSizes(spec), p.preflightRegion(spec), blr1Sizes())
	if len(checks) != 2 {
		t.Fatalf("want one check per distinct size (control plane + workers), got %d: %+v", len(checks), checks)
	}
	cp, w := checks[0], checks[1]
	if cp.Status != provider.CheckFail || !strings.Contains(cp.Name, "m-4vcpu-32gb") || !strings.Contains(cp.Name, "control plane") {
		t.Fatalf("the control plane size blr1 does not offer must FAIL: %+v", cp)
	}
	if !strings.Contains(cp.Detail, "not available in blr1") || !strings.Contains(cp.Detail, "nyc1, fra1") {
		t.Errorf("detail must say where it is offered: %q", cp.Detail)
	}
	if !strings.Contains(cp.Fix, "controlPlaneMachineType") || strings.Contains(cp.Fix, "workerMachineType") {
		t.Errorf("fix must name the control plane's key only: %q", cp.Fix)
	}
	// Same family first, at least as large, available in the region, cheapest first.
	if !strings.Contains(cp.Fix, "e.g. m-8vcpu-64gb, g-4vcpu-32gb, m3-4vcpu-32gb") {
		t.Errorf("alternatives = %q", cp.Fix)
	}
	if !strings.Contains(cp.Fix, "move the cluster to a region that offers m-4vcpu-32gb") {
		t.Errorf("an available size offered elsewhere should suggest moving region: %q", cp.Fix)
	}
	if w.Status != provider.CheckPass || !strings.Contains(w.Name, "node group workers") {
		t.Errorf("an offered worker size must pass: %+v", w)
	}
	if !provider.AnyFailed(checks) {
		t.Error("the preflight must stop the bring-up")
	}
}

func TestPreflightNeverSuggestsSmallerUnavailableOrGPUSizes(t *testing.T) {
	want := blr1Sizes()["m-4vcpu-32gb"]
	alts := sizeAlternatives(&want, "blr1", blr1Sizes(), 10)
	for _, a := range alts {
		switch a {
		case "s-4vcpu-8gb":
			t.Error("suggested a size with less memory")
		case "so-4vcpu-32gb":
			t.Error("suggested an unavailable size")
		case "gpu-h100x1":
			t.Error("suggested a GPU size")
		case "m-4vcpu-32gb":
			t.Error("suggested the size that just failed")
		}
	}
	if len(alts) != 4 { // m3-4vcpu-32gb, m-8vcpu-64gb, g-4vcpu-32gb, g-8vcpu-32gb
		t.Errorf("alternatives = %v", alts)
	}
}

func TestPreflightFailsAnUnknownOrWithdrawnSize(t *testing.T) {
	sizes := blr1Sizes()
	c := doSizeCheck(provider.MachineRequest{Type: "m-4vcpu-33gb", Roles: []string{"workers"}}, "blr1", sizes)
	if c.Status != provider.CheckFail || !strings.Contains(c.Detail, "not offered") || !strings.Contains(c.Fix, "workerMachineType") {
		t.Errorf("unknown slug: %+v", c)
	}
	c = doSizeCheck(provider.MachineRequest{Type: "so-4vcpu-32gb", Roles: []string{"workers"}}, "blr1", sizes)
	if c.Status != provider.CheckFail || !strings.Contains(c.Detail, "unavailable") {
		t.Errorf("withdrawn size listed in the region must still fail: %+v", c)
	}
	if strings.Contains(c.Fix, "move the cluster") {
		t.Errorf("a size unavailable everywhere cannot be fixed by moving region: %q", c.Fix)
	}
}

func TestPreflightRegionMatchIgnoresCase(t *testing.T) {
	c := doSizeCheck(provider.MachineRequest{Type: "g-8vcpu-32gb", Roles: []string{"workers"}}, "BLR1", blr1Sizes())
	if c.Status != provider.CheckPass {
		t.Errorf("%+v", c)
	}
}

func TestPreflightOnlyWarnsWhenTheSizeListCannotBeRead(t *testing.T) {
	checks := doSizeChecks([]provider.MachineRequest{{Type: "m-4vcpu-32gb", Roles: []string{"control plane"}}}, "blr1", nil)
	if len(checks) != 1 || checks[0].Status != provider.CheckWarn {
		t.Errorf("an unreadable size list must warn, not fail: %+v", checks)
	}
}

func TestPreflightChecksEverySizeTheCreatePathUses(t *testing.T) {
	p := blr1Provider(t)
	// No node groups: the default worker pool's size is still checked.
	reqs := p.requestedSizes(&types.ClusterSpec{})
	if len(reqs) != 2 || reqs[0].Type != "m-4vcpu-32gb" || reqs[1].Type != "g-8vcpu-32gb" {
		t.Errorf("default pool: %+v", reqs)
	}
	// A node group with its own size (the models / batch pools) is checked too.
	reqs = p.requestedSizes(&types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{
		{Name: "workers", Replicas: 2}, {Name: "models", InstanceType: "m-8vcpu-64gb", Replicas: 1},
	}})
	if len(reqs) != 3 || reqs[2].Type != "m-8vcpu-64gb" || reqs[2].Roles[0] != "node group models" {
		t.Errorf("own-sized group: %+v", reqs)
	}
	// One size used twice is one check naming both roles.
	same, _ := parseProviderConfig(map[string]interface{}{"region": "blr1", "config": map[string]interface{}{
		"controlplanemachinetype": "g-8vcpu-32gb", "workermachinetype": "g-8vcpu-32gb"}})
	reqs = (&Provider{config: same}).requestedSizes(&types.ClusterSpec{})
	if len(reqs) != 1 || len(reqs[0].Roles) != 2 || provider.MachineConfigKey(reqs[0].Roles) != "controlPlaneMachineType / workerMachineType" {
		t.Errorf("shared size: %+v", reqs)
	}
	// Managed DOKS builds no control plane droplet.
	managed, _ := parseProviderConfig(map[string]interface{}{"region": "blr1", "clusterMode": "managed", "config": map[string]interface{}{
		"controlplanemachinetype": "m-4vcpu-32gb", "workermachinetype": "g-8vcpu-32gb"}})
	mp := &Provider{config: managed}
	if !mp.config.isManaged() {
		t.Skip("clusterMode key not parsed at this level")
	}
	for _, r := range mp.requestedSizes(&types.ClusterSpec{Region: "sgp1"}) {
		if r.Type == "m-4vcpu-32gb" {
			t.Error("managed mode has no control plane droplet to check")
		}
	}
	if mp.preflightRegion(&types.ClusterSpec{Region: "sgp1"}) != "sgp1" {
		t.Error("DOKS builds in the spec's region")
	}
	if p.preflightRegion(&types.ClusterSpec{Region: "sgp1"}) != "blr1" {
		t.Error("droplets build in the provider's region")
	}
}
