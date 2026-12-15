package civo

// Self-managed ("compute") cluster mode: provision raw Civo instances and
// bootstrap Kubernetes on them with kubeadm, mirroring the platform's Kind
// flow — containerd runtime, kube-proxy skipped (Cilium installed by the
// adhar bootstrap replaces it), and no CNI preinstalled. Nodes therefore stay
// NotReady until the platform bootstrap installs Cilium; the cluster is
// considered created once the API server answers.

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/civo/civogo"
	"golang.org/x/crypto/ssh"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

const (
	// computeClusterTagPrefix marks every instance belonging to a compute-mode
	// cluster; the per-cluster tag is computeClusterTagPrefix + name.
	computeClusterTagPrefix = "adhar-cluster-"
	computeMasterTag        = "adhar-role-master"
	computeWorkerTag        = "adhar-role-worker"

	// Civo Ubuntu images log in as the "civo" user (civogo.DefaultInstanceUser);
	// the shared SSHRun wraps commands in sudo for non-root users.
	computeSSHUser = civogo.DefaultInstanceUser

	// Ubuntu 22.04 disk image name in Civo's catalogue.
	computeDiskImage = "ubuntu-jammy"

	// civoInstanceActive is the Civo instance state in which an instance has an
	// address and answers.
	civoInstanceActive = "ACTIVE"
)

// computeClusterName normalizes a cluster ID/name for compute-mode resources.
func computeClusterName(name string) string {
	return strings.TrimPrefix(name, computeClusterTagPrefix)
}

func computeClusterTag(name string) string {
	return computeClusterTagPrefix + computeClusterName(name)
}

// ensureComputeSSHKey loads/creates the per-cluster keypair and makes sure the
// public key is registered with Civo so new instances accept it.
func (p *Provider) ensureComputeSSHKey(clusterName string) (string, ssh.Signer, error) {
	signer, pubKey, err := provider.EnsureClusterSSHKey(clusterName)
	if err != nil {
		return "", nil, err
	}

	keyName := "adhar-" + clusterName

	// Reuse the registered key ONLY when it is the key we hold locally.
	//
	// Matching on name alone (as this did) breaks after a teardown whose key
	// delete failed, or a lost state directory: the next `adhar up` generates a
	// fresh keypair while the old key of the same name is still registered, the
	// instances trust a key nobody has, and every SSH step times out after
	// 15 minutes on instances that are already billing. DigitalOcean had the
	// same defect (do/compute.go ensureComputeSSHKey).
	keys, err := p.client.ListSSHKeys()
	if err != nil {
		log.Printf("listing Civo SSH keys failed (%v); attempting to register %s", err, keyName)
	}
	for _, k := range keys {
		if k.Name != keyName {
			continue
		}
		if civoSSHKeyMatches(k, signer.PublicKey()) {
			return k.ID, signer, nil
		}
		log.Printf("Civo SSH key %q (id %s) does not match the local private key; replacing it", keyName, k.ID)
		if _, err := p.client.DeleteSSHKey(k.ID); err != nil {
			return "", nil, fmt.Errorf("replacing stale Civo SSH key %q (id %s): %w", keyName, k.ID, err)
		}
		break
	}

	resp, err := p.client.NewSSHKey(keyName, pubKey)
	if err != nil {
		return "", nil, fmt.Errorf("failed to register SSH key with Civo: %w", err)
	}
	return resp.ID, signer, nil
}

// civoSSHKeyMatches reports whether a registered key is the local one, by its
// public key when Civo returns it, else by fingerprint (SHA256 or legacy MD5).
// A key that carries neither cannot be shown to match, so it is replaced.
func civoSSHKeyMatches(k civogo.SSHKey, local ssh.PublicKey) bool {
	if strings.TrimSpace(k.PublicKey) != "" {
		registered, _, _, _, err := ssh.ParseAuthorizedKey([]byte(k.PublicKey))
		return err == nil && bytes.Equal(registered.Marshal(), local.Marshal())
	}
	fp := strings.TrimSpace(k.Fingerprint)
	if fp == "" {
		return false
	}
	return fp == ssh.FingerprintSHA256(local) ||
		strings.TrimPrefix(fp, "MD5:") == strings.TrimPrefix(ssh.FingerprintLegacyMD5(local), "MD5:")
}

// computeNetworkLabel is the label the platform's own network carries: the
// per-cluster convention, unless the operator named one.
//
// It exists because CREATE and TEARDOWN disagreed. Create preferred
// config.NetworkLabel and fell back to the convention; teardown only ever matched
// the convention. Every shipped Civo example sets `network_label`, so the network
// was created as (say) "adhar-network", teardown looked for "adhar-adhar-net",
// found nothing, and left the network behind on every single run — silently, while
// the confirmation prompt promised to delete "instances, volumes, load balancers,
// firewall, network and SSH key". Civo accounts cap networks (10 here), so the
// leak eventually blocks new clusters.
//
// Both paths now call this, which is the only way they stay in agreement.
func (p *Provider) computeNetworkLabel(clusterName string) string {
	if p.config.NetworkLabel != "" {
		return p.config.NetworkLabel
	}
	return fmt.Sprintf("adhar-%s-net", clusterName)
}

// ensureComputeNetwork returns the network ID to place the cluster in: an
// explicitly configured network, or a per-cluster network created on demand.
func (p *Provider) ensureComputeNetwork(clusterName string) (string, error) {
	if p.config.NetworkID != "" {
		return p.config.NetworkID, nil
	}

	label := p.computeNetworkLabel(clusterName)

	if networks, err := p.client.ListNetworks(); err == nil {
		for _, n := range networks {
			if n.Label == label {
				return n.ID, nil
			}
		}
	}

	network, err := p.client.NewNetwork(label)
	if err != nil {
		return "", fmt.Errorf("failed to create network %s: %w", label, err)
	}
	return network.ID, nil
}

// userInstanceTags are the configuration's tags (config.tags) an instance
// carries beside the platform's own. A tag in the platform's namespace is
// dropped: `adhar-cluster-<name>` and `adhar-role-*` are how a cluster finds
// its instances, so a configured one would enrol the instance into another
// cluster, or make a worker read as the control plane.
func (p *Provider) userInstanceTags() []string {
	var out []string
	for _, t := range p.config.Tags {
		t = strings.TrimSpace(t)
		if t == "" || strings.HasPrefix(t, computeClusterTagPrefix) || strings.HasPrefix(t, "adhar-role-") {
			continue
		}
		out = append(out, t)
	}
	return out
}

