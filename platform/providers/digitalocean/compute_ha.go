package digitalocean

// Highly available control planes for compute mode on DigitalOcean: N (odd)
// kubeadm control-plane droplets with stacked etcd behind a DigitalOcean Load
// Balancer that forwards TCP 6443 to them (provider.BootstrapHAControlPlane
// does the kubeadm side; this file owns the droplets and the load balancer).
//
// The load balancer is created BEFORE any control-plane droplet and is the
// cluster's controlPlaneEndpoint. That ordering doubles as the record of how a
// cluster was built: a cluster whose control plane exists while no API load
// balancer does was built with a single control plane on its own address, and
// it is refused before a droplet is created rather than half converted.
//
// Firewall: nothing to add. The cluster firewall already opens 6443 to
// everywhere (the load balancer's health checks and forwarded connections come
// from DigitalOcean's own addresses), and every port between droplets carrying
// the cluster tag and within the VPC — etcd's 2379-2380 and the kubelet's 10250
// among them.

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/digitalocean/godo"
	"golang.org/x/crypto/ssh"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// computeAPILoadBalancerName is the deterministic name of a cluster's API load
// balancer, how teardown and re-runs find it on a rediscovered cluster.
func computeAPILoadBalancerName(cluster string) string {
	return "adhar-" + computeClusterName(cluster) + "-api"
}

// apiLBPollInterval and apiLBReadyTimeout bound the wait for a new load
// balancer to become active with an address (variables for tests).
var (
	apiLBPollInterval = 10 * time.Second
	apiLBReadyTimeout = 10 * time.Minute
)

// apiLoadBalancerRequest is the API load balancer: plain TCP 6443 passthrough
// (the API server terminates TLS itself, with the load balancer's address in
// its certificate), health-checked on the same port, in the cluster's VPC so it
// reaches the droplets on their private addresses, tagged with the cluster tag.
// It starts with NO droplets: provider.BootstrapHAControlPlane adds each
// control plane at the moment it may serve (the first before `kubeadm init`,
// the others after they joined), which a tag selector could not express.
func apiLoadBalancerRequest(cluster, region, vpcUUID string) *godo.LoadBalancerRequest {
	return &godo.LoadBalancerRequest{
		Name:     computeAPILoadBalancerName(cluster),
		Region:   region,
		SizeUnit: 1,
		VPCUUID:  vpcUUID,
		Tags:     []string{computeClusterTag(cluster)},
		ForwardingRules: []godo.ForwardingRule{{
			EntryProtocol: "tcp", EntryPort: provider.APIServerPort,
			TargetProtocol: "tcp", TargetPort: provider.APIServerPort,
		}},
		HealthCheck: &godo.HealthCheck{
			Protocol: "tcp", Port: provider.APIServerPort,
			CheckIntervalSeconds: 3, ResponseTimeoutSeconds: 3, HealthyThreshold: 2, UnhealthyThreshold: 2,
		},
	}
}

// isComputeAPILoadBalancer reports whether lb is the API load balancer of the
// named cluster: by its name, or by the cluster tag it was created with (DO
// tags exist only from creation, and the CCM's own load balancers carry none of
// ours).
func isComputeAPILoadBalancer(lb godo.LoadBalancer, cluster string) bool {
	if lb.Name == computeAPILoadBalancerName(cluster) {
		return true
	}
	tag := computeClusterTag(cluster)
	for _, t := range lb.Tags {
		if t == tag {
			return true
		}
	}
	return false
}

