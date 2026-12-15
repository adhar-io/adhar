package custom

// Highly available control planes on bring-your-own hosts.
//
// Every cloud provider builds the API load balancer a highly available control
// plane stands behind. Here there is no cloud: the operator brings the hosts
// AND the address in front of them — an HAProxy/nginx TCP load balancer, a
// hardware load balancer, or a virtual IP the control planes hold themselves
// (keepalived, kube-vip) — and names it `controlPlaneEndpoint`. It must
// forward TCP 6443 to every host in masterIPs and health-check them on 6443,
// and it must already reach the FIRST of them when `adhar up` starts: that
// host's `kubeadm init` reaches its own API through it.
//
// With an endpoint the hosts are bootstrapped by provider.BootstrapHAControlPlane
// (kubeadm init --control-plane-endpoint --upload-certs on the first, `kubeadm
// join --control-plane` on the rest, stacked etcd), whatever their number — one
// included, which lets a cluster built on one host grow to three later by adding
// hosts to masterIPs and re-running the create. Without one the single host is
// initialised on its own address exactly as before, and cannot grow.

import (
	"context"
	"fmt"
	"log"
	"net"
	"strings"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"

	"golang.org/x/crypto/ssh"
)

// parseControlPlaneEndpoint reads the operator's controlPlaneEndpoint: a host
// (IP or DNS name), optionally with port 6443 and an https:// scheme. Any other
// port is refused: kubeadm would accept it, but every kubeconfig, firewall rule
// and health check in this platform assumes the API on 6443.
func parseControlPlaneEndpoint(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimSuffix(s, "/")
	if s == "" {
		return "", nil
	}
	if strings.ContainsAny(s, "/ \t'\"") {
		return "", fmt.Errorf("controlPlaneEndpoint %q is not a host or host:port", raw)
	}
	host := s
	if h, port, err := net.SplitHostPort(s); err == nil {
		if port != fmt.Sprint(provider.APIServerPort) {
			return "", fmt.Errorf("controlPlaneEndpoint %q: the API must be served on port %d, not %s", raw, provider.APIServerPort, port)
		}
		host = h
	} else if strings.Count(s, ":") == 1 {
		return "", fmt.Errorf("controlPlaneEndpoint %q is not a host or host:port: %v", raw, err)
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return "", fmt.Errorf("controlPlaneEndpoint %q names no host", raw)
	}
	return host, nil
}

// validateControlPlanes checks the control-plane hosts before anything runs on
// them: an odd number (etcd's quorum), every host once, no host both a control
// plane and a worker (scaling the workers would then drain and `kubeadm reset`
// a control plane), and an endpoint that is not one of the control planes —
// with more than one host, the endpoint IS what makes the control plane highly
// available, and one control plane's own address dies with it.
func validateControlPlanes(cfg *Config) error {
	if err := provider.ValidateControlPlaneCount(len(cfg.MasterIPs)); err != nil {
		return fmt.Errorf("masterIPs: %w", err)
	}
	seen := map[string]bool{}
	for _, ip := range cfg.MasterIPs {
		if seen[ip] {
			return fmt.Errorf("masterIPs lists %s twice", ip)
		}
		seen[ip] = true
	}
	for _, ip := range cfg.WorkerIPs {
		if seen[ip] {
			return fmt.Errorf("host %s is in both masterIPs and workerIPs; a host is either a control plane or a worker", ip)
		}
	}
	if len(cfg.MasterIPs) > 1 {
		if cfg.ControlPlaneEndpoint == "" {
			return fmt.Errorf("%d control-plane hosts need controlPlaneEndpoint: the address of a TCP load balancer or virtual IP "+
				"that forwards port %d to every host in masterIPs (see docs/CUSTOM_PROVIDER.md)", len(cfg.MasterIPs), provider.APIServerPort)
		}
		if seen[cfg.ControlPlaneEndpoint] {
			return fmt.Errorf("controlPlaneEndpoint %s is one of the control-plane hosts; it must be a load balancer or virtual IP in front of all of them", cfg.ControlPlaneEndpoint)
		}
	}
	return nil
}

// endpointMode reports whether the control plane stands behind the operator's
// controlPlaneEndpoint (BootstrapHAControlPlane) rather than on its one host's
// own address.
func (p *Provider) endpointMode() bool {
	return p.config.ControlPlaneEndpoint != ""
}

// apiEndpointURL is the cluster's API: the operator's endpoint, or the single
// control plane's address.
func (p *Provider) apiEndpointURL() string {
	if p.endpointMode() {
		return provider.APIEndpointURL(p.config.ControlPlaneEndpoint)
	}
	return fmt.Sprintf("https://%s:6443", p.masterIP())
}

// checkSpecControlPlanes refuses a spec whose control-plane count disagrees
// with masterIPs. The hosts ARE the control plane here, so masterIPs decides;
// a spec asking for a number of its own is only checked against it.
func (p *Provider) checkSpecControlPlanes(spec *types.ClusterSpec) error {
	if spec.ControlPlane.Replicas <= 1 && !spec.ControlPlane.HighAvailability {
		return nil
	}
	if want := provider.ControlPlaneCount(spec); want != len(p.config.MasterIPs) {
		return fmt.Errorf("the cluster spec asks for %d control planes and masterIPs lists %d; on the custom provider the control planes are the hosts in masterIPs", want, len(p.config.MasterIPs))
	}
	return nil
}

