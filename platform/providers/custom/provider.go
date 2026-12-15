package custom

// Bring-your-own-hosts provider: the user supplies existing Linux machines
// (bare metal or VMs) reachable over SSH with their own key, and adhar
// bootstraps Kubernetes on them with kubeadm via the shared compute helpers —
// containerd runtime, kube-proxy skipped (the platform bootstrap installs
// Cilium with kubeProxyReplacement, exactly like the local Kind flow), and no
// CNI preinstalled. Nodes therefore report NotReady until the platform
// bootstrap installs Cilium; the cluster counts as created once the API
// server answers. The machines themselves are never created or destroyed:
// DeleteCluster only runs `kubeadm reset` on them.

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"

	"golang.org/x/crypto/ssh"
)

const (
	// Hosts are not cloud VMs with user-data, so the node-preparation script
	// runs synchronously over SSH; apt installs dominate the runtime.
	nodePrepTimeout = 20 * time.Minute

	// clusterNameMarker records, on the control-plane host, the name the cluster
	// was created under. The hosts carry no tags, so without it ListClusters had
	// to invent a name ("on-premises-cluster") that `adhar down`, `cluster scale`
	// and `cluster upgrade` — which look the cluster up by its real name, `adhar`
	// by default — never matched.
	clusterNameMarker = "/etc/kubernetes/adhar-cluster-name"
)

// clusterNameRe is a DNS-1123 label: what cluster names are, and safe to place
// in a shell command without quoting concerns.
var clusterNameRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// clusterNameFromMarker turns the marker file's contents into a cluster name,
// falling back to the platform default (`adhar`, or ADHAR's configured default)
// for clusters created before the marker existed.
func clusterNameFromMarker(contents string) string {
	if name := strings.TrimSpace(contents); clusterNameRe.MatchString(name) {
		return name
	}
	return provider.ResolveClusterName("")
}

// Register the Custom provider on package import
func init() {
	provider.DefaultFactory.RegisterProvider("custom", func(config map[string]interface{}) (provider.Provider, error) {
		if managed, ok := config["useManagedK8s"].(bool); ok && managed {
			return nil, fmt.Errorf("useManagedK8s has been removed, and no clusterMode applies to the custom provider: bring-your-own hosts are always self-managed")
		}
		return NewProvider(configFromMap(config))
	})
}

// configFromMap reads the custom provider's settings from the map the config
// loader builds (ConfigProviderConfig.ToProviderMap).
//
// The documented layout puts the hosts under the provider's `config:` block:
//
//	providers:
//	  onprem:
//	    type: custom
//	    config:
//	      masterIPs: [192.0.2.10]
//	      sshUser: ubuntu
//
// ToProviderMap nests that block under "config", and Viper lower-cases its keys
// (`masterips`). Reading only top-level, camel-cased keys meant a correctly
// written config was rejected with "at least one control-plane host IP is
// required". So each setting is looked up in the nested block first, then at
// the top level (the shape some callers and tests pass), case-insensitively.
func configFromMap(m map[string]interface{}) *Config {
	nested := asStringMap(m["config"])
	get := func(key string) interface{} {
		if v, ok := lookupFold(nested, key); ok {
			return v
		}
		v, _ := lookupFold(m, key)
		return v
	}

	cfg := &Config{
		MasterIPs: toStringSlice(get("masterIPs")),
		WorkerIPs: toStringSlice(get("workerIPs")),
		NodeIPs:   toStringSlice(get("nodeIPs")),

		EdgeAddresses: toStringSlice(get("edgeAddresses")),
	}
	if ep, ok := get("controlPlaneEndpoint").(string); ok {
		cfg.ControlPlaneEndpoint = ep
	}
	if name, ok := get("clusterName").(string); ok {
		cfg.ClusterName = strings.TrimSpace(name)
	}
	if user, ok := get("sshUser").(string); ok {
		cfg.SSHUser = user
	}
	// Legacy key name for the SSH user.
	if cfg.SSHUser == "" {
		if user, ok := get("username").(string); ok {
			cfg.SSHUser = user
		}
	}
	if keyPath, ok := get("sshKeyPath").(string); ok {
		cfg.SSHKeyPath = keyPath
	}
	switch port := get("sshPort").(type) {
	case int:
		cfg.SSHPort = port
	case int64:
		cfg.SSHPort = int(port)
	case float64:
		cfg.SSHPort = int(port)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(port)); err == nil {
			cfg.SSHPort = n
		}
	}
	return cfg
}

