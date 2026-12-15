package gcp

// Highly available control planes for GCP compute mode: the GCP half of
// provider.BootstrapHAControlPlane (kubeadm_ha.go). A cluster asking for more
// than one control plane gets N stacked-etcd control planes behind the API load
// balancer of api_lb.go; a cluster asking for one is built exactly as before.
//
//	create   validate (odd count, open API, LB clients) → reserve the API address
//	         → VPC, firewall, instances → load balancer → BootstrapHAControlPlane
//	re-run   CompleteExistingCluster: create and join missing control planes, or
//	         retire surplus ones (quorum-checked), or refuse a single-control-
//	         plane cluster asked to become highly available
//	upgrade  the other control planes ride KubeadmUpgradeCluster's
//	         otherControlPlaneIPs
//	teardown deleteAPILoadBalancer, before the network

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// Seams over the core's SSH-driven steps, so the GCP orchestration around them
// is exercised without a machine.
var (
	bootstrapHAControlPlane = provider.BootstrapHAControlPlane
	retireControlPlane      = provider.RetireControlPlane
	kubeadmJoinedNodes      = provider.KubeadmJoinedNodes
)

// gcpControlPlaneReplicas is the control-plane count every sum of a spec uses:
// provider.ControlPlaneCount for a highly available spec (which also turns a
// bare `highAvailability: true` into three), and the spec's own Replicas
// otherwise — so a single-control-plane spec is counted exactly as it always
// was, zero included.
func gcpControlPlaneReplicas(spec *types.ClusterSpec) int {
	if provider.IsHAControlPlane(spec) {
		return provider.ControlPlaneCount(spec)
	}
	return spec.ControlPlane.Replicas
}

// adminRangesOpen reports whether the API is open to every address (no
// admin_source_ranges, or one of them is 0.0.0.0/0).
func adminRangesOpen(ranges []string) bool {
	if len(ranges) == 0 {
		return true
	}
	for _, r := range ranges {
		if strings.TrimSpace(r) == "0.0.0.0/0" {
			return true
		}
	}
	return false
}

// checkHAControlPlane refuses, before anything is created, a highly available
// control plane this provider cannot build.
func (p *Provider) checkHAControlPlane(spec *types.ClusterSpec) error {
	n := provider.ControlPlaneCount(spec)
	if err := provider.ValidateControlPlaneCount(n); err != nil {
		return fmt.Errorf("cluster %s: %w", spec.Name, err)
	}
	if _, err := apiLBNamesFor(spec.Name); err != nil {
		return err
	}
	// Traffic a WORKER sends to the load balancer's public address leaves
	// through the worker's own external address, and the passthrough load
	// balancer delivers it with that source: the 6443 rule must admit every
	// node's public address, which only an open API does. Restricting it would
	// build a control plane no worker can join.
	if !adminRangesOpen(p.config.AdminSourceRanges) {
		return fmt.Errorf("cluster %s asks for %d control planes, and a highly available control plane is reached through a "+
			"public load balancer that every node — workers included — reaches from its own public address, which "+
			"admin_source_ranges %v would block; remove admin_source_ranges, or set controlPlaneReplicas: 1",
			spec.Name, n, p.config.AdminSourceRanges)
	}
	if p.apiLB() == nil {
		return fmt.Errorf("cluster %s asks for %d control planes, and the Compute Engine load balancer clients could not "+
			"be built; set controlPlaneReplicas: 1, or fix the credentials and retry", spec.Name, n)
	}
	return nil
}

// gcpControlPlaneMachine is one control-plane instance as the core sees it:
// kubeadm's node name is the instance name under the simple scheme and the
// machine's own hostname under the legacy one (gcpNaming.kubeadmName).
func gcpControlPlaneMachine(n NodeInfo, naming gcpNaming) provider.ControlPlaneMachine {
	m := provider.ControlPlaneMachine{Name: n.InstanceName, PublicIP: n.PublicIP, PrivateIP: n.PrivateIP}
	if names := naming.kubeadmName(n.InstanceName); len(names) > 0 {
		m.NodeName = names[0]
	}
	return m
}

