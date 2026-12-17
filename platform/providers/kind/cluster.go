package kind

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	"adhar-io/adhar/platform/utils"
	"adhar-io/adhar/platform/utils/files"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/log"
	kindv1alpha4 "sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
	"sigs.k8s.io/kind/pkg/cluster"
	"sigs.k8s.io/kind/pkg/cluster/nodes"
	kindexec "sigs.k8s.io/kind/pkg/exec"
	"sigs.k8s.io/yaml"
)

const (
	ingressNginxNodeLabelKey   = "ingress-ready"
	ingressNginxNodeLabelValue = "true"
)

var (
	setupLog = log.Log.WithName("setup")
)

type HttpClient interface {
	Get(url string) (resp *http.Response, err error)
}

type Cluster struct {
	provider          IProvider
	httpClient        HttpClient
	name              string
	kubeVersion       string
	kubeConfigPath    string
	kindConfigPath    string
	extraPortsMapping string
	registryConfig    []string
	cfg               v1alpha1.BuildCustomizationSpec
}

type IProvider interface {
	List() ([]string, error)
	ListNodes(string) ([]nodes.Node, error)
	CollectLogs(string, string) error
	Delete(string, string) error
	Create(string, ...cluster.CreateOption) error
	ExportKubeConfig(string, string, bool) error
}

func (c *Cluster) getConfig() ([]byte, error) {
	rawConfigTempl, err := loadConfig(c.kindConfigPath, c.httpClient)
	if err != nil {
		return nil, fmt.Errorf("loading config template: %w", err)
	}

	portMappingPairs := parsePortMappings(c.extraPortsMapping)

	registryConfig := findRegistryConfig(c.registryConfig)

	registryCertsDir, err := renderRegistryCertsDir(c.cfg)

	if err != nil {
		return nil, fmt.Errorf("rendering insecure registry config: %w", err)
	}

	if len(c.registryConfig) > 0 && registryConfig == "" {
		return nil, errors.New("--registry-config flag used but no registry config was found")
	}

	// Derive host port bindings from the --port flag (default 8443)
	// If the desired ports are already in use, automatically find free ports
	httpsPort := 8443
	httpPort := 8080
	if c.cfg.Port != "" {
		if p, pErr := strconv.Atoi(c.cfg.Port); pErr == nil {
			httpsPort = p
			httpPort = p - 363 // e.g. 8443 -> 8080, 9443 -> 9080
			if httpPort <= 0 {
				httpPort = p - 1
			}
		}
	}

	// Auto-find free ports if the desired ones are occupied
	httpPort, err = findFreePort(httpPort)
	if err != nil {
		return nil, fmt.Errorf("finding free HTTP port: %w", err)
	}
	httpsPort, err = findFreePort(httpsPort)
	if err != nil {
		return nil, fmt.Errorf("finding free HTTPS port: %w", err)
	}

	// Update cfg.Port to reflect the actual HTTPS port (used by success messages, Ingress configs)
	c.cfg.Port = strconv.Itoa(httpsPort)

	var retBuff []byte
	if retBuff, err = files.ApplyTemplate(rawConfigTempl, TemplateConfig{
		BuildCustomizationSpec: c.cfg,
		KubernetesVersion:      c.kubeVersion,
		ExtraPortsMapping:      portMappingPairs,
		RegistryConfig:         registryConfig,
		RegistryCertsDir:       registryCertsDir,
		HTTPPort:               httpPort,
		HTTPSPort:              httpsPort,
		OIDCIssuerURL:          c.oidcIssuerURL(),
		OIDCCAPath:             filepath.Join(NodePKIPath, PlatformCertFileName),
		PKIHostPath:            PlatformPKIDirName,
	}); err != nil {
		return nil, err
	}

	if c.kindConfigPath != "" {
		parsedCluster, err := c.ensureCorrectConfig(retBuff)
		if err != nil {
			return nil, fmt.Errorf("ensuring custom kind config is correct: %w", err)
		}

		out, err := yaml.Marshal(parsedCluster)
		if err != nil {
			return nil, fmt.Errorf("marshaling custom kind cluster config: %w", err)
		}
		return out, nil
	}

	return retBuff, nil
}