// lookupFold finds key in m ignoring case (Viper lower-cases nested keys).
func lookupFold(m map[string]interface{}, key string) (interface{}, bool) {
	if m == nil {
		return nil, false
	}
	if v, ok := m[key]; ok {
		return v, true
	}
	for k, v := range m {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return nil, false
}

// asStringMap accepts the shapes a decoded YAML map can take.
func asStringMap(v interface{}) map[string]interface{} {
	switch m := v.(type) {
	case map[string]interface{}:
		return m
	case map[interface{}]interface{}:
		out := make(map[string]interface{}, len(m))
		for k, val := range m {
			if s, ok := k.(string); ok {
				out[s] = val
			}
		}
		return out
	}
	return nil
}

// toStringSlice converts a config value ([]interface{} or []string) to a
// string slice, dropping empty entries.
func toStringSlice(v interface{}) []string {
	var out []string
	appendIfSet := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	switch vals := v.(type) {
	case []string:
		for _, s := range vals {
			appendIfSet(s)
		}
	case []interface{}:
		for _, item := range vals {
			if s, ok := item.(string); ok {
				appendIfSet(s)
			}
		}
	}
	return out
}

// Provider implements the Custom provider for bring-your-own hosts
// (on-premises bare metal / existing VMs).
type Provider struct {
	config *Config
	signer ssh.Signer // lazily loaded from Config.SSHKeyPath

	// runner replaces SSH in tests; nil in production.
	runner func(ip, command string, timeout time.Duration) (string, error)
}

// Config holds Custom provider configuration. The hosts already exist and are
// reachable over SSH on port 22 with the user's own private key; adhar never
// provisions or deletes them.
type Config struct {
	MasterIPs  []string `json:"masterIPs"`  // Control-plane host IPs: one, or an odd number behind controlPlaneEndpoint
	WorkerIPs  []string `json:"workerIPs"`  // Worker host IPs
	SSHUser    string   `json:"sshUser"`    // SSH user (root, or a user with passwordless sudo); legacy key: "username"
	SSHKeyPath string   `json:"sshKeyPath"` // Path to the user's passphrase-less SSH private key
	SSHPort    int      `json:"sshPort"`    // Legacy; only 22 is supported

	// NodeIPs is the legacy host list: the first entry is the master and the
	// rest are workers. Used only when MasterIPs is empty.
	NodeIPs []string `json:"nodeIPs"`

	// ControlPlaneEndpoint is the address (IP or DNS name, optionally :6443)
	// of the operator's TCP load balancer or virtual IP in front of every
	// host in masterIPs. Required with more than one; with it the control
	// plane is initialised behind it (control_plane_ha.go).
	ControlPlaneEndpoint string `json:"controlPlaneEndpoint,omitempty"`

	// EdgeAddresses are the PUBLIC addresses DNS should point the platform
	// hostnames at, when they are not the host addresses above — hosts behind
	// a NAT (a cloud's floating IPs, an office router) or behind the
	// operator's own load balancer. Empty: the host addresses.
	EdgeAddresses []string `json:"edgeAddresses"`

	// ClusterName selects the cluster's OWN SSH key (see clusterKeySigner)
	// when sshKeyPath cannot be read — which is always the case inside the
	// cluster, where the adhar-controlplane autoscaler runs: the operator's key
	// path names a file on their machine. The autoscaler sets it; an operator
	// never needs to.
	ClusterName string `json:"clusterName,omitempty"`
}

// NewProvider creates a new Custom provider instance
func NewProvider(config *Config) (*Provider, error) {
	if config == nil {
		return nil, fmt.Errorf("Custom provider configuration is required")
	}

	// Legacy layout: nodeIPs = master followed by workers.
	if len(config.MasterIPs) == 0 && len(config.NodeIPs) > 0 {
		config.MasterIPs = config.NodeIPs[:1]
		config.WorkerIPs = append(config.WorkerIPs, config.NodeIPs[1:]...)
	}

	if len(config.MasterIPs) == 0 {
		return nil, fmt.Errorf("at least one control-plane host IP is required (masterIPs)")
	}
	endpoint, err := parseControlPlaneEndpoint(config.ControlPlaneEndpoint)
	if err != nil {
		return nil, err
	}
	config.ControlPlaneEndpoint = endpoint
	if err := validateControlPlanes(config); err != nil {
		return nil, err
	}
	if config.SSHUser == "" {
		return nil, fmt.Errorf("SSH user is required (sshUser)")
	}
	if config.SSHKeyPath == "" {
		return nil, fmt.Errorf("SSH private key path is required (sshKeyPath); the custom provider connects to your hosts with your own key")
	}
	if config.SSHPort != 0 && config.SSHPort != 22 {
		return nil, fmt.Errorf("only SSH port 22 is supported (got %d)", config.SSHPort)
	}

	// Expand a leading ~ in the key path.
	if strings.HasPrefix(config.SSHKeyPath, "~") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("failed to resolve home directory for SSH key path %s: %w", config.SSHKeyPath, err)
		}
		config.SSHKeyPath = filepath.Join(home, strings.TrimPrefix(config.SSHKeyPath, "~"))
	}

	return &Provider{config: config}, nil
}

// Name returns the provider name
func (p *Provider) Name() string {
	return "custom"
}

// Region returns the provider region
func (p *Provider) Region() string {
	return "on-premises"
}

// masterIP returns the first control-plane host IP: the only one, or the one
// a highly available control plane was initialised on.
func (p *Provider) masterIP() string {
	return p.config.MasterIPs[0]
}

// allIPs returns every control plane followed by every worker.
func (p *Provider) allIPs() []string {
	return append(append([]string{}, p.config.MasterIPs...), p.config.WorkerIPs...)
}

// sshSigner loads (once) the user's private key configured via sshKeyPath or,
// where that file does not exist, the cluster's own key.
//
// The operator's key lives on the operator's machine. The node autoscaler runs
// INSIDE the cluster, where that path names nothing, so until 2026-12-15 every
// scaling decision it took on a bring-your-own cluster failed at this read and
// the hosts listed in workerIPs could only ever be joined from a laptop. The
// cluster key (clusterKeySigner) is authorised on every host at creation and
// mirrored into the cluster by `adhar up` (Secret adhar-cluster-ssh), which the
// autoscaler materialises under the cluster's state directory.
func (p *Provider) sshSigner() (ssh.Signer, error) {
	if p.signer != nil {
		return p.signer, nil
	}
	data, err := os.ReadFile(p.config.SSHKeyPath)
	if err != nil {
		if os.IsNotExist(err) && p.config.ClusterName != "" {
			if signer, cerr := clusterKeySigner(p.config.ClusterName); cerr == nil {
				p.signer = signer
				return signer, nil
			}
		}
		return nil, fmt.Errorf("failed to read SSH private key %s: %w", p.config.SSHKeyPath, err)
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		if _, ok := err.(*ssh.PassphraseMissingError); ok {
			return nil, fmt.Errorf("SSH key %s is passphrase-protected; the custom provider only supports passphrase-less keys", p.config.SSHKeyPath)
		}
		return nil, fmt.Errorf("failed to parse SSH private key %s: %w", p.config.SSHKeyPath, err)
	}
	p.signer = signer
	return signer, nil
}

