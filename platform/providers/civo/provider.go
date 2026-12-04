package civo

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/civo/civogo"
	"golang.org/x/crypto/ssh"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"

	corev1 "k8s.io/api/core/v1"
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
		}

		// SSH configuration
		if sshKeys, ok := configSection["ssh_key_ids"].([]interface{}); ok {
			for _, key := range sshKeys {
				if keyStr, ok := key.(string); ok {
					civoConfig.SSHKeyIDs = append(civoConfig.SSHKeyIDs, keyStr)
				}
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
	//   "k3s" — Civo's managed Kubernetes service.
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
	Tags                 []string             `json:"tags,omitempty"`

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
		token = os.Getenv("CIVO_TOKEN")
		if token == "" {
			return nil, fmt.Errorf("CIVO_TOKEN environment variable is not set")
		}
	default:
		return nil, fmt.Errorf("Civo token is required")
	}

	if config.Region == "" {
		config.Region = provider.MachineDefaultsFor("civo").Region
	}
	// No Size default here any more: it was g4s.kube.medium (2 vCPU) for the
	// control plane and every worker in both modes. Sizes resolve per role.
	if config.DiskImage == "" {
		config.DiskImage = "ubuntu-24.04"
	}
	if config.DefaultNodeCount == 0 {
		config.DefaultNodeCount = 3
	}

	client, err := civogo.NewClient(token, config.Region)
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
		return nil, fmt.Errorf("unknown cluster_mode %q (expected \"compute\" or \"k3s\")", p.config.ClusterMode)
	}

	log.Printf("Creating managed Civo Kubernetes cluster: %s in region %s", spec.Name, p.config.Region)

	if err := p.validateClusterSpec(spec); err != nil {
		return nil, fmt.Errorf("invalid cluster spec: %w", err)
	}

	// Resolve the requested Kubernetes version to a concrete Civo version.
	version, err := p.resolveCivoVersion(spec.Version)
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

	if ready.KubeConfig != "" {
		if err := p.saveKubeconfig(spec.Name, ready.KubeConfig); err != nil {
			log.Printf("Warning: failed to save kubeconfig: %v", err)
		}
	}

	cluster := p.civoToCluster(ready)
	p.clusters[cluster.ID] = cluster
	p.saveClustersToCache()

	return cluster, nil
}