// controlPlaneMachines describes the control-plane hosts for
// BootstrapHAControlPlane. A host has one address, used both to reach it and
// as the address it advertises. A host already in the cluster keeps the node
// name it registered under; a new one takes the lowest `<cluster>-cp-<n>` no
// node holds, so re-ordering masterIPs never hands one host another's name. On
// a cluster whose control planes registered under their hostnames (built
// before simple names), every new control plane joins under its hostname too.
func controlPlaneMachines(cluster string, masterIPs []string, joined provider.JoinedNodes) []provider.ControlPlaneMachine {
	group := provider.GroupNaming{Prefix: provider.ControlPlaneNamePrefix(cluster), First: 0}
	legacy := false
	for _, ip := range masterIPs {
		if name := joined.NodeAt[ip]; name != "" && !group.IsMember(name) {
			legacy = true
		}
	}
	var existing []string
	for name := range joined.Names {
		if group.IsMember(name) {
			existing = append(existing, name)
		}
	}
	var pending []string
	for _, ip := range masterIPs {
		if !joined.Has("", ip) {
			pending = append(pending, ip)
		}
	}
	add, _ := group.Plan(existing, len(existing)+len(pending))
	names := map[string]string{}
	for i, ip := range pending {
		names[ip] = add[i]
	}

	machines := make([]provider.ControlPlaneMachine, 0, len(masterIPs))
	for _, ip := range masterIPs {
		m := provider.ControlPlaneMachine{Name: ip, PublicIP: ip, PrivateIP: ip}
		switch {
		case joined.NodeAt[ip] != "":
			m.NodeName = joined.NodeAt[ip]
		case !legacy:
			m.NodeName = names[ip]
		}
		machines = append(machines, m)
	}
	return machines
}

// clusterMembers asks each control-plane host in turn which nodes the cluster
// has, and returns the first answer that lists any, with the host that gave
// it. Nothing answering means a new cluster.
func (p *Provider) clusterMembers(signer ssh.Signer) (provider.JoinedNodes, string) {
	for _, ip := range p.config.MasterIPs {
		if j := joinedNodes(signer, p.config.SSHUser, ip); len(j.Addresses) > 0 || len(j.Names) > 0 {
			return j, ip
		}
	}
	return provider.JoinedNodes{}, ""
}

// firstHostCheck refuses a create whose FIRST masterIPs host is not in a
// cluster that already exists. The first host is the one `kubeadm init` runs
// on when it is not initialised — so with a new host moved to the front of the
// list, the create would build a SECOND cluster on it, beside the one the other
// hosts serve.
func firstHostCheck(masterIPs []string, joined provider.JoinedNodes, answeredBy string) error {
	if answeredBy == "" || joined.Has("", masterIPs[0]) {
		return nil
	}
	return fmt.Errorf("the cluster already runs (control plane %s answers) and the first host in masterIPs, %s, is not part of it; "+
		"keep a control plane already in the cluster first in masterIPs, or the create would initialise a second cluster on %s",
		answeredBy, masterIPs[0], masterIPs[0])
}

// bootstrapHA is provider.BootstrapHAControlPlane (a variable for tests).
var bootstrapHA = provider.BootstrapHAControlPlane

// joinedNodes is provider.KubeadmJoinedNodes (a variable for tests).
var joinedNodes = provider.KubeadmJoinedNodes

// bootstrapControlPlanes builds the control plane behind the operator's
// endpoint and returns the command a worker joins with (it names the
// endpoint). The operator runs the load balancer, so putting a control plane
// behind it is theirs: AddBackend only says what it expects.
func (p *Provider) bootstrapControlPlanes(ctx context.Context, signer ssh.Signer, spec *types.ClusterSpec) (string, error) {
	joined, answeredBy := p.clusterMembers(signer)
	if err := firstHostCheck(p.config.MasterIPs, joined, answeredBy); err != nil {
		return "", err
	}
	machines := controlPlaneMachines(spec.Name, p.config.MasterIPs, joined)
	log.Printf("Bootstrapping %d control plane(s) behind %s", len(machines), provider.APIEndpoint(p.config.ControlPlaneEndpoint))
	return bootstrapHA(ctx, signer, p.config.SSHUser, provider.HAControlPlaneBootstrap{
		Endpoint:           p.config.ControlPlaneEndpoint,
		Machines:           machines,
		PodCIDR:            provider.PodCIDROrDefault(spec),
		APIServerExtraArgs: spec.ControlPlane.APIServer.ExtraArgs,
		AddBackend: func(_ context.Context, m provider.ControlPlaneMachine) error {
			log.Printf("Control plane %s must be behind %s (your load balancer or virtual IP forwards TCP %d to it)",
				m.PublicIP, p.config.ControlPlaneEndpoint, provider.APIServerPort)
			return nil
		},
	})
}

// teardownOrder is the order hosts leave the cluster in DeleteCluster: workers
// first, then the control planes youngest first, the first control plane — the
// one every other step reached the API through — last.
func (p *Provider) teardownOrder() []string {
	hosts := append([]string{}, p.config.WorkerIPs...)
	for i := len(p.config.MasterIPs) - 1; i >= 0; i-- {
		hosts = append(hosts, p.config.MasterIPs[i])
	}
	return hosts
}

// fetchAdminKubeconfig is provider.FetchAdminKubeconfig (a variable for tests).
var fetchAdminKubeconfig = provider.FetchAdminKubeconfig

// adminKubeconfig fetches admin.conf from the first control plane that
// answers. Behind an endpoint every control plane's names the endpoint, so
// any of them serves; on a single host there is only the one.
func (p *Provider) adminKubeconfig(signer ssh.Signer) (string, error) {
	var last error
	for _, ip := range p.config.MasterIPs {
		kc, err := fetchAdminKubeconfig(signer, p.config.SSHUser, ip)
		if err == nil {
			return kc, nil
		}
		last = err
	}
	return "", last
}
