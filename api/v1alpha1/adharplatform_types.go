/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"adhar-io/adhar/globals"
	"fmt"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// LastObservedCLIStartTimeAnnotation indicates when the controller acted on a resource.
	LastObservedCLIStartTimeAnnotation = "adhar.io/last-observed-cli-start-time"
	// CliStartTimeAnnotation indicates when the CLI was invoked.
	CliStartTimeAnnotation = "adhar.io/cli-start-time"
	FieldManager           = "adhar"
	// If GetSecretLabelKey is set to GetSecretLabelValue on a kubernetes secret, secret key and values can be used by the get command.
	CLISecretLabelKey      = "adhar.io/cli-secret"
	CLISecretLabelValue    = "true"
	PackageNameLabelKey    = "adhar.io/package-name"
	PackageTypeLabelKey    = "adhar.io/package-type"
	PackageTypeLabelCore   = "core"
	PackageTypeLabelCustom = "custom"

	ArgoCDPackageName         = "argocd"
	GiteaPackageName          = "gitea"
	GatewayPackageName        = "gateway"
	GatewayAPICRDsPackageName = "gateway-api-crds"
	CiliumPackageName         = "cilium"
	CNPGPackageName           = "cnpg"
	CrossplanePackageName     = "crossplane"
)

const (
	ProviderDO    EnvironmentProvider = "do"
	ProviderGKE   EnvironmentProvider = "gke"
	ProviderAWS   EnvironmentProvider = "aws"
	ProviderAzure EnvironmentProvider = "azure"
	ProviderCivo  EnvironmentProvider = "civo"
	ProviderKind  EnvironmentProvider = "kind"
	// ProviderCustom is a bring-your-own (on-prem) Kubernetes cluster.
	ProviderCustom EnvironmentProvider = "custom"
)

// AdharPlatformSpec defines the desired state of AdharPlatform.
type AdharPlatformSpec struct {
	// Provider is the infrastructure provider this platform runs on (kind,
	// aws, azure, gke, do, civo). The controller uses it to decide which
	// optional components make sense — e.g. cloud Crossplane providers are
	// only installed on cloud platforms. Empty is treated as kind (local).
	// +optional
	Provider           EnvironmentProvider    `json:"provider,omitempty"`
	PackageConfigs     PackageConfigsSpec     `json:"packageConfigs,omitempty"`
	BuildCustomization BuildCustomizationSpec `json:"buildCustomization,omitempty"`

	// Autoscaling configures the platform's own node autoscaler: the cluster
	// starts small and grows only when pods cannot be scheduled, shrinking
	// again when the workers sit idle. Adhar runs self-managed kubeadm
	// clusters on raw cloud compute, for which the upstream cluster-autoscaler
	// has no cloud provider, so the platform does it itself (see
	// platform/controllers/autoscaler). Nil or disabled = fixed worker count.
	// +optional
	Autoscaling *AutoscalingSpec `json:"autoscaling,omitempty"`

	// ClusterMesh carries this cluster's Cilium Cluster Mesh identity and,
	// optionally, the clustermesh-apiserver that lets peers connect to it.
	// Every cluster in a mesh needs a unique (name, id) pair and a
	// non-overlapping Pod CIDR; the CA is shared because the platform ships
	// one `cilium-ca` in its embedded install manifest. Nil means the
	// defaults baked into that manifest (adhar-mgmt / 1) with no apiserver.
	// +optional
	ClusterMesh *ClusterMeshSpec `json:"clusterMesh,omitempty"`
}

// ClusterMeshSpec is this cluster's identity inside a Cilium Cluster Mesh.
type ClusterMeshSpec struct {
	// Name is the Cilium cluster name. Must be unique across the mesh and a
	// valid DNS label — it becomes `<name>.mesh.cilium.io` in the peers'
	// host aliases. Defaults to "adhar-mgmt".
	// +optional
	Name string `json:"name,omitempty"`

	// ID is the Cilium cluster ID, unique across the mesh. 1 is the
	// management cluster; data planes take 2-255.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=255
	// +optional
	ID int32 `json:"id,omitempty"`

	// APIServer deploys the clustermesh-apiserver on this cluster so peers
	// can read its state. Without it a cluster can join a mesh one-way at
	// best; `cilium clustermesh connect` needs one on both sides.
	// +optional
	APIServer *ClusterMeshAPIServerSpec `json:"apiServer,omitempty"`
}

// ClusterMeshAPIServerSpec controls the clustermesh-apiserver deployment.
type ClusterMeshAPIServerSpec struct {
	// Enabled applies resources/cilium/clustermesh.yaml on this cluster.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// ServiceType exposes the apiserver to peers. ClusterIP is unreachable
	// from another cluster, so a real fleet uses NodePort (cheapest — the
	// peer dials a node IP) or LoadBalancer.
	// +kubebuilder:validation:Enum=ClusterIP;NodePort;LoadBalancer
	// +optional
	ServiceType string `json:"serviceType,omitempty"`

	// NodePort pins the port when ServiceType is NodePort, so firewall rules
	// and the peers' host aliases stay stable across re-creates.
	// +kubebuilder:validation:Minimum=30000
	// +kubebuilder:validation:Maximum=32767
	// +optional
	NodePort int32 `json:"nodePort,omitempty"`
}

// Cluster-mesh defaults, applied when the spec leaves them unset.
const (
	// DefaultClusterMeshName is the management cluster's mesh identity, the
	// value baked into the embedded Cilium install manifest.
	DefaultClusterMeshName = "adhar-mgmt"
	// DefaultClusterMeshID is the management cluster's Cilium cluster ID.
	DefaultClusterMeshID int32 = 1
	// DefaultClusterMeshNodePort is the pinned NodePort for a
	// NodePort-exposed clustermesh-apiserver (etcd's 2379 is not in the
	// NodePort range, so the mesh needs its own reserved number).
	DefaultClusterMeshNodePort int32 = 32379
)