// haBootstrap is the HAControlPlaneBootstrap of a GCP cluster: each control
// plane prepared like the single one (external cloud provider, node identity)
// and put behind the API load balancer's instance group.
func (p *Provider) haBootstrap(signer ssh.Signer, spec *types.ClusterSpec, zone, apiIP string, naming gcpNaming, masters []NodeInfo) provider.HAControlPlaneBootstrap {
	machines := make([]provider.ControlPlaneMachine, 0, len(masters))
	for _, m := range masters {
		machines = append(machines, gcpControlPlaneMachine(m, naming))
	}
	cluster := spec.Name
	return provider.HAControlPlaneBootstrap{
		Endpoint:           apiIP,
		Machines:           machines,
		PodCIDR:            provider.PodCIDROrDefault(spec),
		APIServerExtraArgs: spec.ControlPlane.APIServer.ExtraArgs,
		Prepare: func(master provider.ControlPlaneMachine) error {
			return provider.EnableExternalCloudProvider(signer, gcpSSHUser, master.PublicIP, master.PrivateIP, true, false, naming.identity(master.Name)...)
		},
		AddBackend: func(ctx context.Context, m provider.ControlPlaneMachine) error {
			return p.addAPIBackend(ctx, cluster, zone, m.Name)
		},
	}
}

// controlPlaneIndex is the replica index in a control-plane instance name
// (-1 when there is none).
func controlPlaneIndex(instance string) int {
	i := strings.LastIndex(instance, "-")
	if i < 0 {
		return -1
	}
	n, err := strconv.Atoi(instance[i+1:])
	if err != nil {
		return -1
	}
	return n
}

// sortControlPlanes orders control planes by replica index.
func sortControlPlanes(masters []NodeInfo) []NodeInfo {
	out := append([]NodeInfo(nil), masters...)
	sort.SliceStable(out, func(i, j int) bool {
		return controlPlaneIndex(out[i].InstanceName) < controlPlaneIndex(out[j].InstanceName)
	})
	return out
}

// controlPlaneChange is what a re-run does to an existing cluster's control
// plane.
type controlPlaneChange struct {
	// Keep are the existing control planes that stay, lowest index first.
	Keep []NodeInfo
	// Create are the control-plane instances to create and join.
	Create []string
	// Retire are the control planes to take out, highest index first.
	Retire []NodeInfo
	// Bootstrap runs BootstrapHAControlPlane over Keep + Create: it finishes
	// an interrupted create, joins new members and (idempotently) puts every
	// member behind the load balancer.
	Bootstrap bool
}

// planControlPlaneChange decides what a re-run does to a cluster that has
// `masters` and is asked for `desired` control planes. haEndpoint is whether
// the cluster has its API load balancer address — whether it was BUILT highly
// available.
//
//   - no API address and one control plane asked for: nothing, the single path
//     unchanged (a cluster from before this existed with several unjoined
//     masters is left as it was);
//   - no API address and more than one asked for: refused — a cluster built on
//     its control plane's own address cannot move behind a load balancer;
//   - an API address: ValidateControlPlaneChange (odd, at most seven, and a
//     shrink that cannot cost etcd its quorum), then grow, shrink, or finish.
func planControlPlaneChange(naming gcpNaming, masters []NodeInfo, desired int, haEndpoint bool) (controlPlaneChange, error) {
	var plan controlPlaneChange
	current := len(masters)
	if !haEndpoint {
		if desired <= 1 || desired == current {
			return plan, nil
		}
		return plan, fmt.Errorf("cluster %s was built with a single control plane (it has no API load balancer address %s-api-ip), "+
			"and its certificates and every kubeconfig name that machine's own address, so it cannot become highly available "+
			"in place; keep controlPlaneReplicas at 1 for this cluster, or build a new one", naming.cluster, naming.cluster)
	}
	if err := provider.ValidateControlPlaneChange(current, desired); err != nil {
		return plan, fmt.Errorf("cluster %s runs %d control plane(s) and the configuration asks for %d: %w", naming.cluster, current, desired, err)
	}
	want := map[string]bool{}
	for i := 0; i < desired; i++ {
		want[naming.controlPlane(i)] = true
	}
	have := map[string]bool{}
	for _, m := range sortControlPlanes(masters) {
		have[m.InstanceName] = true
		if want[m.InstanceName] {
			plan.Keep = append(plan.Keep, m)
		} else {
			plan.Retire = append([]NodeInfo{m}, plan.Retire...)
		}
	}
	for i := 0; i < desired; i++ {
		if name := naming.controlPlane(i); !have[name] {
			plan.Create = append(plan.Create, name)
		}
	}
	if len(plan.Retire) > 0 && len(plan.Create) > 0 {
		return controlPlaneChange{}, fmt.Errorf("cluster %s's control planes are not numbered 0..%d (have %s); refusing to guess which to "+
			"retire and which to create — remove the odd one out by hand", naming.cluster, desired-1, controlPlaneNames(masters))
	}
	if len(plan.Retire) > 0 {
		if len(plan.Keep) == 0 {
			return controlPlaneChange{}, fmt.Errorf("cluster %s: no control plane would survive the change", naming.cluster)
		}
		return plan, nil
	}
	plan.Bootstrap = desired > 1
	return plan, nil
}