// userFirewallRules are the configuration's own rules (config.firewall_rules),
// added to the cluster firewall beside the platform's. Each is reconciled by
// its label like the built-in ones, so a rule without one is named by its
// content: two runs agree on it and it is created once.
func (p *Provider) userFirewallRules() []civogo.FirewallRuleConfig {
	var out []civogo.FirewallRuleConfig
	for _, r := range p.config.FirewallRules {
		var cidrs []string
		for _, c := range strings.Split(r.Cidr, ",") {
			if c = strings.TrimSpace(c); c != "" {
				cidrs = append(cidrs, c)
			}
		}
		if len(cidrs) == 0 {
			cidrs = []string{"0.0.0.0/0"}
		}
		dir := strings.ToLower(r.Direction)
		if dir == "" {
			dir = "ingress"
		}
		proto := strings.ToLower(r.Protocol)
		if proto == "" {
			proto = "tcp"
		}
		end := r.EndPort
		if end == "" {
			end = r.StartPort
		}
		label := r.Label
		if label == "" {
			label = fmt.Sprintf("user-%s-%s-%s-%s", dir, proto, r.StartPort, end)
		}
		out = append(out, civogo.FirewallRuleConfig{Direction: dir, Protocol: proto, StartPort: r.StartPort, EndPort: end, Cidr: cidrs, Label: label})
	}
	return out
}

// retiredComputeFirewallRules are rules earlier releases created and this one
// removes from an existing firewall, by label.
var retiredComputeFirewallRules = map[string]bool{
	"nodeports-tcp": true,
	"nodeports-udp": true,
}

// ensureComputeFirewall creates the cluster firewall on the given network:
// SSH + Kubernetes API + HTTP/HTTPS from anywhere, everything (ICMP included)
// between cluster members (network CIDR), all egress. The NodePort range is
// NOT public: see retiredComputeFirewallRules.
//
// 80 and 443 are open because compute mode reaches the platform edge on the
// NODES: there is no Civo CCM in this mode and therefore no load balancer, so
// the Cilium Gateway runs in host-network mode and Envoy binds those two ports
// in the node's own network namespace (see provider.GatewayHostNetworkRequired).
// Without these rules the first live bring-up produced a healthy platform whose
// every URL timed out (2026-10-06) — the firewall opened 22, 6443 and the
// node-port range only, and nothing in the output connected the two facts.
func (p *Provider) ensureComputeFirewall(clusterName, networkID string) (string, error) {
	fwName := fmt.Sprintf("adhar-%s-fw", clusterName)

	// An EXISTING firewall is reconciled, not accepted as-is. Returning early
	// here meant a cluster built before a rule was added never got it: the
	// gateway-http/gateway-https rules below would have reached new clusters
	// only, and `adhar up` on the cluster that needed them most — one already
	// built and unreachable — would have changed nothing.
	//
	// A failed listing is an error, never "no firewall": creating one on that
	// guess gives the cluster a second firewall of the same name, and the next
	// run reconciles whichever the API happens to list first.
	var fwID string
	fws, err := p.client.ListFirewalls()
	if err != nil {
		return "", fmt.Errorf("listing Civo firewalls to find %s: %w", fwName, err)
	}
	for _, fw := range fws {
		if fw.Name == fwName {
			fwID = fw.ID
			break
		}
	}

	if fwID == "" {
		// Create without Civo's default rules; explicit rules follow.
		noDefaults := false
		fw, err := p.client.NewFirewall(&civogo.FirewallConfig{
			Name:        fwName,
			Region:      p.config.Region,
			NetworkID:   networkID,
			CreateRules: &noDefaults,
		})
		if err != nil {
			return "", fmt.Errorf("failed to create firewall %s: %w", fwName, err)
		}
		fwID = fw.ID
	}

	// Intra-cluster traffic is scoped to the network CIDR (etcd, kubelet,
	// Cilium VXLAN/health, etc.); fall back to the private range when the API
	// does not report one.
	networkCIDR := "10.0.0.0/8"
	if network, err := p.client.GetNetwork(networkID); err == nil && network.CIDR != "" {
		networkCIDR = network.CIDR
	}

	anywhere := []string{"0.0.0.0/0"}
	rules := []civogo.FirewallRuleConfig{
		{Protocol: "tcp", StartPort: "22", EndPort: "22", Cidr: anywhere, Label: "ssh"},
		{Protocol: "tcp", StartPort: "6443", EndPort: "6443", Cidr: anywhere, Label: "kubernetes-api"},
		// The platform edge, served by the host-network Cilium Gateway.
		{Protocol: "tcp", StartPort: "80", EndPort: "80", Cidr: anywhere, Label: "gateway-http"},
		{Protocol: "tcp", StartPort: "443", EndPort: "443", Cidr: anywhere, Label: "gateway-https"},
		{Protocol: "tcp", StartPort: "1", EndPort: "65535", Cidr: []string{networkCIDR}, Label: "cluster-internal-tcp"},
		{Protocol: "udp", StartPort: "1", EndPort: "65535", Cidr: []string{networkCIDR}, Label: "cluster-internal-udp"},
		// Cilium's node health checks ping every other node; without ICMP
		// between members `cilium-health` reports them unreachable.
		{Protocol: "icmp", Cidr: []string{networkCIDR}, Label: "cluster-internal-icmp"},
		{Direction: "egress", Protocol: "tcp", StartPort: "1", EndPort: "65535", Cidr: anywhere, Label: "egress-tcp"},
		{Direction: "egress", Protocol: "udp", StartPort: "1", EndPort: "65535", Cidr: anywhere, Label: "egress-udp"},
		{Direction: "egress", Protocol: "icmp", Cidr: anywhere, Label: "egress-icmp"},
	}
	rules = append(rules, p.userFirewallRules()...)
	// Which rules this firewall already has, by label. Civo has no upsert, and
	// creating a duplicate rule is an error, so existing labels are skipped. A
	// failed listing stops here: guessing "none" re-creates every rule, and
	// Civo refuses the first duplicate.
	current, err := p.client.ListFirewallRules(fwID)
	if err != nil {
		return "", fmt.Errorf("listing the rules of Civo firewall %s: %w", fwName, err)
	}
	existing := map[string]bool{}
	for _, rule := range current {
		if retiredComputeFirewallRules[rule.Label] {
			// The NodePort range was open to the internet. The edge is the
			// host-network Gateway on 80/443, so no NodePort is meant to be
			// public — and every one becomes public anyway: live on Civo
			// (2026-12-14) that was Airbyte's unauthenticated connector
			// builder on :31089. A firewall built before this is closed here.
			if _, err := p.client.DeleteFirewallRule(fwID, rule.ID); err != nil && !civoNotFound(err) {
				return "", fmt.Errorf("removing retired rule %s from Civo firewall %s: %w", rule.Label, fwName, err)
			}
			continue
		}
		existing[rule.Label] = true
	}

	for i := range rules {
		if existing[rules[i].Label] {
			continue
		}
		rules[i].FirewallID = fwID
		rules[i].Region = p.config.Region
		rules[i].Action = "allow"
		if rules[i].Direction == "" {
			rules[i].Direction = "ingress"
		}
		if _, err := p.client.NewFirewallRule(&rules[i]); err != nil {
			return "", fmt.Errorf("failed to create firewall rule %s: %w", rules[i].Label, err)
		}
	}
	return fwID, nil
}

