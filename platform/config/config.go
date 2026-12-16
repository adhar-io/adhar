// Package config loads, validates, saves, and resolves the layered Adhar
// platform configuration (global settings, providers, environment templates,
// and environments) from YAML files and environment variables.
package config

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/models"
)

// Config represents the main Adhar configuration
type Config struct {
	GlobalSettings       GlobalSettingsConfig                  `mapstructure:"globalSettings" json:"globalSettings"`
	Providers            map[string]ConfigProviderConfig       `mapstructure:"providers" json:"providers"`
	EnvironmentTemplates map[string]EnvironmentTemplateConfig  `mapstructure:"environmentTemplates" json:"environmentTemplates"`
	Environments         map[string]EnvironmentConfig          `mapstructure:"environments" json:"environments"`
	ResolvedEnvironments map[string]*ResolvedEnvironmentConfig `json:"resolvedEnvironments,omitempty"`
}

// GlobalSettingsConfig holds global settings
type GlobalSettingsConfig struct {
	AdharContext     string `mapstructure:"adharContext" json:"adharContext"`
	DefaultHost      string `mapstructure:"defaultHost" json:"defaultHost"`
	DefaultHttpPort  int    `mapstructure:"defaultHttpPort" json:"defaultHttpPort"`
	DefaultHttpsPort int    `mapstructure:"defaultHttpsPort" json:"defaultHttpsPort"`
	EnableHAMode     bool   `mapstructure:"enableHAMode" json:"enableHAMode"`
	Email            string `mapstructure:"email" json:"email"`
	// DNSProvider selects the edge DNS backend for external-dns records and
	// cert-manager DNS-01 wildcard certificates. Empty = the environment's
	// cloud provider DNS; "none" disables edge DNS (self-signed TLS);
	// "cloudflare" for on-prem/custom clusters (CLOUDFLARE_API_TOKEN).
	DNSProvider           string `mapstructure:"dnsProvider" json:"dnsProvider,omitempty"`
	ProductionProvider    string `mapstructure:"productionProvider" json:"productionProvider"`
	NonProductionProvider string `mapstructure:"nonProductionProvider" json:"nonProductionProvider"`
	// Batch sizes what batch may hold when Volcano schedules it (batch.go).
	Batch *BatchSettings `mapstructure:"batch" json:"batch,omitempty"`
	// AI is model hosting (self-hosted models, on by default on a cloud) and
	// the external provider kept as a SECONDARY option (ai.go). The external
	// API key never lives here: it comes from ADHAR_AI_LLM_API_KEY or
	// `adhar ai key set`.
	AI *AIConfig `mapstructure:"ai" json:"ai,omitempty" yaml:"ai,omitempty"`
	// SMTP is the platform's outgoing mail server, optional (smtp.go): when
	// set, `adhar up` writes it into Secret adhar-system/adhar-smtp.
	SMTP *SMTPConfig `mapstructure:"smtp" json:"smtp,omitempty" yaml:"smtp,omitempty"`
}

// AIConfig is globalSettings.ai. Resolvers are in ai.go.
type AIConfig struct {
	Models   *AIModelsConfig   `mapstructure:"models" json:"models,omitempty" yaml:"models,omitempty"`
	External *AIExternalConfig `mapstructure:"external" json:"external,omitempty" yaml:"external,omitempty"`
}

// AIModelsConfig is globalSettings.ai.models: the platform's self-hosted models.
type AIModelsConfig struct {
	Enabled        *bool  `mapstructure:"enabled" json:"enabled,omitempty" yaml:"enabled,omitempty"`             // nil = true on cloud, false on kind
	Placement      string `mapstructure:"placement" json:"placement,omitempty" yaml:"placement,omitempty"`       // auto (default) | gpu | cpu
	MachineType    string `mapstructure:"machineType" json:"machineType,omitempty" yaml:"machineType,omitempty"` // CPU pool override
	GPUMachineType string `mapstructure:"gpuMachineType" json:"gpuMachineType,omitempty" yaml:"gpuMachineType,omitempty"`
	// Serve is which requests the platform's own models answer when an
	// external model is keyed (ai.go, AIServe*): auto (default) — every
	// request on a GPU pool, only the background ones (k8sgpt, embeddings,
	// the knowledge reindex) on a CPU pool, where the console and the agents
	// go to the external model; interactive — every request, even on CPU;
	// background — only the background ones, even on GPU.
	Serve string `mapstructure:"serve" json:"serve,omitempty" yaml:"serve,omitempty"`
	// Nodes is the models pool size (0 = the default, 1).
	Nodes int `mapstructure:"nodes" json:"nodes,omitempty" yaml:"nodes,omitempty"`
	// Default is the catalog entry that ALSO answers local/default
	// ("" = qwen4 when listed, else the first chat model).
	Default string `mapstructure:"default" json:"default,omitempty" yaml:"default,omitempty"`
	// Catalog is the models to serve; each item is a built-in name or an
	// object (platform/models.Entry). Empty = the built-in catalog
	// [qwen4, fast, embedding].
	Catalog []models.Entry `mapstructure:"catalog" json:"catalog,omitempty" yaml:"catalog,omitempty"`
}

// AIExternalConfig is globalSettings.ai.external: an external LLM provider,
// the SECONDARY model when self-hosted models are on and the primary when
// they are off. The key is never configuration.
type AIExternalConfig struct {
	Enabled  bool   `mapstructure:"enabled" json:"enabled" yaml:"enabled"`
	Provider string `mapstructure:"provider" json:"provider,omitempty" yaml:"provider,omitempty"` // anthropic|openai|openrouter|openai-compatible
	Model    string `mapstructure:"model" json:"model,omitempty" yaml:"model,omitempty"`
	Endpoint string `mapstructure:"endpoint" json:"endpoint,omitempty" yaml:"endpoint,omitempty"`
}

