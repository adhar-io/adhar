package models

import (
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
)

// What the serving container REQUESTS of its node when the Model names no
// resources.requests — the same defaults compositions/model/serving.yaml
// renders (`ternary "4" "2" $vllm` for CPU; `ternary "32Gi" (minMemory or
// "4Gi") $vllm` for memory). TestHostRequestDefaultsMatchTheComposition keeps
// the two equal: the models-pool planner packs the catalog with these numbers,
// and a planner that counts less than the scheduler will be asked for builds a
// node the default model stays Pending on (GCP, 2026-12-05).
const (
	DefaultLlamaCppCPURequest    = "2"
	DefaultVLLMCPURequest        = "4"
	DefaultLlamaCppMemoryRequest = "4Gi" // when the Model states no minMemory
	DefaultVLLMMemoryRequest     = "32Gi"
)

// HostRequest is what one model's serving container asks of the node.
type HostRequest struct {
	CPUMilli    int64
	MemoryBytes int64
}

// HostRequests is what the composition will request for this model on the
// given engine: resources.requests when stated, else the engine default. The
// download init container runs before the server and is not counted (the
// scheduler takes the max of init and app containers, and the init's 100m /
// 256Mi is below every server).
func HostRequests(s Spec, vllm bool) HostRequest {
	cpu := DefaultLlamaCppCPURequest
	mem := DefaultLlamaCppMemoryRequest
	if strings.TrimSpace(s.MinMemory) != "" {
		mem = s.MinMemory
	}
	if vllm {
		cpu, mem = DefaultVLLMCPURequest, DefaultVLLMMemoryRequest
	}
	if s.Resources != nil && s.Resources.Requests != nil {
		if c := strings.TrimSpace(s.Resources.Requests.CPU); c != "" {
			cpu = c
		}
		if m := strings.TrimSpace(s.Resources.Requests.Memory); m != "" {
			mem = m
		}
	}
	var out HostRequest
	if q, err := resource.ParseQuantity(cpu); err == nil {
		out.CPUMilli = q.MilliValue()
	}
	if q, err := resource.ParseQuantity(mem); err == nil {
		out.MemoryBytes = q.Value()
	}
	return out
}

// RunsOnVLLMOnGPUNode says which engine a model takes on a node of the models
// pool that HAS a GPU: vLLM unless it is pinned to llama.cpp or has no
// Hugging Face source (the composition's `auto` rule).
func RunsOnVLLMOnGPUNode(s Spec) bool {
	switch s.Engine {
	case EngineLlamaCpp:
		return false
	case EngineVLLM:
		return true
	}
	return s.Source.HuggingFace != nil && s.Source.HuggingFace.Repo != ""
}
