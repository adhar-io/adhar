package provider

import (
	"context"
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"sigs.k8s.io/yaml"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/types"
)

// fakeProbe answers GPU quota by machine type; a type it does not list is
// unavailable. calls records what was asked.
type fakeProbe struct {
	answers map[string]GPUQuotaStatus
	calls   []string
}

func (f *fakeProbe) ProbeGPUQuota(_ context.Context, m ModelMachine, _ int) GPUQuota {
	f.calls = append(f.calls, m.Type)
	st, ok := f.answers[m.Type]
	if !ok {
		st = GPUQuotaUnavailable
	}
	return GPUQuota{Status: st, Detail: "fake: " + string(st)}
}

// qwen is the default model's need (Lane A's builtin): 40 GiB host, 48 GiB GPU.
var qwen = ModelNeed{Name: "qwen4", MinMemoryGiB: 40, MinGPUMemoryGiB: 48}

func req(provider, placement string, needs ...ModelNeed) ModelPoolRequest {
	return ModelPoolRequest{Provider: provider, ClusterMode: ClusterModeCompute, Region: "r1", Enabled: true,
		Placement: placement, Nodes: 1, Models: needs}
}

func TestModelNodeCapacityKnowsEveryCloudsGPUs(t *testing.T) {
	for _, tc := range []struct {
		provider, machine string
		mem, gpus, gpuMem int
	}{
		{"gcp", "a2-ultragpu-1g", 170, 1, 80},
		{"gcp", "a2-ultragpu-8g", 1360, 8, 80},
		{"gcp", "a3-highgpu-8g", 1872, 8, 80},
		{"gcp", "n2-highmem-8", 64, 0, 0},
		{"aws", "p5.4xlarge", 256, 1, 80},
		{"aws", "p5.48xlarge", 2048, 8, 80},
		{"aws", "r6i.2xlarge", 64, 0, 0},
		{"azure", "Standard_NC24ads_A100_v4", 220, 1, 80},
		{"azure", "standard_nd96isr_h100_v5", 1900, 8, 80},
		{"digitalocean", "gpu-h100x1-80gb", 240, 1, 80},
		{"digitalocean", "gpu-h100x8-640gb", 1920, 8, 80},
		{"digitalocean", "m-8vcpu-64gb", 64, 0, 0},
		{"civo", "an.g1.l40s.kube.x1", 96, 1, 48},
		// Not in the table: the name's own memory, no GPU.
		{"gcp", "n2-highmem-16", 128, 0, 0},
		// Unknown: zeros = unknown.
		{"gcp", "made-up", 0, 0, 0},
	} {
		mem, gpus, gpuMem := ModelNodeCapacity(tc.provider, tc.machine)
		if mem != tc.mem || gpus != tc.gpus || gpuMem != tc.gpuMem {
			t.Errorf("ModelNodeCapacity(%s, %s) = %d/%d/%d, want %d/%d/%d", tc.provider, tc.machine, mem, gpus, gpuMem, tc.mem, tc.gpus, tc.gpuMem)
		}
	}
	// Every cloud except Civo (whose 8-GPU slugs are unpublished) offers an
	// 8-GPU type, so a model needing a whole node of GPUs can be placed.
	for _, p := range []string{"gcp", "aws", "azure", "digitalocean"} {
		c, _ := modelCloudFor(p)
		eight := false
		for _, m := range c.GPUs {
			if m.GPUs == 8 && m.GPUMemoryGiB >= 80 && m.Quota != "" {
				eight = true
			}
		}
		if !eight {
			t.Errorf("%s has no 8-GPU type with a quota name", p)
		}
	}
}