// clusterKeySigner reads the cluster's own SSH key from its state directory
// WITHOUT generating one: a key nobody authorised opens nothing, and generating
// it here would hide that behind an authentication failure on every host.
func clusterKeySigner(clusterName string) (ssh.Signer, error) {
	dir, err := provider.ClusterStateDir(clusterName)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, "id_ed25519"))
	if err != nil {
		return nil, err
	}
	return ssh.ParsePrivateKey(data)
}

// authorizeClusterKey adds the cluster's own public key to the SSH user's
// authorized_keys on a host, once. It runs with the operator's key, so a host
// is only ever opened to the cluster by someone who could already reach it,
// and only the hosts of this cluster are: the key is generated per cluster.
func (p *Provider) authorizeClusterKey(ip, publicKey string) error {
	script, err := authorizedKeysScript(true, userHome(p.config.SSHUser), p.config.SSHUser, publicKey)
	if err != nil {
		return fmt.Errorf("on %s: %w", ip, err)
	}
	if out, err := p.run(ip, script, time.Minute); err != nil {
		return fmt.Errorf("authorising the cluster key on %s: %w (output: %s)", ip, err, provider.LastLines(out, 5))
	}
	return nil
}

// revokeClusterKey removes the cluster's public key from the SSH user's
// authorized_keys on a host, leaving every other line as it was.
func (p *Provider) revokeClusterKey(ip, publicKey string) error {
	script, err := authorizedKeysScript(false, userHome(p.config.SSHUser), p.config.SSHUser, publicKey)
	if err != nil {
		return fmt.Errorf("on %s: %w", ip, err)
	}
	if out, err := p.run(ip, script, time.Minute); err != nil {
		return fmt.Errorf("revoking the cluster key on %s: %w (output: %s)", ip, err, provider.LastLines(out, 5))
	}
	return nil
}

// userHome is the shell expression for an account's home directory on a host.
func userHome(user string) string {
	return fmt.Sprintf("$(getent passwd %s | cut -d: -f6)", user)
}

// authorizedKeysScript adds (add=true) or removes one public key line in
// <home>/.ssh/authorized_keys, leaving every other line as it was. Adding is
// idempotent; owner, when set, keeps the file and directory the account's
// (the script runs under sudo). The key is refused before it reaches a shell
// command unless it is a single line with no quote.
func authorizedKeysScript(add bool, home, owner, publicKey string) (string, error) {
	key := strings.TrimSpace(publicKey)
	if key == "" || strings.ContainsAny(key, "'\n") {
		return "", fmt.Errorf("refusing a malformed cluster key")
	}
	chown := ""
	if owner != "" {
		chown = fmt.Sprintf(` && chown %[1]s "$h/.ssh" "$f"`, owner)
	}
	if add {
		return fmt.Sprintf(`h=%[1]s && [ -n "$h" ] && f="$h/.ssh/authorized_keys" && mkdir -p "$h/.ssh" && chmod 700 "$h/.ssh" && touch "$f" && chmod 600 "$f"%[3]s && { grep -qxF '%[2]s' "$f" || echo '%[2]s' >> "$f"; }`, home, key, chown), nil
	}
	return fmt.Sprintf(`h=%[1]s && f="$h/.ssh/authorized_keys" && [ -f "$f" ] || exit 0; grep -vxF '%[2]s' "$f" > "$f.adhar"; cat "$f.adhar" > "$f" && rm -f "$f.adhar"`, home, key), nil
}

// run executes a command on a host via the shared SSH helper (which wraps the
// command in sudo when the user is not root).
func (p *Provider) run(ip, command string, timeout time.Duration) (string, error) {
	if p.runner != nil {
		return p.runner(ip, command, timeout)
	}
	signer, err := p.sshSigner()
	if err != nil {
		return "", err
	}
	return provider.SSHRun(signer, p.config.SSHUser, ip, command, timeout)
}

// Authenticate validates SSH connectivity to every configured host.
func (p *Provider) Authenticate(ctx context.Context, credentials *types.Credentials) error {
	for _, ip := range p.allIPs() {
		out, err := p.run(ip, "echo connection-ok", 30*time.Second)
		if err != nil {
			return fmt.Errorf("failed to connect to host %s as %s: %w", ip, p.config.SSHUser, err)
		}
		if !strings.Contains(out, "connection-ok") {
			return fmt.Errorf("unexpected output from host %s", ip)
		}
	}
	return nil
}

// ValidatePermissions checks that we get root on every host (directly, or via
// passwordless sudo — SSHRun wraps commands in sudo for non-root users).
func (p *Provider) ValidatePermissions(ctx context.Context) error {
	for _, ip := range p.allIPs() {
		out, err := p.run(ip, "id -u", 30*time.Second)
		if err != nil {
			return fmt.Errorf("root access check failed on host %s (is passwordless sudo configured for %s?): %w", ip, p.config.SSHUser, err)
		}
		if strings.TrimSpace(out) != "0" {
			return fmt.Errorf("commands on host %s do not run as root (got uid %s); configure passwordless sudo for %s", ip, strings.TrimSpace(out), p.config.SSHUser)
		}
	}
	return nil
}

