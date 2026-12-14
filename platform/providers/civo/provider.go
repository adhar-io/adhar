package civo

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/civo/civogo"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"

	"k8s.io/client-go/tools/clientcmd"
)

// Register the Civo provider on package import
func init() {
	provider.DefaultFactory.RegisterProvider("civo", func(config map[string]interface{}) (provider.Provider, error) {
		civoConfig, err := parseProviderConfig(config)
		if err != nil {
			return nil, err
		}
		return NewProvider(civoConfig)
	})
}

// parseProviderConfig turns the generic provider map into a Civo Config, apart
// from the registration closure so the mapping can be tested without a token.
func parseProviderConfig(config map[string]interface{}) (*Config, error) {
	civoConfig := &Config{}

	// Parse authentication
	// Default: kubeadm on Civo instances. `clusterMode: managed` opts into
	// Civo's managed Kubernetes (k3s); everything above the cluster behaves
	// the same either way.
	mode, err := provider.ParseClusterMode(config)
	if err != nil {
		return nil, err
	}
	civoConfig.ClusterMode = mode
	if token, ok := config["token"].(string); ok {
		civoConfig.Token = token
	}
	// credentials_file is the generic key ToProviderMap emits; tokenFile is the
	// provider-native spelling. Both were dropped here, so a token kept in a
	// file never reached the provider.
	if tokenFile, ok := config["credentials_file"].(string); ok {
		civoConfig.TokenFile = tokenFile
	}
	if tokenFile, ok := config["tokenFile"].(string); ok {
		civoConfig.TokenFile = tokenFile
	}
	if useEnv, ok := config["useEnvironment"].(bool); ok {
		civoConfig.UseEnvironment = useEnv
	}
	if region, ok := config["region"].(string); ok {
		civoConfig.Region = region
	}
	// Set by `adhar down --purge-orphaned-volumes` / `adhar cluster delete
	// --purge-orphaned-volumes`; see deleteComputeCluster.
	if purge, ok := config["purgeOrphanedVolumes"].(bool); ok && purge {
		civoConfig.PurgeOrphanedVolumes = true
	}
	civoConfig.KeepClusterVolumes = provider.KeepClusterVolumesRequested(config)

	// Control-plane / worker split: top level first (environment
	// clusterConfig values and the adhar-controlplane autoscaler's recorded worker
	// size land there), then the `config:` section. `size` below remains the
	// legacy single size.
	civoConfig.ControlPlaneSize = provider.ConfigString(config, provider.KeyControlPlaneMachineType)
	civoConfig.WorkerSize = provider.ConfigString(config, provider.KeyWorkerMachineType)
	// The batch pool's own size, for a scale path that finds the pool empty.
	civoConfig.BatchSize = provider.ConfigString(config, provider.KeyBatchMachineType)
	// The models pool's size, likewise (provider.KeyModelMachineType).
	civoConfig.ModelSize = provider.ConfigString(config, provider.KeyModelMachineType)

	// Parse configuration section
	if configSection, ok := config["config"].(map[string]interface{}); ok {

		// Basic configuration
		if size, ok := configSection["size"].(string); ok {
			civoConfig.Size = size

		}
		if diskImage, ok := configSection["disk_image"].(string); ok {
			civoConfig.DiskImage = diskImage
			// Never read (see ComputeImage below); said so, not ignored.
			civoConfig.ignored = append(civoConfig.ignored, "disk_image (compute mode reads `image`; managed nodes use Civo's image)")
		}
		// Read as any scalar: YAML decodes `default_node_count: 3` as an int,
		// and the float64-only assertion silently dropped every value a
		// config file has ever given it (only a JSON round trip produced a
		// float).
		if n := provider.ConfigInt(map[string]interface{}{"config": configSection}, "default_node_count"); n > 0 {
			civoConfig.DefaultNodeCount = n
		}
		// The compute-mode instance image (a Civo disk-image name). Defaults
		// to Ubuntu 22.04 (`ubuntu-jammy`), the image compute mode has always
		// used. NOT disk_image: that key has never been read by either mode,
		// and starting to honour it would move every compute config that
		// carries it to a different OS on its next create.
		civoConfig.ComputeImage = provider.ConfigString(map[string]interface{}{"config": configSection}, "image", "computeImage")

		// Network configuration
		if networkID, ok := configSection["network_id"].(string); ok {
			civoConfig.NetworkID = networkID
		}
		if networkLabel, ok := configSection["network_label"].(string); ok {
			civoConfig.NetworkLabel = networkLabel
		}
		if reuseNetwork, ok := configSection["reuse_existing_network"].(bool); ok {
			civoConfig.ReuseExistingNetwork = reuseNetwork
			civoConfig.ignored = append(civoConfig.ignored, "reuse_existing_network (a compute cluster always reuses its own network by label; name another with network_id)")
		}

		// SSH configuration
		if sshKeys, ok := configSection["ssh_key_ids"].([]interface{}); ok {
			for _, key := range sshKeys {
				if keyStr, ok := key.(string); ok {
					civoConfig.SSHKeyIDs = append(civoConfig.SSHKeyIDs, keyStr)
				}
			}
			if len(civoConfig.SSHKeyIDs) > 0 {
				civoConfig.ignored = append(civoConfig.ignored, "ssh_key_ids (Civo gives an instance ONE key, and compute mode registers the cluster's own: the key adhar drives kubeadm with)")
			}
		}

		// Parse tags
		if tags, ok := configSection["tags"].([]interface{}); ok {
			for _, tag := range tags {
				if tagStr, ok := tag.(string); ok {
					civoConfig.Tags = append(civoConfig.Tags, tagStr)
				}
			}
		}

		// Parse firewall rules
		if firewallRules, ok := configSection["firewall_rules"].([]interface{}); ok {
			for _, rule := range firewallRules {
				if ruleMap, ok := rule.(map[string]interface{}); ok {
					fwRule := FirewallRuleConfig{}

					if direction, ok := ruleMap["direction"].(string); ok {
						fwRule.Direction = direction
					}
					if protocol, ok := ruleMap["protocol"].(string); ok {
						fwRule.Protocol = protocol
					}
					if startPort, ok := ruleMap["start_port"].(string); ok {
						fwRule.StartPort = startPort
					}
					if endPort, ok := ruleMap["end_port"].(string); ok {
						fwRule.EndPort = endPort
					}
					if cidr, ok := ruleMap["cidr"].(string); ok {
						fwRule.Cidr = cidr
					}
					if label, ok := ruleMap["label"].(string); ok {
						fwRule.Label = label
					}

					civoConfig.FirewallRules = append(civoConfig.FirewallRules, fwRule)
				}
			}
		}
	}

	return civoConfig, nil
}