func TestPlacementCPUNeverProbes(t *testing.T) {
	probe := &fakeProbe{answers: map[string]GPUQuotaStatus{"a2-ultragpu-1g": GPUQuotaAvailable}}
	p := PlanModelPool(context.Background(), req("gcp", "cpu", qwen), probe)
	if len(probe.calls) != 0 {
		t.Errorf("placement cpu probed GPU quota: %v", probe.calls)
	}
	if !p.Build || p.GPU || p.Machine.Type != "n2-highmem-8" || p.Check.Failed() {
		t.Fatalf("placement cpu: %+v", p)
	}
}

func TestAutoTakesTheGPUWhenTheAccountHasQuota(t *testing.T) {
	probe := &fakeProbe{answers: map[string]GPUQuotaStatus{"a2-ultragpu-1g": GPUQuotaAvailable}}
	p := PlanModelPool(context.Background(), req("gcp", "auto", qwen), probe)
	if !p.Build || !p.GPU || p.Machine.Type != "a2-ultragpu-1g" || p.Check.Status != CheckPass {
		t.Fatalf("auto with quota: %+v", p)
	}
	if !strings.HasPrefix(p.Summary, "GPU · a2-ultragpu-1g") {
		t.Errorf("summary %q does not name GPU and the type", p.Summary)
	}
	if p.DiskType != "pd-balanced" || p.DiskGB != 200 {
		t.Errorf("models node disk = %d GB %s, want 200 GB pd-balanced", p.DiskGB, p.DiskType)
	}
}

func TestAutoFallsBackToCPUWithoutQuotaAndSaysWhy(t *testing.T) {
	probe := &fakeProbe{}
	p := PlanModelPool(context.Background(), req("gcp", "auto", qwen), probe)
	if !p.Build || p.GPU || p.Machine.Type != "n2-highmem-8" || p.Check.Failed() {
		t.Fatalf("auto without quota: %+v", p)
	}
	if !strings.Contains(p.Summary, "no GPU quota") || !strings.Contains(p.Summary, "NVIDIA_A100_80GB_GPUS") {
		t.Errorf("the fallback does not say why (and which quota): %q", p.Summary)
	}
	// An unreadable quota is not a yes: auto still takes the CPU node.
	p = PlanModelPool(context.Background(), req("gcp", "auto", qwen), &fakeProbe{answers: map[string]GPUQuotaStatus{"a2-ultragpu-1g": GPUQuotaUnknown}})
	if p.GPU || !p.Build {
		t.Errorf("auto with unknown quota built %+v", p)
	}
	// No probe at all: CPU.
	if p := PlanModelPool(context.Background(), req("gcp", "auto", qwen), nil); p.GPU || !p.Build {
		t.Errorf("auto with no prober built %+v", p)
	}
}

func TestGPUPlacementWithoutQuotaFailsNamingTheQuota(t *testing.T) {
	p := PlanModelPool(context.Background(), req("aws", "gpu", qwen), &fakeProbe{})
	if p.Build || p.Check.Status != CheckFail {
		t.Fatalf("placement gpu without quota did not fail: %+v", p)
	}
	if !strings.Contains(p.Check.Fix, "L-417A185B") || !strings.Contains(p.Check.Fix, "p5.4xlarge") || !strings.Contains(p.Check.Fix, "16") {
		t.Errorf("the fix does not name the quota, the type and how much: %q", p.Check.Fix)
	}
	// Unknown quota with an explicit gpu: built, with a warning.
	p = PlanModelPool(context.Background(), req("aws", "gpu", qwen), &fakeProbe{answers: map[string]GPUQuotaStatus{"p5.4xlarge": GPUQuotaUnknown}})
	if !p.Build || !p.GPU || p.Check.Status != CheckWarn {
		t.Errorf("placement gpu with unknown quota: %+v", p)
	}
}