// Autoscaling defaults. They are expressed as constants (not only kubebuilder
// markers) because the reconciler must behave identically for a CR that was
// created before the field existed, or built in a unit test, where the API
// server never applied the CRD's structural defaults.
const (
	// DefaultAutoscalingNodeGroup is the worker node group the autoscaler
	// grows and shrinks — the same name `adhar cluster scale --node-group`
	// uses and the one every provider creates by default.
	DefaultAutoscalingNodeGroup = "workers"
	// DefaultScaleUpUtilizationThreshold is where a worker is added before
	// anything goes Pending. 90% leaves a node's worth of headroom on a small
	// cluster while not growing on ordinary variation.
	DefaultScaleUpUtilizationThreshold = "90%"
	// DefaultScaleDownUtilizationThreshold is the cluster-wide requested
	// CPU/memory share below which workers are considered removable.
	DefaultScaleDownUtilizationThreshold = "50%"
	// DefaultMinWorkers keeps at least one worker: draining the last one would
	// push platform workloads onto the control plane.
	DefaultMinWorkers int32 = 1
	// DefaultMaxWorkers is a deliberately conservative spend ceiling for a
	// config that enables autoscaling without stating a maximum.
	DefaultMaxWorkers int32 = 5
)

var (
	// DefaultScaleDownDelay is how long utilization must stay below the
	// threshold before a node is removed. Long enough that a batch job's gap
	// between waves does not cost a node (and a re-join takes ~10 minutes).
	DefaultScaleDownDelay = metav1.Duration{Duration: 10 * time.Minute}
	// DefaultScaleUpCooldown spaces consecutive additions so the pods that
	// triggered the first one can actually land on it before the next node is
	// bought: kubeadm join + CNI readiness takes minutes on a fresh VM.
	DefaultScaleUpCooldown = metav1.Duration{Duration: 3 * time.Minute}
)

// AutoscalingSpec is the node-autoscaler configuration. It mirrors
// `environments[].autoscaling` in config.yaml.
type AutoscalingSpec struct {
	// Enabled turns the autoscaler on for this platform. When false the
	// controller is still running but takes no action.
	Enabled bool `json:"enabled,omitempty"`

	// MinWorkers is the floor the autoscaler never scales below.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	// +optional
	MinWorkers int32 `json:"minWorkers,omitempty"`

	// MaxWorkers is the ceiling the autoscaler never scales above — the
	// platform's spend limit.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=5
	// +optional
	MaxWorkers int32 `json:"maxWorkers,omitempty"`

	// NodeGroup is the provider node group to scale.
	// +kubebuilder:default=workers
	// +optional
	NodeGroup string `json:"nodeGroup,omitempty"`

	// ScaleDownUtilizationThreshold is the requested-vs-allocatable share
	// (e.g. "50%", or a bare fraction "0.5") that cluster CPU *and* memory must
	// both stay under before a worker is removed.
	// +kubebuilder:default="50%"
	// +optional
	ScaleDownUtilizationThreshold string `json:"scaleDownUtilizationThreshold,omitempty"`

	// ScaleDownDelay is how long the cluster must stay under the threshold
	// before a node is drained and removed.
	// +kubebuilder:default="10m"
	// +optional
	ScaleDownDelay metav1.Duration `json:"scaleDownDelay,omitempty"`

	// ScaleUpCooldown is the minimum gap between two node additions.
	// +kubebuilder:default="3m"
	// +optional
	ScaleUpCooldown metav1.Duration `json:"scaleUpCooldown,omitempty"`

	// ScaleUpUtilizationThreshold is the requested-vs-allocatable share (e.g.
	// "90%", or a bare fraction "0.9") at which a worker is added BEFORE anything
	// becomes unschedulable.
	//
	// Waiting for Pending pods — the only scale-up signal there used to be — means
	// the cluster grows only after work has already stopped: a pod that cannot be
	// placed has to wait out a node create, which is minutes. Reacting at high
	// utilisation instead buys capacity while the cluster is merely busy, and the
	// Pending-pod path stays as the backstop for a burst too large to anticipate.
	// +kubebuilder:default="90%"
	// +optional
	ScaleUpUtilizationThreshold string `json:"scaleUpUtilizationThreshold,omitempty"`

	// BatchPool is the cluster's batch node pool (design 0025 D14), when the
	// environment declares one (`environments[].batchPool`). Its nodes carry the
	// label adhar.io/node-pool=batch, are counted apart from the general workers
	// (MinWorkers/MaxWorkers never include them), grow only for batch demand that
	// may buy nodes, and retire down to MinNodes when idle.
	// +optional
	BatchPool *BatchPoolSpec `json:"batchPool,omitempty"`

	// ModelPool is the cluster's models node pool (globalSettings.ai.models),
	// when `adhar up` built one. Its nodes carry the label
	// adhar.io/node-pool=models, are counted apart from the general workers,
	// grow only for model pods (label adhar.io/model) that tolerate the pool's
	// taint and are waiting, and a node serving a model is never retired.
	// +optional
	ModelPool *ModelPoolSpec `json:"modelPool,omitempty"`
}

// DefaultModelPoolNodeGroup is the models pool's node group
// (globals.ModelNodeGroupName).
const DefaultModelPoolNodeGroup = "models"

// ModelPoolSpec bounds the models node pool. Both bounds default to the
// configured size (globalSettings.ai.models.nodes, 1): the pool is a fixed
// size unless MaxNodes says it may grow.
type ModelPoolSpec struct {
	// NodeGroup is the provider node group the pool is.
	// +kubebuilder:default=models
	// +optional
	NodeGroup string `json:"nodeGroup,omitempty"`
	// MinNodes is the pool's floor.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	MinNodes int32 `json:"minNodes,omitempty"`
	// MaxNodes is the pool's ceiling (at least MinNodes).
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxNodes int32 `json:"maxNodes,omitempty"`
}