func controlPlaneNames(masters []NodeInfo) string {
	names := make([]string, 0, len(masters))
	for _, m := range masters {
		names = append(names, m.InstanceName)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// controlPlaneOps are the side effects of applying a controlPlaneChange.
type controlPlaneOps struct {
	// ensureLB builds or completes the API load balancer and returns its address.
	ensureLB func(ctx context.Context) (string, error)
	// create makes (and records) a control-plane instance.
	create func(ctx context.Context, name string) (NodeInfo, error)
	// bootstrap runs BootstrapHAControlPlane over the machines.
	bootstrap func(ctx context.Context, apiIP string, machines []NodeInfo) error
	// joined lists the cluster's nodes, through a control plane.
	joined func(ip string) provider.JoinedNodes
	// retire runs provider.RetireControlPlane.
	retire func(survivorIP, departingIP, departingNode string) error
	// removeBackend takes an instance out of the API load balancer.
	removeBackend func(ctx context.Context, instance string) error
	// destroy deletes (and forgets) a control-plane instance.
	destroy func(ctx context.Context, m NodeInfo) error
}

// applyControlPlaneChange carries a plan out.
//
// A retirement goes member by member, highest index first, in the order
// RetireControlPlane requires: etcd member and node out through a SURVIVOR,
// then out of the load balancer, then the machine deleted. A growth creates
// every missing machine, then hands the whole membership — the existing
// members FIRST, so the machine that runs `kubeadm init` on a re-run is one
// that was already there (and initialised, unless the create stopped before
// init) — to BootstrapHAControlPlane, which joins only what is not joined.
func applyControlPlaneChange(ctx context.Context, plan controlPlaneChange, ops controlPlaneOps) error {
	if len(plan.Retire) > 0 {
		survivor := plan.Keep[0]
		if survivor.PublicIP == "" {
			return fmt.Errorf("control plane %s has no public address to retire the others through", survivor.InstanceName)
		}
		joined := ops.joined(survivor.PublicIP)
		for _, m := range plan.Retire {
			node := joined.NodeName(m.InstanceName, m.PrivateIP, m.PublicIP)
			if node == "" {
				node = m.InstanceName
			}
			log.Printf("Retiring control plane %s (node %s)", m.InstanceName, node)
			if err := ops.retire(survivor.PublicIP, m.PublicIP, node); err != nil {
				return fmt.Errorf("retiring control plane %s: %w", m.InstanceName, err)
			}
			if err := ops.removeBackend(ctx, m.InstanceName); err != nil {
				return fmt.Errorf("taking control plane %s out of the API load balancer: %w", m.InstanceName, err)
			}
			if err := ops.destroy(ctx, m); err != nil {
				return fmt.Errorf("deleting control plane %s: %w", m.InstanceName, err)
			}
		}
		return nil
	}
	if !plan.Bootstrap {
		return nil
	}
	apiIP, err := ops.ensureLB(ctx)
	if err != nil {
		return err
	}
	machines := append([]NodeInfo(nil), plan.Keep...)
	for _, name := range plan.Create {
		n, err := ops.create(ctx, name)
		if err != nil {
			return fmt.Errorf("creating control plane %s: %w", name, err)
		}
		machines = append(machines, n)
	}
	return ops.bootstrap(ctx, apiIP, machines)
}

// CompleteExistingCluster implements provider.ExistingClusterCompleter: `adhar
// up` reusing a compute-mode cluster brings its control plane to the count the
// configuration asks for (planControlPlaneChange). A single-control-plane
// cluster asked for one control plane is untouched — no SSH, no instance
// listing beyond reading whether an API address exists.
func (p *Provider) CompleteExistingCluster(ctx context.Context, spec *types.ClusterSpec, cluster *types.Cluster) error {
	if spec == nil || p.isManagedMode() {
		return nil
	}
	name := spec.Name
	if name == "" && cluster != nil {
		name = cluster.Name
	}
	clusterID := fmt.Sprintf("gcp/%s/%s", p.config.ProjectID, name)
	if p.isManagedCluster(ctx, clusterID) {
		return nil
	}
	desired := provider.ControlPlaneCount(spec)
	if desired > 1 && p.apiLB() == nil {
		// Without the clients, "no API address" cannot be told from "cannot
		// look": never call a highly available cluster single on that basis.
		return fmt.Errorf("cluster %s asks for %d control planes, and the Compute Engine load balancer clients could not be built", name, desired)
	}
	apiIP, haEndpoint, err := p.apiLBAddress(ctx, name)
	if err != nil {
		return err
	}
	if !haEndpoint && desired <= 1 {
		return nil
	}
	infra, err := p.getClusterInfrastructure(ctx, name)
	if err != nil {
		return err
	}
	naming := gcpNamingFor(name, infra.MasterNodes)
	plan, err := planControlPlaneChange(naming, infra.MasterNodes, desired, haEndpoint)
	if err != nil {
		return err
	}
	if len(plan.Retire) == 0 && !plan.Bootstrap {
		return nil
	}
	if plan.Bootstrap {
		// Only a run that builds or joins anything needs what a highly
		// available create needs (an open API, the load balancer clients).
		if err := p.checkHAControlPlane(spec); err != nil {
			return err
		}
	}
	if haEndpoint {
		p.recordAPIAddress(clusterID, apiIP)
	}
	signer, sshPubKey, err := provider.EnsureClusterSSHKey(name)
	if err != nil {
		return fmt.Errorf("failed to load cluster SSH key: %w", err)
	}
	zone := p.config.Zone
	ops := controlPlaneOps{
		ensureLB: func(ctx context.Context) (string, error) {
			return p.ensureAPILoadBalancer(ctx, name, zone, p.clusterNetworkName(clusterID))
		},
		create: func(ctx context.Context, instance string) (NodeInfo, error) {
			version := spec.Version
			if len(plan.Keep) > 0 && plan.Keep[0].PublicIP != "" {
				if v, verr := provider.ControlPlaneVersion(signer, gcpSSHUser, plan.Keep[0].PublicIP); verr == nil {
					version = v
				}
			}
			subnetURL := fmt.Sprintf("projects/%s/regions/%s/subnetworks/%s", p.config.ProjectID, p.config.Region, p.clusterSubnetName(clusterID))
			startup := provider.KubeadmNodePrepScript(provider.K8sMinorFromVersion(version))
			n, err := p.createComputeInstance(ctx, name, instance, subnetURL, p.config.controlPlaneSize(spec), true, sshPubKey, startup)
			if err != nil {
				return NodeInfo{}, err
			}
			p.rememberControlPlane(clusterID, *n)
			return *n, nil
		},
		bootstrap: func(ctx context.Context, ip string, machines []NodeInfo) error {
			_, err := bootstrapHAControlPlane(ctx, signer, gcpSSHUser, p.haBootstrap(signer, spec, zone, ip, naming, machines))
			return err
		},
		joined: func(ip string) provider.JoinedNodes { return kubeadmJoinedNodes(signer, gcpSSHUser, ip) },
		retire: func(survivorIP, departingIP, node string) error {
			return retireControlPlane(signer, gcpSSHUser, survivorIP, departingIP, node)
		},
		removeBackend: func(ctx context.Context, instance string) error {
			return p.removeAPIBackend(ctx, name, zone, instance)
		},
		destroy: func(ctx context.Context, m NodeInfo) error {
			z := m.Zone
			if z == "" {
				z = zone
			}
			if err := p.deleteInstance(ctx, m.InstanceName, z); err != nil {
				return err
			}
			p.forgetControlPlane(clusterID, m.InstanceName)
			return nil
		},
	}
	return applyControlPlaneChange(ctx, plan, ops)
}

// clusterNetworkName / clusterSubnetName are the network and subnet a cluster
// was built in: the recorded ones, else what createClusterInfrastructure names
// them.
func (p *Provider) clusterNetworkName(clusterID string) string {
	if infra, ok := p.clusters[clusterID]; ok && infra != nil && infra.NetworkName != "" {
		return infra.NetworkName
	}
	if p.config.VPCName != "" {
		return p.config.VPCName
	}
	return extractClusterName(clusterID) + "-network"
}

func (p *Provider) clusterSubnetName(clusterID string) string {
	if infra, ok := p.clusters[clusterID]; ok && infra != nil && infra.SubnetName != "" {
		return infra.SubnetName
	}
	if p.config.SubnetName != "" {
		return p.config.SubnetName
	}
	return extractClusterName(clusterID) + "-subnet"
}

// recordAPIAddress keeps the API address in the cluster's state.
func (p *Provider) recordAPIAddress(clusterID, ip string) {
	if t, ok := p.resourceTrackers[clusterID]; ok && t != nil && t.APIAddress != ip {
		t.APIAddress = ip
		t.UpdatedAt = time.Now()
		if err := p.saveState(); err != nil {
			log.Printf("Warning: failed to save provider state: %v", err)
		}
	}
}

// rememberControlPlane / forgetControlPlane keep the state file describing the
// control-plane instances that exist.
func (p *Provider) rememberControlPlane(clusterID string, n NodeInfo) {
	if infra, ok := p.clusters[clusterID]; ok && infra != nil {
		infra.MasterNodes = append(infra.MasterNodes, n)
	}
	if t, ok := p.resourceTrackers[clusterID]; ok && t != nil {
		t.Instances = unionStrings(t.Instances, []string{n.InstanceName})
		t.UpdatedAt = time.Now()
	}
	if err := p.saveState(); err != nil {
		log.Printf("Warning: failed to save provider state: %v", err)
	}
}

func (p *Provider) forgetControlPlane(clusterID, instance string) {
	if infra, ok := p.clusters[clusterID]; ok && infra != nil {
		kept := infra.MasterNodes[:0]
		for _, m := range infra.MasterNodes {
			if m.InstanceName != instance {
				kept = append(kept, m)
			}
		}
		infra.MasterNodes = kept
	}
	if t, ok := p.resourceTrackers[clusterID]; ok && t != nil {
		kept := t.Instances[:0]
		for _, i := range t.Instances {
			if i != instance {
				kept = append(kept, i)
			}
		}
		t.Instances = kept
		t.UpdatedAt = time.Now()
	}
	if err := p.saveState(); err != nil {
		log.Printf("Warning: failed to save provider state: %v", err)
	}
}

// upgradeTargets splits a cluster's control planes for KubeadmUpgradeCluster:
// the first reachable one runs `kubeadm upgrade apply`, every OTHER one is an
// otherControlPlaneIP (`kubeadm upgrade node`). A single control plane yields
// no others — the upgrade is exactly what it always was.
func upgradeTargets(masters []NodeInfo) (first string, others []string, err error) {
	for _, m := range sortControlPlanes(masters) {
		if m.PublicIP == "" {
			continue
		}
		if first == "" {
			first = m.PublicIP
			continue
		}
		others = append(others, m.PublicIP)
	}
	if first == "" {
		return "", nil, fmt.Errorf("no reachable control-plane instance")
	}
	if len(others)+1 < len(masters) {
		// A control plane left on the old version is a version skew the next
		// upgrade cannot cross; refuse rather than half-upgrade.
		return "", nil, fmt.Errorf("%d of %d control planes have no public address; every control plane must be upgraded together",
			len(masters)-len(others)-1, len(masters))
	}
	return first, others, nil
}
