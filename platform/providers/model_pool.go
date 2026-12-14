package provider

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/models"
	"adhar-io/adhar/platform/types"
)

// The models node pool (globalSettings.ai.models): ONE node group, `models`,
// that self-hosted models are served from. A cloud `adhar up` with models on
// builds it with globalSettings.ai.models.nodes nodes (1 by default), labelled
// adhar.io/node-pool=models and tainted adhar.io/models=true:NoSchedule so
// nothing but a model lands there.
//
// What the node IS is decided once, here, after the provider has
// authenticated and before the preflight (PlanModelPool):
//
//	placement cpu  — the high-memory CPU node; no GPU quota is ever probed.
//	placement gpu  — the smallest GPU type that holds the largest configured
//	                 model; no quota for it fails the preflight, naming the quota.
//	placement auto — the same GPU choice when the account has the quota; else
//	                 the CPU node, but ONLY if every configured model fits it
//	                 (and none is vLLM-only). A catalog the CPU node cannot hold
//	                 fails the preflight, naming the quota and the type it needs,
//	                 rather than building a node its models will never start on.
//
// The boot disk is SSD-class and sized for weights + cache on every cloud that
// lets us choose (modelCloud.DiskType): GCP workers on pd-standard saturated at
// ~14 MB/s on 2026-12-04 and image pulls took minutes; a 57 GB model on that
// disk is a quarter of an hour per (re)start. adhar-local, the default
// StorageClass, keeps a model cache on this same disk.
//
// Its SIZE follows the node, not one worst case (2026-12-06): a CPU node holds
// the catalog's GGUF quantisations and the llama.cpp image (~37 GB for the
// default catalog), a GPU node vLLM's safetensors checkpoint plus vLLM's own
// ~20 GB image. 200 GB for every placement spent 100 GB of GCP's SSD_TOTAL_GB
// on a CPU node that never used it, which on a 500 GB quota pushed every other
// boot disk off SSD. ModelPoolDisk decides by the machine type, so the plan,
// the create and a scale path size the same node the same way; CatalogDiskGB is
// the rule the sizes are checked against (TestModelsDiskHoldsTheCatalogItServes).

// ModelMachine is one machine type the models pool may be built from.
type ModelMachine struct {
	Type      string
	VCPU      int
	MemoryGiB int
	// GPUs is the number of GPUs; 0 = a CPU machine.
	GPUs int
	// GPUMemoryGiB is ONE GPU's memory; the node holds GPUs × GPUMemoryGiB.
	GPUMemoryGiB int
	GPUModel     string
	// Quota names the quota a GPU type is metered against, as the cloud spells
	// it (what to raise).
	Quota string
	// Verified is false for an identifier no official source confirmed
	// (Civo's GPU slugs): it is offered, but never chosen without an explicit
	// gpuMachineType.
	Verified bool
}

// GPUMemoryTotalGiB is the node's total GPU memory.
func (m ModelMachine) GPUMemoryTotalGiB() int { return m.GPUs * m.GPUMemoryGiB }

// IsGPU reports whether the machine has a GPU.
func (m ModelMachine) IsGPU() bool { return m.GPUs > 0 }

func (m ModelMachine) describe() string {
	if !m.IsGPU() {
		if m.MemoryGiB > 0 {
			return fmt.Sprintf("%s (%d vCPU / %d GiB)", m.Type, m.VCPU, m.MemoryGiB)
		}
		return m.Type
	}
	if m.GPUMemoryGiB == 0 {
		return m.Type + " (GPU)"
	}
	return fmt.Sprintf("%s (%d× %s %d GiB)", m.Type, m.GPUs, m.GPUModel, m.GPUMemoryGiB)
}

// modelCloud is one cloud's models-pool catalogue.
type modelCloud struct {
	// CPU is the high-memory CPU node (~8 vCPU / 64 GiB); ManagedCPU replaces
	// it in managed mode where the managed catalogue differs (Civo).
	CPU, ManagedCPU ModelMachine
	// GPUs are the on-demand GPU types big enough to matter (≥ 80 GiB on one
	// node), smallest total GPU memory first; ManagedGPUs replaces them in
	// managed mode where the catalogue differs (Civo).
	GPUs, ManagedGPUs []ModelMachine
	// CPUDiskGB / GPUDiskGB and DiskType are the models node's boot disk on a
	// CPU / GPU machine; it also holds the node-local model cache. 0 / "" =
	// implied by the machine (the droplet's or instance's own NVMe).
	CPUDiskGB, GPUDiskGB int32
	DiskType             string
}

