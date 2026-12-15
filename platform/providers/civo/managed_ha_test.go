package civo

import (
	"context"
	"strings"
	"testing"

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

// A managed Civo cluster cannot hold the platform: its hosted control plane
// dies under the platform's CRDs (measured 2026-12-15), so the preflight must
// refuse it before anything bills — a warning let seven paid bring-ups through.
// Compute mode gets no control-plane check (its control plane is an instance
// the config sizes).
func TestManagedCivoIsRefusedAsThePlatformCluster(t *testing.T) {
	spec := &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 1}}
	spec.Name = "adhar"
	managed := (&Provider{config: &Config{ClusterMode: "managed"}}).managedControlPlaneChecks(spec)
	if len(managed) != 1 || !managed[0].Failed() {
		t.Fatalf("managed: %+v, want one failing check", managed)
	}
	if !strings.Contains(managed[0].Fix, "clusterMode: compute") {
		t.Errorf("the refusal must name the way out, got fix %q", managed[0].Fix)
	}
	// …and the bring-up's preflight carries it, so nothing is created.
	if c := checkNamed(t, fakeQuotaCivo(t, "managed").Preflight(context.Background(), civoSpec(3, "g4m.kube.large")), "Civo control plane"); !c.Failed() {
		t.Errorf("the preflight does not refuse managed Civo: %+v", c)
	}
	if got := (&Provider{config: &Config{ClusterMode: "compute"}}).managedControlPlaneChecks(spec); len(got) != 0 {
		t.Errorf("compute: %+v, want no control-plane check", got)
	}
}
