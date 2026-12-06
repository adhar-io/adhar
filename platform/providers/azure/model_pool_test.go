package azure

import (
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute"

	"adhar-io/adhar/globals"
	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

func usage(name string, current int32, limit int64) *armcompute.Usage {
	return &armcompute.Usage{Name: &armcompute.UsageName{Value: &name}, CurrentValue: &current, Limit: &limit}
}

func TestAzureGPUQuotaVerdict(t *testing.T) {
	m, _ := provider.ModelMachineFor("azure", "Standard_NC24ads_A100_v4")
	in := azureGPUQuotaInputs{location: "eastus", offered: true, offeredKnown: true, usages: []*armcompute.Usage{
		usage("cores", 10, 100), usage("standardNCADSA100v4Family", 0, 24)}}
	if q := azureGPUQuotaVerdict(m, 1, in); q.Status != provider.GPUQuotaAvailable {
		t.Fatalf("24 of 24 family vCPU free: %+v", q)
	}
	// The family is 0 on a new subscription.
	in.usages = []*armcompute.Usage{usage("cores", 10, 100), usage("standardNCADSA100v4Family", 0, 0)}
	if q := azureGPUQuotaVerdict(m, 1, in); q.Status != provider.GPUQuotaUnavailable || q.Quota != "StandardNCADSA100v4Family" {
		t.Errorf("family 0: %+v", q)
	}
	// Room in the family, none in Total Regional vCPUs.
	in.usages = []*armcompute.Usage{usage("cores", 90, 100), usage("standardNCADSA100v4Family", 0, 48)}
	if q := azureGPUQuotaVerdict(m, 1, in); q.Status != provider.GPUQuotaUnavailable || q.Quota != "Total Regional vCPUs" {
		t.Errorf("regional exhausted: %+v", q)
	}
	// No family row: the size is not sold to this subscription there.
	in.usages = []*armcompute.Usage{usage("cores", 0, 100)}
	if q := azureGPUQuotaVerdict(m, 1, in); q.Status != provider.GPUQuotaUnavailable {
		t.Errorf("no family row: %+v", q)
	}
	in.offered = false
	if q := azureGPUQuotaVerdict(m, 1, in); q.Status != provider.GPUQuotaUnavailable || !strings.Contains(q.Detail, "not offered") {
		t.Errorf("not offered: %+v", q)
	}
	if q := azureGPUQuotaVerdict(m, 1, azureGPUQuotaInputs{location: "eastus"}); q.Status != provider.GPUQuotaUnknown {
		t.Errorf("unread: %+v", q)
	}
}

func TestTheModelsVMGetsAPremiumSSD(t *testing.T) {
	if gb, dt := azureModelPoolDisk("adhar-worker-models-0", "Standard_NC24ads_A100_v4", 128, "Standard_LRS"); gb != 256 || dt != "Premium_LRS" {
		t.Errorf("GPU models VM disk = %d %s, want 256 (P15) Premium_LRS", gb, dt)
	}
	if gb, dt := azureModelPoolDisk("adhar-worker-models-0", "Standard_E8bds_v5", 64, "Standard_LRS"); gb != 128 || dt != "Premium_LRS" {
		t.Errorf("CPU models VM disk = %d %s, want 128 (P10) Premium_LRS", gb, dt)
	}
	if gb, dt := azureModelPoolDisk("adhar-worker-models-0", "Standard_NC24ads_A100_v4", 512, "StandardSSD_LRS"); gb != 512 || dt != "StandardSSD_LRS" {
		t.Errorf("a larger SSD disk was changed: %d %s", gb, dt)
	}
	if gb, dt := azureModelPoolDisk("adhar-worker-workers-0", "Standard_E8bds_v5", 256, "Standard_LRS"); gb != 256 || dt != "Standard_LRS" {
		t.Errorf("a general worker's disk changed: %d %s", gb, dt)
	}
}

func TestGPUVMsAreNotChargedToTheWorkerFamily(t *testing.T) {
	p := &Provider{config: &Config{}}
	spec := &types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{
		{Name: "workers", Replicas: 2, InstanceType: "Standard_E4bds_v5"},
		{Name: globals.ModelNodeGroupName, Replicas: 1, InstanceType: "Standard_NC24ads_A100_v4"},
	}}
	if got := p.otherFamilyVCPUs(nil, spec); got != 24 {
		t.Errorf("other-family vCPU = %d, want 24", got)
	}
	spec.NodeGroups[1].InstanceType = "Standard_E8bds_v5"
	if got := p.otherFamilyVCPUs(nil, spec); got != 0 {
		t.Errorf("a CPU models VM is the worker family, got %d", got)
	}
	// checkQuota's family check reads only the family's row.
	rows := []*armcompute.Usage{usage("cores", 0, 100), usage("standardEBDSv5Family", 0, 10)}
	if got := usagesNamed(rows, "standardEBDSv5Family"); len(got) != 1 || *got[0].Name.Value != "standardEBDSv5Family" {
		t.Errorf("usagesNamed: %v", got)
	}
}
