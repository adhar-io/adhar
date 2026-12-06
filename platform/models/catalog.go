package models

// Engine images, pinned. Each tag/digest was resolved against its registry on
// 2026-12-05; see the composition (compositions/model/serving.yaml), which
// carries the same values as its defaults — TestCompositionPinsTheCatalogImages
// keeps the two equal.
const (
	// LlamaCppImage is llama.cpp v1.1.1, the first release whose source maps
	// Qwen4MoeForConditionalGeneration to the qwen4exp architecture and knows
	// the qwen4 pre-tokenizer (PR 33626, merged at b12969).
	LlamaCppImage = "ghcr.io/ggml-org/llama.cpp:server-v1.1.1@sha256:274fd90110965ee3c3bf519894745d139eb537c2ea045225c86a9fec8601a21c"
	// LlamaCppCUDAImage is the same release built for CUDA, used when a
	// llama.cpp model is given GPUs.
	LlamaCppCUDAImage = "ghcr.io/ggml-org/llama.cpp:server-cuda-v1.1.1@sha256:e401af28fa80f68225d6190cec7e7d4c2743bb14cbfa0ec201a36abf12a4a620"
	// VLLMImage is the last vLLM release, v0.34.0.
	VLLMImage = "vllm/vllm-openai:v0.34.0@sha256:20fdb089454afbb324efa4110a2c025ff7b27cc1a086e07aa580b18df8ad1ce1"
	// VLLMQwen4Image is the dedicated build vLLM's own Qwen4-35B-A3B recipe
	// names. v0.34.0's model registry has no Qwen4MoeForConditionalGeneration
	// (the architecture in the checkpoint's config.json), so no RELEASED vLLM
	// serves Qwen4. Pinned by digest because the tag is mutable.
	VLLMQwen4Image = "vllm/vllm-openai:qwen4@sha256:63a160daa7b2c7eac713d2097c6d84d52d4ccf9a935788acdd610a563d39d286"
)

// DefaultCatalogNames is what a cluster with models on serves when the
// configuration lists no catalog.
var DefaultCatalogNames = []string{"qwen4", "fast", "embedding"}