// prepareHost runs the shared kubeadm node-preparation script on a host. The
// hosts are not cloud VMs with user-data, so the script is uploaded (base64
// over SSH stdin-free) and executed directly; the completion marker makes it
// idempotent.
func (p *Provider) prepareHost(ip, k8sMinor string) error {
	script := provider.KubeadmNodePrepScript(k8sMinor)
	encoded := base64.StdEncoding.EncodeToString([]byte(script))
	cmd := fmt.Sprintf(
		"test -f %[1]s || { echo %[2]s | base64 -d >/tmp/adhar-node-prep.sh && bash /tmp/adhar-node-prep.sh; }",
		provider.KubeadmCloudInitMarker, encoded)
	if out, err := p.run(ip, cmd, nodePrepTimeout); err != nil {
		return fmt.Errorf("node preparation failed on %s: %w (output: %s)", ip, err, provider.LastLines(out, 15))
	}
	return nil
}

// CreateCluster bootstraps Kubernetes with kubeadm on the configured hosts:
// node preparation on every host, kubeadm init on the master, kubeadm join on
// every worker. All steps are idempotent, so a failed run can be retried.
func (p *Provider) CreateCluster(ctx context.Context, spec *types.ClusterSpec) (*types.Cluster, error) {
	if spec.Provider != "custom" {
		return nil, fmt.Errorf("provider mismatch: expected custom, got %s", spec.Provider)
	}
	if err := p.checkSpecControlPlanes(spec); err != nil {
		return nil, err
	}

	signer, err := p.sshSigner()
	if err != nil {
		return nil, err
	}

	masterIP := p.masterIP()
	log.Printf("Bootstrapping Kubernetes with kubeadm on user-supplied hosts: %d control plane(s) from %s, %d worker(s)", len(p.config.MasterIPs), masterIP, len(p.config.WorkerIPs))

	// The cluster's own key, authorised on every host, so the adhar-controlplane
	// autoscaler can join and retire them without the operator's key.
	_, clusterPub, err := provider.EnsureClusterSSHKey(spec.Name)
	if err != nil {
		return nil, err
	}

	k8sMinor := provider.K8sMinorFromVersion(spec.Version)
	for _, ip := range p.allIPs() {
		log.Printf("Preparing host %s (containerd + kubeadm %s)", ip, k8sMinor)
		if err := p.authorizeClusterKey(ip, clusterPub); err != nil {
			return nil, err
		}
		if err := p.prepareHost(ip, k8sMinor); err != nil {
			return nil, err
		}
	}

	var joinCmd string
	if p.endpointMode() {
		// Behind the operator's load balancer or virtual IP: every control
		// plane initialised or joined, and the join command names the endpoint.
		if joinCmd, err = p.bootstrapControlPlanes(ctx, signer, spec); err != nil {
			return nil, err
		}
	} else {
		// Node names are decided from what the control plane already lists: a
		// fresh cluster (nothing to list yet) takes simple names, one built
		// before them keeps its hostnames (hostNodeNames).
		masterNode, _ := hostNodeNames(spec.Name, masterIP, nil, provider.KubeadmJoinedNodes(signer, p.config.SSHUser, masterIP))
		joinCmd, err = provider.KubeadmInitMaster(signer, p.config.SSHUser, masterIP, masterIP, provider.PodCIDROrDefault(spec), spec.ControlPlane.APIServer.ExtraArgs, masterNode)
		if err != nil {
			return nil, err
		}
	}

	joined := provider.KubeadmJoinedNodes(signer, p.config.SSHUser, masterIP)
	_, workerNodes := hostNodeNames(spec.Name, masterIP, p.config.WorkerIPs, joined)
	for _, ip := range p.config.WorkerIPs {
		if joined.Has("", ip) {
			log.Printf("Worker %s is already part of the cluster; skipping join", ip)
			continue
		}
		if err := provider.KubeadmJoinWorker(signer, p.config.SSHUser, ip, joinCmd, workerNodes[ip]); err != nil {
			return nil, fmt.Errorf("worker %s: %w", ip, err)
		}
	}

	if err := p.installCloudIntegration(signer, masterIP); err != nil {
		return nil, err
	}

	// Record the name so later commands can find this cluster by it (see
	// clusterNameMarker). Best effort: the cluster is up either way.
	if clusterNameRe.MatchString(spec.Name) {
		if out, err := p.run(masterIP, fmt.Sprintf("printf '%%s' %s > %s", spec.Name, clusterNameMarker), 30*time.Second); err != nil {
			log.Printf("Warning: could not record the cluster name on %s: %v (%s)", masterIP, err, provider.LastLines(out, 3))
		}
	} else {
		log.Printf("Warning: cluster name %q is not a DNS label; not recording it on the host", spec.Name)
	}

	cluster := &types.Cluster{
		ID:        fmt.Sprintf("custom-%s", spec.Name),
		Name:      spec.Name,
		Provider:  "custom",
		Region:    "on-premises",
		Version:   k8sMinor,
		Status:    types.ClusterStatusRunning,
		Endpoint:  p.apiEndpointURL(),
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		Metadata: map[string]interface{}{
			"mode":          "byo-kubeadm",
			"masterIP":      masterIP,
			"controlPlanes": len(p.config.MasterIPs),
			"workerNodes":   len(p.config.WorkerIPs),
		},
	}

	log.Printf("Cluster %q is up: API %s (%d workers). Nodes stay NotReady until the platform bootstrap installs Cilium.", spec.Name, cluster.Endpoint, len(p.config.WorkerIPs))
	return cluster, nil
}

// hostResetCommand removes Kubernetes from one host: the shared safe reset
// (provider.KubeadmResetCommand — it never waits on a stopped Cilium agent),
// then the marker naming the cluster this host belonged to.
func hostResetCommand() string {
	return provider.KubeadmResetCommand() + " && rm -f " + clusterNameMarker
}