// computeDiskImageID resolves the Ubuntu 22.04 disk image for instances.
func (p *Provider) computeDiskImageID() (string, error) {
	name := computeDiskImage
	if p.config.ComputeImage != "" {
		name = p.config.ComputeImage
	}
	image, err := p.client.FindDiskImage(name)
	if err != nil {
		return "", fmt.Errorf("failed to find disk image %q: %w", name, err)
	}
	return image.ID, nil
}

// createComputeInstance creates one instance for the cluster and waits until
// it is ACTIVE with a public IP.
func (p *Provider) createComputeInstance(ctx context.Context, name, networkID, firewallID, sshKeyID, imageID, size, userData string, tags []string) (*civogo.Instance, error) {
	config := &civogo.InstanceConfig{
		Count: 1,
		// The configuration's own tags as well (config.tags): parsed and then
		// dropped by compute mode until 2026-12-14, while managed mode applied
		// them.
		Tags:             append(append([]string{}, tags...), p.userInstanceTags()...),
		Hostname:         name,
		Size:             size,
		Region:           p.config.Region,
		PublicIPRequired: "true",
		NetworkID:        networkID,
		TemplateID:       imageID,
		InitialUser:      computeSSHUser,
		SSHKeyID:         sshKeyID,
		Script:           userData,
		FirewallID:       firewallID,
	}

	instance, err := p.client.CreateInstance(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create instance %s: %w", name, err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	for {
		i, err := p.client.GetInstance(instance.ID)
		if err == nil && i.Status == "ACTIVE" && i.PublicIP != "" {
			return i, nil
		}
		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("instance %s did not become ACTIVE in time", name)
		case <-time.After(10 * time.Second):
		}
	}
}

// Civo's compute mode has NO usable external cloud-controller-manager, so a node
// must not be told there is one.
//
// civo-cloud-controller-manager resolves CIVO_CLUSTER_ID against Civo's MANAGED
// Kubernetes API. A self-managed kubeadm cluster on plain instances has no such
// object, so the CCM logs "Unable to get kubernetes cluster" and then nil-panics
// inside the service controller (verified on a live mum1 cluster, 2026-10-02).
//
// That matters far beyond losing cloud LoadBalancers. `--cloud-provider=external`
// makes kubelet register the node with
// node.cloudprovider.kubernetes.io/uninitialized:NoSchedule, which ONLY a CCM
// removes — so with a CCM that cannot start, every node in the cluster stays
// unschedulable forever and the platform never comes up. Claiming an external
// provider you cannot supply is worse than claiming none.
//
// So compute mode runs with the in-tree-less default: no cloud provider, no
// uninitialized taint, and the Gateway served on its node ports. The CSI startup
// taint is still requested — that one is the platform's own and the autoscaler
// lifts it. `clusterMode: k3s` (Civo's managed service) is the path where the CCM
// and cloud LoadBalancers do work.
const civoComputeHasExternalCCM = false

// createComputeCluster provisions Civo instances and bootstraps Kubernetes on
// them with kubeadm.
func (p *Provider) createComputeCluster(ctx context.Context, spec *types.ClusterSpec) (*types.Cluster, error) {
	return p.buildComputeCluster(ctx, spec, false)
}