type Provider struct {
	client           *civogo.Client
	config           *Config
	clusters         map[string]*types.Cluster
	resourceTrackers map[string]*ResourceTracker
	// token is the RESOLVED API token, retained for the adhar-controlplane cloud
	// integration (the kube-system/civo-api-access Secret the CCM and CSI read).
	//
	// It cannot be taken from config.Token at that point: the token legitimately
	// arrives from CIVO_TOKEN or a token file, and in both cases config.Token stays
	// empty. The integration read config.Token, so `useEnvironment: true` — the way
	// every shipped example does it, precisely to keep the token out of a committed
	// file — wrote an EMPTY api-key into the Secret. The CCM then crash-looped on
	// "CIVO_API_URL, CIVO_API_KEY, CIVO_REGION, CIVO_CLUSTER_ID environment
	// variables must be set", never removed the uninitialized taint, and the
	// Gateway's LoadBalancer never got an address. DigitalOcean's provider keeps the
	// same field for the same reason.
	token string

	// volumeAPI, when set, replaces client for the volume step (volumes.go).
	// Tests set it.
	volumeAPI civoVolumeAPI
}

type Config struct {
	Token          string `json:"token"`
	TokenFile      string `json:"tokenFile,omitempty"`
	UseEnvironment bool   `json:"useEnvironment,omitempty"`

	// ClusterMode selects how clusters are created:
	//   "compute" (default) — raw Civo instances + kubeadm, Kubernetes managed
	//   by adhar itself (Cilium replaces kube-proxy during bootstrap, matching
	//   the local Kind flow).
	//   "managed" — Civo's managed Kubernetes service (k3s).
	ClusterMode string `json:"clusterMode,omitempty"`

	Region string `json:"region"`
	// Size is the legacy single size (`size`): it sizes every node nothing more
	// specific sizes. ControlPlaneSize / WorkerSize separate the roles; the
	// defaults are provider.MachineDefaultsFor("civo") — note compute mode takes
	// INSTANCE sizes (g3.*) while managed pools take KUBE sizes (g4s.kube.*).
	Size             string `json:"size"`
	ControlPlaneSize string `json:"controlPlaneSize,omitempty"`
	WorkerSize       string `json:"workerSize,omitempty"`
	// BatchSize is the batch node pool's instance size
	// (environments[].batchPool.machineType, provider.KeyBatchMachineType): what
	// a compute scale path gives a pool node when the pool has no member to copy.
	BatchSize            string               `json:"batchSize,omitempty"`
	ModelSize            string               `json:"modelSize,omitempty"` // the models pool's (provider.KeyModelMachineType)
	ComputeImage         string               `json:"computeImage,omitempty"`
	DiskImage            string               `json:"diskImage"`
	DefaultNodeCount     int                  `json:"defaultNodeCount"`
	NetworkID            string               `json:"networkId,omitempty"`
	NetworkLabel         string               `json:"networkLabel,omitempty"`
	ReuseExistingNetwork bool                 `json:"reuseExistingNetwork,omitempty"`
	SSHKeyIDs            []string             `json:"sshKeyIds,omitempty"`
	FirewallRules        []FirewallRuleConfig `json:"firewallRules,omitempty"`
	// ignored names the configuration keys that were given and that this
	// provider does not act on, for the preflight to say so (ignoredChecks).
	ignored []string
	Tags    []string `json:"tags,omitempty"`

	// PurgeOrphanedVolumes extends teardown to unattached pvc-* volumes that no
	// other cluster claims. Off by default and never inferred: an unattached CSI
	// volume looks identical whether its cluster is gone or is being rebuilt, so
	// deleting one is the operator's call — `adhar down --purge-orphaned-volumes`.
	PurgeOrphanedVolumes bool `json:"purgeOrphanedVolumes,omitempty"`

	// KeepClusterVolumes is set by `adhar down` (provider.KeepClusterVolumesOption):
	// the cluster's volumes are left for its volume step, which lists them,
	// asks, deletes and verifies.
	KeepClusterVolumes bool `json:"keepClusterVolumes,omitempty"`
}

type FirewallRuleConfig struct {
	Direction string `json:"direction"`
	Protocol  string `json:"protocol"`
	StartPort string `json:"startPort"`
	EndPort   string `json:"endPort"`
	Cidr      string `json:"cidr"`
	Label     string `json:"label"`
}

type NodeInfo struct {
	Name       string
	InstanceID string
	PublicIP   string
	PrivateIP  string
	Size       string
	IsMaster   bool
	PrivateKey string
	PublicKey  string
	CreatedAt  time.Time
}

type ClusterInfrastructure struct {
	NetworkID     string
	NetworkLabel  string
	FirewallID    string
	FirewallLabel string
	MasterNodes   []NodeInfo
	WorkerNodes   []NodeInfo
	K3sToken      string
}

type ResourceTracker struct {
	Region    string
	Networks  []string
	Firewalls []string
	Instances []string
	CreatedAt time.Time
	UpdatedAt time.Time
}