// ConfigProviderConfig holds provider-specific configuration
type ConfigProviderConfig struct {
	Type    string `mapstructure:"type" json:"type"`
	Region  string `mapstructure:"region" json:"region"`
	Primary bool   `mapstructure:"primary" json:"primary"`

	// Common authentication fields
	CredentialsFile string `mapstructure:"credentials_file" json:"credentialsFile"`
	UseEnvironment  bool   `mapstructure:"useEnvironment" json:"useEnvironment"`

	// ClusterMode is how this provider's clusters come into being: "compute"
	// (kubeadm on raw instances, the default), "managed" (the cloud's hosted
	// Kubernetes) or "provided" (the cluster already exists; the platform only
	// installs itself onto it and never creates or deletes it).
	//
	// It MUST be carried into the provider map below. It was a provider-level
	// key in every example config while this struct had no field for it, so
	// mapstructure dropped it and every provider parsed the default — a file
	// that plainly said `clusterMode: managed` quietly built kubeadm on raw
	// compute.
	ClusterMode string `mapstructure:"clusterMode" json:"clusterMode,omitempty"`

	// Kubeconfig and KubeContext locate the EXISTING cluster in
	// `clusterMode: provided`. Both are optional: the path falls back to
	// $KUBECONFIG and then ~/.kube/config, and an empty context means the
	// file's current one. Ignored in the other two modes, where the platform
	// creates the cluster and writes its own kubeconfig.
	Kubeconfig  string `mapstructure:"kubeconfig" json:"kubeconfig,omitempty"`
	KubeContext string `mapstructure:"kubeContext" json:"kubeContext,omitempty"`

	// Edge and EdgeAddresses say how a PROVIDED cluster's platform edge is
	// reached: "loadBalancer" (the default: the cluster gives a LoadBalancer
	// Service an address) or "hostNetwork" (Envoy binds :80/:443 on every node,
	// for a cluster with no load-balancer implementation), and in that mode the
	// PUBLIC addresses DNS should point at (default: the nodes' ExternalIPs).
	// Fields of their own because a key with no field is dropped by
	// mapstructure, which is how `clusterMode` was once read as the default.
	Edge          string   `mapstructure:"edge" json:"edge,omitempty"`
	EdgeAddresses []string `mapstructure:"edgeAddresses" json:"edgeAddresses,omitempty"`

	// VPCConfig is the provider-level network block (`vpcConfig: {cidr,
	// subnetCidrs}`) the AWS configs carry. It had no field here, so mapstructure
	// dropped it and the AWS provider built its hardcoded network whatever the
	// file said; it now reaches the provider through ToProviderMap.
	VPCConfig map[string]interface{} `mapstructure:"vpcConfig" json:"vpcConfig,omitempty"`

	// AWS authentication
	AccessKeyID     string `mapstructure:"accessKeyId" json:"accessKeyId"`
	SecretAccessKey string `mapstructure:"secretAccessKey" json:"secretAccessKey"`
	SessionToken    string `mapstructure:"sessionToken" json:"sessionToken"`
	Profile         string `mapstructure:"profile" json:"profile"`
	UseInstanceRole bool   `mapstructure:"useInstanceRole" json:"useInstanceRole"`

	// Azure authentication
	ClientID     string `mapstructure:"clientId" json:"clientId"`
	ClientSecret string `mapstructure:"clientSecret" json:"clientSecret"`
	// ClientSecretFile reads the secret from a file instead of this field or the
	// environment. A path is safe to keep in a config file; a secret is not.
	ClientSecretFile   string `mapstructure:"clientSecretFile" json:"clientSecretFile"`
	TenantID           string `mapstructure:"tenantId" json:"tenantId"`
	CertificatePath    string `mapstructure:"certificatePath" json:"certificatePath"`
	UseManagedIdentity bool   `mapstructure:"useManagedIdentity" json:"useManagedIdentity"`
	UseAzureCLI        bool   `mapstructure:"useAzureCLI" json:"useAzureCLI"`

	// GCP authentication
	ProjectID                 string `mapstructure:"projectId" json:"projectId"`
	ServiceAccountKeyFile     string `mapstructure:"serviceAccountKeyFile" json:"serviceAccountKeyFile"`
	ServiceAccountKey         string `mapstructure:"serviceAccountKey" json:"serviceAccountKey"`
	ImpersonateServiceAccount string `mapstructure:"impersonateServiceAccount" json:"impersonateServiceAccount"`
	UseApplicationDefault     bool   `mapstructure:"useApplicationDefault" json:"useApplicationDefault"`
	UseComputeMetadata        bool   `mapstructure:"useComputeMetadata" json:"useComputeMetadata"`

	// DigitalOcean & Civo authentication (both use token)
	Token string `mapstructure:"token" json:"token"`

	Config map[string]interface{} `mapstructure:"config" json:"config"`
}