// modelClouds is THE models-pool table. Every identifier carries its source in
// the comment; GPU types that exist only as Spot/flex-start/capacity blocks
// (GCP a3-highgpu-1g, AWS p5.4xlarge outside its On-Demand regions) cannot be
// used for a node that must stay up, and the quota probe rejects what the
// region does not sell.
var modelClouds = map[string]modelCloud{
	// GCP: https://cloud.google.com/compute/docs/accelerator-optimized-machines
	// A2 Ultra is on-demand; a3-highgpu-1g/2g/4g are Spot/flex-start only.
	// Quotas: regional NVIDIA_A100_80GB_GPUS / NVIDIA_H100_GPUS plus the
	// project-wide GPUS_ALL_REGIONS (0 on a new project).
	"gcp": {
		CPU: ModelMachine{Type: "n2-highmem-8", VCPU: 8, MemoryGiB: 64, Verified: true},
		GPUs: []ModelMachine{
			{Type: "a2-ultragpu-1g", VCPU: 12, MemoryGiB: 170, GPUs: 1, GPUMemoryGiB: 80, GPUModel: "A100-80GB", Quota: "NVIDIA_A100_80GB_GPUS", Verified: true},
			{Type: "a2-ultragpu-2g", VCPU: 24, MemoryGiB: 340, GPUs: 2, GPUMemoryGiB: 80, GPUModel: "A100-80GB", Quota: "NVIDIA_A100_80GB_GPUS", Verified: true},
			{Type: "a2-ultragpu-4g", VCPU: 48, MemoryGiB: 680, GPUs: 4, GPUMemoryGiB: 80, GPUModel: "A100-80GB", Quota: "NVIDIA_A100_80GB_GPUS", Verified: true},
			{Type: "a2-ultragpu-8g", VCPU: 96, MemoryGiB: 1360, GPUs: 8, GPUMemoryGiB: 80, GPUModel: "A100-80GB", Quota: "NVIDIA_A100_80GB_GPUS", Verified: true},
			{Type: "a3-highgpu-8g", VCPU: 208, MemoryGiB: 1872, GPUs: 8, GPUMemoryGiB: 80, GPUModel: "H100-80GB", Quota: "NVIDIA_H100_GPUS", Verified: true},
		},
		// pd-balanced counts against SSD_TOTAL_GB (250-500 GB by default),
		// which the general workers' boot disks share (disk_auto.go). A GPU node
		// holds a 57 GB FP8 checkpoint twice over plus vLLM's image in 200 GB; a
		// CPU node holds the ~37 GB GGUF catalog in 100. pd-balanced's 3,000
		// IOPS / 140 MB/s baseline does not depend on the size.
		CPUDiskGB: 100,
		GPUDiskGB: 200,
		DiskType:  "pd-balanced",
	},
	// AWS: https://aws.amazon.com/ec2/instance-types/p5/ — p5.4xlarge (1× H100)
	// is On-Demand in eu-west-2, ap-south-1, ap-southeast-3, ap-northeast-1 and
	// sa-east-1 only; the US regions sell it as Capacity Blocks. Quota
	// L-417A185B "Running On-Demand P instances", counted in vCPUs, default 0.
	"aws": {
		CPU: ModelMachine{Type: "r6i.2xlarge", VCPU: 8, MemoryGiB: 64, Verified: true},
		GPUs: []ModelMachine{
			{Type: "p5.4xlarge", VCPU: 16, MemoryGiB: 256, GPUs: 1, GPUMemoryGiB: 80, GPUModel: "H100-80GB", Quota: awsPInstancesQuota, Verified: true},
			{Type: "p4de.24xlarge", VCPU: 96, MemoryGiB: 1152, GPUs: 8, GPUMemoryGiB: 80, GPUModel: "A100-80GB", Quota: awsPInstancesQuota, Verified: true},
			{Type: "p5.48xlarge", VCPU: 192, MemoryGiB: 2048, GPUs: 8, GPUMemoryGiB: 80, GPUModel: "H100-80GB", Quota: awsPInstancesQuota, Verified: true},
		},
		// gp3's 3,000 IOPS / 125 MB/s baseline does not depend on the size.
		CPUDiskGB: 100,
		GPUDiskGB: 200,
		DiskType:  "gp3",
	},
	// Azure: https://learn.microsoft.com/azure/virtual-machines/sizes/gpu-accelerated/
	// Every NC A100 v4 / NCads H100 v5 size is Gen2-only. Quota = the size's
	// family vCPUs (plus Total Regional vCPUs).
	"azure": {
		CPU: ModelMachine{Type: "Standard_E8bds_v5", VCPU: 8, MemoryGiB: 64, Verified: true},
		GPUs: []ModelMachine{
			{Type: "Standard_NC24ads_A100_v4", VCPU: 24, MemoryGiB: 220, GPUs: 1, GPUMemoryGiB: 80, GPUModel: "A100-80GB", Quota: "StandardNCADSA100v4Family", Verified: true},
			{Type: "Standard_NC40ads_H100_v5", VCPU: 40, MemoryGiB: 320, GPUs: 1, GPUMemoryGiB: 94, GPUModel: "H100-NVL", Quota: "StandardNCadsH100v5Family", Verified: true},
			{Type: "Standard_NC48ads_A100_v4", VCPU: 48, MemoryGiB: 440, GPUs: 2, GPUMemoryGiB: 80, GPUModel: "A100-80GB", Quota: "StandardNCADSA100v4Family", Verified: true},
			{Type: "Standard_NC80adis_H100_v5", VCPU: 80, MemoryGiB: 640, GPUs: 2, GPUMemoryGiB: 94, GPUModel: "H100-NVL", Quota: "StandardNCadsH100v5Family", Verified: true},
			{Type: "Standard_NC96ads_A100_v4", VCPU: 96, MemoryGiB: 880, GPUs: 4, GPUMemoryGiB: 80, GPUModel: "A100-80GB", Quota: "StandardNCADSA100v4Family", Verified: true},
			{Type: "Standard_ND96amsr_A100_v4", VCPU: 96, MemoryGiB: 1900, GPUs: 8, GPUMemoryGiB: 80, GPUModel: "A100-80GB", Quota: "StandardNDAMSv4_A100Family", Verified: true},
			{Type: "Standard_ND96isr_H100_v5", VCPU: 96, MemoryGiB: 1900, GPUs: 8, GPUMemoryGiB: 80, GPUModel: "H100-80GB", Quota: "StandardNDSH100v5Family", Verified: true},
		},
		// Premium SSD: the provider's default OS disk is Standard_LRS (HDD).
		// Premium is billed and performs by TIER, so each size is a whole tier:
		// 128 GiB is a P10 (CPU: what 100 GB would be billed at anyway), 256 GiB
		// a P15 (GPU: what 200 GB would be).
		CPUDiskGB: 128,
		GPUDiskGB: 256,
		DiskType:  "Premium_LRS",
	},
	// DigitalOcean: https://docs.digitalocean.com/products/droplets/details/features/
	// GPU droplets in NYC2, AMS3 and TOR1, open to every account. Disks are
	// the droplet's own NVMe (m-8vcpu-64gb: 200 GiB; gpu-h100x1-80gb: 720 GiB).
	"digitalocean": {
		CPU: ModelMachine{Type: "m-8vcpu-64gb", VCPU: 8, MemoryGiB: 64, Verified: true},
		GPUs: []ModelMachine{
			{Type: "gpu-h100x1-80gb", VCPU: 20, MemoryGiB: 240, GPUs: 1, GPUMemoryGiB: 80, GPUModel: "H100-80GB", Quota: "GPU Droplets (gpu-h100x1-80gb)", Verified: true},
			{Type: "gpu-h100x8-640gb", VCPU: 160, MemoryGiB: 1920, GPUs: 8, GPUMemoryGiB: 80, GPUModel: "H100-80GB", Quota: "GPU Droplets (gpu-h100x8-640gb)", Verified: true},
		},
	},
	// Civo: GPU quota is OFF on a new account and Civo publishes neither its
	// GPU slugs nor a GPU quota API. an.g1.l40s.kube.x1 is from Civo's own
	// tutorial; g4g.kube.small (A100 80GB) is UNVERIFIED, so it is never picked
	// without gpuMachineType. Compute-mode GPU instance slugs: none found.
	// CPU: g4m.kube.large, 8 vCPU / 64 GB (memory-optimised; the same shape as
	// DigitalOcean's m-8vcpu-64gb). It was g4c.kube.large, 32 vCPU / 64 GB: the
	// models served on it used ~1m of CPU while it took 32 of a 70-core account
	// quota, which left room for only three workers, and the platform sat with
	// 110 pods Pending for memory (mum1, 2026-12-12). Compute mode has no
	// verified 64 GB instance size, so g3.2xlarge (32 GB) — too small for a 35B
	// model, and PlanModelPool says so.
	"civo": {
		CPU:        ModelMachine{Type: "g3.2xlarge", VCPU: 8, MemoryGiB: 32, Verified: true},
		ManagedCPU: ModelMachine{Type: "g4m.kube.large", VCPU: 8, MemoryGiB: 64, Verified: true},
		ManagedGPUs: []ModelMachine{
			{Type: "an.g1.l40s.kube.x1", VCPU: 12, MemoryGiB: 96, GPUs: 1, GPUMemoryGiB: 48, GPUModel: "L40S-48GB", Quota: "Civo GPU quota (support request)", Verified: true},
			{Type: "g4g.kube.small", VCPU: 12, MemoryGiB: 96, GPUs: 1, GPUMemoryGiB: 80, GPUModel: "A100-80GB", Quota: "Civo GPU quota (support request)", Verified: false},
		},
	},
}