// WithDefaults fills in the pool's unset fields.
func (m ModelPoolSpec) WithDefaults() ModelPoolSpec {
	if m.NodeGroup == "" {
		m.NodeGroup = DefaultModelPoolNodeGroup
	}
	if m.MinNodes < 1 {
		m.MinNodes = 1
	}
	if m.MaxNodes < m.MinNodes {
		m.MaxNodes = m.MinNodes
	}
	return m
}

// DefaultBatchPoolNodeGroup is the batch pool's node group (config
// BatchNodeGroupName, globals.BatchNodeGroupName).
const DefaultBatchPoolNodeGroup = "batch"

// BatchPoolSpec bounds the batch node pool.
type BatchPoolSpec struct {
	// NodeGroup is the provider node group the pool is.
	// +kubebuilder:default=batch
	// +optional
	NodeGroup string `json:"nodeGroup,omitempty"`
	// MinNodes is the pool's floor: idle pool nodes are retired down to it,
	// never below. At least 1 (see config.BatchPoolConfig).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	MinNodes int32 `json:"minNodes,omitempty"`
	// MaxNodes is the pool's spend ceiling.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxNodes int32 `json:"maxNodes,omitempty"`
}

// WithDefaults fills in the pool's unset fields: the node group, a floor of
// one, and a ceiling no lower than the floor.
func (b BatchPoolSpec) WithDefaults() BatchPoolSpec {
	if b.NodeGroup == "" {
		b.NodeGroup = DefaultBatchPoolNodeGroup
	}
	if b.MinNodes < 1 {
		b.MinNodes = 1
	}
	if b.MaxNodes < b.MinNodes {
		b.MaxNodes = b.MinNodes
	}
	return b
}

// WithDefaults returns a copy with every unset field filled in, so callers can
// read the spec without repeating the fallbacks.
func (a *AutoscalingSpec) WithDefaults() AutoscalingSpec {
	out := AutoscalingSpec{}
	if a != nil {
		out = *a
	}
	if out.NodeGroup == "" {
		out.NodeGroup = DefaultAutoscalingNodeGroup
	}
	if out.ScaleDownUtilizationThreshold == "" {
		out.ScaleDownUtilizationThreshold = DefaultScaleDownUtilizationThreshold
	}
	if out.ScaleUpUtilizationThreshold == "" {
		out.ScaleUpUtilizationThreshold = DefaultScaleUpUtilizationThreshold
	}
	if out.MinWorkers <= 0 {
		out.MinWorkers = DefaultMinWorkers
	}
	if out.MaxWorkers <= 0 {
		out.MaxWorkers = DefaultMaxWorkers
	}
	// A max below the min would make every tick oscillate; the floor wins,
	// since it is the availability guarantee.
	if out.MaxWorkers < out.MinWorkers {
		out.MaxWorkers = out.MinWorkers
	}
	if out.ScaleDownDelay.Duration <= 0 {
		out.ScaleDownDelay = DefaultScaleDownDelay
	}
	if out.ScaleUpCooldown.Duration <= 0 {
		out.ScaleUpCooldown = DefaultScaleUpCooldown
	}
	return out
}

// ScaleDownThreshold parses ScaleDownUtilizationThreshold into a 0..1
// fraction. An unparseable value falls back to the default rather than
// failing the reconcile — a typo must not silently disable the floor/ceiling
// logic, and the reason is surfaced in status.
func (a AutoscalingSpec) ScaleDownThreshold() float64 {
	return parseUtilization(a.ScaleDownUtilizationThreshold, 0.5)
}

// ScaleUpThreshold is the utilisation at or above which a worker is added
// proactively. Clamped to be at least the scale-down threshold: a scale-up
// threshold below it would add a node and then immediately qualify to remove it.
func (a AutoscalingSpec) ScaleUpThreshold() float64 {
	up := parseUtilization(a.ScaleUpUtilizationThreshold, 0.9)
	if down := a.ScaleDownThreshold(); up < down {
		return down
	}
	return up
}

// parseUtilization reads "90%", "0.9" or "" into a 0..1 share, falling back to
// def for anything it cannot make sense of.
func parseUtilization(v string, def float64) float64 {
	v = strings.TrimSpace(v)
	if v == "" {
		return def
	}
	pct := strings.HasSuffix(v, "%")
	f, err := strconv.ParseFloat(strings.TrimSuffix(v, "%"), 64)
	if err != nil || f < 0 {
		return def
	}
	if pct {
		f /= 100
	}
	if f > 1 {
		return 1
	}
	return f
}

// AutoscalingStatus reports what the node autoscaler last observed and did.
type AutoscalingStatus struct {
	// Enabled mirrors spec.autoscaling.enabled so `adhar get status` can show
	// the mode without reading the spec.
	Enabled bool `json:"enabled,omitempty"`
	// Workers is the number of schedulable worker nodes at the last tick.
	Workers int32 `json:"workers"`
	// +optional
	LastScaleUp *metav1.Time `json:"lastScaleUp,omitempty"`
	// +optional
	LastScaleDown *metav1.Time `json:"lastScaleDown,omitempty"`
	// LastReason explains the most recent decision (including "no action" ones)
	// in one line.
	// +optional
	LastReason string `json:"lastReason,omitempty"`
	// UnderutilizedSince is when the cluster first dropped below the scale-down
	// threshold in the current stretch. It is persisted (rather than kept in
	// memory) so the ScaleDownDelay survives a controller restart or a leader
	// election handover.
	// +optional
	UnderutilizedSince *metav1.Time `json:"underutilizedSince,omitempty"`
	// BatchPool is the batch node pool's own view, with its own clocks: the
	// pool scales independently of the general workers.
	// +optional
	BatchPool *BatchPoolStatus `json:"batchPool,omitempty"`
	// ModelPool is the models node pool's own view (same shape as the batch
	// pool's), with its own clocks.
	// +optional
	ModelPool *BatchPoolStatus `json:"modelPool,omitempty"`
}