func TestAutoSizesTheGPUNodeToTheLargestModel(t *testing.T) {
	big := ModelNeed{Name: "deepseek-v", MinMemoryGiB: 700, MinGPUMemoryGiB: 600, GPUOnly: true}
	probe := &fakeProbe{answers: map[string]GPUQuotaStatus{
		"a2-ultragpu-1g": GPUQuotaAvailable, "a2-ultragpu-4g": GPUQuotaAvailable, "a2-ultragpu-8g": GPUQuotaAvailable}}
	p := PlanModelPool(context.Background(), req("gcp", "auto", qwen, big), probe)
	if !p.GPU || p.Machine.Type != "a2-ultragpu-8g" {
		t.Fatalf("a 600 GiB model must get the 8-GPU node: %+v", p)
	}
	// 300 GiB fits the 4-GPU node (320 GiB) — the smallest that holds it.
	mid := ModelNeed{Name: "kimi-ish", MinMemoryGiB: 350, MinGPUMemoryGiB: 300}
	if p := PlanModelPool(context.Background(), req("gcp", "auto", mid), probe); p.Machine.Type != "a2-ultragpu-4g" {
		t.Errorf("300 GiB picked %s, want a2-ultragpu-4g", p.Machine.Type)
	}
	// The 8-GPU node is not bought for the small model.
	if p := PlanModelPool(context.Background(), req("gcp", "auto", qwen), probe); p.Machine.Type != "a2-ultragpu-1g" {
		t.Errorf("qwen4 picked %s, want a2-ultragpu-1g", p.Machine.Type)
	}
}

func TestAutoSkipsWhenNoGPUAndTheCPUNodeCannotHoldTheCatalog(t *testing.T) {
	big := ModelNeed{Name: "deepseek-v", MinMemoryGiB: 700, MinGPUMemoryGiB: 600, GPUOnly: true}
	p := PlanModelPool(context.Background(), req("gcp", "auto", qwen, big), &fakeProbe{})
	if p.Build || !p.Skipped || p.Check.Failed() {
		t.Fatalf("auto must skip, not build or fail: %+v", p)
	}
	for _, want := range []string{"NVIDIA_A100_80GB_GPUS", "deepseek-v"} {
		if !strings.Contains(strings.Join(p.Short, "; "), want) {
			t.Errorf("the skip does not name %q: %v", want, p.Short)
		}
	}
	// A host-memory misfit skips the same way (no GPU, CPU node 64 GiB).
	fat := ModelNeed{Name: "llama-70b", MinMemoryGiB: 80, MinGPUMemoryGiB: 80}
	if p := PlanModelPool(context.Background(), req("gcp", "auto", fat), &fakeProbe{}); p.Build || !p.Skipped || p.Check.Failed() {
		t.Errorf("auto with a CPU misfit and no GPU: %+v", p)
	}
	// placement cpu with a misfit still FAILS, never probing.
	if p := PlanModelPool(context.Background(), req("gcp", "cpu", fat), nil); p.Build || p.Skipped || !p.Check.Failed() {
		t.Errorf("placement cpu built or skipped a node a model does not fit: %+v", p)
	}
}

func TestMachineTypeOverridesAreRespected(t *testing.T) {
	r := req("gcp", "auto", qwen)
	r.GPUMachineType = "a2-ultragpu-8g"
	probe := &fakeProbe{answers: map[string]GPUQuotaStatus{"a2-ultragpu-8g": GPUQuotaAvailable, "a2-ultragpu-1g": GPUQuotaAvailable}}
	if p := PlanModelPool(context.Background(), r, probe); p.Machine.Type != "a2-ultragpu-8g" || len(probe.calls) != 1 {
		t.Errorf("gpuMachineType ignored: %s (probed %v)", p.Machine.Type, probe.calls)
	}
	r = req("gcp", "cpu", qwen)
	r.MachineType = "n2-highmem-16"
	if p := PlanModelPool(context.Background(), r, nil); p.Machine.Type != "n2-highmem-16" || p.Machine.MemoryGiB != 128 {
		t.Errorf("machineType ignored: %+v", p.Machine)
	}
	// An override too small for the largest model fails rather than being
	// silently swapped for a bigger one.
	r = req("gcp", "gpu", ModelNeed{Name: "big", MinGPUMemoryGiB: 300})
	r.GPUMachineType = "a2-ultragpu-1g"
	if p := PlanModelPool(context.Background(), r, probe); !p.Check.Failed() || !strings.Contains(p.Check.Detail, "a2-ultragpu-1g has 80 GiB") {
		t.Errorf("a too-small gpuMachineType was not refused: %+v", p.Check)
	}
}

