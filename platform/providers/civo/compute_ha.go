package civo

// Highly available control planes for Civo compute mode: N (odd) kubeadm
// control planes with stacked etcd behind a Civo load balancer that forwards
// TCP 6443 (provider.BootstrapHAControlPlane holds the kubeadm side; see
// platform/providers/kubeadm_ha.go).
//
// The load balancer — `adhar-<cluster>-api` — lives in the cluster's network
// and reaches the control planes on their PRIVATE addresses; it shares the
// cluster firewall (which already opens 6443 to the internet and everything
// inside the network, etcd's 2379-2380 and the kubelet's 10250 included), so
// it neither needs nor leaks a firewall of its own. Its public IP is the
// cluster's API endpoint: the API server certificate, admin.conf, every
// kubelet.conf and the kubeconfig the CLI saves name it.
//
// Managed Civo is NOT this: Civo hosts the k3s server there and offers no HA
// control plane, so managed mode still refuses one (validateClusterSpec,
// managedControlPlaneChecks).

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/civo/civogo"
	"golang.org/x/crypto/ssh"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// computeAPILBName is the API load balancer of a compute cluster.
func computeAPILBName(cluster string) string {
	return "adhar-" + computeClusterName(cluster) + "-api"
}

// controlPlaneName names the i-th control plane (from 0) in the cluster's
// scheme: `<cluster>-cp-<i>`, or `adhar-<cluster>-master-<i+1>` on a legacy
// cluster (whose masterName is master-1).
func (n computeNaming) controlPlaneName(i int) string {
	if n.legacy {
		return fmt.Sprintf("%smaster-%d", n.legacyPrefix(), i+1)
	}
	return provider.ControlPlaneNodeName(n.cluster, i)
}

// apiLBBackend is one control plane behind the API load balancer: plain TCP
// 6443 to its private address, health-checked on the same port.
func apiLBBackend(privateIP string) civogo.LoadBalancerBackendConfig {
	return civogo.LoadBalancerBackendConfig{
		IP:              privateIP,
		Protocol:        "TCP",
		SourcePort:      provider.APIServerPort,
		TargetPort:      provider.APIServerPort,
		HealthCheckPort: provider.APIServerPort,
	}
}

// civoAPILBPollInterval and civoAPILBWait bound the wait for the API load
// balancer's public IP (variables so tests do not wait).
var (
	civoAPILBPollInterval = 10 * time.Second
	civoAPILBWait         = 10 * time.Minute
)

// findComputeAPILB returns the cluster's API load balancer, or nil when there
// is none. A failed listing is an error, never "none": creating one on that
// guess gives the cluster a second load balancer of the same name.
func (p *Provider) findComputeAPILB(cluster string) (*civogo.LoadBalancer, error) {
	lbs, err := p.client.ListLoadBalancers()
	if err != nil {
		return nil, fmt.Errorf("listing Civo load balancers to find %s: %w", computeAPILBName(cluster), err)
	}
	want := computeAPILBName(cluster)
	for i := range lbs {
		if lbs[i].Name == want {
			return &lbs[i], nil
		}
	}
	return nil, nil
}

// ensureComputeAPILB returns the cluster's API load balancer, creating it with
// the FIRST control plane as its only backend when it does not exist, and
// waits until it has a public IP. The first control plane is behind it from
// the start because `kubeadm init` reaches the API through it; the others are
// added only once they serve (addComputeAPIBackend).
func (p *Provider) ensureComputeAPILB(ctx context.Context, cluster, networkID, firewallID, firstControlPlaneIP string) (*civogo.LoadBalancer, error) {
	lb, err := p.findComputeAPILB(cluster)
	if err != nil {
		return nil, err
	}
	if lb == nil {
		if firstControlPlaneIP == "" {
			return nil, fmt.Errorf("the first control plane of %s has no private address for the API load balancer", cluster)
		}
		log.Printf("Creating API load balancer %s (TCP %d → control planes)", computeAPILBName(cluster), provider.APIServerPort)
		lb, err = p.client.CreateLoadBalancer(&civogo.LoadBalancerConfig{
			Region:     p.config.Region,
			Name:       computeAPILBName(cluster),
			NetworkID:  networkID,
			Algorithm:  "round_robin",
			Backends:   []civogo.LoadBalancerBackendConfig{apiLBBackend(firstControlPlaneIP)},
			FirewallID: firewallID,
		})
		if err != nil {
			return nil, fmt.Errorf("creating API load balancer %s: %w", computeAPILBName(cluster), err)
		}
	}
	return p.waitForComputeAPILB(ctx, lb)
}

