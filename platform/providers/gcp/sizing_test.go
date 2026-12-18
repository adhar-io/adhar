package gcp

import (
	"testing"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"

	"adhar-io/adhar/platform/types"
)

func TestGCPSizingFlowsFromTheProviderBlock(t *testing.T) {
	cfg, err := parseProviderConfig(map[string]interface{}{
		"region": "asia-southeast1",
		"config": map[string]interface{}{
			"zone":                    "asia-southeast1-b",
			"machine_type":            "e2-standard-4",
			"controlplanemachinetype": "n2-standard-4",
			"workermachinetype":       "n2-highmem-8",
			"disk_size_gb":            200,
			"disk_type":               "pd-balanced",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.controlPlaneSize(&types.ClusterSpec{}); got != "n2-standard-4" {
		t.Errorf("control plane = %s", got)
	}
	if got := cfg.workerSize("", "", false); got != "n2-highmem-8" {
		t.Errorf("worker = %s", got)
	}
	if got := (&Provider{config: cfg}).gkeNodePool(&types.NodeGroupSpec{Name: "w"}); got.Config.MachineType != "n2-highmem-8" {
		t.Errorf("GKE pool = %s, want the configured worker size", got.Config.MachineType)
	}
	if cfg.DiskSize != 200 || cfg.DiskType != "pd-balanced" || cfg.Zone != "asia-southeast1-b" {
		t.Errorf("disk/zone = %d %s %s", cfg.DiskSize, cfg.DiskType, cfg.Zone)
	}
	// The environment's diskSizeGb (the spelling every other provider uses) is read.
	env, _ := parseProviderConfig(map[string]interface{}{"diskSizeGb": "300"})
	if env.DiskSize != 300 {
		t.Errorf("diskSizeGb ignored: %d", env.DiskSize)
	}
}

func TestGCPDefaultsOnlyWhenUnset(t *testing.T) {
	cfg, err := parseProviderConfig(map[string]interface{}{"region": "us-central1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.controlPlaneSize(nil); got != "e2-highmem-4" {
		t.Errorf("default control plane = %s (was e2-standard-4)", got)
	}
	if got := cfg.workerSize("", "", false); got != "e2-highmem-8" {
		t.Errorf("default worker = %s (was e2-standard-4)", got)
	}
	// 1 control plane + 2 workers: 4 + 16 = 20 vCPU. A new project's 12-vCPU
	// CPUS_ALL_REGIONS fits no shape that runs the platform; the quota check names it.
	spec := &types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{{Name: "workers", Replicas: 2}}}
	if cpus, shape, ok := cfg.plannedCPUs(spec); !ok || cpus != 20 {
		t.Errorf("default cluster = %d vCPU (%s), want 20", cpus, shape)
	}
}

// The quota preflight measures each node at its own size.
func TestGCPQuotaCountsEachRoleAtItsOwnSize(t *testing.T) {
	cfg := &Config{ControlPlaneMachineType: "e2-standard-4", WorkerMachineType: "e2-standard-8"}
	spec := &types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{
		{Name: "workers", Replicas: 3},
		{Name: "highmem", Replicas: 1, InstanceType: "n2-highmem-16"},
	}}
	cpus, _, ok := cfg.plannedCPUs(spec)
	if !ok || cpus != 4+3*8+16 {
		t.Errorf("planned %d vCPU, want %d", cpus, 4+3*8+16)
	}
}

// Rediscovery (the adhar-controlplane autoscaler has no state file) must find the
// workers this provider actually names, <cluster>-worker-<group>-<n>, with the
// machine type each one RUNS — a scale-up copies it.
func TestGCPRediscoveredWorkersCarryTheirMachineType(t *testing.T) {
	inst := func(name, mt string, tags ...string) *computepb.Instance {
		return &computepb.Instance{
			Name:              proto.String(name),
			MachineType:       proto.String("https://www.googleapis.com/compute/v1/projects/p/zones/z/machineTypes/" + mt),
			Tags:              &computepb.Tags{Items: tags},
			NetworkInterfaces: []*computepb.NetworkInterface{{NetworkIP: proto.String("10.0.0.5")}},
		}
	}
	got := workerNodesFromInstances("prod", "z", []*computepb.Instance{
		inst("prod-worker-workers-1", "e2-standard-8"),
		inst("prod-worker-workers-0", "e2-standard-8"),
		inst("prod-worker-gpu-0", "a2-highgpu-1g"),
		inst("prod-master-1", "e2-standard-8"),
		inst("prod-dev-worker-workers-0", "e2-standard-2"),             // another cluster's name prefix
		inst("prod-worker-x-0", "e2-standard-2", instanceTag("other")), // tagged for another cluster
	})
	if len(got) != 3 || got[0].InstanceName != "prod-worker-gpu-0" || got[1].InstanceName != "prod-worker-workers-0" {
		t.Fatalf("discovered %+v", got)
	}
	if got[1].MachineType != "e2-standard-8" || got[1].PrivateIP != "10.0.0.5" {
		t.Errorf("worker = %+v", got[1])
	}
	cfg := &Config{MachineType: "e2-standard-4"} // the provider block's legacy size
	if mt := cfg.workerSize("", workersMachineType(got, "prod-worker-workers-"), false); mt != "e2-standard-8" {
		t.Errorf("scale-up size = %s, want the running workers' e2-standard-8 (not the provider block's e2-standard-4)", mt)
	}
}

func TestGCPShippedConfigsBuildTheSameMachines(t *testing.T) {
	for _, file := range []string{"config.gcp.yaml", "examples/gcp-config.yaml"} {
		for env, workers := range map[string]int{"dev": 2, "test": 2, "prod": 4} {
			t.Run(file+"/"+env, func(t *testing.T) {
				spec, m := shippedEnv(t, file, env)
				cfg, err := parseProviderConfig(m)
				if err != nil {
					t.Fatal(err)
				}
				// Both files run three e2-highmem-8 workers in prod (2026-12-06:
				// the cost of four e2-standard-8, twice the memory per node); the
				// operator's file keeps its e2-standard-8 control plane.
				cpSize := "e2-standard-8"
				if file == "examples/gcp-config.yaml" {
					cpSize = "e2-highmem-8"
				}
				if env == "prod" {
					workers = 3
				}
				got := []interface{}{cfg.controlPlaneSize(spec), cfg.workerSize(spec.NodeGroups[0].InstanceType, "", false),
					spec.NodeGroups[0].Replicas, cfg.DiskSize, cfg.ControlPlaneDiskSize, cfg.DiskType, cfg.Zone, cfg.SubnetCIDR, cfg.ImageFamily}
				// The example ships `disk_type: auto` (disk_auto.go, 2026-12-05);
				// the operator's own config.gcp.yaml may still pin pd-standard
				// until it is switched.
				disk := DiskTypeAuto
				if file == "config.gcp.yaml" && cfg.DiskType == "pd-standard" {
					disk = "pd-standard"
				}
				// 100 GB worker / 50 GB control-plane boot disks (2026-12-06):
				// small enough that they fit pd-balanced inside a 500 GB
				// SSD_TOTAL_GB (disk_auto.go), now that RustFS, Harbor's registry
				// and Loki are block volumes rather than node-local.
				// The operator's file moved to GKE on 2026-12-09 (clusterMode:
				// managed) with n2 workers, because the project's E2_CPUS quota
				// (24) holds three e2-highmem-8; its dev cluster starts at four.
				workerSize := "e2-highmem-8"
				if file == "config.gcp.yaml" {
					workerSize = "n2-standard-8"
					if env == "dev" {
						workers = 4
					}
				}
				// The operator's file moved its zone to asia-southeast1-b on
				// 2026-12-18, when -a ran out of capacity for the control plane
				// (ZONE_RESOURCE_POOL_EXHAUSTED, zone_stockout.go).
				zone := "asia-southeast1-a"
				if file == "config.gcp.yaml" {
					zone = "asia-southeast1-b"
				}
				want := []interface{}{cpSize, workerSize, workers, int32(100), int32(50), disk, zone, "10.20.0.0/16", "ubuntu-2404-lts-amd64"}
				for i := range want {
					if got[i] != want[i] {
						t.Errorf("resolved %v, built %v before", got, want)
						break
					}
				}
			})
		}
	}
}