// findAPILoadBalancer returns the cluster's API load balancer, nil when there
// is none. A listing failure is an error, never "none": a re-run that guessed
// would either refuse a highly available cluster as a single one or create a
// second load balancer beside the first.
func (p *Provider) findAPILoadBalancer(ctx context.Context, cluster string) (*godo.LoadBalancer, error) {
	opts := &godo.ListOptions{Page: 1, PerPage: 200}
	for {
		lbs, resp, err := p.client.LoadBalancers.List(ctx, opts)
		if err != nil {
			return nil, fmt.Errorf("listing load balancers to find %s: %w", computeAPILoadBalancerName(cluster), err)
		}
		for i := range lbs {
			if lbs[i].Name == computeAPILoadBalancerName(cluster) {
				return &lbs[i], nil
			}
		}
		if resp == nil || resp.Links == nil || resp.Links.IsLastPage() {
			return nil, nil
		}
		current, err := resp.Links.CurrentPage()
		if err != nil {
			return nil, nil
		}
		opts.Page = current + 1
	}
}

// ensureAPILoadBalancer finds or creates the API load balancer and waits until
// it is active with an address.
func (p *Provider) ensureAPILoadBalancer(ctx context.Context, cluster, vpcUUID string) (*godo.LoadBalancer, error) {
	lb, err := p.findAPILoadBalancer(ctx, cluster)
	if err != nil {
		return nil, err
	}
	if lb == nil {
		log.Printf("Creating API load balancer %s (TCP %d)", computeAPILoadBalancerName(cluster), provider.APIServerPort)
		if lb, _, err = p.client.LoadBalancers.Create(ctx, apiLoadBalancerRequest(cluster, p.config.Region, vpcUUID)); err != nil {
			return nil, fmt.Errorf("creating API load balancer %s: %w", computeAPILoadBalancerName(cluster), err)
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, apiLBReadyTimeout)
	defer cancel()
	for {
		if lb != nil && strings.EqualFold(lb.Status, "active") && lb.IP != "" {
			return lb, nil
		}
		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("API load balancer %s did not become active with an address within %s", computeAPILoadBalancerName(cluster), apiLBReadyTimeout)
		case <-time.After(apiLBPollInterval):
		}
		got, _, gerr := p.client.LoadBalancers.Get(ctx, lb.ID)
		if gerr == nil && got != nil {
			lb = got
		}
	}
}

// addAPIBackend puts one droplet behind the API load balancer. Idempotent: a
// droplet already behind it is left alone.
func (p *Provider) addAPIBackend(ctx context.Context, lbID string, dropletID int) error {
	lb, _, err := p.client.LoadBalancers.Get(ctx, lbID)
	if err != nil {
		return fmt.Errorf("reading API load balancer %s: %w", lbID, err)
	}
	for _, id := range lb.DropletIDs {
		if id == dropletID {
			return nil
		}
	}
	if _, err := p.client.LoadBalancers.AddDroplets(ctx, lbID, dropletID); err != nil {
		return fmt.Errorf("adding droplet %d to API load balancer %s: %w", dropletID, lb.Name, err)
	}
	return nil
}

// controlPlaneNames are the names of a cluster's n control-plane droplets:
// `<cluster>-cp-0…` (or `adhar-<cluster>-master-1…` on a legacy cluster).
func (n computeNaming) controlPlaneNames(count int) []string {
	out := make([]string, 0, count)
	for i := 0; i < count; i++ {
		if n.legacy {
			out = append(out, fmt.Sprintf("%smaster-%d", n.legacyPrefix(), i+1))
		} else {
			out = append(out, provider.ControlPlaneNodeName(n.cluster, i))
		}
	}
	return out
}

// haControlPlanePlan is what a highly available create does to the control
// planes the cluster already has.
type haControlPlanePlan struct {
	// Create are the control-plane droplets to create, by name.
	Create []string
	// Retire are existing control planes beyond the desired count, highest
	// index first.
	Retire []godo.Droplet
}