// waitForComputeAPILB polls the load balancer until it reports a public IP.
func (p *Provider) waitForComputeAPILB(ctx context.Context, lb *civogo.LoadBalancer) (*civogo.LoadBalancer, error) {
	waitCtx, cancel := context.WithTimeout(ctx, civoAPILBWait)
	defer cancel()
	for {
		if lb != nil && lb.PublicIP != "" {
			return lb, nil
		}
		if lb != nil && strings.EqualFold(lb.State, "failed") {
			return nil, fmt.Errorf("API load balancer %s failed to provision", lb.Name)
		}
		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("API load balancer %s has no public IP after %s", lb.Name, civoAPILBWait)
		case <-time.After(civoAPILBPollInterval):
		}
		got, err := p.client.GetLoadBalancer(lb.ID)
		if err != nil {
			log.Printf("Reading API load balancer %s: %v", lb.Name, err)
			continue
		}
		lb = got
	}
}

// setComputeAPIBackends replaces the API load balancer's backend list. Civo's
// update takes the whole list, so add and remove both go through here.
func (p *Provider) setComputeAPIBackends(lb *civogo.LoadBalancer, ips []string) error {
	backends := make([]civogo.LoadBalancerBackendConfig, 0, len(ips))
	for _, ip := range ips {
		backends = append(backends, apiLBBackend(ip))
	}
	_, err := p.client.UpdateLoadBalancer(lb.ID, &civogo.LoadBalancerUpdateConfig{
		Region:     p.config.Region,
		Name:       lb.Name,
		Algorithm:  lb.Algorithm,
		Backends:   backends,
		FirewallID: lb.FirewallID,
	})
	if err != nil {
		return fmt.Errorf("updating the backends of API load balancer %s: %w", lb.Name, err)
	}
	return nil
}

// apiBackendIPs lists the addresses a load balancer forwards to.
func apiBackendIPs(lb *civogo.LoadBalancer) []string {
	out := make([]string, 0, len(lb.Backends))
	for _, b := range lb.Backends {
		out = append(out, b.IP)
	}
	return out
}

// addComputeAPIBackend puts a control plane behind the API load balancer.
// Idempotent: a control plane already there is left alone, with no API call.
func (p *Provider) addComputeAPIBackend(cluster, privateIP string) error {
	lb, err := p.findComputeAPILB(cluster)
	if err != nil {
		return err
	}
	if lb == nil {
		return fmt.Errorf("API load balancer %s does not exist", computeAPILBName(cluster))
	}
	ips := apiBackendIPs(lb)
	for _, ip := range ips {
		if ip == privateIP {
			return nil
		}
	}
	return p.setComputeAPIBackends(lb, append(ips, privateIP))
}

// removeComputeAPIBackend takes a control plane out of the API load balancer.
func (p *Provider) removeComputeAPIBackend(cluster, privateIP string) error {
	lb, err := p.findComputeAPILB(cluster)
	if err != nil || lb == nil {
		return err
	}
	var keep []string
	for _, ip := range apiBackendIPs(lb) {
		if ip != privateIP {
			keep = append(keep, ip)
		}
	}
	if len(keep) == len(lb.Backends) {
		return nil
	}
	return p.setComputeAPIBackends(lb, keep)
}

// apiLBQuotaShortfall is the load-balancer line a highly available create
// would exceed, or "". Unlike the Gateway's, the API load balancer is not
// optional: without it no control plane can be reached.
func apiLBQuotaShortfall(q *civogo.Quota) string {
	if q == nil || q.LoadBalancerCountLimit <= 0 {
		return ""
	}
	if q.LoadBalancerCountUsage+1 > q.LoadBalancerCountLimit {
		return fmt.Sprintf("load balancers: need 1 for the API, %d of %d already in use", q.LoadBalancerCountUsage, q.LoadBalancerCountLimit)
	}
	return ""
}

// sortedComputeMasters returns the control-plane instances, by hostname, so
// `<cluster>-cp-0` (the member that ran `kubeadm init`) comes first.
func sortedComputeMasters(instances []civogo.Instance) []civogo.Instance {
	var masters []civogo.Instance
	for i := range instances {
		if isComputeMaster(&instances[i]) {
			masters = append(masters, instances[i])
		}
	}
	sort.SliceStable(masters, func(i, j int) bool { return masters[i].Hostname < masters[j].Hostname })
	return masters
}