// awsPInstancesQuota is the Service Quotas code p-family instances count against.
const awsPInstancesQuota = "L-417A185B (Running On-Demand P instances, vCPUs)"

// modelCloudFor returns the provider's models-pool catalogue.
func modelCloudFor(providerName string) (modelCloud, bool) {
	c, ok := modelClouds[CanonicalProviderName(providerName)]
	return c, ok
}

// ModelMachineFor looks a machine type up in the provider's models-pool
// catalogue (CPU and GPU, compute and managed); ok is false for a type the
// table does not list.
func ModelMachineFor(providerName, machineType string) (ModelMachine, bool) {
	c, ok := modelCloudFor(providerName)
	if !ok {
		return ModelMachine{}, false
	}
	mt := strings.TrimSpace(machineType)
	for _, m := range append(append([]ModelMachine{c.CPU, c.ManagedCPU}, c.GPUs...), c.ManagedGPUs...) {
		if m.Type != "" && strings.EqualFold(m.Type, mt) {
			return m, true
		}
	}
	return ModelMachine{}, false
}

// ModelNodeCapacity is what one models-pool node of this machine type holds:
// its memory (GiB), its GPU count and ONE GPU's memory (GiB) — the node's
// total GPU memory is gpuCount × gpuMem. A type the GPU table does not list
// reports the memory its name implies (EstimateMemoryGiB) and no GPU; an
// unknown name reports zeros, which callers must read as "unknown", never as
// "too small".
func ModelNodeCapacity(providerName, machineType string) (cpuMem, gpuCount, gpuMem int) {
	if m, ok := ModelMachineFor(providerName, machineType); ok {
		return m.MemoryGiB, m.GPUs, m.GPUMemoryGiB
	}
	return EstimateMemoryGiB(providerName, machineType), 0, 0
}

// IsGPUMachineType reports whether the models-pool table lists this type as a
// GPU machine.
func IsGPUMachineType(providerName, machineType string) bool {
	m, ok := ModelMachineFor(providerName, machineType)
	return ok && m.IsGPU()
}

// ModelPoolDisk is the boot disk a models-pool node of this machine type is
// created with on a cloud that lets us choose: size (GB) and type, ok false
// where the disk is implied by the machine (DigitalOcean, Civo) or the group is
// not the models pool. A GPU machine (ModelMachineIsGPU) gets the GPU size, any
// other the CPU size. PlanModelPool, every compute-mode create AND every scale
// path call it with the node group's name and the machine type, so the plan
// budgets (GCP's SSD_TOTAL_GB, disk_auto.go) exactly the disk that is built,
// and a models node the autoscaler adds gets the same disk as the first.
func ModelPoolDisk(providerName, nodeGroup, machineType string) (sizeGB int32, diskType string, ok bool) {
	if nodeGroup != globals.ModelNodeGroupName {
		return 0, "", false
	}
	c, found := modelCloudFor(providerName)
	if !found {
		return 0, "", false
	}
	gb := c.CPUDiskGB
	if ModelMachineIsGPU(providerName, machineType) {
		gb = c.GPUDiskGB
	}
	if gb == 0 {
		return 0, "", false
	}
	return gb, c.DiskType, true
}

// gpuMachineFamilies are the name prefixes of each cloud's GPU machine
// families, for a type the models-pool table does not list (an operator's
// gpuMachineType): their GPUs are implied by the type.
var gpuMachineFamilies = map[string][]string{
	"gcp":          {"a2-", "a3-", "a4-", "g2-"},
	"aws":          {"p3.", "p3dn.", "p4d.", "p4de.", "p5.", "p5e.", "p5en.", "p6-", "g4dn.", "g4ad.", "g5.", "g5g.", "g6.", "g6e.", "gr6."},
	"azure":        {"standard_nc", "standard_nd", "standard_nv", "standard_ng"},
	"digitalocean": {"gpu-"},
	"civo":         {"an.g1.", "g4g."},
}

// ModelMachineIsGPU reports whether a machine type carries a GPU: the
// models-pool table's GPU types, and the cloud's GPU families by name.
func ModelMachineIsGPU(providerName, machineType string) bool {
	if IsGPUMachineType(providerName, machineType) {
		return true
	}
	t := strings.ToLower(strings.TrimSpace(machineType))
	if t == "" {
		return false
	}
	for _, prefix := range gpuMachineFamilies[CanonicalProviderName(providerName)] {
		if strings.HasPrefix(t, prefix) {
			return true
		}
	}
	return false
}

// What a models node's disk holds besides the weights, for CatalogDiskGB:
// the OS, the DaemonSets' images, logs and the kubelet's eviction headroom
// (modelNodeSystemGB), and the serving engines' images — llama.cpp's server
// alone on a CPU node, vLLM's (~20 GB unpacked) and llama.cpp's CUDA build on a
// GPU node.
const (
	modelNodeSystemGB     = 40
	modelEngineCPUImageGB = 2
	modelEngineGPUImageGB = 30
)

