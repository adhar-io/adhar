// Package models is the single source of truth for what a platform Model is:
// the fields a model is declared with, the built-in catalog and the named
// presets, the rules a model must satisfy, and the Model XRs the
// `ai/adhar-models` package carries.
//
// The YAML field names of Spec are EXACTLY the `spec.parameters` field names of
// the Model XRD (platform/controlplane/configuration/xrd/model.xrd.yaml), so a
// catalog entry in config.yaml, a Model XR and this struct are one shape.
// TestSpecFieldsMatchTheXRD holds the two together; a field added on one side
// only would be silently dropped (config → XR) or rejected (XR → apiserver).
//
// The package deliberately imports nothing from platform/config: config embeds
// Entry, not the other way round.
package models

// Tasks a Model serves.
const (
	TaskChat      = "chat"
	TaskEmbedding = "embedding"
	TaskRerank    = "rerank"
)

// Engines. EngineAuto resolves in the composition from the cluster's Nodes:
// vLLM when a Ready node of the models pool has a GPU, llama.cpp otherwise.
const (
	EngineAuto     = "auto"
	EngineVLLM     = "vllm"
	EngineLlamaCpp = "llamacpp"
)

// Placements.
const (
	PlacementModelsPool = "models-pool"
	PlacementAny        = "any"
)

const (
	// ServedNamePrefix is the prefix every served name carries; the AI
	// gateway sends `local/*` to self-hosted models.
	ServedNamePrefix = "local/"
	// DefaultServedName is the name the platform default model ALSO answers.
	DefaultServedName = "local/default"
	// Namespace is where platform models live.
	Namespace = "adhar-system"
	// DefaultModel is the built-in catalog entry that answers local/default
	// when the configuration names none.
	DefaultModel = "qwen4"
	// HFTokenSecret / HFTokenKey are the platform Secret (and key) that carry
	// the Hugging Face token gated repositories need. Mounted optional: a
	// model from an ungated repository never needs it.
	HFTokenSecret = "adhar-hf-token"
	HFTokenKey    = "HF_TOKEN"
)

// SecretKeyRef names one key of a Secret in the Model's namespace.
type SecretKeyRef struct {
	Name string `yaml:"name,omitempty" json:"name,omitempty" mapstructure:"name"`
	Key  string `yaml:"key,omitempty" json:"key,omitempty" mapstructure:"key"`
}

// HuggingFaceSource is what vLLM serves: a Hugging Face repository at a
// pinned commit.
type HuggingFaceSource struct {
	Repo     string `yaml:"repo,omitempty" json:"repo,omitempty" mapstructure:"repo"`
	Revision string `yaml:"revision,omitempty" json:"revision,omitempty" mapstructure:"revision"`
	// TokenSecret is the Secret holding a Hugging Face token, for gated
	// repositories. Empty means adhar-hf-token / HF_TOKEN, mounted optional.
	// The token is also used for the GGUF download. Never inline a token.
	TokenSecret *SecretKeyRef `yaml:"tokenSecret,omitempty" json:"tokenSecret,omitempty" mapstructure:"tokenSecret"`
}

// GGUFSource is what llama.cpp serves: one GGUF file (the FIRST shard of a
// split model — the others are derived from its -0000N-of-0000M name) in a
// Hugging Face repository at a pinned commit.
type GGUFSource struct {
	Repo     string `yaml:"repo,omitempty" json:"repo,omitempty" mapstructure:"repo"`
	File     string `yaml:"file,omitempty" json:"file,omitempty" mapstructure:"file"`
	Revision string `yaml:"revision,omitempty" json:"revision,omitempty" mapstructure:"revision"`
}

// Source says where the weights come from, per engine. A model with only a
// huggingface source can only run on vLLM (GPU); with only gguf, only on
// llama.cpp.
type Source struct {
	HuggingFace *HuggingFaceSource `yaml:"huggingface,omitempty" json:"huggingface,omitempty" mapstructure:"huggingface"`
	GGUF        *GGUFSource        `yaml:"gguf,omitempty" json:"gguf,omitempty" mapstructure:"gguf"`
}

// ResourceList is a container resource quantity set.
type ResourceList struct {
	CPU    string `yaml:"cpu,omitempty" json:"cpu,omitempty" mapstructure:"cpu"`
	Memory string `yaml:"memory,omitempty" json:"memory,omitempty" mapstructure:"memory"`
}

// Resources overrides the composition's sizing for the serving container.
type Resources struct {
	Requests *ResourceList `yaml:"requests,omitempty" json:"requests,omitempty" mapstructure:"requests"`
	Limits   *ResourceList `yaml:"limits,omitempty" json:"limits,omitempty" mapstructure:"limits"`
}