func NewProvider(config *Config) (*Provider, error) {
	log.Println("Initializing Civo provider...")

	var token string
	switch {
	case config.Token != "":
		token = config.Token
	case config.TokenFile != "":
		tokenBytes, err := os.ReadFile(config.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read token file %s: %w", config.TokenFile, err)
		}
		token = strings.TrimSpace(string(tokenBytes))
	case config.UseEnvironment:
		token = tokenFromEnv()
		if token == "" {
			return nil, fmt.Errorf("CIVO_TOKEN (or CIVO_API_KEY) environment variable is not set")
		}
	default:
		// The DNS and Crossplane credential steps already fall back to the
		// environment; the provider refusing to was the one step that failed.
		token = tokenFromEnv()
		if token == "" {
			return nil, fmt.Errorf("Civo token is required (provide token, tokenFile, or set CIVO_TOKEN)")
		}
	}

	if config.Region == "" {
		config.Region = provider.MachineDefaultsFor("civo").Region
	}
	// No Size default here any more: it was g4s.kube.medium (2 vCPU) for the
	// control plane and every worker in both modes. Sizes resolve per role.
	if config.DefaultNodeCount == 0 {
		config.DefaultNodeCount = 3
	}

	client, err := newCivoClient(token, config.Region)
	if err != nil {
		return nil, fmt.Errorf("failed to create Civo client: %w", err)
	}

	return &Provider{
		client:           client,
		config:           config,
		clusters:         make(map[string]*types.Cluster),
		resourceTrackers: make(map[string]*ResourceTracker),
		token:            token,
	}, nil
}

// Provider interface implementation
func (p *Provider) Name() string {
	return "civo"
}

func (p *Provider) Region() string {
	return p.config.Region
}

func (p *Provider) Authenticate(ctx context.Context, credentials *types.Credentials) error {
	return nil
}

func (p *Provider) ValidatePermissions(ctx context.Context) error {
	_, err := p.client.ListInstances(1, 1)
	return err
}

func (p *Provider) CreateCluster(ctx context.Context, spec *types.ClusterSpec) (*types.Cluster, error) {
	// Default mode: self-managed Kubernetes on raw instances. The managed k3s
	// service is an explicit opt-in via cluster_mode: k3s.
	switch strings.ToLower(p.config.ClusterMode) {
	case "", "compute", "instances", "self-managed":
		return p.createComputeCluster(ctx, spec)
	case "k3s", "managed":
		// fall through to the managed k3s implementation below
	default:
		return nil, fmt.Errorf("unknown clusterMode %q (expected \"compute\" or \"managed\")", p.config.ClusterMode)
	}

	log.Printf("Creating managed Civo Kubernetes cluster: %s in region %s", spec.Name, p.config.Region)

	if err := p.validateClusterSpec(spec); err != nil {
		return nil, fmt.Errorf("invalid cluster spec: %w", err)
	}

	// Resolve the requested Kubernetes version to a concrete Civo version.
	// A create cannot tell an explicit pin of the platform default from no pin
	// at all, so the default resolves to Civo's stable release (pickCivoVersion).
	version, err := p.resolveCivoVersion(spec.Version, false)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve Civo Kubernetes version: %w", err)
	}

	// Build node pools from the requested node groups, defaulting to the
	// provider's configured size/count when none are supplied.
	pools := p.buildCivoPools(spec)
	targetNodes := 0
	var plan []string
	for _, pool := range pools {
		targetNodes += pool.Count
		for i := 0; i < pool.Count; i++ {
			plan = append(plan, pool.Size)
		}
	}
	// The same quota preflight the compute path runs. The managed path never
	// had one, so an account out of volumes built the cluster and stalled on
	// Gitea's first PersistentVolumeClaim (2026-10-17).
	if err := p.checkQuota(plan); err != nil {
		return nil, err
	}

	tags := strings.Join(append([]string{"adhar-cluster", spec.Name}, p.config.Tags...), " ")

	clusterConfig := &civogo.KubernetesClusterConfig{
		Name:              spec.Name,
		Region:            p.config.Region,
		NumTargetNodes:    targetNodes,
		TargetNodesSize:   pools[0].Size,
		KubernetesVersion: version,
		NetworkID:         p.config.NetworkID,
		Tags:              tags,
		Pools:             pools,
		// Civo builds the cluster WITH Cilium, which is the platform's data path
		// (kubeProxyReplacement, and the Gateway is a Cilium Gateway).
		//
		// This is also why the controller must never install its own Cilium here:
		// on 2026-10-07 it did, Server-Side Apply took over the cluster-scoped
		// ClusterRoleBinding `cilium`, the cluster's own agent lost its
		// permissions, and a managed cluster ended up with NO working CNI — every
		// pod Pending, `adhar up` hung at the Argo CD stage. See
		// `adharplatform/cilium_foreign.go`; the agreement between this line and
		// that skip is what makes managed mode work.
		CNIPlugin: "cilium",
		// Opt OUT of Civo's default marketplace applications. Leaving this empty
		// does not mean "none": the API applies every application marked default,
		// and `GET /v2/kubernetes/applications` reports two of them —
		// traefik2-nodeport and metrics-server (checked 2026-10-07).
		//
		// Both collide with what the platform installs itself:
		//
		//   * traefik2-nodeport is a second ingress implementation. This platform
		//     replaced ingress-nginx with the Cilium Gateway (ADR/CLAUDE.md), and
		//     Traefik would claim node ports and answer on hostnames the Gateway
		//     is supposed to own.
		//   * metrics-server duplicates the observability/metrics-server package.
		//     Two installs register the same aggregated APIService
		//     (v1beta1.metrics.k8s.io); whichever loses leaves `kubectl top` and
		//     every HPA reading from an endpoint that may not be serving — the
		//     same class of breakage kubescape's aggregated APIService caused.
		//
		// A leading "-" removes a default application.
		Applications: civoRemovedDefaultApps,
	}

	created, err := p.client.NewKubernetesClusters(clusterConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create Civo Kubernetes cluster %q: %w", spec.Name, err)
	}

	log.Printf("Civo cluster %s created (id=%s), waiting for it to become ready", spec.Name, created.ID)
	ready, err := p.waitForCivoClusterReady(ctx, created.ID)
	if err != nil {
		return nil, fmt.Errorf("Civo cluster %s did not become ready: %w", spec.Name, err)
	}

	cluster := p.civoToCluster(ready)
	p.clusters[cluster.ID] = cluster

	return cluster, nil
}