// CatalogDiskGB is the disk a models node needs to serve this catalog, rounded
// up to 10 GB: the system and engine share above plus every model's weights as
// that node serves them. A model's weights are counted at its stated memory
// floor on that node — minMemory for llama.cpp's GGUF, minGPUMemory for vLLM's
// checkpoint on a GPU node — because platform/modelcheck sets both from the
// weights (×1.2 plus KV headroom), so they bound the download from above; a
// model that states neither is counted at its cacheSize.
func CatalogDiskGB(needs []ModelNeed, gpu bool) int {
	gb := float64(modelNodeSystemGB + modelEngineCPUImageGB)
	if gpu {
		gb = float64(modelNodeSystemGB + modelEngineGPUImageGB)
	}
	for _, n := range needs {
		if gpu {
			gb += n.WeightsOnGPUNodeGiB * gibToGB
		} else {
			gb += n.WeightsOnCPUNodeGiB * gibToGB
		}
	}
	return int(math.Ceil(gb/10) * 10)
}

// gibToGB converts the catalog's GiB into the GB clouds size disks in.
const gibToGB = 1.073741824

// KeyModelMachineType carries the models pool's chosen machine type in a
// provider map, for a scale path that finds the pool empty (the same reason
// KeyBatchMachineType exists): the CLI records it in adhar-cluster-spec, from
// which the adhar-controlplane node autoscaler builds its provider.
const KeyModelMachineType = "modelMachineType"

// EmptyModelGroupType is EmptyBatchGroupType for the models pool.
func EmptyModelGroupType(nodeGroup, membersType, modelMachineType string) string {
	if nodeGroup != globals.ModelNodeGroupName || strings.TrimSpace(membersType) != "" {
		return ""
	}
	return strings.TrimSpace(modelMachineType)
}

// ─── Placement ───────────────────────────────────────────────────────────────

// ModelNeed is what one configured model asks of the node it runs on.
type ModelNeed struct {
	Name string
	// MinMemoryGiB / MinGPUMemoryGiB are the model's minMemory / minGPUMemory
	// (0 = not stated).
	MinMemoryGiB    float64
	MinGPUMemoryGiB float64
	// GPUOnly is a model pinned to vLLM, which has no CPU path here.
	GPUOnly bool
	// OnCPUNode / OnGPUNode are what the serving container REQUESTS of a
	// models node without / with a GPU (models.HostRequests: the
	// composition's own numbers). Zero = not stated: memory then counts as
	// MinMemoryGiB, CPU as nothing.
	OnCPUNode, OnGPUNode models.HostRequest
	// WeightsOnCPUNodeGiB / WeightsOnGPUNodeGiB bound the weights the node's
	// disk holds for this model (CatalogDiskGB).
	WeightsOnCPUNodeGiB, WeightsOnGPUNodeGiB float64
}

// ModelNeedsFrom reads the sizing facts out of resolved model specs.
func ModelNeedsFrom(specs []models.Spec) []ModelNeed {
	out := make([]ModelNeed, 0, len(specs))
	for _, s := range specs {
		gpus := 0
		if s.GPUs != nil {
			gpus = *s.GPUs
		}
		onCPU := firstPositive(quantityGiB(s.MinMemory), quantityGiB(s.CacheSize))
		onGPU := onCPU
		if models.RunsOnVLLMOnGPUNode(s) {
			onGPU = firstPositive(quantityGiB(s.MinGPUMemory), quantityGiB(s.CacheSize))
		}
		out = append(out, ModelNeed{
			Name:                s.Name,
			MinMemoryGiB:        quantityGiB(s.MinMemory),
			MinGPUMemoryGiB:     quantityGiB(s.MinGPUMemory),
			GPUOnly:             s.Engine == models.EngineVLLM || gpus > 1,
			OnCPUNode:           models.HostRequests(s, false),
			OnGPUNode:           models.HostRequests(s, models.RunsOnVLLMOnGPUNode(s)),
			WeightsOnCPUNodeGiB: onCPU,
			WeightsOnGPUNodeGiB: onGPU,
		})
	}
	return out
}

func firstPositive(vs ...float64) float64 {
	for _, v := range vs {
		if v > 0 {
			return v
		}
	}
	return 0
}