func TestNoPoolWhereThePlatformOwnsNoNodeGroups(t *testing.T) {
	r := req("gcp", "auto", qwen)
	r.ClusterMode = ClusterModeProvided
	p := PlanModelPool(context.Background(), r, &fakeProbe{})
	if p.Build || p.Check.Status != CheckWarn || !strings.Contains(p.Summary, "provided") || !strings.Contains(p.Summary, globals.ModelNodePoolTaintKey) {
		t.Errorf("provided mode: %+v", p)
	}
	if p := PlanModelPool(context.Background(), req("kind", "auto", qwen), nil); p.Build || p.Check.Failed() {
		t.Errorf("kind: %+v", p)
	}
	off := req("gcp", "auto", qwen)
	off.Enabled = false
	if p := PlanModelPool(context.Background(), off, &fakeProbe{}); p.Build {
		t.Errorf("models off, yet a pool: %+v", p)
	}
}

func TestCivoNeverPicksAnUnverifiedSlugOnItsOwn(t *testing.T) {
	r := req("civo", "auto", ModelNeed{Name: "big", MinMemoryGiB: 40, MinGPUMemoryGiB: 60})
	r.ClusterMode = ClusterModeManaged
	probe := &fakeProbe{answers: map[string]GPUQuotaStatus{"g4g.kube.small": GPUQuotaAvailable}}
	p := PlanModelPool(context.Background(), r, probe)
	if p.GPU {
		t.Errorf("auto chose an unverified Civo slug: %+v", p)
	}
	// Memory-optimised: 64 GB on 8 cores. g4c.kube.large gave the same memory
	// on 32 cores and spent most of the account's CPU quota on an idle node.
	if p.Machine.Type != "g4m.kube.large" || p.Machine.VCPU != 8 {
		t.Errorf("Civo managed CPU node = %s (%d vCPU), want g4m.kube.large (8)", p.Machine.Type, p.Machine.VCPU)
	}
}

func TestTheModelPoolNodeGroupCarriesLabelTaintAndDisk(t *testing.T) {
	gpu := ModelPoolPlan{Build: true, GPU: true, Nodes: 1, DiskGB: 200, DiskType: "pd-balanced",
		Machine: ModelMachine{Type: "a2-ultragpu-1g", GPUs: 1}}
	ng, ok := gpu.ModelPoolNodeGroup()
	if !ok || ng.Name != globals.ModelNodeGroupName || ng.Replicas != 1 || ng.InstanceType != "a2-ultragpu-1g" {
		t.Fatalf("node group: %+v", ng)
	}
	if ng.Labels[globals.BatchNodePoolLabel] != globals.ModelNodePoolValue || ng.Labels[globals.GPUPresentLabel] != "true" {
		t.Errorf("labels: %v", ng.Labels)
	}
	if len(ng.Taints) != 1 || ng.Taints[0] != (types.TaintSpec{Key: globals.ModelNodePoolTaintKey, Value: globals.ModelNodePoolTaintValue, Effect: "NoSchedule"}) {
		t.Errorf("taints: %v", ng.Taints)
	}
	if ng.DiskSizeGB != 200 || ng.DiskType != "pd-balanced" || ng.GPUs != 1 {
		t.Errorf("disk/gpus: %+v", ng)
	}
	cpu := gpu
	cpu.GPU = false
	ng, _ = cpu.ModelPoolNodeGroup()
	if _, ok := ng.Labels[globals.GPUPresentLabel]; ok {
		t.Errorf("a CPU models node claims a GPU: %v", ng.Labels)
	}
	spec := &types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{{Name: "workers", Replicas: 2}, {Name: globals.ModelNodeGroupName, Replicas: 9}}}
	AddModelPool(spec, gpu)
	if len(spec.NodeGroups) != 2 || spec.NodeGroups[1].Replicas != 1 {
		t.Errorf("AddModelPool did not replace the group: %+v", spec.NodeGroups)
	}
	if _, ok := (ModelPoolPlan{}).ModelPoolNodeGroup(); ok {
		t.Error("an unbuilt plan produced a node group")
	}
}