// Builtin is the default catalog, in order: what `ai/adhar-models` deploys
// when nothing is configured. The checked-in package manifest is
// RenderXRs(Builtin(), DefaultModel), byte for byte.
func Builtin() []Spec {
	return []Spec{
		{
			Name:        "qwen4",
			DisplayName: "Qwen4 35B-A3B",
			License:     "apache-2.0",
			Task:        TaskChat,
			ServedNames: []string{"local/qwen4"},
			Engine:      EngineAuto,
			Source: Source{
				// vLLM serves the official FP8 checkpoint (~57 GB of weights +
				// a host-resident N-gram table) on one GPU.
				HuggingFace: &HuggingFaceSource{Repo: "Qwen/Qwen4-35B-A3B-FP8", Revision: "4d35041fcd017a5608bd83bb65388757919d029c"},
				// llama.cpp serves ggml-org's Q4_K_M split: a metadata-only
				// first shard + two tensor shards, 32.9 GB in all;
				// general.architecture=qwen4exp, tokenizer.ggml.pre=qwen4.
				GGUF: &GGUFSource{Repo: "ggml-org/Qwen4-35B-A3B-GGUF", File: "Qwen4-35B-A3B-Q4_K_M-00001-of-00003.gguf", Revision: "06c1bf24df22f0045948928730f4ac8169a81f30"},
			},
			ContextLength:   65536,
			Parallel:        4,
			ToolCallParser:  "qwen4",
			ReasoningParser: "qwen4",
			// weights × 1.2 + KV headroom (1 GiB + 1 GiB per 32k tokens),
			// the rule platform/modelcheck applies: GGUF 32.90 GB → 40Gi;
			// FP8 safetensors 60.17 GB → 71Gi, rounded up to one 80 GB GPU
			// (vLLM claims 90% of a GPU, so 71 GiB does not fit a 48 GB L40S
			// nor leave KV room on anything smaller than 80 GB).
			MinMemory:    "40Gi",
			MinGPUMemory: "80Gi",
			CacheSize:    "120Gi",
			Images:       &Images{VLLM: VLLMQwen4Image},
			// The CPU request is also the number of threads llama.cpp runs
			// (the composition passes --threads = ceil(request)), so the
			// catalog's threads never exceed the node: 4 + 2 + 1 = 7 of an
			// 8-vCPU models node, the DaemonSets in the rest.
			//   * At 6 + 2 + 1 the catalog asked for 9 of the node's 7.5
			//     allocatable and qwen4 sat Pending (GCP n2-highmem-8,
			//     2026-12-05).
			//   * At 3 + 1 + 0.5 with llama.cpp's default threads (every
			//     physical core, 4 each) three busy servers ran 12 spinning
			//     threads on 4 cores: node 106% CPU, a k8sgpt explanation
			//     13 s → 345 s (2026-12-06).
			// TestTheDefaultCatalogFitsEveryCloudsCPUModelsNode,
			// TestLlamaCppThreadsFollowTheCPURequest.
			Resources: &Resources{
				Requests: &ResourceList{CPU: "4", Memory: "40Gi"},
				Limits:   &ResourceList{Memory: "46Gi"},
			},
			// --threads: what the composition renders from the request since
			// 2026-12-06, carried by the XR until that controller release (same
			// value, so it stays correct after it).
			EngineArgs: &EngineArgs{LlamaCpp: []string{"--threads", "4", "--threads-batch", "4"}},
		},
		{
			Name:        "fast",
			DisplayName: "Qwen3.5 4B",
			License:     "apache-2.0",
			Task:        TaskChat,
			ServedNames: []string{"local/fast"},
			// llama.cpp even on a GPU node: the models pool's GPU belongs to
			// the default model (vLLM takes a whole GPU per model), and a 4B
			// model at Q4 answers fast enough on the node's CPUs.
			Engine: EngineLlamaCpp,
			Source: Source{
				HuggingFace: &HuggingFaceSource{Repo: "Qwen/Qwen3.5-4B", Revision: "851bf6e806efd8d0a36b00ddf55e13ccb7b8cd0a"},
				GGUF:        &GGUFSource{Repo: "ggml-org/Qwen3.5-4B-GGUF", File: "Qwen3.5-4B-Q4_K_M.gguf", Revision: "8d43d974efc48399cb58957ad49c8b26bf5a109c"},
			},
			ContextLength:   32768,
			Parallel:        4,
			ToolCallParser:  "qwen3_coder",
			ReasoningParser: "qwen3",
			// GGUF 3.03 GB → 6Gi; safetensors 9.32 GB → 13Gi.
			MinMemory:    "6Gi",
			MinGPUMemory: "13Gi",
			CacheSize:    "20Gi",
			Resources: &Resources{
				Requests: &ResourceList{CPU: "2", Memory: "6Gi"},
				Limits:   &ResourceList{Memory: "8Gi"},
			},
			// No thinking: fast is what answers k8sgpt, query rewrite and
			// rerank, which want a short answer now. Qwen3.5 thinks by
			// default, and on CPU every k8sgpt explanation spent its whole
			// max_tokens (2048) thinking — 4.5 minutes each, one after the
			// other, with an empty answer at the end, so k8sgpt wrote no
			// Result in its first hour (GCP, 2026-12-05). `--reasoning off`
			// exists at the pinned llama.cpp (server-v1.1.1, build 12977).
			// TestTheFastModelDoesNotThink.
			//
			// --cache-ram 1024: the composition bounds llama.cpp's host-RAM
			// prompt cache to this since 2026-12-05, but only from the next
			// controller release; until then the XR carries it, because at the
			// 8 GiB default this model's 8Gi limit filled, its mmapped weights
			// were evicted and it answered at 0.24 tokens/s. Same value as the
			// composition's, so it stays correct after the release.
			//
			// --threads 2: see qwen4.
			EngineArgs: &EngineArgs{LlamaCpp: []string{"--reasoning", "off", "--cache-ram", "1024", "--threads", "2", "--threads-batch", "2"}},
		},
		{
			Name:        "embedding",
			DisplayName: "Qwen3 Embedding 0.6B",
			License:     "apache-2.0",
			Task:        TaskEmbedding,
			ServedNames: []string{"local/embedding"},
			// llama.cpp for the same reason as fast: a 0.6B embedder must not
			// claim the pool's GPU.
			Engine: EngineLlamaCpp,
			Source: Source{
				HuggingFace: &HuggingFaceSource{Repo: "Qwen/Qwen3-Embedding-0.6B", Revision: "97b0c614be4d77ee51c0cef4e5f07c00f9eb65b3"},
				GGUF:        &GGUFSource{Repo: "Qwen/Qwen3-Embedding-0.6B-GGUF", File: "Qwen3-Embedding-0.6B-Q8_0.gguf", Revision: "370f27d7550e0def9b39c1f16d3fbaa13aa67728"},
			},
			ContextLength: 8192,
			Parallel:      4,
			// GGUF 0.64 GB → 3Gi; safetensors 1.19 GB → 4Gi.
			MinMemory:    "3Gi",
			MinGPUMemory: "4Gi",
			CacheSize:    "5Gi",
			Resources: &Resources{
				Requests: &ResourceList{CPU: "1", Memory: "3Gi"},
				Limits:   &ResourceList{Memory: "4Gi"},
			},
			// --threads 1: see qwen4.
			EngineArgs: &EngineArgs{LlamaCpp: []string{"--threads", "1", "--threads-batch", "1"}},
		},
	}
}

// Lookup returns the built-in entry or preset with this name.
func Lookup(name string) (Spec, bool) {
	for _, s := range Builtin() {
		if s.Name == name {
			return s, true
		}
	}
	for _, s := range Presets() {
		if s.Name == name {
			return s, true
		}
	}
	return Spec{}, false
}

// KnownNames is every name Lookup resolves, built-ins first.
func KnownNames() []string {
	var out []string
	for _, s := range Builtin() {
		out = append(out, s.Name)
	}
	for _, s := range Presets() {
		out = append(out, s.Name)
	}
	return out
}