// EnvironmentConfig holds environment-specific configuration
type EnvironmentConfig struct {
	Type          string                   `mapstructure:"type" json:"type"`
	Provider      string                   `mapstructure:"provider" json:"provider,omitempty"`
	Region        string                   `mapstructure:"region" json:"region,omitempty"`
	Template      string                   `mapstructure:"template" json:"template"`
	ClusterConfig []KeyValueConfig         `mapstructure:"clusterConfig" json:"clusterConfig"`
	CoreServices  map[string]ServiceConfig `mapstructure:"coreServices" json:"coreServices,omitempty"`
	Addons        []AddonConfig            `mapstructure:"addons" json:"addons,omitempty"`
	// Autoscaling turns the environment's worker count into a range instead of
	// a fixed `nodeCount`: the cluster is created with nodeCount workers and
	// the adhar-controlplane node autoscaler grows/shrinks it between min and max.
	Autoscaling *AutoscalingConfig `mapstructure:"autoscaling" json:"autoscaling,omitempty"`
	// NodeGroups adds node groups BESIDES the primary `workers` group (which
	// clusterConfig `machineType`/`nodeSize` and `nodeCount` describe) — a GPU
	// or high-memory pool, say. When set it replaces the template's list.
	NodeGroups []NodeGroupConfig `mapstructure:"nodeGroups" json:"nodeGroups,omitempty"`
	// BatchPool gives the environment's cluster a batch node pool (design 0025
	// D14): a tainted node group only batch runs use, grown by batch demand.
	// When set it replaces the template's.
	BatchPool *BatchPoolConfig `mapstructure:"batchPool" json:"batchPool,omitempty"`
	// Isolation decides what this environment physically IS:
	//
	//   namespace (default) — a namespace on the one shared platform cluster.
	//   cluster             — a cluster of its own, with its own platform.
	//
	// Namespace is the default because it is what most teams want and what the
	// cost allows: declaring dev/test/prod used to mean three clusters, three
	// platform installs and three bills, and on a default cloud quota it simply
	// did not fit (GCP's CPUS_ALL_REGIONS is 64, and one production cluster is
	// ~40). A namespace environment costs a namespace.
	//
	// Promote a single environment to its own cluster when it genuinely needs
	// hard isolation — a separate API server, separate etcd, separate blast
	// radius — which is usually prod and nothing else.
	Isolation string `mapstructure:"isolation" json:"isolation,omitempty"`
}

// Environment isolation modes. See EnvironmentConfig.Isolation.
const (
	// EnvironmentIsolationNamespace puts the environment in a namespace on the
	// shared platform cluster. The default.
	EnvironmentIsolationNamespace = "namespace"
	// EnvironmentIsolationCluster gives the environment a cluster of its own.
	EnvironmentIsolationCluster = "cluster"
)

// EnvironmentTemplateConfig holds environment template configuration
type EnvironmentTemplateConfig struct {
	ClusterConfig []KeyValueConfig         `mapstructure:"clusterConfig" json:"clusterConfig"`
	CoreServices  map[string]ServiceConfig `mapstructure:"coreServices" json:"coreServices"`
	Addons        []AddonConfig            `mapstructure:"addons" json:"addons,omitempty"`
	// Autoscaling is the default for every environment using this template;
	// an environment's own block wins.
	Autoscaling *AutoscalingConfig `mapstructure:"autoscaling" json:"autoscaling,omitempty"`
	// NodeGroups is the default list of additional node groups; an
	// environment's own list replaces it.
	NodeGroups []NodeGroupConfig `mapstructure:"nodeGroups" json:"nodeGroups,omitempty"`
	// BatchPool is the default batch node pool; an environment's own replaces it.
	BatchPool *BatchPoolConfig `mapstructure:"batchPool" json:"batchPool,omitempty"`
}

// BatchPoolConfig is a batch node pool (design 0025 D14, Phase 4): the node
// group BatchNodeGroupName whose nodes register with the label
// adhar.io/node-pool=batch and the taint adhar.io/batch=true:NoSchedule. Nothing
// but a batch run is placed there: core/adhar-batch's adhar-batch-node-pool
// policy gives batch run pods the toleration and a PREFERRED affinity while a
// pool node exists, so every BatchJob moves onto the pool with no definition
// change, and still runs on the general workers when the pool is full.
//
// The node autoscaler grows the pool for batch demand that may buy nodes (a
// prod run with scaleUp: true, or its Volcano gang) and never for anything
// else, and retires idle pool nodes down to MinNodes. The pool is autoscaled
// only when the environment's autoscaling is enabled; otherwise it stays at
// MinNodes.
type BatchPoolConfig struct {
	// MachineType is the pool's instance type / VM size / droplet slug. Empty =
	// the provider's worker default.
	MachineType string `mapstructure:"machineType" json:"machineType,omitempty"`
	// MinNodes is the pool's floor and the count it is created with: at least
	// 1. A pool at zero would not EXIST, and the policy that sends batch runs to
	// it keys on a pool node existing when the run's pod is admitted: a run
	// admitted while the pool was empty carries no toleration and could never
	// use the node its own demand bought.
	MinNodes int32 `mapstructure:"minNodes" json:"minNodes"`
	// MaxNodes is the pool's spend ceiling, at least MinNodes.
	MaxNodes int32 `mapstructure:"maxNodes" json:"maxNodes"`
}

// BatchNodeGroupName is the batch pool's node group. Reserved: compute-mode
// workers are recognised as pool nodes by the `-batch-<n>` suffix of their
// machine names (platform/providers.WorkerRegistration), so nodeGroups may not
// name a group `batch`.
const BatchNodeGroupName = globals.BatchNodeGroupName