// planHAControlPlanes decides, before anything is created, how the cluster's
// existing control-plane droplets move to `desired`: refusing a single control
// plane built on its own address (control planes exist, no API load balancer
// does), an even count, and a shrink that could cost etcd its quorum.
func planHAControlPlanes(cluster string, naming computeNaming, existing []godo.Droplet, desired int, haveAPILB bool) (haControlPlanePlan, error) {
	var plan haControlPlanePlan
	var masters []godo.Droplet
	for _, d := range existing {
		if isComputeMasterDroplet(d) {
			masters = append(masters, d)
		}
	}
	if err := provider.ValidateControlPlaneChange(len(masters), desired); err != nil {
		return plan, fmt.Errorf("cluster %s: %w", cluster, err)
	}
	if len(masters) > 0 && !haveAPILB {
		return plan, fmt.Errorf("cluster %s has %d control plane(s) and no API load balancer (%s): it was built with a single "+
			"control plane on its own address, which its certificates and every kubeconfig name, so it cannot become highly "+
			"available in place — set controlPlaneReplicas: \"1\" in this environment's clusterConfig (enableHAMode alone "+
			"asks for 3), or build a new cluster", cluster, len(masters), computeAPILoadBalancerName(cluster))
	}
	want := map[string]bool{}
	for _, n := range naming.controlPlaneNames(desired) {
		want[n] = true
	}
	have := map[string]bool{}
	for _, d := range masters {
		have[d.Name] = true
		if !want[d.Name] {
			plan.Retire = append(plan.Retire, d)
		}
	}
	for _, n := range naming.controlPlaneNames(desired) {
		if !have[n] {
			plan.Create = append(plan.Create, n)
		}
	}
	sort.Slice(plan.Retire, func(i, j int) bool { return plan.Retire[i].Name > plan.Retire[j].Name })
	return plan, nil
}

// haControlPlane is a highly available control plane between its two phases:
// provisioned (load balancer + droplets) and bootstrapped.
type haControlPlane struct {
	cluster  string
	naming   computeNaming
	lb       *godo.LoadBalancer
	plan     haControlPlanePlan
	byName   map[string]godo.Droplet // every control-plane droplet, retiring ones included
	machines []provider.ControlPlaneMachine
}

// endpoint is the API load balancer's address.
func (h *haControlPlane) endpoint() string { return h.lb.IP }

// first is the first control plane's public IP, where cluster-wide steps run.
func (h *haControlPlane) first() string { return h.machines[0].PublicIP }

// provisionHAControlPlane plans the change (refusing what cannot be done
// before anything is created), then creates or adopts the API load balancer
// and the control-plane droplets. Workers are created after it and before
// bootstrapHA, so every droplet prepares in parallel.
func (p *Provider) provisionHAControlPlane(ctx context.Context, cluster string, naming computeNaming, existing []godo.Droplet,
	desired int, vpcUUID string, keyID int, size, userData string) (*haControlPlane, error) {
	lb, err := p.findAPILoadBalancer(ctx, cluster)
	if err != nil {
		return nil, err
	}
	plan, err := planHAControlPlanes(cluster, naming, existing, desired, lb != nil)
	if err != nil {
		return nil, err
	}
	if lb, err = p.ensureAPILoadBalancer(ctx, cluster, vpcUUID); err != nil {
		return nil, err
	}

	h := &haControlPlane{cluster: cluster, naming: naming, lb: lb, plan: plan, byName: map[string]godo.Droplet{}}
	for _, d := range existing {
		if isComputeMasterDroplet(d) {
			h.byName[d.Name] = d
		}
	}
	tag := computeClusterTag(cluster)
	for _, name := range plan.Create {
		d, err := p.createComputeDroplet(ctx, name, vpcUUID, keyID, size, userData, []string{tag, computeMasterTag})
		if err != nil {
			return nil, err
		}
		h.byName[name] = *d
	}
	for _, name := range naming.controlPlaneNames(desired) {
		d := h.byName[name]
		pub, _ := d.PublicIPv4()
		priv, _ := d.PrivateIPv4()
		m := provider.ControlPlaneMachine{Name: name, PublicIP: pub, PrivateIP: priv}
		if nn := naming.nodeName(name); len(nn) > 0 {
			m.NodeName = nn[0]
		}
		h.machines = append(h.machines, m)
	}
	return h, nil
}