// DeleteCluster removes Kubernetes from every host with `kubeadm reset`. The
// machines are user-supplied and are never deleted. Firewall/iptables rules are
// deliberately left untouched.
//
// Workers are reset together; the control planes then leave one at a time,
// youngest first, the first control plane last, so etcd keeps quorum while
// members leave. A host whose reset fails is NAMED in the returned error: it
// still has a kubelet config and a cluster's certificates, and `adhar down`
// must not report the cluster as removed from it.
func (p *Provider) DeleteCluster(ctx context.Context, clusterID string) error {
	name := extractClusterName(clusterID)
	log.Printf("Removing Kubernetes from the hosts of cluster %q (the machines themselves are kept)", name)

	resetCmd := hostResetCommand()
	// The cluster's own key was mirrored into the cluster; with the cluster
	// gone it must stop opening the hosts. Read before the resets: revoking it
	// is the last thing done on each host.
	clusterKey, keyErr := clusterKeySigner(name)
	var (
		mu     sync.Mutex
		failed []string
	)
	leave := func(ip string) {
		if out, err := p.run(ip, resetCmd, 10*time.Minute); err != nil {
			log.Printf("Warning: kubeadm reset on host %s failed: %v (%s)", ip, err, provider.LastLines(out, 5))
			mu.Lock()
			failed = append(failed, ip)
			mu.Unlock()
		}
		if keyErr == nil {
			if err := p.revokeClusterKey(ip, string(ssh.MarshalAuthorizedKey(clusterKey.PublicKey()))); err != nil {
				log.Printf("Warning: %v", err)
			}
		}
	}
	order := p.teardownOrder()
	var workers sync.WaitGroup
	for _, ip := range order[:len(p.config.WorkerIPs)] {
		workers.Add(1)
		go func(ip string) {
			defer workers.Done()
			leave(ip)
		}(ip)
	}
	workers.Wait()
	for _, ip := range order[len(p.config.WorkerIPs):] {
		leave(ip)
	}
	if keyErr != nil {
		log.Printf("Warning: the cluster's SSH key is not on this machine (%v); its line stays in %s's authorized_keys on the hosts — remove the one commented \"adhar cluster %s\"", keyErr, p.config.SSHUser, name)
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		return fmt.Errorf("kubeadm reset did not finish on %d host(s) of cluster %q: %s — they still hold its kubelet configuration and certificates; run `sudo kubeadm reset -f` on each, or `adhar down` again", len(failed), name, strings.Join(failed, ", "))
	}
	log.Printf("Cluster %q removed from hosts", name)
	return nil
}

// UpdateCluster supports in-place version upgrades; the host set is fixed by
// configuration and cannot be changed here.
func (p *Provider) UpdateCluster(ctx context.Context, clusterID string, spec *types.ClusterSpec) error {
	for _, ng := range spec.NodeGroups {
		if ng.Replicas != len(p.config.WorkerIPs) {
			return fmt.Errorf("the custom provider cannot scale node groups: the hosts are user-supplied; update workerIPs in the provider configuration and re-run cluster creation to join new hosts")
		}
	}
	if spec.Version != "" {
		return p.UpgradeCluster(ctx, clusterID, spec.Version)
	}
	return nil
}

// GetCluster reports the cluster as seen from the control-plane host.
func (p *Provider) GetCluster(ctx context.Context, clusterID string) (*types.Cluster, error) {
	name := extractClusterName(clusterID)
	masterIP := p.masterIP()

	out, err := p.run(masterIP, "kubectl --kubeconfig /etc/kubernetes/admin.conf get nodes --no-headers", 2*time.Minute)
	if err != nil {
		return nil, fmt.Errorf("cluster %s not accessible on %s: %w", name, masterIP, err)
	}

	nodeCount, readyCount, version := parseNodeLines(out)

	return &types.Cluster{
		ID:        clusterID,
		Name:      name,
		Provider:  "custom",
		Region:    "on-premises",
		Version:   version,
		Status:    types.ClusterStatusRunning,
		Endpoint:  p.apiEndpointURL(),
		UpdatedAt: time.Now(),
		Metadata: map[string]interface{}{
			"mode":       "byo-kubeadm",
			"masterIP":   masterIP,
			"nodeCount":  nodeCount,
			"readyNodes": readyCount,
		},
	}, nil
}

// parseNodeLines parses `kubectl get nodes --no-headers` output
// (NAME STATUS ROLES AGE VERSION) into totals and the server version.
func parseNodeLines(out string) (nodeCount, readyCount int, version string) {
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		nodeCount++
		if fields[1] == "Ready" {
			readyCount++
		}
		if version == "" && len(fields) >= 5 {
			version = fields[4]
		}
	}
	return nodeCount, readyCount, version
}

// ListClusters reports the single cluster on the configured hosts, when the
// control plane has been initialized.
func (p *Provider) ListClusters(ctx context.Context) ([]*types.Cluster, error) {
	out, err := p.run(p.masterIP(), "test -f /etc/kubernetes/admin.conf && echo initialized", 30*time.Second)
	if err != nil || !strings.Contains(out, "initialized") {
		return []*types.Cluster{}, nil
	}

	// Report the cluster under the name it was created with, so lookups by name
	// (adhar down, cluster scale/upgrade) find it.
	marker, _ := p.run(p.masterIP(), "cat "+clusterNameMarker+" 2>/dev/null || true", 30*time.Second)
	cluster, err := p.GetCluster(ctx, fmt.Sprintf("custom-%s", clusterNameFromMarker(marker)))
	if err != nil {
		return []*types.Cluster{}, nil
	}
	return []*types.Cluster{cluster}, nil
}