func quantityGiB(s string) float64 {
	if strings.TrimSpace(s) == "" {
		return 0
	}
	q, err := resource.ParseQuantity(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return float64(q.Value()) / float64(1<<30)
}

// GPUQuotaStatus is what a provider learned about a GPU type in its region.
type GPUQuotaStatus string

const (
	// GPUQuotaAvailable: the region sells the type and the account's quota
	// has room for the pool.
	GPUQuotaAvailable GPUQuotaStatus = "available"
	// GPUQuotaUnavailable: no quota, or the region does not sell the type.
	GPUQuotaUnavailable GPUQuotaStatus = "unavailable"
	// GPUQuotaUnknown: the provider could not tell (the API did not answer,
	// or the cloud publishes no GPU quota).
	GPUQuotaUnknown GPUQuotaStatus = "unknown"
)

// GPUQuota is one probe's answer. Detail is what was observed ("NVIDIA_A100_80GB_GPUS:
// 0 of 0 available in us-central1"); Quota is what to raise.
type GPUQuota struct {
	Status GPUQuotaStatus
	Quota  string
	Detail string
}

// GPUQuotaProber is the OPTIONAL capability a cloud provider implements to say
// whether it can build `nodes` GPU nodes of a type. It only READS (quota,
// offerings, size lists): it never creates anything.
type GPUQuotaProber interface {
	ProbeGPUQuota(ctx context.Context, m ModelMachine, nodes int) GPUQuota
}

// ModelPoolRequest is everything PlanModelPool decides from.
type ModelPoolRequest struct {
	Provider    string
	ClusterMode string
	Region      string
	Enabled     bool
	Placement   string // auto | gpu | cpu
	// MachineType / GPUMachineType are the ai.models overrides.
	MachineType    string
	GPUMachineType string
	Nodes          int
	Models         []ModelNeed
}

// ModelPoolPlan is the decision.
type ModelPoolPlan struct {
	// Build is true when a models node group is to be created.
	Build   bool
	GPU     bool
	Machine ModelMachine
	Nodes   int
	// DiskGB / DiskType: the boot disk (0 / "" = implied by the machine).
	DiskGB   int32
	DiskType string
	// Summary is the one line the "Models node" stage shows: what was chosen
	// and why ("GPU · a2-ultragpu-1g (1× A100-80GB 80 GiB) — NVIDIA_A100_80GB_GPUS has room").
	Summary string
	// Check is the plan's preflight result; Fail stops `adhar up`.
	Check Check
	// Skipped is `placement: auto` finding no node the account can hold (no GPU
	// quota, and the CPU node either cannot hold the catalog or does not fit
	// the account's quota beside the cluster). No pool is built, the preflight
	// does NOT fail, and self-hosted models are OFF for this bring-up
	// (TurnModelsOffForBringUp). Short says what was short, have vs need.
	Skipped bool
	Short   []string
}

// SkippedForQuota is the stage text of a skipped pool.
const SkippedForQuota = "skipped — quota"

// PoolFits answers whether the cluster WITH this pool fits the account's
// quota. nil = not checked.
type PoolFits func(ctx context.Context, p ModelPoolPlan) GPUQuota

// ClusterQuotaProber is the OPTIONAL capability a cloud provider implements to
// say whether a WHOLE cluster spec fits the account's quota: the same
// arithmetic as its create-time quota preflight, read-only. Unknown when the
// quota cannot be read.
type ClusterQuotaProber interface {
	ProbeClusterQuota(ctx context.Context, spec *types.ClusterSpec) GPUQuota
}

// PoolFitsWithin is the PoolFits of a provider for a cluster spec: the spec
// plus the pool, asked of the provider's ClusterQuotaProber (nil when it has
// none). The spec is not modified.
func PoolFitsWithin(p Provider, spec *types.ClusterSpec) PoolFits {
	cq, ok := p.(ClusterQuotaProber)
	if !ok || spec == nil {
		return nil
	}
	return func(ctx context.Context, plan ModelPoolPlan) GPUQuota {
		trial := *spec
		trial.NodeGroups = append([]types.NodeGroupSpec(nil), spec.NodeGroups...)
		AddModelPool(&trial, plan)
		return cq.ProbeClusterQuota(ctx, &trial)
	}
}

const modelPoolCheckName = "models node pool"

// modelNodeMemoryShare is the share of a node's memory a model may count on:
// the kubelet's reserve, the DaemonSets and the engine's own overhead take
// the rest.
const modelNodeMemoryShare = 0.9

// PlanModelPool decides the models pool (see the top of this file). probe may
// be nil (the provider cannot probe GPU quota): auto then takes the CPU node,
// and gpu proceeds with a warning that quota was not checked.
func PlanModelPool(ctx context.Context, req ModelPoolRequest, probe GPUQuotaProber) ModelPoolPlan {
	return PlanModelPoolWithin(ctx, req, probe, nil)
}

// PlanModelPoolWithin is PlanModelPool that, for `placement: auto`, also asks
// whether the cluster WITH the pool fits the account's quota (fits; nil = not
// asked). Auto takes the first node — the GPU type the account has GPU quota
// for, then the CPU node — that the account can hold beside the cluster, and
// when none can it SKIPS the pool (Skipped) instead of failing `adhar up`.
// An explicit gpu or cpu placement is never skipped: it fails the preflight,
// naming the quota, as before.
//
// A quota the cloud cannot be asked about (fits answers Unknown) does NOT skip:
// a skip turns self-hosted models off for the platform, which is a decision to
// take on evidence, not on a transient API error or a credential without
// quota-read access. The pool is then built, and the create-time quota check
// (or the cloud itself) has the last word.
func PlanModelPoolWithin(ctx context.Context, req ModelPoolRequest, probe GPUQuotaProber, fits PoolFits) ModelPoolPlan {
	skip := func(status CheckStatus, why string) ModelPoolPlan {
		return ModelPoolPlan{Summary: why, Check: Check{Name: modelPoolCheckName, Status: status, Detail: why}}
	}
	if !req.Enabled {
		return skip(CheckPass, "off (globalSettings.ai.models.enabled: false)")
	}
	provName := CanonicalProviderName(req.Provider)
	switch {
	case provName == "kind":
		return skip(CheckPass, "Kind has no node groups; models run on the Kind node")
	case ClusterModeIsProvided(req.ClusterMode):
		why := "clusterMode: provided — the platform owns no node groups, so no models node is created; " +
			"to give models a node, label one " + globals.BatchNodePoolLabel + "=" + globals.ModelNodePoolValue +
			" and taint it " + globals.ModelNodePoolTaintKey + "=" + globals.ModelNodePoolTaintValue + ":NoSchedule"
		return skip(CheckWarn, why)
	}
	cloud, known := modelCloudFor(provName)
	if !known {
		return skip(CheckWarn, fmt.Sprintf("the %s provider has no models-pool sizes; no models node is created", req.Provider))
	}
	managed := strings.EqualFold(strings.TrimSpace(req.ClusterMode), ClusterModeManaged)
	nodes := req.Nodes
	if nodes < 1 {
		nodes = config.DefaultAIModelNodes
	}

	// The CPU node and whether every model fits it.
	cpu := cloud.CPU
	if managed && cloud.ManagedCPU.Type != "" {
		cpu = cloud.ManagedCPU
	}
	if t := strings.TrimSpace(req.MachineType); t != "" {
		if m, ok := ModelMachineFor(provName, t); ok && !m.IsGPU() {
			cpu = m
		} else {
			cpu = ModelMachine{Type: t, VCPU: EstimateVCPU(provName, t), MemoryGiB: EstimateMemoryGiB(provName, t)}
		}
	}
	cpuMisfits := cpuMisfits(cpu, nodes, req.Models)

	plan := func(m ModelMachine, gpu bool, summary string, status CheckStatus) ModelPoolPlan {
		p := ModelPoolPlan{Build: true, GPU: gpu, Machine: m, Nodes: nodes, Summary: summary}
		if gb, dt, ok := ModelPoolDisk(provName, globals.ModelNodeGroupName, m.Type); ok {
			p.DiskGB, p.DiskType = gb, dt
			// A catalog bigger than the node's disk is said now, not found
			// as an evicted model pod; a large model's cache can be put on a
			// block volume instead (cacheStorageClass: adhar-block).
			if need := CatalogDiskGB(req.Models, ModelMachineIsGPU(provName, m.Type)); need > int(gb) {
				if status == CheckPass {
					status = CheckWarn
				}
				summary += fmt.Sprintf("; the catalog needs ~%d GB of the node's %d GB disk — set cacheStorageClass: %s on its largest models",
					need, gb, globals.BlockStorageClass)
				p.Summary = summary
			}
		}
		p.Check = Check{Name: modelPoolCheckName, Status: status, Detail: summary}
		return p
	}
	fail := func(detail, fix string) ModelPoolPlan {
		return ModelPoolPlan{Summary: detail, Check: Check{Name: modelPoolCheckName, Status: CheckFail, Detail: detail, Fix: fix}}
	}
	cpuChoice := func(why string) ModelPoolPlan {
		return plan(cpu, false, "CPU · "+cpu.describe()+" — "+why, CheckPass)
	}

	placement := strings.ToLower(strings.TrimSpace(req.Placement))
	if placement == config.AIPlacementCPU {
		if len(cpuMisfits) > 0 {
			return fail(fmt.Sprintf("placement: cpu, but %s does not hold %s", cpu.describe(), strings.Join(cpuMisfits, ", ")),
				"set globalSettings.ai.models.machineType to a larger CPU type, remove those models from the catalog, or use placement: auto/gpu")
		}
		return cpuChoice("placement: cpu")
	}

	// The GPU need: the LARGEST model's GPU memory. A model that states none
	// is assumed to need what it needs in host memory.
	need := 0.0
	largest := ""
	for _, m := range req.Models {
		g := m.MinGPUMemoryGiB
		if g == 0 {
			g = m.MinMemoryGiB
		}
		if g > need {
			need, largest = g, m.Name
		}
	}

	// auto: the GPU type the probe found quota for (if any), then the CPU
	// node (if the catalog fits it) — the first the account can hold beside
	// the cluster is built; none is a skip.
	autoChoose := func(gpuChoice *ModelPoolPlan, gpuWhy string) ModelPoolPlan {
		var short []string
		var options []ModelPoolPlan
		if gpuChoice != nil {
			options = append(options, *gpuChoice)
		} else {
			short = append(short, "GPU: "+gpuWhy)
		}
		if len(cpuMisfits) == 0 {
			why := gpuWhy
			if gpuChoice != nil {
				why = "the GPU node does not fit the account's quota"
			}
			options = append(options, cpuChoice(why))
		} else {
			short = append(short, fmt.Sprintf("CPU: %s does not hold %s", cpu.Type, strings.Join(cpuMisfits, ", ")))
		}
		for _, o := range options {
			if fits == nil {
				return o
			}
			q := fits(ctx, o)
			if q.Status != GPUQuotaUnavailable {
				if q.Status == GPUQuotaUnknown && q.Detail != "" {
					o.Summary += " (account quota not verified: " + q.Detail + ")"
					o.Check.Detail = o.Summary
				}
				return o
			}
			kind := "CPU"
			if o.GPU {
				kind = "GPU"
			}
			short = append(short, fmt.Sprintf("%s node %s with the cluster: %s", kind, o.Machine.Type, nonEmpty(q.Detail, "over "+q.Quota)))
		}
		detail := "no models node fits this account — " + strings.Join(short, "; ")
		// CheckPass: a skip is not a preflight problem — nothing stops the
		// create. The operator is warned once, by whoever receives the plan
		// (ProvisionOptions.OnModelPool, else ProvisionEnvironment), with
		// ModelPoolSkipWarning.
		return ModelPoolPlan{Skipped: true, Short: short, Summary: SkippedForQuota,
			Check: Check{Name: modelPoolCheckName, Status: CheckPass, Detail: detail,
				Fix: "raise the quota, or set globalSettings.ai.models.placement: cpu|gpu with machineType/gpuMachineType, then re-run `adhar up`"}}
	}

	candidates, overrideNote := gpuCandidates(cloud, managed, provName, req.GPUMachineType, need)
	// A GPU node also runs the catalog's llama.cpp models on its CPUs, and
	// vLLM's own host share: every model's requests must pack onto it too.
	hostFit := candidates[:0:0]
	for _, c := range candidates {
		if mis := packMisfits(c, nodes, req.Models, func(m ModelNeed) models.HostRequest { return m.OnGPUNode }); len(mis) > 0 {
			overrideNote += fmt.Sprintf("; %s does not hold the catalog's requests: %s", c.Type, strings.Join(mis, ", "))
			continue
		}
		hostFit = append(hostFit, c)
	}
	candidates = hostFit
	if len(candidates) == 0 {
		why := fmt.Sprintf("no GPU type on %s holds %s (%.0f GiB of GPU memory)%s", req.Provider, largest, need, overrideNote)
		if placement == config.AIPlacementAuto {
			return autoChoose(nil, why)
		}
		return fail(why, "name a larger GPU type with globalSettings.ai.models.gpuMachineType, or drop the model from the catalog")
	}

	var refused []string
	unknown := ""
	for _, c := range candidates {
		var q GPUQuota
		if probe == nil {
			q = GPUQuota{Status: GPUQuotaUnknown, Quota: c.Quota, Detail: "this provider cannot read GPU quota"}
		} else {
			q = probe.ProbeGPUQuota(ctx, c, nodes)
		}
		if q.Quota == "" {
			q.Quota = c.Quota
		}
		switch q.Status {
		case GPUQuotaAvailable:
			g := plan(c, true, "GPU · "+c.describe()+" — "+nonEmpty(q.Detail, q.Quota+" has room"), CheckPass)
			if placement == config.AIPlacementAuto {
				return autoChoose(&g, "")
			}
			return g
		case GPUQuotaUnknown:
			if unknown == "" {
				unknown = c.Type + ": " + q.Detail
			}
			// An explicit `gpu` builds the first type the cloud could not
			// rule out: the operator asked for a GPU and nothing said no.
			if placement == config.AIPlacementGPU {
				return plan(c, true, "GPU · "+c.describe()+" — placement: gpu; quota NOT verified ("+q.Detail+")", CheckWarn)
			}
		default:
			refused = append(refused, fmt.Sprintf("%s: %s (raise %s)", c.Type, nonEmpty(q.Detail, "no quota"), q.Quota))
		}
	}
	why := "no GPU quota — " + strings.Join(append(refused, nonEmptySlice(unknown)...), "; ")
	if placement == config.AIPlacementAuto {
		return autoChoose(nil, why)
	}
	first := candidates[0]
	fix := fmt.Sprintf("raise %s to at least %d for %s in %s (%d node(s) of %s)",
		first.Quota, quotaUnits(provName, first, nodes), req.Provider, req.Region, nodes, first.Type)
	return fail("placement: gpu, but "+why, fix)
}

// cpuMisfits names the models the CPU node cannot hold. An unknown machine
// size holds everything: the operator named it, and nothing says it is small.
// Beyond each model alone, the WHOLE catalog must pack onto `nodes` nodes by
// what the serving containers REQUEST: every model of the catalog runs on
// this pool at once, and a per-model check passed a catalog asking 9 CPU of a
// node offering 7.5 (GCP n2-highmem-8, 2026-12-05: qwen4 Pending for hours).
func cpuMisfits(cpu ModelMachine, nodes int, needs []ModelNeed) []string {
	var out []string
	var rest []ModelNeed
	for _, m := range needs {
		switch {
		case m.GPUOnly:
			out = append(out, m.Name+" (vLLM/multi-GPU only)")
		case cpu.MemoryGiB > 0 && m.MinMemoryGiB > float64(cpu.MemoryGiB)*modelNodeMemoryShare:
			out = append(out, fmt.Sprintf("%s (needs %.0f GiB)", m.Name, m.MinMemoryGiB))
		default:
			rest = append(rest, m)
		}
	}
	if len(out) > 0 {
		return out
	}
	return packMisfits(cpu, nodes, rest, func(m ModelNeed) models.HostRequest { return m.OnCPUNode })
}

// modelNodeCPUReserveMilli is the CPU of a models node the models may NOT
// count on: the kubelet's reserve (500m of an 8-vCPU node, measured on GCP)
// and the DaemonSets every node runs (Cilium, Tetragon, node-exporter, CSI:
// ~200m requested).
const modelNodeCPUReserveMilli = 1000

// packMisfits packs the models' requests onto `nodes` nodes of this machine,
// largest memory first (first-fit decreasing — the scheduler places each pod
// whole on one node), and names what does not fit, with the totals asked for
// against what each node offers. An unknown machine size (0) is not checked.
func packMisfits(m ModelMachine, nodes int, needs []ModelNeed, req func(ModelNeed) models.HostRequest) []string {
	if m.VCPU <= 0 || m.MemoryGiB <= 0 || len(needs) == 0 {
		return nil
	}
	if nodes < 1 {
		nodes = 1
	}
	cpuCap := int64(m.VCPU)*1000 - modelNodeCPUReserveMilli
	memCap := float64(m.MemoryGiB) * modelNodeMemoryShare
	type item struct {
		name string
		cpu  int64
		mem  float64
	}
	items := make([]item, 0, len(needs))
	var totalCPU int64
	var totalMem float64
	for _, n := range needs {
		r := req(n)
		mem := float64(r.MemoryBytes) / float64(1<<30)
		if r.MemoryBytes == 0 {
			mem = n.MinMemoryGiB
		}
		items = append(items, item{name: n.Name, cpu: r.CPUMilli, mem: mem})
		totalCPU += r.CPUMilli
		totalMem += mem
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].mem != items[j].mem {
			return items[i].mem > items[j].mem
		}
		return items[i].cpu > items[j].cpu
	})
	freeCPU := make([]int64, nodes)
	freeMem := make([]float64, nodes)
	for i := range freeCPU {
		freeCPU[i], freeMem[i] = cpuCap, memCap
	}
	var unplaced []string
	for _, it := range items {
		placed := false
		for i := range freeCPU {
			if it.cpu <= freeCPU[i] && it.mem <= freeMem[i] {
				freeCPU[i] -= it.cpu
				freeMem[i] -= it.mem
				placed = true
				break
			}
		}
		if !placed {
			unplaced = append(unplaced, fmt.Sprintf("%s (requests %s CPU / %.0f GiB)", it.name, milliString(it.cpu), it.mem))
		}
	}
	if len(unplaced) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("%s — the catalog requests %s CPU / %.0f GiB in all; %d node(s) offer %s CPU / %.0f GiB each to models",
		strings.Join(unplaced, ", "), milliString(totalCPU), totalMem, nodes, milliString(cpuCap), memCap)}
}

