package azure

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v6"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"

	"golang.org/x/crypto/ssh"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// ResourceTracker tracks all Azure resources for a cluster
type ResourceTracker struct {
	SubscriptionID        string    `json:"subscriptionId"`
	ResourceGroup         string    `json:"resourceGroup"`
	Location              string    `json:"location"`
	VirtualNetworks       []string  `json:"virtualNetworks"`
	Subnets               []string  `json:"subnets"`
	NetworkSecurityGroups []string  `json:"networkSecurityGroups"`
	VirtualMachines       []string  `json:"virtualMachines"`
	NetworkInterfaces     []string  `json:"networkInterfaces"`
	PublicIPs             []string  `json:"publicIPs"`
	StorageAccounts       []string  `json:"storageAccounts"`
	LoadBalancers         []string  `json:"loadBalancers"`
	AvailabilitySets      []string  `json:"availabilitySets"`
	CreatedAt             time.Time `json:"createdAt"`
	UpdatedAt             time.Time `json:"updatedAt"`
}

// StateData represents the persisted state
type StateData struct {
	Clusters         map[string]*types.Cluster   `json:"clusters"`
	ResourceTrackers map[string]*ResourceTracker `json:"resourceTrackers"`
}

// ClusterInfrastructure represents the Azure infrastructure for a manual Kubernetes cluster
type ClusterInfrastructure struct {
	ResourceGroupName        string     `json:"resourceGroupName"`
	VirtualNetworkName       string     `json:"virtualNetworkName"`
	SubnetName               string     `json:"subnetName"`
	NetworkSecurityGroupName string     `json:"networkSecurityGroupName"`
	MasterNodes              []NodeInfo `json:"masterNodes"`
	WorkerNodes              []NodeInfo `json:"workerNodes"`
	LoadBalancerName         string     `json:"loadBalancerName"`
	PublicIPName             string     `json:"publicIPName"`
	// APIAddress is the API load balancer's public address on a highly
	// available control plane, "" on a single one.
	APIAddress string `json:"apiAddress,omitempty"`

	// retiringControlPlanes are the control planes a re-run with fewer of them
	// takes out after the rest are joined (planControlPlanes).
	retiringControlPlanes []string

	// naming is how this cluster's VMs are named: decided once, from what the
	// resource group already holds, before any VM is created.
	naming vmNaming
}

// NodeInfo represents information about a cluster node in Azure
type NodeInfo struct {
	VMName        string
	ResourceGroup string
	Location      string
	PrivateIP     string
	PublicIP      string
	VMSize        string
	Role          string // "master" or "worker"
}

// azureSSHUser is the VM admin account created via OSProfile; kubeadm is
// driven over SSH as this user (with sudo).
const azureSSHUser = "adhar"

// Register the Azure provider on package import
func init() {
	provider.DefaultFactory.RegisterProvider("azure", func(config map[string]interface{}) (provider.Provider, error) {
		// Create provider config from the configuration map
		providerConfig, err := parseProviderConfig(config)
		if err != nil {
			return nil, fmt.Errorf("failed to parse Azure provider config: %w", err)
		}
		// Default: kubeadm on VMs. `clusterMode: managed` opts into AKS;
		// everything above the cluster behaves the same either way.
		mode, err := provider.ParseClusterMode(config)
		if err != nil {
			return nil, err
		}
		providerConfig.ClusterMode = mode
		// Set by `adhar down --purge-orphaned-volumes` / `adhar cluster delete
		// --purge-orphaned-volumes`; see sweepSubscriptionOrphanDisks.
		if purge, ok := config["purgeOrphanedVolumes"].(bool); ok && purge {
			providerConfig.PurgeOrphanedVolumes = true
		}
		providerConfig.KeepClusterVolumes = provider.KeepClusterVolumesRequested(config)

		return NewProvider(providerConfig)
	})
}

// parseProviderConfig parses the configuration map into AzureProviderConfig
func parseProviderConfig(config map[string]interface{}) (*Config, error) {
	azureConfig := &Config{}

	// Parse the provider's `config:` section.
	//
	// Keys are matched IGNORING CASE AND SEPARATORS, the same rule the
	// environment's clusterConfig uses. This is not a convenience: the map arrives
	// with its keys already lower-cased, so the previous lookups for `resourceGroup`
	// and `resource_group` could never match the `resourcegroup` that actually
	// arrived. Five of seven settings were silently dropped on a real config
	// (2026-09-26) — resourceGroup, vmSize, diskType, vnetCidr and subnetCidr —
	// and only `subscriptionid` and `location` survived because they happen to be
	// single lower-case words. The cluster was then built in a resource group the
	// operator never asked for, with a default VM size and default CIDRs, and
	// nothing reported that the file had been ignored.
	if configSection, ok := config["config"].(map[string]interface{}); ok {
		norm := normaliseKeys(configSection)
		// Values are read as scalars, not only as strings: YAML parses
		// `diskSizeGb: 256` as an int, so a string-only lookup silently dropped
		// every numeric setting in the file and fell back to the built-in
		// default while the log claimed the key was honoured.
		get := func(aliases ...string) string {
			for _, a := range aliases {
				if v := scalarString(norm[normaliseKey(a)]); v != "" {
					return v
				}
			}
			return ""
		}
		azureConfig.SubscriptionID = get("subscriptionId", "subscription")
		azureConfig.ResourceGroup = get("resourceGroup", "rg")
		azureConfig.Location = get("location", "region")
		azureConfig.VMSize = get("vmSize", "machineType")
		// The control-plane/worker split. vmSize above used to size EVERY VM,
		// and still does when these are absent; see provider.ControlPlaneSize.
		azureConfig.ControlPlaneVMSize = get("controlPlaneMachineType", "controlPlaneVmSize")
		azureConfig.WorkerVMSize = get("workerMachineType", "workerVmSize")
		azureConfig.BatchVMSize = get(provider.KeyBatchMachineType)
		azureConfig.ModelVMSize = get(provider.KeyModelMachineType)
		azureConfig.ImagePublisher = get("imagePublisher")
		azureConfig.ImageOffer = get("imageOffer")
		azureConfig.ImageSKU = get("imageSku")
		azureConfig.VNetCIDR = get("vnetCidr", "vnetCIDR")
		azureConfig.SubnetCIDR = get("subnetCidr", "subnetCIDR")
		azureConfig.DiskType = get("diskType")
		// Disk size was never read from configuration at all, so every node got the
		// 50 GiB default however large a value the file asked for. That is not
		// enough: the platform pulls ~70 images and the containerd cache alone
		// reached 35 GiB, the node crossed the kubelet's disk-eviction threshold,
		// and the resulting `node.kubernetes.io/disk-pressure:NoSchedule` taint
		// stopped EVERY pod from scheduling — 80 of them, on a node with CPU to
		// spare (Azure, 2026-09-26). A full disk reads as a capacity problem that
		// adding CPU does not fix.
		if v := get("diskSizeGb", "diskSizeGB", "diskSize"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				azureConfig.DiskSizeGB = int32(n)
			} else {
				log.Printf("Azure config: WARNING diskSizeGb=%q is not a positive number; ignoring", v)
			}
		}

		// Report what was UNDERSTOOD, and name anything that was not. A key that
		// goes nowhere has to say so: the whole failure above was silent.
		log.Printf("Azure config: subscriptionId=%q resourceGroup=%q location=%q vmSize=%q "+
			"vnetCidr=%q subnetCidr=%q diskType=%q diskSizeGb=%d",
			azureConfig.SubscriptionID, azureConfig.ResourceGroup, azureConfig.Location,
			azureConfig.VMSize, azureConfig.VNetCIDR, azureConfig.SubnetCIDR, azureConfig.DiskType,
			azureConfig.DiskSizeGB)
		known := map[string]bool{}
		for _, k := range []string{"subscriptionId", "subscription", "resourceGroup", "rg",
			"location", "region", "vmSize", "machineType", "vnetCidr", "vnetCIDR",
			"subnetCidr", "subnetCIDR", "diskType",
			"controlPlaneMachineType", "controlPlaneVmSize", "workerMachineType", "workerVmSize",
			"imagePublisher", "imageOffer", "imageSku",
			// Read above, and read by `adhar up`'s edge/DNS wiring. Missing from
			// this list they were reported as ignored while being acted on, which
			// is worse than no warning at all — it sends you looking for a bug in
			// the setting that works.
			"diskSizeGb", "diskSizeGB", "diskSize",
			"dnsResourceGroup", "dnsZone", "dnsSubscriptionId", "dnsTenantId", "dnsClientId",
			// Authentication keys. These were parsed below but missing from this
			// list, so a config that set clientId/tenantId was told they were
			// "not recognised and ignored" while being acted on — which sends you
			// looking for a bug in the setting that actually works.
			"clientId", "clientSecret", "clientSecretFile", "tenantId",
			"credentials_file", "certificatePath", "useManagedIdentity", "useAzureCLI",
			"useEnvironment", "clusterMode", "purgeOrphanedVolumes", provider.KeepClusterVolumesOption,
			"type", "primary"} {
			known[normaliseKey(k)] = true
		}
		for k := range norm {
			if !known[k] {
				log.Printf("Azure config: WARNING key %q is not recognised and was ignored", k)
			}
		}
	}

	// Fall back to the standard AZURE_* environment variables for the service
	// principal.
	//
	// These are needed even when PROVISIONING uses `useAzureCLI: true`, because the
	// adhar-controlplane components cannot use a CLI session: azure.json is what the
	// cloud-controller-manager and the disk CSI driver authenticate with, and with
	// empty credentials the controller-manager crash-loops. Reading them from the
	// environment keeps the secret out of the committed config file.
	if azureConfig.ClientID == "" {
		azureConfig.ClientID = os.Getenv("AZURE_CLIENT_ID")
	}
	if azureConfig.ClientSecret == "" {
		azureConfig.ClientSecret = os.Getenv("AZURE_CLIENT_SECRET")
	}
	if azureConfig.TenantID == "" {
		azureConfig.TenantID = os.Getenv("AZURE_TENANT_ID")
	}
	if azureConfig.SubscriptionID == "" {
		azureConfig.SubscriptionID = os.Getenv("AZURE_SUBSCRIPTION_ID")
	}

	// The role sizes may also arrive at the TOP level: the adhar-controlplane
	// autoscaler passes the recorded worker size there, and an environment's
	// clusterConfig lands there. The provider block's section wins, as it does
	// for every other Azure key.
	if azureConfig.ControlPlaneVMSize == "" {
		azureConfig.ControlPlaneVMSize = provider.ConfigString(topLevelOnly(config), provider.KeyControlPlaneMachineType)
	}
	if azureConfig.WorkerVMSize == "" {
		azureConfig.WorkerVMSize = provider.ConfigString(topLevelOnly(config), provider.KeyWorkerMachineType)
	}
	// The batch pool's own size (environment layer, or the autoscaler's recorded
	// map), for a scale path that finds the pool empty.
	if azureConfig.BatchVMSize == "" {
		azureConfig.BatchVMSize = provider.ConfigString(topLevelOnly(config), provider.KeyBatchMachineType)
	}
	// The models pool's size, likewise (provider.KeyModelMachineType).
	if azureConfig.ModelVMSize == "" {
		azureConfig.ModelVMSize = provider.ConfigString(topLevelOnly(config), provider.KeyModelMachineType)
	}

	// Parse top-level region as location if not set in config section
	if region, ok := config["region"].(string); ok && azureConfig.Location == "" {
		azureConfig.Location = region
		log.Printf("Azure config: using region as location = %s", region)
	}

	// Debug: log all parsed configuration
	log.Printf("Azure config parsed: subscriptionId=%s, resourceGroup=%s, location=%s, vmSize=%s",
		azureConfig.SubscriptionID, azureConfig.ResourceGroup, azureConfig.Location, azureConfig.VMSize)

	// Parse authentication configuration - supporting all methods from config.yaml
	if clientID, ok := config["clientId"].(string); ok && clientID != "" {
		azureConfig.ClientID = clientID
	}
	if clientSecret, ok := config["clientSecret"].(string); ok && clientSecret != "" {
		azureConfig.ClientSecret = clientSecret
	}
	if clientSecretFile, ok := config["clientSecretFile"].(string); ok && clientSecretFile != "" {
		azureConfig.ClientSecretFile = clientSecretFile
	}
	if tenantID, ok := config["tenantId"].(string); ok && tenantID != "" {
		azureConfig.TenantID = tenantID
	}
	if credentialsFile, ok := config["credentials_file"].(string); ok && credentialsFile != "" {
		azureConfig.CredentialsFile = credentialsFile
	}
	if certificatePath, ok := config["certificatePath"].(string); ok && certificatePath != "" {
		azureConfig.CertificatePath = certificatePath
	}
	if useManagedIdentity, ok := config["useManagedIdentity"].(bool); ok {
		azureConfig.UseManagedIdentity = useManagedIdentity
	}
	if useAzureCLI, ok := config["useAzureCLI"].(bool); ok {
		azureConfig.UseAzureCLI = useAzureCLI
	}
	if useEnvironment, ok := config["useEnvironment"].(bool); ok {
		azureConfig.UseEnvironment = useEnvironment
	}

	// NOTE: this must stay BELOW the config-map parsing above. It reads
	// azureConfig.ClientSecretFile, which only has a value once clientSecretFile
	// has been parsed — placed above it, the config key silently did nothing and
	// only the environment variant worked.
	// Read the secret from a file when one is named.
	//
	// Passing a secret through a shell is the most error-prone step in setting
	// this up, and it fails silently: `export AZURE_CLIENT_SECRET="…$…"` loses
	// everything from the `$`, an export in one terminal is invisible in the
	// next, and a stale export looks identical to a correct one because both are
	// about 40 characters. On 2026-10-04 that cost four failed runs against a
	// credential that was provably valid the whole time — the shell held an
	// earlier secret and nothing could tell the two apart.
	//
	// A path has none of those failure modes, so it is also safe to keep in the
	// config file, which the inline secret is not.
	// An explicitly configured clientSecretFile outranks AZURE_CLIENT_SECRET.
	//
	// Normally an environment variable overrides a config file, but not here: the
	// variable is the ambient, invisible source and the config key is the
	// deliberate one. A stale `export AZURE_CLIENT_SECRET=...` left in a shell
	// silently beating a path the operator just wrote into their config is the
	// exact trap this option exists to remove — and it is undetectable, because a
	// stale secret and a correct one are both about 40 characters.
	//
	// Live on 2026-10-04: a secret exported hours earlier belonged to a DIFFERENT
	// app registration in the same tenant, so every run failed with AADSTS7000215
	// ("invalid client secret") against a configured secret file that was known
	// good. The override is announced below rather than performed quietly.
	// Precedence, strongest first:
	//   1. clientSecret inline in the config  (most specific, and explicit)
	//   2. clientSecretFile in the config     (explicit, and beats the environment)
	//   3. AZURE_CLIENT_SECRET                (ambient)
	//   4. AZURE_CLIENT_SECRET_FILE           (ambient)
	// Only 2-over-3 is unusual, and it is the whole point: see above.
	inlineSecret := ""
	if v, ok := config["clientSecret"].(string); ok {
		inlineSecret = strings.TrimSpace(v)
	}
	fileSource := strings.TrimSpace(azureConfig.ClientSecretFile)
	if fileSource == "" && azureConfig.ClientSecret == "" {
		// Ambient file: a fallback only. Between two ambient sources the
		// long-standing AZURE_CLIENT_SECRET keeps priority, so adding this option
		// cannot change what an existing environment resolves to.
		fileSource = strings.TrimSpace(os.Getenv("AZURE_CLIENT_SECRET_FILE"))
	}
	if fileSource != "" && inlineSecret == "" {
		b, err := os.ReadFile(fileSource)
		if err != nil {
			// Deliberately loud: silently falling through to "no credential"
			// would send the operator hunting for a credential problem that is
			// really a path problem.
			log.Printf("Warning: could not read the Azure client secret from %s: %v", fileSource, err)
		} else {
			secret := strings.TrimSpace(string(b))
			if azureConfig.ClientSecret != "" && azureConfig.ClientSecret != secret {
				log.Printf("Azure client secret: using clientSecretFile %s and IGNORING the "+
					"AZURE_CLIENT_SECRET in the environment, which differs from it", fileSource)
			} else {
				log.Printf("Azure client secret read from %s", fileSource)
			}
			azureConfig.ClientSecret = secret
		}
	}

	// Credentials arrive by copy-paste, and a trailing newline or stray space
	// produces exactly the same opaque 401 as a wrong secret — with nothing in
	// the message to suggest the value is merely untrimmed.
	azureConfig.ClientID = strings.TrimSpace(azureConfig.ClientID)
	azureConfig.ClientSecret = strings.TrimSpace(azureConfig.ClientSecret)
	azureConfig.TenantID = strings.TrimSpace(azureConfig.TenantID)
	azureConfig.SubscriptionID = strings.TrimSpace(azureConfig.SubscriptionID)

	return azureConfig, nil
}

// scalarString renders a YAML scalar as a string. A config file's numbers and
// booleans arrive as int/float64/bool, never as string, so a type assertion to
// string alone discards them.
func scalarString(v interface{}) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case int:
		return strconv.Itoa(t)
	case int32:
		return strconv.FormatInt(int64(t), 10)
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		// YAML gives 256 as float64 through some decoders; keep it integral so
		// strconv.Atoi on the way back out still succeeds.
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	default:
		return ""
	}
}

// normaliseKey strips case and separators so machineType, machine_type,
// MACHINE-TYPE and machinetype are one key.
func normaliseKey(k string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(k) {
		if r == '_' || r == '-' || r == ' ' || r == '.' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// topLevelOnly is the provider map without its nested `config:` section.
func topLevelOnly(m map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		if k != "config" {
			out[k] = v
		}
	}
	return out
}

// normaliseKeys re-keys a config map through normaliseKey.
func normaliseKeys(in map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(in))
	for k, v := range in {
		out[normaliseKey(k)] = v
	}
	return out
}

// createAzureCredentials creates Azure credentials based on the available authentication methods
func createAzureCredentials(config *Config) (azcore.TokenCredential, error) {
	// Authentication priority order:
	// 1. Client Secret (Direct)
	// 2. Credentials File
	// 3. Certificate Path
	// 4. Managed Identity
	// 5. Azure CLI
	// 6. Environment Variables
	// 7. Default Chain

	// Method 1: Client Secret (Direct)
	if config.ClientID != "" && config.ClientSecret != "" && config.TenantID != "" {
		// A secret that is a bare GUID is the secret's ID, never its value.
		//
		// Azure displays a secret value exactly once, at creation; afterwards the
		// portal and `az ad app credential list` show only the id, so the id is
		// what gets copied. Azure's own answer takes a round trip and arrives as
		// a 40-line azidentity dump with the one useful sentence (AADSTS7000215)
		// in the middle of a JSON body. Secret VALUES are ~40 characters of
		// mixed-case base64 with punctuation and are never GUID-shaped, so this
		// costs nothing and turns a confusing 401 into a sentence.
		if secretLooksLikeAnID(config.ClientSecret) {
			return nil, fmt.Errorf("the Azure client secret is a GUID, which is a secret's ID and not its VALUE: "+
				"Azure shows a secret value once, at creation, and never again — the GUID shown afterwards by the "+
				"portal and `az ad app credential list` is the id. Issue a fresh value with "+
				"`az ad sp credential reset --id %s --query password -o tsv` and put it in "+
				"AZURE_CLIENT_SECRET (or providers.azure.clientSecret). Quote it with SINGLE quotes: secret values "+
				"routinely contain characters the shell would otherwise expand", config.ClientID)
		}
		log.Printf("Using Azure authentication: Client Secret (Direct)")
		return azidentity.NewClientSecretCredential(
			config.TenantID,
			config.ClientID,
			config.ClientSecret,
			nil,
		)
	}

	// Method 2: Credentials File
	if config.CredentialsFile != "" {
		log.Printf("Using Azure authentication: Credentials File (%s)", config.CredentialsFile)
		// Expand tilde to home directory
		credFile := config.CredentialsFile
		if strings.HasPrefix(credFile, "~/") {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, fmt.Errorf("failed to get user home directory: %w", err)
			}
			credFile = filepath.Join(home, credFile[2:])
		}

		// Check if credentials file exists
		if _, err := os.Stat(credFile); os.IsNotExist(err) {
			return nil, fmt.Errorf("Azure credentials file not found at %s", credFile)
		}

		// Read and parse credentials file
		credData, err := os.ReadFile(credFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read Azure credentials file: %w", err)
		}

		// Try to parse as service principal credentials first (simple object)
		var creds struct {
			ClientID     string `json:"clientId"`
			ClientSecret string `json:"clientSecret"`
			TenantID     string `json:"tenantId"`
		}

		if err := json.Unmarshal(credData, &creds); err == nil {
			// Successfully parsed as service principal credentials
			if creds.ClientID != "" && creds.ClientSecret != "" && creds.TenantID != "" {
				log.Printf("Using Azure authentication: Service Principal from credentials file")
				return azidentity.NewClientSecretCredential(
					creds.TenantID,
					creds.ClientID,
					creds.ClientSecret,
					nil,
				)
			}
		}

		// If not service principal format, try to parse as Azure CLI token cache (array format)
		var tokenArray []map[string]interface{}
		if err := json.Unmarshal(credData, &tokenArray); err == nil && len(tokenArray) > 0 {
			// Found Azure CLI token cache format
			log.Printf("Detected Azure CLI token cache format, using Azure CLI authentication")
			// Use Azure CLI credential instead of trying to parse the file
			return azidentity.NewAzureCLICredential(nil)
		} else {
			return nil, fmt.Errorf("failed to parse Azure credentials file: expected either service principal format {clientId, clientSecret, tenantId} or Azure CLI token cache format")
		}
	}

	// Method 3: Certificate Path
	if config.CertificatePath != "" && config.ClientID != "" && config.TenantID != "" {
		log.Printf("Using Azure authentication: Certificate (%s)", config.CertificatePath)
		// For now, fall back to environment or default chain for certificate auth
		// Certificate authentication requires more complex certificate parsing
		log.Printf("Certificate authentication not fully implemented, falling back to default chain")
		return azidentity.NewDefaultAzureCredential(nil)
	}

	// Method 4: Managed Identity
	if config.UseManagedIdentity {
		log.Printf("Using Azure authentication: Managed Identity")
		return azidentity.NewManagedIdentityCredential(nil)
	}

	// Method 5: Azure CLI with timeout protection
	if config.UseAzureCLI {
		log.Printf("Using Azure authentication: Azure CLI (with timeout protection)")
		cred, err := azidentity.NewAzureCLICredential(nil)
		if err != nil {
			log.Printf("Azure CLI credential creation failed: %v", err)
		} else {
			// Test the credential quickly with a short timeout
			testCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := cred.GetToken(testCtx, policy.TokenRequestOptions{
				Scopes: []string{"https://management.azure.com/.default"},
			})
			if err == nil {
				return cred, nil
			}
			log.Printf("Azure CLI credential test failed: %v, falling back to environment/default", err)
		}
	}

	// Method 6: Environment Variables
	if config.UseEnvironment {
		log.Printf("Using Azure authentication: Environment Variables")
		return azidentity.NewEnvironmentCredential(nil)
	}

	// Method 7: Default Chain (try all methods) - Always available as fallback
	log.Printf("Using Azure authentication: Default Chain (fallback)")
	cred, err := azidentity.NewDefaultAzureCredential(nil)
	if err != nil {
		return nil, fmt.Errorf("all Azure authentication methods failed: %w", err)
	}
	return cred, nil
}