// BatchPoolNodeGroup is the pool as the node group every provider builds: the
// pool's label and taint, MinNodes nodes to start with. ok is false for nil.
func (b *BatchPoolConfig) BatchPoolNodeGroup() (NodeGroupConfig, bool) {
	if b == nil {
		return NodeGroupConfig{}, false
	}
	count := int(b.MinNodes)
	if count < 1 {
		count = 1
	}
	return NodeGroupConfig{
		Name:        BatchNodeGroupName,
		MachineType: b.MachineType,
		Count:       count,
		Labels:      map[string]string{globals.BatchNodePoolLabel: globals.BatchNodePoolValue},
		Taints:      []TaintConfig{{Key: globals.BatchNodePoolTaintKey, Value: globals.BatchNodePoolTaintValue, Effect: "NoSchedule"}},
	}, true
}

// PrimaryNodeGroupName is the node group every cluster has. Its size and count
// come from clusterConfig (`machineType`/`nodeSize`, `nodeCount`) and the
// `autoscaling` block, so `nodeGroups` may not redefine it — two places saying
// the same thing is how they come to disagree.
const PrimaryNodeGroupName = "workers"

// NodeGroupConfig is one additional node group: its own machine type, count,
// labels and taints. The OS disk, image and network are the provider's.
type NodeGroupConfig struct {
	// Name is a DNS-1123 label, at most 20 characters (it becomes part of every
	// VM name, and AKS pool names allow 12 after normalisation).
	Name string `mapstructure:"name" json:"name"`
	// MachineType is the group's instance type / VM size / droplet slug.
	// Empty = the provider's worker default (providers.<name>.config
	// workerMachineType, else the built-in default).
	MachineType string `mapstructure:"machineType" json:"machineType,omitempty"`
	// Count is how many nodes the group starts with (at least 1).
	Count int `mapstructure:"count" json:"count"`
	// Labels and Taints are applied by managed node pools (EKS, AKS, GKE,
	// DOKS, Civo). In compute mode they are recorded on the spec but kubeadm
	// joins do not yet apply them; label/taint those nodes after `adhar up`.
	Labels map[string]string `mapstructure:"labels" json:"labels,omitempty"`
	Taints []TaintConfig     `mapstructure:"taints" json:"taints,omitempty"`
}

// TaintConfig is a Kubernetes node taint.
type TaintConfig struct {
	Key    string `mapstructure:"key" json:"key"`
	Value  string `mapstructure:"value" json:"value,omitempty"`
	Effect string `mapstructure:"effect" json:"effect"`
}

// AutoscalingConfig is the config.yaml form of the node autoscaler settings
// (api/v1alpha1.AutoscalingSpec). Durations are strings here because that is
// what a YAML file naturally carries ("10m"); they are parsed when the
// AdharPlatform resource is built.
type AutoscalingConfig struct {
	Enabled    bool  `mapstructure:"enabled" json:"enabled"`
	MinWorkers int32 `mapstructure:"minWorkers" json:"minWorkers,omitempty"`
	MaxWorkers int32 `mapstructure:"maxWorkers" json:"maxWorkers,omitempty"`
	// NodeGroup is the provider node group to scale (default "workers").
	NodeGroup string `mapstructure:"nodeGroup" json:"nodeGroup,omitempty"`
	// ScaleDownUtilizationThreshold is a percentage ("50%") or fraction.
	ScaleDownUtilizationThreshold string `mapstructure:"scaleDownUtilizationThreshold" json:"scaleDownUtilizationThreshold,omitempty"`
	// ScaleDownDelay is a Go duration ("10m").
	ScaleDownDelay string `mapstructure:"scaleDownDelay" json:"scaleDownDelay,omitempty"`
	// ScaleUpCooldown is a Go duration ("3m").
	ScaleUpCooldown string `mapstructure:"scaleUpCooldown" json:"scaleUpCooldown,omitempty"`
}

// KeyValueConfig holds key-value configuration pairs
type KeyValueConfig struct {
	Key   string `mapstructure:"key" json:"key"`
	Value string `mapstructure:"value" json:"value"`
}

// ServiceConfig holds service configuration
type ServiceConfig struct {
	Chart  ChartConfig      `mapstructure:"chart" json:"chart"`
	Values []KeyValueConfig `mapstructure:"values" json:"values,omitempty"`
}

// ChartConfig holds Helm chart configuration
type ChartConfig struct {
	RepoURL string `mapstructure:"repoURL" json:"repoURL"`
	Name    string `mapstructure:"name" json:"name"`
	Version string `mapstructure:"version" json:"version"`
}

// AddonConfig holds addon configuration
type AddonConfig struct {
	Name            string           `mapstructure:"name" json:"name"`
	Chart           ChartConfig      `mapstructure:"chart" json:"chart"`
	TargetNamespace string           `mapstructure:"targetNamespace" json:"targetNamespace,omitempty"`
	CreateNamespace bool             `mapstructure:"createNamespace" json:"createNamespace,omitempty"`
	Values          []KeyValueConfig `mapstructure:"values" json:"values,omitempty"`
}