// GetKubeconfig fetches the admin kubeconfig from a control-plane host (the
// first that answers) and rewrites loopback endpoints to its IP. Behind a
// controlPlaneEndpoint it already names the endpoint.
func (p *Provider) GetKubeconfig(ctx context.Context, clusterID string) (string, error) {
	signer, err := p.sshSigner()
	if err != nil {
		return "", err
	}
	return p.adminKubeconfig(signer)
}

// AddNodeGroup is not supported: the hosts are user-supplied.
func (p *Provider) AddNodeGroup(ctx context.Context, clusterID string, nodeGroup *types.NodeGroupSpec) (*types.NodeGroup, error) {
	return nil, fmt.Errorf("the custom provider cannot add node groups: add the new host IPs to workerIPs in the provider configuration and re-run cluster creation to join them")
}

// RemoveNodeGroup is not supported: the hosts are user-supplied.
func (p *Provider) RemoveNodeGroup(ctx context.Context, clusterID string, nodeGroupName string) error {
	return fmt.Errorf("the custom provider cannot remove node groups: drain the nodes, run `kubeadm reset` on them, and remove their IPs from workerIPs")
}

// ScaleNodeGroup joins or retires hosts from the configured workerIPs so
// that the first `replicas` of them are cluster members: hosts are
// user-supplied, so scaling never creates or deletes machines — it moves the
// boundary within the list (the same drain-then-remove lifecycle every cloud
// provider uses, via the shared kubeadm helpers).
func (p *Provider) ScaleNodeGroup(ctx context.Context, clusterID string, nodeGroupName string, replicas int) error {
	if nodeGroupName != "workers" {
		return fmt.Errorf("node group %s not found (the custom provider has a single %q group from workerIPs)", nodeGroupName, "workers")
	}
	if replicas < 0 || replicas > len(p.config.WorkerIPs) {
		return fmt.Errorf("cannot scale to %d workers: workerIPs lists %d host(s); add hosts to workerIPs in the provider configuration first", replicas, len(p.config.WorkerIPs))
	}
	signer, err := p.sshSigner()
	if err != nil {
		return err
	}
	masterIP := p.masterIP()
	joined := provider.KubeadmJoinedNodes(signer, p.config.SSHUser, masterIP)
	_, workerNodes := hostNodeNames(extractClusterName(clusterID), masterIP, p.config.WorkerIPs[:replicas], joined)

	var joinCmd string
	for _, ip := range p.config.WorkerIPs[:replicas] {
		if joined.Has("", ip) {
			continue
		}
		if joinCmd == "" {
			out, err := p.run(masterIP, "kubeadm version -o short", 2*time.Minute)
			if err != nil {
				return fmt.Errorf("reading the control plane's kubeadm version: %w", err)
			}
			if err := p.prepareHost(ip, provider.K8sMinorFromVersion(strings.TrimSpace(out))); err != nil {
				return err
			}
			joinCmd, err = provider.JoinCommand(signer, p.config.SSHUser, masterIP)
			if err != nil {
				return err
			}
		} else if err := p.prepareHost(ip, ""); err != nil {
			return err
		}
		// A host added to workerIPs after creation has never seen the cluster
		// key; open it to the cluster while whoever is joining it can reach it.
		if key, err := clusterKeySigner(extractClusterName(clusterID)); err == nil {
			if err := p.authorizeClusterKey(ip, string(ssh.MarshalAuthorizedKey(key.PublicKey()))); err != nil {
				return err
			}
		}
		log.Printf("Joining host %s to cluster %s", ip, clusterID)
		if err := provider.KubeadmJoinWorker(signer, p.config.SSHUser, ip, joinCmd, workerNodes[ip]); err != nil {
			return fmt.Errorf("worker %s: %w", ip, err)
		}
	}
	for _, ip := range p.config.WorkerIPs[replicas:] {
		if !joined.Has("", ip) {
			continue
		}
		nodeName := provider.NodeNameForIP(signer, p.config.SSHUser, masterIP, ip)
		if nodeName == "" {
			log.Printf("Warning: no node registered for host %s; skipping retire", ip)
			continue
		}
		log.Printf("Retiring host %s (node %s) from cluster %s", ip, nodeName, clusterID)
		if err := provider.RetireWorker(signer, p.config.SSHUser, masterIP, nodeName); err != nil {
			return err
		}
		if out, err := p.run(ip, hostResetCommand(), 10*time.Minute); err != nil {
			log.Printf("Warning: kubeadm reset on %s failed: %v (output: %s)", ip, err, provider.LastLines(out, 5))
		}
	}
	return nil
}

// GetNodeGroup reports the single configured worker group: its replicas are
// the workerIPs hosts currently registered as nodes.
func (p *Provider) GetNodeGroup(ctx context.Context, clusterID string, nodeGroupName string) (*types.NodeGroup, error) {
	if nodeGroupName != "workers" {
		return nil, fmt.Errorf("node group %s not found (the custom provider has a single %q group from workerIPs)", nodeGroupName, "workers")
	}
	replicas := len(p.config.WorkerIPs)
	if signer, err := p.sshSigner(); err == nil {
		joined := provider.KubeadmJoinedNodes(signer, p.config.SSHUser, p.masterIP())
		if len(joined.Addresses) > 0 {
			replicas = 0
			for _, ip := range p.config.WorkerIPs {
				if joined.Has("", ip) {
					replicas++
				}
			}
		}
	}
	return &types.NodeGroup{
		Name:         "workers",
		Replicas:     replicas,
		InstanceType: "byo-host",
		Status:       types.NodeGroupStatusReady,
		UpdatedAt:    time.Now(),
	}, nil
}