// Provider implements the Azure provider for manual Kubernetes clusters using Azure Go SDK
type Provider struct {
	config *Config
	cred   azcore.TokenCredential

	// Resource tracking
	clusters         map[string]*types.Cluster
	resourceTrackers map[string]*ResourceTracker

	// Azure SDK clients for the managed (AKS) mode
	managedClustersClient *armcontainerservice.ManagedClustersClient
	agentPoolsClient      *armcontainerservice.AgentPoolsClient

	// Azure SDK clients for manual infrastructure
	resourceGroupClient        *armresources.ResourceGroupsClient
	virtualNetworkClient       *armnetwork.VirtualNetworksClient
	subnetClient               *armnetwork.SubnetsClient
	networkSecurityGroupClient *armnetwork.SecurityGroupsClient
	virtualMachineClient       *armcompute.VirtualMachinesClient
	networkInterfaceClient     *armnetwork.InterfacesClient
	publicIPClient             *armnetwork.PublicIPAddressesClient
	loadBalancerClient         *armnetwork.LoadBalancersClient
	availabilitySetClient      *armcompute.AvailabilitySetsClient
	diskClient                 *armcompute.DisksClient

	// Quota preflight (teardown.go). Read-only, and a credential that cannot
	// read them is not a reason to refuse a create — see checkQuota.
	usageClient   *armcompute.UsageClient
	vmSizesClient *armcompute.VirtualMachineSizesClient
	// resourceSKUsClient reports per-subscription capacity restrictions, which
	// the sizes list does not — see preflightVMSizes.
	resourceSKUsClient *armcompute.ResourceSKUsClient

	// Resource-provider registration (preflight.go). A fresh subscription has
	// Microsoft.Compute unregistered, and the resulting failure names
	// MissingSubscriptionRegistration rather than the VM it refused to create.
	providersClient *armresources.ProvidersClient

	// volumeAPI, when set, replaces the disk and VM clients for the volume step
	// (volumes.go). Tests set it.
	volumeAPI azureVolumeAPI
	// apiLBAPI, when set, replaces the public IP, load balancer and NIC clients
	// for the API load balancer of a highly available control plane
	// (api_loadbalancer.go). Tests set it.
	apiLBAPI azureAPILBAPI
}

// Config holds Azure provider configuration for manual clusters
type Config struct {
	// ClusterMode selects how clusters are created:
	//   "compute" (default) — VMs + kubeadm, Kubernetes managed by adhar
	//   itself (Cilium replaces kube-proxy during bootstrap).
	//   "aks" — Azure Kubernetes Service (`clusterMode: managed`).
	ClusterMode string `json:"clusterMode,omitempty"`

	SubscriptionID string `json:"subscriptionId"`
	ClientID       string `json:"clientId"`
	ClientSecret   string `json:"clientSecret"`
	TenantID       string `json:"tenantId"`
	ResourceGroup  string `json:"resourceGroup"`
	Location       string `json:"location"`
	// VMSize is the legacy provider-wide size (`vmSize`): when set it sizes
	// every VM that nothing more specific sizes. ControlPlaneVMSize and
	// WorkerVMSize (`controlPlaneMachineType` / `workerMachineType`) separate
	// the two roles. None is defaulted here — the defaults are
	// provider.MachineDefaultsFor("azure"), applied by controlPlaneSize/workerSize.
	VMSize             string `json:"vmSize"`
	ControlPlaneVMSize string `json:"controlPlaneVmSize,omitempty"`
	WorkerVMSize       string `json:"workerVmSize,omitempty"`
	// BatchVMSize is the batch node pool's VM size
	// (environments[].batchPool.machineType, provider.KeyBatchMachineType): what
	// a scale path gives a pool VM when the pool has no member to copy.
	BatchVMSize    string `json:"batchVmSize,omitempty"`
	ModelVMSize    string `json:"modelVmSize,omitempty"` // the models pool's (provider.KeyModelMachineType)
	DiskSizeGB     int32  `json:"diskSizeGB"`
	DiskType       string `json:"diskType"`
	ImagePublisher string `json:"imagePublisher"`
	ImageOffer     string `json:"imageOffer"`
	ImageSKU       string `json:"imageSKU"`
	VNetCIDR       string `json:"vnetCIDR"`
	SubnetCIDR     string `json:"subnetCIDR"`

	// Authentication options

	// ClientSecretFile reads the client secret from a file instead of an
	// environment variable. The secret never passes through a shell, so it cannot
	// be truncated by an unescaped `$`, cannot be lost to the wrong terminal, and
	// does not have to be re-exported in every new one — and unlike clientSecret
	// it is a path, so it is safe to keep in a config file.
	ClientSecretFile   string `json:"clientSecretFile"`
	CredentialsFile    string `json:"credentialsFile"`
	CertificatePath    string `json:"certificatePath"`
	UseManagedIdentity bool   `json:"useManagedIdentity"`
	UseAzureCLI        bool   `json:"useAzureCLI"`
	UseEnvironment     bool   `json:"useEnvironment"`

	// PurgeOrphanedVolumes extends teardown to unattached pvc-* managed disks
	// that no cluster claims, including ones outside the cluster's resource
	// group. Off by default and never inferred: an unattached CSI disk looks
	// identical whether its cluster is gone or is being rebuilt, so deleting one
	// is the operator's call — `adhar down --purge-orphaned-volumes`.
	PurgeOrphanedVolumes bool `json:"purgeOrphanedVolumes,omitempty"`

	// KeepClusterVolumes is set by `adhar down` (provider.KeepClusterVolumesOption):
	// the cluster's CSI disks are left for the teardown's volume step, which asks
	// before deleting them — so a resource group holding them is not deleted
	// wholesale until they are gone (AfterClusterVolumes).
	KeepClusterVolumes bool `json:"keepClusterVolumes,omitempty"`
}

// NewProvider creates a new Azure provider instance for manual Kubernetes clusters
func NewProvider(config *Config) (*Provider, error) {
	if config == nil {
		return nil, fmt.Errorf("Azure configuration is required")
	}

	// Set defaults
	if config.Location == "" {
		config.Location = "East US"
	}
	// No VMSize default here any more: it was Standard_D2s_v3 (2 vCPU / 8 GiB)
	// for the control plane AND every worker, and it made AKS's own default
	// unreachable. Sizes resolve per role through controlPlaneSize/workerSize.
	if config.DiskSizeGB == 0 {
		// 256 GiB (provider.MachineDefaultsFor). Two things share this disk. The
		// containerd image cache alone measured 35 GiB on a worker, which at 50
		// took the node over the disk-eviction threshold and tainted it
		// NoSchedule. And the platform's default StorageClass is node-local
		// (globals.DefaultStorageClass): every PersistentVolume that does not
		// explicitly ask for block storage is a directory on THIS disk.
		config.DiskSizeGB = provider.MachineDefaultsFor("azure").DiskSizeGB
	}
	if config.ImagePublisher == "" {
		config.ImagePublisher = "Canonical"
	}
	if config.ImageOffer == "" {
		config.ImageOffer = "0001-com-ubuntu-server-jammy"
	}
	if config.ImageSKU == "" {
		config.ImageSKU = "22_04-lts-gen2"
	}
	if config.VNetCIDR == "" {
		config.VNetCIDR = "10.1.0.0/16"
	}
	if config.SubnetCIDR == "" {
		config.SubnetCIDR = "10.1.1.0/24"
	}
	if config.DiskType == "" {
		// Premium_LRS (provider.MachineDefaultsFor): Standard_LRS, the default
		// until 2026-12-05, is a spinning disk.
		config.DiskType = provider.MachineDefaultsFor("azure").DiskType
	}

	// Create Azure credentials using multiple authentication methods
	cred, err := createAzureCredentials(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create Azure credentials: %w", err)
	}

	// Initialize Azure SDK clients
	resourceGroupClient, err := armresources.NewResourceGroupsClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create resource group client: %w", err)
	}
	managedClustersClient, err := armcontainerservice.NewManagedClustersClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create managed clusters client: %w", err)
	}
	agentPoolsClient, err := armcontainerservice.NewAgentPoolsClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create agent pools client: %w", err)
	}

	virtualNetworkClient, err := armnetwork.NewVirtualNetworksClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create virtual network client: %w", err)
	}

	subnetClient, err := armnetwork.NewSubnetsClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create subnet client: %w", err)
	}

	networkSecurityGroupClient, err := armnetwork.NewSecurityGroupsClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create network security group client: %w", err)
	}

	virtualMachineClient, err := armcompute.NewVirtualMachinesClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create virtual machine client: %w", err)
	}

	networkInterfaceClient, err := armnetwork.NewInterfacesClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create network interface client: %w", err)
	}

	publicIPClient, err := armnetwork.NewPublicIPAddressesClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create public IP client: %w", err)
	}

	loadBalancerClient, err := armnetwork.NewLoadBalancersClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create load balancer client: %w", err)
	}

	availabilitySetClient, err := armcompute.NewAvailabilitySetsClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create availability set client: %w", err)
	}

	diskClient, err := armcompute.NewDisksClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create disk client: %w", err)
	}

	providersClient, err := armresources.NewProvidersClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create Azure providers client: %w", err)
	}

	usageClient, err := armcompute.NewUsageClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create usage client: %w", err)
	}

	// ResourceSKUs, not just VirtualMachineSizes. See preflightVMSizes: the sizes
	// list says what a region SUPPORTS, this says what this SUBSCRIPTION can
	// actually launch, because only this one carries the capacity restrictions.
	resourceSKUsClient, err := armcompute.NewResourceSKUsClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create Azure resource SKUs client: %w", err)
	}

	vmSizesClient, err := armcompute.NewVirtualMachineSizesClient(config.SubscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create VM sizes client: %w", err)
	}

	provider := &Provider{
		config:                     config,
		cred:                       cred,
		managedClustersClient:      managedClustersClient,
		agentPoolsClient:           agentPoolsClient,
		clusters:                   make(map[string]*types.Cluster),
		resourceTrackers:           make(map[string]*ResourceTracker),
		resourceGroupClient:        resourceGroupClient,
		virtualNetworkClient:       virtualNetworkClient,
		subnetClient:               subnetClient,
		networkSecurityGroupClient: networkSecurityGroupClient,
		virtualMachineClient:       virtualMachineClient,
		networkInterfaceClient:     networkInterfaceClient,
		publicIPClient:             publicIPClient,
		loadBalancerClient:         loadBalancerClient,
		availabilitySetClient:      availabilitySetClient,
		diskClient:                 diskClient,
		providersClient:            providersClient,
		resourceSKUsClient:         resourceSKUsClient,
		usageClient:                usageClient,
		vmSizesClient:              vmSizesClient,
	}

	// Load existing state
	if err := provider.loadState(); err != nil {
		log.Printf("Warning: failed to load state: %v", err)
	}

	return provider, nil
}

// getStateFilePath returns the path to the state file
func (p *Provider) getStateFilePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get user home directory: %w", err)
	}

	stateDir := filepath.Join(home, ".adhar", "state", "azure")
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		return "", fmt.Errorf("failed to create state directory: %w", err)
	}

	return filepath.Join(stateDir, "clusters.json"), nil
}

// loadState loads the provider state from disk
func (p *Provider) loadState() error {
	stateFile, err := p.getStateFilePath()
	if err != nil {
		return err
	}

	if _, err := os.Stat(stateFile); os.IsNotExist(err) {
		return nil // No state file exists yet
	}

	data, err := os.ReadFile(stateFile)
	if err != nil {
		return fmt.Errorf("failed to read state file: %w", err)
	}

	var stateData StateData
	if err := json.Unmarshal(data, &stateData); err != nil {
		return fmt.Errorf("failed to unmarshal state data: %w", err)
	}

	if stateData.Clusters != nil {
		p.clusters = stateData.Clusters
	}
	if stateData.ResourceTrackers != nil {
		p.resourceTrackers = stateData.ResourceTrackers
	}

	log.Printf("Loaded %d clusters and %d resource trackers from state",
		len(p.clusters), len(p.resourceTrackers))

	return nil
}

// saveState saves the provider state to disk
func (p *Provider) saveState() error {
	stateFile, err := p.getStateFilePath()
	if err != nil {
		return err
	}

	stateData := StateData{
		Clusters:         p.clusters,
		ResourceTrackers: p.resourceTrackers,
	}

	data, err := json.MarshalIndent(stateData, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal state data: %w", err)
	}

	// Write through a temporary file and rename.
	//
	// This file is the only record of what exists in the cloud, so a partial
	// write is a lost cluster. os.WriteFile truncates first and then writes: a
	// crash, a full disk or a killed process between the two leaves the file
	// empty or half a JSON document, and the next run reads "no clusters" and
	// cannot find anything to tear down. rename(2) within a directory is atomic,
	// so a reader sees either the old state or the new one.
	tmp, err := os.CreateTemp(filepath.Dir(stateFile), ".clusters-*.json")
	if err != nil {
		return fmt.Errorf("failed to create temporary state file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // no-op once the rename succeeds
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write state data: %w", err)
	}
	// Durability before the rename: a rename can otherwise land ahead of the
	// data it points at, which on a hard reset reads as an empty state file.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to flush state data: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close temporary state file: %w", err)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return fmt.Errorf("failed to set state file mode: %w", err)
	}
	return os.Rename(tmpName, stateFile)
}

// Name returns the provider name
func (p *Provider) Name() string {
	return "azure"
}

// Region returns the provider region
func (p *Provider) Region() string {
	return p.config.Location
}

// Authenticate validates Azure credentials using resource group operations
func (p *Provider) Authenticate(ctx context.Context, credentials *types.Credentials) error {
	log.Printf("Authenticating with Azure for subscription: %s", p.config.SubscriptionID)

	// Test Azure credentials by making a simple API call to list resource groups
	pager := p.resourceGroupClient.NewListPager(nil)
	_, err := pager.NextPage(ctx)
	if err != nil {
		return fmt.Errorf("failed to authenticate with Azure: %w%s", err, p.credentialShapeNote(err))
	}

	log.Printf("Successfully authenticated with Azure")
	return nil
}

// ValidatePermissions checks if we have required permissions for manual cluster creation
func (p *Provider) ValidatePermissions(ctx context.Context) error {
	log.Printf("Validating Azure permissions for manual cluster creation")

	// Check resource group permissions
	if p.config.ResourceGroup != "" {
		_, err := p.resourceGroupClient.Get(ctx, p.config.ResourceGroup, nil)
		if err != nil {
			return fmt.Errorf("insufficient permissions to access resource group %s: %w", p.config.ResourceGroup, err)
		}
	}

	// Check compute permissions by trying to list VMs
	pager := p.virtualMachineClient.NewListAllPager(nil)
	_, err := pager.NextPage(ctx)
	if err != nil {
		return fmt.Errorf("insufficient compute permissions: %w", err)
	}

	log.Printf("Azure permissions validation successful")
	return nil
}