// resolveCivoVersion resolves the requested Kubernetes version to an available
// Civo version string, defaulting to the latest available when unspecified.
func (p *Provider) resolveCivoVersion(requested string) (string, error) {
	versions, err := p.client.ListAvailableKubernetesVersions()
	if err != nil {
		if requested != "" {
			log.Printf("Warning: failed to list Civo Kubernetes versions, using requested %q: %v", requested, err)
			return requested, nil
		}
		return "", fmt.Errorf("failed to list available Kubernetes versions: %w", err)
	}
	if len(versions) == 0 {
		return requested, nil
	}

	trimmed := strings.TrimPrefix(requested, "v")
	if trimmed != "" {
		for _, v := range versions {
			if v.Version == trimmed || strings.HasPrefix(v.Version, trimmed) {
				return v.Version, nil
			}
		}
		log.Printf("Warning: requested version %q not found among Civo versions, using default %q", requested, versions[0].Version)
	}
	return versions[0].Version, nil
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
		size := p.config.workerSize(ng.InstanceType, "", true)
		count := ng.Replicas
		if count <= 0 {
			count = 1
		}
		// The group's taints too: without them a Civo pool built for the batch
		// node pool (design 0025 D14) carried the pool's label but not its
		// NoSchedule taint, so every general pod could land there.
		var taints []corev1.Taint
		for _, t := range ng.Taints {
			taints = append(taints, corev1.Taint{Key: t.Key, Value: t.Value, Effect: corev1.TaintEffect(t.Effect)})
		}
		pools = append(pools, civogo.KubernetesClusterPoolConfig{
			Region: p.config.Region,
			Count:  count,
			Size:   size,
			Labels: ng.Labels,
			Taints: taints,
		})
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
func (p *Provider) waitForCivoClusterReady(ctx context.Context, clusterID string) (*civogo.KubernetesCluster, error) {
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()

	ticker := time.NewTicker(20 * time.Second)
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

	return &types.Cluster{
		ID:        c.ID,
		Name:      c.Name,
		Provider:  "civo",
		Region:    p.config.Region,
		Version:   c.KubernetesVersion,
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
func (p *Provider) saveKubeconfig(clusterName, kubeconfig string) error {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("could not get user home directory: %w", err)
	}

	kubeDir := filepath.Join(homeDir, ".kube")
	if err := os.MkdirAll(kubeDir, 0755); err != nil {
		return fmt.Errorf("could not create .kube directory: %w", err)
	}

	configPath := filepath.Join(kubeDir, fmt.Sprintf("adhar-%s-config", clusterName))
	err = os.WriteFile(configPath, []byte(kubeconfig), 0600)
	if err != nil {
		return fmt.Errorf("could not write kubeconfig to file: %w", err)
	}

	log.Printf("Kubeconfig saved to %s", configPath)
	log.Printf("You can now use the cluster with: export KUBECONFIG=%s", configPath)
	return nil
}

func (p *Provider) createClusterInfrastructure(ctx context.Context, spec *types.ClusterSpec) (*ClusterInfrastructure, error) {
	log.Println("Creating cluster infrastructure...")

	networkID, err := p.createNetwork(ctx, spec.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to create network: %w", err)
	}

	// Create master node
	masterNode, err := p.createNode(ctx, spec.Name, "master-0", networkID, spec.ControlPlane.InstanceType, true, "", "")
	if err != nil {
		return nil, fmt.Errorf("failed to create master node: %w", err)
	}

	log.Printf("Waiting for master node %s to be ready...", masterNode.Name)
	if err := p.waitForInstanceReady(ctx, masterNode.InstanceID); err != nil {
		return nil, fmt.Errorf("master node failed to become ready: %w", err)
	}
	// Refresh master node info to get IP
	instance, err := p.client.GetInstance(masterNode.InstanceID)
	if err != nil {
		return nil, fmt.Errorf("failed to get updated master instance details: %w", err)
	}
	masterNode.PublicIP = instance.PublicIP
	masterNode.PrivateIP = instance.PrivateIP

	// Wait for the setup script to complete on the master node
	log.Printf("Waiting for setup script to complete on master node %s...", masterNode.Name)
	if err := p.waitForScriptCompletion(ctx, masterNode.PublicIP, masterNode.PrivateKey); err != nil {
		return nil, fmt.Errorf("setup script on master node failed or timed out: %w", err)
	}
	log.Printf("Setup script completed on master node %s.", masterNode.Name)

	// Get K3s join token from master
	log.Println("Retrieving K3s join token from master node...")
	k3sToken, err := p.getK3sJoinToken(masterNode.PublicIP, masterNode.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("failed to get k3s join token: %w", err)
	}
	log.Println("Successfully retrieved K3s join token.")

	// Create worker nodes
	var workerNodes []NodeInfo
	for _, nodeGroup := range spec.NodeGroups {
		for i := 0; i < nodeGroup.Replicas; i++ {
			workerName := fmt.Sprintf("%s-%d", nodeGroup.Name, i)
			workerNode, err := p.createNode(ctx, spec.Name, workerName, networkID, nodeGroup.InstanceType, false, masterNode.PrivateIP, k3sToken)
			if err != nil {
				return nil, fmt.Errorf("failed to create worker node %s: %w", workerName, err)
			}
			workerNodes = append(workerNodes, *workerNode)
		}
	}

	for _, wn := range workerNodes {
		log.Printf("Waiting for worker node %s to be ready...", wn.Name)
		if err := p.waitForInstanceReady(ctx, wn.InstanceID); err != nil {
			log.Printf("Warning: worker node %s failed to become ready: %v", wn.Name, err)
		}
	}

	return &ClusterInfrastructure{
		NetworkID:    networkID,
		NetworkLabel: fmt.Sprintf("%s-network", spec.Name),
		MasterNodes:  []NodeInfo{*masterNode},
		WorkerNodes:  workerNodes,
		K3sToken:     k3sToken,
	}, nil
}

func (p *Provider) createNode(ctx context.Context, clusterName, nodeName, networkID, size string, isMaster bool, masterIP, k3sToken string) (*NodeInfo, error) {
	// Generate a unique suffix for the hostname to prevent conflicts
	randBytes := make([]byte, 4)
	if _, err := rand.Read(randBytes); err != nil {
		return nil, fmt.Errorf("failed to generate random bytes for hostname: %w", err)
	}
	randSuffix := hex.EncodeToString(randBytes)

	instanceName := fmt.Sprintf("%s-%s-%s", clusterName, nodeName, randSuffix)
	log.Printf("Creating instance with unique hostname: %s", instanceName)

	privateKey, publicKey, err := p.generateSSHKey()
	if err != nil {
		return nil, fmt.Errorf("failed to generate SSH key: %w", err)
	}

	sshKeyName := fmt.Sprintf("adhar-%s-%d", instanceName, time.Now().Unix())
	sshKeyID, err := p.createSSHKey(sshKeyName, publicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create SSH key in Civo: %w", err)
	}

	if err := p.savePrivateKey(instanceName, privateKey); err != nil {
		log.Printf("Warning: failed to save private key: %v", err)
	}

	var script string
	if isMaster {
		script = p.generateMasterSetupScript(publicKey)
	} else {
		script = p.generateWorkerSetupScript(masterIP, k3sToken, publicKey)
	}

	validatedSize, err := p.validateInstanceSize(ctx, size)
	if err != nil {
		return nil, err
	}

	instanceConfig := &civogo.InstanceConfig{
		Hostname:  instanceName,
		Size:      validatedSize,
		Region:    p.config.Region,
		NetworkID: networkID,
		SSHKeyID:  sshKeyID,
		Script:    script,
		Tags:      []string{"adhar-cluster", clusterName},
	}

	instance, err := p.client.CreateInstance(instanceConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create instance: %w", err)
	}

	return &NodeInfo{
		Name:       instanceName,
		InstanceID: instance.ID,
		IsMaster:   isMaster,
		PrivateKey: privateKey,
		PublicKey:  publicKey,
		CreatedAt:  time.Now(),
	}, nil
}

func (p *Provider) generateMasterSetupScript(publicKey string) string {
	return fmt.Sprintf(`#!/bin/bash
set -ex
exec > >(tee /var/log/k8s-setup.log) 2>&1
echo "--- Starting K3s Master setup at $(date) ---"

# --- 1. SSH and Security ---
echo "--- 1. Configuring SSH and Security ---"
mkdir -p /root/.ssh
echo "%s" > /root/.ssh/authorized_keys
chmod 700 /root/.ssh
chmod 600 /root/.ssh/authorized_keys
sed -i 's/#PubkeyAuthentication yes/PubkeyAuthentication yes/' /etc/ssh/sshd_config
sed -i 's/PasswordAuthentication yes/PasswordAuthentication no/' /etc/ssh/sshd_config
systemctl restart sshd

# --- 2. System Prep ---
echo "--- 2. Preparing System ---"
apt-get update -y
apt-get install -y apt-transport-https ca-certificates curl ufw

# --- 3. Firewall ---
echo "--- 3. Configuring Firewall ---"
ufw --force enable
ufw default deny incoming
ufw default allow outgoing
ufw allow ssh
ufw allow 6443/tcp  # K3s API Server
ufw allow 10250/tcp # Kubelet
ufw allow 8472/udp  # Cilium VXLAN
ufw allow 4240/tcp  # Hubble
ufw allow from 10.0.0.0/8 to any port 6443 proto tcp # Allow internal K3s traffic
ufw allow from 10.0.0.0/8 to any port 10250 proto tcp
ufw allow from 10.0.0.0/8 to any port 2379 proto tcp # etcd
ufw allow from 10.0.0.0/8 to any port 2380 proto tcp # etcd
ufw reload

# --- 4. K3s Installation (Server) ---
echo "--- 4. Installing K3s Server ---"
curl -sfL https://get.k3s.io | INSTALL_K3S_EXEC="--flannel-backend=none --disable-network-policy" sh -s - server --cluster-init

# --- 5. Wait for Kubeconfig and API Server ---
echo "--- 5. Waiting for Kubeconfig file ---"
timeout 120s bash -c 'while [ ! -f /etc/rancher/k3s/k3s.yaml ]; do echo "waiting for kubeconfig..."; sleep 5; done'
chmod 644 /etc/rancher/k3s/k3s.yaml
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
echo "--- Kubeconfig found. Waiting for Node to appear ---"
timeout 180s bash -c 'while ! /usr/local/bin/k3s kubectl get nodes; do sleep 5; done'

# --- 6. Cilium Installation ---
echo "--- 6. Installing Cilium CNI ---"
curl -L --remote-name-all https://github.com/cilium/cilium-cli/releases/latest/download/cilium-linux-amd64.tar.gz{,.sha256sum}
sha256sum --check cilium-linux-amd64.tar.gz.sha256sum
tar -zxvf cilium-linux-amd64.tar.gz -C /usr/local/bin
cilium install --version 1.15.7
echo "--- Waiting for Cilium to be ready ---"
cilium status --wait

# --- 7. Final Verification ---
echo "--- 7. Final Verification ---"
/usr/local/bin/k3s kubectl get nodes -o wide
/usr/local/bin/k3s kubectl get pods -A -o wide

echo "--- K3s Master setup complete at $(date) ---"
touch /var/log/k8s-setup-complete
`, publicKey)
}

func (p *Provider) generateWorkerSetupScript(masterIP, k3sToken, publicKey string) string {
	return fmt.Sprintf(`#!/bin/bash
set -ex
exec > >(tee /var/log/k8s-setup.log) 2>&1
echo "--- Starting K3s Worker setup ---"

# --- SSH and Security ---
mkdir -p /root/.ssh
echo "%s" > /root/.ssh/authorized_keys
chmod 700 /root/.ssh
chmod 600 /root/.ssh/authorized_keys
sed -i 's/#PubkeyAuthentication yes/PubkeyAuthentication yes/' /etc/ssh/sshd_config
sed -i 's/PasswordAuthentication yes/PasswordAuthentication no/' /etc/ssh/sshd_config
systemctl restart sshd

# --- System Prep ---
apt-get update -y
apt-get install -y apt-transport-https ca-certificates curl ufw

# --- Firewall ---
ufw --force enable
ufw default deny incoming
ufw default allow outgoing
ufw allow ssh
ufw allow 10250/tcp # Kubelet
ufw allow 8472/udp  # Cilium VXLAN
ufw allow from 10.0.0.0/8 to any port 10250 proto tcp
ufw reload

# --- K3s Installation (Agent) ---
curl -sfL https://get.k3s.io | K3S_URL="https://%s:6443" K3S_TOKEN="%s" INSTALL_K3S_EXEC="--flannel-backend=none" sh -
systemctl enable k3s-agent
systemctl start k3s-agent

echo "--- K3s Worker setup complete ---"
touch /var/log/k8s-setup-complete
`, publicKey, masterIP, k3sToken)
}

func (p *Provider) getK3sJoinToken(masterIP, privateKey string) (string, error) {
	var token string
	var err error

	for i := 0; i < 10; i++ {
		token, err = p.runSSHCommand(masterIP, privateKey, "cat /var/lib/rancher/k3s/server/node-token")
		if err == nil && token != "" {
			return strings.TrimSpace(token), nil
		}
		log.Printf("Waiting for K3s join token... (attempt %d/10)", i+1)
		time.Sleep(15 * time.Second)
	}
	return "", fmt.Errorf("failed to get k3s join token after multiple attempts: %w", err)
}

func (p *Provider) runSSHCommand(host, privateKey, command string) (string, error) {
	signer, err := ssh.ParsePrivateKey([]byte(privateKey))
	if err != nil {
		return "", fmt.Errorf("failed to parse private key: %w", err)
	}

	config := &ssh.ClientConfig{
		User: "root",
		Auth: []ssh.AuthMethod{
			ssh.PublicKeys(signer),
		},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         15 * time.Second,
	}

	client, err := ssh.Dial("tcp", fmt.Sprintf("%s:22", host), config)
	if err != nil {
		return "", fmt.Errorf("failed to dial ssh: %w", err)
	}
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		return "", fmt.Errorf("failed to create session: %w", err)
	}
	defer session.Close()

	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr

	if err := session.Run(command); err != nil {
		return "", fmt.Errorf("failed to run command '%s': %w, stderr: %s", command, err, stderr.String())
	}

	return stdout.String(), nil
}
func (p *Provider) waitForClusterReady(ctx context.Context, masterIP, privateKey string) (string, error) {
	log.Printf("Waiting for cluster to be ready at %s", masterIP)
	timeout := time.After(15 * time.Minute)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	var kubeconfig string
	var err error

	// First, wait for the kubeconfig file to be created
	for {
		select {
		case <-timeout:
			return "", fmt.Errorf("timeout waiting for kubeconfig file")
		case <-ticker.C:
			kubeconfig, err = p.runSSHCommand(masterIP, privateKey, "cat /etc/rancher/k3s/k3s.yaml")
			if err == nil && kubeconfig != "" {
				goto KubeconfigReady
			}
			log.Println("Waiting for kubeconfig to be generated on master node...")
		}
	}

KubeconfigReady:
	log.Println("Kubeconfig retrieved. Now verifying cluster connectivity.")

	// Now use the kubeconfig to check for node readiness
	for {
		select {
		case <-timeout:
			return "", fmt.Errorf("timeout waiting for cluster to become ready")
		case <-ticker.C:
			// Create a temporary file for the kubeconfig
			tmpfile, err := os.CreateTemp("", "kubeconfig-")
			if err != nil {
				log.Printf("Error creating temp kubeconfig file: %v", err)
				continue
			}
			defer os.Remove(tmpfile.Name())

			if _, err := tmpfile.Write([]byte(kubeconfig)); err != nil {
				log.Printf("Error writing to temp kubeconfig file: %v", err)
				tmpfile.Close()
				continue
			}
			tmpfile.Close()

			// Use kubectl to check cluster status
			cmd := exec.Command("kubectl", "--kubeconfig", tmpfile.Name(), "get", "nodes")
			output, err := cmd.CombinedOutput()
			if err == nil {
				log.Println("`kubectl get nodes` successful. Cluster is ready.")
				log.Printf("Nodes:\n%s", string(output))
				return kubeconfig, nil
			}
			log.Printf("`kubectl get nodes` failed, cluster not ready yet. Error: %v. Output:\n%s", err, string(output))
		}
	}
}

func (p *Provider) waitForScriptCompletion(ctx context.Context, masterIP, privateKey string) error {
	log.Printf("Waiting for setup script to complete on %s...", masterIP)
	timeout := time.After(10 * time.Minute)
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-timeout:
			return fmt.Errorf("timeout waiting for script to complete on %s", masterIP)
		case <-ticker.C:
			// Check for the existence of the completion file
			_, err := p.runSSHCommand(masterIP, privateKey, "test -f /var/log/k8s-setup-complete")
			if err == nil {
				log.Println("Setup script completion signal found.")
				return nil
			}
			log.Println("Setup script still running...")
		}
	}
}