// ListNodeGroups reports the single configured worker group.
func (p *Provider) ListNodeGroups(ctx context.Context, clusterID string) ([]*types.NodeGroup, error) {
	group, err := p.GetNodeGroup(ctx, clusterID, "workers")
	if err != nil {
		return nil, err
	}
	return []*types.NodeGroup{group}, nil
}

// CreateVPC is not supported: networking of user-supplied hosts is managed by the user.
func (p *Provider) CreateVPC(ctx context.Context, spec *types.VPCSpec) (*types.VPC, error) {
	return nil, fmt.Errorf("not supported for the custom provider: networking of user-supplied hosts is managed by the user")
}

// DeleteVPC is not supported: networking of user-supplied hosts is managed by the user.
func (p *Provider) DeleteVPC(ctx context.Context, vpcID string) error {
	return fmt.Errorf("not supported for the custom provider: networking of user-supplied hosts is managed by the user")
}

// GetVPC is not supported: networking of user-supplied hosts is managed by the user.
func (p *Provider) GetVPC(ctx context.Context, vpcID string) (*types.VPC, error) {
	return nil, fmt.Errorf("not supported for the custom provider: networking of user-supplied hosts is managed by the user")
}

// CreateLoadBalancer is not supported: load balancing for user-supplied hosts is managed by the user.
func (p *Provider) CreateLoadBalancer(ctx context.Context, spec *types.LoadBalancerSpec) (*types.LoadBalancer, error) {
	return nil, fmt.Errorf("not supported for the custom provider: load balancing for user-supplied hosts is managed by the user")
}

// DeleteLoadBalancer is not supported: load balancing for user-supplied hosts is managed by the user.
func (p *Provider) DeleteLoadBalancer(ctx context.Context, lbID string) error {
	return fmt.Errorf("not supported for the custom provider: load balancing for user-supplied hosts is managed by the user")
}

// GetLoadBalancer is not supported: load balancing for user-supplied hosts is managed by the user.
func (p *Provider) GetLoadBalancer(ctx context.Context, lbID string) (*types.LoadBalancer, error) {
	return nil, fmt.Errorf("not supported for the custom provider: load balancing for user-supplied hosts is managed by the user")
}

// CreateStorage is not supported: storage for user-supplied hosts is managed by the user.
func (p *Provider) CreateStorage(ctx context.Context, spec *types.StorageSpec) (*types.Storage, error) {
	return nil, fmt.Errorf("not supported for the custom provider: storage for user-supplied hosts is managed by the user")
}

// DeleteStorage is not supported: storage for user-supplied hosts is managed by the user.
func (p *Provider) DeleteStorage(ctx context.Context, storageID string) error {
	return fmt.Errorf("not supported for the custom provider: storage for user-supplied hosts is managed by the user")
}

// GetStorage is not supported: storage for user-supplied hosts is managed by the user.
func (p *Provider) GetStorage(ctx context.Context, storageID string) (*types.Storage, error) {
	return nil, fmt.Errorf("not supported for the custom provider: storage for user-supplied hosts is managed by the user")
}

// UpgradeCluster performs an in-place kubeadm upgrade: the first control
// plane (`kubeadm upgrade apply`), every other control plane one at a time
// (`kubeadm upgrade node`), then every worker.
func (p *Provider) UpgradeCluster(ctx context.Context, clusterID string, version string) error {
	v := strings.TrimPrefix(strings.TrimSpace(version), "v")
	if strings.Count(v, ".") < 2 {
		return fmt.Errorf("a full target version is required for kubeadm upgrades (e.g. 1.34.2), got %q", version)
	}

	signer, err := p.sshSigner()
	if err != nil {
		return err
	}
	log.Printf("Upgrading cluster %s to %s via kubeadm", extractClusterName(clusterID), version)
	if err := kubeadmUpgradeCluster(ctx, signer, p.config.SSHUser, p.masterIP(), p.config.WorkerIPs, version, p.config.MasterIPs[1:]...); err != nil {
		return fmt.Errorf("kubeadm upgrade failed: %w", err)
	}
	log.Printf("Successfully upgraded cluster %s to %s", extractClusterName(clusterID), version)
	return nil
}

// kubeadmUpgradeCluster is provider.KubeadmUpgradeCluster (a variable for tests).
var kubeadmUpgradeCluster = provider.KubeadmUpgradeCluster

// BackupCluster is not implemented for bring-your-own hosts.
func (p *Provider) BackupCluster(ctx context.Context, clusterID string) (*types.Backup, error) {
	return nil, fmt.Errorf("not implemented")
}

// RestoreCluster is not implemented for bring-your-own hosts.
func (p *Provider) RestoreCluster(ctx context.Context, backupID string, targetClusterID string) error {
	return fmt.Errorf("not implemented")
}

// GetClusterHealth summarizes real node health as reported by the API server
// on the control-plane host.
func (p *Provider) GetClusterHealth(ctx context.Context, clusterID string) (*types.HealthStatus, error) {
	masterIP := p.masterIP()
	components := map[string]types.ComponentHealth{}

	out, err := p.run(masterIP, "kubectl --kubeconfig /etc/kubernetes/admin.conf get nodes --no-headers", 2*time.Minute)
	if err != nil {
		components["api-server"] = types.ComponentHealth{
			Status:  "unhealthy",
			Message: fmt.Sprintf("API server on %s not reachable: %v", masterIP, err),
		}
		return &types.HealthStatus{Status: "unhealthy", Components: components, LastCheck: time.Now()}, nil
	}
	components["api-server"] = types.ComponentHealth{Status: "healthy", Message: "API server is answering"}

	nodeCount, readyCount, _ := parseNodeLines(out)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name, status := fields[0], fields[1]
		if status == "Ready" {
			components["node/"+name] = types.ComponentHealth{Status: "healthy", Message: "Ready"}
		} else {
			components["node/"+name] = types.ComponentHealth{
				Status:  "unhealthy",
				Message: fmt.Sprintf("%s (NotReady is expected until the platform bootstrap installs Cilium)", status),
			}
		}
	}

	status := "healthy"
	if readyCount < nodeCount || nodeCount == 0 {
		status = "unhealthy"
	}
	components["nodes"] = types.ComponentHealth{
		Status:  status,
		Message: fmt.Sprintf("%d/%d nodes Ready", readyCount, nodeCount),
	}

	return &types.HealthStatus{Status: status, Components: components, LastCheck: time.Now()}, nil
}