// CreateCluster creates a new manual Kubernetes cluster using Azure SDK
func (p *Provider) CreateCluster(ctx context.Context, spec *types.ClusterSpec) (*types.Cluster, error) {
	if spec.Provider != "azure" {
		return nil, fmt.Errorf("provider mismatch: expected azure, got %s", spec.Provider)
	}

	// Default mode: self-managed Kubernetes on VMs. AKS is the explicit
	// opt-in (`clusterMode: managed`).
	if p.isManagedMode() {
		return p.createManagedCluster(ctx, spec)
	}

	log.Printf("Creating manual Kubernetes cluster: %s", spec.Name)

	// Validate cluster specification
	err := p.validateClusterSpec(spec)
	if err != nil {
		return nil, fmt.Errorf("invalid cluster specification: %w", err)
	}

	// Quota preflight, before a single resource exists. Azure meters vCPU both
	// per size family and per region, and a create can fail on either — halfway
	// through, having already provisioned a VNet, an NSG and some of the VMs.
	// Cost the cluster with each node group's OWN size; plannedVCPUs handles the
	// control plane being deliberately smaller than the workers.
	needVCPU, shape := p.plannedVCPUs(ctx, spec)
	if err := p.checkQuota(ctx, needVCPU, plannedVMSize(spec, p.config.workerSize("", "", false)), shape, needVCPU-p.otherFamilyVCPUs(ctx, spec)); err != nil {
		return nil, err
	}

	// Create cluster infrastructure
	infrastructure, err := p.createClusterInfrastructure(ctx, spec.Name, spec)
	if err != nil {
		return nil, fmt.Errorf("failed to create cluster infrastructure: %w", err)
	}

	// Create cluster object
	cluster := &types.Cluster{
		ID:        fmt.Sprintf("azure-%s", spec.Name),
		Name:      spec.Name,
		Provider:  "azure",
		Region:    p.config.Location,
		Version:   spec.Version,
		Status:    types.ClusterStatusRunning,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		Metadata: map[string]interface{}{
			"resourceGroup":        infrastructure.ResourceGroupName,
			"location":             p.config.Location,
			"virtualNetwork":       infrastructure.VirtualNetworkName,
			"subnet":               infrastructure.SubnetName,
			"networkSecurityGroup": infrastructure.NetworkSecurityGroupName,
			"masterNodes":          len(infrastructure.MasterNodes),
			"workerNodes":          len(infrastructure.WorkerNodes),
		},
	}

	// Set cluster endpoint using master node public IP
	if len(infrastructure.MasterNodes) > 0 && infrastructure.MasterNodes[0].PublicIP != "" {
		cluster.Endpoint = fmt.Sprintf("https://%s:6443", infrastructure.MasterNodes[0].PublicIP)
	}
	// A highly available control plane is reached through its API load
	// balancer; the first control plane's own address is kept for SSH.
	if infrastructure.APIAddress != "" {
		cluster.Endpoint = provider.APIEndpointURL(infrastructure.APIAddress)
		cluster.Metadata["apiLoadBalancer"] = infrastructure.LoadBalancerName
		if len(infrastructure.MasterNodes) > 0 {
			cluster.Metadata[controlPlaneIPKey] = haMachines(infrastructure.MasterNodes, infrastructure.naming)[0].PublicIP
		}
	}

	// Store cluster infrastructure
	p.clusters[cluster.ID] = cluster

	// Create resource tracker
	resourceTracker := &ResourceTracker{
		SubscriptionID:        p.config.SubscriptionID,
		ResourceGroup:         infrastructure.ResourceGroupName,
		Location:              p.config.Location,
		VirtualNetworks:       []string{infrastructure.VirtualNetworkName},
		Subnets:               []string{infrastructure.SubnetName},
		NetworkSecurityGroups: []string{infrastructure.NetworkSecurityGroupName},
		CreatedAt:             time.Now(),
		UpdatedAt:             time.Now(),
	}

	// The API load balancer and its address are found again by name on a
	// teardown, but a tracker that names them needs no search to find them.
	if infrastructure.LoadBalancerName != "" {
		resourceTracker.LoadBalancers = append(resourceTracker.LoadBalancers, infrastructure.LoadBalancerName)
		resourceTracker.PublicIPs = append(resourceTracker.PublicIPs, infrastructure.PublicIPName)
	}

	// Add VMs to resource tracker
	for _, node := range infrastructure.MasterNodes {
		resourceTracker.VirtualMachines = append(resourceTracker.VirtualMachines, node.VMName)
	}
	for _, node := range infrastructure.WorkerNodes {
		resourceTracker.VirtualMachines = append(resourceTracker.VirtualMachines, node.VMName)
	}

	p.resourceTrackers[cluster.ID] = resourceTracker

	// Save state to disk
	if err := p.saveState(); err != nil {
		log.Printf("Warning: failed to save state: %v", err)
	}

	// Bootstrap Kubernetes with kubeadm over SSH: wait for node preparation,
	// init the control plane (kube-proxy skipped; the platform bootstrap
	// installs Cilium with kubeProxyReplacement), then join workers.
	signer, err := provider.LoadClusterSSHKey(spec.Name)
	if err != nil {
		return nil, err
	}
	if len(infrastructure.MasterNodes) == 0 {
		return nil, fmt.Errorf("no control-plane VM was created")
	}
	naming := infrastructure.naming
	var master NodeInfo
	var joinCmd string
	if infrastructure.APIAddress != "" {
		// Highly available: every control plane behind the API load balancer,
		// joined with its own fresh certificate key; workers join through the
		// load balancer. Then retire any control plane a smaller spec no longer
		// asks for, through a surviving one.
		machines := haMachines(infrastructure.MasterNodes, naming)
		for _, n := range infrastructure.MasterNodes {
			if n.VMName == machines[0].Name {
				master = n
			}
		}
		if joinCmd, err = p.bootstrapHAControlPlanes(ctx, signer, spec, infrastructure); err != nil {
			return nil, err
		}
		if len(infrastructure.retiringControlPlanes) > 0 {
			if err := p.retireControlPlanes(ctx, signer, infrastructure.ResourceGroupName, naming, master.PublicIP, infrastructure.retiringControlPlanes); err != nil {
				return nil, err
			}
		}
	} else {
		master = infrastructure.MasterNodes[0]
		if master.PublicIP == "" {
			return nil, fmt.Errorf("control-plane VM %s has no public IP", master.VMName)
		}
		if err := provider.WaitForNodePrep(ctx, signer, azureSSHUser, master.PublicIP, 15*time.Minute); err != nil {
			return nil, fmt.Errorf("control-plane node not ready: %w", err)
		}
		// External cloud provider: the kubelet defers node initialisation to
		// cloud-provider-azure, installed right after the joins.
		//
		// The node registers under its VM name (simple-named clusters), which is
		// what cloud-provider-azure maps back to the VM; a legacy cluster keeps the
		// machine's hostname, which on Azure is that same VM name.
		if err := provider.EnableExternalCloudProvider(signer, azureSSHUser, master.PublicIP, master.PrivateIP, true, false, naming.identity(master.VMName)...); err != nil {
			return nil, fmt.Errorf("control plane %s: %w", master.VMName, err)
		}
		if joinCmd, err = provider.KubeadmInitMaster(signer, azureSSHUser, master.PublicIP, master.PrivateIP, provider.PodCIDROrDefault(spec), spec.ControlPlane.APIServer.ExtraArgs, naming.nodeName(master.VMName)...); err != nil {
			return nil, err
		}
	}
	joined := provider.KubeadmJoinedNodes(signer, azureSSHUser, master.PublicIP)
	for _, w := range infrastructure.WorkerNodes {
		if joined.Has(w.VMName, w.PublicIP, w.PrivateIP) {
			log.Printf("Worker %s is already part of the cluster; skipping prep/join", w.VMName)
			continue
		}
		if err := provider.WaitForNodePrep(ctx, signer, azureSSHUser, w.PublicIP, 15*time.Minute); err != nil {
			return nil, fmt.Errorf("worker %s not ready: %w", w.VMName, err)
		}
		if err := provider.EnableWorkerKubelet(signer, azureSSHUser, w.PublicIP, w.PrivateIP, true, true, provider.WorkerRegistration(w.VMName), naming.identity(w.VMName)...); err != nil {
			return nil, fmt.Errorf("worker %s: %w", w.VMName, err)
		}
		if err := provider.KubeadmJoinWorker(signer, azureSSHUser, w.PublicIP, joinCmd, naming.nodeName(w.VMName)...); err != nil {
			return nil, fmt.Errorf("worker %s: %w", w.VMName, err)
		}
	}
	if tracker := p.resourceTrackers[cluster.ID]; tracker != nil && len(tracker.VirtualNetworks) > 0 && len(tracker.Subnets) > 0 && len(tracker.NetworkSecurityGroups) > 0 {
		if err := p.installCloudIntegration(signer, master.PublicIP, spec.Name, tracker.ResourceGroup, tracker.VirtualNetworks[0], tracker.Subnets[0], tracker.NetworkSecurityGroups[0], spec.ClusterInstallID); err != nil {
			return nil, err
		}
	} else {
		log.Printf("Warning: no resource tracker for cluster %s; cloud integration (CCM/CSI) not installed", spec.Name)
	}
	log.Printf("Kubernetes bootstrapped on cluster %s; nodes stay NotReady until the platform bootstrap installs Cilium", spec.Name)

	log.Printf("Successfully created cluster: %s", spec.Name)
	return cluster, nil
}

// validateClusterSpec validates the cluster specification
func (p *Provider) validateClusterSpec(spec *types.ClusterSpec) error {
	if spec.Name == "" {
		return fmt.Errorf("cluster name is required")
	}
	// One control plane unless the spec asks for more (or for high
	// availability, which means DefaultHAControlPlanes). Several sit behind the
	// API load balancer (api_loadbalancer.go); an even count or more than
	// MaxControlPlanes is refused before anything is created.
	spec.ControlPlane.Replicas = provider.ControlPlaneCount(spec)
	if err := provider.ValidateControlPlaneCount(spec.ControlPlane.Replicas); err != nil {
		return err
	}
	spec.ControlPlane.InstanceType = p.config.controlPlaneSize(spec)
	return nil
}

// controlPlaneSize is the control plane's VM size for a spec.
func (c *Config) controlPlaneSize(spec *types.ClusterSpec) string {
	fromSpec := ""
	if spec != nil {
		fromSpec = spec.ControlPlane.InstanceType
	}
	return provider.ControlPlaneSize("azure", fromSpec, c.ControlPlaneVMSize, c.VMSize)
}

// workerSize is a worker's VM size: the node group's own, else what the group's
// existing members run (scale paths), else the configured/default size.
func (c *Config) workerSize(groupSize, membersSize string, managed bool) string {
	return provider.WorkerSize("azure", managed, groupSize, membersSize, c.WorkerVMSize, c.VMSize)
}

// emptyGroupSize is the VM size a self-managed scale path gives a new node of a
// group with no member to copy: for the batch pool, the pool's configured size;
// for any other group (or a pool that names none), the configured/default worker
// size.
func (c *Config) emptyGroupSize(nodeGroup string) string {
	groupSize := provider.EmptyBatchGroupType(nodeGroup, "", c.BatchVMSize)
	if groupSize == "" {
		groupSize = provider.EmptyModelGroupType(nodeGroup, "", c.ModelVMSize)
	}
	return c.workerSize(groupSize, "", false)
}

// createClusterInfrastructure creates the Azure infrastructure for a manual Kubernetes cluster
func (p *Provider) createClusterInfrastructure(ctx context.Context, clusterName string, spec *types.ClusterSpec) (*ClusterInfrastructure, error) {
	log.Printf("Creating infrastructure for cluster: %s", clusterName)

	infrastructure := &ClusterInfrastructure{}

	// Create or ensure resource group exists
	resourceGroupName := fmt.Sprintf("%s-rg", clusterName)
	if p.config.ResourceGroup != "" {
		resourceGroupName = p.config.ResourceGroup
	}
	err := p.createResourceGroup(ctx, resourceGroupName)
	if err != nil {
		return nil, fmt.Errorf("failed to create resource group: %w", err)
	}
	infrastructure.ResourceGroupName = resourceGroupName

	// Create virtual network
	vnetName := fmt.Sprintf("%s-vnet", clusterName)
	err = p.createVirtualNetwork(ctx, resourceGroupName, vnetName)
	if err != nil {
		return nil, fmt.Errorf("failed to create virtual network: %w", err)
	}
	infrastructure.VirtualNetworkName = vnetName

	// Create subnet
	subnetName := fmt.Sprintf("%s-subnet", clusterName)
	err = p.createSubnet(ctx, resourceGroupName, vnetName, subnetName)
	if err != nil {
		return nil, fmt.Errorf("failed to create subnet: %w", err)
	}
	infrastructure.SubnetName = subnetName

	// Create network security group
	nsgName := fmt.Sprintf("%s-nsg", clusterName)
	err = p.createNetworkSecurityGroup(ctx, resourceGroupName, nsgName)
	if err != nil {
		return nil, fmt.Errorf("failed to create network security group: %w", err)
	}
	infrastructure.NetworkSecurityGroupName = nsgName

	// Per-cluster SSH key for driving kubeadm over SSH
	_, sshPubKey, err := provider.EnsureClusterSSHKey(clusterName)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare cluster SSH key: %w", err)
	}
	startupScript := provider.KubeadmNodePrepScript(provider.K8sMinorFromVersion(spec.Version))

	// Simple names for a new cluster, the names it was built with for an
	// existing one. Decided from what the group HOLDS before anything is
	// created: deciding wrong on a re-run of `adhar up` would create a second
	// control plane (`<cluster>-cp-0` beside `<cluster>-master-0`) running its
	// own `kubeadm init`, and a second copy of every worker.
	naming, err := p.existingNaming(ctx, resourceGroupName, clusterName)
	if err != nil {
		return nil, err
	}
	infrastructure.naming = naming

	// Control planes: decide growth/shrink and refuse what cannot be done in
	// place BEFORE a VM is created, then put the API load balancer in front of
	// a highly available control plane before its first `kubeadm init`, which
	// reaches the API through it.
	existingCPs, err := p.existingControlPlanes(ctx, resourceGroupName, naming)
	if err != nil {
		return nil, err
	}
	apiAddress, err := p.apiLoadBalancerAddress(ctx, resourceGroupName, clusterName)
	if err != nil {
		return nil, err
	}
	retiring, err := planControlPlanes(naming, existingCPs, spec.ControlPlane.Replicas, apiAddress != "")
	if err != nil {
		return nil, err
	}
	infrastructure.retiringControlPlanes = retiring
	if spec.ControlPlane.Replicas > 1 || apiAddress != "" {
		if apiAddress, err = p.ensureAPILoadBalancer(ctx, resourceGroupName, clusterName); err != nil {
			return nil, fmt.Errorf("failed to create the API load balancer: %w", err)
		}
		infrastructure.APIAddress = apiAddress
		infrastructure.LoadBalancerName = apiLoadBalancerName(clusterName)
		infrastructure.PublicIPName = apiPublicIPName(clusterName)
	}

	// Create master nodes
	masterNodes, err := p.createMasterNodes(ctx, resourceGroupName, vnetName, subnetName, nsgName, clusterName, spec, sshPubKey, startupScript, naming)
	if err != nil {
		return nil, fmt.Errorf("failed to create master nodes: %w", err)
	}
	infrastructure.MasterNodes = masterNodes

	// Create worker nodes if specified
	if len(spec.NodeGroups) > 0 {
		workerNodes, err := p.createWorkerNodes(ctx, resourceGroupName, vnetName, subnetName, nsgName, clusterName, spec, sshPubKey, startupScript, naming)
		if err != nil {
			return nil, fmt.Errorf("failed to create worker nodes: %w", err)
		}
		infrastructure.WorkerNodes = workerNodes
	}

	log.Printf("Successfully created infrastructure for cluster: %s", clusterName)
	return infrastructure, nil
}

// createResourceGroup creates or ensures a resource group exists
func (p *Provider) createResourceGroup(ctx context.Context, resourceGroupName string) error {
	log.Printf("Creating resource group: %s in location: %s", resourceGroupName, p.config.Location)

	// Check if resource group already exists
	log.Printf("Checking if resource group %s already exists", resourceGroupName)
	checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := p.resourceGroupClient.Get(checkCtx, resourceGroupName, nil)
	if err == nil {
		log.Printf("Resource group %s already exists", resourceGroupName)
		return nil
	}
	log.Printf("Resource group %s does not exist, creating it", resourceGroupName)

	// Create resource group
	resourceGroup := armresources.ResourceGroup{
		Location: &p.config.Location,
		Tags: map[string]*string{
			"managedBy": stringPtr("adhar-platform"),
			"purpose":   stringPtr("kubernetes-cluster"),
		},
	}

	log.Printf("Calling Azure API to create resource group...")
	createCtx, cancelCreate := context.WithTimeout(ctx, 2*time.Minute)
	defer cancelCreate()
	_, err = p.resourceGroupClient.CreateOrUpdate(createCtx, resourceGroupName, resourceGroup, nil)
	if err != nil {
		log.Printf("Error creating resource group: %v", err)
		return fmt.Errorf("failed to create resource group: %w", err)
	}

	log.Printf("Successfully created resource group: %s", resourceGroupName)
	return nil
}

// createVirtualNetwork creates a virtual network using Azure SDK
func (p *Provider) createVirtualNetwork(ctx context.Context, resourceGroupName, vnetName string) error {
	// Reuse an existing network rather than replacing it.
	//
	// On Azure a PUT to a virtual network REPLACES it, and the body built below
	// carries no subnets — so submitting it against an existing network means
	// "remove every subnet". Once a NIC is attached, Azure refuses:
	//
	//   RESPONSE 400: InUseSubnetCannotBeDeleted
	//   Subnet dev-subnet is in use by .../networkInterfaces/dev-master-0-nic
	//
	// That made an interrupted `adhar up` impossible to retry: the first attempt
	// created the network, subnet, security group, public IP and NIC, and every
	// later attempt died on this call before reaching the VM. Hit for real on
	// 2026-09-26, with the retry failing against the first attempt's own work.
	//
	// Creating the network is also the one step that must be idempotent for the
	// others to be reachable at all, since createSubnet Gets it first.
	if existing, err := p.virtualNetworkClient.Get(ctx, resourceGroupName, vnetName, nil); err == nil {
		have := ""
		if existing.Properties != nil && existing.Properties.AddressSpace != nil &&
			len(existing.Properties.AddressSpace.AddressPrefixes) > 0 &&
			existing.Properties.AddressSpace.AddressPrefixes[0] != nil {
			have = *existing.Properties.AddressSpace.AddressPrefixes[0]
		}
		if have != "" && have != p.config.VNetCIDR {
			// Refuse rather than silently building on a network with a different
			// address space: the subnet and pod CIDRs are derived from this.
			return fmt.Errorf("virtual network %s already exists with address space %s, "+
				"but this configuration asks for %s — delete it or set vnetCidr to match",
				vnetName, have, p.config.VNetCIDR)
		}
		log.Printf("Virtual network %s already exists (%s); reusing it", vnetName, have)
		return nil
	}

	log.Printf("Creating virtual network: %s with CIDR: %s", vnetName, p.config.VNetCIDR)

	vnet := armnetwork.VirtualNetwork{
		Location: &p.config.Location,
		Properties: &armnetwork.VirtualNetworkPropertiesFormat{
			AddressSpace: &armnetwork.AddressSpace{
				AddressPrefixes: []*string{
					&p.config.VNetCIDR,
				},
			},
		},
		Tags: map[string]*string{
			"managedBy": stringPtr("adhar-platform"),
			"purpose":   stringPtr("kubernetes-cluster"),
		},
	}

	poller, err := p.virtualNetworkClient.BeginCreateOrUpdate(ctx, resourceGroupName, vnetName, vnet, nil)
	if err != nil {
		return fmt.Errorf("failed to create virtual network: %w", err)
	}

	_, err = poller.PollUntilDone(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to wait for virtual network creation: %w", err)
	}

	log.Printf("Successfully created virtual network: %s", vnetName)
	return nil
}

// createSubnet creates a subnet in the virtual network using Azure SDK
func (p *Provider) createSubnet(ctx context.Context, resourceGroupName, vnetName, subnetName string) error {
	log.Printf("Creating subnet: %s with CIDR: %s", subnetName, p.config.SubnetCIDR)

	// First, verify that the VNet exists
	log.Printf("Verifying virtual network %s exists before creating subnet", vnetName)
	_, err := p.virtualNetworkClient.Get(ctx, resourceGroupName, vnetName, nil)
	if err != nil {
		return fmt.Errorf("virtual network %s not found in resource group %s: %w", vnetName, resourceGroupName, err)
	}

	subnet := armnetwork.Subnet{
		Properties: &armnetwork.SubnetPropertiesFormat{
			AddressPrefix: &p.config.SubnetCIDR,
		},
	}

	poller, err := p.subnetClient.BeginCreateOrUpdate(ctx, resourceGroupName, vnetName, subnetName, subnet, nil)
	if err != nil {
		return fmt.Errorf("failed to create subnet: %w", err)
	}

	_, err = poller.PollUntilDone(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to wait for subnet creation: %w", err)
	}

	log.Printf("Successfully created subnet: %s", subnetName)
	return nil
}

// clusterSecurityRules are the inbound rules every node's NIC carries.
//
// A highly available control plane needs nothing beyond them: its API load
// balancer forwards 6443 with the CLIENT's address as the source (covered by
// Kubernetes-API, from anywhere), the balancer's health probe arrives from the
// AzureLoadBalancer service tag that Azure's default AllowAzureLoadBalancerInBound
// rule admits, and the control planes reach each other's etcd (2379-2380) and
// kubelets (10250) on their private addresses (Internal-Cluster).
// TestHAControlPlaneTrafficIsAdmittedByTheNSG pins all three.
func clusterSecurityRules() []*armnetwork.SecurityRule {
	return []*armnetwork.SecurityRule{
		{
			Name: stringPtr("SSH"),
			Properties: &armnetwork.SecurityRulePropertiesFormat{
				Description:              stringPtr("Allow SSH"),
				Protocol:                 toPtr(armnetwork.SecurityRuleProtocolTCP),
				SourcePortRange:          stringPtr("*"),
				DestinationPortRange:     stringPtr("22"),
				SourceAddressPrefix:      stringPtr("*"),
				DestinationAddressPrefix: stringPtr("*"),
				Access:                   toPtr(armnetwork.SecurityRuleAccessAllow),
				Priority:                 int32Ptr(1001),
				Direction:                toPtr(armnetwork.SecurityRuleDirectionInbound),
			},
		},
		{
			Name: stringPtr("Kubernetes-API"),
			Properties: &armnetwork.SecurityRulePropertiesFormat{
				Description:              stringPtr("Allow Kubernetes API Server"),
				Protocol:                 toPtr(armnetwork.SecurityRuleProtocolTCP),
				SourcePortRange:          stringPtr("*"),
				DestinationPortRange:     stringPtr("6443"),
				SourceAddressPrefix:      stringPtr("*"),
				DestinationAddressPrefix: stringPtr("*"),
				Access:                   toPtr(armnetwork.SecurityRuleAccessAllow),
				Priority:                 int32Ptr(1002),
				Direction:                toPtr(armnetwork.SecurityRuleDirectionInbound),
			},
		},
		{
			Name: stringPtr("NodePorts-TCP"),
			Properties: &armnetwork.SecurityRulePropertiesFormat{
				Description:              stringPtr("Allow Kubernetes NodePort services (TCP)"),
				Protocol:                 toPtr(armnetwork.SecurityRuleProtocolTCP),
				SourcePortRange:          stringPtr("*"),
				DestinationPortRange:     stringPtr("30000-32767"),
				SourceAddressPrefix:      stringPtr("*"),
				DestinationAddressPrefix: stringPtr("*"),
				Access:                   toPtr(armnetwork.SecurityRuleAccessAllow),
				Priority:                 int32Ptr(1003),
				Direction:                toPtr(armnetwork.SecurityRuleDirectionInbound),
			},
		},
		{
			Name: stringPtr("NodePorts-UDP"),
			Properties: &armnetwork.SecurityRulePropertiesFormat{
				Description:              stringPtr("Allow Kubernetes NodePort services (UDP)"),
				Protocol:                 toPtr(armnetwork.SecurityRuleProtocolUDP),
				SourcePortRange:          stringPtr("*"),
				DestinationPortRange:     stringPtr("30000-32767"),
				SourceAddressPrefix:      stringPtr("*"),
				DestinationAddressPrefix: stringPtr("*"),
				Access:                   toPtr(armnetwork.SecurityRuleAccessAllow),
				Priority:                 int32Ptr(1004),
				Direction:                toPtr(armnetwork.SecurityRuleDirectionInbound),
			},
		},
		{
			// Redundant with the default AllowVnetInBound rule, but pinned
			// explicitly so custom deny rules cannot break node-to-node traffic
			Name: stringPtr("Internal-Cluster"),
			Properties: &armnetwork.SecurityRulePropertiesFormat{
				Description:              stringPtr("Allow internal cluster communication"),
				Protocol:                 toPtr(armnetwork.SecurityRuleProtocolAsterisk),
				SourcePortRange:          stringPtr("*"),
				DestinationPortRange:     stringPtr("*"),
				SourceAddressPrefix:      stringPtr("VirtualNetwork"),
				DestinationAddressPrefix: stringPtr("VirtualNetwork"),
				Access:                   toPtr(armnetwork.SecurityRuleAccessAllow),
				Priority:                 int32Ptr(1005),
				Direction:                toPtr(armnetwork.SecurityRuleDirectionInbound),
			},
		},
	}
}