func NewCluster(name, kubeVersion, kubeConfigPath, kindConfigPath, extraPortsMapping string, registryConfig []string, cfg v1alpha1.BuildCustomizationSpec) (*Cluster, error) {
	// The node image is kindest/node:<kubeVersion>: normalise the tag here;
	// whether it is PUBLISHED is checked only when a cluster is about to be
	// created (Reconcile), so an existing cluster is never refused for it.
	kubeVersion, err := NodeVersion(kubeVersion)
	if err != nil {
		return nil, err
	}
	detectOpt, err := utils.DetectKindNodeProvider()
	if err != nil {
		return nil, err
	}

	// Create a no-op logr.Logger for kind
	noopLogger := logr.Discard()
	kindLogger := KindLoggerFromLogr(&noopLogger)
	provider := cluster.NewProvider(cluster.ProviderWithLogger(kindLogger), detectOpt)

	return &Cluster{
		provider:          provider,
		httpClient:        utils.GetHttpClient(),
		name:              name,
		kindConfigPath:    kindConfigPath,
		kubeVersion:       kubeVersion,
		kubeConfigPath:    kubeConfigPath,
		extraPortsMapping: extraPortsMapping,
		registryConfig:    registryConfig,
		cfg:               cfg,
	}, nil
}

func (c *Cluster) Exists() (bool, error) {
	providerClusters, err := c.provider.List()
	if err != nil {
		return false, err
	}

	for _, pc := range providerClusters {
		if pc == c.name {
			return true, nil
		}
	}
	return false, nil
}

// getClusterHealthError returns a user-friendly error message for cluster health issues
func (c *Cluster) getClusterHealthError(context string) error {
	return fmt.Errorf(`%s: cluster %s is not healthy.

To fix this:
  1. Delete the existing cluster: kind delete cluster --name %s
  2. Recreate the cluster: idpbuilder create --name %s

For more options, run: idpbuilder create --help

If the problem persists, check the cluster logs with: kind export logs --name %s
`,
		context, c.name, c.name, c.name, c.name)
}

// isHealthy checks if the cluster is in a healthy state by attempting to list nodes
func (c *Cluster) isHealthy() bool {
	nodes, err := c.provider.ListNodes(c.name)
	if err != nil {
		setupLog.V(1).Info("Failed to list cluster nodes", "cluster", c.name, "error", err)
		return false
	}
	return len(nodes) > 0
}

func (c *Cluster) Reconcile(ctx context.Context, recreate bool) error {
	clusterExists, err := c.Exists()
	if err != nil {
		return fmt.Errorf("checking if cluster exists: %w", err)
	}

	if clusterExists {
		if recreate {
			setupLog.Info("Existing cluster found. Deleting.", "cluster", c.name)
			err := c.provider.Delete(c.name, "")
			if err != nil {
				return fmt.Errorf("deleting cluster: %w", err)
			}
		} else {
			setupLog.Info("Cluster already exists", "cluster", c.name)
			if !c.isHealthy() {
				return c.getClusterHealthError("Cluster exists but is not healthy")
			}
			// The caches are stopped by `adhar down`; an existing cluster still
			// wants them back for its next pulls.
			c.ensureRegistryCache(ctx)
			// A cluster made by an older adhar still has Podman's limit.
			c.liftNodePidsLimit(ctx)
			return nil
		}
	}

	// About to create: the node image must exist, or `kind create cluster`
	// fails on a pull after the PKI and caches were set up.
	if _, err := EnsureNodeImage(ctx, c.kubeVersion); err != nil {
		return err
	}

	if err := c.ensurePlatformPKI(); err != nil {
		return err
	}

	rawConfig, err := c.getConfig()
	if err != nil {
		return err
	}

	setupLog.V(1).Info("Kind cluster config generated", "config", string(rawConfig))
	if err := ensureHostMounts(rawConfig); err != nil {
		return err
	}
	setupLog.Info("Creating kind cluster", "cluster", c.name)

	// Podman: create the node with no process limit (pidslimit.go).
	restoreEngineEnv := createWithoutPidsLimit(utils.DetectContainerEngine().Binary)
	err = c.provider.Create(
		c.name,
		cluster.CreateWithRawConfig(rawConfig),
	)
	restoreEngineEnv()
	if err != nil {
		t := &kindexec.RunError{}
		if errors.As(err, &t) {
			return fmt.Errorf("%w: %s", err, t.Output)
		}
		return err
	}
	setupLog.Info("Done creating cluster", "cluster", c.name)

	// Before anything is scheduled: Podman's default 2048-process limit on the
	// node container stops pods from starting once the platform is up
	// (pidslimit.go). A no-op on Docker.
	c.liftNodePidsLimit(ctx)

	// The node pulls every public image through local pull-through caches on
	// the kind network (registrycache.go); start them now, before the first
	// pull. Then, only while that cache is still cold, seed the Cilium
	// critical-path images from the host cache (`make preload-images`).
	c.ensureRegistryCache(ctx)
	c.preloadBootstrapImages(ctx)

	return nil
}