// GetClusterMetrics is not implemented for bring-your-own hosts.
func (p *Provider) GetClusterMetrics(ctx context.Context, clusterID string) (*types.Metrics, error) {
	return nil, fmt.Errorf("not implemented")
}

// InstallAddon is not supported: platform packages are deployed by the adhar
// GitOps bootstrap (ArgoCD), not by the provider.
func (p *Provider) InstallAddon(ctx context.Context, clusterID string, addonName string, config map[string]interface{}) error {
	return fmt.Errorf("not supported for the custom provider: platform packages are deployed by the adhar GitOps bootstrap")
}

// UninstallAddon is not supported: platform packages are deployed by the adhar
// GitOps bootstrap (ArgoCD), not by the provider.
func (p *Provider) UninstallAddon(ctx context.Context, clusterID string, addonName string) error {
	return fmt.Errorf("not supported for the custom provider: platform packages are deployed by the adhar GitOps bootstrap")
}

// ListAddons is not supported: platform packages are deployed by the adhar
// GitOps bootstrap (ArgoCD), not by the provider.
func (p *Provider) ListAddons(ctx context.Context, clusterID string) ([]string, error) {
	return nil, fmt.Errorf("not supported for the custom provider: platform packages are deployed by the adhar GitOps bootstrap")
}

// GetClusterCost reports zero: the infrastructure is user-owned.
func (p *Provider) GetClusterCost(ctx context.Context, clusterID string) (float64, error) {
	return 0.0, nil
}

// GetCostBreakdown reports zero: the infrastructure is user-owned.
func (p *Provider) GetCostBreakdown(ctx context.Context, clusterID string) (map[string]float64, error) {
	return map[string]float64{"infrastructure": 0.0}, nil
}

// InvestigateCluster is not implemented for the custom provider.
func (p *Provider) InvestigateCluster(ctx context.Context, clusterID string) error {
	return fmt.Errorf("cluster investigation not yet implemented for Custom provider")
}

// extractClusterName strips the "custom-" ID prefix.
func extractClusterName(clusterID string) string {
	return strings.TrimPrefix(clusterID, "custom-")
}

// GatewayAddresses returns the hosts the platform edge is reachable on: the
// machines the operator gave us. There is no cloud API and no load balancer
// here, so the Cilium Gateway runs in host-network mode and Envoy binds
// :80/:443 on each of these addresses (see
// provider.GatewayHostNetworkRequired). external-dns publishes them.
//
// Every host is returned, control plane included: the Envoy DaemonSet runs on
// each node, so each address answers. If the machines sit behind a NAT or a
// load balancer of your own, set edgeAddresses to the addresses the internet
// reaches them on: a private host address in a public zone is a record that
// resolves and never connects (external-dns refuses RFC 1918 targets anyway).
func (p *Provider) GatewayAddresses(_ context.Context, _ string) ([]string, error) {
	if len(p.config.EdgeAddresses) > 0 {
		return append([]string{}, p.config.EdgeAddresses...), nil
	}
	addresses := append([]string{}, p.config.MasterIPs...)
	addresses = append(addresses, p.config.WorkerIPs...)
	if len(addresses) == 0 {
		addresses = append(addresses, p.config.NodeIPs...)
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("no hosts are configured, so the platform edge has no address")
	}
	return addresses, nil
}

// CompleteExistingCluster runs on every `adhar up` that finds the cluster
// already built, where CreateCluster does not run. It authorises the cluster's
// own SSH key on the listed hosts, so a cluster created before the key existed
// — or a host whose authorized_keys was rewritten — becomes reachable for the
// node autoscaler on the next `adhar up` (live, Civo hosts, 2026-12-15: the
// re-run skipped creation and the key was never authorised). An unreachable
// host is reported, not fatal: the platform is up either way, and only scaling
// to that host needs the key.
func (p *Provider) CompleteExistingCluster(ctx context.Context, spec *types.ClusterSpec, cluster *types.Cluster) error {
	name := ""
	if cluster != nil {
		name = cluster.Name
	}
	if name == "" && spec != nil {
		name = spec.Name
	}
	if !clusterNameRe.MatchString(name) {
		return fmt.Errorf("cluster name %q is not a DNS label; cannot key its SSH identity", name)
	}
	_, pub, err := provider.EnsureClusterSSHKey(name)
	if err != nil {
		return err
	}
	var unreachable []string
	for _, ip := range p.allIPs() {
		if err := p.authorizeClusterKey(ip, pub); err != nil {
			log.Printf("Warning: %v", err)
			unreachable = append(unreachable, ip)
		}
	}
	if len(unreachable) > 0 {
		log.Printf("Warning: the cluster's SSH key is not authorised on %s; the node autoscaler cannot join or retire them until a later `adhar up` reaches them", strings.Join(unreachable, ", "))
	}
	return nil
}

var _ provider.ExistingClusterCompleter = (*Provider)(nil)