func (p *Provider) waitForInstanceReady(ctx context.Context, instanceID string) error {
	log.Printf("Waiting for instance %s to become active...", instanceID)
	timeout := time.After(10 * time.Minute)
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-timeout:
			return fmt.Errorf("timeout waiting for instance %s to become active", instanceID)
		case <-ticker.C:
			instance, err := p.client.GetInstance(instanceID)
			if err != nil {
				log.Printf("Error checking instance status: %v", err)
				continue
			}
			if instance.Status == "ACTIVE" {
				log.Printf("Instance %s is ACTIVE.", instanceID)
				return nil
			}
			log.Printf("Instance %s status: %s", instanceID, instance.Status)
		}
	}
}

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
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		_, err := p.client.GetKubernetesCluster(id)
		if err != nil {
			// Treat a not-found error as successful deletion.
			break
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
	p.clearClustersFromCache(clusterID)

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
	// Fall back to a name search.
	found, err := p.client.FindKubernetesCluster(clusterID)
	if err != nil {
		return "", fmt.Errorf("failed to resolve Civo cluster %q: %w", clusterID, err)
	}
	return found.ID, nil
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
	return nil
}

func (p *Provider) generateSSHKey() (string, string, error) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", "", err
	}
	privateKeyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privateKey),
	})
	pub, err := ssh.NewPublicKey(&privateKey.PublicKey)
	if err != nil {
		return "", "", err
	}
	publicKey := ssh.MarshalAuthorizedKey(pub)
	return string(privateKeyPEM), string(publicKey), nil
}