// resolveCivoVersion resolves the requested Kubernetes version to a Civo k3s
// version; see pickCivoVersion for the rules.
func (p *Provider) resolveCivoVersion(requested string, explicit bool) (string, error) {
	versions, err := p.client.ListAvailableKubernetesVersions()
	if err != nil {
		return "", fmt.Errorf("failed to list available Civo Kubernetes versions: %w", err)
	}
	v, warning, err := pickCivoVersion(versions, requested, explicit)
	if warning != "" {
		log.Printf("Warning: %s", warning)
	}
	return v, err
}

// pickCivoVersion chooses a Civo k3s version.
//
//   - Only k3s versions count: Civo lists talos images in the same call, and a
//     talos "1.27.0" is not a k3s 1.27.
//   - The platform DEFAULT (globals.DefaultKubernetesVersion, what an unpinned
//     environment carries) resolves to Civo's own stable default. Matching it
//     by prefix put every managed Civo cluster on Civo's newest build, typed
//     `development` (1.37.0-k3s1 on 2026-12-13, beside a stable default of
//     1.35.0-k3s1) — and every one of those clusters lost its API minutes
//     into the GitOps sync.
//   - An explicit pin matches by minor (1.36, v1.36.0 → the newest 1.36.x),
//     stable before development, never deprecated unless named exactly; a
//     full Civo version (1.37.0-k3s1) is taken as written. A development
//     build is allowed but named in the warning.
//   - A version that matches nothing is an error. It used to fall back to the
//     newest listed version, which as an upgrade target could mean a
//     different minor than the operator asked for.
func pickCivoVersion(versions []civogo.KubernetesVersion, requested string, explicit bool) (version, warning string, err error) {
	var k3s []civogo.KubernetesVersion
	for _, v := range versions {
		if v.ClusterType == "" || strings.EqualFold(v.ClusterType, "k3s") {
			k3s = append(k3s, v)
		}
	}
	if len(k3s) == 0 {
		return "", "", fmt.Errorf("Civo lists no k3s Kubernetes versions")
	}
	want := strings.TrimPrefix(strings.TrimSpace(requested), "v")
	for _, v := range k3s {
		if want != "" && v.Version == want {
			if !strings.EqualFold(v.Type, "stable") {
				warning = fmt.Sprintf("Civo Kubernetes %s is a %s build, not Civo's stable release", v.Version, v.Type)
			}
			return v.Version, warning, nil
		}
	}
	if want == "" || (!explicit && requested == globals.DefaultKubernetesVersion) {
		for _, v := range k3s {
			if v.Default {
				if want != "" && provider.ManagedVersion(want) != provider.ManagedVersion(v.Version) {
					warning = fmt.Sprintf("using Civo's stable Kubernetes %s rather than its %s build of the platform default %s; pin kubeVersion to %s to choose that build",
						v.Version, civoTypeOf(k3s, provider.ManagedVersion(want)), requested, civoNewest(k3s, provider.ManagedVersion(want)))
				}
				return v.Version, warning, nil
			}
		}
		if want == "" {
			return "", "", fmt.Errorf("Civo marks no k3s version as its default; set kubeVersion")
		}
	}
	minor := provider.ManagedVersion(want)
	var best *civogo.KubernetesVersion
	rank := func(t string) int {
		switch strings.ToLower(t) {
		case "stable":
			return 2
		case "development":
			return 1
		}
		return 0
	}
	for i, v := range k3s {
		if provider.ManagedVersion(v.Version) != minor || strings.EqualFold(v.Type, "deprecated") {
			continue
		}
		if best == nil || rank(v.Type) > rank(best.Type) ||
			(rank(v.Type) == rank(best.Type) && civoPatch(v.Version) > civoPatch(best.Version)) {
			best = &k3s[i]
		}
	}
	if best == nil {
		return "", "", fmt.Errorf("Civo offers no supported k3s %s (asked for %q); available: %s", minor, requested, civoVersionList(k3s))
	}
	if !strings.EqualFold(best.Type, "stable") {
		warning = fmt.Sprintf("Civo Kubernetes %s is a %s build, not Civo's stable release", best.Version, best.Type)
	}
	return best.Version, warning, nil
}

// civoVersionLess compares two Civo k3s versions (1.35.0-k3s1) by
// major.minor.patch.
func civoVersionLess(a, b string) bool {
	parse := func(v string) [3]int {
		var out [3]int
		for i, part := range strings.SplitN(strings.SplitN(strings.TrimPrefix(v, "v"), "-", 2)[0], ".", 3) {
			out[i], _ = strconv.Atoi(part)
		}
		return out
	}
	x, y := parse(a), parse(b)
	for i := range x {
		if x[i] != y[i] {
			return x[i] < y[i]
		}
	}
	return false
}

func civoPatch(v string) int {
	parts := strings.SplitN(strings.SplitN(v, "-", 2)[0], ".", 3)
	if len(parts) < 3 {
		return 0
	}
	n, _ := strconv.Atoi(parts[2])
	return n
}

func civoTypeOf(vs []civogo.KubernetesVersion, minor string) string {
	if v := civoNewest(vs, minor); v != "" {
		for _, x := range vs {
			if x.Version == v {
				return x.Type
			}
		}
	}
	return "unlisted"
}

func civoNewest(vs []civogo.KubernetesVersion, minor string) string {
	best := ""
	for _, v := range vs {
		if provider.ManagedVersion(v.Version) == minor && (best == "" || civoPatch(v.Version) > civoPatch(best)) {
			best = v.Version
		}
	}
	if best == "" {
		return minor
	}
	return best
}

func civoVersionList(vs []civogo.KubernetesVersion) string {
	var out []string
	for _, v := range vs {
		if !strings.EqualFold(v.Type, "deprecated") {
			out = append(out, v.Version+" ("+v.Type+")")
		}
	}
	return strings.Join(out, ", ")
}