// buildComputeCluster creates the cluster, or — adopting — finishes one a
// previous run left half-built. Every step below adopts what exists, so the two
// differ only in the quota check: an adopted cluster's own instances already
// count as usage, and counting them again would refuse the account that holds
// them.
func (p *Provider) buildComputeCluster(ctx context.Context, spec *types.ClusterSpec, adopting bool) (*types.Cluster, error) {
	name := computeClusterName(spec.Name)
	log.Printf("Creating self-managed Kubernetes cluster %q on Civo instances", name)

	// One control plane, or an odd number behind an API load balancer
	// (compute_ha.go). An even or oversized count is refused here, before any
	// instance exists.
	controlPlanes := provider.ControlPlaneCount(spec)
	if err := provider.ValidateControlPlaneCount(controlPlanes); err != nil {
		return nil, err
	}

	// Quota preflight, before a single instance exists. Civo's limits are
	// per-account and modest by default; without this the create provisions some
	// of the nodes, fails on the one that crosses a limit, and leaves a half-built
	// cluster behind.
	if !adopting {
		if err := p.checkQuota(plannedInstanceSizes(spec, p.config.controlPlaneSize(nil), p.config.workerSize("", "", false), p.config.DefaultNodeCount)); err != nil {
			return nil, err
		}
	}

	k8sMinor := provider.K8sMinorFromVersion(spec.Version)
	userData := provider.KubeadmNodePrepScript(k8sMinor)
	tag := computeClusterTag(name)

	sshKeyID, signer, err := p.ensureComputeSSHKey(name)
	if err != nil {
		return nil, err
	}
	networkID, err := p.ensureComputeNetwork(name)
	if err != nil {
		return nil, err
	}
	firewallID, err := p.ensureComputeFirewall(name, networkID)
	if err != nil {
		return nil, err
	}
	imageID, err := p.computeDiskImageID()
	if err != nil {
		return nil, err
	}

	// What the cluster already has. A re-run adopts it — the control plane by
	// its role tag, workers by hostname — instead of building a second control
	// plane (a second `kubeadm init`, a second cluster) beside the first; and the
	// naming scheme follows it, so a cluster built before simple names keeps
	// adhar-<cluster>-master-1 and its workers' names.
	existing, err := p.computeClusterInstances(name)
	if err != nil {
		return nil, err
	}
	naming := computeNamingFor(name, existing)
	existingByName := map[string]*civogo.Instance{}
	var master *civogo.Instance
	for i := range existing {
		existingByName[existing[i].Hostname] = &existing[i]
		if master == nil && isComputeMaster(&existing[i]) {
			master = &existing[i]
		}
	}

	// Control-plane instance(s). A highly available control plane is created
	// together with its API load balancer; a single one exactly as before.
	var ha *haControlPlane
	haInfra := haComputeInfra{name: name, tag: tag, networkID: networkID, firewallID: firewallID, sshKeyID: sshKeyID,
		imageID: imageID, userData: userData, signer: signer, naming: naming, existing: existing}
	if controlPlanes > 1 {
		if ha, err = p.provisionHAControlPlane(ctx, spec, haInfra); err != nil {
			return nil, err
		}
		master = ha.cps[0]
	} else {
		if err := singleControlPlaneShrinkRefusal(name, existing); err != nil {
			return nil, err
		}
		masterSize := p.config.controlPlaneSize(spec)
		if master == nil {
			master, err = p.createComputeInstance(ctx, naming.masterName(), networkID, firewallID, sshKeyID, imageID, masterSize, userData, []string{tag, computeMasterTag})
			if err != nil {
				return nil, err
			}
		} else {
			log.Printf("Adopting existing control-plane instance %s", master.Hostname)
		}
	}

	// Worker instances (default pool when the spec declares none)
	type workerReq struct {
		name string
		size string
	}
	var workers []workerReq
	for _, ng := range spec.NodeGroups {
		size := p.config.workerSize(ng.InstanceType, "", false)
		count := ng.Replicas
		if count <= 0 {
			count = 1
		}
		for _, wn := range naming.createNames(ng.Name, count) {
			workers = append(workers, workerReq{wn, size})
		}
	}
	if len(workers) == 0 {
		for _, wn := range naming.createNames(naming.defaultGroup(), 2) {
			workers = append(workers, workerReq{wn, p.config.workerSize("", "", false)})
		}
	}

	workerInstances := make([]*civogo.Instance, 0, len(workers))
	for _, w := range workers {
		if inst := existingByName[w.name]; inst != nil {
			log.Printf("Adopting existing worker instance %s", w.name)
			workerInstances = append(workerInstances, inst)
			continue
		}
		instance, err := p.createComputeInstance(ctx, w.name, networkID, firewallID, sshKeyID, imageID, w.size, userData, []string{tag, computeWorkerTag})
		if err != nil {
			return nil, err
		}
		workerInstances = append(workerInstances, instance)
	}

	var joinCmd string
	if ha != nil {
		// Every control plane prepared, initialised or joined, and behind the
		// API load balancer; the join command names the load balancer.
		if joinCmd, err = p.bootstrapHAControlPlane(ctx, spec, haInfra, ha); err != nil {
			return nil, err
		}
	} else {
		// Wait for node preparation, then drive kubeadm over SSH.
		if err := provider.WaitForNodePrep(ctx, signer, computeSSHUser, master.PublicIP, 15*time.Minute); err != nil {
			return nil, fmt.Errorf("control-plane node not ready: %w", err)
		}

		// NO cloud provider, and therefore no CSI startup taint — the same answer the
		// workers get, from the same constant. This passed a hardcoded `true` while
		// civoComputeHasExternalCCM three hundred lines up said false and
		// cloud_integration.go installed no CCM, so the control plane registered with
		// node.cloudprovider.kubernetes.io/uninitialized:NoSchedule and kept it: that
		// taint is lifted by a cloud-controller-manager and by nothing else. Measured
		// on a live mum1 bring-up (2026-10-06) — the master sat unschedulable, CoreDNS
		// and the platform's own namespace stayed Pending, and `adhar up` never got
		// past Cilium. The comment this replaces promised "the Civo
		// cloud-controller-manager installed right after the joins", which stopped
		// being true when compute mode dropped the CCM.
		if err := provider.EnableExternalCloudProvider(signer, computeSSHUser, master.PublicIP, master.PrivateIP, civoComputeHasExternalCCM, civoComputeHasExternalCCM, naming.identity(master.Hostname)...); err != nil {
			return nil, fmt.Errorf("control plane %s: %w", master.Hostname, err)
		}
		joinCmd, err = provider.KubeadmInitMaster(signer, computeSSHUser, master.PublicIP, master.PrivateIP, provider.PodCIDROrDefault(spec), spec.ControlPlane.APIServer.ExtraArgs, naming.nodeName(master.Hostname)...)
		if err != nil {
			return nil, err
		}
	}

	joined := provider.KubeadmJoinedNodes(signer, computeSSHUser, master.PublicIP)
	for _, instance := range workerInstances {
		if joined.Has(instance.Hostname, instance.PublicIP, instance.PrivateIP) {
			log.Printf("Worker %s is already part of the cluster; skipping prep/join", instance.Hostname)
			continue
		}
		if err := provider.WaitForNodePrep(ctx, signer, computeSSHUser, instance.PublicIP, 15*time.Minute); err != nil {
			return nil, fmt.Errorf("worker %s not ready: %w", instance.Hostname, err)
		}
		// Both flags from the one constant: the CSI startup taint is only ever
		// lifted through a CSINode, a CSINode needs .spec.providerID, and that
		// needs the CCM compute mode does not run. Requesting it anyway left both
		// workers Ready and permanently empty.
		if err := provider.EnableWorkerKubelet(signer, computeSSHUser, instance.PublicIP, instance.PrivateIP, civoComputeHasExternalCCM, civoComputeHasExternalCCM, provider.WorkerRegistration(instance.Hostname), naming.identity(instance.Hostname)...); err != nil {
			return nil, fmt.Errorf("worker %s: %w", instance.Hostname, err)
		}
		if err := provider.KubeadmJoinWorker(signer, computeSSHUser, instance.PublicIP, joinCmd, naming.nodeName(instance.Hostname)...); err != nil {
			return nil, fmt.Errorf("worker %s: %w", instance.Hostname, err)
		}
	}

	if err := p.installCloudIntegration(signer, master.PublicIP, name, tag); err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("https://%s:6443", master.PublicIP)
	if ha != nil {
		endpoint = provider.APIEndpointURL(ha.lb.PublicIP)
	}
	cluster := &types.Cluster{
		ID:        tag,
		Name:      name,
		Provider:  "civo",
		Region:    p.config.Region,
		Version:   k8sMinor,
		Status:    types.ClusterStatusRunning,
		Endpoint:  endpoint,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		Metadata: map[string]interface{}{
			"mode":        "compute",
			"region":      p.config.Region,
			"network":     networkID,
			"masterIP":    master.PublicIP,
			"workerNodes": len(workerInstances),
		},
	}
	if ha != nil {
		cluster.Metadata["controlPlanes"] = len(ha.cps)
		cluster.Metadata["apiLoadBalancer"] = ha.lb.PublicIP
	}
	p.clusters[cluster.ID] = cluster

	log.Printf("Self-managed cluster %q is up: API %s (%d workers). Nodes stay NotReady until the platform bootstrap installs Cilium.", name, cluster.Endpoint, len(workerInstances))
	return cluster, nil
}