func (p *Provider) createSSHKey(name, publicKey string) (string, error) {
	sshKey, err := p.client.NewSSHKey(name, publicKey)
	if err != nil {
		return "", err
	}
	return sshKey.ID, nil
}

func (p *Provider) savePrivateKey(instanceName, privateKey string) error {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	keysDir := filepath.Join(homeDir, ".adhar", "keys")
	os.MkdirAll(keysDir, 0700)
	keyPath := filepath.Join(keysDir, fmt.Sprintf("%s.pem", instanceName))
	log.Printf("SSH private key saved to %s for debugging.", keyPath)
	return os.WriteFile(keyPath, []byte(privateKey), 0600)
}

func (p *Provider) createNetwork(ctx context.Context, clusterName string) (string, error) {
	networkName := fmt.Sprintf("%s-network", clusterName)
	log.Printf("Creating network: %s", networkName)
	network, err := p.client.NewNetwork(networkName)
	if err != nil {
		// If network exists, try to find and use it
		if strings.Contains(err.Error(), "already exists") {
			networks, listErr := p.client.ListNetworks()
			if listErr != nil {
				return "", fmt.Errorf("network exists but failed to list networks: %w", listErr)
			}
			for _, n := range networks {
				if n.Label == networkName {
					log.Printf("Found existing network: %s", n.ID)
					return n.ID, nil
				}
			}
		}
		return "", fmt.Errorf("failed to create network: %w", err)
	}
	log.Printf("Created network: %s (ID: %s)", networkName, network.ID)
	return network.ID, nil
}