// haShrinkPlan names the control planes a highly available cluster must lose
// to come down to `desired`: every control-plane instance that is not one of
// the desired names, highest name first (the youngest). It refuses a removal
// that could cost etcd its quorum (provider.ValidateControlPlaneRemoval).
func haShrinkPlan(masters []civogo.Instance, desiredNames map[string]bool) ([]civogo.Instance, error) {
	var extra []civogo.Instance
	for _, m := range masters {
		if !desiredNames[m.Hostname] {
			extra = append(extra, m)
		}
	}
	if len(extra) == 0 {
		return nil, nil
	}
	if err := provider.ValidateControlPlaneRemoval(len(masters), len(extra)); err != nil {
		return nil, err
	}
	sort.SliceStable(extra, func(i, j int) bool { return extra[i].Hostname > extra[j].Hostname })
	return extra, nil
}

// bootstrapHA is provider.BootstrapHAControlPlane (a variable so the Civo side
// of the create can be tested without SSH).
var bootstrapHA = provider.BootstrapHAControlPlane

// retireControlPlane is provider.RetireControlPlane, for the same reason.
var retireControlPlane = provider.RetireControlPlane

// initialisedEndpoint is provider.InitialisedControlPlaneEndpoint, likewise.
var initialisedEndpoint = provider.InitialisedControlPlaneEndpoint

// haComputeInfra is what the shared create steps already resolved.
type haComputeInfra struct {
	name, tag                                string
	networkID, firewallID, sshKeyID, imageID string
	userData                                 string
	signer                                   ssh.Signer
	naming                                   computeNaming
	existing                                 []civogo.Instance
}

// haControlPlane is a highly available control plane once its machines and
// load balancer exist: the control planes in order (cp-0 first), the load
// balancer, and the members to remove because the spec asks for fewer.
type haControlPlane struct {
	cps   []*civogo.Instance
	lb    *civogo.LoadBalancer
	extra []civogo.Instance
}

// provisionHAControlPlane creates (or adopts) the control-plane instances and
// the API load balancer. Nothing is joined yet — the caller creates the
// workers next, so every machine prepares in parallel — and every refusal
// (a single-control-plane cluster, a load-balancer quota, a quorum-breaking
// shrink) comes BEFORE anything is created.
func (p *Provider) provisionHAControlPlane(ctx context.Context, spec *types.ClusterSpec, infra haComputeInfra) (*haControlPlane, error) {
	count := provider.ControlPlaneCount(spec)
	masters := sortedComputeMasters(infra.existing)

	lb, err := p.findComputeAPILB(infra.name)
	if err != nil {
		return nil, err
	}
	// An existing control plane with no API load balancer is either a cluster
	// built with ONE control plane (initialised on its own address — it cannot
	// become highly available in place) or a highly available create that
	// stopped before the load balancer existed (never initialised). Tell them
	// apart on the machine itself, before anything is created for the second.
	if lb == nil && len(masters) > 0 {
		ep, err := initialisedEndpoint(infra.signer, computeSSHUser, masters[0].PublicIP)
		if err != nil {
			return nil, err
		}
		if ep != "" {
			return nil, fmt.Errorf("cluster %s was built with a single control plane (API endpoint %s) and cannot become highly "+
				"available in place: its certificates and every kubeconfig name that machine's address. Set controlPlaneReplicas: 1 "+
				"for this cluster (enableHAMode alone now asks for three), or build a new one", infra.name, ep)
		}
	}
	if lb == nil {
		if q, err := p.client.GetQuota(); err == nil {
			if short := apiLBQuotaShortfall(q); short != "" {
				return nil, fmt.Errorf("the Civo account cannot hold this cluster's API load balancer (%s); request an increase at https://dashboard.civo.com/quota", short)
			}
		}
	}

	desired := map[string]bool{}
	for i := 0; i < count; i++ {
		desired[infra.naming.controlPlaneName(i)] = true
	}
	// Refuse a quorum-breaking shrink BEFORE touching the cluster.
	extra, err := haShrinkPlan(masters, desired)
	if err != nil {
		return nil, fmt.Errorf("cluster %s: %w", infra.name, err)
	}

	byName := map[string]*civogo.Instance{}
	for i := range infra.existing {
		byName[infra.existing[i].Hostname] = &infra.existing[i]
	}
	size := p.config.controlPlaneSize(spec)
	ha := &haControlPlane{extra: extra}
	for i := 0; i < count; i++ {
		host := infra.naming.controlPlaneName(i)
		if inst := byName[host]; inst != nil {
			log.Printf("Adopting existing control-plane instance %s", host)
			ha.cps = append(ha.cps, inst)
		} else {
			inst, err := p.createComputeInstance(ctx, host, infra.networkID, infra.firewallID, infra.sshKeyID, infra.imageID, size, infra.userData, []string{infra.tag, computeMasterTag})
			if err != nil {
				return nil, err
			}
			ha.cps = append(ha.cps, inst)
		}
		// The load balancer right after the first control plane exists: it is
		// the cluster's endpoint, and `kubeadm init` on cp-0 goes through it.
		if i == 0 {
			if ha.lb, err = p.ensureComputeAPILB(ctx, infra.name, infra.networkID, infra.firewallID, ha.cps[0].PrivateIP); err != nil {
				return nil, err
			}
		}
	}
	return ha, nil
}