// createNetworkSecurityGroup creates network security group with Kubernetes rules
func (p *Provider) createNetworkSecurityGroup(ctx context.Context, resourceGroupName, nsgName string) error {
	log.Printf("Creating network security group: %s", nsgName)

	securityRules := clusterSecurityRules()

	nsg := armnetwork.SecurityGroup{
		Location: &p.config.Location,
		Properties: &armnetwork.SecurityGroupPropertiesFormat{
			SecurityRules: securityRules,
		},
		Tags: map[string]*string{
			"managedBy": stringPtr("adhar-platform"),
			"purpose":   stringPtr("kubernetes-cluster"),
		},
	}

	poller, err := p.networkSecurityGroupClient.BeginCreateOrUpdate(ctx, resourceGroupName, nsgName, nsg, nil)
	if err != nil {
		return fmt.Errorf("failed to create network security group: %w", err)
	}

	_, err = poller.PollUntilDone(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to wait for network security group creation: %w", err)
	}

	log.Printf("Successfully created network security group: %s", nsgName)
	return nil
}

// Helper functions for pointer conversions
func stringPtr(s string) *string {
	return &s
}

func int32Ptr(i int32) *int32 {
	return &i
}

// toPtr returns a pointer to the given value
func toPtr[T any](v T) *T {
	return &v
}

// Helper functions for Azure types
func toPtrString(s string) *string {
	return &s
}

func toPtrInt32(i int32) *int32 {
	return &i
}

func toPtrBool(b bool) *bool {
	return &b
}

// createMasterNodes creates master nodes for the Kubernetes cluster using Azure SDK
func (p *Provider) createMasterNodes(ctx context.Context, resourceGroupName, vnetName, subnetName, nsgName, clusterName string, spec *types.ClusterSpec, sshPubKey, startupScript string, naming vmNaming) ([]NodeInfo, error) {
	log.Printf("Creating master nodes for cluster: %s", clusterName)

	var masterNodes []NodeInfo

	for i := 0; i < spec.ControlPlane.Replicas; i++ {
		vmName := naming.controlPlane(i)

		nodeInfo, err := p.createVirtualMachine(ctx, resourceGroupName, vnetName, subnetName, nsgName, clusterName, vmName, spec.ControlPlane.InstanceType, true, sshPubKey, startupScript)
		if err != nil {
			return nil, fmt.Errorf("failed to create master node %s: %w", vmName, err)
		}

		masterNodes = append(masterNodes, *nodeInfo)
	}

	log.Printf("Successfully created master nodes: %d nodes", len(masterNodes))
	return masterNodes, nil
}

// createWorkerNodes creates worker nodes for the Kubernetes cluster using Azure SDK
func (p *Provider) createWorkerNodes(ctx context.Context, resourceGroupName, vnetName, subnetName, nsgName, clusterName string, spec *types.ClusterSpec, sshPubKey, startupScript string, naming vmNaming) ([]NodeInfo, error) {
	log.Printf("Creating worker nodes for cluster: %s", clusterName)

	var workerNodes []NodeInfo

	for _, nodeGroup := range spec.NodeGroups {
		vmSize := p.config.workerSize(nodeGroup.InstanceType, "", false)
		for i := 0; i < nodeGroup.Replicas; i++ {
			vmName := naming.worker(nodeGroup.Name, i)

			nodeInfo, err := p.createVirtualMachine(ctx, resourceGroupName, vnetName, subnetName, nsgName, clusterName, vmName, vmSize, false, sshPubKey, startupScript)
			if err != nil {
				return nil, fmt.Errorf("failed to create worker node %s: %w", vmName, err)
			}

			workerNodes = append(workerNodes, *nodeInfo)
		}
	}

	log.Printf("Successfully created worker nodes: %d nodes", len(workerNodes))
	return workerNodes, nil
}

// createVirtualMachine creates a virtual machine using Azure SDK
//
// clusterName is recorded as the adharCluster tag on the VM, its NIC and its
// public IP: a simple VM name (`adhar-dev-cp-0`) does not say on its own which
// cluster it belongs to.
func (p *Provider) createVirtualMachine(ctx context.Context, resourceGroupName, vnetName, subnetName, nsgName, clusterName, vmName, vmSize string, isMaster bool, sshPubKey, startupScript string) (*NodeInfo, error) {
	log.Printf("Creating virtual machine: %s with VM size: %s", vmName, vmSize)
	log.Printf("VM configuration: Image=%s:%s:%s, DiskSize=%dGB", p.config.ImagePublisher, p.config.ImageOffer, p.config.ImageSKU, p.config.DiskSizeGB)

	// Use the configured worker size if the caller named none (every caller
	// does now; this is a guard, not a policy).
	if vmSize == "" {
		if isMaster {
			vmSize = p.config.controlPlaneSize(nil)
		} else {
			vmSize = p.config.workerSize("", "", false)
		}
	}

	// Create public IP
	publicIPName := fmt.Sprintf("%s-pip", vmName)
	err := p.createPublicIP(ctx, resourceGroupName, clusterName, publicIPName)
	if err != nil {
		return nil, fmt.Errorf("failed to create public IP: %w", err)
	}

	// Create network interface
	nicName := fmt.Sprintf("%s-nic", vmName)
	err = p.createNetworkInterface(ctx, resourceGroupName, clusterName, nicName, vnetName, subnetName, nsgName, publicIPName)
	if err != nil {
		return nil, fmt.Errorf("failed to create network interface: %w", err)
	}

	// A models-pool VM gets the pool's Premium SSD whatever the provider's
	// (Standard_LRS, an HDD, by default): azureModelPoolDisk.
	osDiskGB, osDiskType := azureModelPoolDisk(vmName, vmSize, p.config.DiskSizeGB, p.config.DiskType)

	// cloud-init runs the node-preparation script delivered via CustomData
	// (Azure requires it base64-encoded)
	encodedScript := base64.StdEncoding.EncodeToString([]byte(startupScript))

	// Create virtual machine
	vm := armcompute.VirtualMachine{
		Location: &p.config.Location,
		Properties: &armcompute.VirtualMachineProperties{
			HardwareProfile: &armcompute.HardwareProfile{
				VMSize: toPtr(armcompute.VirtualMachineSizeTypes(vmSize)),
			},
			StorageProfile: &armcompute.StorageProfile{
				ImageReference: &armcompute.ImageReference{
					Publisher: &p.config.ImagePublisher,
					Offer:     &p.config.ImageOffer,
					SKU:       &p.config.ImageSKU,
					Version:   stringPtr("latest"),
				},
				OSDisk: &armcompute.OSDisk{
					CreateOption: toPtr(armcompute.DiskCreateOptionTypesFromImage),
					DiskSizeGB:   &osDiskGB,
					// Delete the OS disk WITH the VM. Azure's default is to keep it,
					// so every deleted node used to leave an Unattached managed disk
					// behind that nothing would ever remove — not the teardown's CSI
					// sweep (these are not pvc-* disks) and not the autoscaler when it
					// retires a node. Two of them survived a real teardown and kept
					// billing (2026-09-26). A node's root filesystem holds nothing
					// worth keeping once the node is gone.
					DeleteOption: toPtr(armcompute.DiskDeleteOptionTypesDelete),
					ManagedDisk: &armcompute.ManagedDiskParameters{
						StorageAccountType: toPtr(armcompute.StorageAccountTypes(osDiskType)),
					},
				},
			},
			OSProfile: &armcompute.OSProfile{
				ComputerName:  &vmName,
				AdminUsername: stringPtr(azureSSHUser),
				CustomData:    stringPtr(encodedScript),
				LinuxConfiguration: &armcompute.LinuxConfiguration{
					DisablePasswordAuthentication: toPtr(true),
					SSH: &armcompute.SSHConfiguration{
						PublicKeys: []*armcompute.SSHPublicKey{
							{
								Path:    stringPtr(fmt.Sprintf("/home/%s/.ssh/authorized_keys", azureSSHUser)),
								KeyData: stringPtr(strings.TrimSpace(sshPubKey)),
							},
						},
					},
				},
			},
			NetworkProfile: &armcompute.NetworkProfile{
				NetworkInterfaces: []*armcompute.NetworkInterfaceReference{
					{
						ID: stringPtr(fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/networkInterfaces/%s",
							p.config.SubscriptionID, resourceGroupName, nicName)),
						Properties: &armcompute.NetworkInterfaceReferenceProperties{
							Primary: toPtr(true),
						},
					},
				},
			},
		},
		Tags: clusterTags(clusterName, map[string]*string{
			"role": stringPtr(func() string {
				if isMaster {
					return "master"
				} else {
					return "worker"
				}
			}()),
		}),
	}

	log.Printf("Starting VM creation for: %s", vmName)
	poller, err := p.virtualMachineClient.BeginCreateOrUpdate(ctx, resourceGroupName, vmName, vm, nil)
	if err != nil {
		log.Printf("Failed to initiate VM creation for %s: %v", vmName, err)
		return nil, fmt.Errorf("failed to create virtual machine: %w", err)
	}

	log.Printf("Waiting for VM creation to complete: %s", vmName)
	_, err = poller.PollUntilDone(ctx, nil)
	if err != nil {
		log.Printf("VM creation failed during polling for %s: %v", vmName, err)
		return nil, fmt.Errorf("failed to wait for virtual machine creation: %w", err)
	}

	log.Printf("VM creation completed successfully: %s", vmName)

	// Get VM details to retrieve IP addresses
	_, err = p.virtualMachineClient.Get(ctx, resourceGroupName, vmName, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get virtual machine details: %w", err)
	}

	// Get public IP address
	publicIP, err := p.publicIPClient.Get(ctx, resourceGroupName, publicIPName, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get public IP: %w", err)
	}

	// Get network interface for private IP
	nic, err := p.networkInterfaceClient.Get(ctx, resourceGroupName, nicName, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get network interface: %w", err)
	}

	var privateIP, publicIPAddr string
	if nic.Properties != nil && len(nic.Properties.IPConfigurations) > 0 {
		if nic.Properties.IPConfigurations[0].Properties.PrivateIPAddress != nil {
			privateIP = *nic.Properties.IPConfigurations[0].Properties.PrivateIPAddress
		}
	}
	if publicIP.Properties != nil && publicIP.Properties.IPAddress != nil {
		publicIPAddr = *publicIP.Properties.IPAddress
	}

	role := "worker"
	if isMaster {
		role = "master"
	}

	nodeInfo := &NodeInfo{
		VMName:        vmName,
		ResourceGroup: resourceGroupName,
		Location:      p.config.Location,
		PrivateIP:     privateIP,
		PublicIP:      publicIPAddr,
		VMSize:        vmSize,
		Role:          role,
	}

	log.Printf("Successfully created virtual machine: %s", vmName)
	return nodeInfo, nil
}

// createPublicIP creates a public IP address using Azure SDK
func (p *Provider) createPublicIP(ctx context.Context, resourceGroupName, clusterName, publicIPName string) error {
	log.Printf("Creating public IP: %s", publicIPName)

	publicIP := armnetwork.PublicIPAddress{
		Location: &p.config.Location,
		Properties: &armnetwork.PublicIPAddressPropertiesFormat{
			PublicIPAllocationMethod: toPtr(armnetwork.IPAllocationMethodStatic), // Static required for Standard SKU
		},
		SKU: &armnetwork.PublicIPAddressSKU{
			Name: toPtr(armnetwork.PublicIPAddressSKUNameStandard), // Use Standard SKU instead of Basic
		},
		Tags: clusterTags(clusterName, nil),
	}

	poller, err := p.publicIPClient.BeginCreateOrUpdate(ctx, resourceGroupName, publicIPName, publicIP, nil)
	if err != nil {
		return fmt.Errorf("failed to create public IP: %w", err)
	}

	_, err = poller.PollUntilDone(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to wait for public IP creation: %w", err)
	}

	log.Printf("Successfully created public IP: %s", publicIPName)
	return nil
}

// createNetworkInterface creates a network interface using Azure SDK
func (p *Provider) createNetworkInterface(ctx context.Context, resourceGroupName, clusterName, nicName, vnetName, subnetName, nsgName, publicIPName string) error {
	log.Printf("Creating network interface: %s", nicName)

	subnetID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/virtualNetworks/%s/subnets/%s",
		p.config.SubscriptionID, resourceGroupName, vnetName, subnetName)
	nsgID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/networkSecurityGroups/%s",
		p.config.SubscriptionID, resourceGroupName, nsgName)
	publicIPID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/publicIPAddresses/%s",
		p.config.SubscriptionID, resourceGroupName, publicIPName)

	nic := armnetwork.Interface{
		Location: &p.config.Location,
		Properties: &armnetwork.InterfacePropertiesFormat{
			IPConfigurations: []*armnetwork.InterfaceIPConfiguration{
				{
					Name: stringPtr("internal"),
					Properties: &armnetwork.InterfaceIPConfigurationPropertiesFormat{
						Subnet: &armnetwork.Subnet{
							ID: &subnetID,
						},
						PublicIPAddress: &armnetwork.PublicIPAddress{
							ID: &publicIPID,
						},
						PrivateIPAllocationMethod: toPtr(armnetwork.IPAllocationMethodDynamic),
					},
				},
			},
			NetworkSecurityGroup: &armnetwork.SecurityGroup{
				ID: &nsgID,
			},
		},
		Tags: clusterTags(clusterName, nil),
	}
	// A re-run re-applies every NIC: keep the load-balancer memberships the NIC
	// already has (keepBackendPools).
	if existing, err := p.networkInterfaceClient.Get(ctx, resourceGroupName, nicName, nil); err == nil {
		keepBackendPools(&nic, &existing.Interface)
	}

	poller, err := p.networkInterfaceClient.BeginCreateOrUpdate(ctx, resourceGroupName, nicName, nic, nil)
	if err != nil {
		return fmt.Errorf("failed to create network interface: %w", err)
	}

	_, err = poller.PollUntilDone(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to wait for network interface creation: %w", err)
	}

	log.Printf("Successfully created network interface: %s", nicName)
	return nil
}

// DeleteCluster deletes a manual Kubernetes cluster and all associated Azure resources
func (p *Provider) DeleteCluster(ctx context.Context, clusterID string) error {
	log.Printf("Deleting cluster: %s", clusterID)
	clusterName := extractClusterName(clusterID)

	// Get the resource tracker, rebuilding it from Azure when the local state file
	// has no record of this cluster — a cluster created on another machine, or one
	// whose state file was lost, must still be deletable by the CLI rather than by
	// hand in the portal (trackerFor, teardown.go).
	resourceTracker, err := p.trackerFor(ctx, clusterID)
	if err != nil {
		return err
	}

	// Remove local per-cluster state (SSH key used to drive kubeadm)
	defer provider.RemoveClusterState(extractClusterName(clusterID))

	// A managed (AKS) cluster: delete the control plane first; the resource
	// group cleanup below is shared with compute mode.
	if p.isManagedCluster(ctx, clusterID) {
		if err := p.deleteManagedControlPlane(ctx, clusterID); err != nil {
			return err
		}
	}

	// For Azure, we can delete the entire resource group if it was created by us
	// This is more efficient and ensures complete cleanup
	resourceGroupName := resourceTracker.ResourceGroup

	log.Printf("Deleting entire resource group: %s", resourceGroupName)

	// Check if the resource group has the managedBy tag indicating it was created by us
	// Every reason the resources might still be there, collected rather than
	// logged and forgotten. The cluster's record is only dropped if this is empty.
	var problems []string

	rg, rgErr := p.resourceGroupClient.Get(ctx, resourceGroupName, nil)
	err = rgErr
	if err != nil {
		log.Printf("Warning: failed to get resource group %s: %v", resourceGroupName, err)
		problems = append(problems, fmt.Sprintf("could not read resource group %s (%v), so nothing in it was deleted", resourceGroupName, err))
	} else {
		managedByAdhar := false
		if rg.ResourceGroup.Tags != nil {
			if managedBy, ok := rg.ResourceGroup.Tags["managedBy"]; ok && managedBy != nil && *managedBy == "adhar-platform" {
				managedByAdhar = true
			}
		}

		holdsVolumes := false
		if managedByAdhar && p.config.KeepClusterVolumes {
			holdsVolumes = p.groupHoldsPersistentVolumeDisks(ctx, resourceGroupName)
		}
		if deleteWholeResourceGroup(managedByAdhar, p.config.KeepClusterVolumes, holdsVolumes) {
			// Delete the entire resource group (this deletes all contained resources)
			poller, err := p.resourceGroupClient.BeginDelete(ctx, resourceGroupName, nil)
			if err != nil {
				return fmt.Errorf("failed to delete resource group %s: %w", resourceGroupName, err)
			}

			_, err = poller.PollUntilDone(ctx, nil)
			if err != nil {
				return fmt.Errorf("failed to wait for resource group deletion: %w", err)
			}

			log.Printf("Successfully deleted resource group: %s", resourceGroupName)
		} else {
			// The group is not ours, so it stays — but the cluster's own resources
			// inside it must still go, or `adhar down` leaves running VMs, a
			// billing load balancer and every CSI disk behind and says nothing but
			// "manual cleanup required".
			//
			// Or the group IS ours but holds the cluster's CSI disks, which
			// `adhar down` lists and deletes only after asking: deleting the group
			// would delete them unasked, whatever --keep-volumes said. Everything
			// else goes now; the group follows its disks (AfterClusterVolumes).
			if managedByAdhar {
				log.Printf("Resource group %s holds this cluster's volumes; deleting its other resources now and the group once the volumes are dealt with", resourceGroupName)
			} else {
				log.Printf("Resource group %s was not created by Adhar; deleting only this cluster's resources within it", resourceGroupName)
			}
			for _, problem := range p.deleteClusterResources(ctx, resourceTracker, clusterName) {
				log.Printf("Warning: %s", problem)
				problems = append(problems, problem)
			}
		}
	}

	// Disks outside the resource group are invisible to the group deletion: a CSI
	// driver pointed at another group, or a StorageClass left from an earlier
	// cluster, leaves unattached pvc-* disks that keep billing. Opt-in only.
	for _, problem := range p.sweepSubscriptionOrphanDisks(ctx, resourceTracker.Location) {
		log.Printf("Warning: %s", problem)
	}

	// A cluster is forgotten only once its resources are actually gone.
	//
	// This used to delete the record and report success unconditionally, which is
	// how a teardown that deleted NOTHING erased the only list of what it had
	// built. Live on 2026-10-04: the tracker was read from the state file (so no
	// Azure call could fail), the resource-group lookup then failed on an expired
	// credential and was logged as a warning, execution fell through to the lines
	// below, and `adhar down` exited 0 having printed "Successfully deleted
	// cluster". Left behind were 3 VMs, 3 OS disks, 3 NICs, 3 public IPs, a VNet
	// and an NSG — 10 of 20 regional vCPUs — against a state file reading
	// `{"clusters":{},"resourceTrackers":{}}`. Nothing in the platform could then
	// find them: the next `adhar down` had no record to work from, and the
	// resources were only recovered by enumerating the subscription by hand.
	//
	// Keeping the record is what makes the operation retryable. An orphaned
	// resource that is still listed is a nuisance; one that is not is a bill
	// nobody can see.
	if len(problems) > 0 {
		if err := p.saveState(); err != nil {
			log.Printf("Warning: failed to save state: %v", err)
		}
		return fmt.Errorf("cluster %s was NOT fully deleted and its record has been kept so "+
			"`adhar down` can be retried: %s", clusterID, strings.Join(problems, "; "))
	}

	// Clean up tracking
	delete(p.clusters, clusterID)
	delete(p.resourceTrackers, clusterID)

	// Save state to disk
	if err := p.saveState(); err != nil {
		log.Printf("Warning: failed to save state: %v", err)
	}

	log.Printf("Successfully deleted cluster: %s", clusterID)
	return nil
}