// computeClusterInstances returns the instances belonging to a compute cluster.
func (p *Provider) computeClusterInstances(clusterName string) ([]civogo.Instance, error) {
	tag := computeClusterTag(clusterName)
	all, err := p.client.ListAllInstances()
	if err != nil {
		return nil, fmt.Errorf("failed to list instances for cluster %s: %w", clusterName, err)
	}
	var instances []civogo.Instance
	for _, i := range all {
		for _, t := range i.Tags {
			if t == tag {
				instances = append(instances, i)
				break
			}
		}
	}
	return instances, nil
}

func isComputeMaster(instance *civogo.Instance) bool {
	for _, t := range instance.Tags {
		if t == computeMasterTag {
			return true
		}
	}
	return false
}

// computeMasterIP finds the public IP of the cluster's control-plane instance
// — the FIRST by name on a highly available cluster (`<cluster>-cp-0`, the one
// that ran `kubeadm init`), so every caller acts through the same member.
func (p *Provider) computeMasterIP(clusterName string) (string, error) {
	ips, err := p.computeMasterIPs(clusterName)
	if err != nil {
		return "", err
	}
	return ips[0], nil
}

// computeMasterIPs is the public IP of every control-plane instance, first
// control plane first.
func (p *Provider) computeMasterIPs(clusterName string) ([]string, error) {
	instances, err := p.computeClusterInstances(clusterName)
	if err != nil {
		return nil, err
	}
	masters := sortedComputeMasters(instances)
	if len(masters) == 0 {
		return nil, fmt.Errorf("no control-plane instance found for cluster %s", clusterName)
	}
	ips := make([]string, 0, len(masters))
	for _, m := range masters {
		if m.PublicIP == "" {
			return nil, fmt.Errorf("control-plane instance %s has no public IP", m.Hostname)
		}
		ips = append(ips, m.PublicIP)
	}
	return ips, nil
}

// fetchAdminKubeconfig is provider.FetchAdminKubeconfig (a variable for tests).
var fetchAdminKubeconfig = provider.FetchAdminKubeconfig

// computeGetKubeconfig fetches admin.conf from a control-plane node. On a
// highly available cluster it already names the API load balancer, and any
// member can serve it: one that does not answer is skipped for the next.
func (p *Provider) computeGetKubeconfig(clusterName string) (string, error) {
	ips, err := p.computeMasterIPs(clusterName)
	if err != nil {
		return "", err
	}
	signer, err := provider.LoadClusterSSHKey(clusterName)
	if err != nil {
		return "", err
	}
	var last error
	for _, ip := range ips {
		kc, err := fetchAdminKubeconfig(signer, computeSSHUser, ip)
		if err == nil {
			return kc, nil
		}
		last = err
	}
	return "", last
}

// computeClusterFromInstances summarizes a compute cluster from its instances.
func (p *Provider) computeClusterFromInstances(clusterName string, instances []civogo.Instance) *types.Cluster {
	status := types.ClusterStatusRunning
	endpoint := ""
	workers := 0
	var created time.Time
	for i := range instances {
		instance := &instances[i]
		if instance.Status != "ACTIVE" {
			status = types.ClusterStatusCreating
		}
		if isComputeMaster(instance) {
			if instance.PublicIP != "" {
				endpoint = fmt.Sprintf("https://%s:6443", instance.PublicIP)
			}
		} else {
			workers++
		}
		if !instance.CreatedAt.IsZero() && (created.IsZero() || instance.CreatedAt.Before(created)) {
			created = instance.CreatedAt
		}
	}
	return &types.Cluster{
		ID:        computeClusterTag(clusterName),
		Name:      clusterName,
		Provider:  "civo",
		Region:    p.config.Region,
		Status:    status,
		Endpoint:  endpoint,
		CreatedAt: created,
		UpdatedAt: time.Now(),
		// Ownership, so the teardown's guard actually guards something. Every
		// instance here was found by its `adhar-cluster-<name>` tag, which only
		// this provider writes — that IS the proof Adhar built the cluster. Not
		// surfacing it as the tag the CLI reads (helpers.IsAdharManaged looks for
		// adhar.io/managed-by) left `adhar down` printing
		//
		//   ! cluster is not tagged adhar.io/managed-by=adhar; deleting anyway
		//
		// on every Civo teardown, which trains the operator to ignore the one
		// warning that is supposed to stop them deleting somebody else's cluster.
		Tags: map[string]string{"adhar.io/managed-by": "adhar"},
		Metadata: map[string]interface{}{
			"mode":        "compute",
			"workerNodes": workers,
		},
	}
}

// controlPlaneVersion asks the control-plane node for its Kubernetes version
// (a variable so tests need no SSH).
var controlPlaneVersion = provider.ControlPlaneVersion

// computeClusterVersion is the version the control plane RUNS, asked of the
// master over SSH. Civo's instances say nothing about what kubeadm installed
// on them, and the version the cluster was created at is stale after the first
// `adhar cluster upgrade`, so the master is the only source correct by
// construction; it is the one the scale path already uses for a new worker.
// Empty when this machine holds no SSH key for the cluster (a teammate's
// laptop) or the master does not answer: an unknown version is shown as
// unknown, never guessed.
func computeClusterVersion(clusterName string, instances []civogo.Instance) string {
	var masterIP string
	for i := range instances {
		if isComputeMaster(&instances[i]) && instances[i].PublicIP != "" {
			masterIP = instances[i].PublicIP
			break
		}
	}
	if masterIP == "" {
		return ""
	}
	signer, err := provider.LoadClusterSSHKey(clusterName)
	if err != nil {
		return ""
	}
	v, err := controlPlaneVersion(signer, computeSSHUser, masterIP)
	if err != nil {
		log.Printf("Could not read the Kubernetes version of %s from its control plane: %v", clusterName, err)
		return ""
	}
	return v
}

