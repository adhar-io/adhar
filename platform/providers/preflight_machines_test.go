package provider

import (
	"strings"
	"testing"

	"adhar-io/adhar/platform/types"
)

func TestPlannedMachinesListsEveryDistinctTypeWithItsRoles(t *testing.T) {
	worker := func(g string) string {
		if g != "" {
			return g
		}
		return "w-default"
	}
	spec := &types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{
		{Name: "workers"}, {Name: "batch", InstanceType: "cp-type"}, {Name: "models", InstanceType: "big"},
	}}
	got := PlannedMachines(spec, false, "cp-type", worker, true)
	if len(got) != 3 {
		t.Fatalf("%+v", got)
	}
	if got[0].Type != "cp-type" || len(got[0].Roles) != 2 || got[0].Roles[0] != "control plane" || got[0].Roles[1] != "node group batch" {
		t.Errorf("a type shared by two roles is ONE request naming both: %+v", got[0])
	}
	if got[1].Type != "w-default" || got[1].Roles[0] != "node group workers" || got[2].Type != "big" {
		t.Errorf("%+v", got[1:])
	}
	// Managed: no control plane machine.
	if m := PlannedMachines(spec, true, "cp-type", worker, true); len(m) != 3 || m[1].Type != "cp-type" || len(m[1].Roles) != 1 || m[1].Roles[0] != "node group batch" {
		t.Errorf("managed: %+v", m)
	}
	// No node groups: the default pool only when the create builds one.
	if m := PlannedMachines(&types.ClusterSpec{}, false, "cp", worker, true); len(m) != 2 || m[1].Type != "w-default" || m[1].Roles[0] != "workers" {
		t.Errorf("default pool: %+v", m)
	}
	if m := PlannedMachines(nil, false, "cp", worker, false); len(m) != 1 {
		t.Errorf("no default pool: %+v", m)
	}
	// An unresolvable type is skipped, not checked as "".
	if m := PlannedMachines(&types.ClusterSpec{}, false, "", func(string) string { return "" }, true); len(m) != 0 {
		t.Errorf("%+v", m)
	}
}

func TestMachineConfigKeyAndCheckName(t *testing.T) {
	for roles, want := range map[string]string{
		"control plane":                  "controlPlaneMachineType",
		"node group workers":             "workerMachineType",
		"control plane|node group batch": "controlPlaneMachineType / workerMachineType",
	} {
		rs := strings.Split(roles, "|")
		if got := MachineConfigKey(rs); got != want {
			t.Errorf("MachineConfigKey(%v) = %q, want %q", rs, got, want)
		}
	}
	if got := MachineCheckName("droplet size", MachineRequest{Type: "x", Roles: []string{"control plane", "node group w"}}); got != "droplet size x (control plane, node group w)" {
		t.Errorf("%q", got)
	}
}