// buildCivoPools converts the cluster spec node groups into Civo pool configs.
// civoRemovedDefaultApps opts a managed cluster out of Civo's default
// applications. The platform brings its own ingress (Cilium Gateway) and its own
// metrics-server, and two of either is worse than none.
const civoRemovedDefaultApps = "-traefik2-nodeport,-metrics-server"

// controlPlaneSize is the compute-mode control plane's instance size.
func (c *Config) controlPlaneSize(spec *types.ClusterSpec) string {
	fromSpec := ""
	if spec != nil {
		fromSpec = spec.ControlPlane.InstanceType
	}
	return provider.ControlPlaneSize("civo", fromSpec, c.ControlPlaneSize, c.Size)
}

// workerSize is a worker's size: the node group's own, else what the group's
// existing members run (scale paths), else the configured/default size.
func (c *Config) workerSize(groupSize, membersSize string, managed bool) string {
	return provider.WorkerSize("civo", managed, groupSize, membersSize, c.WorkerSize, c.Size)
}

// scaleWorkerSize is the instance size a compute scale path gives a new node of a
// group: the size its members run, else — for the batch pool, when it is empty —
// the pool's configured size, else the configured/default worker size.
func (c *Config) scaleWorkerSize(nodeGroup, membersSize string) string {
	groupSize := provider.EmptyBatchGroupType(nodeGroup, membersSize, c.BatchSize)
	if groupSize == "" {
		groupSize = provider.EmptyModelGroupType(nodeGroup, membersSize, c.ModelSize)
	}
	return c.workerSize(groupSize, membersSize, false)
}

func (p *Provider) buildCivoPools(spec *types.ClusterSpec) []civogo.KubernetesClusterPoolConfig {
	var pools []civogo.KubernetesClusterPoolConfig
	for _, ng := range spec.NodeGroups {
		// The group's taints too (civoPoolConfigFor): without them a Civo pool
		// built for the batch node pool (design 0025 D14) carried the pool's
		// label but not its NoSchedule taint, so every general pod could land
		// there.
		pools = append(pools, p.civoPoolConfigFor(ng))
	}
	if len(pools) == 0 {
		pools = append(pools, civogo.KubernetesClusterPoolConfig{
			Region: p.config.Region,
			Count:  p.config.DefaultNodeCount,
			Size:   p.config.workerSize("", "", true),
		})
	}
	return pools
}

// waitForCivoClusterReady polls the Civo API until the cluster is ready or the
// context/timeout expires.
// civoReadyPollInterval is how often a create re-reads a cluster it waits on.
var civoReadyPollInterval = 20 * time.Second

func (p *Provider) waitForCivoClusterReady(ctx context.Context, clusterID string) (*civogo.KubernetesCluster, error) {
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()

	ticker := time.NewTicker(civoReadyPollInterval)
	defer ticker.Stop()

	for {
		cluster, err := p.client.GetKubernetesCluster(clusterID)
		if err == nil {
			if cluster.Ready {
				return cluster, nil
			}
			log.Printf("Civo cluster %s status: %s (ready=%t)", clusterID, cluster.Status, cluster.Ready)
		} else {
			log.Printf("Warning: failed to poll Civo cluster %s: %v", clusterID, err)
		}

		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("timed out waiting for Civo cluster %s to become ready: %w", clusterID, waitCtx.Err())
		case <-ticker.C:
		}
	}
}

// civoToCluster maps a Civo KubernetesCluster to the provider-agnostic type.
func (p *Provider) civoToCluster(c *civogo.KubernetesCluster) *types.Cluster {
	status := types.ClusterStatusUnknown
	switch {
	case c.Ready:
		status = types.ClusterStatusRunning
	case strings.EqualFold(c.Status, "BUILDING"), strings.EqualFold(c.Status, "INSTANCE-CREATE"):
		status = types.ClusterStatusCreating
	case strings.EqualFold(c.Status, "DELETING"):
		status = types.ClusterStatusDeleting
	case strings.EqualFold(c.Status, "FAILED"):
		status = types.ClusterStatusError
	}

	workerNodes := 0
	for _, pool := range c.Pools {
		workerNodes += pool.Count
	}

	endpoint := c.APIEndPoint
	if endpoint == "" && c.MasterIP != "" {
		endpoint = fmt.Sprintf("https://%s:6443", c.MasterIP)
	}

	// A managed cluster the platform created carries the "adhar-cluster" tag
	// (createCluster). Reporting it as adhar.io/managed-by, as the compute path
	// does, is what stops `adhar down` printing "cluster is not tagged
	// adhar.io/managed-by=adhar; deleting anyway" for the platform's own cluster.
	var tags map[string]string
	for _, t := range c.Tags {
		if t == "adhar-cluster" {
			tags = map[string]string{"adhar.io/managed-by": "adhar"}
		}
	}

	return &types.Cluster{
		ID:        c.ID,
		Name:      c.Name,
		Provider:  "civo",
		Region:    p.config.Region,
		Version:   c.KubernetesVersion,
		Tags:      tags,
		Status:    status,
		Endpoint:  endpoint,
		CreatedAt: c.CreatedAt,
		UpdatedAt: time.Now(),
		Metadata: map[string]interface{}{
			"network":     c.NetworkID,
			"pools":       len(c.Pools),
			"workerNodes": workerNodes,
			"masterIP":    c.MasterIP,
		},
	}
}

// civoDeletePollInterval is how often a teardown re-reads what it deleted.
var civoDeletePollInterval = 15 * time.Second