// BatchPoolStatus reports what the node autoscaler last observed and did for
// the batch node pool.
type BatchPoolStatus struct {
	// Nodes is the number of schedulable pool nodes at the last tick.
	Nodes int32 `json:"nodes"`
	// +optional
	LastScaleUp *metav1.Time `json:"lastScaleUp,omitempty"`
	// +optional
	LastScaleDown *metav1.Time `json:"lastScaleDown,omitempty"`
	// LastReason explains the pool's most recent decision in one line.
	// +optional
	LastReason string `json:"lastReason,omitempty"`
	// UnderutilizedSince is when the pool went idle in the current stretch.
	// +optional
	UnderutilizedSince *metav1.Time `json:"underutilizedSince,omitempty"`
}

// ArgoPackageConfigSpec Allows for configuration of the ArgoCD Installation.
// If no fields are specified then the binary embedded resources will be used to install ArgoCD.
type ArgoPackageConfigSpec struct {
	// Enabled controls whether to install ArgoCD.
	Enabled bool `json:"enabled,omitempty"`
}

// EmbeddedArgoApplicationsPackageConfigSpec Controls the installation of the embedded argo applications.
type EmbeddedArgoApplicationsPackageConfigSpec struct {
	// Enabled controls whether to install the embedded argo applications and the associated GitServer
	Enabled bool `json:"enabled,omitempty"`
}

type PackageConfigsSpec struct {
	Argo                     ArgoPackageConfigSpec                     `json:"argoPackageConfigs,omitempty"`
	EmbeddedArgoApplications EmbeddedArgoApplicationsPackageConfigSpec `json:"embeddedArgoApplicationsPackageConfigs,omitempty"`
	CustomPackageDirs        []string                                  `json:"customPackageDirs,omitempty"`
	CustomPackageUrls        []string                                  `json:"customPackageUrls,omitempty"`
	// +kubebuilder:validation:Optional
	CorePackageCustomization map[string]PackageCustomization `json:"packageCustomization,omitempty"`
}

// BuildCustomizationSpec fields cannot change once a cluster is created
type BuildCustomizationSpec struct {
	Protocol    string `json:"protocol,omitempty"`
	Host        string `json:"host,omitempty"`
	IngressHost string `json:"ingressHost,omitempty"`
	Port        string `json:"port,omitempty"`
	// PortSuffix is the URL port segment (":8443" locally, empty for the
	// standard 443/80 used behind a real cloud LoadBalancer). Foundation
	// manifests template it as `{{ .Host }}{{ .PortSuffix }}` so URLs and OIDC
	// issuers are correct on every topology (local/cloud/on-prem) without any
	// hardcoded host or port. Derived from Port + Protocol.
	PortSuffix     string `json:"portSuffix,omitempty"`
	UsePathRouting bool   `json:"usePathRouting,omitempty"`
	SelfSignedCert string `json:"selfSignedCert,omitempty"`
	StaticPassword bool   `json:"staticPassword,omitempty"`
	// EnableHAMode renders the foundation components (ArgoCD, Gitea) with
	// production replica counts, PodDisruptionBudgets, and topology spread.
	EnableHAMode bool `json:"enableHAMode,omitempty"`
	// ClusterName identifies this platform in shared external systems, e.g.
	// as the external-dns TXT owner id so several clusters can publish into
	// the same DNS zone without stealing each other's records.
	ClusterName string `json:"clusterName,omitempty"`
	// Email is the ACME registration address for the platform's Let's Encrypt
	// ClusterIssuers (globalSettings.email). Empty → platform@<host>.
	Email string `json:"email,omitempty"`
	// DNSProvider is the DNS backend of the platform edge — the zone that
	// holds the platform host — used by external-dns to publish records and by
	// cert-manager's DNS-01 solver to issue the *.<host> wildcard certificate.
	// Values are Adhar provider names (digitalocean, aws, gcp, azure, civo) or
	// "cloudflare"; empty means no edge DNS (local, or "none"): records are not
	// published and the Gateway keeps the self-signed issuer. The credentials
	// live in the adhar-dns-provider Secret in the platform namespace, created
	// by the CLI from the provider credentials at bootstrap — never in Git.
	DNSProvider string `json:"dnsProvider,omitempty"`

	// DNSProject is the cloud project that owns the DNS zone. Only Google Cloud
	// needs it, and it is REQUIRED there: cert-manager's cloudDNS solver rejects
	// a ClusterIssuer without `project`, so the DNS-01 issuer failed to apply and
	// the platform wildcard certificate could never be issued — the Gateway kept
	// serving its self-signed fallback with nothing in the logs to say why.
	DNSProject string `json:"dnsProject,omitempty"`

	// DNSAzure* are the identifiers cert-manager's azureDNS solver requires as
	// PLAIN VALUES — only the client secret may be a secretRef. Leaving them out
	// is the same failure DNSProject exists for, one cloud over:
	//
	//   ClusterIssuer "adhar-letsencrypt-dns" is invalid:
	//     spec.acme.solvers[0].dns01.azureDNS.resourceGroupName: Required value
	//
	// The issuer is then rejected, the platform wildcard certificate sits at
	// Ready=False with no Order or Challenge ever created, and the Gateway keeps
	// serving self-signed TLS with nothing saying why (Azure, 2026-09-26).
	//
	// They are the same four values the adhar-dns-provider Secret carries; the
	// secret cannot be referenced for them because the solver schema takes them
	// inline.
	DNSAzureSubscriptionID string `json:"dnsAzureSubscriptionId,omitempty"`
	DNSAzureTenantID       string `json:"dnsAzureTenantId,omitempty"`
	DNSAzureClientID       string `json:"dnsAzureClientId,omitempty"`
	DNSAzureResourceGroup  string `json:"dnsAzureResourceGroup,omitempty"`

	// DNSRegion is the AWS region cert-manager's route53 solver resolves its
	// endpoint from. It is the same omission as DNSProject and DNSAzure*, a third
	// cloud over, and it fails later and more confusingly than either: the
	// ClusterIssuer applies, an Order and a Challenge are created, and then the
	// Challenge sits `pending` forever with
	//
	//   failed to determine Route 53 hosted zone ID: operation error Route 53:
	//   ListHostedZonesByName, failed to resolve service endpoint, endpoint rule
	//   error, Invalid Configuration: Missing Region
	//
	// cert-manager says it plainly — "The AWS_REGION or AWS_DEFAULT_REGION
	// environment variables were not set and the Issuer region field was empty" —
	// but only in the cert-manager pod's own log. What an operator sees is a
	// wildcard certificate stuck at Ready=False, no _acme-challenge TXT record in
	// the zone, and every platform URL failing TLS with SSL_ERROR_SYSCALL while
	// DNS, the load balancer and the Gateway are all demonstrably fine
	// (AWS, 2026-09-27).
	DNSRegion string `json:"dnsRegion,omitempty"`

	// BatchCeiling* and BatchProdDeserved* are globalSettings.batch resolved
	// against the cluster by `adhar up` (config.ResolveBatchScheduler, design 0025
	// D17): the batch ceiling, which is Volcano's root queue adhar-batch, and every
	// team's prod leaf queue share. They are rendered at seed time into
	// core/volcano's root-queue.yaml.tmpl and adhar-batch's scheduler descriptor, so a
	// cluster's queues are sized for that cluster rather than for a reference one.
	// Kubernetes quantities. Empty (a platform created before these existed)
	// renders the reference values the templates name.
	BatchCeilingCPU         string `json:"batchCeilingCPU,omitempty"`
	BatchCeilingMemory      string `json:"batchCeilingMemory,omitempty"`
	BatchProdDeservedCPU    string `json:"batchProdDeservedCPU,omitempty"`
	BatchProdDeservedMemory string `json:"batchProdDeservedMemory,omitempty"`

	// AI* are globalSettings.ai resolved by `adhar up` (config.AIConfig). They
	// are rendered at seed time into the AI packages' *.yaml.tmpl (the
	// adhar-ai-llm ExternalSecret's PRIMARY_MODEL / SECONDARY_MODEL, k8sgpt's
	// and PR-Agent's model and grant, the gateway's routes), the Model XRs of
	// ai/adhar-models (models.yaml) and the adhar-models ApplicationSet
	// element, so every consumer names a model the platform actually serves.
	//
	// AIConfigured is false on a platform created before these fields existed;
	// staging then leaves models.yaml and the ApplicationSet exactly as the
	// stack ships them. External is recorded NEGATIVELY for the same reason:
	// the zero value renders what such a platform always had — no models, the
	// external provider primary.
	AIConfigured       bool `json:"aiConfigured,omitempty"`
	AIModelsEnabled    bool `json:"aiModelsEnabled,omitempty"`
	AIExternalDisabled bool `json:"aiExternalDisabled,omitempty"`
	// AIModelCatalog is globalSettings.ai.models.catalog as JSON (a list whose
	// items are a built-in name or an object); empty = the built-in catalog.
	// Resolved with platform/models at staging time, so a bare built-in name
	// takes the pins of the binary doing the staging.
	AIModelCatalog string `json:"aiModelCatalog,omitempty"`
	// AIModelDefault is the catalog entry that also answers `local/default`.
	AIModelDefault string `json:"aiModelDefault,omitempty"`
	// AIServedModels are the served names the resolved catalog answers
	// (local/qwen4, local/default, …); empty = the built-in catalog's.
	AIServedModels []string `json:"aiServedModels,omitempty"`
	// AIModelsOnGPU records that the models pool is GPU nodes: `placement:
	// gpu`, or `placement: auto` when `adhar up` found GPU quota and built a
	// GPU pool (providers.PlanModelPool). False is a CPU pool — and is what a
	// platform recorded before this field reads as, because GPU pools are the
	// rarer case and treating a CPU pool as a GPU one sends the console to a
	// model that takes minutes per prompt.
	AIModelsOnGPU bool `json:"aiModelsOnGPU,omitempty"`
	// AIModelsServe is globalSettings.ai.models.serve: "" or auto,
	// interactive, background (see AIServe*).
	AIModelsServe string `json:"aiModelsServe,omitempty"`
}