// listComputeClusters discovers compute-mode clusters from instance tags.
func (p *Provider) listComputeClusters() ([]*types.Cluster, error) {
	all, err := p.client.ListAllInstances()
	if err != nil {
		return nil, fmt.Errorf("failed to list instances: %w", err)
	}
	byCluster := map[string][]civogo.Instance{}
	for _, i := range all {
		for _, t := range i.Tags {
			if strings.HasPrefix(t, computeClusterTagPrefix) {
				name := strings.TrimPrefix(t, computeClusterTagPrefix)
				byCluster[name] = append(byCluster[name], i)
			}
		}
	}

	// A highly available cluster's endpoint is its API load balancer, not
	// whichever control plane the instance list happens to name.
	var apiLBs map[string]string
	for name := range byCluster {
		if len(sortedComputeMasters(byCluster[name])) > 1 {
			apiLBs = p.computeAPIEndpoints()
			break
		}
	}
	var clusters []*types.Cluster
	for name, instances := range byCluster {
		c := p.computeClusterFromInstances(name, instances)
		if ip := apiLBs[name]; ip != "" && len(sortedComputeMasters(instances)) > 1 {
			c.Endpoint = provider.APIEndpointURL(ip)
		}
		clusters = append(clusters, c)
	}
	return clusters, nil
}

// deleteComputeCluster tears down all cloud resources of a compute cluster:
// instances (by tag), the firewall, the per-cluster network, the registered
// SSH key, and local state.
func (p *Provider) deleteComputeCluster(ctx context.Context, clusterID string) error {
	name := computeClusterName(clusterID)
	tag := computeClusterTag(name)
	log.Printf("Deleting self-managed cluster %q (instances tagged %s)", name, tag)

	instances, err := p.computeClusterInstances(name)
	if err != nil {
		return err
	}

	// Gather the cluster's identity BEFORE deleting the instances: a volume is
	// matched to this cluster by the instance it is attached to and a load balancer
	// by the instances it fronts, so once the instances are gone both links are
	// gone with them — every volume then looks like an orphan and no load balancer
	// can be attributed at all.
	identity := p.clusterIdentityFor(name, instances)

	// The adhar-controlplane controllers created resources no tracker knows about. Sweep
	// them first: a load balancer holds a reference to the network, so leaving one
	// behind makes the network deletion below fail and the next run inherit it.
	var sweepProblems []string
	sweepProblems = append(sweepProblems, p.sweepLoadBalancers(identity)...)
	sweepProblems = append(sweepProblems, p.sweepClusterVolumes(identity)...)
	for _, problem := range sweepProblems {
		log.Printf("Warning: %s", problem)
	}

	for i := range instances {
		if _, err := p.client.DeleteInstance(instances[i].ID); err != nil {
			return fmt.Errorf("failed to delete instance %s: %w", instances[i].Hostname, err)
		}
	}

	// Everything below that fails is collected, not just logged. The teardown
	// used to log each failure and then forget the cluster anyway: once the
	// instances were gone, rediscovery (by instance tag) found nothing, a later
	// `adhar down` reported the cluster absent, and the leaked network and
	// firewall could never be reached again — against a quota of ~10 networks.
	var problems []string

	// Wait for instances to disappear so the firewall and network can be
	// removed.
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
waitInstances:
	for {
		remaining, err := p.computeClusterInstances(name)
		if err == nil && len(remaining) == 0 {
			break
		}
		select {
		case <-waitCtx.Done():
			problems = append(problems, fmt.Sprintf("instances of cluster %s still present after 10 minutes", name))
			break waitInstances
		case <-time.After(civoDeletePollInterval):
		}
	}

	// Civo releases an instance from its firewall and network a little after
	// the instance itself is gone, so both deletes are retried before they
	// count as failures.
	fwName := fmt.Sprintf("adhar-%s-fw", name)
	if err := civoRetry(ctx, func() error {
		fws, err := p.client.ListFirewalls()
		if err != nil {
			return fmt.Errorf("listing firewalls: %w", err)
		}
		for _, fw := range fws {
			if fw.Name != fwName {
				continue
			}
			if _, err := p.client.DeleteFirewall(fw.ID); err != nil && !civoNotFound(err) {
				return fmt.Errorf("deleting firewall %s: %w", fw.Name, err)
			}
		}
		return nil
	}); err != nil {
		problems = append(problems, err.Error())
	}

	// The platform's network, matched by the SAME label the create path uses.
	//
	// Skipped entirely when the operator supplied a network ID: naming a label says
	// "manage a network for me", handing over an ID says "put the cluster in mine",
	// and the second is not ours to delete.
	if p.config.NetworkID == "" {
		label := p.computeNetworkLabel(name)
		if err := civoRetry(ctx, func() error {
			networks, err := p.client.ListNetworks()
			if err != nil {
				return fmt.Errorf("listing networks: %w", err)
			}
			for _, n := range networks {
				if n.Label != label || n.Default {
					continue
				}
				if _, err := p.client.DeleteNetwork(n.ID); err != nil && !civoNotFound(err) {
					return fmt.Errorf("deleting network %s (it may still have members): %w", n.Label, err)
				}
				log.Printf("Deleted network %s", n.Label)
			}
			return nil
		}); err != nil {
			problems = append(problems, err.Error())
		}
	}

	// Registered SSH key
	if err := civoRetry(ctx, func() error {
		keys, err := p.client.ListSSHKeys()
		if err != nil {
			return fmt.Errorf("listing SSH keys: %w", err)
		}
		for _, k := range keys {
			if k.Name == "adhar-"+name {
				if _, err := p.client.DeleteSSHKey(k.ID); err != nil && !civoNotFound(err) {
					return fmt.Errorf("deleting SSH key %s: %w", k.Name, err)
				}
			}
		}
		return nil
	}); err != nil {
		problems = append(problems, err.Error())
	}

	if len(problems) > 0 {
		// Keep the local record: it is the only way a re-run finds the network
		// and firewall once the instances that carried the tag are gone.
		return fmt.Errorf("cluster %q is only partly deleted; its record is kept so `adhar down` can be re-run:\n  - %s",
			name, strings.Join(problems, "\n  - "))
	}

	// Local state
	provider.RemoveClusterState(name)

	delete(p.clusters, tag)
	delete(p.clusters, name)
	log.Printf("Deleted self-managed cluster %q", name)
	return nil
}