func (p *Provider) validateInstanceSize(ctx context.Context, size string) (string, error) {
	sizes, err := p.client.ListInstanceSizes()
	if err != nil {
		log.Printf("Warning: failed to list available sizes, using provided size '%s': %v", size, err)
		return size, nil
	}
	for _, s := range sizes {
		if s.Name == size {
			return size, nil
		}
	}
	fallback := p.config.workerSize("", "", provider.ClusterModeIsManaged(p.config.ClusterMode))
	log.Printf("Invalid size '%s'. Defaulting to '%s'", size, fallback)
	return fallback, nil
}

func (p *Provider) saveClustersToCache() {
	cacheFile := fmt.Sprintf("/tmp/adhar-civo-clusters-%s.json", p.config.Region)
	var clusters []*types.Cluster
	for _, cluster := range p.clusters {
		clusters = append(clusters, cluster)
	}
	if data, err := json.Marshal(clusters); err == nil {
		os.WriteFile(cacheFile, data, 0644)
	}
}

func (p *Provider) clearClustersFromCache(clusterID string) {
	cacheFile := fmt.Sprintf("/tmp/adhar-civo-clusters-%s.json", p.config.Region)
	if data, err := os.ReadFile(cacheFile); err == nil {
		var cachedClusters []*types.Cluster
		if json.Unmarshal(data, &cachedClusters) == nil {
			var updatedClusters []*types.Cluster
			for _, c := range cachedClusters {
				if c.ID != clusterID {
					updatedClusters = append(updatedClusters, c)
				}
			}
			if updatedData, err := json.Marshal(updatedClusters); err == nil {
				os.WriteFile(cacheFile, updatedData, 0644)
			}
		}
	}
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

// AddNodeGroup adds a node pool to a managed Civo Kubernetes cluster.
func (p *Provider) AddNodeGroup(ctx context.Context, clusterID string, spec *types.NodeGroupSpec) (*types.NodeGroup, error) {
	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return nil, err
	}

	size := p.config.workerSize(spec.InstanceType, "", true)
	count := spec.Replicas
	if count <= 0 {
		count = 1
	}

	poolConfig := &civogo.KubernetesClusterPoolConfig{
		Region: p.config.Region,
		Count:  count,
		Size:   size,
		Labels: spec.Labels,
	}

	if _, err := p.client.CreateKubernetesClusterPool(id, poolConfig); err != nil {
		return nil, fmt.Errorf("failed to add node pool to Civo cluster %s: %w", id, err)
	}

	return &types.NodeGroup{
		Name:         spec.Name,
		Replicas:     count,
		InstanceType: size,
		Status:       types.NodeGroupStatusCreating,
		Labels:       spec.Labels,
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
	}, nil
}