// What the platform's own models serve when an external model is keyed
// (globalSettings.ai.models.serve; the same values as platform/config's
// AIServe*, pinned by TestServeValuesMatchTheConfig).
const (
	AIServeAuto        = "auto"
	AIServeInteractive = "interactive"
	AIServeBackground  = "background"
)

// AIModelsServeMode is the recorded serve setting, resolved: auto unless
// interactive or background was recorded.
func (s BuildCustomizationSpec) AIModelsServeMode() string {
	switch s.AIModelsServe {
	case AIServeInteractive, AIServeBackground:
		return s.AIModelsServe
	}
	return AIServeAuto
}

// AIModelsPlacement is where the platform's models run: "gpu", "cpu", or ""
// when it serves none.
func (s BuildCustomizationSpec) AIModelsPlacement() string {
	switch {
	case !s.AIModelsEnabled:
		return ""
	case s.AIModelsOnGPU:
		return "gpu"
	}
	return "cpu"
}

// AIInteractiveExternalWhenKeyed reports whether the INTERACTIVE requests —
// the console, the agent runtime's primary and its fast model (query rewrite,
// rerank) — go to the external model whenever one is keyed, with the
// platform's local/default as their fallback. True when the platform serves
// models, the external provider is on, and either the pool is CPU (serve:
// auto) or serve: background asks for it; never with serve: interactive.
// Background requests (k8sgpt, embeddings, the knowledge reindex) stay local
// regardless. Whether a key EXISTS is decided by the adhar-ai-llm
// ExternalSecret at projection time, so a key set later with `adhar ai key
// set` moves the interactive requests without a re-render.
func (s BuildCustomizationSpec) AIInteractiveExternalWhenKeyed() bool {
	if !s.AIModelsEnabled || !s.AIExternalEnabled() {
		return false
	}
	switch s.AIModelsServeMode() {
	case AIServeInteractive:
		return false
	case AIServeBackground:
		return true
	}
	return !s.AIModelsOnGPU
}

