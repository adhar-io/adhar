package digitalocean

import (
	"strings"
	"testing"

	"github.com/digitalocean/godo"

	"adhar-io/adhar/globals"
	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

func TestDOGPUQuotaVerdict(t *testing.T) {
	m, _ := provider.ModelMachineFor("digitalocean", "gpu-h100x1-80gb")
	sizes := map[string]godo.Size{"gpu-h100x1-80gb": {Slug: "gpu-h100x1-80gb", Available: true, Regions: []string{"nyc2", "tor1", "ams3"}}}
	if q := doGPUQuotaVerdict(m, "tor1", sizes); q.Status != provider.GPUQuotaAvailable {
		t.Fatalf("tor1: %+v", q)
	}
	// A cluster in nyc1 cannot have a GPU droplet in its VPC.
	if q := doGPUQuotaVerdict(m, "nyc1", sizes); q.Status != provider.GPUQuotaUnavailable || !strings.Contains(q.Detail, "nyc2") {
		t.Errorf("nyc1: %+v", q)
	}
	if q := doGPUQuotaVerdict(m, "tor1", map[string]godo.Size{}); q.Status != provider.GPUQuotaUnavailable {
		t.Errorf("not offered to the account: %+v", q)
	}
	off := map[string]godo.Size{"gpu-h100x1-80gb": {Slug: "gpu-h100x1-80gb", Available: false, Regions: []string{"tor1"}}}
	if q := doGPUQuotaVerdict(m, "tor1", off); q.Status != provider.GPUQuotaUnavailable {
		t.Errorf("unavailable size: %+v", q)
	}
	if q := doGPUQuotaVerdict(m, "tor1", nil); q.Status != provider.GPUQuotaUnknown {
		t.Errorf("unread: %+v", q)
	}
}

// A models droplet is not a general worker: counted as one, "scale workers to
// N" stopped one short, and "scale models to 1" retired general workers.
func TestModelsDropletsAreTheirOwnGroup(t *testing.T) {
	workers := []godo.Droplet{{Name: "adhar-dev-workers-0"}, {Name: "adhar-dev-workers-1"},
		{Name: "adhar-dev-models-0"}, {Name: "adhar-dev-batch-0"}}
	names := func(ds []godo.Droplet) string {
		var out []string
		for _, d := range ds {
			out = append(out, d.Name)
		}
		return strings.Join(out, ",")
	}
	if got := names(nodeGroupDroplets(workers, "workers")); got != "adhar-dev-workers-0,adhar-dev-workers-1" {
		t.Errorf("workers = %s", got)
	}
	if got := names(nodeGroupDroplets(workers, globals.ModelNodeGroupName)); got != "adhar-dev-models-0" {
		t.Errorf("models = %s", got)
	}
	if got := names(nodeGroupDroplets(workers, globals.BatchNodeGroupName)); got != "adhar-dev-batch-0" {
		t.Errorf("batch = %s", got)
	}
	c := &Config{ModelSize: "gpu-h100x1-80gb", WorkerSize: "s-8vcpu-16gb"}
	if got := c.scaleWorkerSize(globals.ModelNodeGroupName, ""); got != "gpu-h100x1-80gb" {
		t.Errorf("an empty models pool scales at %s", got)
	}
	if got := c.scaleWorkerSize("workers", ""); got != "s-8vcpu-16gb" {
		t.Errorf("workers scale at %s", got)
	}
}

func TestDODropletLimitShortWithTheModelsNode(t *testing.T) {
	spec := &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 1}, NodeGroups: []types.NodeGroupSpec{
		{Name: "workers", Replicas: 2}, {Name: globals.ModelNodeGroupName, Replicas: 1}}}
	if n := specDroplets(spec, false); n != 4 {
		t.Fatalf("compute droplets = %d, want 4", n)
	}
	if n := specDroplets(spec, true); n != 3 {
		t.Errorf("managed droplets = %d, want 3 (no control-plane droplet)", n)
	}
	q := doDropletQuota(10, 7, specDroplets(spec, false), true)
	if q.Status != provider.GPUQuotaUnavailable || !strings.Contains(q.Detail, "need 4 droplets, 3 of 10 available") {
		t.Errorf("short: %+v", q)
	}
	if q := doDropletQuota(10, 0, 4, true); q.Status != provider.GPUQuotaAvailable {
		t.Errorf("room: %+v", q)
	}
	if q := doDropletQuota(0, 0, 4, false); q.Status != provider.GPUQuotaUnknown {
		t.Errorf("unread: %+v", q)
	}
}