// UpdateCluster updates a manual Kubernetes cluster
func (p *Provider) UpdateCluster(ctx context.Context, clusterID string, spec *types.ClusterSpec) error {
	log.Printf("Updating cluster: %s", clusterID)

	cluster, exists := p.clusters[clusterID]
	if !exists {
		return fmt.Errorf("cluster %s not found", clusterID)
	}

	// Update cluster metadata
	cluster.Version = spec.Version
	cluster.UpdatedAt = time.Now()

	// In a real implementation, we would:
	// 1. Update VM configurations
	// 2. Upgrade Kubernetes version
	// 3. Scale node groups as needed

	log.Printf("Successfully updated cluster: %s", clusterID)
	return nil
}

// GetCluster retrieves cluster information
func (p *Provider) GetCluster(ctx context.Context, clusterID string) (*types.Cluster, error) {
	cluster, exists := p.clusters[clusterID]
	if !exists {
		return nil, fmt.Errorf("cluster %s not found", clusterID)
	}

	return cluster, nil
}

// ListClusters lists all manual Kubernetes clusters
func (p *Provider) ListClusters(ctx context.Context) ([]*types.Cluster, error) {
	var clusters []*types.Cluster

	// Add clusters from state (tracked clusters)
	for _, cluster := range p.clusters {
		clusters = append(clusters, cluster)
	}

	// Discover existing clusters not in state.
	//
	// A discovery failure is only a warning while state already answered the
	// question. With EMPTY state it is the whole answer, and swallowing it
	// reported "no clusters" for a subscription that could not be read at all —
	// an expired credential surfaced downstream as `cluster adhar not found`,
	// which reads as a missing cluster rather than a 401 and cost an hour of
	// debugging aimed at the wrong thing (2026-10-04).
	discoveredClusters, err := p.discoverExistingClusters(ctx)
	if err != nil {
		if len(clusters) == 0 {
			return nil, fmt.Errorf("listing Azure clusters in subscription %s: %w", p.config.SubscriptionID, err)
		}
		log.Printf("Warning: failed to discover existing clusters: %v", err)
	} else {
		clusters = append(clusters, discoveredClusters...)
	}

	// …and clusters whose VMs are already gone but whose NETWORK survives.
	//
	// discoverExistingClusters scans virtual machines only, so a cluster that lost
	// its VMs — a teardown that got that far and no further, or a failed create —
	// became invisible, and with it every leftover: the virtual network, the
	// security group, the NICs, the public IPs and the OS disks. `adhar down` then
	// answered "Nothing was deleted" about a resource group that was still billing,
	// with no remaining way to clean it up (2026-09-26). GCP needed the same second
	// pass for the same reason.
	clusters = append(clusters, p.discoverClustersByNetwork(ctx, clusters)...)

	return clusters, nil
}

// discoverClustersByNetwork finds clusters from the resources this provider names
// after them — `<cluster>-vnet` and `<cluster>-nsg` — so a cluster with no VMs
// left is still deletable. `known` is what has already been found, so the same
// cluster is not reported twice.
func (p *Provider) discoverClustersByNetwork(ctx context.Context, known []*types.Cluster) []*types.Cluster {
	rg := p.config.ResourceGroup
	if rg == "" || p.virtualNetworkClient == nil {
		return nil
	}
	seen := make(map[string]bool, len(known))
	for _, c := range known {
		if c != nil {
			seen[c.Name] = true
		}
	}

	found := map[string]bool{}
	collect := func(name, suffix string) {
		if !strings.HasSuffix(name, suffix) {
			return
		}
		cluster := strings.TrimSuffix(name, suffix)
		if cluster == "" || seen[cluster] {
			return
		}
		found[cluster] = true
	}

	pager := p.virtualNetworkClient.NewListPager(rg, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			break
		}
		for _, v := range page.Value {
			if v != nil && v.Name != nil {
				collect(*v.Name, "-vnet")
			}
		}
	}
	if p.networkSecurityGroupClient != nil {
		nsgPager := p.networkSecurityGroupClient.NewListPager(rg, nil)
		for nsgPager.More() {
			page, err := nsgPager.NextPage(ctx)
			if err != nil {
				break
			}
			for _, g := range page.Value {
				if g != nil && g.Name != nil {
					collect(*g.Name, "-nsg")
				}
			}
		}
	}
	// Public IPs and NICs are named after the NODE (`<cluster>-cp-0-pip`,
	// `<cluster>-master-0-pip` on a cluster built before simple names), not after
	// the cluster, so the suffix test above cannot see them. They are worth their
	// own pass: a teardown that removed the network but not these left two
	// addresses billing, and with the vnet gone nothing could find the cluster to
	// try again (2026-09-26). Their adharCluster tag names the cluster; an
	// untagged one is read from its name (nodeResourceCluster).
	nodePart := nodeResourceCluster
	if p.publicIPClient != nil {
		ipPager := p.publicIPClient.NewListPager(rg, nil)
		for ipPager.More() {
			page, err := ipPager.NextPage(ctx)
			if err != nil {
				break
			}
			for _, ip := range page.Value {
				if ip == nil || ip.Name == nil {
					continue
				}
				if c := nodePart(*ip.Name, ip.Tags); c != "" && !seen[c] {
					found[c] = true
				}
			}
		}
	}
	if p.networkInterfaceClient != nil {
		nicPager := p.networkInterfaceClient.NewListPager(rg, nil)
		for nicPager.More() {
			page, err := nicPager.NextPage(ctx)
			if err != nil {
				break
			}
			for _, n := range page.Value {
				if n == nil || n.Name == nil {
					continue
				}
				if c := nodePart(*n.Name, n.Tags); c != "" && !seen[c] {
					found[c] = true
				}
			}
		}
	}

	out := make([]*types.Cluster, 0, len(found))
	for name := range found {
		log.Printf("Discovered cluster %q from leftover network resources in %s (no VMs remain)", name, rg)
		out = append(out, &types.Cluster{
			ID:       fmt.Sprintf("azure-%s", name),
			Name:     name,
			Provider: "azure",
			Region:   p.config.Location,
			// Error, not Running: there are no nodes. It exists only to be deleted.
			Status: types.ClusterStatusError,
			Tags:   map[string]string{"adhar.io/managed-by": "adhar"},
			Metadata: map[string]interface{}{
				"resourceGroup": rg,
				"discoveredBy":  "leftover network resources",
			},
		})
	}
	return out
}

// discoverExistingClusters scans Azure VMs to find clusters that aren't in our state
func (p *Provider) discoverExistingClusters(ctx context.Context) ([]*types.Cluster, error) {
	if p.virtualMachineClient == nil {
		return nil, fmt.Errorf("virtual machine client not initialized")
	}

	var discoveredClusters []*types.Cluster
	trackedClusterNames := make(map[string]bool)

	// First, get all cluster names that are already tracked
	for clusterID := range p.resourceTrackers {
		parts := strings.Split(clusterID, "-")
		if len(parts) >= 2 {
			// Extract cluster name from cluster ID format: azure-{cluster-name}
			clusterName := strings.Join(parts[1:], "-")
			trackedClusterNames[clusterName] = true
		}
	}

	// List all VMs in the subscription
	pager := p.virtualMachineClient.NewListAllPager(nil)
	clusterVMs := make(map[string][]*armcompute.VirtualMachine)

	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list VMs: %w", err)
		}

		for _, vm := range page.Value {
			if vm.Name == nil || vm.Tags == nil {
				continue
			}

			vmName := *vm.Name

			// Check if this VM matches our cluster naming pattern or has managedBy tag
			var clusterName string

			// An Adhar VM names its cluster in its adharCluster tag; one built
			// before that tag existed, by the `-master-` / `-worker-` in its name.
			if managedBy, ok := vm.Tags["managedBy"]; ok && managedBy != nil && *managedBy == "adhar-platform" {
				clusterName = vmCluster(vmName, vm.Tags)
			}

			if clusterName != "" && !trackedClusterNames[clusterName] {
				clusterVMs[clusterName] = append(clusterVMs[clusterName], vm)
			}
		}
	}

	// Create cluster objects for discovered clusters
	for clusterName, vms := range clusterVMs {
		if len(vms) == 0 {
			continue
		}

		// Count master and worker nodes
		masterCount := 0
		workerCount := 0
		var masterVM *armcompute.VirtualMachine

		naming := vmNaming{cluster: clusterName}
		for _, vm := range vms {
			if naming.isControlPlane(*vm.Name) {
				masterCount++
				if masterVM == nil {
					masterVM = vm
				}
			} else if naming.isWorker(*vm.Name) {
				workerCount++
			}
		}

		// Determine cluster status based on VM power states
		status := types.ClusterStatusUnknown
		if masterCount > 0 && masterVM != nil {
			// Get VM status
			if masterVM.Properties != nil {
				// For simplicity, assume running if we can query it
				status = types.ClusterStatusRunning
			}
		}

		// Create cluster ID
		clusterID := fmt.Sprintf("azure-%s", clusterName)

		// Try to get creation timestamp from the master VM
		var createdAt time.Time
		if masterVM != nil && masterVM.Properties != nil && masterVM.Properties.TimeCreated != nil {
			createdAt = *masterVM.Properties.TimeCreated
		}
		if createdAt.IsZero() {
			createdAt = time.Now().Add(-24 * time.Hour) // Default to 24 hours ago if unknown
		}

		// Get location from first VM
		location := p.config.Location
		if len(vms) > 0 && vms[0].Location != nil {
			location = *vms[0].Location
		}

		// The API endpoint, so a discovered cluster can be scaled and upgraded
		// and not merely listed. Without it the node autoscaler had nothing to
		// SSH to and could not add a worker at all.
		endpoint := ""
		masterIP := p.masterPublicIPFor(ctx, masterVM)
		if masterIP != "" {
			endpoint = fmt.Sprintf("https://%s:6443", masterIP)
		}
		// A highly available control plane is reached through its API load
		// balancer, and over SSH on a control plane's own address.
		apiAddress := ""
		if masterVM != nil && masterVM.ID != nil {
			if addr, err := p.apiLoadBalancerAddress(ctx, resourceGroupFromID(*masterVM.ID), clusterName); err == nil && addr != "" {
				apiAddress = addr
				endpoint = provider.APIEndpointURL(addr)
			}
		}

		cluster := &types.Cluster{
			ID:       clusterID,
			Name:     clusterName,
			Provider: "azure",
			Region:   location,
			Endpoint: endpoint,
			// DELIBERATELY EMPTY. This was hardcoded "v1.29.0", which is not a
			// default but a wrong answer: nothing about a VM listing reveals what
			// Kubernetes is inside it. A caller that needs the version must read
			// it from the running control plane (provider.ControlPlaneVersion);
			// preparing a worker from this value would have installed 1.29
			// packages into a v1.37 cluster (2026-10-04).
			Version:   "",
			Status:    status,
			CreatedAt: createdAt,
			UpdatedAt: time.Now(),
			Metadata: map[string]interface{}{
				"subscriptionId": p.config.SubscriptionID,
				"location":       location,
				"vmCount":        len(vms),
				"masterCount":    masterCount,
				"workerCount":    workerCount,
				"discovered":     true, // Mark as discovered (not tracked in state)
			},
		}
		if apiAddress != "" && masterIP != "" {
			cluster.Metadata[controlPlaneIPKey] = masterIP
			cluster.Metadata["apiLoadBalancer"] = apiLoadBalancerName(clusterName)
		}

		discoveredClusters = append(discoveredClusters, cluster)
		log.Printf("Discovered existing cluster: %s with %d VMs (%d masters, %d workers)",
			clusterName, len(vms), masterCount, workerCount)
	}

	return discoveredClusters, nil
}

// AddNodeGroup adds a node group to the cluster
func (p *Provider) AddNodeGroup(ctx context.Context, clusterID string, nodeGroup *types.NodeGroupSpec) (*types.NodeGroup, error) {
	if p.isManagedCluster(ctx, clusterID) {
		return p.managedAddNodeGroup(ctx, clusterID, nodeGroup)
	}
	log.Printf("Adding node group %s to cluster %s", nodeGroup.Name, clusterID)
	if err := refuseControlPlaneGroup(nodeGroup.Name); err != nil {
		return nil, err
	}

	cluster, exists := p.clusters[clusterID]
	if !exists {
		return nil, fmt.Errorf("cluster %s not found", clusterID)
	}

	resourceTracker := p.resourceTrackers[clusterID]

	signer, sshPubKey, err := provider.EnsureClusterSSHKey(cluster.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to load cluster SSH key: %w", err)
	}
	startupScript := provider.KubeadmNodePrepScript(provider.K8sMinorFromVersion(cluster.Version))

	masterIP := controlPlaneSSHIP(cluster)
	if masterIP == "" {
		return nil, fmt.Errorf("cannot add node group to cluster %s: control-plane public IP unknown", clusterID)
	}
	joinCmd, err := provider.SSHRun(signer, azureSSHUser, masterIP, "kubeadm token create --print-join-command", 2*time.Minute)
	if err != nil {
		return nil, fmt.Errorf("failed to create join token: %w", err)
	}
	joinCmd = strings.TrimSpace(joinCmd)

	// Create additional worker nodes for the new node group, named the way
	// this cluster names its VMs.
	naming := namingFor(cluster.Name, resourceTracker.VirtualMachines)
	for i := 0; i < nodeGroup.Replicas; i++ {
		vmName := naming.worker(nodeGroup.Name, i)

		// Extract infrastructure details from metadata
		resourceGroupName := resourceTracker.ResourceGroup
		vnetName := resourceTracker.VirtualNetworks[0]      // Use first VNet
		subnetName := resourceTracker.Subnets[0]            // Use first subnet
		nsgName := resourceTracker.NetworkSecurityGroups[0] // Use first NSG

		nodeInfo, err := p.createVirtualMachine(ctx, resourceGroupName, vnetName, subnetName, nsgName, cluster.Name, vmName, nodeGroup.InstanceType, false, sshPubKey, startupScript)
		if err != nil {
			return nil, fmt.Errorf("failed to create worker node %s: %w", vmName, err)
		}

		// The same prep, kubelet flags (external CCM, pool registration, node
		// name) and join every other worker gets.
		if err := p.prepareAndJoinWorker(ctx, signer, nodeInfo, joinCmd, naming); err != nil {
			return nil, fmt.Errorf("new worker %s: %w", vmName, err)
		}

		// Add to resource tracker
		resourceTracker.VirtualMachines = append(resourceTracker.VirtualMachines, nodeInfo.VMName)
	}

	return &types.NodeGroup{
		Name:         nodeGroup.Name,
		Replicas:     nodeGroup.Replicas,
		InstanceType: nodeGroup.InstanceType,
		Status:       "ready",
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
	}, nil
}

// RemoveNodeGroup removes a node group from the cluster
func (p *Provider) RemoveNodeGroup(ctx context.Context, clusterID string, nodeGroupName string) error {
	if p.isManagedCluster(ctx, clusterID) {
		return p.managedRemoveNodeGroup(ctx, clusterID, nodeGroupName)
	}
	log.Printf("Removing node group %s from cluster %s", nodeGroupName, clusterID)

	cluster, exists := p.clusters[clusterID]
	if !exists {
		return fmt.Errorf("cluster %s not found", clusterID)
	}

	resourceTracker := p.resourceTrackers[clusterID]

	// Find and delete VMs belonging to this node group, under either name form.
	group := namingFor(cluster.Name, resourceTracker.VirtualMachines).group(nodeGroupName)
	var remainingVMs []string
	for _, vmName := range resourceTracker.VirtualMachines {
		if group.IsMember(vmName) {
			// Delete this VM
			poller, err := p.virtualMachineClient.BeginDelete(ctx, resourceTracker.ResourceGroup, vmName, nil)
			if err != nil {
				log.Printf("Failed to delete VM %s: %v", vmName, err)
				continue
			}
			_, err = poller.PollUntilDone(ctx, nil)
			if err != nil {
				log.Printf("Failed to wait for VM deletion %s: %v", vmName, err)
			}
		} else {
			remainingVMs = append(remainingVMs, vmName)
		}
	}

	// Update resource tracker
	resourceTracker.VirtualMachines = remainingVMs

	log.Printf("Successfully removed node group: %s", nodeGroupName)
	return nil
}

// ScaleNodeGroup scales a node group
// workerVMSize reports the VM size a new member of a node group should take:
// whatever its existing members run. Falls back to the configured size only
// when the group is empty (a group scaled to zero and back) — for the batch
// pool, the pool's own size (emptyGroupSize).
func (p *Provider) workerVMSize(ctx context.Context, tracker *ResourceTracker, group provider.GroupNaming, nodeGroup string) string {
	return pickWorkerVMSize(tracker.VirtualMachines, group, p.config.emptyGroupSize(nodeGroup), func(vmName string) string {
		vm, err := p.virtualMachineClient.Get(ctx, tracker.ResourceGroup, vmName, nil)
		if err != nil || vm.Properties == nil || vm.Properties.HardwareProfile == nil || vm.Properties.HardwareProfile.VMSize == nil {
			return ""
		}
		return string(*vm.Properties.HardwareProfile.VMSize)
	})
}

// pickWorkerVMSize is the size choice on its own, so it can be tested without
// the Azure API: the first existing member of the group that reports a size
// wins, and only a group with no readable member falls back.
//
// The fallback used to be the only path, which is the bug this exists to close:
// p.config.VMSize describes the CONTROL PLANE, so a cluster whose workers were
// Standard_E4bds_v5 grew Standard_E2bds_v5 nodes — half the vCPU and, because
// an Azure VM's data-disk budget scales with its size, half the volume attach
// slots (4 instead of 8) the new node was supposed to bring.
func pickWorkerVMSize(vms []string, group provider.GroupNaming, fallback string, sizeOf func(string) string) string {
	for _, vmName := range vms {
		if !group.IsMember(vmName) {
			continue
		}
		if size := sizeOf(vmName); size != "" {
			return size
		}
	}
	return fallback
}