// Self-hosted model names every AI consumer may be pinned to (served-name
// prefix `local/`, which the gateway routes to the platform's own models).
const (
	// AIModelDefault is the platform's default chat model (Qwen4).
	AIModelDefault = "local/default"
	// AIModelFast is the small, fast chat model (catalog entry "fast").
	AIModelFast = "local/fast"
	// AIModelEmbedding is the embedding model (catalog entry "embedding").
	AIModelEmbedding = "local/embedding"
	// AIModelHostedService is what k8sgpt and PR-Agent ask for while the
	// platform serves no models: a hosted model through the OpenAI backend.
	AIModelHostedService = "openai/gpt-4o-mini"
)

// AIExternalEnabled reports whether the external LLM provider is on.
func (s BuildCustomizationSpec) AIExternalEnabled() bool { return !s.AIExternalDisabled }

// aiBuiltinServedModels are the served names of the built-in catalog
// (platform/models.Builtin with qwen4 as the default).
var aiBuiltinServedModels = []string{"local/qwen4", AIModelDefault, AIModelFast, AIModelEmbedding}

// AIModelServed reports whether a served name (local/fast, …) is answered by
// the platform's own models. False whenever models are off; no recorded
// served names means the built-in catalog.
func (s BuildCustomizationSpec) AIModelServed(servedName string) bool {
	if !s.AIModelsEnabled {
		return false
	}
	served := s.AIServedModels
	if len(served) == 0 {
		served = aiBuiltinServedModels
	}
	for _, e := range served {
		if e == servedName {
			return true
		}
	}
	return false
}

// AIPrimaryModel is the model adhar-ai, the console and the CLI name by
// default when the platform serves models; empty when it does not (then the
// primary is the external model, decided by the key, not by the stack).
func (s BuildCustomizationSpec) AIPrimaryModel() string {
	if s.AIModelsEnabled {
		return AIModelDefault
	}
	return ""
}

// AILocalSecondaryModel is the secondary when the platform serves models and
// no external model takes that place: the fast model when it is served, else
// none ("").
func (s BuildCustomizationSpec) AILocalSecondaryModel() string {
	if s.AIModelServed(AIModelFast) {
		return AIModelFast
	}
	return ""
}

// AIFastModel is the model adhar-ai uses for its small completions (query
// rewrite, rerank, summaries, titles): local/fast when served, else "" (the
// runtime then uses its primary).
func (s BuildCustomizationSpec) AIFastModel() string {
	if s.AIModelServed(AIModelFast) {
		return AIModelFast
	}
	return ""
}

// AIEmbeddingModel is the model adhar-ai embeds with: local/embedding when
// served, else "" (the runtime omits the model, as before).
func (s BuildCustomizationSpec) AIEmbeddingModel() string {
	if s.AIModelServed(AIModelEmbedding) {
		return AIModelEmbedding
	}
	return ""
}

// AIK8sGPTModel is the model k8sgpt explains findings with. It runs one short
// completion per unhealthy object, continuously and in the background, so it
// takes the FAST model and leaves the default model's capacity to the
// interactive agents; the default model when the catalog has no fast one;
// the hosted model (today's pin) when the platform serves none.
func (s BuildCustomizationSpec) AIK8sGPTModel() string {
	switch {
	case s.AIModelServed(AIModelFast):
		return AIModelFast
	case s.AIModelsEnabled:
		return AIModelDefault
	}
	return AIModelHostedService
}

// AIPRAgentModel is the model PR-Agent reviews with: the default model, since
// a review reads a whole diff and quality matters more than latency; the
// hosted model (today's pin) when the platform serves none.
func (s BuildCustomizationSpec) AIPRAgentModel() string {
	if s.AIModelsEnabled {
		return AIModelDefault
	}
	return AIModelHostedService
}

// Normalize derives computed fields (PortSuffix) from Port/Protocol so that
// foundation manifests can template `{{ .Host }}{{ .PortSuffix }}` uniformly
// across local (":8443"), cloud, and on-prem (standard 443/80 → no suffix).
// Call it once after populating Protocol/Host/Port.
func (s *BuildCustomizationSpec) Normalize() {
	standard := (s.Protocol == "https" && s.Port == "443") ||
		(s.Protocol == "http" && s.Port == "80") || s.Port == ""
	if standard {
		s.PortSuffix = ""
	} else {
		s.PortSuffix = ":" + s.Port
	}
}

// Edge DNS/TLS helpers, callable from foundation and stack templates as
// `{{ .ACMEIssuer }}` etc. so the manifests carry no provider or domain logic.

// DNSProviderSecretName is the Secret (platform namespace) holding the edge
// DNS credentials consumed by external-dns and cert-manager's DNS-01 solver.
const DNSProviderSecretName = "adhar-dns-provider"

// acmeDNS01Providers are the DNSProvider values a DNS-01 challenge can be solved
// for, and so the values for which a publicly trusted wildcard certificate is
// possible.
//
// All but civo are cert-manager's own built-in solvers. Civo is served by a
// WEBHOOK solver the platform installs with cert-manager
// (packages/security/cert-manager/manifests/civo-dns-webhook.yaml.tmpl), which is
// why it belongs here even though cert-manager has no native Civo support.
//
// Membership is load-bearing in both directions: ACMEIssuer() reads it to decide
// between the Let's Encrypt and the self-signed issuer, so a provider missing from
// this map gets a self-signed certificate no matter what solvers are installed —
// which is exactly how Civo behaved before the webhook existed, and how it would
// still behave if the webhook were added without this line.
var acmeDNS01Providers = map[string]bool{
	"digitalocean": true, "aws": true, "gcp": true, "azure": true, "cloudflare": true,
	"civo": true,
}