// RemoveNodeGroup deletes a node pool (by pool ID) from a managed Civo cluster.
func (p *Provider) RemoveNodeGroup(ctx context.Context, clusterID, nodeGroupName string) error {
	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return err
	}
	if _, err := p.client.DeleteKubernetesClusterPool(id, nodeGroupName); err != nil {
		return fmt.Errorf("failed to delete node pool %s from Civo cluster %s: %w", nodeGroupName, id, err)
	}
	return nil
}

// ScaleNodeGroup updates the node count of a Civo pool (by pool ID).
func (p *Provider) ScaleNodeGroup(ctx context.Context, clusterID, nodeGroupName string, replicas int) error {
	if p.isComputeCluster(clusterID) {
		return p.scaleComputeWorkers(ctx, clusterID, nodeGroupName, replicas)
	}
	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return err
	}
	count := replicas
	updateConfig := &civogo.KubernetesClusterPoolUpdateConfig{
		Count:  &count,
		Region: p.config.Region,
	}
	if _, err := p.client.UpdateKubernetesClusterPool(id, nodeGroupName, updateConfig); err != nil {
		return fmt.Errorf("failed to scale node pool %s in Civo cluster %s: %w", nodeGroupName, id, err)
	}
	return nil
}

// GetNodeGroup retrieves a Civo pool (by pool ID) from a managed cluster.
func (p *Provider) GetNodeGroup(ctx context.Context, clusterID, nodeGroupName string) (*types.NodeGroup, error) {
	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return nil, err
	}
	pool, err := p.client.GetKubernetesClusterPool(id, nodeGroupName)
	if err != nil {
		return nil, fmt.Errorf("failed to get node pool %s from Civo cluster %s: %w", nodeGroupName, id, err)
	}
	return civoPoolToNodeGroup(pool), nil
}

