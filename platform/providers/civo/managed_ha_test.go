package civo

import (
	"testing"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// Managed Civo hosts one k3s server and has no HA option: asking for an HA
// control plane must fail the preflight and the create, never be ignored.
func TestManagedCivoRefusesAHighlyAvailableControlPlane(t *testing.T) {
	p := &Provider{config: &Config{Region: "mum1", ClusterMode: "managed"}}
	for _, cp := range []types.ControlPlaneSpec{{HighAvailability: true}, {Replicas: 3}} {
		spec := &types.ClusterSpec{ControlPlane: cp}
		spec.Name = "adhar"
		checks := p.managedControlPlaneChecks(spec)
		if len(checks) != 1 || !checks[0].Failed() {
			t.Errorf("control plane %+v: preflight %+v, want one failing check", cp, checks)
		}
		if err := p.validateClusterSpec(spec); err == nil {
			t.Errorf("control plane %+v: the managed create accepted it", cp)
		}
	}
}

// Every managed run is told what the hosted control plane cannot do; compute
// mode is not (its control plane is an instance the config sizes).
func TestOnlyManagedCivoIsWarnedAboutTheHostedControlPlane(t *testing.T) {
	spec := &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 1}}
	spec.Name = "adhar"
	managed := (&Provider{config: &Config{ClusterMode: "managed"}}).managedControlPlaneChecks(spec)
	if len(managed) != 1 || managed[0].Status != provider.CheckWarn {
		t.Errorf("managed: %+v, want one warning", managed)
	}
	if err := (&Provider{config: &Config{ClusterMode: "managed"}}).validateClusterSpec(spec); err != nil {
		t.Errorf("a single-server managed cluster was refused: %v", err)
	}
	if got := (&Provider{config: &Config{ClusterMode: "compute"}}).managedControlPlaneChecks(spec); len(got) != 0 {
		t.Errorf("compute: %+v, want no control-plane check", got)
	}
}