// HasDNS01 reports whether the configured DNS provider supports ACME DNS-01,
// i.e. a publicly trusted wildcard certificate can be issued for the host.
// RouteEnvironments is the canonical promotion chain, for templates that need
// one listener, record or hostname per environment.
//
// Read from globals rather than listed here: these three names are load-bearing
// in the namespaces `adhar up` creates, every application's Kargo pipeline, the
// environments GitOps repo, the CLI, the hostname a scaffolded app is published
// on and the Gateway listeners that terminate TLS for it. They have drifted
// apart once already, so there is exactly one definition.
//
// An environment whose name is also the FIRST label of the host is left out:
// its listener would be `*.test.test.adhar.io`, and Let's Encrypt refuses such
// a name ("too many subdomain labels indicative of recursion"). Because every
// listener's name goes into ONE certificate, that single name failed the whole
// order and every URL on the host served the self-signed bootstrap certificate
// (Azure, host test.adhar.io, 2026-10-17). The environment still exists; its
// applications simply have no public hostname on that host — see
// SkippedRouteEnvironments, which the bring-up reports.
func (s BuildCustomizationSpec) RouteEnvironments() []string {
	var out []string
	for _, env := range globals.PlatformEnvironments() {
		if routeEnvironmentCollidesWithHost(env, s.Host) {
			continue
		}
		out = append(out, env)
	}
	return out
}

// SkippedRouteEnvironments are the environments RouteEnvironments left out for
// this host, so the bring-up can say so.
func (s BuildCustomizationSpec) SkippedRouteEnvironments() []string {
	var out []string
	for _, env := range globals.PlatformEnvironments() {
		if routeEnvironmentCollidesWithHost(env, s.Host) {
			out = append(out, env)
		}
	}
	return out
}

// CoderAppsLabel is the label Coder's workspace ports and subdomain apps hang
// off: `<port>--<agent>--<workspace>--<owner>.coder.<host>`, the
// CODER_WILDCARD_ACCESS_URL `*.` + the host of CODER_ACCESS_URL
// (packages/application/coder/values.yaml).
const CoderAppsLabel = "coder"

// CoderAppsHost is the zone of the Gateway listener that puts
// `*.coder.<host>` on the edge certificate, so a dev server in a cloud
// development environment opens on its own origin with a trusted certificate.
// `*.<host>` cannot cover it: a TLS wildcard matches exactly one label.
//
// Empty when the host's first label is already `coder`, for the reason
// RouteEnvironments skips such an environment: `*.coder.coder.<zone>` is a
// name Let's Encrypt refuses as recursive, and every listener name goes into
// ONE certificate, so that single name would fail the whole order.
func (s BuildCustomizationSpec) CoderAppsHost() string {
	if s.Host == "" || routeEnvironmentCollidesWithHost(CoderAppsLabel, s.Host) {
		return ""
	}
	return CoderAppsLabel + "." + s.Host
}

func routeEnvironmentCollidesWithHost(env, host string) bool {
	first, _, _ := strings.Cut(strings.ToLower(host), ".")
	return first != "" && first == strings.ToLower(env)
}

func (s BuildCustomizationSpec) HasDNS01() bool { return acmeDNS01Providers[s.DNSProvider] }

// ACMEIssuer is the ClusterIssuer the platform Gateway requests its
// certificate from: the DNS-01 Let's Encrypt issuer when available, else the
// self-signed issuer (same trust posture as local).
func (s BuildCustomizationSpec) ACMEIssuer() string {
	if s.HasDNS01() {
		return "adhar-letsencrypt-dns"
	}
	return "adhar-selfsigned"
}

// ACMEEmail is the ACME account email: the configured one, else a
// deterministic address under the platform host.
func (s BuildCustomizationSpec) ACMEEmail() string {
	if s.Email != "" {
		return s.Email
	}
	return "platform@" + s.Host
}

// ExternalDNSProvider maps the Adhar DNS provider name to external-dns's
// --provider value; "inmemory" (no cloud calls) when edge DNS is not configured.
func (s BuildCustomizationSpec) ExternalDNSProvider() string {
	switch s.DNSProvider {
	case "digitalocean", "aws", "azure", "civo", "cloudflare":
		return s.DNSProvider
	case "gcp":
		return "google"
	default:
		return "inmemory"
	}
}

// TXTOwnerID is the external-dns registry owner id for this platform.
//
// Derived from the DNS HOST, deliberately NOT from the cluster name.
//
// external-dns writes a TXT record alongside every A record recording who owns
// it, and refuses to modify a record owned by someone else. While this returned
// "adhar-"+ClusterName, renaming or recreating a cluster changed the owner and
// ORPHANED every record in the zone: the new cluster could neither update them
// (not its records) nor delete them (the package runs `--policy=upsert-only`),
// so every platform URL kept resolving to the previous cluster's load-balancer
// IP while external-dns logged "All records are already up to date" once a
// minute. Seen live on 2026-10-03: records owned by `adhar-production` against
// a cluster whose owner was `adhar-prod`, every hostname pointing at a dead IP.
//
// The host is the right key because it is what the records are FOR. One zone is
// served by one platform here — two clusters publishing the same hostnames into
// one zone are in conflict whatever the owner id says, so a per-cluster id
// bought nothing and cost this. Two platforms on DIFFERENT hosts still get
// different owners, which is the case the separation actually protects.
func (s BuildCustomizationSpec) TXTOwnerID() string {
	if h := sanitizeOwnerID(s.Host); h != "" {
		return "adhar-" + h
	}
	if s.ClusterName != "" {
		return "adhar-" + s.ClusterName
	}
	return "adhar"
}