// ListNodeGroups lists all node pools for a managed Civo Kubernetes cluster.
func (p *Provider) ListNodeGroups(ctx context.Context, clusterID string) ([]*types.NodeGroup, error) {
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
		groups = append(groups, civoPoolToNodeGroup(&pools[i]))
	}
	return groups, nil
}
func (p *Provider) CreateVPC(ctx context.Context, spec *types.VPCSpec) (*types.VPC, error) {
	return nil, fmt.Errorf("not implemented")
}
func (p *Provider) DeleteVPC(ctx context.Context, vpcID string) error {
	return fmt.Errorf("not implemented")
}
func (p *Provider) GetVPC(ctx context.Context, vpcID string) (*types.VPC, error) {
	return nil, fmt.Errorf("not implemented")
}
func (p *Provider) ListVPCs(ctx context.Context) ([]*types.VPC, error) {
	return nil, fmt.Errorf("not implemented")
}
func (p *Provider) CreateLoadBalancer(ctx context.Context, spec *types.LoadBalancerSpec) (*types.LoadBalancer, error) {
	return nil, fmt.Errorf("not implemented")
}
func (p *Provider) DeleteLoadBalancer(ctx context.Context, lbID string) error {
	return fmt.Errorf("not implemented")
}
func (p *Provider) GetLoadBalancer(ctx context.Context, lbID string) (*types.LoadBalancer, error) {
	return nil, fmt.Errorf("not implemented")
}
func (p *Provider) ListLoadBalancers(ctx context.Context) ([]*types.LoadBalancer, error) {
	return nil, fmt.Errorf("not implemented")
}
func (p *Provider) CreateStorage(ctx context.Context, spec *types.StorageSpec) (*types.Storage, error) {
	return nil, fmt.Errorf("not implemented")
}
func (p *Provider) DeleteStorage(ctx context.Context, storageID string) error {
	return fmt.Errorf("not implemented")
}
func (p *Provider) GetStorage(ctx context.Context, storageID string) (*types.Storage, error) {
	return nil, fmt.Errorf("not implemented")
}
func (p *Provider) UpgradeCluster(ctx context.Context, clusterID string, version string) error {
	if p.isComputeCluster(clusterID) {
		return p.upgradeComputeCluster(ctx, clusterID, version)
	}

	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return err
	}

	targetVersion, err := p.resolveCivoVersion(version)
	if err != nil {
		return fmt.Errorf("failed to resolve target Kubernetes version: %w", err)
	}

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
func (p *Provider) BackupCluster(ctx context.Context, clusterID string) (*types.Backup, error) {
	return nil, fmt.Errorf("not implemented")
}
func (p *Provider) RestoreCluster(ctx context.Context, backupID string, targetClusterID string) error {
	return fmt.Errorf("not implemented")
}
func (p *Provider) GetClusterHealth(ctx context.Context, clusterID string) (*types.HealthStatus, error) {
	return nil, fmt.Errorf("not implemented")
}
func (p *Provider) GetClusterMetrics(ctx context.Context, clusterID string) (*types.Metrics, error) {
	return nil, fmt.Errorf("not implemented")
}
func (p *Provider) InstallAddon(ctx context.Context, clusterID string, addonName string, config map[string]interface{}) error {
	return fmt.Errorf("not implemented")
}
func (p *Provider) UninstallAddon(ctx context.Context, clusterID string, addonName string) error {
	return fmt.Errorf("not implemented")
}
func (p *Provider) ListAddons(ctx context.Context, clusterID string) ([]string, error) {
	return nil, fmt.Errorf("not implemented")
}
func (p *Provider) GetClusterCost(ctx context.Context, clusterID string) (float64, error) {
	return 0, fmt.Errorf("not implemented")
}
func (p *Provider) GetCostBreakdown(ctx context.Context, clusterID string) (map[string]float64, error) {
	return nil, fmt.Errorf("not implemented")
}
func (p *Provider) InvestigateCluster(ctx context.Context, clusterID string) error {
	return fmt.Errorf("not implemented")
}