// bootstrapHA bootstraps the control planes behind the load balancer, retires
// any beyond the desired count, and returns the worker join command.
func (p *Provider) bootstrapHA(ctx context.Context, signer ssh.Signer, h *haControlPlane, podCIDR string, apiServerExtraArgs map[string]string) (string, error) {
	joinCmd, err := bootstrapHAControlPlane(ctx, signer, computeSSHUser, provider.HAControlPlaneBootstrap{
		Endpoint:           h.endpoint(),
		Machines:           h.machines,
		PodCIDR:            podCIDR,
		APIServerExtraArgs: apiServerExtraArgs,
		Prepare: func(master provider.ControlPlaneMachine) error {
			// External CCM, no CSI startup taint: the same kubelet flags the
			// single control plane gets.
			return provider.EnableExternalCloudProvider(signer, computeSSHUser, master.PublicIP, master.PrivateIP, true, false, h.naming.identity(master.Name)...)
		},
		AddBackend: func(ctx context.Context, m provider.ControlPlaneMachine) error {
			return p.addAPIBackend(ctx, h.lb.ID, h.byName[m.Name].ID)
		},
	})
	if err != nil {
		return "", err
	}
	// h.byName holds every control plane now in the cluster, the ones about
	// to be retired included.
	if err := p.retireHAControlPlanes(ctx, signer, h.first(), h.lb.ID, len(h.byName), h.plan.Retire); err != nil {
		return "", err
	}
	return joinCmd, nil
}

// bootstrapHAControlPlane is provider.BootstrapHAControlPlane (a variable for
// tests).
var bootstrapHAControlPlane = provider.BootstrapHAControlPlane

// retireControlPlane is provider.RetireControlPlane (a variable for tests).
var retireControlPlane = provider.RetireControlPlane

// retireHAControlPlanes takes control planes beyond the desired count out of a
// cluster of `current`, one at a time and only within what etcd tolerates:
// each leaves etcd (RetireControlPlane, through the surviving first control
// plane), then the load balancer, then its droplet is deleted.
func (p *Provider) retireHAControlPlanes(ctx context.Context, signer ssh.Signer, survivorIP, lbID string, current int, retire []godo.Droplet) error {
	if len(retire) == 0 {
		return nil
	}
	if err := provider.ValidateControlPlaneRemoval(current, len(retire)); err != nil {
		return err
	}
	for _, d := range retire {
		pub, _ := d.PublicIPv4()
		log.Printf("Retiring control plane %s", d.Name)
		if err := retireControlPlane(signer, computeSSHUser, survivorIP, pub, d.Name); err != nil {
			return err
		}
		if _, err := p.client.LoadBalancers.RemoveDroplets(ctx, lbID, d.ID); err != nil {
			return fmt.Errorf("removing control plane %s from the API load balancer: %w", d.Name, err)
		}
		if _, err := p.client.Droplets.Delete(ctx, d.ID); err != nil {
			return fmt.Errorf("deleting control-plane droplet %s: %w", d.Name, err)
		}
	}
	return nil
}

// wantsHAControlPlane is whether a create takes the highly available path:
// the spec asks for several control planes, or the cluster already has several
// (whatever the spec now says — a shrink is planned there, and refused if etcd
// could lose quorum, rather than silently ignored by the single-control-plane
// path, which would adopt the first and build nothing).
func wantsHAControlPlane(spec *types.ClusterSpec, existing []godo.Droplet) bool {
	return provider.ControlPlaneCount(spec) > 1 || len(sortedMasters(existing)) > 1
}

// sortedMasters returns the cluster's control-plane droplets ordered by name,
// so the first control plane (`<cluster>-cp-0`) leads.
func sortedMasters(droplets []godo.Droplet) []godo.Droplet {
	var masters []godo.Droplet
	for _, d := range droplets {
		if isComputeMasterDroplet(d) {
			masters = append(masters, d)
		}
	}
	sort.Slice(masters, func(i, j int) bool { return masters[i].Name < masters[j].Name })
	return masters
}

