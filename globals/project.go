package globals

const (
	ProjectName string = "adhar"

	// Default cluster name for Kind clusters
	DefaultClusterName string = "adhar"

	// DefaultKubernetesVersion is the version Adhar provisions on EVERY
	// provider unless `adhar up --kube-version` or the environment's
	// `kubeVersion`/`version` pins another. kubeadm-built clusters install the
	// newest patch of its minor from pkgs.k8s.io; Kind boots
	// `kindest/node:<version>` and refuses EARLY when that image is not
	// published yet (kind.EnsureNodeImage); a managed service is asked for its
	// minor and refuses one it does not offer, naming the newest it does.
	DefaultKubernetesVersion string = "v1.38.0"

	// Cloud Providers
	CloudProviderGKE   string = "gke"
	CloudProviderAWS   string = "aws"
	CloudProviderDO    string = "do"
	CloudProviderAzure string = "azure"
	CloudProviderCivo  string = "civo"
	CloudProviderKind  string = "kind"

	// Git Providers
	GitProviderGitea     string = "gitea"
	GitProviderGitlab    string = "gitlab"
	GitProviderGithub    string = "github"
	GitProviderBitbucket string = "bitbucket"

	// Default namespaces for platform components
	AdharSystemNamespace string = "adhar-system"

	// Default secret names
	SelfSignedCertSecretName = "adhar-cert"
	SelfSignedCertCMName     = "adhar-cert"
	SelfSignedCertCMKeyName  = "ca.crt"
	DefaultSANWildcard       = "*.adhar.localtest.me"
	DefaultHostName          = "adhar.localtest.me"

	// PlatformEnvironmentsCSV is the canonical promotion chain, comma-joined.
	//
	// dev -> test -> prod, with prod held for a person. These three names are
	// load-bearing in more places than is obvious: the namespaces `adhar up`
	// creates, every application's Kargo pipeline, the environments GitOps
	// repo, the CLI, and now the hostname a scaffolded app is published on and
	// the Gateway listeners that terminate TLS for it. They drifted once
	// already — the Kargo pipeline shipped staging/production while the
	// environments repo held development/staging/testing/production — so they
	// live here and every consumer reads them rather than repeating a literal.
	//
	// A string constant rather than a slice because Go has no constant slices
	// and a package-level var is mutable; PlatformEnvironments() returns it.
	PlatformEnvironmentsCSV = "dev,test,prod"

	// KeycloakRealm is the platform realm every Adhar service authenticates
	// against, and KeycloakCLIClientID is its public, direct-grant OIDC client.
	// Both are named in three places that MUST agree — `adhar auth` (the CLI
	// session), the kube-apiserver's --oidc-* flags when `oidcAuth: "true"` is
	// set on an environment, and the realm the keycloak package provisions — so
	// they live here rather than being re-spelled per package.
	KeycloakRealm       = "adhar"
	KeycloakCLIClientID = "adhar-cli"

	// KubernetesOIDCAudience is what kube-apiserver's --oidc-client-id must be,

	// NodeCSIStartupTaint is placed on a freshly joined worker (kubelet
	// --register-with-taints) and removed by the node autoscaler once the node's
	// CSINode reports a storage driver. Without it the scheduler sees no attach
	// limit on a node whose CSI plugin has not registered yet and packs it past
	// the cloud's per-node volume ceiling (11 attachments on a 7-volume
	// DigitalOcean droplet, observed twice). Tolerated by DaemonSets, so the CNI
	// and the CSI node plugin still start; everything else waits.
	NodeCSIStartupTaint = "node.adhar.io/csi-not-ready"

	// The batch node pool (design 0025 D14, Phase 4). A pool node registers
	// with label BatchNodePoolLabel=BatchNodePoolValue and taint
	// BatchNodePoolTaintKey=BatchNodePoolTaintValue:NoSchedule, so nothing but
	// a batch run lands on it; core/adhar-batch's adhar-batch-node-pool policy
	// adds the toleration and a PREFERRED affinity to batch run pods while a
	// pool node exists. BatchNodeGroupName is the pool's node group: reserved,
	// because a compute-mode worker is recognised as a pool node by the
	// `-<group>-<index>` suffix every provider names its machines with.
	BatchNodeGroupName      = "batch"
	BatchNodePoolLabel      = "adhar.io/node-pool"
	BatchNodePoolValue      = "batch"
	BatchNodePoolTaintKey   = "adhar.io/batch"
	BatchNodePoolTaintValue = "true"

	// ControlPlaneNodeRole is the role segment of a compute-mode control-plane
	// machine's name, `<cluster>-cp-<n>`, which is also its Kubernetes node name
	// (platform/providers/node_names.go). LegacyControlPlaneNodeRole is the one
	// clusters built before simple names carry (`<…>-master-<n>`). Both are
	// reserved as node-group names: a group called `cp` would name its workers
	// exactly like the control plane.
	ControlPlaneNodeRole       = "cp"
	LegacyControlPlaneNodeRole = "master"

	// The models node pool: the node group self-hosted models are served from
	// (globalSettings.ai.models). Same shape as the batch pool — the shared
	// adhar.io/node-pool label with its own value, and its own NoSchedule taint
	// so nothing but a model lands there. ModelNodeGroupName is reserved for the
	// same reason as BatchNodeGroupName: a compute-mode worker is recognised as a
	// pool node by its `-models-<index>` machine-name suffix.
	ModelNodeGroupName      = "models"
	ModelNodePoolValue      = "models"
	ModelNodePoolTaintKey   = "adhar.io/models"
	ModelNodePoolTaintValue = "true"
	// GPUPresentLabel marks a node with an NVIDIA GPU the device plugin
	// advertises as GPUResourceName. The Model composition picks vLLM on a
	// models-pool node carrying it, llama.cpp otherwise.
	GPUPresentLabel = "nvidia.com/gpu.present"
	GPUResourceName = "nvidia.com/gpu"

	// and it is NOT KeycloakCLIClientID. A token minted by `adhar auth` carries
	// `azp: adhar-cli` (the client that asked for it) but `aud: [kubernetes,
	// account]` — and the API server matches the AUDIENCE. Setting
	// --oidc-client-id=adhar-cli makes every token fail with a bare
	// "Unauthorized", because the audience does not contain it. The Kind config
	// (platform/providers/kind/resources/kind.yaml.tmpl) has always used
	// "kubernetes"; the comment in security/keycloak/manifests/k8s-rbac.yaml said
	// "adhar-cli" and was simply wrong.
	KubernetesOIDCAudience = "kubernetes"

	// ArgoCDResourcesFinalizer is the ONLY finalizer name ArgoCD honours for
	// cascade deletion. The `argocd.` segment is not optional: the API server
	// accepts any finalizer string, so the shortened
	// `resources-finalizer.argoproj.io` is stored and then never removed by
	// anything — the Application hangs in Terminating and the resources it owns
	// are never pruned. Four ApplicationSets and this controller all carried the
	// short form, which is why closing a preview PR left its Application and
	// namespace behind.
	ArgoCDResourcesFinalizer = "resources-finalizer.argocd.argoproj.io"

	// GiteaPlatformOrg is the Gitea organization owning the platform GitOps
	// repos (packages, environments). Keycloak groups map onto its teams via
	// the auth source's --group-team-map (gitea-oauth-config.yaml):
	// platform-admin -> Owners,
	// platform-developer -> developers (read),
	// platform-viewer -> viewers (read). Membership syncs on every SSO login.
	GiteaPlatformOrg = "adhar"

	// Gitea bootstrap admin credentials. Day-0 values; rotated adhar-controlplane by
	// the credential-rotation package. Also present in the embedded gitea
	// manifest and platform/stack/argocd-auth.yaml — keep in sync.
	GiteaAdminUser     = "gitea_admin"
	GiteaAdminPassword = "r8sA8CPHD9!bt6d"

	// Platform GitOps repository names created under GiteaPlatformOrg.
	GitOpsRepoPackages     = "packages"
	GitOpsRepoEnvironments = "environments"
	// ClusterSpecConfigMapName holds the provider facts the adhar-controlplane
	// controllers need to talk back to the cloud the cluster was created on
	// (provider, region, cluster name, node group, instance size, Kubernetes
	// version, plus the sanitized provider config as JSON). The CLI writes it
	// at bootstrap because nothing else in the cluster knows how it was made;
	// the node autoscaler reads it to reconstruct the same provider client
	// `adhar cluster scale` uses. It carries no credentials.
	ClusterSpecConfigMapName = "adhar-cluster-spec"

	// ClusterSpecClusterModeKey is the key in ClusterSpecConfigMapName holding
	// the cluster mode — "compute", "managed" or "provided". The adhar-controlplane
	// controllers cannot infer it: a provided cluster looks like any other from
	// the inside, and it is the difference between installing the platform's own
	// CNI and leaving the operator's networking alone.
	ClusterSpecClusterModeKey = "clusterMode"

	// ClusterSpecGatewayAddressesKey holds the comma-separated PUBLIC addresses
	// the platform edge answers on when the cluster has no cloud load balancer
	// (the Cilium Gateway in host-network mode). external-dns publishes these:
	// the Gateway's own status carries the nodes' private addresses, which in a
	// public zone resolve and never connect.
	ClusterSpecGatewayAddressesKey = "gatewayPublicAddresses"

	// ClusterSpecGatewayExposureKey holds how a PROVIDED cluster's edge is
	// reached ("loadBalancer" or "hostNetwork", the provider block's `edge:`).
	// Clusters the platform builds decide that from the provider and mode
	// alone (provider.GatewayHostNetworkRequired); a provided cluster is the
	// operator's, and only they know whether it has a load balancer.
	ClusterSpecGatewayExposureKey = "gatewayExposure"

	// ClusterSpecInstallIDKey holds the cluster's install id: generated once by
	// `adhar up` before the cluster was created, handed to its CSI driver so
	// every block volume carries it (adhar.io/cluster-id on EBS,
	// adhar-cluster-id elsewhere), and recorded in the CLI's state under
	// ~/.adhar/state/installs. Kept here too so a CLI on another machine can
	// learn it while the cluster is up; `adhar down` deletes exactly the
	// volumes carrying it. See platform/providers/volume_attribution.go.
	ClusterSpecInstallIDKey = "installID"

	// ClusterSSHSecretName holds the cluster's kubeadm SSH private key (key
	// "id_ed25519"), mirrored from ~/.adhar/clusters/<name>/ at bootstrap.
	// Joining a new worker means running kubeadm on the control plane over
	// SSH, so an adhar-controlplane autoscaler cannot work without it. Only created
	// for self-managed (kubeadm) clusters.
	ClusterSSHSecretName = "adhar-cluster-ssh"
	// ClusterSSHSecretKey is the key inside ClusterSSHSecretName.
	ClusterSSHSecretKey = "id_ed25519"

	// GitOpsRepoTemplates is the curated golden-path collection both the Console
	// and `adhar application deploy --template` instantiate — the single source
	// of truth for templates, served from Gitea rather than the local filesystem
	// or a hardcoded set.
	//
	// It is NOT created by bootstrap: the `adhar-libraries` package mirrors it
	// from github.com/adhar-io/adhar-templates, so the templates a platform
	// offers are the upstream ones and stay current without a release. Bootstrap
	// used to also seed a second, thinner `templates` repo from
	// platform/stack/templates/, which left the Console and the CLI disagreeing
	// about which collection was authoritative.
	GitOpsRepoTemplates = "adhar-templates"
	// GitOpsTemplatesPath is the directory inside GitOpsRepoTemplates holding one
	// directory per template (`<id>/template.yaml` plus the `skeleton/` tree it
	// renders).
	GitOpsTemplatesPath = "templates"
	// TemplatesUpstreamURL is where GitOpsRepoTemplates is mirrored FROM. Bootstrap
	// creates it as a Gitea pull mirror of this address, so the templates a platform
	// offers are the upstream ones and stay current without a platform release.
	TemplatesUpstreamURL = "https://github.com/adhar-io/adhar-templates.git"
)