// ResolvedEnvironmentConfig holds a resolved environment configuration
type ResolvedEnvironmentConfig struct {
	Name                  string                `json:"name"`
	ResolvedProvider      string                `json:"resolvedProvider"`
	ResolvedRegion        string                `json:"resolvedRegion"`
	ResolvedType          string                `json:"resolvedType"`
	ResolvedClusterConfig []KeyValueConfig      `json:"resolvedClusterConfig"`
	ResolvedCoreServices  *ResolvedCoreServices `json:"resolvedCoreServices,omitempty"`
	ResolvedAddons        []AddonConfig         `json:"resolvedAddons,omitempty"`
	GlobalSettings        *GlobalSettings       `json:"globalSettings,omitempty"`
	// Autoscaling is the environment's node autoscaler configuration, resolved
	// from the environment block with the template as fallback.
	Autoscaling *AutoscalingConfig `json:"autoscaling,omitempty"`
	// NodeGroups are the additional node groups, from the environment or else
	// its template.
	NodeGroups []NodeGroupConfig `json:"nodeGroups,omitempty"`
	// BatchPool is the batch node pool, from the environment or else its
	// template; nil when neither declares one.
	BatchPool *BatchPoolConfig `json:"batchPool,omitempty"`
	// ResolvedIsolation is `namespace` or `cluster`, defaulted and validated.
	ResolvedIsolation string `json:"resolvedIsolation"`
	// ProviderConfig is the full provider block from `providers.<name>` for the
	// resolved provider. Without it the provisioning path only sees region +
	// cluster-config key/values, silently dropping credentials (token) and the
	// provider's nested `config:` section.
	ProviderConfig *ConfigProviderConfig `json:"providerConfig,omitempty"`
}

// ResolvedCoreServices holds resolved core service configurations
type ResolvedCoreServices struct {
	ArgoCD  *ServiceConfig `json:"argocd,omitempty"`
	Gitea   *ServiceConfig `json:"gitea,omitempty"`
	Gateway *ServiceConfig `json:"gateway,omitempty"`
	Cilium  *ServiceConfig `json:"cilium,omitempty"`
}

// GlobalSettings holds global platform settings
type GlobalSettings struct {
	AdharContext string `json:"adharContext"`
	DefaultHost  string `json:"defaultHost"`
	EnableHAMode bool   `json:"enableHAMode"`
	Email        string `json:"email"`
	// DNSProvider selects the DNS backend used by external-dns (record
	// publication) and cert-manager (DNS-01 wildcard certificates) for the
	// platform edge. Empty = derive from the cloud provider of the environment
	// (each cloud's own DNS: DigitalOcean DNS, Route53, Cloud DNS, Azure DNS,
	// Civo DNS); "none" disables edge DNS/ACME (self-signed TLS, no records);
	// "cloudflare" uses Cloudflare (token from CLOUDFLARE_API_TOKEN) — the
	// usual choice for on-prem/custom clusters.
	DNSProvider string `json:"dnsProvider,omitempty"`
	// Batch is globalSettings.batch (batch.go).
	Batch *BatchSettings `json:"batch,omitempty"`
	// AI is globalSettings.ai (ai.go).
	AI *AIConfig `json:"ai,omitempty"`
}

// ClusterConfig represents a key-value cluster configuration
type ClusterConfig struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Environment type constants
const (
	EnvironmentTypeProduction    = "production"
	EnvironmentTypeNonProduction = "non-production"
)

// LoadConfig loads configuration from file and environment variables
func LoadConfig(configFile string) (*Config, error) {
	v := viper.New()

	// Set default values
	setDefaults(v)

	// Set config file path
	if configFile != "" {
		v.SetConfigFile(configFile)
	} else {
		// Look for config in standard locations
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("failed to get user home directory: %w", err)
		}

		v.SetConfigName("config")
		v.SetConfigType("yaml")
		v.AddConfigPath(".")
		v.AddConfigPath(filepath.Join(home, ".adhar"))
		v.AddConfigPath(home)
	}

	// Environment variable settings
	v.SetEnvPrefix("ADHAR")
	v.AutomaticEnv()

	// Try to read config file
	configFound := true
	if err := v.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); ok {
			configFound = false
		} else {
			return nil, fmt.Errorf("failed to read config file: %w", err)
		}
	}

	// Unmarshal to struct
	var config Config
	if err := v.Unmarshal(&config, configDecodeHooks()); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}

	// If no config file found and no providers configured, set up Kind as default
	if !configFound && len(config.Providers) == 0 {
		config = getDefaultKindConfig()
	}

	// Validate through the package-level ValidateConfig, NOT the SchemaValidator
	// directly: that wrapper adds the structural checks the JSON schema cannot
	// express, and calling past it meant `adhar config validate` (which loads the
	// file) applied weaker rules than `adhar config create`/`set` (which call the
	// wrapper). A config with no environments passed validation on the one path
	// that operators actually use to check a file.
	if err := ValidateConfig(&config); err != nil {
		return nil, fmt.Errorf("configuration validation failed: %w", err)
	}

	// Validate provider configuration
	if err := validateProviderConfig(&config); err != nil {
		return nil, err
	}

	return &config, nil
}

// setDefaults sets default configuration values
func setDefaults(v *viper.Viper) {
	// Global defaults
	v.SetDefault("globalSettings.adharContext", "adhar-mgmt")
	v.SetDefault("globalSettings.defaultHost", "platform.adhar.io")
	v.SetDefault("globalSettings.defaultHttpPort", 80)
	v.SetDefault("globalSettings.defaultHttpsPort", 8443)
	v.SetDefault("globalSettings.enableHAMode", false)
	v.SetDefault("globalSettings.email", "admin@adhar.io")

	// Provider defaults
	v.SetDefault("providers.kind.type", "kind")
	v.SetDefault("providers.kind.region", "local")
	v.SetDefault("providers.kind.config.kind_path", "kind")
	v.SetDefault("providers.kind.config.kubectl_path", "kubectl")
}