// bootstrapHAControlPlane runs kubeadm on the control planes
// (provider.BootstrapHAControlPlane), then retires the members the spec no
// longer asks for, and returns the command a worker joins with.
func (p *Provider) bootstrapHAControlPlane(ctx context.Context, spec *types.ClusterSpec, infra haComputeInfra, ha *haControlPlane) (string, error) {
	machines := make([]provider.ControlPlaneMachine, 0, len(ha.cps))
	for _, inst := range ha.cps {
		m := provider.ControlPlaneMachine{Name: inst.Hostname, PublicIP: inst.PublicIP, PrivateIP: inst.PrivateIP}
		if nn := infra.naming.nodeName(inst.Hostname); len(nn) > 0 {
			m.NodeName = nn[0]
		}
		machines = append(machines, m)
	}
	naming := infra.naming
	joinCmd, err := bootstrapHA(ctx, infra.signer, computeSSHUser, provider.HAControlPlaneBootstrap{
		Endpoint:           ha.lb.PublicIP,
		Machines:           machines,
		PodCIDR:            provider.PodCIDROrDefault(spec),
		APIServerExtraArgs: spec.ControlPlane.APIServer.ExtraArgs,
		// No cloud provider and no CSI startup taint, exactly as the single
		// control plane (civoComputeHasExternalCCM).
		Prepare: func(master provider.ControlPlaneMachine) error {
			return provider.EnableExternalCloudProvider(infra.signer, computeSSHUser, master.PublicIP, master.PrivateIP, civoComputeHasExternalCCM, civoComputeHasExternalCCM, naming.identity(master.Name)...)
		},
		AddBackend: func(_ context.Context, master provider.ControlPlaneMachine) error {
			return p.addComputeAPIBackend(infra.name, master.PrivateIP)
		},
	})
	if err != nil {
		return "", err
	}

	// Members beyond the desired count leave one at a time, each removed from
	// etcd through the first control plane before it leaves the load balancer
	// and its instance goes.
	for _, inst := range ha.extra {
		node := inst.Hostname
		if nn := infra.naming.nodeName(inst.Hostname); len(nn) > 0 {
			node = nn[0]
		}
		log.Printf("Removing control plane %s (cluster %s asks for %d)", inst.Hostname, infra.name, len(ha.cps))
		if err := retireControlPlane(infra.signer, computeSSHUser, ha.cps[0].PublicIP, inst.PublicIP, node); err != nil {
			return "", err
		}
		if err := p.removeComputeAPIBackend(infra.name, inst.PrivateIP); err != nil {
			return "", err
		}
		if _, err := p.client.DeleteInstance(inst.ID); err != nil && !civoNotFound(err) {
			return "", fmt.Errorf("deleting control plane %s: %w", inst.Hostname, err)
		}
	}
	return joinCmd, nil
}

// computeAPIEndpoints maps cluster name → API load balancer public IP, for
// discovery (one listing for every cluster). Nil when the listing fails: the
// clusters are then reported on their first control plane, as before.
func (p *Provider) computeAPIEndpoints() map[string]string {
	lbs, err := p.client.ListLoadBalancers()
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, lb := range lbs {
		if strings.HasPrefix(lb.Name, "adhar-") && strings.HasSuffix(lb.Name, "-api") && lb.PublicIP != "" {
			out[strings.TrimSuffix(strings.TrimPrefix(lb.Name, "adhar-"), "-api")] = lb.PublicIP
		}
	}
	return out
}

// singleControlPlaneShrinkRefusal refuses a single-control-plane create over a
// cluster that already has several: coming down to one cannot keep etcd's
// quorum in one step, and adopting just the first would leave the others
// running, voting, and behind a load balancer nothing manages any more.
func singleControlPlaneShrinkRefusal(cluster string, existing []civogo.Instance) error {
	masters := sortedComputeMasters(existing)
	if len(masters) <= 1 {
		return nil
	}
	if err := provider.ValidateControlPlaneRemoval(len(masters), len(masters)-1); err != nil {
		return fmt.Errorf("cluster %s: %w", cluster, err)
	}
	return nil
}