var (
	Version   string = "0.0.1"   // Default version, set at build time
	GitCommit string = "unknown" // Default git commit, set at build time
	BuildDate string = "unknown" // Default build date, set at build time
)

// DefaultStorageClass is the platform's default StorageClass on self-managed
// cloud clusters: node-local volumes provisioned by local-path-provisioner.
//
// It is deliberately not the cloud's block class. A block volume occupies one
// of the VM's data-disk attach slots — 8 on an Azure Standard_E4bds_v5, 7 on a
// DigitalOcean droplet — and the enabled packages ask for roughly ninety
// PersistentVolumeClaims, so a four-worker cluster exhausts attach slots while
// still under half its CPU. `adhar-block` stays installed for the workloads
// that pin it.
const DefaultStorageClass = "adhar-local"

// BlockStorageClass is the cloud block-storage class, available but not the
// default. Workloads that need a volume to outlive its node ask for it by name.
const BlockStorageClass = "adhar-block"

// CIStorageClass is the class every CI workspace (Tekton volumeClaimTemplate)
// asks for. The controller publishes it as a copy of BlockStorageClass where the
// cloud has network block storage, and of the default class elsewhere (Kind,
// Civo, bring-your-own). A node-local workspace pins every task of a run to the
// node the clone landed on; when that node filled up, the 500m build and
// publish tasks sat unschedulable until the 1h pipeline timeout while other
// workers were 70% idle, and no autoscaling can help a node-pinned pod
// (Azure, release-adhar-kit/ui, 2026-10-18). A network volume follows the pod.
// The copy is always on an SSD tier: on a GCP pd-standard workspace (three
// IOPS at 4 GiB) the kit's tests ran 100-1000× slower and timed out
// (2026-11-11); see the controller's ciStorageParameters.
const CIStorageClass = "adhar-ci"