func (p *Provider) DeleteCluster(ctx context.Context, clusterID string) error {
	if p.isComputeCluster(clusterID) {
		return p.deleteComputeCluster(ctx, clusterID)
	}

	log.Printf("Deleting managed Civo Kubernetes cluster: %s", clusterID)

	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return err
	}

	// Sweep what the cluster's own controllers created, BEFORE deleting the
	// cluster. The CSI driver's volumes and the CCM's load balancers are in no
	// tracker, and both are attributed through the cluster record — its UUID,
	// its pool instances, its master IP. Delete the cluster first and that
	// record is gone: every volume it provisioned becomes an unattached,
	// unclaimed pvc-* that only `--purge-orphaned-volumes` would touch, and no
	// load balancer can be attributed at all.
	//
	// This is the bug that left 36 volumes / 317 GB on the account after a
	// managed teardown (mum1, 2026-10-09) and then stalled the next bring-up
	// with `OutOfRange: Requested volume would exceed volume count limit quota
	// of 40`. deleteComputeCluster has always done this; the managed path never
	// did. Best-effort: if the cluster cannot be read we still proceed to the
	// delete rather than refusing to tear down.
	if cluster, cerr := p.client.GetKubernetesCluster(id); cerr == nil && cluster != nil {
		p.sweepManagedClusterResources(p.managedClusterIdentity(cluster))
	} else if cerr != nil {
		log.Printf("Warning: could not read Civo cluster %s to sweep its volumes and load balancers "+
			"before deletion (%v); they may be left behind — `adhar down --purge-orphaned-volumes` "+
			"can sweep volumes afterwards", id, cerr)
	}

	if _, err := p.client.DeleteKubernetesCluster(id); err != nil {
		return fmt.Errorf("failed to delete Civo cluster %s: %w", id, err)
	}

	// Wait for the cluster to be fully removed from the API.
	waitCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	ticker := time.NewTicker(civoDeletePollInterval)
	defer ticker.Stop()

	for {
		_, err := p.client.GetKubernetesCluster(id)
		if civoNotFound(err) {
			break
		}
		if err != nil {
			// A 5xx, a timeout or a rate limit is not deletion. Counting it as
			// one cleared the local record of a cluster that may still bill.
			log.Printf("Warning: could not confirm Civo cluster %s is gone yet: %v", id, err)
		}
		select {
		case <-waitCtx.Done():
			// Timing out is not deletion. Forgetting the cluster here reported
			// success for a cluster that may still be running, and removed the
			// only record of it — so neither the operator nor a later
			// `adhar down` could find what was left. Keep it and say so.
			log.Printf("Warning: timed out waiting for Civo cluster %s deletion to finish", id)
			return fmt.Errorf("timed out waiting for Civo cluster %s to finish deleting; its record "+
				"has been kept so `adhar down` can be retried — check the Civo console, the cluster "+
				"may still be billing", clusterID)
		case <-ticker.C:
		}
	}

	delete(p.clusters, clusterID)
	delete(p.resourceTrackers, clusterID)

	log.Printf("Successfully deleted Civo cluster %s", clusterID)
	return nil
}

// resolveCivoClusterID accepts either a Civo cluster UUID or a cluster name and
// returns the corresponding cluster UUID.
func (p *Provider) resolveCivoClusterID(clusterID string) (string, error) {
	// First try a direct lookup by ID.
	if _, err := p.client.GetKubernetesCluster(clusterID); err == nil {
		return clusterID, nil
	}
	// Fall back to an EXACT name match. civogo's FindKubernetesCluster also
	// accepts a single substring match, so "adhar" resolved to "adhar-staging"
	// whenever it was the only cluster containing the name — and the autoscaler
	// passes the bare name when its own listing fails.
	clusters, err := p.client.ListKubernetesClusters()
	if err != nil {
		return "", fmt.Errorf("failed to resolve Civo cluster %q: %w", clusterID, err)
	}
	return civoClusterIDByName(clusters.Items, clusterID)
}

// civoClusterIDByName returns the one cluster whose ID or name is exactly
// clusterID (names case-insensitively).
func civoClusterIDByName(clusters []civogo.KubernetesCluster, clusterID string) (string, error) {
	var matches []string
	for _, c := range clusters {
		if c.ID == clusterID || strings.EqualFold(c.Name, clusterID) {
			matches = append(matches, c.ID)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return "", fmt.Errorf("no Civo Kubernetes cluster is named %q", clusterID)
	default:
		return "", fmt.Errorf("%d Civo Kubernetes clusters are named %q; use the cluster id", len(matches), clusterID)
	}
}

func (p *Provider) GetKubeconfig(ctx context.Context, clusterID string) (string, error) {
	if p.isComputeCluster(clusterID) {
		return p.computeGetKubeconfig(computeClusterName(clusterID))
	}

	log.Printf("Fetching kubeconfig for Civo cluster: %s", clusterID)

	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return "", err
	}

	cluster, err := p.client.GetKubernetesCluster(id)
	if err != nil {
		return "", fmt.Errorf("failed to get Civo cluster %s: %w", id, err)
	}
	if cluster.KubeConfig == "" {
		return "", fmt.Errorf("kubeconfig not yet available for Civo cluster %s (ready=%t)", id, cluster.Ready)
	}

	// Validate the kubeconfig before returning it.
	if _, err := clientcmd.Load([]byte(cluster.KubeConfig)); err != nil {
		return "", fmt.Errorf("retrieved kubeconfig is invalid: %w", err)
	}

	log.Printf("Successfully fetched kubeconfig for Civo cluster: %s", id)
	return cluster.KubeConfig, nil
}

// UpdateCluster renames a managed Civo Kubernetes cluster. Version upgrades are
// handled via UpgradeCluster and node scaling via the node-group methods.
func (p *Provider) UpdateCluster(ctx context.Context, clusterID string, spec *types.ClusterSpec) error {
	// A compute cluster is instances named for it, with no cluster object to
	// rename; it changed by going down the MANAGED path and failing to find a
	// Kubernetes cluster of that name.
	if p.isComputeCluster(clusterID) {
		return fmt.Errorf("compute cluster %s has no updatable cluster object: change workers with `adhar cluster scale`, the version with `adhar cluster upgrade`", computeClusterName(clusterID))
	}
	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return err
	}

	updateConfig := &civogo.KubernetesClusterConfig{}
	if spec.Name != "" {
		updateConfig.Name = spec.Name
	} else {
		return fmt.Errorf("no updatable fields provided for Civo cluster %s", clusterID)
	}

	updated, err := p.client.UpdateKubernetesCluster(id, updateConfig)
	if err != nil {
		return fmt.Errorf("failed to update Civo cluster %s: %w", id, err)
	}

	p.clusters[clusterID] = p.civoToCluster(updated)
	return nil
}