func (c *Cluster) ExportKubeConfig(name string, internal bool) error {
	// Verify cluster is healthy before exporting kubeconfig
	if !c.isHealthy() {
		return c.getClusterHealthError("Cannot export kubeconfig")
	}

	err := c.provider.ExportKubeConfig(name, c.kubeConfigPath, internal)
	if err != nil {
		return fmt.Errorf("%w\n%w", err, c.getClusterHealthError("Failed to export kubeconfig"))
	}
	return nil
}

func (c *Cluster) ensureCorrectConfig(in []byte) (kindv1alpha4.Cluster, error) {
	// see pkg/kind/resources/kind.yaml.tmpl and pkg/controllers/localbuild/resources/nginx/k8s/ingress-nginx.yaml
	// defines which container port we should be looking for.
	containerPort := "443"
	if c.cfg.Protocol == "http" {
		containerPort = "80"
	}
	parsedCluster := kindv1alpha4.Cluster{}
	err := yaml.Unmarshal(in, &parsedCluster)
	if err != nil {
		return kindv1alpha4.Cluster{}, fmt.Errorf("parsing kind config: %w", err)
	}
	// the port and ingress-nginx label must be on the same node to ensure nginx runs on the node with the right port.
	appendNecessaryPort := true
	appendIngressNodeLabel := true
	// pick the first node for the ingress-nginx if we need to configure node port.
	nodePosition := 0

	if parsedCluster.Nodes == nil || len(parsedCluster.Nodes) == 0 {
		return kindv1alpha4.Cluster{}, fmt.Errorf("provided kind config does not have the node field defined")
	}

nodes:
	for i := range parsedCluster.Nodes {
		node := parsedCluster.Nodes[i]
		for _, pm := range node.ExtraPortMappings {
			if strconv.Itoa(int(pm.HostPort)) == c.cfg.Port {
				appendNecessaryPort = false
				nodePosition = i
				if node.Labels != nil {
					v, ok := node.Labels[ingressNginxNodeLabelKey]
					if ok && v == ingressNginxNodeLabelValue {
						appendIngressNodeLabel = false
					}
				}
				break nodes
			}
		}
		if node.Labels != nil {
			v, ok := node.Labels[ingressNginxNodeLabelKey]
			if ok && v == ingressNginxNodeLabelValue {
				appendIngressNodeLabel = false
				nodePosition = i
				break nodes
			}
		}
	}

	if appendNecessaryPort {
		hp, err := strconv.Atoi(c.cfg.Port)
		if err != nil {
			return kindv1alpha4.Cluster{}, fmt.Errorf("converting port, %s, to int: %w", c.cfg.Port, err)
		}
		// either "80" or "443". No need to check for err
		cp, _ := strconv.Atoi(containerPort)

		if parsedCluster.Nodes[nodePosition].ExtraPortMappings == nil {
			parsedCluster.Nodes[nodePosition].ExtraPortMappings = make([]kindv1alpha4.PortMapping, 0, 1)
		}
		parsedCluster.Nodes[nodePosition].ExtraPortMappings =
			append(parsedCluster.Nodes[nodePosition].ExtraPortMappings, kindv1alpha4.PortMapping{ContainerPort: int32(cp), HostPort: int32(hp), Protocol: "TCP"})
	}
	if appendIngressNodeLabel {
		if parsedCluster.Nodes[nodePosition].Labels == nil {
			parsedCluster.Nodes[nodePosition].Labels = make(map[string]string)
		}
		parsedCluster.Nodes[nodePosition].Labels[ingressNginxNodeLabelKey] = ingressNginxNodeLabelValue
	}

	return parsedCluster, nil
}