// EngineArgs are extra engine flags appended LAST, per engine. They are an
// escape hatch, validated against a denylist (ValidateEngineArgs): never the
// address, the port, the API key, or a flag a first-class field owns.
type EngineArgs struct {
	VLLM     []string `yaml:"vllm,omitempty" json:"vllm,omitempty" mapstructure:"vllm"`
	LlamaCpp []string `yaml:"llamacpp,omitempty" json:"llamacpp,omitempty" mapstructure:"llamacpp"`
}

// Images overrides the engine image per engine (for a model that needs a
// dedicated engine build, as Qwen4 on vLLM does today).
type Images struct {
	VLLM     string `yaml:"vllm,omitempty" json:"vllm,omitempty" mapstructure:"vllm"`
	LlamaCpp string `yaml:"llamacpp,omitempty" json:"llamacpp,omitempty" mapstructure:"llamacpp"`
}

// Spec is one model. Name is the XR's metadata.name (Service model-<name>);
// every other field is a Model XRD spec.parameters field of the same name.
type Spec struct {
	Name string `yaml:"name" json:"name" mapstructure:"name"`

	DisplayName string   `yaml:"displayName,omitempty" json:"displayName,omitempty" mapstructure:"displayName"`
	License     string   `yaml:"license,omitempty" json:"license,omitempty" mapstructure:"license"`
	Task        string   `yaml:"task,omitempty" json:"task,omitempty" mapstructure:"task"`
	ServedNames []string `yaml:"servedNames,omitempty" json:"servedNames,omitempty" mapstructure:"servedNames"`
	Engine      string   `yaml:"engine,omitempty" json:"engine,omitempty" mapstructure:"engine"`
	Source      Source   `yaml:"source,omitempty" json:"source,omitempty" mapstructure:"source"`

	ContextLength int  `yaml:"contextLength,omitempty" json:"contextLength,omitempty" mapstructure:"contextLength"`
	Parallel      int  `yaml:"parallel,omitempty" json:"parallel,omitempty" mapstructure:"parallel"`
	Replicas      int  `yaml:"replicas,omitempty" json:"replicas,omitempty" mapstructure:"replicas"`
	GPUs          *int `yaml:"gpus,omitempty" json:"gpus,omitempty" mapstructure:"gpus"`

	// TrustRemoteCode lets vLLM execute Python from the model repository.
	// Default false; a preset sets it only where the engine requires it.
	TrustRemoteCode bool `yaml:"trustRemoteCode,omitempty" json:"trustRemoteCode,omitempty" mapstructure:"trustRemoteCode"`

	ToolCallParser  string `yaml:"toolCallParser,omitempty" json:"toolCallParser,omitempty" mapstructure:"toolCallParser"`
	ReasoningParser string `yaml:"reasoningParser,omitempty" json:"reasoningParser,omitempty" mapstructure:"reasoningParser"`
	// ChatTemplate is a Jinja chat template (the text, not a path); empty uses
	// the one embedded in the weights.
	ChatTemplate string `yaml:"chatTemplate,omitempty" json:"chatTemplate,omitempty" mapstructure:"chatTemplate"`

	MinMemory    string `yaml:"minMemory,omitempty" json:"minMemory,omitempty" mapstructure:"minMemory"`
	MinGPUMemory string `yaml:"minGPUMemory,omitempty" json:"minGPUMemory,omitempty" mapstructure:"minGPUMemory"`

	CacheSize         string      `yaml:"cacheSize,omitempty" json:"cacheSize,omitempty" mapstructure:"cacheSize"`
	CacheStorageClass string      `yaml:"cacheStorageClass,omitempty" json:"cacheStorageClass,omitempty" mapstructure:"cacheStorageClass"`
	Placement         string      `yaml:"placement,omitempty" json:"placement,omitempty" mapstructure:"placement"`
	Resources         *Resources  `yaml:"resources,omitempty" json:"resources,omitempty" mapstructure:"resources"`
	Images            *Images     `yaml:"images,omitempty" json:"images,omitempty" mapstructure:"images"`
	EngineArgs        *EngineArgs `yaml:"engineArgs,omitempty" json:"engineArgs,omitempty" mapstructure:"engineArgs"`

	// Hierarchy labels a tenant Model carries (platform models leave them
	// empty: the composition labels them plane control).
	Organisation string `yaml:"organisation,omitempty" json:"organisation,omitempty" mapstructure:"organisation"`
	Team         string `yaml:"team,omitempty" json:"team,omitempty" mapstructure:"team"`
	Project      string `yaml:"project,omitempty" json:"project,omitempty" mapstructure:"project"`
	Environment  string `yaml:"environment,omitempty" json:"environment,omitempty" mapstructure:"environment"`
}

// IntPtr is a convenience for Spec.GPUs.
func IntPtr(i int) *int { return &i }