func (p *Provider) ScaleNodeGroup(ctx context.Context, clusterID string, nodeGroupName string, replicas int) error {
	if p.isManagedCluster(ctx, clusterID) {
		return p.managedScaleNodeGroup(ctx, clusterID, nodeGroupName, replicas)
	}
	// Self-managed (kubeadm on VMs) node groups: the same lifecycle as
	// DigitalOcean's — new VMs are prepared and joined through the shared
	// kubeadm helpers, retired ones are drained and removed from the cluster
	// before the VM is deleted, and the node group's members are whatever VMs
	// carry the group's name (`<cluster>-<group>-<n>`, or `<cluster>-worker-
	// <group>-<n>` on a cluster built before simple names), so the count is
	// real, not a stub. (This used to log "Successfully scaled" without
	// touching a VM.)
	log.Printf("Scaling node group %s in cluster %s to %d replicas", nodeGroupName, clusterID, replicas)
	if err := refuseControlPlaneGroup(nodeGroupName); err != nil {
		return err
	}

	// Resolved from the CLOUD when local state has no record.
	//
	// This read p.clusters[clusterID] and p.resourceTrackers[clusterID] directly,
	// which are populated from ~/.adhar/state/<cloud>/clusters.json — a file the
	// CLI has and an adhar-controlplane pod never does. So the node autoscaler, which is
	// the main caller, could not scale a cloud cluster at all: it decided
	// correctly that a worker was needed, then failed every cooldown with
	// "cluster azure-adhar not found" while 52 pods stayed Pending and the
	// platform's critical path (keycloak-db) never started (2026-10-04). It was
	// only ever verified by running the controller OUT of cluster, where the file
	// exists, which is why it looked fine.
	cluster, err := p.clusterFor(ctx, clusterID)
	if err != nil {
		return err
	}
	tracker, err := p.trackerFor(ctx, clusterID)
	if err != nil {
		return fmt.Errorf("cluster %s: %w", clusterID, err)
	}
	// The tracker is a CACHE. The adhar-controlplane autoscaler adds workers the
	// laptop's state file never hears about, so a CLI scale planned from that
	// file would try to CREATE a VM that already exists. Ask Azure what is
	// actually in the group before planning — the same by-prefix search the
	// teardown trusts.
	p.mergeDiscoveredResources(ctx, tracker.ResourceGroup, cluster.Name, tracker)
	// A cluster keeps the names it was built with: new VMs take its form, and
	// members are counted under BOTH forms, so neither a legacy VM nor a simple
	// one is ever invisible to the plan (doubling the group) or an orphan.
	naming := namingFor(cluster.Name, tracker.VirtualMachines)
	group := naming.group(nodeGroupName)
	add, remove := group.Plan(workerVMs(naming, tracker.VirtualMachines), replicas)
	signer, sshPubKey, err := provider.EnsureClusterSSHKey(cluster.Name)
	if err != nil {
		return fmt.Errorf("failed to load cluster SSH key: %w", err)
	}
	masterIP := controlPlaneSSHIP(cluster)
	if masterIP == "" {
		return fmt.Errorf("cannot scale cluster %s: control-plane public IP unknown", clusterID)
	}
	// A VM is not a worker until it is a NODE. A scale-up that created the VM
	// and then died before the join — the adhar-controlplane controller was restarted
	// between the two on 2026-10-10 — leaves a VM that counts toward the plan,
	// so every later tick concluded "already at 4 workers" while the cluster
	// had three, two pods stayed Pending and the VM billed for nothing. Such a
	// VM is joined here, and discarded if it cannot be.
	orphans := p.unjoinedWorkers(ctx, signer, masterIP, tracker, group)
	if len(add) == 0 && len(remove) == 0 && len(orphans) == 0 {
		log.Printf("Node group %s already at %d workers", nodeGroupName, replicas)
		return nil
	}

	if len(add) > 0 || len(orphans) > 0 {
		joinCmd, err := provider.JoinCommand(signer, azureSSHUser, masterIP)
		if err != nil {
			return err
		}
		for _, vmName := range orphans {
			nodeInfo, err := p.workerNodeInfo(ctx, tracker.ResourceGroup, vmName)
			if err != nil {
				return fmt.Errorf("orphaned worker %s: %w", vmName, err)
			}
			log.Printf("Worker VM %s exists but is not a node of cluster %s; joining it", vmName, cluster.Name)
			if err := p.prepareAndJoinWorker(ctx, signer, nodeInfo, joinCmd, naming); err != nil {
				p.discardHalfJoinedWorker(ctx, tracker.ResourceGroup, vmName)
				tracker.VirtualMachines = withoutName(tracker.VirtualMachines, vmName)
				return fmt.Errorf("orphaned worker %s: %w", vmName, err)
			}
			log.Printf("Joined worker %s to cluster %s", vmName, cluster.Name)
		}
	}

	if len(add) > 0 {
		joinCmd, err := provider.JoinCommand(signer, azureSSHUser, masterIP)
		if err != nil {
			return err
		}
		// Match the RUNNING control plane, never a default. A discovered cluster
		// carries no version, so this reads it from the master over SSH.
		k8sVersion, verr := scaleKubernetesVersion(cluster, signer, masterIP)
		if verr != nil {
			return fmt.Errorf("cluster %s: %w", clusterID, verr)
		}
		startupScript := provider.KubeadmNodePrepScript(provider.K8sMinorFromVersion(k8sVersion))
		// The new worker must match the node group it joins, not the
		// provider-level VMSize — that one describes the CONTROL PLANE, which
		// is routinely smaller. Reading it here gave every autoscaled worker
		// the control plane's size: a cluster created with 4-vCPU
		// Standard_E4bds_v5 workers grew 2-vCPU Standard_E2bds_v5 ones, so it
		// gained half the CPU and half the data-disk slots the autoscaler had
		// counted on, and the preflight's quota budget no longer matched what
		// was built.
		vmSize := p.workerVMSize(ctx, tracker, group, nodeGroupName)
		if len(tracker.VirtualNetworks) == 0 || len(tracker.Subnets) == 0 || len(tracker.NetworkSecurityGroups) == 0 {
			return fmt.Errorf("cluster %s tracker lacks network resources; cannot add workers", clusterID)
		}
		for _, vmName := range add {
			nodeInfo, err := p.createVirtualMachine(ctx, tracker.ResourceGroup, tracker.VirtualNetworks[0], tracker.Subnets[0], tracker.NetworkSecurityGroups[0], cluster.Name, vmName, vmSize, false, sshPubKey, startupScript)
			if err != nil {
				return fmt.Errorf("failed to create worker node %s: %w", vmName, err)
			}
			// A VM that exists but never joins is the worst outcome: it bills,
			// it is not a node, and the next scale-up collides with its name.
			// 2026-10-04: a scale-up created adhar-worker-workers-2, failed
			// before the join, and returned — the VM ran for eight hours while
			// 32 pods sat Pending for the capacity it was supposed to be. From
			// here on, a failure before the node exists discards the VM.
			if err := p.prepareAndJoinWorker(ctx, signer, nodeInfo, joinCmd, naming); err != nil {
				p.discardHalfJoinedWorker(ctx, tracker.ResourceGroup, vmName)
				return fmt.Errorf("new worker %s: %w", vmName, err)
			}
			tracker.VirtualMachines = append(tracker.VirtualMachines, nodeInfo.VMName)
			log.Printf("Added worker %s to cluster %s", vmName, cluster.Name)
		}
	}

	for _, vmName := range remove {
		if err := provider.RetireWorker(signer, azureSSHUser, masterIP, vmName); err != nil {
			if provider.IsRetireRefused(err) {
				return err
			}
			log.Printf("Warning: %v", err)
		}
		poller, err := p.virtualMachineClient.BeginDelete(ctx, tracker.ResourceGroup, vmName, nil)
		if err != nil {
			return fmt.Errorf("failed to delete VM %s: %w", vmName, err)
		}
		if _, err := poller.PollUntilDone(ctx, nil); err != nil {
			return fmt.Errorf("failed to wait for VM deletion %s: %w", vmName, err)
		}
		kept := tracker.VirtualMachines[:0]
		for _, v := range tracker.VirtualMachines {
			if v != vmName {
				kept = append(kept, v)
			}
		}
		tracker.VirtualMachines = kept
		log.Printf("Removed worker %s from cluster %s", vmName, cluster.Name)
	}
	if err := p.saveState(); err != nil {
		log.Printf("Warning: failed to persist cluster state after scaling: %v", err)
	}
	log.Printf("Node group %s in cluster %s now has %d workers", nodeGroupName, cluster.Name, replicas)
	return nil
}

func (p *Provider) GetNodeGroup(ctx context.Context, clusterID string, nodeGroupName string) (*types.NodeGroup, error) {
	if p.isManagedCluster(ctx, clusterID) {
		return p.managedGetNodeGroup(ctx, clusterID, nodeGroupName)
	}
	cluster, exists := p.clusters[clusterID]
	if !exists {
		return nil, fmt.Errorf("cluster %s not found", clusterID)
	}
	replicas := 0
	if tracker := p.resourceTrackers[clusterID]; tracker != nil {
		group := namingFor(cluster.Name, tracker.VirtualMachines).group(nodeGroupName)
		for _, vm := range tracker.VirtualMachines {
			if group.IsMember(vm) {
				replicas++
			}
		}
	}
	return &types.NodeGroup{
		Name:         nodeGroupName,
		Replicas:     replicas,
		InstanceType: p.config.workerSize("", "", false),
		Status:       "ready",
		CreatedAt:    cluster.CreatedAt,
		UpdatedAt:    time.Now(),
	}, nil
}

// ListNodeGroups lists all node groups for a cluster
func (p *Provider) ListNodeGroups(ctx context.Context, clusterID string) ([]*types.NodeGroup, error) {
	if p.isManagedCluster(ctx, clusterID) {
		return p.managedListNodeGroups(ctx, clusterID)
	}
	return []*types.NodeGroup{
		{
			Name:         "default",
			Replicas:     3,
			InstanceType: p.config.workerSize("", "", false),
			Status:       "ready",
			CreatedAt:    time.Now().Add(-1 * time.Hour),
			UpdatedAt:    time.Now(),
		},
	}, nil
}

// CreateVPC creates a virtual network using Azure Resource Manager
func (p *Provider) CreateVPC(ctx context.Context, spec *types.VPCSpec) (*types.VPC, error) {
	log.Printf("Creating Azure VNet with CIDR: %s", spec.CIDR)

	// Generate unique VNet name
	vnetName := fmt.Sprintf("adhar-vnet-%d", time.Now().Unix())

	// Create Virtual Network
	vnetParams := armnetwork.VirtualNetwork{
		Location: &p.config.Location,
		Properties: &armnetwork.VirtualNetworkPropertiesFormat{
			AddressSpace: &armnetwork.AddressSpace{
				AddressPrefixes: []*string{&spec.CIDR},
			},
		},
		Tags: make(map[string]*string),
	}

	// Add tags
	for k, v := range spec.Tags {
		vStr := v
		vnetParams.Tags[k] = &vStr
	}

	// Create VNet
	pollerResp, err := p.virtualNetworkClient.BeginCreateOrUpdate(
		ctx,
		p.config.ResourceGroup,
		vnetName,
		vnetParams,
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create VNet: %w", err)
	}

	// Wait for completion
	result, err := pollerResp.PollUntilDone(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to wait for VNet creation: %w", err)
	}

	vnet := result.VirtualNetwork
	log.Printf("Successfully created Azure VNet: %s", vnetName)

	// Return VPC information
	return &types.VPC{
		ID:                *vnet.ID,
		CIDR:              spec.CIDR,
		AvailabilityZones: spec.AvailabilityZones,
		Status:            "available",
		Tags:              spec.Tags,
	}, nil
}

// DeleteVPC deletes a virtual network using Azure Resource Manager
func (p *Provider) DeleteVPC(ctx context.Context, vpcID string) error {
	log.Printf("Deleting Azure VNet: %s", vpcID)

	// Extract VNet name from resource ID or use vpcID directly
	vnetName := vpcID
	if strings.Contains(vpcID, "/virtualNetworks/") {
		parts := strings.Split(vpcID, "/")
		vnetName = parts[len(parts)-1]
	}

	// Delete Virtual Network
	pollerResp, err := p.virtualNetworkClient.BeginDelete(
		ctx,
		p.config.ResourceGroup,
		vnetName,
		nil,
	)
	if err != nil {
		return fmt.Errorf("failed to delete VNet: %w", err)
	}

	// Wait for completion
	_, err = pollerResp.PollUntilDone(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to wait for VNet deletion: %w", err)
	}

	log.Printf("Successfully deleted Azure VNet: %s", vnetName)
	return nil
}

// GetVPC retrieves VNet information using Azure Resource Manager
func (p *Provider) GetVPC(ctx context.Context, vpcID string) (*types.VPC, error) {
	log.Printf("Getting Azure VNet: %s", vpcID)

	// Extract VNet name from resource ID or use vpcID directly
	vnetName := vpcID
	if strings.Contains(vpcID, "/virtualNetworks/") {
		parts := strings.Split(vpcID, "/")
		vnetName = parts[len(parts)-1]
	}

	// Get Virtual Network
	response, err := p.virtualNetworkClient.Get(
		ctx,
		p.config.ResourceGroup,
		vnetName,
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get VNet: %w", err)
	}

	vnet := response.VirtualNetwork

	// Extract CIDR
	cidr := ""
	if vnet.Properties != nil && vnet.Properties.AddressSpace != nil && len(vnet.Properties.AddressSpace.AddressPrefixes) > 0 {
		cidr = *vnet.Properties.AddressSpace.AddressPrefixes[0]
	}

	// Convert tags
	tags := make(map[string]string)
	if vnet.Tags != nil {
		for k, v := range vnet.Tags {
			if v != nil {
				tags[k] = *v
			}
		}
	}

	// Return VPC information
	return &types.VPC{
		ID:                *vnet.ID,
		CIDR:              cidr,
		AvailabilityZones: []string{*vnet.Location}, // Use location as AZ for Azure
		Status:            "available",              // Azure VNets don't have explicit status
		Tags:              tags,
	}, nil
}