func (p *Provider) GetCluster(ctx context.Context, clusterID string) (*types.Cluster, error) {
	if p.isComputeCluster(clusterID) {
		name := computeClusterName(clusterID)
		instances, err := p.computeClusterInstances(name)
		if err != nil {
			return nil, err
		}
		if len(instances) == 0 {
			return nil, fmt.Errorf("compute cluster %s not found", name)
		}
		cluster := p.computeClusterFromInstances(name, instances)
		cluster.Version = computeClusterVersion(name, instances)
		p.clusters[cluster.ID] = cluster
		return cluster, nil
	}

	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		if cluster, exists := p.clusters[clusterID]; exists {
			return cluster, nil
		}
		return nil, err
	}

	c, err := p.client.GetKubernetesCluster(id)
	if err != nil {
		return nil, fmt.Errorf("failed to get Civo cluster %s: %w", id, err)
	}

	cluster := p.civoToCluster(c)
	p.clusters[cluster.ID] = cluster
	return cluster, nil
}

func (p *Provider) ListClusters(ctx context.Context) ([]*types.Cluster, error) {
	log.Printf("Listing Civo clusters (compute + managed k3s)")

	clusters, err := p.listComputeClusters()
	if err != nil {
		log.Printf("Warning: failed to discover compute-mode clusters: %v", err)
	}
	for _, c := range clusters {
		p.clusters[c.ID] = c
	}

	page, err := p.client.ListKubernetesClusters()
	if err != nil {
		return nil, fmt.Errorf("failed to list Civo Kubernetes clusters: %w", err)
	}

	for i := range page.Items {
		cluster := p.civoToCluster(&page.Items[i])
		p.clusters[cluster.ID] = cluster
		clusters = append(clusters, cluster)
	}

	log.Printf("Found %d Civo clusters", len(clusters))
	return clusters, nil
}

// Helper methods
func (p *Provider) validateClusterSpec(spec *types.ClusterSpec) error {
	if spec.Name == "" {
		return fmt.Errorf("cluster name is required")
	}
	// The managed path only (compute refuses HA in buildComputeCluster): Civo
	// hosts one k3s server and offers no HA control plane, so asking for one
	// is refused rather than ignored (managedControlPlaneChecks says so first).
	if spec.ControlPlane.HighAvailability || spec.ControlPlane.Replicas > 1 {
		return fmt.Errorf("managed Civo has no highly available control plane (Civo hosts a single k3s server); use clusterMode: compute or drop highAvailability")
	}
	return nil
}

// civoPoolToNodeGroup maps a Civo pool to the provider-agnostic NodeGroup.
func civoPoolToNodeGroup(pool *civogo.KubernetesPool) *types.NodeGroup {
	return &types.NodeGroup{
		Name:         pool.ID,
		Replicas:     pool.Count,
		InstanceType: pool.Size,
		Status:       types.NodeGroupStatusReady,
		Labels:       pool.Labels,
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
	}
}

// AddNodeGroup adds a node group: workers named for the group on a compute
// cluster (nodegroups.go), a pool on a managed one.
func (p *Provider) AddNodeGroup(ctx context.Context, clusterID string, spec *types.NodeGroupSpec) (*types.NodeGroup, error) {
	if p.isComputeCluster(clusterID) {
		return p.computeAddNodeGroup(ctx, clusterID, spec)
	}
	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return nil, err
	}

	// A dedicated group carries its node-pool label, or no later call could
	// find the pool by the name it was added under.
	ng := *spec
	if ng.Name != "" && ng.Name != config.PrimaryNodeGroupName && ng.Labels[globals.BatchNodePoolLabel] == "" {
		labels := map[string]string{globals.BatchNodePoolLabel: ng.Name}
		for k, v := range spec.Labels {
			labels[k] = v
		}
		ng.Labels = labels
	}
	poolConfig := p.civoPoolConfigFor(ng)
	if _, err := p.client.CreateKubernetesClusterPool(id, &poolConfig); err != nil {
		return nil, fmt.Errorf("failed to add node pool to Civo cluster %s: %w", id, err)
	}

	return &types.NodeGroup{
		Name:         spec.Name,
		Replicas:     poolConfig.Count,
		InstanceType: poolConfig.Size,
		Status:       types.NodeGroupStatusCreating,
		Labels:       ng.Labels,
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
	}, nil
}

// RemoveNodeGroup deletes a node group: a compute group is scaled to zero
// (each node drained, then its instance deleted); a managed pool is deleted.
func (p *Provider) RemoveNodeGroup(ctx context.Context, clusterID, nodeGroupName string) error {
	if p.isComputeCluster(clusterID) {
		return p.scaleComputeWorkers(ctx, clusterID, nodeGroupName, 0)
	}
	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return err
	}
	pool, err := p.managedPool(id, nodeGroupName)
	if err != nil {
		return err
	}
	if _, err := p.client.DeleteKubernetesClusterPool(id, pool.ID); err != nil {
		return fmt.Errorf("failed to delete node pool %s from Civo cluster %s: %w", nodeGroupName, id, err)
	}
	return nil
}