func TestModelPoolDiskIsSSDClassAndFitsTheGCPSSDQuota(t *testing.T) {
	for _, p := range []string{"gcp", "aws", "azure"} {
		cloud, _ := modelCloudFor(p)
		for _, m := range append([]ModelMachine{cloud.CPU}, cloud.GPUs...) {
			gb, dt, ok := ModelPoolDisk(p, globals.ModelNodeGroupName, m.Type)
			if !ok || gb < 100 {
				t.Errorf("%s %s models disk = %d GB %q (ok=%v)", p, m.Type, gb, dt, ok)
			}
			switch dt {
			case "pd-standard", "Standard_LRS", "standard", "st1", "sc1", "":
				t.Errorf("%s models disk type %q is not SSD-class", p, dt)
			}
		}
	}
	// GCP's default SSD_TOTAL_GB is 250 GB: the models disk must leave room.
	if gb, _, _ := ModelPoolDisk("gcp", globals.ModelNodeGroupName, "a2-ultragpu-1g"); gb > 250 {
		t.Errorf("GCP models disk %d GB exceeds the 250 GB default SSD_TOTAL_GB on its own", gb)
	}
	if _, _, ok := ModelPoolDisk("gcp", "workers", "n2-highmem-8"); ok {
		t.Error("a general worker got the models disk")
	}
	for _, p := range []string{"digitalocean", "civo"} {
		if _, _, ok := ModelPoolDisk(p, globals.ModelNodeGroupName, "m-8vcpu-64gb"); ok {
			t.Errorf("%s's models disk is the droplet's/instance's own; nothing may resize it", p)
		}
	}
}

func TestModelPoolMachinesRegisterWithLabelTaintAndGPUProbe(t *testing.T) {
	for _, name := range []string{"adhar-dev-models-0", "dev-worker-models-3", "dev-models-1"} {
		if !IsModelPoolMachine(name) {
			t.Errorf("%s not recognised as a models machine", name)
		}
		reg := WorkerRegistration(name)
		if reg.Labels[globals.BatchNodePoolLabel] != globals.ModelNodePoolValue || !reg.DetectGPU ||
			len(reg.Taints) != 1 || reg.Taints[0].Key != globals.ModelNodePoolTaintKey {
			t.Errorf("%s registers with %+v", name, reg)
		}
	}
	for _, name := range []string{"adhar-dev-workers-0", "dev-worker-workers-models", "adhar-dev-batch-0"} {
		if IsModelPoolMachine(name) || WorkerRegistration(name).DetectGPU {
			t.Errorf("%s treated as a models machine", name)
		}
	}
	// A found GPU adds the label the Model composition keys vLLM on, in the
	// ONE --node-labels flag.
	flags := kubeletFlags(true, true, "10.0.0.5", ModelPoolRegistration().withGPU())
	if !strings.Contains(flags, globals.GPUPresentLabel+"=true") || strings.Count(flags, "--node-labels") != 1 {
		t.Errorf("GPU node flags: %s", flags)
	}
	if strings.Contains(kubeletFlags(true, true, "10.0.0.5", ModelPoolRegistration()), globals.GPUPresentLabel) {
		t.Error("a models node with no GPU found claims one")
	}
	// Pool membership is exclusive.
	if !PoolMachineMatches("workers", "adhar-dev-workers-1") || PoolMachineMatches("workers", "adhar-dev-models-0") ||
		!PoolMachineMatches(globals.ModelNodeGroupName, "adhar-dev-models-0") || PoolMachineMatches("batch", "adhar-dev-models-0") {
		t.Error("PoolMachineMatches mixes the pools and the general workers")
	}
}