// sanitizeOwnerID reduces a hostname to a stable, label-safe owner id.
func sanitizeOwnerID(host string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(host)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '.' || r == '-' || r == '_':
			// One separator shape, so "cloud.adhar.io" and "cloud-adhar-io"
			// cannot resolve to two different owners for one platform.
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// PackageCustomization defines how packages are customized
type PackageCustomization struct {
	// The json tag below carried a stray apostrophe (`name,omitempty'`) until
	// 2026-10-07. controller-gen does not read `omitempty'` as omitempty, so it
	// generated this field as REQUIRED — and the CustomPackage controller creates
	// GitRepository objects with no customization at all, which the API server
	// then rejected with `spec.customization.name: Required value`. One
	// character, and custom packages could not be delivered. Separated from the
	// doc comment by a blank line so it stays out of the CRD description;
	// guarded by TestNoStructTagIsMalformed.

	// Name is the name of the package to be customized. e.g. argocd
	Name string `json:"name,omitempty"`
	// FilePath is the absolute file path to a YAML file that contains Kubernetes manifests.
	FilePath string `json:"filePath,omitempty"`
}

// CoreServicesSpec defines the configuration for core services.
type CoreServicesSpec struct {
	Cilium  *HelmChartConfig `json:"cilium,omitempty"`
	Gateway *HelmChartConfig `json:"gateway,omitempty"`
	Gitea   *HelmChartConfig `json:"gitea,omitempty"`
	ArgoCD  *HelmChartConfig `json:"argocd,omitempty"`
	Values  []ValuesConfig   `json:"values,omitempty"`
}

// AddonSpec defines the configuration for an addon.
type AddonSpec struct {
	Name   string         `json:"name"`
	Chart  ChartSpec      `json:"chart"`
	Values []ValuesConfig `json:"values,omitempty"`
}

// EnvironmentProvider defines the provider for an environment.
type EnvironmentProvider string

// HelmChartConfig defines the configuration for a Helm chart.
type HelmChartConfig struct {
	Chart  ChartSpec      `json:"chart"`
	Values []ValuesConfig `json:"values,omitempty"`
}

// ChartSpec defines the specification for a Helm chart.
type ChartSpec struct {
	Repository string `json:"repository"`
	Name       string `json:"name"`
	Version    string `json:"version"`
}

// ValuesConfig defines a key-value pair for Helm chart values.
type ValuesConfig struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// AdharPlatformStatus defines the observed state of AdharPlatform.
type AdharPlatformStatus struct {
	// ObservedGeneration is the 'Generation' of the resource that was last processed by the controller.
	// +optional
	ObservedGeneration int64            `json:"observedGeneration,omitempty"`
	ArgoCD             ArgoCDStatus     `json:"ArgoCD,omitempty"`
	Gateway            GatewayStatus    `json:"gateway,omitempty"`
	Gitea              GiteaStatus      `json:"gitea,omitempty"`
	Crossplane         CrossplaneStatus `json:"crossplane,omitempty"`
	// GitOps reports platform Application convergence after the ApplicationSet
	// is applied.
	// +optional
	GitOps *GitOpsSyncStatus `json:"gitOps,omitempty"`

	// Autoscaling reports the node autoscaler's view of the cluster.
	// +optional
	Autoscaling *AutoscalingStatus `json:"autoscaling,omitempty"`

	// Conditions represent the latest observations of the platform's state.
	// Types: ArgoCDReady, GatewayReady, GiteaReady, CrossplaneReady,
	// GitOpsReady, and the aggregate Ready.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Fleet rolls up the DataPlanes attached to this control plane
	// (ADR-0023). Maintained by the DataPlane controller.
	// +optional
	Fleet *FleetStatus `json:"fleet,omitempty"`
}

// FleetStatus summarises the data planes registered with the control plane.
type FleetStatus struct {
	// DataPlanes is the number of DataPlane objects.
	DataPlanes int `json:"dataPlanes"`
	// Ready is how many of them report the Ready condition True.
	Ready int `json:"ready"`
	// Planes lists every data plane with its readiness and placed-app count.
	// +optional
	Planes []FleetPlane `json:"planes,omitempty"`
}

// FleetPlane is one data plane in the fleet roll-up.
type FleetPlane struct {
	Name string `json:"name"`
	Mode string `json:"mode,omitempty"`
	// +optional
	Ready bool `json:"ready"`
	// +optional
	Apps int `json:"apps,omitempty"`
	// +optional
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`
}

type CrossplaneStatus struct {
	Available           bool `json:"available,omitempty"`
	ControlPlaneApplied bool `json:"controlPlaneApplied,omitempty"`
}

type GiteaStatus struct {
	Available                bool   `json:"available,omitempty"`
	ExternalURL              string `json:"externalURL,omitempty"`
	InternalURL              string `json:"internalURL,omitempty"`
	AdminUserSecretName      string `json:"adminUserSecretNameecret,omitempty"`
	AdminUserSecretNamespace string `json:"adminUserSecretNamespace,omitempty"`
	RepositoriesCreated      bool   `json:"repositoriesCreated,omitempty"`
}

type ArgoCDStatus struct {
	Available   bool `json:"available,omitempty"`
	AppsCreated bool `json:"appsCreated,omitempty"`
}

// GitOpsSyncStatus is how far the platform ApplicationSet's Applications
// have converged to Synced + Healthy; maintained by the convergence driver
// (adharplatform/gitops_converge.go) and shown by `adhar up`.
type GitOpsSyncStatus struct {
	// +optional
	ApplicationsTotal int `json:"applicationsTotal,omitempty"`
	// +optional
	ApplicationsHealthy int `json:"applicationsHealthy,omitempty"`
	// Pending names the Applications not yet Synced + Healthy (capped).
	// +optional
	Pending []string `json:"pending,omitempty"`
}

type GatewayStatus struct {
	Available bool `json:"available,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// AdharPlatform is the Schema for the adharplatforms API.
type AdharPlatform struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AdharPlatformSpec   `json:"spec,omitempty"`
	Status AdharPlatformStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// AdharPlatformList contains a list of AdharPlatform.
type AdharPlatformList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AdharPlatform `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AdharPlatform{}, &AdharPlatformList{})
}

func (l *AdharPlatform) GetArgoProjectName() string {
	return fmt.Sprintf("%s-%s-gitserver", globals.ProjectName, l.Name)
}

func (l *AdharPlatform) GetArgoApplicationName(name string) string {
	return fmt.Sprintf("%s-%s-gitserver-%s", globals.ProjectName, l.Name, name)
}