func milliString(m int64) string {
	if m%1000 == 0 {
		return fmt.Sprintf("%d", m/1000)
	}
	return fmt.Sprintf("%.1f", float64(m)/1000)
}

// gpuCandidates are the GPU types able to hold `need` GiB on one node, smallest
// first. An explicit gpuMachineType is the only candidate (an unlisted name is
// trusted: its capacity is unknown).
func gpuCandidates(cloud modelCloud, managed bool, provName, override string, need float64) ([]ModelMachine, string) {
	if t := strings.TrimSpace(override); t != "" {
		m, ok := ModelMachineFor(provName, t)
		if !ok {
			return []ModelMachine{{Type: t, GPUs: 1, Verified: true}}, ""
		}
		if !m.IsGPU() {
			return nil, fmt.Sprintf("; gpuMachineType %s is not a GPU type", t)
		}
		if float64(m.GPUMemoryTotalGiB()) < need {
			return nil, fmt.Sprintf("; gpuMachineType %s has %d GiB", t, m.GPUMemoryTotalGiB())
		}
		return []ModelMachine{m}, ""
	}
	table := cloud.GPUs
	if managed && len(cloud.ManagedGPUs) > 0 {
		table = cloud.ManagedGPUs
	}
	var out []ModelMachine
	for _, m := range table {
		if m.Verified && float64(m.GPUMemoryTotalGiB()) >= need {
			out = append(out, m)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].GPUMemoryTotalGiB() < out[j].GPUMemoryTotalGiB() })
	if len(out) == 0 && len(table) == 0 {
		return nil, " in " + map[bool]string{true: "managed", false: "compute"}[managed] + " mode"
	}
	return out, ""
}