// configDecodeHooks are the decode hooks every config load uses:
// models.EntryDecodeHook reads a catalog item written as a bare name or as an
// object; the other two are viper's own defaults, kept.
func configDecodeHooks() viper.DecoderConfigOption {
	return viper.DecodeHook(mapstructure.ComposeDecodeHookFunc(
		models.EntryDecodeHook,
		mapstructure.StringToTimeDurationHookFunc(),
		mapstructure.StringToSliceHookFunc(","),
	))
}

// SaveConfig saves the configuration to file
func SaveConfig(config *Config, configFile string) error {
	v := viper.New()

	if configFile == "" {
		configFile = "./config.yaml"
	}

	v.SetConfigFile(configFile)
	v.SetConfigType("yaml")

	// Create directory if it doesn't exist
	dir := filepath.Dir(configFile)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}

	// Set values from config struct
	if err := setConfigValues(v, config); err != nil {
		return fmt.Errorf("failed to set config values: %w", err)
	}

	// Write config file
	if err := v.WriteConfig(); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}

	return nil
}

// setConfigValues sets viper values from config struct
func setConfigValues(v *viper.Viper, config *Config) error {
	v.Set("globalSettings", config.GlobalSettings)
	v.Set("providers", config.Providers)
	v.Set("environmentTemplates", config.EnvironmentTemplates)
	v.Set("environments", config.Environments)

	return nil
}

// InitConfig initializes a new configuration file with defaults
func InitConfig(configFile string) error {
	config := getDefaultKindConfig()

	if configFile == "" {
		configFile = "./config.yaml"
	}

	return SaveConfig(&config, configFile)
}

// GetConfigPath returns the default config file path
func GetConfigPath() string {
	// First check if config.yaml exists in current directory
	if _, err := os.Stat("./config.yaml"); err == nil {
		return "./config.yaml"
	}

	// Then check home directory
	home, err := os.UserHomeDir()
	if err != nil {
		return "./config.yaml"
	}

	// Check home/.adhar/config.yaml (legacy location)
	legacyPath := filepath.Join(home, ".adhar", "config.yaml")
	if _, err := os.Stat(legacyPath); err == nil {
		return legacyPath
	}

	// Default to current directory
	return "./config.yaml"
}

// validateProviderConfig validates provider configuration for primary provider rules
func validateProviderConfig(config *Config) error {
	if len(config.Providers) == 0 {
		return fmt.Errorf("at least one provider must be configured")
	}

	// Count primary providers
	primaryProviders := []string{}
	for name, provider := range config.Providers {
		if provider.Primary {
			primaryProviders = append(primaryProviders, name)
		}
	}

	// Validation rules based on number of providers and primary designation
	providerCount := len(config.Providers)
	primaryCount := len(primaryProviders)

	switch {
	case providerCount == 1:
		// If only one provider, it's automatically used for everything
		// No validation needed - single provider handles both management and workloads

	case providerCount == 2:
		// If exactly 2 providers, one must be marked as primary for management cluster
		if primaryCount == 0 {
			return fmt.Errorf("when configuring 2 providers, one must be marked as 'primary: true' for management cluster provisioning")
		}
		if primaryCount > 1 {
			return fmt.Errorf("only one provider can be marked as primary, found %d primary providers: %v", primaryCount, primaryProviders)
		}

	case providerCount > 2:
		// More than 2 providers is not allowed according to requirements
		providerNames := make([]string, 0, len(config.Providers))
		for name := range config.Providers {
			providerNames = append(providerNames, name)
		}
		return fmt.Errorf("maximum of 2 providers allowed, found %d providers: %v", providerCount, providerNames)

	default:
		// This shouldn't happen since we check for len > 0 above, but for completeness
		return fmt.Errorf("unexpected provider configuration state")
	}

	return nil
}

// ValidateConfig validates the configuration (legacy function for compatibility)
func ValidateConfig(config *Config) error {
	// Use the new schema validator
	validator := NewSchemaValidator()
	if err := validator.ValidateConfig(config); err != nil {
		return err
	}

	// A configuration with no environments is not a configuration: there is
	// nothing for `adhar up` to provision and nothing for `--env` to name.
	//
	// This is a STRUCTURAL check rather than a schema one because the schema
	// cannot see the failure that motivated it. Viper stops reading at a YAML
	// document-end marker (`...`) and returns what it had so far, silently — so a
	// file whose `environments:` block sat after a stray marker loaded as a config
	// with zero environments, and `adhar config validate` reported
	// "Configuration is valid" for a file that Go's and Python's YAML parsers both
	// refuse outright. Caught on 2026-10-03 while generating dev/test/prod blocks:
	// the generator emitted `...` after each value, and nothing noticed.
	//
	// Any truncation severe enough to lose the environments now fails here.
	if len(config.Environments) == 0 {
		return fmt.Errorf("no environments are defined: declare at least one under `environments:` " +
			"(a stray YAML document-end marker `...` earlier in the file will also cause this, " +
			"because the parser stops reading there and returns only what preceded it)")
	}

	// Isolation is checked HERE as well as in resolveEnvironment, because those
	// run at different times: resolution happens during provisioning, while this
	// is what `adhar config validate` actually calls. Without it a typo like
	// `isolation: cluster-ish` validated clean and then silently behaved as a
	// namespace — handing someone a shared cluster when they had asked for a
	// dedicated one, which they would discover only when dev reached prod.
	// The JSON schema declares the enum too, but its `additionalProperties`/enum
	// constraints are not enforced by the validator in use, so the schema alone
	// is documentation rather than a gate.
	for name, env := range config.Environments {
		switch env.Isolation {
		case "", EnvironmentIsolationNamespace, EnvironmentIsolationCluster:
		default:
			return fmt.Errorf("environment %s: isolation must be %q or %q, got %q",
				name, EnvironmentIsolationNamespace, EnvironmentIsolationCluster, env.Isolation)
		}
	}
	return nil
}

