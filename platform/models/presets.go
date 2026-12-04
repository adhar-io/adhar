package models

// Presets are verified models available by bare name in the catalog
// (`- llama`) but NOT deployed unless listed. Each was checked on 2026-12-05
// against public Hugging Face metadata (repo, commit, gated, license,
// config.architectures, weight bytes; GGUF general.architecture read from the
// file header) and against the engine source at the pinned versions — the
// architecture is in vLLM v0.34.0's model registry AND llama.cpp v1.1.1's
// conversion map / llama-arch.cpp, and every parser name is registered in
// vLLM v0.34.0. Memory: minMemory = GGUF bytes × 1.2 + KV for 32k tokens;
// minGPUMemory = safetensors bytes × 1.2 + KV, in GiB.
//
// Two presets do not fit a single-GPU models node and say so with gpus:
// deepseek-v (4 × 80 GB) and kimi (8 × 141 GB H200-class, or 16 × 80 GB).
// Their GGUF is listed for completeness; at 155 GB / 584 GB it is not a CPU
// option on any models pool this platform sizes.
func Presets() []Spec {
	return []Spec{
		{
			// Meta has published nothing newer that fits a 64 GB CPU node at
			// 4-bit (Llama-4-Scout does not). GATED (manual approval): the
			// vLLM path needs an HF token in adhar-hf-token; the GGUF is not.
			Name:        "llama",
			DisplayName: "Llama 3.1 8B Instruct",
			License:     "llama3.1",
			Task:        TaskChat,
			ServedNames: []string{"local/llama"},
			Engine:      EngineAuto,
			Source: Source{
				HuggingFace: &HuggingFaceSource{Repo: "meta-llama/Llama-3.1-8B-Instruct", Revision: "0e9e39f249a16976918f6564b8830bc894c89659"},
				GGUF:        &GGUFSource{Repo: "unsloth/Llama-3.1-8B-Instruct-GGUF", File: "Llama-3.1-8B-Instruct-Q4_K_M.gguf", Revision: "600b0020115fd6b17f0752848fe7b5a1be686bcd"},
			},
			ContextLength:  32768,
			ToolCallParser: "llama3_json",
			MinMemory:      "10Gi",
			MinGPUMemory:   "22Gi",
			CacheSize:      "40Gi",
		},
		{
			// The only current DeepSeek model that fits one GPU or a 64 GB CPU
			// node: the R1-0528 distill onto Qwen3-8B. No tool parser: its
			// template emits DeepSeek tool tokens its Qwen3 vocabulary lacks,
			// and vLLM's deepseek_v3 parser refuses to start without them.
			Name:        "deepseek",
			DisplayName: "DeepSeek R1-0528 Qwen3 8B",
			License:     "mit",
			Task:        TaskChat,
			ServedNames: []string{"local/deepseek"},
			Engine:      EngineAuto,
			Source: Source{
				HuggingFace: &HuggingFaceSource{Repo: "deepseek-ai/DeepSeek-R1-0528-Qwen3-8B", Revision: "6e8885a6ff5c1dc5201574c8fd700323f23c25fa"},
				GGUF:        &GGUFSource{Repo: "unsloth/DeepSeek-R1-0528-Qwen3-8B-GGUF", File: "DeepSeek-R1-0528-Qwen3-8B-Q4_K_M.gguf", Revision: "eb48357c179d34dbf515983f798dfb8752a0f261"},
			},
			ContextLength:   32768,
			ReasoningParser: "deepseek_r1",
			MinMemory:       "11Gi",
			MinGPUMemory:    "24Gi",
			CacheSize:       "40Gi",
		},
		{
			// The full V-series MoE (FP8 with FP4 experts): a multi-GPU node,
			// tensor parallel 4 on 80 GB GPUs.
			Name:        "deepseek-v",
			DisplayName: "DeepSeek V4 Flash 0731",
			License:     "mit",
			Task:        TaskChat,
			ServedNames: []string{"local/deepseek-v"},
			Engine:      EngineVLLM,
			Source: Source{
				HuggingFace: &HuggingFaceSource{Repo: "deepseek-ai/DeepSeek-V4-Flash-0731", Revision: "7872f01b1d1fe23eabc4c98b48bffcef5a386062"},
				GGUF:        &GGUFSource{Repo: "unsloth/DeepSeek-V4-Flash-0731-GGUF", File: "UD-Q4_K_XL/DeepSeek-V4-Flash-0731-UD-Q4_K_XL-00001-of-00005.gguf", Revision: "fbbb5b93fb787c21338159b0af3318bb3f4d9768"},
			},
			GPUs:            IntPtr(4),
			ContextLength:   32768,
			ToolCallParser:  "deepseek_v4",
			ReasoningParser: "deepseek_v4",
			MinMemory:       "176Gi",
			MinGPUMemory:    "189Gi",
			CacheSize:       "400Gi",
		},
		{
			// Kimi K2.6 (INT4): 8 × 141 GB (H200-class) or 16 × 80 GB GPUs.
			// trustRemoteCode: the model config is native to vLLM v0.34.0 but
			// the TOKENIZER is remote code in the repository, and vLLM's own
			// registry tests set it for every Kimi K2.5+ checkpoint.
			Name:        "kimi",
			DisplayName: "Kimi K2.6",
			License:     "other (modified-mit)",
			Task:        TaskChat,
			ServedNames: []string{"local/kimi"},
			Engine:      EngineVLLM,
			Source: Source{
				HuggingFace: &HuggingFaceSource{Repo: "moonshotai/Kimi-K2.6", Revision: "7eb5002f6aadc958aed6a9177b7ed26bb94011bb"},
				GGUF:        &GGUFSource{Repo: "unsloth/Kimi-K2.6-GGUF", File: "UD-Q4_K_XL/Kimi-K2.6-UD-Q4_K_XL-00001-of-00014.gguf", Revision: "47c7cab1e440dd9fcfc57c469e4737983408a6f2"},
			},
			GPUs:            IntPtr(8),
			TrustRemoteCode: true,
			ContextLength:   32768,
			ToolCallParser:  "kimi_k2",
			ReasoningParser: "kimi_k2",
			MinMemory:       "656Gi",
			MinGPUMemory:    "669Gi",
			CacheSize:       "1200Gi",
		},
		{
			// Mistral's repositories carry the weights twice (consolidated +
			// HF layout): the download is ~2× minGPUMemory.
			Name:        "mistral",
			DisplayName: "Ministral 3 14B Instruct 2512",
			License:     "apache-2.0",
			Task:        TaskChat,
			ServedNames: []string{"local/mistral"},
			Engine:      EngineAuto,
			Source: Source{
				HuggingFace: &HuggingFaceSource{Repo: "mistralai/Ministral-3-14B-Instruct-2512", Revision: "d5c22c88d8d86ab6a1eb7a0a804720a111810dee"},
				GGUF:        &GGUFSource{Repo: "unsloth/Ministral-3-14B-Instruct-2512-GGUF", File: "Ministral-3-14B-Instruct-2512-Q4_K_M.gguf", Revision: "9b948841b705cc11285ff274b84ba6c885908b19"},
			},
			ContextLength:  32768,
			ToolCallParser: "mistral",
			MinMemory:      "15Gi",
			MinGPUMemory:   "23Gi",
			CacheSize:      "60Gi",
		},
		{
			// Gemma 4 is NOT gated (apache-2.0), unlike earlier Gemmas.
			Name:        "gemma",
			DisplayName: "Gemma 4 26B-A4B it",
			License:     "apache-2.0",
			Task:        TaskChat,
			ServedNames: []string{"local/gemma"},
			Engine:      EngineAuto,
			Source: Source{
				HuggingFace: &HuggingFaceSource{Repo: "google/gemma-4-26B-A4B-it", Revision: "4d7ae4984b7db7de8f8457170b3f1a419ee76d52"},
				GGUF:        &GGUFSource{Repo: "ggml-org/gemma-4-26B-A4B-it-GGUF", File: "gemma-4-26B-A4B-it-Q4_0.gguf", Revision: "1ca99aae748b4b01f609fa51eb23682ee5f00b85"},
			},
			ContextLength:   32768,
			ToolCallParser:  "gemma4",
			ReasoningParser: "gemma4",
			MinMemory:       "19Gi",
			MinGPUMemory:    "60Gi",
			CacheSize:       "80Gi",
		},
		{
			Name:        "gpt-oss",
			DisplayName: "gpt-oss 20B",
			License:     "apache-2.0",
			Task:        TaskChat,
			ServedNames: []string{"local/gpt-oss"},
			Engine:      EngineAuto,
			Source: Source{
				HuggingFace: &HuggingFaceSource{Repo: "openai/gpt-oss-20b", Revision: "6cee5e81ee83917806bbde320786a8fb61efebee"},
				GGUF:        &GGUFSource{Repo: "ggml-org/gpt-oss-20b-GGUF", File: "gpt-oss-20b-MXFP4.gguf", Revision: "41e8a94d15d62070b36cf4553a0250717ecf46b8"},
			},
			ContextLength:   32768,
			ToolCallParser:  "openai",
			ReasoningParser: "openai_gptoss",
			MinMemory:       "16Gi",
			MinGPUMemory:    "18Gi",
			CacheSize:       "40Gi",
		},
		{
			// phi-4 has no tool-calling format, hence no parser; 16k context
			// is its trained maximum.
			Name:        "phi",
			DisplayName: "Phi-4 14B",
			License:     "mit",
			Task:        TaskChat,
			ServedNames: []string{"local/phi"},
			Engine:      EngineAuto,
			Source: Source{
				HuggingFace: &HuggingFaceSource{Repo: "microsoft/phi-4", Revision: "2db69c1c3e91a05d2c64a3185acfbaf36f744e25"},
				GGUF:        &GGUFSource{Repo: "unsloth/phi-4-GGUF", File: "phi-4-Q4_K_M.gguf", Revision: "5110b7771e8166d5530e73346a15aea096a8cb99"},
			},
			ContextLength: 16384,
			MinMemory:     "14Gi",
			MinGPUMemory:  "37Gi",
			CacheSize:     "40Gi",
		},
	}
}