// findFreePort checks if the desired port is available, and if not, scans upward
// to find the next free port. This prevents "port already in use" failures when
// other services (httpd, other Kind clusters, etc.) occupy the default ports.
func findFreePort(desired int) (int, error) {
	for port := desired; port < desired+100; port++ {
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			continue // port in use, try next
		}
		ln.Close()
		if port != desired {
			setupLog.Info("Port in use, using alternative", "desired", desired, "using", port)
		}
		return port, nil
	}
	return 0, fmt.Errorf("no free port found in range %d-%d", desired, desired+100)
}

// oidcIssuerURL is the platform Keycloak realm issuer, derived from the same
// host/port the platform serves on. kube-apiserver performs OIDC discovery
// against this exact URL; on the node it resolves to loopback and reaches the
// Gateway through the pinned 8443 node port (see gateway.go).
func (c *Cluster) oidcIssuerURL() string {
	host := c.cfg.Host
	if host == "" {
		host = globals.DefaultHostName
	}
	port := c.cfg.Port
	if port == "" {
		port = "8443"
	}
	return fmt.Sprintf("https://keycloak.%s:%s/realms/adhar", host, port)
}

// ensurePlatformPKI generates the platform certificate on the host before the
// cluster is created. kube-apiserver refuses to start when --oidc-ca-file is
// missing, so the certificate has to exist before the node does; the same
// material is later adopted as the adhar-controlplane TLS Secret. Signed by
// the local CA so browsers trust it (localca.go).
func (c *Cluster) ensurePlatformPKI() error {
	_, _, err := EnsureLocalPlatformCertificateOnDisk(PlatformPKIDirName, PlatformCertificateSANs(c.cfg))
	if err != nil {
		return fmt.Errorf("pre-generating platform certificate: %w", err)
	}
	return nil
}

// ensureHostMounts creates every host path the Kind config bind-mounts into
// the node before the node is created.
//
// Docker creates a missing bind-mount source as an empty directory; Podman
// refuses it (`statfs .adhar/backup: no such file or directory`, exit 125).
// The provider's CreateCluster path always made `.adhar/backup`, this path —
// the one `adhar up` uses — never did, so every Podman bootstrap failed in
// the first ten seconds while Docker never noticed (E2E matrix, 2026-10-05).
// Reading the paths back from the rendered config, rather than listing them
// here, means a mount added to kind.yaml.tmpl cannot be forgotten.
//
// A hostPath whose containerPath names a file (kubelet's config.json) is a
// file mount: its PARENT directory is created and the file is left to the
// code that renders it.
func ensureHostMounts(rawConfig []byte) error {
	var cfg kindv1alpha4.Cluster
	if err := yaml.Unmarshal(rawConfig, &cfg); err != nil {
		return fmt.Errorf("parsing kind config for host mounts: %w", err)
	}
	for _, node := range cfg.Nodes {
		for _, m := range node.ExtraMounts {
			if m.HostPath == "" {
				continue
			}
			dir := m.HostPath
			if filepath.Ext(m.ContainerPath) != "" {
				dir = filepath.Dir(m.HostPath)
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("creating host mount %s for %s: %w", dir, m.ContainerPath, err)
			}
		}
	}
	return nil
}