// getDefaultKindConfig returns a default configuration with Kind provider for local development
func getDefaultKindConfig() Config {
	return Config{
		GlobalSettings: GlobalSettingsConfig{
			AdharContext:     "adhar-mgmt",
			DefaultHost:      "platform.adhar.io",
			DefaultHttpPort:  80,
			DefaultHttpsPort: 8443,
			EnableHAMode:     false,
			Email:            "admin@adhar.io",
		},
		Providers: map[string]ConfigProviderConfig{
			"kind": {
				Type:    "kind",
				Region:  "local",
				Primary: true,
				Config: map[string]interface{}{
					"kind_path":    "kind",
					"kubectl_path": "kubectl",
					"registry": map[string]interface{}{
						"enabled": false,
						"name":    "kind-registry",
						"port":    5001,
					},
					"cluster_config": map[string]interface{}{
						"api_version": "kind.x-k8s.io/v1alpha4",
						"kind":        "Cluster",
						"networking": map[string]interface{}{
							"disable_default_cni": false,
							"kube_proxy_mode":     "iptables",
						},
						"nodes": []map[string]interface{}{
							{
								"role": "control-plane",
								"extra_port_mappings": []map[string]interface{}{
									{"container_port": 80, "host_port": 8080},
									{"container_port": 443, "host_port": 8443},
								},
							},
							{"role": "worker"},
						},
					},
				},
			},
		},
		EnvironmentTemplates: map[string]EnvironmentTemplateConfig{
			"development-defaults": {
				ClusterConfig: []KeyValueConfig{
					{Key: "autoScale", Value: "true"},
					{Key: "minNodes", Value: "1"},
					{Key: "maxNodes", Value: "3"},
				},
				CoreServices: map[string]ServiceConfig{},
			},
		},
		Environments: map[string]EnvironmentConfig{
			"dev": {
				Type:     "non-production",
				Template: "development-defaults",
				ClusterConfig: []KeyValueConfig{
					{Key: "name", Value: "adhar-dev"},
					{Key: "nodeCount", Value: "1"},
				},
			},
		},
	}
}

// GetPrimaryProvider returns the name of the primary provider for management cluster
func (c *Config) GetPrimaryProvider() (string, error) {
	if len(c.Providers) == 0 {
		return "", fmt.Errorf("no providers configured")
	}

	// If only one provider, it's the primary
	if len(c.Providers) == 1 {
		for name := range c.Providers {
			return name, nil
		}
	}

	// If multiple providers, find the one marked as primary
	for name, provider := range c.Providers {
		if provider.Primary {
			return name, nil
		}
	}

	return "", fmt.Errorf("no primary provider found in multi-provider configuration")
}

// GetWorkloadProvider returns the name of the provider for development workloads
func (c *Config) GetWorkloadProvider() (string, error) {
	if len(c.Providers) == 0 {
		return "", fmt.Errorf("no providers configured")
	}

	// If only one provider, it handles both management and workloads
	if len(c.Providers) == 1 {
		for name := range c.Providers {
			return name, nil
		}
	}

	// If two providers, return the non-primary one for workloads
	primaryProvider, err := c.GetPrimaryProvider()
	if err != nil {
		return "", err
	}

	for name := range c.Providers {
		if name != primaryProvider {
			return name, nil
		}
	}

	return "", fmt.Errorf("unable to determine workload provider")
}

// IsManagementProvider checks if the given provider is designated for management cluster
func (c *Config) IsManagementProvider(providerName string) bool {
	primaryProvider, err := c.GetPrimaryProvider()
	if err != nil {
		return false
	}
	return providerName == primaryProvider
}

// ResolveEnvironments resolves all environment configurations by applying templates
func (c *Config) ResolveEnvironments() error {
	if c.ResolvedEnvironments == nil {
		c.ResolvedEnvironments = make(map[string]*ResolvedEnvironmentConfig)
	}

	for envName, envConfig := range c.Environments {
		resolved, err := c.resolveEnvironment(envName, envConfig)
		if err != nil {
			return fmt.Errorf("failed to resolve environment %s: %w", envName, err)
		}
		c.ResolvedEnvironments[envName] = resolved
	}

	return nil
}

