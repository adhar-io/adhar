package azure

import (
	"strings"
	"testing"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// Every distinct size is checked, not just the first node group's: the control
// plane is sized differently in every shipped config.
func TestEveryVMSizeTheCreateBuildsIsChecked(t *testing.T) {
	reqs := []provider.MachineRequest{
		{Type: "Standard_E4bds_v5", Roles: []string{"control plane"}},
		{Type: "Standard_E8bds_v5", Roles: []string{"node group workers"}},
		{Type: "Standard_D4s_v3", Roles: []string{"node group batch"}},
	}
	cores := map[string]int{"standard_e8bds_v5": 8, "standard_d4s_v3": 4}
	restr := map[string]string{"standard_d4s_v3": "NotAvailableForSubscription Location"}
	checks := azureVMSizeChecks(reqs, "centralindia", cores, restr)
	if len(checks) != 3 {
		t.Fatalf("%+v", checks)
	}
	cp := checks[0]
	if cp.Status != provider.CheckFail || !strings.Contains(cp.Detail, "Standard_E4bds_v5 is not offered in centralindia") ||
		!strings.Contains(cp.Fix, "controlPlaneMachineType") || !strings.Contains(cp.Name, "control plane") {
		t.Errorf("control plane absent from the region must fail: %+v", cp)
	}
	if checks[1].Status != provider.CheckPass || !strings.Contains(checks[1].Detail, "8 vCPU") {
		t.Errorf("an offered, unrestricted size passes (case-insensitively): %+v", checks[1])
	}
	b := checks[2]
	if b.Status != provider.CheckFail || !strings.Contains(b.Detail, "NotAvailableForSubscription") ||
		!strings.Contains(b.Fix, "value=='4'") || !strings.Contains(b.Fix, "workerMachineType") {
		t.Errorf("a restricted size must fail with a same-vCPU query: %+v", b)
	}
	// An unreadable restriction list only skips that half of the check.
	if c := azureVMSizeChecks(reqs[2:], "centralindia", cores, nil)[0]; c.Status != provider.CheckPass {
		t.Errorf("%+v", c)
	}
}

func TestPlannedVMSizesFollowTheCreatePath(t *testing.T) {
	p := &Provider{config: &Config{ControlPlaneVMSize: "Standard_E4bds_v5", WorkerVMSize: "Standard_E8bds_v5"}}
	reqs := p.plannedVMSizes(&types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{{Name: "workers"}, {Name: "models", InstanceType: "Standard_E8bds_v5"}}})
	if len(reqs) != 2 || reqs[0].Type != "Standard_E4bds_v5" || len(reqs[1].Roles) != 2 {
		t.Errorf("compute: %+v", reqs)
	}
	p.config.ClusterMode = provider.ClusterModeManaged
	reqs = p.plannedVMSizes(&types.ClusterSpec{})
	if len(reqs) != 1 || reqs[0].Type != "Standard_E8bds_v5" || reqs[0].Roles[0] != "workers" {
		t.Errorf("AKS builds no control plane VM and a default pool: %+v", reqs)
	}
}