// civoTeardownAttempts and civoTeardownRetryInterval bound how long a teardown
// keeps retrying one delete before it counts as failed (~3 minutes).
var (
	civoTeardownAttempts      = 12
	civoTeardownRetryInterval = 15 * time.Second
)

func civoRetry(ctx context.Context, fn func() error) error {
	var err error
	for i := 0; i < civoTeardownAttempts; i++ {
		if err = fn(); err == nil {
			return nil
		}
		if i == civoTeardownAttempts-1 {
			break
		}
		log.Printf("Retrying: %v", err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(civoTeardownRetryInterval):
		}
	}
	return err
}

// isComputeCluster reports whether the given cluster ID/name refers to a
// compute-mode cluster (by tag prefix or instance discovery).
func (p *Provider) isComputeCluster(clusterID string) bool {
	if strings.HasPrefix(clusterID, computeClusterTagPrefix) {
		return true
	}
	// A provider configured for kubeadm-on-instances treats its clusters as
	// compute, and that answer must not depend on the API: when the instance
	// listing failed this returned false and every operation went down the
	// MANAGED path for a compute cluster (same defect DigitalOcean had,
	// 2026-10-17). A lookup failure must never flip the cluster's mode.
	//
	// The one exception is POSITIVE: a managed cluster's id is the UUID Civo's
	// Kubernetes API knows it by, and when that API confirms the cluster, it
	// is managed whatever the configuration says now. Switching a config from
	// managed to compute (2026-12-14) and then running `adhar down` otherwise
	// sent the managed cluster's UUID down the compute teardown, which finds
	// no instances by that name — and the managed cluster kept billing.
	if p.config != nil && !provider.ClusterModeIsManaged(p.config.ClusterMode) {
		return !p.isConfirmedManagedCluster(clusterID)
	}
	instances, err := p.computeClusterInstances(clusterID)
	return err == nil && len(instances) > 0
}

// civoClusterUUID matches the id Civo gives a managed Kubernetes cluster.
var civoClusterUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// isConfirmedManagedCluster reports whether Civo's Kubernetes API holds a
// cluster with this id. Only a successful lookup says yes; anything else —
// not a UUID, not found, the API down — says no.
func (p *Provider) isConfirmedManagedCluster(clusterID string) bool {
	if p.client == nil || !civoClusterUUID.MatchString(clusterID) {
		return false
	}
	c, err := p.client.GetKubernetesCluster(clusterID)
	return err == nil && c != nil && c.ID == clusterID
}

// upgradeComputeCluster performs an in-place kubeadm upgrade of a compute
// cluster: control plane first, then every worker.
func (p *Provider) upgradeComputeCluster(ctx context.Context, clusterID, version string) error {
	name := computeClusterName(clusterID)
	log.Printf("Upgrading self-managed cluster %q to %s via kubeadm", name, version)

	instances, err := p.computeClusterInstances(name)
	if err != nil {
		return err
	}
	masterIP, otherControlPlanes, workerIPs, err := computeUpgradeTargets(name, instances)
	if err != nil {
		return err
	}
	signer, err := provider.LoadClusterSSHKey(name)
	if err != nil {
		return err
	}
	if err := kubeadmUpgradeCluster(ctx, signer, computeSSHUser, masterIP, workerIPs, version, otherControlPlanes...); err != nil {
		return fmt.Errorf("kubeadm upgrade of cluster %s failed: %w", name, err)
	}
	log.Printf("Successfully upgraded cluster %q to %s", name, version)
	return nil
}

// kubeadmUpgradeCluster is provider.KubeadmUpgradeCluster (a variable for tests).
var kubeadmUpgradeCluster = provider.KubeadmUpgradeCluster

// computeUpgradeTargets splits a compute cluster's instances for an upgrade:
// the first control plane (`kubeadm upgrade apply`), every other control plane
// (`kubeadm upgrade node`, one at a time) and the workers. A control plane with
// no public address stops the upgrade — skipping it would leave a member on the
// old version behind a load balancer that keeps sending it requests.
func computeUpgradeTargets(name string, instances []civogo.Instance) (string, []string, []string, error) {
	masters := sortedComputeMasters(instances)
	if len(masters) == 0 || masters[0].PublicIP == "" {
		return "", nil, nil, fmt.Errorf("no reachable control-plane instance for cluster %s", name)
	}
	var others, workers []string
	for _, m := range masters[1:] {
		if m.PublicIP == "" {
			return "", nil, nil, fmt.Errorf("control plane %s of cluster %s has no public IP; it cannot be upgraded", m.Hostname, name)
		}
		others = append(others, m.PublicIP)
	}
	for i := range instances {
		if !isComputeMaster(&instances[i]) && instances[i].PublicIP != "" {
			workers = append(workers, instances[i].PublicIP)
		}
	}
	return masters[0].PublicIP, others, workers, nil
}

// civoGroupMembersSize is the size a new worker of a node group takes: the size
// its group's existing members run. It read the FIRST worker by name across every
// group, so with a batch node pool (design 0025 D14) "adhar-c-batch-1" sorted
// ahead of "adhar-c-workers-1" and a general worker added by the autoscaler came
// up at the pool's machine size (and a pool node at the general size). Empty when
// the group has no member with a known size.
func civoGroupMembersSize(group provider.GroupNaming, byName map[string]civogo.Instance) string {
	names := make([]string, 0, len(byName))
	for n := range byName {
		if group.IsMember(n) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		if byName[n].Size != "" {
			return byName[n].Size
		}
	}
	return ""
}

