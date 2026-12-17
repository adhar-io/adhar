package gcp

import (
	"errors"
	"strings"
	"testing"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// GCP had no machine-type check: a type the configured zone does not sell
// failed at the first instances.insert with the network already built.
func TestMachineTypesAreCheckedInTheConfiguredZone(t *testing.T) {
	reqs := []provider.MachineRequest{
		{Type: "n2-standard-4", Roles: []string{"control plane"}},
		{Type: "c3-standard-8", Roles: []string{"node group workers"}},
		{Type: "n4-highmem-8", Roles: []string{"node group batch"}},
	}
	checks := gcpMachineTypeChecks(reqs, "asia-south1-c", map[string]bool{"n2-standard-4": true, "c3-standard-8": false})
	if len(checks) != 3 {
		t.Fatalf("%+v", checks)
	}
	if checks[0].Status != provider.CheckPass {
		t.Errorf("%+v", checks[0])
	}
	w := checks[1]
	if w.Status != provider.CheckFail || !strings.Contains(w.Detail, "c3-standard-8 is not offered in zone asia-south1-c") ||
		!strings.Contains(w.Fix, "workerMachineType") || !strings.Contains(w.Fix, "--zones asia-south1-c") {
		t.Errorf("a type the zone lacks must fail with the key to change: %+v", w)
	}
	if checks[2].Status != provider.CheckWarn {
		t.Errorf("an unreadable answer must warn, never fail: %+v", checks[2])
	}
	if provider.AnyFailed(checks[2:]) || !provider.AnyFailed(checks) {
		t.Error("only the type the zone said no to blocks the create")
	}
}

func TestGCPNotFoundIsAnAnswerNotAFailure(t *testing.T) {
	for _, e := range []string{"googleapi: Error 404: The resource ... was not found", "rpc error: code = NotFound", "unexpected HTTP status 404"} {
		if !gcpNotFound(errors.New(e)) {
			t.Errorf("%q is a 404", e)
		}
	}
	if gcpNotFound(errors.New("googleapi: Error 403: Required 'compute.machineTypes.get' permission")) || gcpNotFound(nil) {
		t.Error("a 403 or no error is not a 404")
	}
}

func TestPlannedMachineTypesFollowTheCreatePath(t *testing.T) {
	p := &Provider{config: &Config{ControlPlaneMachineType: "n2-standard-4", WorkerMachineType: "n2-highmem-8"}}
	reqs := p.plannedMachineTypes(&types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{{Name: "workers"}, {Name: "models", InstanceType: "n2-highmem-16"}}})
	if len(reqs) != 3 || reqs[0].Type != "n2-standard-4" || reqs[1].Type != "n2-highmem-8" || reqs[2].Type != "n2-highmem-16" {
		t.Errorf("compute: %+v", reqs)
	}
	p.config.ClusterMode = provider.ClusterModeManaged
	if reqs := p.plannedMachineTypes(&types.ClusterSpec{}); len(reqs) != 1 || reqs[0].Type != "n2-highmem-8" {
		t.Errorf("GKE: no control plane machine, a default pool: %+v", reqs)
	}
	// No client: one warning, never a silent pass or a failure.
	if c := (&Provider{config: &Config{Zone: "asia-south1-c"}}).preflightMachineTypes(t.Context(), &types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{{Name: "w"}}}); len(c) != 1 || c[0].Status != provider.CheckWarn {
		t.Errorf("%+v", c)
	}
}