// ScaleNodeGroup sets a managed Civo pool to replicas WORKERS: the node group
// is named as the configuration names it (managed_pools.go). Every pool node is
// a worker — Civo hosts the k3s server — so the count is sent as asked.
func (p *Provider) ScaleNodeGroup(ctx context.Context, clusterID, nodeGroupName string, replicas int) error {
	if p.isComputeCluster(clusterID) {
		return p.scaleComputeWorkers(ctx, clusterID, nodeGroupName, replicas)
	}
	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return err
	}
	pool, err := p.managedPool(id, nodeGroupName)
	if err != nil {
		return fmt.Errorf("failed to scale node pool %s in Civo cluster %s: %w", nodeGroupName, id, err)
	}
	count := replicas
	// Never send Civo a pool update that changes nothing. Any pool update
	// starts a cluster reconcile on Civo's side (status UPGRADING,
	// ClusterVersionSync=False), and the models-pool floor asks for exactly
	// that in the first minutes of every bring-up: Civo labels a node with its
	// pool only after it joins, so the floor counts 0 of 1 while the pool
	// already holds its node (mum1, 2026-12-13: the k3s API stopped answering
	// minutes after one such update and the cluster sat in UPGRADING).
	if pool.Count == count {
		log.Printf("Civo pool %s (%s) already has %d node(s); nothing to change", nodeGroupName, pool.ID, count)
		return nil
	}
	if _, err := p.client.UpdateKubernetesClusterPool(id, pool.ID, civoPoolCountUpdate(*pool, count, p.config.Region)); err != nil {
		return fmt.Errorf("failed to scale node pool %s (%s) in Civo cluster %s: %w", nodeGroupName, pool.ID, id, err)
	}
	return nil
}

// GetNodeGroup retrieves a managed cluster's Civo pool by node-group name or pool ID.
func (p *Provider) GetNodeGroup(ctx context.Context, clusterID, nodeGroupName string) (*types.NodeGroup, error) {
	if p.isComputeCluster(clusterID) {
		return p.computeGetNodeGroup(clusterID, nodeGroupName)
	}
	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return nil, err
	}
	pool, err := p.managedPool(id, nodeGroupName)
	if err != nil {
		return nil, fmt.Errorf("failed to get node pool %s from Civo cluster %s: %w", nodeGroupName, id, err)
	}
	ng := civoPoolToNodeGroup(pool)
	if nodeGroupName != "" {
		ng.Name = nodeGroupName
	}
	return ng, nil
}

// ListNodeGroups lists a cluster's node groups: worker instances grouped by
// name on a compute cluster, pools named as the scale path names them on a
// managed one.
func (p *Provider) ListNodeGroups(ctx context.Context, clusterID string) ([]*types.NodeGroup, error) {
	if p.isComputeCluster(clusterID) {
		return p.computeListNodeGroups(clusterID)
	}
	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return nil, err
	}
	pools, err := p.client.ListKubernetesClusterPools(id)
	if err != nil {
		return nil, fmt.Errorf("failed to list node pools for Civo cluster %s: %w", id, err)
	}
	var groups []*types.NodeGroup
	for i := range pools {
		ng := civoPoolToNodeGroup(&pools[i])
		ng.Name = managedNodeGroupName(pools, i)
		groups = append(groups, ng)
	}
	return groups, nil
}

// nodeLocalClaims lists the claims on node-local volumes (a variable so tests
// need no cluster).
var nodeLocalClaims = provider.NodeLocalClaims

// warnNodeLocalDataBeforeManagedUpgrade says, before a managed upgrade starts,
// which data lives on the nodes' own disks. On managed Civo the platform's
// default StorageClass is node-local (an account holds 40 volumes and the
// platform asks for ~90 claims), and whether Civo's upgrade replaces nodes or
// upgrades them in place is undocumented and unverified: if it replaces them,
// those volumes go with them. It does not refuse — every managed cluster has
// such volumes, so refusing would forbid every upgrade — it names them, so
// the operator takes `adhar backup` first. A cluster that cannot be asked is
// said to be unchecked, never assumed clean.
func warnNodeLocalDataBeforeManagedUpgrade(ctx context.Context, clusterID, kubeconfig string) {
	if kubeconfig == "" {
		log.Printf("WARNING: could not check Civo cluster %s for node-local volumes (no kubeconfig); if Civo replaces nodes during the upgrade, data on their disks is lost — run `adhar backup` first", clusterID)
		return
	}
	claims, err := nodeLocalClaims(ctx, kubeconfig)
	if err != nil {
		log.Printf("WARNING: could not check Civo cluster %s for node-local volumes (%v); if Civo replaces nodes during the upgrade, data on their disks is lost — run `adhar backup` first", clusterID, err)
		return
	}
	if len(claims) == 0 {
		return
	}
	shown := claims
	if len(shown) > 8 {
		shown = shown[:8]
	}
	log.Printf("WARNING: %d claim(s) on Civo cluster %s live on node-local volumes (%s%s). Civo does not document whether its upgrade replaces nodes; if it does, that data is lost. Run `adhar backup` first.",
		len(claims), clusterID, strings.Join(shown, ", "), map[bool]string{true: ", …", false: ""}[len(claims) > len(shown)])
}

func (p *Provider) UpgradeCluster(ctx context.Context, clusterID string, version string) error {
	if p.isComputeCluster(clusterID) {
		return p.upgradeComputeCluster(ctx, clusterID, version)
	}

	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return err
	}

	targetVersion, err := p.resolveCivoVersion(version, true)
	if err != nil {
		return fmt.Errorf("failed to resolve target Kubernetes version: %w", err)
	}
	current, err := p.client.GetKubernetesCluster(id)
	if err != nil {
		return fmt.Errorf("reading Civo cluster %s before upgrading: %w", id, err)
	}
	if civoVersionLess(targetVersion, current.KubernetesVersion) {
		return fmt.Errorf("Civo cluster %s runs %s; %s would be a downgrade, which Kubernetes does not support", id, current.KubernetesVersion, targetVersion)
	}
	if targetVersion == current.KubernetesVersion {
		log.Printf("Civo cluster %s already runs %s", id, targetVersion)
		return nil
	}
	warnNodeLocalDataBeforeManagedUpgrade(ctx, id, current.KubeConfig)

	updateConfig := &civogo.KubernetesClusterConfig{
		KubernetesVersion: targetVersion,
	}
	updated, err := p.client.UpdateKubernetesCluster(id, updateConfig)
	if err != nil {
		return fmt.Errorf("failed to upgrade Civo cluster %s to %s: %w", id, targetVersion, err)
	}

	p.clusters[clusterID] = p.civoToCluster(updated)
	log.Printf("Successfully initiated upgrade of Civo cluster %s to version %s", id, targetVersion)
	return nil
}