// scaleComputeWorkers moves a self-managed node group to `desired` workers with
// the lifecycle DigitalOcean established (platform/providers helpers): a fresh
// join token, prepared-then-joined instances, drain-then-delete on the way
// down. Workers are the cluster's instances tagged adhar-role-worker whose
// hostnames carry the group's prefix under either naming scheme
// (computeNaming.group: `<cluster>-<group>-` or legacy `adhar-<cluster>-<group>-`;
// the default group is `workers`, or `worker` on a legacy cluster), so the count
// is real, and new instances take the cluster's own scheme. Civo compute clusters used to reach
// the managed node-pool API here and fail with "pool not found".
//
// sizeOverride pins the size a NEW node takes (AddNodeGroup's instanceType);
// none keeps the group's own.
func (p *Provider) scaleComputeWorkers(ctx context.Context, clusterID, nodeGroupName string, desired int, sizeOverride ...string) error {
	name := computeClusterName(clusterID)
	instances, err := p.computeClusterInstances(name)
	if err != nil {
		return err
	}
	naming := computeNamingFor(name, instances)
	if nodeGroupName == "" {
		nodeGroupName = naming.defaultGroup()
	}
	group := naming.group(nodeGroupName)
	byName := map[string]civogo.Instance{}
	var workers []civogo.Instance
	for _, inst := range instances {
		for _, t := range inst.Tags {
			if t == computeWorkerTag {
				byName[inst.Hostname] = inst
				workers = append(workers, inst)
			}
		}
	}
	sshKeyID, signer, err := p.ensureComputeSSHKey(name)
	if err != nil {
		return err
	}
	masterIP, err := p.computeMasterIP(name)
	if err != nil {
		return err
	}

	// Plan against NODES, not instances: an instance whose join failed is not
	// capacity, and counted as one it makes every later "scale to N" a silent
	// no-op (provider.PlanJoinedWorkers).
	now := time.Now()
	joined := provider.KubeadmJoinedNodes(signer, computeSSHUser, masterIP)
	plan := provider.PlanJoinedGroup(group, civoWorkerVMs(group, workers, now), joined, desired)
	if len(plan.Add) == 0 && len(plan.Remove) == 0 && len(plan.Discard) == 0 {
		log.Printf("Node group %s of %s already at %d workers", nodeGroupName, name, desired)
		return nil
	}
	// A worker that never joined has no node to drain: delete the instance
	// only. RetireWorker by its name could drain a real node that shares it.
	for _, inst := range civoInstancesToDiscard(plan.Discard, workers, joined, now) {
		log.Printf("Worker instance %s (%s) never joined cluster %s; discarding it", inst.Hostname, inst.ID, name)
		if _, err := p.client.DeleteInstance(inst.ID); err != nil {
			return fmt.Errorf("discarding unjoined instance %s: %w", inst.Hostname, err)
		}
	}
	if len(plan.Add) > 0 {
		joinCmd, err := provider.JoinCommand(signer, computeSSHUser, masterIP)
		if err != nil {
			return err
		}
		networkID, err := p.ensureComputeNetwork(name)
		if err != nil {
			return err
		}
		firewallID, err := p.ensureComputeFirewall(name, networkID)
		if err != nil {
			return err
		}
		imageID, err := p.computeDiskImageID()
		if err != nil {
			return err
		}
		// An EMPTY batch pool takes the pool's own size (scaleWorkerSize).
		size := p.config.scaleWorkerSize(nodeGroupName, civoGroupMembersSize(group, byName))
		if len(sizeOverride) > 0 && sizeOverride[0] != "" {
			size = sizeOverride[0]
		}
		// The node-prep script of the running control plane's minor, so a
		// scaled cluster cannot skew.
		minor := provider.K8sMinorFromVersion("")
		if out, err := provider.SSHRun(signer, computeSSHUser, masterIP, "kubeadm version -o short", time.Minute); err == nil && strings.TrimSpace(out) != "" {
			minor = provider.K8sMinorFromVersion(strings.TrimSpace(out))
		}
		userData := provider.KubeadmNodePrepScript(minor)
		tag := computeClusterTag(name)
		for _, host := range plan.Add {
			inst, err := p.createComputeInstance(ctx, host, networkID, firewallID, sshKeyID, imageID, size, userData, []string{tag, computeWorkerTag})
			if err != nil {
				return err
			}
			if err := prepareAndJoinCivoWorker(ctx, signer, inst, joinCmd, naming); err != nil {
				// An instance that did not join is not capacity, only cost —
				// and left behind, the next decision would count it.
				if _, derr := p.client.DeleteInstance(inst.ID); derr != nil {
					log.Printf("Warning: could not discard instance %s after its failed join: %v", host, derr)
				}
				return fmt.Errorf("new worker %s: %w", host, err)
			}
			log.Printf("Added worker %s to cluster %s", host, name)
		}
	}
	for _, host := range plan.Remove {
		if err := provider.RetireWorker(signer, computeSSHUser, masterIP, civoInstanceNodeName(byName[host], joined)); err != nil {
			if provider.IsRetireRefused(err) {
				return err
			}
			log.Printf("Warning: %v", err)
		}
		if _, err := p.client.DeleteInstance(byName[host].ID); err != nil {
			return fmt.Errorf("deleting instance %s: %w", host, err)
		}
		log.Printf("Removed worker %s from cluster %s", host, name)
	}
	return nil
}

// GatewayAddresses returns the addresses the platform edge is reachable on in
// compute mode: the PUBLIC IP of every ACTIVE instance in the cluster.
//
// Compute mode has no Civo cloud-controller-manager (see cloud_integration.go),
// so the Cilium Gateway runs in host-network mode and Envoy binds :80/:443 on
// each node. These are the addresses external-dns must publish — the Gateway's
// own status carries the instances' PRIVATE IPs, and a private address in a
// public zone, under `--policy=upsert-only`, is a record that resolves forever
// and connects never (140 of them, live, on 2026-10-06).
//
// Civo NATs each instance's public IP 1:1 to its private IP, so every node's
// public address reaches that node's host network.
//
// Managed mode does not use this: there the cloud gives the Gateway Service a
// real load-balancer address and external-dns publishes that.
func (p *Provider) GatewayAddresses(_ context.Context, clusterID string) ([]string, error) {
	if provider.ClusterModeIsManaged(p.config.ClusterMode) {
		return nil, nil
	}
	name := computeClusterName(clusterID)
	instances, err := p.computeClusterInstances(name)
	if err != nil {
		return nil, err
	}
	var addresses []string
	for i := range instances {
		if instances[i].Status == civoInstanceActive && instances[i].PublicIP != "" {
			addresses = append(addresses, instances[i].PublicIP)
		}
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("no ACTIVE instance of cluster %s has a public IP, so the platform edge has no address", name)
	}
	sort.Strings(addresses)
	return addresses, nil
}