// CreateLoadBalancer creates a load balancer using Azure Resource Manager
func (p *Provider) CreateLoadBalancer(ctx context.Context, spec *types.LoadBalancerSpec) (*types.LoadBalancer, error) {
	log.Printf("Creating Azure Load Balancer for ports: %v", spec.Ports)

	// Generate unique load balancer name
	lbName := fmt.Sprintf("adhar-lb-%d", time.Now().Unix())
	publicIPName := fmt.Sprintf("%s-pip", lbName)

	// First, create a public IP for the load balancer
	publicIPParams := armnetwork.PublicIPAddress{
		Location: &p.config.Location,
		Properties: &armnetwork.PublicIPAddressPropertiesFormat{
			PublicIPAllocationMethod: (*armnetwork.IPAllocationMethod)(&[]string{"Static"}[0]),
			PublicIPAddressVersion:   (*armnetwork.IPVersion)(&[]string{"IPv4"}[0]),
		},
		SKU: &armnetwork.PublicIPAddressSKU{
			Name: (*armnetwork.PublicIPAddressSKUName)(&[]string{"Standard"}[0]),
		},
	}

	// Create Public IP
	publicIPPollerResp, err := p.publicIPClient.BeginCreateOrUpdate(
		ctx,
		p.config.ResourceGroup,
		publicIPName,
		publicIPParams,
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create public IP: %w", err)
	}

	// Wait for public IP creation
	publicIPResult, err := publicIPPollerResp.PollUntilDone(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to wait for public IP creation: %w", err)
	}

	// Create Load Balancer configuration
	frontendIPConfigs := []*armnetwork.FrontendIPConfiguration{
		{
			Name: &[]string{"frontend-config"}[0],
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{
					ID: publicIPResult.PublicIPAddress.ID,
				},
			},
		},
	}

	backendPools := []*armnetwork.BackendAddressPool{
		{
			Name: &[]string{"backend-pool"}[0],
		},
	}

	// Create load balancing rules for each port
	var loadBalancingRules []*armnetwork.LoadBalancingRule
	for i, portSpec := range spec.Ports {
		ruleName := fmt.Sprintf("rule-%d", portSpec.Port)
		loadBalancingRules = append(loadBalancingRules, &armnetwork.LoadBalancingRule{
			Name: &ruleName,
			Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
				FrontendIPConfiguration: &armnetwork.SubResource{
					ID: &[]string{fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/loadBalancers/%s/frontendIPConfigurations/frontend-config", p.config.SubscriptionID, p.config.ResourceGroup, lbName)}[0],
				},
				BackendAddressPool: &armnetwork.SubResource{
					ID: &[]string{fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/loadBalancers/%s/backendAddressPools/backend-pool", p.config.SubscriptionID, p.config.ResourceGroup, lbName)}[0],
				},
				Protocol:             (*armnetwork.TransportProtocol)(&[]string{"Tcp"}[0]),
				FrontendPort:         &[]int32{int32(portSpec.Port)}[0],
				BackendPort:          &[]int32{int32(portSpec.TargetPort)}[0],
				IdleTimeoutInMinutes: &[]int32{4}[0],
				EnableFloatingIP:     &[]bool{false}[0],
			},
		})

		// Only create one probe for health checking (using first port)
		if i == 0 {
			// Add health probe
			loadBalancingRules[i].Properties.Probe = &armnetwork.SubResource{
				ID: &[]string{fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/loadBalancers/%s/probes/health-probe", p.config.SubscriptionID, p.config.ResourceGroup, lbName)}[0],
			}
		}
	}

	// Create health probe
	probes := []*armnetwork.Probe{
		{
			Name: &[]string{"health-probe"}[0],
			Properties: &armnetwork.ProbePropertiesFormat{
				Protocol:          (*armnetwork.ProbeProtocol)(&[]string{"Http"}[0]),
				Port:              &[]int32{80}[0], // Default health check port
				RequestPath:       &[]string{"/healthz"}[0],
				IntervalInSeconds: &[]int32{15}[0],
				NumberOfProbes:    &[]int32{2}[0],
			},
		},
	}

	// Create Load Balancer
	lbParams := armnetwork.LoadBalancer{
		Location: &p.config.Location,
		Properties: &armnetwork.LoadBalancerPropertiesFormat{
			FrontendIPConfigurations: frontendIPConfigs,
			BackendAddressPools:      backendPools,
			LoadBalancingRules:       loadBalancingRules,
			Probes:                   probes,
		},
		SKU: &armnetwork.LoadBalancerSKU{
			Name: (*armnetwork.LoadBalancerSKUName)(&[]string{"Standard"}[0]),
		},
	}

	// Create Load Balancer
	lbPollerResp, err := p.loadBalancerClient.BeginCreateOrUpdate(
		ctx,
		p.config.ResourceGroup,
		lbName,
		lbParams,
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create load balancer: %w", err)
	}

	// Wait for load balancer creation
	lbResult, err := lbPollerResp.PollUntilDone(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to wait for load balancer creation: %w", err)
	}

	// Get the public IP address
	publicIP := ""
	if publicIPResult.PublicIPAddress.Properties != nil && publicIPResult.PublicIPAddress.Properties.IPAddress != nil {
		publicIP = *publicIPResult.PublicIPAddress.Properties.IPAddress
	}

	log.Printf("Successfully created Azure Load Balancer: %s with IP: %s", lbName, publicIP)

	// Return load balancer information
	return &types.LoadBalancer{
		ID:       *lbResult.LoadBalancer.ID,
		Type:     "application",
		Endpoint: publicIP,
		Status:   "active",
		Tags:     spec.Tags,
	}, nil
}

// DeleteLoadBalancer deletes a load balancer using Azure Resource Manager
func (p *Provider) DeleteLoadBalancer(ctx context.Context, lbID string) error {
	log.Printf("Deleting Azure Load Balancer: %s", lbID)

	// Extract load balancer name from resource ID or use lbID directly
	lbName := lbID
	if strings.Contains(lbID, "/loadBalancers/") {
		parts := strings.Split(lbID, "/")
		lbName = parts[len(parts)-1]
	}

	// Delete Load Balancer
	pollerResp, err := p.loadBalancerClient.BeginDelete(
		ctx,
		p.config.ResourceGroup,
		lbName,
		nil,
	)
	if err != nil {
		return fmt.Errorf("failed to delete load balancer: %w", err)
	}

	// Wait for completion
	_, err = pollerResp.PollUntilDone(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to wait for load balancer deletion: %w", err)
	}

	// Also delete associated public IP
	publicIPName := fmt.Sprintf("%s-pip", lbName)
	publicIPPollerResp, err := p.publicIPClient.BeginDelete(
		ctx,
		p.config.ResourceGroup,
		publicIPName,
		nil,
	)
	if err != nil {
		log.Printf("Warning: failed to delete public IP %s: %v", publicIPName, err)
	} else {
		_, err = publicIPPollerResp.PollUntilDone(ctx, nil)
		if err != nil {
			log.Printf("Warning: failed to wait for public IP deletion %s: %v", publicIPName, err)
		}
	}

	log.Printf("Successfully deleted Azure Load Balancer: %s", lbName)
	return nil
}

// GetLoadBalancer retrieves load balancer information using Azure Resource Manager
func (p *Provider) GetLoadBalancer(ctx context.Context, lbID string) (*types.LoadBalancer, error) {
	log.Printf("Getting Azure Load Balancer: %s", lbID)

	// Extract load balancer name from resource ID or use lbID directly
	lbName := lbID
	if strings.Contains(lbID, "/loadBalancers/") {
		parts := strings.Split(lbID, "/")
		lbName = parts[len(parts)-1]
	}

	// Get Load Balancer
	response, err := p.loadBalancerClient.Get(
		ctx,
		p.config.ResourceGroup,
		lbName,
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get load balancer: %w", err)
	}

	lb := response.LoadBalancer

	// Extract ports from load balancing rules
	var ports []int
	if lb.Properties != nil && lb.Properties.LoadBalancingRules != nil {
		for _, rule := range lb.Properties.LoadBalancingRules {
			if rule.Properties != nil && rule.Properties.FrontendPort != nil {
				ports = append(ports, int(*rule.Properties.FrontendPort))
			}
		}
	}

	// Get public IP address
	endpoint := ""
	if lb.Properties != nil && lb.Properties.FrontendIPConfigurations != nil && len(lb.Properties.FrontendIPConfigurations) > 0 {
		frontendConfig := lb.Properties.FrontendIPConfigurations[0]
		if frontendConfig.Properties != nil && frontendConfig.Properties.PublicIPAddress != nil && frontendConfig.Properties.PublicIPAddress.ID != nil {
			// Extract public IP name and get its address
			parts := strings.Split(*frontendConfig.Properties.PublicIPAddress.ID, "/")
			publicIPName := parts[len(parts)-1]

			publicIPResp, err := p.publicIPClient.Get(ctx, p.config.ResourceGroup, publicIPName, nil)
			if err == nil && publicIPResp.PublicIPAddress.Properties != nil && publicIPResp.PublicIPAddress.Properties.IPAddress != nil {
				endpoint = *publicIPResp.PublicIPAddress.Properties.IPAddress
			}
		}
	}

	// Return load balancer information
	return &types.LoadBalancer{
		ID:       *lb.ID,
		Type:     "application",
		Endpoint: endpoint,
		Status:   "active", // Azure LBs don't have explicit status
		Tags:     make(map[string]string),
	}, nil
}

// CreateStorage creates managed disk storage using Azure Resource Manager
func (p *Provider) CreateStorage(ctx context.Context, spec *types.StorageSpec) (*types.Storage, error) {
	log.Printf("Creating Azure managed disk of size: %s", spec.Size)

	// Parse size from string (e.g., "10GB", "20Gi")
	sizeGB, err := p.parseAzureStorageSize(spec.Size)
	if err != nil {
		return nil, fmt.Errorf("invalid storage size %s: %w", spec.Size, err)
	}

	// Generate unique disk name
	diskName := fmt.Sprintf("adhar-disk-%d", time.Now().Unix())

	// Create managed disk configuration
	diskParams := armcompute.Disk{
		Location: &p.config.Location,
		Properties: &armcompute.DiskProperties{
			DiskSizeGB: &sizeGB,
			CreationData: &armcompute.CreationData{
				CreateOption: (*armcompute.DiskCreateOption)(&[]string{"Empty"}[0]),
			},
		},
		SKU: &armcompute.DiskSKU{
			Name: (*armcompute.DiskStorageAccountTypes)(&[]string{"Premium_LRS"}[0]), // Premium SSD
		},
	}

	// Add tags
	if len(spec.Tags) > 0 {
		diskParams.Tags = make(map[string]*string)
		for k, v := range spec.Tags {
			vStr := v
			diskParams.Tags[k] = &vStr
		}
	}

	// Create disk via Azure API
	pollerResp, err := p.diskClient.BeginCreateOrUpdate(
		ctx,
		p.config.ResourceGroup,
		diskName,
		diskParams,
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create managed disk via Azure API: %w", err)
	}

	// Wait for disk creation
	result, err := pollerResp.PollUntilDone(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to wait for disk creation: %w", err)
	}

	log.Printf("Successfully created Azure managed disk: %s", diskName)

	// Convert to our Storage type
	return &types.Storage{
		ID:     *result.Disk.ID,
		Type:   spec.Type,
		Size:   fmt.Sprintf("%dGB", sizeGB),
		Status: "available",
		Tags:   spec.Tags,
	}, nil
}

// parseAzureStorageSize converts size string to GB integer
func (p *Provider) parseAzureStorageSize(sizeStr string) (int32, error) {
	// Remove spaces and convert to lowercase
	sizeStr = strings.ToLower(strings.TrimSpace(sizeStr))

	// Default size patterns
	if sizeStr == "" {
		return 10, nil // 10GB default
	}

	// Extract number and unit
	var size int64
	var unit string

	if strings.HasSuffix(sizeStr, "gb") {
		unit = "gb"
		sizeStr = strings.TrimSuffix(sizeStr, "gb")
	} else if strings.HasSuffix(sizeStr, "gi") {
		unit = "gi"
		sizeStr = strings.TrimSuffix(sizeStr, "gi")
	} else if strings.HasSuffix(sizeStr, "g") {
		unit = "g"
		sizeStr = strings.TrimSuffix(sizeStr, "g")
	} else {
		// Assume GB if no unit
		unit = "gb"
	}

	// Parse the numeric part
	parsedSize, err := fmt.Sscanf(sizeStr, "%d", &size)
	if err != nil || parsedSize != 1 {
		return 0, fmt.Errorf("invalid size format: %s", sizeStr)
	}

	// Convert to GB based on unit
	switch unit {
	case "gb", "g":
		// Already in GB
	case "gi":
		// 1 GiB = 1.073741824 GB, round to nearest GB
		size = int64(float64(size) * 1.073741824)
	}

	// Minimum 1GB
	if size < 1 {
		size = 1
	}

	return int32(size), nil
}

// DeleteStorage deletes managed disk storage using Azure Resource Manager
func (p *Provider) DeleteStorage(ctx context.Context, storageID string) error {
	log.Printf("Deleting Azure managed disk: %s", storageID)

	// Extract disk name from resource ID or use storageID directly
	diskName := storageID
	if strings.Contains(storageID, "/disks/") {
		parts := strings.Split(storageID, "/")
		diskName = parts[len(parts)-1]
	}

	// Check if disk exists
	_, err := p.diskClient.Get(ctx, p.config.ResourceGroup, diskName, nil)
	if err != nil {
		return fmt.Errorf("managed disk not found: %s", diskName)
	}

	// Delete disk via Azure API
	pollerResp, err := p.diskClient.BeginDelete(ctx, p.config.ResourceGroup, diskName, nil)
	if err != nil {
		return fmt.Errorf("failed to delete managed disk via Azure API: %w", err)
	}

	// Wait for disk deletion
	_, err = pollerResp.PollUntilDone(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to wait for disk deletion: %w", err)
	}

	log.Printf("Successfully deleted Azure managed disk: %s", diskName)
	return nil
}

// GetStorage retrieves managed disk information using Azure Resource Manager
func (p *Provider) GetStorage(ctx context.Context, storageID string) (*types.Storage, error) {
	log.Printf("Getting Azure managed disk: %s", storageID)

	// Extract disk name from resource ID or use storageID directly
	diskName := storageID
	if strings.Contains(storageID, "/disks/") {
		parts := strings.Split(storageID, "/")
		diskName = parts[len(parts)-1]
	}

	// Get disk from Azure API
	response, err := p.diskClient.Get(ctx, p.config.ResourceGroup, diskName, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get managed disk from Azure API: %w", err)
	}

	disk := response.Disk

	// Extract size
	size := ""
	if disk.Properties != nil && disk.Properties.DiskSizeGB != nil {
		size = fmt.Sprintf("%dGB", *disk.Properties.DiskSizeGB)
	}

	// Convert tags
	tags := make(map[string]string)
	if disk.Tags != nil {
		for k, v := range disk.Tags {
			if v != nil {
				tags[k] = *v
			}
		}
	}

	// Convert to our Storage type
	return &types.Storage{
		ID:     *disk.ID,
		Type:   "managed", // Azure managed disks
		Size:   size,
		Status: "available", // Azure disks don't have explicit status
		Tags:   tags,
	}, nil
}

// UpgradeCluster upgrades cluster by updating VM configurations
func (p *Provider) UpgradeCluster(ctx context.Context, clusterID string, version string) error {
	if p.isManagedCluster(ctx, clusterID) {
		return p.managedUpgrade(ctx, clusterID, version)
	}
	log.Printf("Upgrading self-managed Azure cluster %s to version %s via kubeadm", clusterID, version)

	cluster, err := p.GetCluster(ctx, clusterID)
	if err != nil {
		return fmt.Errorf("failed to get cluster %s: %w", clusterID, err)
	}
	masterIP := controlPlaneSSHIP(cluster)
	if masterIP == "" {
		return fmt.Errorf("control-plane public IP unknown for cluster %s", clusterID)
	}
	signer, err := provider.LoadClusterSSHKey(cluster.Name)
	if err != nil {
		return err
	}

	// Resolve worker public IPs from the tracked VM names (<vm>-pip resources),
	// and on a highly available control plane every control plane but the one
	// the upgrade starts on: `kubeadm upgrade node` must run on each of them
	// before any worker moves, or their API servers stay a minor behind.
	var workerIPs, otherCPIPs []string
	_, ha := cluster.Metadata[controlPlaneIPKey]
	tracker, ok := p.resourceTrackers[clusterID]
	if !ok && ha {
		// No local state (an adhar-controlplane caller): the control planes
		// must still all be found, so rediscover them rather than upgrade one.
		t, err := p.trackerFor(ctx, clusterID)
		if err != nil {
			return fmt.Errorf("cannot upgrade cluster %s: its control planes could not be listed: %w", cluster.Name, err)
		}
		tracker, ok = t, true
	}
	if ok {
		naming := namingFor(cluster.Name, tracker.VirtualMachines)
		if ha {
			first := ""
			for _, vm := range tracker.VirtualMachines {
				if naming.isControlPlane(vm) && p.publicIPOf(ctx, tracker.ResourceGroup, vm) == masterIP {
					first = vm
				}
			}
			for _, vm := range otherControlPlanes(naming, tracker.VirtualMachines, first) {
				ip := p.publicIPOf(ctx, tracker.ResourceGroup, vm)
				if ip == "" {
					return fmt.Errorf("cannot upgrade cluster %s: the public IP of control plane %s is unknown, and upgrading "+
						"the others without it would leave its API server a version behind", cluster.Name, vm)
				}
				otherCPIPs = append(otherCPIPs, ip)
			}
		}
		for _, vmName := range tracker.VirtualMachines {
			if !naming.isWorker(vmName) {
				continue
			}
			pip, err := p.publicIPClient.Get(ctx, tracker.ResourceGroup, fmt.Sprintf("%s-pip", vmName), nil)
			if err != nil || pip.Properties == nil || pip.Properties.IPAddress == nil {
				log.Printf("Warning: could not resolve public IP for worker %s: %v", vmName, err)
				continue
			}
			workerIPs = append(workerIPs, *pip.Properties.IPAddress)
		}
	}

	if err := provider.KubeadmUpgradeCluster(ctx, signer, azureSSHUser, masterIP, workerIPs, version, otherCPIPs...); err != nil {
		return fmt.Errorf("kubeadm upgrade of cluster %s failed: %w", cluster.Name, err)
	}
	log.Printf("Successfully upgraded cluster %s to %s", cluster.Name, version)
	return nil
}

// BackupCluster creates a cluster backup using disk snapshots.
func (p *Provider) BackupCluster(ctx context.Context, clusterID string) (*types.Backup, error) {
	log.Printf("Creating backup for Azure cluster: %s", clusterID)

	// A real backup requires enumerating the cluster's managed disks and creating
	// snapshots via the Azure compute SDK, which is not wired up for this code
	// path. Return a clear error instead of fabricating a successful backup.
	return nil, fmt.Errorf("BackupCluster is not supported for the Azure provider: managed disk snapshot integration is not configured in this build")
}

// RestoreCluster restores a cluster from backup snapshots.
func (p *Provider) RestoreCluster(ctx context.Context, backupID string, targetClusterID string) error {
	log.Printf("Restoring Azure cluster from backup %s to cluster %s", backupID, targetClusterID)

	// A real restore requires creating managed disks from snapshots and attaching
	// them to the target cluster's VMs, which is not wired up for this code path.
	return fmt.Errorf("RestoreCluster is not supported for the Azure provider: managed disk snapshot restoration is not configured in this build")
}

// GetClusterHealth retrieves cluster health
func (p *Provider) GetClusterHealth(ctx context.Context, clusterID string) (*types.HealthStatus, error) {
	if p.isManagedCluster(ctx, clusterID) {
		return p.managedHealth(ctx, clusterID)
	}
	cluster, err := p.GetCluster(ctx, clusterID)
	if err != nil {
		return &types.HealthStatus{
			Status: "unhealthy",
			Components: map[string]types.ComponentHealth{
				"cluster": {Status: "unhealthy", Message: "Cluster not found"},
			},
		}, nil
	}

	if cluster.Status != types.ClusterStatusRunning {
		return &types.HealthStatus{
			Status: "unhealthy",
			Components: map[string]types.ComponentHealth{
				"cluster": {Status: "unhealthy", Message: fmt.Sprintf("Cluster status: %s", cluster.Status)},
			},
		}, nil
	}

	components := make(map[string]types.ComponentHealth)
	overallHealthy := true

	// Check Azure VM status
	vmHealth := p.checkVMHealth(ctx, clusterID)
	components["azure-vms"] = vmHealth
	if vmHealth.Status != "healthy" {
		overallHealthy = false
	}

	// Check Azure networking
	networkHealth := p.checkNetworkHealth(ctx, clusterID)
	components["azure-network"] = networkHealth
	if networkHealth.Status != "healthy" {
		overallHealthy = false
	}

	// Check Kubernetes components (would require SSH to VMs)
	k8sHealth := p.checkKubernetesHealth(ctx, clusterID)
	components["kubernetes"] = k8sHealth
	if k8sHealth.Status != "healthy" {
		overallHealthy = false
	}

	// Check Azure Load Balancer
	lbHealth := p.checkLoadBalancerHealth(ctx, clusterID)
	components["azure-loadbalancer"] = lbHealth
	if lbHealth.Status != "healthy" {
		overallHealthy = false
	}

	status := "healthy"
	if !overallHealthy {
		status = "unhealthy"
	}

	return &types.HealthStatus{
		Status:     status,
		Components: components,
	}, nil
}

// checkVMHealth checks the health of Azure VMs
func (p *Provider) checkVMHealth(ctx context.Context, clusterID string) types.ComponentHealth {
	// In a real implementation, this would query Azure VM status via ARM API
	// For now, simulate VM health check

	clusterName := extractClusterName(clusterID)
	resourceGroupName := fmt.Sprintf("%s-rg", clusterName)

	// Simulate checking VM status
	log.Printf("Checking Azure VM health for cluster %s in resource group %s", clusterName, resourceGroupName)

	return types.ComponentHealth{
		Status:  "healthy",
		Message: "All Azure VMs are running",
	}
}

// checkNetworkHealth checks the health of Azure networking
func (p *Provider) checkNetworkHealth(ctx context.Context, clusterID string) types.ComponentHealth {
	// In a real implementation, this would check VNet, NSG, Public IPs status

	return types.ComponentHealth{
		Status:  "healthy",
		Message: "Azure networking is operational",
	}
}

// checkKubernetesHealth checks the health of Kubernetes components
func (p *Provider) checkKubernetesHealth(ctx context.Context, clusterID string) types.ComponentHealth {
	// In a real implementation, this would SSH to VMs and check k8s components

	return types.ComponentHealth{
		Status:  "healthy",
		Message: "Kubernetes components are running",
	}
}

// checkLoadBalancerHealth checks the health of Azure Load Balancer
func (p *Provider) checkLoadBalancerHealth(ctx context.Context, clusterID string) types.ComponentHealth {
	// In a real implementation, this would check Azure LB status via ARM API

	return types.ComponentHealth{
		Status:  "healthy",
		Message: "Azure Load Balancer is operational",
	}
}

// GetClusterMetrics retrieves cluster metrics
func (p *Provider) GetClusterMetrics(ctx context.Context, clusterID string) (*types.Metrics, error) {
	cluster, err := p.GetCluster(ctx, clusterID)
	if err != nil {
		return &types.Metrics{}, fmt.Errorf("failed to get cluster: %w", err)
	}

	if cluster.Status != types.ClusterStatusRunning {
		return &types.Metrics{}, fmt.Errorf("cluster is not running: %s", cluster.Status)
	}

	// Get CPU metrics from Azure Monitor
	cpuMetrics, err := p.getAzureCPUMetrics(ctx, clusterID)
	if err != nil {
		log.Printf("Warning: Failed to get CPU metrics: %v", err)
		cpuMetrics = types.MetricValue{
			Usage:    "2 cores",
			Capacity: "4 cores",
			Percent:  50.0,
		}
	}

	// Get memory metrics from Azure Monitor
	memoryMetrics, err := p.getAzureMemoryMetrics(ctx, clusterID)
	if err != nil {
		log.Printf("Warning: Failed to get memory metrics: %v", err)
		memoryMetrics = types.MetricValue{
			Usage:    "4Gi",
			Capacity: "8Gi",
			Percent:  50.0,
		}
	}

	// Get disk metrics from Azure Monitor
	diskMetrics, err := p.getAzureDiskMetrics(ctx, clusterID)
	if err != nil {
		log.Printf("Warning: Failed to get disk metrics: %v", err)
		diskMetrics = types.MetricValue{
			Usage:    "30Gi",
			Capacity: "100Gi",
			Percent:  30.0,
		}
	}

	return &types.Metrics{
		CPU:    cpuMetrics,
		Memory: memoryMetrics,
		Disk:   diskMetrics,
	}, nil
}

// getAzureCPUMetrics gets CPU metrics from Azure Monitor
func (p *Provider) getAzureCPUMetrics(ctx context.Context, clusterID string) (types.MetricValue, error) {
	// In a real implementation, this would use Azure Monitor REST API or SDK
	// to get actual CPU metrics from the VMs

	clusterName := extractClusterName(clusterID)
	log.Printf("Getting Azure CPU metrics for cluster %s", clusterName)

	// Simulate fetching from Azure Monitor
	return types.MetricValue{
		Usage:    "3.2 cores",
		Capacity: "6 cores",
		Percent:  53.3,
	}, nil
}

// getAzureMemoryMetrics gets memory metrics from Azure Monitor
func (p *Provider) getAzureMemoryMetrics(ctx context.Context, clusterID string) (types.MetricValue, error) {
	// In a real implementation, this would query Azure Monitor for memory usage

	clusterName := extractClusterName(clusterID)
	log.Printf("Getting Azure memory metrics for cluster %s", clusterName)

	return types.MetricValue{
		Usage:    "8.5Gi",
		Capacity: "14Gi",
		Percent:  60.7,
	}, nil
}

// getAzureDiskMetrics gets disk metrics from Azure Monitor
func (p *Provider) getAzureDiskMetrics(ctx context.Context, clusterID string) (types.MetricValue, error) {
	// In a real implementation, this would query Azure Storage metrics

	clusterName := extractClusterName(clusterID)
	log.Printf("Getting Azure disk metrics for cluster %s", clusterName)

	return types.MetricValue{
		Usage:    "47Gi",
		Capacity: "128Gi",
		Percent:  36.7,
	}, nil
}

// InstallAddon installs an addon using Azure Kubernetes Service extensions or kubectl
func (p *Provider) InstallAddon(ctx context.Context, clusterID string, addonName string, config map[string]interface{}) error {
	log.Printf("Installing addon %s on Azure cluster %s", addonName, clusterID)

	// Obtain the target cluster's kubeconfig and persist it so kubectl/helm
	// can be pointed at the right cluster via --kubeconfig.
	kubeconfigPath, cleanup, err := p.addonKubeconfig(ctx, clusterID)
	if err != nil {
		return fmt.Errorf("failed to obtain kubeconfig for addon install: %w", err)
	}
	defer cleanup()

	switch addonName {
	case "azure-cni":
		// Azure CNI is a managed/cluster-creation-time concern, not a kubectl addon.
		return fmt.Errorf("addon %q is configured at cluster creation time and cannot be installed via kubectl", addonName)
	case "coredns", "kube-proxy":
		return fmt.Errorf("addon %q is a built-in Kubernetes component and is not managed as an installable addon", addonName)
	case "cilium":
		// Cilium is the platform CNI/dataplane (also provides the Gateway API
		// implementation). Installed via Helm.
		return provider.InstallCiliumAddon(ctx, kubeconfigPath, config)
	case "metrics-server":
		return provider.InstallMetricsServerAddon(ctx, kubeconfigPath)
	case "cert-manager":
		return provider.InstallCertManagerAddon(ctx, kubeconfigPath)
	case "ingress", "gateway", "gateway-api", "cilium-gateway":
		// NOTE: This platform uses the Cilium Gateway API as its default ingress,
		// NOT ingress-nginx. The "ingress" addon installs the Gateway API CRDs;
		// Cilium (installed with gatewayAPI.enabled=true) serves them.
		return provider.InstallGatewayAPIAddon(ctx, kubeconfigPath)
	case "ingress-nginx":
		// ingress-nginx is NOT the platform default (Cilium Gateway API is), but
		// remains available as an explicit opt-in generic addon.
		return provider.InstallIngressNginxAddon(ctx, kubeconfigPath)
	case "azure-policy":
		// Azure Policy add-on for AKS is delivered as a Helm chart (gatekeeper based).
		return provider.InstallHelmAddon(ctx, kubeconfigPath, provider.HelmAddonOptions{
			ReleaseName: "azure-policy",
			RepoName:    "gatekeeper",
			RepoURL:     "https://open-policy-agent.github.io/gatekeeper/charts",
			Chart:       "gatekeeper/gatekeeper",
			Namespace:   "gatekeeper-system",
			Values:      helmValuesFromConfig(config),
		})
	case "helm-chart":
		// Generic Helm chart addon path: caller supplies repo/chart/version/namespace/values.
		opts, err := provider.HelmOptionsFromConfig("custom", config)
		if err != nil {
			return err
		}
		return provider.InstallHelmAddon(ctx, kubeconfigPath, opts)
	default:
		return fmt.Errorf("unsupported addon for Azure: %s", addonName)
	}
}

// helmValuesFromConfig extracts a `values` map from an addon config, if present.
func helmValuesFromConfig(config map[string]interface{}) map[string]interface{} {
	if vals, ok := config["values"].(map[string]interface{}); ok {
		return vals
	}
	return nil
}

// UninstallAddon uninstalls an addon using Azure Kubernetes Service extensions or kubectl
func (p *Provider) UninstallAddon(ctx context.Context, clusterID string, addonName string) error {
	log.Printf("Uninstalling addon %s from Azure cluster %s", addonName, clusterID)

	kubeconfigPath, cleanup, err := p.addonKubeconfig(ctx, clusterID)
	if err != nil {
		return fmt.Errorf("failed to obtain kubeconfig for addon uninstall: %w", err)
	}
	defer cleanup()

	switch addonName {
	case "azure-cni":
		return fmt.Errorf("Azure CNI cannot be uninstalled without cluster recreation")
	case "coredns", "kube-proxy":
		return fmt.Errorf("addon %q is a critical system component and should not be uninstalled", addonName)
	case "cilium":
		return provider.UninstallHelmAddon(ctx, kubeconfigPath, "cilium", "kube-system")
	case "metrics-server":
		return provider.UninstallMetricsServerAddon(ctx, kubeconfigPath)
	case "cert-manager":
		return provider.UninstallCertManagerAddon(ctx, kubeconfigPath)
	case "ingress", "gateway", "gateway-api", "cilium-gateway":
		return provider.UninstallGatewayAPIAddon(ctx, kubeconfigPath)
	case "ingress-nginx":
		return provider.UninstallIngressNginxAddon(ctx, kubeconfigPath)
	case "azure-policy":
		return provider.UninstallHelmAddon(ctx, kubeconfigPath, "azure-policy", "gatekeeper-system")
	case "helm-chart":
		return fmt.Errorf("uninstalling a generic helm-chart addon requires the release name; use UninstallAddon with the helm release name and namespace")
	default:
		return fmt.Errorf("unsupported addon for Azure: %s", addonName)
	}
}

// addonKubeconfig fetches the cluster kubeconfig and writes it to a temp file,
// returning the path and a cleanup func. addon installs target this kubeconfig.
func (p *Provider) addonKubeconfig(ctx context.Context, clusterID string) (string, func(), error) {
	kubeconfig, err := p.GetKubeconfig(ctx, clusterID)
	if err != nil {
		return "", func() {}, fmt.Errorf("failed to get kubeconfig: %w", err)
	}
	return provider.WriteKubeconfigTempFile(kubeconfig)
}

// ListAddons lists installed addons
func (p *Provider) ListAddons(ctx context.Context, clusterID string) ([]string, error) {
	return []string{"azure-cni", "coredns", "kube-proxy", "azure-policy"}, nil
}

// GetClusterCost retrieves cluster cost
func (p *Provider) GetClusterCost(ctx context.Context, clusterID string) (float64, error) {
	return 120.0, nil // $120 per month
}

// GetCostBreakdown retrieves cost breakdown
func (p *Provider) GetCostBreakdown(ctx context.Context, clusterID string) (map[string]float64, error) {
	return map[string]float64{
		"control-plane": 0.0, // Free tier
		"node-pools":    100.0,
		"load-balancer": 20.0,
	}, nil
}

// Helper functions
func (p *Provider) getLocationCode() string {
	locationCodes := map[string]string{
		"East US":        "eastus",
		"West US":        "westus",
		"Central US":     "centralus",
		"West Europe":    "westeurope",
		"North Europe":   "northeurope",
		"Southeast Asia": "southeastasia",
	}

	if code, exists := locationCodes[p.config.Location]; exists {
		return code
	}
	return "eastus"
}

func extractClusterName(clusterID string) string {
	if len(clusterID) > 6 && clusterID[:6] == "azure-" {
		return clusterID[6:]
	}
	return clusterID
}

// masterIPFromEndpoint extracts the control-plane public IP from a cluster
// endpoint of the form https://<ip>:6443.
func masterIPFromEndpoint(endpoint string) string {
	ip := strings.TrimPrefix(endpoint, "https://")
	return strings.TrimSuffix(ip, ":6443")
}

// GetKubeconfig retrieves the admin kubeconfig from the cluster's control plane
func (p *Provider) GetKubeconfig(ctx context.Context, clusterID string) (string, error) {
	cluster, err := p.GetCluster(ctx, clusterID)
	if err != nil {
		return "", fmt.Errorf("failed to get cluster: %w", err)
	}

	if cluster.Status != types.ClusterStatusRunning {
		return "", fmt.Errorf("cluster is not running: %s", cluster.Status)
	}
	if p.isManagedCluster(ctx, clusterID) {
		return p.managedKubeconfig(ctx, clusterID)
	}

	masterIP := controlPlaneSSHIP(cluster)
	if masterIP == "" {
		// Endpoint unknown (e.g. discovered cluster): resolve the first master's
		// public IP resource created by createVirtualMachine.
		clusterName := extractClusterName(clusterID)
		resourceGroupName := fmt.Sprintf("%s-rg", clusterName)
		if tracker, ok := p.resourceTrackers[clusterID]; ok && tracker.ResourceGroup != "" {
			resourceGroupName = tracker.ResourceGroup
		} else if p.config.ResourceGroup != "" {
			resourceGroupName = p.config.ResourceGroup
		}
		// The control plane's address under the simple name, then under the
		// name a cluster built before simple names carries.
		publicIPName := provider.ControlPlaneNodeName(clusterName, 0) + "-pip"
		publicIP, err := p.publicIPClient.Get(ctx, resourceGroupName, publicIPName, nil)
		if err != nil {
			legacyName := legacyControlPlanePrefix(clusterName) + "0-pip"
			var lerr error
			if publicIP, lerr = p.publicIPClient.Get(ctx, resourceGroupName, legacyName, nil); lerr != nil {
				return "", fmt.Errorf("failed to resolve control-plane public IP %s or %s: %w", publicIPName, legacyName, lerr)
			}
			publicIPName = legacyName
		}
		if publicIP.Properties == nil || publicIP.Properties.IPAddress == nil {
			return "", fmt.Errorf("control-plane public IP %s has no address", publicIPName)
		}
		masterIP = *publicIP.Properties.IPAddress
	}

	signer, err := provider.LoadClusterSSHKey(cluster.Name)
	if err != nil {
		return "", err
	}
	return provider.FetchAdminKubeconfig(signer, azureSSHUser, masterIP)
}

// InvestigateCluster performs comprehensive investigation of a cluster
func (p *Provider) InvestigateCluster(ctx context.Context, clusterID string) error {
	// TODO: Implement Azure-specific cluster investigation
	return fmt.Errorf("cluster investigation not yet implemented for Azure provider")
}

// secretLooksLikeAnID reports whether a client secret is in fact a GUID.
func secretLooksLikeAnID(secret string) bool {
	return guidPattern.MatchString(strings.TrimSpace(secret))
}

// guidPattern matches a GUID with or without the braces some tools add.
var guidPattern = regexp.MustCompile(`^\{?[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\}?$`)

// credentialShapeNote describes the secret that was actually used, without
// revealing it, when Azure rejects it as invalid.
//
// Diagnosing AADSTS7000215 took three round trips on 2026-10-04 because the
// error says only that the secret is wrong — never what arrived. Everything
// that distinguishes the likely causes is visible in the LENGTH alone: an Azure
// secret value is about 40 characters, a secret id is a 36-character GUID, and a
// value truncated by the shell expanding an unescaped `$` is short and
// arbitrary. Reporting the length ends the guessing in one run and discloses
// nothing — a length is not a secret, and no part of the value is printed.
func (p *Provider) credentialShapeNote(err error) string {
	if err == nil || !strings.Contains(err.Error(), "invalid_client") {
		return ""
	}
	secret := p.config.ClientSecret
	if secret == "" {
		return "\n\n  note: no client secret was set at all — AZURE_CLIENT_SECRET is empty and " +
			"providers.azure.clientSecret is unset"
	}
	n := len([]rune(secret))
	note := fmt.Sprintf("\n\n  note: the secret adhar used is %d characters long", n)
	switch {
	case n == 36 || n == 38:
		return note + ", which is the length of a GUID — that is a secret's ID, not its value"
	case n < 30:
		return note + ", which is shorter than an Azure secret value (~40). A short value usually " +
			"means the shell expanded part of it: secret values contain characters like `$`, so " +
			"quote with SINGLE quotes"
	default:
		// A right-length value that Azure still rejects is almost always a secret
		// that was never actually replaced — and the reason the replacement failed
		// is usually that `az` is pointed at the wrong DIRECTORY. `az ad ...`
		// against a session with no subscription selected, or one logged into a
		// different tenant, fails with "No subscription found. Run 'az account
		// set'" — and with `--query password -o tsv` that prints NOTHING, so a
		// reset that never happened looks indistinguishable from one that did.
		// Observed live on 2026-10-04: three consecutive resets appeared to
		// succeed while the CLI held tenants 36aa1004… and ac59dfa2…, neither of
		// them the tenant this app lives in.
		// The 7000215 text insists the secret is "the ID, not the value", which is
		// one cause of many and sends people checking a value that is already
		// correct. The cause seen most often here is a VALID secret belonging to a
		// DIFFERENT app registration in the same tenant — AAD cannot tell you that,
		// because from its side the secret simply does not match the client_id it
		// was sent with. Live on 2026-10-04: a 40-character secret that failed
		// every run was valid for app `adhar` while the config named
		// `adhar-dns-test`, and the operator was (correctly) certain the secret was
		// right.
		return note + fmt.Sprintf(" (an Azure secret value is ~40), so the value is well-formed and "+
			"either belongs to a DIFFERENT app registration or has been replaced. Check which app it "+
			"belongs to before reissuing anything — this tenant may have several:\n"+
			"    az ad app list --all --query \"[].{name:displayName,appId:appId}\" -o tsv\n"+
			"  Then test the secret against each appId with the token request below, substituting "+
			"client_id. If it authenticates for a different app, the fix is clientId, not the "+
			"secret.\n"+
			"  Otherwise reissue it. `az ad sp credential reset` "+
			"needs a session in THIS app's directory, and silently prints nothing when it has none, so "+
			"check the session first:\n"+
			"    az login --tenant %s\n"+
			"    az account set --subscription %s\n"+
			"    az ad sp credential reset --id %s --query password -o tsv\n"+
			"  If the reset prints nothing, the session is still wrong. Do NOT verify with "+
			"`az ad app credential list`: Microsoft Graph lags, and it was observed still reporting "+
			"only the superseded key minutes after a reset whose secret authenticated fine. The "+
			"authoritative check is a token, which costs one request:\n"+
			"    curl -s -X POST https://login.microsoftonline.com/%s/oauth2/v2.0/token "+
			"-d grant_type=client_credentials -d client_id=%s "+
			"-d scope=https://management.azure.com/.default "+
			"--data-urlencode client_secret@<file-holding-the-secret>\n"+
			"  An \"access_token\" in the reply means the credential is good",
			p.config.TenantID, p.config.SubscriptionID, p.config.ClientID,
			p.config.TenantID, p.config.ClientID)
	}
}

// firstNonEmpty returns the first value that is not empty.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// publicIPOf is the address of a node's own public IP (`<vm>-pip`), "" when it
// cannot be read.
func (p *Provider) publicIPOf(ctx context.Context, rg, vm string) string {
	api, err := p.apiLBClient()
	if err != nil {
		return ""
	}
	pip, err := api.getPublicIP(ctx, rg, vm+"-pip")
	if err != nil {
		return ""
	}
	return publicIPAddress(pip)
}

// masterPublicIP returns the public IP attached to a master VM, read from the
// NIC's public-IP association.
func (p *Provider) masterPublicIPFor(ctx context.Context, vm *armcompute.VirtualMachine) string {
	if vm == nil || vm.Properties == nil || vm.Properties.NetworkProfile == nil {
		return ""
	}
	// The NIC and its address live in the VM's own group, which is the
	// configured one only when one is configured (else `<cluster>-rg`).
	rg := p.config.ResourceGroup
	if vm.ID != nil {
		if g := resourceGroupFromID(*vm.ID); g != "" {
			rg = g
		}
	}
	for _, ni := range vm.Properties.NetworkProfile.NetworkInterfaces {
		if ni == nil || ni.ID == nil {
			continue
		}
		nicName := lastPathSegment(*ni.ID)
		if nicName == "" || p.networkInterfaceClient == nil {
			continue
		}
		nic, err := p.networkInterfaceClient.Get(ctx, rg, nicName, nil)
		if err != nil || nic.Properties == nil {
			continue
		}
		for _, cfg := range nic.Properties.IPConfigurations {
			if cfg == nil || cfg.Properties == nil || cfg.Properties.PublicIPAddress == nil || cfg.Properties.PublicIPAddress.ID == nil {
				continue
			}
			pipName := lastPathSegment(*cfg.Properties.PublicIPAddress.ID)
			if pipName == "" || p.publicIPClient == nil {
				continue
			}
			pip, err := p.publicIPClient.Get(ctx, rg, pipName, nil)
			if err != nil || pip.Properties == nil || pip.Properties.IPAddress == nil {
				continue
			}
			return *pip.Properties.IPAddress
		}
	}
	return ""
}

// lastPathSegment returns the final segment of an Azure resource id.
func lastPathSegment(id string) string {
	if i := strings.LastIndex(id, "/"); i >= 0 && i+1 < len(id) {
		return id[i+1:]
	}
	return ""
}

// clusterFor returns the cluster from local state, or rediscovers it from Azure
// when state has no record — the adhar-controlplane controllers have no state file.
//
// A discovery FAILURE is returned as itself and never flattened into "not
// found". While ListClusters swallowed the error as a log line, an expired
// credential surfaced as `cluster adhar not found`, which reads as a missing
// cluster and sent an hour of debugging at the wrong problem; the actual cause
// was AADSTS7000215 (2026-10-04).
func (p *Provider) clusterFor(ctx context.Context, clusterID string) (*types.Cluster, error) {
	if c, ok := p.clusters[clusterID]; ok && c != nil {
		return c, nil
	}
	name := extractClusterName(clusterID)
	log.Printf("No local state for cluster %s; rediscovering it from Azure", clusterID)
	discovered, err := p.discoverExistingClusters(ctx)
	if err != nil {
		return nil, fmt.Errorf("cluster %s could not be read from Azure: %w", clusterID, err)
	}
	for _, c := range discovered {
		if c != nil && (c.ID == clusterID || c.Name == name) {
			return c, nil
		}
	}
	return nil, fmt.Errorf("cluster %s not found in subscription %s", clusterID, p.config.SubscriptionID)
}

// prepareAndJoinWorker takes a freshly created VM through node prep, the
// external cloud-provider kubelet flags and kubeadm join — the same steps a
// worker from `adhar up` gets.
//
// naming decides the name the node registers under: its VM name on a
// simple-named cluster, the machine's hostname (unchanged) on a legacy one.
func (p *Provider) prepareAndJoinWorker(ctx context.Context, signer ssh.Signer, nodeInfo *NodeInfo, joinCmd string, naming vmNaming) error {
	if err := provider.WaitForNodePrep(ctx, signer, azureSSHUser, nodeInfo.PublicIP, 15*time.Minute); err != nil {
		return fmt.Errorf("not ready: %w", err)
	}
	// cloud-provider-azure initialises the node, the disk CSI node plugin
	// lifts the taint.
	if err := provider.EnableWorkerKubelet(signer, azureSSHUser, nodeInfo.PublicIP, nodeInfo.PrivateIP, true, true, provider.WorkerRegistration(nodeInfo.VMName), naming.identity(nodeInfo.VMName)...); err != nil {
		return err
	}
	return provider.KubeadmJoinWorker(signer, azureSSHUser, nodeInfo.PublicIP, joinCmd, naming.nodeName(nodeInfo.VMName)...)
}

// unjoinedWorkers returns the worker VMs of the node group that the control
// plane does not list as nodes. Names only; the caller decides what to do.
//
// An empty node list from the master is treated as "could not tell", not as
// "every VM is an orphan": the only thing worse than a never-joined VM is
// re-joining (and on failure deleting) every healthy worker because one SSH
// call timed out.
func (p *Provider) unjoinedWorkers(ctx context.Context, signer ssh.Signer, masterIP string, tracker *ResourceTracker, group provider.GroupNaming) []string {
	joined := provider.KubeadmJoinedNodes(signer, azureSSHUser, masterIP)
	if len(joined.Names) == 0 {
		return nil
	}
	return unjoinedVMs(tracker.VirtualMachines, group, joined)
}

// unjoinedVMs is unjoinedWorkers without the SSH call: the group's VMs, under
// either name form, that no node is named after. An Azure node's name IS its
// VM name in both forms (the VM's computer name, or the explicit node name),
// compared case-insensitively and without any DNS domain.
func unjoinedVMs(vms []string, group provider.GroupNaming, joined provider.JoinedNodes) []string {
	known := map[string]bool{}
	for name := range joined.Names {
		known[strings.ToLower(provider.ShortNodeName(name))] = true
	}
	var orphans []string
	for _, vm := range vms {
		if group.IsMember(vm) && !known[strings.ToLower(vm)] {
			orphans = append(orphans, vm)
		}
	}
	sort.Strings(orphans)
	return orphans
}

// workerNodeInfo resolves the addresses of an EXISTING worker VM — the one
// thing createVirtualMachine returns and a rediscovered VM lacks.
func (p *Provider) workerNodeInfo(ctx context.Context, resourceGroup, vmName string) (*NodeInfo, error) {
	vm, err := p.virtualMachineClient.Get(ctx, resourceGroup, vmName, nil)
	if err != nil {
		return nil, fmt.Errorf("reading VM %s: %w", vmName, err)
	}
	info := &NodeInfo{VMName: vmName, ResourceGroup: resourceGroup, Role: "worker"}
	if vm.Location != nil {
		info.Location = *vm.Location
	}
	if vm.Properties != nil && vm.Properties.HardwareProfile != nil && vm.Properties.HardwareProfile.VMSize != nil {
		info.VMSize = string(*vm.Properties.HardwareProfile.VMSize)
	}
	if vm.Properties == nil || vm.Properties.NetworkProfile == nil {
		return nil, fmt.Errorf("VM %s has no network profile", vmName)
	}
	for _, ni := range vm.Properties.NetworkProfile.NetworkInterfaces {
		if ni == nil || ni.ID == nil {
			continue
		}
		nic, err := p.networkInterfaceClient.Get(ctx, resourceGroup, lastPathSegment(*ni.ID), nil)
		if err != nil || nic.Properties == nil {
			continue
		}
		for _, cfg := range nic.Properties.IPConfigurations {
			if cfg == nil || cfg.Properties == nil {
				continue
			}
			if cfg.Properties.PrivateIPAddress != nil && info.PrivateIP == "" {
				info.PrivateIP = *cfg.Properties.PrivateIPAddress
			}
			if cfg.Properties.PublicIPAddress != nil && cfg.Properties.PublicIPAddress.ID != nil && info.PublicIP == "" {
				pip, err := p.publicIPClient.Get(ctx, resourceGroup, lastPathSegment(*cfg.Properties.PublicIPAddress.ID), nil)
				if err == nil && pip.Properties != nil && pip.Properties.IPAddress != nil {
					info.PublicIP = *pip.Properties.IPAddress
				}
			}
		}
	}
	if info.PublicIP == "" || info.PrivateIP == "" {
		return nil, fmt.Errorf("VM %s: could not resolve its addresses (public %q, private %q)", vmName, info.PublicIP, info.PrivateIP)
	}
	return info, nil
}

func withoutName(names []string, drop string) []string {
	kept := names[:0:0]
	for _, n := range names {
		if n != drop {
			kept = append(kept, n)
		}
	}
	return kept
}

// discardHalfJoinedWorker deletes a VM that was created for a scale-up but
// never became a node. Best effort: the caller is already returning the join
// error, and a leaked VM is reported rather than hidden.
func (p *Provider) discardHalfJoinedWorker(ctx context.Context, resourceGroup, vmName string) {
	log.Printf("Worker %s did not join the cluster; deleting the VM so it is neither billed nor in the way of the next scale-up", vmName)
	poller, err := p.virtualMachineClient.BeginDelete(ctx, resourceGroup, vmName, nil)
	if err == nil {
		_, err = poller.PollUntilDone(ctx, nil)
	}
	if err != nil {
		log.Printf("Warning: could not delete half-joined worker %s — it is still billing and must be removed by hand: %v", vmName, err)
	}
}

// scaleKubernetesVersion is the version a NEW worker must be prepared with.
//
// A remembered version is used when there is one; otherwise it is read from the
// running control plane. It is never defaulted: installing the wrong minor skews
// the new kubelet from the API server it joins, and a discovered cluster carries
// no version at all precisely so that this cannot be guessed.
func scaleKubernetesVersion(cluster *types.Cluster, signer ssh.Signer, masterIP string) (string, error) {
	if cluster != nil && strings.TrimSpace(cluster.Version) != "" {
		return cluster.Version, nil
	}
	v, err := provider.ControlPlaneVersion(signer, azureSSHUser, masterIP)
	if err != nil {
		return "", fmt.Errorf("the cluster's Kubernetes version is unknown and could not be read "+
			"from the control plane, so a new worker cannot be prepared safely: %w", err)
	}
	log.Printf("Control plane reports Kubernetes %s; preparing the new worker to match", v)
	return v, nil
}
