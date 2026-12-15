package civo

import (
	"strings"
	"testing"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

func TestCivoSizingFlowsFromTheProviderBlock(t *testing.T) {
	cfg, err := parseProviderConfig(map[string]interface{}{
		"region": "LON1",
		"config": map[string]interface{}{
			"size":                    "g4s.kube.large",
			"controlplanemachinetype": "g3.xlarge",
			"workermachinetype":       "g4s.kube.xlarge",
			"default_node_count":      4, // YAML gives an int; the float64-only read dropped it
			"image":                   "ubuntu-noble",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.controlPlaneSize(&types.ClusterSpec{}); got != "g3.xlarge" {
		t.Errorf("control plane = %s", got)
	}
	if got := cfg.workerSize("", "", true); got != "g4s.kube.xlarge" {
		t.Errorf("worker = %s", got)
	}
	if cfg.DefaultNodeCount != 4 || cfg.ComputeImage != "ubuntu-noble" {
		t.Errorf("default_node_count=%d image=%q", cfg.DefaultNodeCount, cfg.ComputeImage)
	}
	pools := (&Provider{config: cfg}).buildCivoPools(&types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{{Name: "workers", Replicas: 3}}})
	if pools[0].Size != "g4s.kube.xlarge" || pools[0].Count != 3 {
		t.Errorf("managed pool = %+v", pools[0])
	}
	// The quota preflight costs the control plane and workers at their own sizes.
	plan := plannedInstanceSizes(&types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{{Name: "workers", Replicas: 2}}},
		cfg.controlPlaneSize(nil), cfg.workerSize("", "", false), 0)
	if len(plan) != 3 || plan[0] != "g3.xlarge" || plan[1] != "g4s.kube.xlarge" {
		t.Errorf("plan = %v", plan)
	}
}

func TestCivoDefaultsOnlyWhenUnset(t *testing.T) {
	cfg, _ := parseProviderConfig(map[string]interface{}{"region": "LON1"})
	if got := cfg.controlPlaneSize(nil); got != "g3.2xlarge" {
		t.Errorf("default control plane = %s (was g3.large)", got)
	}
	if got := cfg.workerSize("", "", false); got != "g3.2xlarge" {
		t.Errorf("default compute worker = %s (an INSTANCE size)", got)
	}
	if got := cfg.workerSize("", "", true); got != "g4c.kube.small" {
		t.Errorf("default managed worker = %s (a KUBE size)", got)
	}
	if cfg.ComputeImage != "" {
		t.Errorf("compute image must default to the built-in ubuntu-jammy, got %q", cfg.ComputeImage)
	}
}

// What the shipped configurations build, in the mode each selects. The example
// moved to compute mode on 2026-12-14 (managed Civo's hosted control plane
// froze in 7 of 7 full-profile bring-ups; compute came up healthy), so its
// machines are instances: 8-vCPU control planes (three: it sets enableHAMode)
// and three 8-vCPU workers.
// The local config.civo.yaml (gitignored) is checked in whichever mode it is
// in, rather than pinned to one: it is the operator's own file.
func TestCivoShippedConfigsBuildTheSameMachines(t *testing.T) {
	type want struct{ controlPlane, worker string }
	for file, w := range map[string]want{
		"config.civo.yaml":          {},
		"examples/civo-config.yaml": {controlPlane: "g3.2xlarge", worker: "g3.2xlarge"},
	} {
		for _, env := range []string{"dev", "test", "prod"} {
			t.Run(file+"/"+env, func(t *testing.T) {
				spec, m := shippedEnv(t, file, env)
				cfg, err := parseProviderConfig(m)
				if err != nil {
					t.Fatal(err)
				}
				// disk_image and default_node_count were never read (removed);
				// compute mode keeps ubuntu-jammy.
				if cfg.ComputeImage != "" || cfg.DefaultNodeCount != 0 {
					t.Errorf("image=%q default_node_count=%d", cfg.ComputeImage, cfg.DefaultNodeCount)
				}
				if provider.ClusterModeIsManaged(cfg.ClusterMode) {
					pools := (&Provider{config: cfg}).buildCivoPools(spec)
					if len(pools) != 1 || !strings.Contains(pools[0].Size, ".kube.") || pools[0].Count != 3 {
						t.Errorf("managed pools = %+v, want 3 nodes of a KUBE size", pools)
					}
					return
				}
				cp, worker := cfg.controlPlaneSize(spec), cfg.workerSize("", "", false)
				if strings.Contains(cp, ".kube.") || strings.Contains(worker, ".kube.") {
					t.Errorf("compute mode builds instances: control plane %s, worker %s (a KUBE size fails at CreateInstance)", cp, worker)
				}
				if w.controlPlane != "" && (cp != w.controlPlane || worker != w.worker) {
					t.Errorf("control plane %s, worker %s; want %s and %s", cp, worker, w.controlPlane, w.worker)
				}
				// The example sets enableHAMode: true, which in compute mode is
				// three control planes behind an API load balancer (2026-12-15).
				cps := provider.ControlPlaneCount(spec)
				if file == "examples/civo-config.yaml" && cps != 3 {
					t.Errorf("the example asks for HA: %d control planes, want 3", cps)
				}
				if got := plannedInstanceSizes(spec, cp, worker, cfg.DefaultNodeCount); len(got) != cps+3 {
					t.Errorf("planned instances = %v, want %d control plane(s) and 3 workers", got, cps)
				}
			})
		}
	}
}