// resolveEnvironment resolves a single environment configuration
func (c *Config) resolveEnvironment(envName string, envConfig EnvironmentConfig) (*ResolvedEnvironmentConfig, error) {
	resolved := &ResolvedEnvironmentConfig{
		Name: envName,
	}

	// Isolation: default to a namespace on the shared cluster. An unknown value
	// is rejected rather than silently treated as the default — "isolaton:
	// cluster" quietly meaning "namespace" would hand someone a shared cluster
	// when they asked for a dedicated one, and they would not find out until
	// something in dev reached prod.
	switch envConfig.Isolation {
	case "":
		resolved.ResolvedIsolation = EnvironmentIsolationNamespace
	case EnvironmentIsolationNamespace, EnvironmentIsolationCluster:
		resolved.ResolvedIsolation = envConfig.Isolation
	default:
		return nil, fmt.Errorf("environment %s: isolation must be %q or %q, got %q",
			envName, EnvironmentIsolationNamespace, EnvironmentIsolationCluster, envConfig.Isolation)
	}

	// Resolve provider - explicit > primary > first available
	resolved.ResolvedProvider = envConfig.Provider
	if resolved.ResolvedProvider == "" {
		// Try primary provider first
		for name, prov := range c.Providers {
			if prov.Primary {
				resolved.ResolvedProvider = name
				break
			}
		}
		// Fallback to first available
		if resolved.ResolvedProvider == "" {
			for name := range c.Providers {
				resolved.ResolvedProvider = name
				break
			}
		}
	}

	// Carry the resolved provider's full block (credentials + nested config)
	// so provisioning can construct the provider exactly as `cluster create`
	// does from the top-level providers section.
	if providerCfg, exists := c.Providers[resolved.ResolvedProvider]; exists {
		pc := providerCfg
		resolved.ProviderConfig = &pc
	}

	// Resolve region
	resolved.ResolvedRegion = envConfig.Region
	if resolved.ResolvedRegion == "" {
		if provider, exists := c.Providers[resolved.ResolvedProvider]; exists {
			resolved.ResolvedRegion = provider.Region
		}
	}

	// Resolve type
	resolved.ResolvedType = envConfig.Type
	if resolved.ResolvedType == "" {
		resolved.ResolvedType = EnvironmentTypeNonProduction
	}

	// Resolve cluster config by merging template and environment-specific config
	resolved.ResolvedClusterConfig = append([]KeyValueConfig{}, envConfig.ClusterConfig...)

	// Apply template if specified
	if envConfig.Template != "" {
		if template, exists := c.EnvironmentTemplates[envConfig.Template]; exists {
			// Prepend template cluster config (environment-specific config takes precedence)
			templateConfig := make([]KeyValueConfig, len(template.ClusterConfig))
			copy(templateConfig, template.ClusterConfig)
			resolved.ResolvedClusterConfig = append(templateConfig, resolved.ResolvedClusterConfig...)
		}
	}

	// Resolve core services
	resolved.ResolvedCoreServices = &ResolvedCoreServices{}
	if envConfig.CoreServices != nil {
		if argocd, exists := envConfig.CoreServices["argocd"]; exists {
			resolved.ResolvedCoreServices.ArgoCD = &argocd
		}
		if gitea, exists := envConfig.CoreServices["gitea"]; exists {
			resolved.ResolvedCoreServices.Gitea = &gitea
		}
		if gateway, exists := envConfig.CoreServices["gateway"]; exists {
			resolved.ResolvedCoreServices.Gateway = &gateway
		}
		if cilium, exists := envConfig.CoreServices["cilium"]; exists {
			resolved.ResolvedCoreServices.Cilium = &cilium
		}
	}

	// Apply template core services if specified
	if envConfig.Template != "" {
		if template, exists := c.EnvironmentTemplates[envConfig.Template]; exists {
			// Apply template core services if not already specified in environment
			if resolved.ResolvedCoreServices.ArgoCD == nil {
				if argocd, exists := template.CoreServices["argocd"]; exists {
					resolved.ResolvedCoreServices.ArgoCD = &argocd
				}
			}
			if resolved.ResolvedCoreServices.Gitea == nil {
				if gitea, exists := template.CoreServices["gitea"]; exists {
					resolved.ResolvedCoreServices.Gitea = &gitea
				}
			}
			if resolved.ResolvedCoreServices.Gateway == nil {
				if gateway, exists := template.CoreServices["gateway"]; exists {
					resolved.ResolvedCoreServices.Gateway = &gateway
				}
			}
			if resolved.ResolvedCoreServices.Cilium == nil {
				if cilium, exists := template.CoreServices["cilium"]; exists {
					resolved.ResolvedCoreServices.Cilium = &cilium
				}
			}
		}
	}

	// Resolve addons
	resolved.ResolvedAddons = append([]AddonConfig{}, envConfig.Addons...)

	// Apply template addons if specified
	if envConfig.Template != "" {
		if template, exists := c.EnvironmentTemplates[envConfig.Template]; exists {
			// Prepend template addons (environment-specific addons take precedence)
			templateAddons := make([]AddonConfig, len(template.Addons))
			copy(templateAddons, template.Addons)
			resolved.ResolvedAddons = append(templateAddons, resolved.ResolvedAddons...)
		}
	}

	// Resolve autoscaling: environment first, template as the default.
	resolved.Autoscaling = envConfig.Autoscaling
	if resolved.Autoscaling == nil && envConfig.Template != "" {
		if template, exists := c.EnvironmentTemplates[envConfig.Template]; exists {
			resolved.Autoscaling = template.Autoscaling
		}
	}

	// Resolve additional node groups the same way: the environment's list
	// replaces the template's (a list cannot be merged meaningfully).
	resolved.NodeGroups = envConfig.NodeGroups
	if len(resolved.NodeGroups) == 0 && envConfig.Template != "" {
		if template, exists := c.EnvironmentTemplates[envConfig.Template]; exists {
			resolved.NodeGroups = template.NodeGroups
		}
	}
	resolved.BatchPool = envConfig.BatchPool
	if resolved.BatchPool == nil && envConfig.Template != "" {
		if template, exists := c.EnvironmentTemplates[envConfig.Template]; exists {
			resolved.BatchPool = template.BatchPool
		}
	}

	// Set global settings
	resolved.GlobalSettings = &GlobalSettings{
		AdharContext: c.GlobalSettings.AdharContext,
		DefaultHost:  c.GlobalSettings.DefaultHost,
		EnableHAMode: c.GlobalSettings.EnableHAMode,
		Email:        c.GlobalSettings.Email,
		Batch:        c.GlobalSettings.Batch,
		AI:           c.GlobalSettings.AI,
	}

	return resolved, nil
}