func TestGPUNodeVerdictComesFromTheScriptsLastMarker(t *testing.T) {
	for out, want := range map[string]bool{
		"...\n" + gpuAbsentMarker + "\n":                 false,
		"GPU 0: NVIDIA H100\n" + gpuPresentMarker + "\n": true,
		gpuAbsentMarker + "\nretry\n" + gpuPresentMarker: true,
	} {
		got, err := gpuFoundIn(out)
		if err != nil || got != want {
			t.Errorf("gpuFoundIn(%q) = %v, %v; want %v", out, got, err, want)
		}
	}
	if _, err := gpuFoundIn("apt-get: E: something broke"); err == nil {
		t.Error("output with no verdict was not an error")
	}
	s := GPUNodeScript()
	for _, want := range []string{
		"nvidia-container-toolkit=" + NVIDIAToolkitVersion,
		"nvidia-headless-no-dkms-" + NVIDIADriverBranch,
		"nvidia-ctk runtime configure --runtime=containerd --set-as-default",
		"systemctl restart containerd",
		"lspci -d 10de:",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("GPU node script lacks %q", want)
		}
	}
}

func TestDevicePluginManifestIsPinnedAndTargetsGPUNodes(t *testing.T) {
	var ds struct {
		Kind string `json:"kind"`
		Spec struct {
			Template struct {
				Spec struct {
					NodeSelector map[string]string `json:"nodeSelector"`
					Tolerations  []struct {
						Operator, Effect string
					} `json:"tolerations"`
					Containers []struct {
						Image string `json:"image"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(NVIDIADevicePluginManifest()), &ds); err != nil {
		t.Fatal(err)
	}
	pod := ds.Spec.Template.Spec
	if ds.Kind != "DaemonSet" || len(pod.Containers) != 1 || pod.Containers[0].Image != NVIDIADevicePluginImage {
		t.Fatalf("device plugin: kind=%s containers=%+v", ds.Kind, pod.Containers)
	}
	if strings.HasSuffix(NVIDIADevicePluginImage, ":latest") || !strings.Contains(NVIDIADevicePluginImage, ":v") {
		t.Errorf("device plugin image is not pinned: %s", NVIDIADevicePluginImage)
	}
	if pod.NodeSelector[globals.GPUPresentLabel] != "true" {
		t.Errorf("device plugin runs on non-GPU nodes: %v", pod.NodeSelector)
	}
	tolerates := false
	for _, tol := range pod.Tolerations {
		if tol.Operator == "Exists" {
			tolerates = true
		}
	}
	if !tolerates {
		t.Error("device plugin does not tolerate the models pool's taint")
	}
	if NeedsNVIDIADevicePlugin("gcp", ClusterModeManaged) || !NeedsNVIDIADevicePlugin("gcp", ClusterModeCompute) ||
		!NeedsNVIDIADevicePlugin("aws", ClusterModeManaged) || !NeedsNVIDIADevicePlugin("digitalocean", ClusterModeManaged) {
		t.Error("NeedsNVIDIADevicePlugin: only GKE brings its own")
	}
}

func TestModelPoolRequestReadsTheAIConfig(t *testing.T) {
	enabled := true
	env := &config.ResolvedEnvironmentConfig{ResolvedProvider: "gcp", ResolvedRegion: "us-central1",
		GlobalSettings: &config.GlobalSettings{AI: &config.AIConfig{Models: &config.AIModelsConfig{
			Enabled: &enabled, Placement: "gpu", MachineType: "n2-highmem-16", GPUMachineType: "a2-ultragpu-2g", Nodes: 2}}}}
	r := ModelPoolRequestFor(env, ClusterModeCompute)
	if !r.Enabled || r.Placement != "gpu" || r.MachineType != "n2-highmem-16" || r.GPUMachineType != "a2-ultragpu-2g" || r.Nodes != 2 {
		t.Errorf("request: %+v", r)
	}
	if len(r.Models) == 0 {
		t.Error("the built-in catalog's needs were not read")
	}
	// Unset ai: on (cloud), auto, one node.
	r = ModelPoolRequestFor(&config.ResolvedEnvironmentConfig{ResolvedProvider: "aws"}, ClusterModeCompute)
	if !r.Enabled || r.Placement != "auto" || r.Nodes != 1 {
		t.Errorf("defaults: %+v", r)
	}
	if ModelPoolRequestFor(&config.ResolvedEnvironmentConfig{ResolvedProvider: "kind"}, "").Enabled {
		t.Error("models on by default on Kind")
	}
	// The configured type reaches the scale path only when config decides it.
	if got := ModelPoolConfiguredType(env); got != "a2-ultragpu-2g" {
		t.Errorf("configured type = %q", got)
	}
	if got := EnvironmentProviderOverrides(env)[KeyModelMachineType]; got != "a2-ultragpu-2g" {
		t.Errorf("provider overrides carry %v", got)
	}
	auto := &config.ResolvedEnvironmentConfig{ResolvedProvider: "gcp"}
	if got := ModelPoolConfiguredType(auto); got != "" {
		t.Errorf("auto with no override decided %q without the quota", got)
	}
}

func TestAGPUFoundAtJoinLabelsTheNode(t *testing.T) {
	orig := prepareGPUNode
	defer func() { prepareGPUNode = orig }()
	called := 0
	prepareGPUNode = func(_ ssh.Signer, _, _ string) (bool, error) { called++; return true, nil }
	reg, err := registrationAfterGPUProbe(nil, "u", "1.2.3.4", ModelPoolRegistration())
	if err != nil || reg.Labels[globals.GPUPresentLabel] != "true" || called != 1 {
		t.Errorf("GPU found: %+v %v (probed %d)", reg, err, called)
	}
	prepareGPUNode = func(_ ssh.Signer, _, _ string) (bool, error) { called++; return false, nil }
	if reg, _ := registrationAfterGPUProbe(nil, "u", "1.2.3.4", ModelPoolRegistration()); reg.Labels[globals.GPUPresentLabel] != "" {
		t.Errorf("no GPU, yet labelled: %+v", reg)
	}
	before := called
	if _, err := registrationAfterGPUProbe(nil, "u", "1.2.3.4", BatchPoolRegistration()); err != nil || called != before {
		t.Error("a node that did not ask was probed for a GPU")
	}
	prepareGPUNode = func(_ ssh.Signer, _, _ string) (bool, error) { return false, errors.New("apt failed") }
	if _, err := registrationAfterGPUProbe(nil, "u", "1.2.3.4", ModelPoolRegistration()); err == nil {
		t.Error("a failed GPU preparation joined the node anyway")
	}
}

// A vLLM-only model has no CPU path: without GPU quota, auto must skip the
// pool, not build a CPU node it can never start on — however little memory it
// needs.
func TestAVLLMOnlyModelNeverFallsBackToCPU(t *testing.T) {
	small := ModelNeed{Name: "vllm-only", MinMemoryGiB: 8, MinGPUMemoryGiB: 20, GPUOnly: true}
	if p := PlanModelPool(context.Background(), req("gcp", "auto", small), &fakeProbe{}); p.Build || !p.Skipped {
		t.Errorf("a vLLM-only model got a CPU node: %+v", p)
	}
}