// quotaUnits is how much of the type's quota `nodes` nodes need: GPUs on GCP,
// vCPUs on AWS and Azure, nodes elsewhere.
func quotaUnits(provName string, m ModelMachine, nodes int) int {
	switch provName {
	case "gcp":
		return m.GPUs * nodes
	case "aws", "azure":
		return m.VCPU * nodes
	}
	return nodes
}

// QuotaUnits is quotaUnits for the per-cloud probes.
func QuotaUnits(providerName string, m ModelMachine, nodes int) int {
	return quotaUnits(CanonicalProviderName(providerName), m, nodes)
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func nonEmptySlice(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

// ModelPoolRequestFor builds the request from an environment: whether models
// are on for its provider, the ai.models overrides and the resolved catalog's
// needs. A catalog that does not resolve sizes nothing (config validation
// reports it).
func ModelPoolRequestFor(envConfig *config.ResolvedEnvironmentConfig, clusterMode string) ModelPoolRequest {
	req := ModelPoolRequest{
		Provider:    envProviderType(envConfig),
		ClusterMode: clusterMode,
		Region:      envConfig.ResolvedRegion,
		Nodes:       config.DefaultAIModelNodes,
		Placement:   config.AIPlacementAuto,
	}
	var ai *config.AIConfig
	if envConfig.GlobalSettings != nil {
		ai = envConfig.GlobalSettings.AI
	}
	req.Enabled = ai.ModelsEnabled(req.Provider, clusterMode)
	req.Placement = ai.ResolvedPlacement()
	req.Nodes = ai.ResolvedNodes()
	if ai != nil && ai.Models != nil {
		req.MachineType = strings.TrimSpace(ai.Models.MachineType)
		req.GPUMachineType = strings.TrimSpace(ai.Models.GPUMachineType)
	}
	if specs, err := ai.ResolvedCatalog(); err == nil {
		req.Models = ModelNeedsFrom(specs)
	}
	return req
}

// ModelPoolNodeGroup is the plan as the node group every provider builds: the
// pool's label and taint, plus the GPU label on a GPU node (managed pools apply
// labels from here; a compute-mode node also detects its GPU at join, see
// ModelPoolRegistration).
func (p ModelPoolPlan) ModelPoolNodeGroup() (types.NodeGroupSpec, bool) {
	if !p.Build {
		return types.NodeGroupSpec{}, false
	}
	labels := map[string]string{globals.BatchNodePoolLabel: globals.ModelNodePoolValue}
	if p.GPU {
		labels[globals.GPUPresentLabel] = "true"
	}
	return types.NodeGroupSpec{
		Name:         globals.ModelNodeGroupName,
		Replicas:     p.Nodes,
		InstanceType: p.Machine.Type,
		Labels:       labels,
		Taints:       []types.TaintSpec{{Key: globals.ModelNodePoolTaintKey, Value: globals.ModelNodePoolTaintValue, Effect: "NoSchedule"}},
		DiskSizeGB:   p.DiskGB,
		DiskType:     p.DiskType,
		GPUs:         p.Machine.GPUs,
	}, true
}

// AddModelPool appends the plan's node group to a cluster spec (replacing one
// of the same name). A pool is never autoscaled past its configured size by a
// managed node pool: min = max = Nodes.
func AddModelPool(spec *types.ClusterSpec, p ModelPoolPlan) {
	ng, ok := p.ModelPoolNodeGroup()
	if !ok || spec == nil {
		return
	}
	out := spec.NodeGroups[:0]
	for _, g := range spec.NodeGroups {
		if g.Name != ng.Name {
			out = append(out, g)
		}
	}
	spec.NodeGroups = append(out, ng)
}

// ModelPoolConfiguredType is the models pool's machine type when configuration
// alone decides it: the CPU type for placement cpu (machineType, else the
// cloud's default), the gpuMachineType when one is named. "" when the type
// depends on the account's quota (placement auto/gpu with no override) or
// models are off; `adhar up` then records the type it chose
// (KeyModelMachineType in adhar-cluster-spec).
func ModelPoolConfiguredType(envConfig *config.ResolvedEnvironmentConfig) string {
	if envConfig == nil {
		return ""
	}
	var ai *config.AIConfig
	if envConfig.GlobalSettings != nil {
		ai = envConfig.GlobalSettings.AI
	}
	provName := envProviderType(envConfig)
	if !ai.ModelsEnabled(provName, clusterModeOfEnvironment(envConfig)) {
		return ""
	}
	var machine, gpuMachine string
	if ai != nil && ai.Models != nil {
		machine, gpuMachine = strings.TrimSpace(ai.Models.MachineType), strings.TrimSpace(ai.Models.GPUMachineType)
	}
	switch ai.ResolvedPlacement() {
	case config.AIPlacementCPU:
		if machine != "" {
			return machine
		}
		c, ok := modelCloudFor(provName)
		if !ok {
			return ""
		}
		// clusterModeOfEnvironment, NOT EnvironmentClusterMode: the latter builds
		// the provider config, whose overrides call this function — `placement:
		// cpu` with no machineType recursed until the stack overflowed
		// (TestPlacementCPUDoesNotRecurse).
		if ClusterModeIsManaged(clusterModeOfEnvironment(envConfig)) && c.ManagedCPU.Type != "" {
			return c.ManagedCPU.Type
		}
		return c.CPU.Type
	default:
		return gpuMachine
	}
}

// TurnModelsOffForBringUp records a skipped pool on the environment: its AI
// configuration (a COPY — the pointer is shared with the file's globalSettings
// and with every other environment) gets models.enabled: false, so everything
// later in this bring-up that reads the environment — the AI plan and seed
// (cmd/up stageAI: no adhar-models, the external provider primary), the cluster
// spec's models type, the autoscaler's pool — sees models off. Nothing is
// written to the configuration file: the next `adhar up` decides again.
func TurnModelsOffForBringUp(envConfig *config.ResolvedEnvironmentConfig) {
	if envConfig == nil {
		return
	}
	gs := config.GlobalSettings{}
	if envConfig.GlobalSettings != nil {
		gs = *envConfig.GlobalSettings
	}
	ai := config.AIConfig{}
	if gs.AI != nil {
		ai = *gs.AI
	}
	m := config.AIModelsConfig{}
	if ai.Models != nil {
		m = *ai.Models
	}
	off := false
	m.Enabled = &off
	ai.Models = &m
	gs.AI = &ai
	envConfig.GlobalSettings = &gs
}

// ModelPoolSkipWarning is what an operator is told when `placement: auto`
// skipped the pool: what was short (have vs need), that self-hosted models are
// off for this platform, how to turn them on, and — when no external provider
// is configured either — that the platform's AI is unkeyed until a key is set.
func ModelPoolSkipWarning(p ModelPoolPlan, configFile string, externalOn bool) string {
	if !p.Skipped {
		return ""
	}
	if strings.TrimSpace(configFile) == "" {
		configFile = "<config>"
	}
	msg := "Self-hosted models are OFF for this platform: no models node fits this account (" +
		strings.Join(p.Short, "; ") + "). To turn them on, raise that quota, or set " +
		"globalSettings.ai.models.placement: cpu (with machineType) or gpu (with gpuMachineType), then re-run `adhar up -f " +
		configFile + "`."
	if !externalOn {
		msg += " No external AI provider is configured either, so the platform AI is unkeyed until `adhar ai key set`."
	}
	return msg
}

// QuotaAnswerFromCheck reads a provider's quota preflight Check as a quota
// answer: Fail = the cluster does not fit (the check's name is the quota),
// Warn = the limit could not be read, Pass = it fits.
func QuotaAnswerFromCheck(c Check) GPUQuota {
	switch c.Status {
	case CheckFail:
		return GPUQuota{Status: GPUQuotaUnavailable, Quota: c.Name, Detail: c.Name + ": " + c.Detail}
	case CheckWarn:
		return GPUQuota{Status: GPUQuotaUnknown, Quota: c.Name, Detail: c.Detail}
	default:
		return GPUQuota{Status: GPUQuotaAvailable, Quota: c.Name, Detail: c.Detail}
	}
}