// createHAComputeCluster is createComputeCluster for a highly available
// control plane: API load balancer and control-plane droplets, then the
// workers, then the kubeadm bootstrap through the load balancer.
func (p *Provider) createHAComputeCluster(ctx context.Context, spec *types.ClusterSpec, name string, naming computeNaming,
	existing []godo.Droplet, existingByName map[string]*godo.Droplet, vpcUUID string, keyID int, signer ssh.Signer, userData, k8sMinor string) (*types.Cluster, error) {
	desired := provider.ControlPlaneCount(spec)
	log.Printf("Building a highly available control plane: %d control planes behind API load balancer %s", desired, computeAPILoadBalancerName(name))
	tag := computeClusterTag(name)

	h, err := p.provisionHAControlPlane(ctx, name, naming, existing, desired, vpcUUID, keyID, p.config.controlPlaneSize(spec), userData)
	if err != nil {
		return nil, err
	}
	workerDroplets, err := p.ensureComputeWorkers(ctx, spec, naming, existingByName, vpcUUID, keyID, tag, userData)
	if err != nil {
		return nil, err
	}
	joinCmd, err := p.bootstrapHA(ctx, signer, h, provider.PodCIDROrDefault(spec), spec.ControlPlane.APIServer.ExtraArgs)
	if err != nil {
		return nil, err
	}
	if err := p.joinComputeWorkers(ctx, signer, h.first(), joinCmd, workerDroplets, naming); err != nil {
		return nil, err
	}
	if err := p.installDOCloudIntegration(signer, h.first(), vpcUUID, computeVolumeTag(tag, spec.ClusterInstallID)); err != nil {
		return nil, err
	}

	cluster := &types.Cluster{
		ID:        tag,
		Name:      name,
		Provider:  "digitalocean",
		Region:    p.config.Region,
		Version:   k8sMinor,
		Status:    types.ClusterStatusRunning,
		Endpoint:  provider.APIEndpointURL(h.endpoint()),
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		Metadata: map[string]interface{}{
			"mode":            "compute",
			"region":          p.config.Region,
			"vpc":             vpcUUID,
			"masterIP":        h.first(),
			"controlPlanes":   desired,
			"apiLoadBalancer": h.endpoint(),
			"workerNodes":     len(workerDroplets),
		},
	}
	p.clusters[cluster.ID] = cluster
	log.Printf("Self-managed cluster %q is up: API %s (%d control planes, %d workers). Nodes stay NotReady until the platform bootstrap installs Cilium.",
		name, cluster.Endpoint, desired, len(workerDroplets))
	return cluster, nil
}

// kubeadmUpgradeCluster is provider.KubeadmUpgradeCluster (a variable for
// tests).
var kubeadmUpgradeCluster = provider.KubeadmUpgradeCluster

// upgradeTargets splits a cluster's droplets for an upgrade: the first control
// plane (by name — `upgrade apply` runs there), every OTHER control plane
// (`upgrade node`, one at a time; none on a single-control-plane cluster, so
// its upgrade is unchanged) and the workers. Droplets without a public IP are
// unreachable and skipped.
func upgradeTargets(droplets []godo.Droplet) (first string, otherMasters, workers []string) {
	for _, d := range sortedMasters(droplets) {
		ip, _ := d.PublicIPv4()
		if ip == "" {
			continue
		}
		if first == "" {
			first = ip
		} else {
			otherMasters = append(otherMasters, ip)
		}
	}
	for _, d := range droplets {
		ip, _ := d.PublicIPv4()
		if ip == "" || isComputeMasterDroplet(d) {
			continue
		}
		workers = append(workers, ip)
	}
	return first, otherMasters, workers
}

// computeAPIEndpoint is the https URL of a cluster's API load balancer, "" when
// it has none or it cannot be read.
func (p *Provider) computeAPIEndpoint(cluster string) string {
	if p.client == nil || p.client.LoadBalancers == nil {
		return ""
	}
	lb, err := p.findAPILoadBalancer(context.Background(), cluster)
	if err != nil || lb == nil || lb.IP == "" {
		return ""
	}
	return provider.APIEndpointURL(lb.IP)
}
