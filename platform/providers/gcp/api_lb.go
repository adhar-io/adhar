package gcp

// The API load balancer of a highly available compute-mode control plane
// (provider.BootstrapHAControlPlane does the kubeadm side; this file is the
// GCP side: the load balancer the core asks for).
//
// It is a REGIONAL EXTERNAL PASSTHROUGH NETWORK LOAD BALANCER built on a
// backend service:
//
//	<cluster>-api-ip   static external address (labelled adhar-cluster=<cluster>)
//	<cluster>-api-fr   forwarding rule TCP 6443 → the backend service (labelled)
//	<cluster>-api-be   regional backend service, EXTERNAL / TCP, balancing CONNECTION
//	<cluster>-api-hc   regional health check, TCP 6443
//	<cluster>-api-cp   unmanaged zonal instance group: the control-plane instances
//
// Why a backend service and not a target pool. A target pool is the older
// form, and it can only carry LEGACY httpHealthChecks — plain HTTP. The API
// server serves HTTPS only, so a target pool could not health-check it at all
// (a TCP check is not available to it): every control plane would be treated
// as healthy forever, including one whose API server is down, which is the
// failure this load balancer exists to route around. A backend service takes a
// regional TCP health check on 6443, and it is the form Google documents as the
// current one. Passthrough (not a proxy) because the API server terminates TLS
// itself and its certificate names this address (kubeadm certSANs).
//
// The guest agent route. GCP's guest environment installs, on every backend of
// a passthrough load balancer, a LOCAL route for the forwarding rule's address
// — traffic a control plane sends to <api-ip> never leaves the machine and is
// answered by its own API server. That is why the core adds the first control
// plane to the instance group before `kubeadm init` (its post-init phases reach
// the API through the endpoint, and that resolves locally) and every other one
// only AFTER it joined: added earlier, a joining machine's
// `kubeadm join <api-ip>:6443` would reach its own not-yet-started API server.
//
// Ownership. The address and the forwarding rule carry the label
// adhar-cluster=<cluster>; health checks, backend services and instance groups
// have no labels, so they carry clusterMarker in their description. Teardown
// finds every piece by its NAME and by that label, and deletes only what is
// marked as this cluster's — a resource of the same name made by someone else
// is never touched.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"

	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/iterator"

	provider "adhar-io/adhar/platform/providers"
)

// apiLBClusterLabel is the label naming the cluster on the address and the
// forwarding rule (the two API load balancer resources that take labels).
const apiLBClusterLabel = "adhar-cluster"

// gcpResourceName is what Compute Engine accepts as a resource name (RFC 1035,
// at most 63 characters).
var gcpResourceName = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

// apiLBNames are the names of a cluster's API load balancer resources.
type apiLBNames struct {
	Address, HealthCheck, InstanceGroup, BackendService, ForwardingRule string
}

// apiLBNamesFor names a cluster's API load balancer, refusing a cluster whose
// name makes any of them invalid — before anything is created.
func apiLBNamesFor(cluster string) (apiLBNames, error) {
	n := apiLBNames{
		Address:        cluster + "-api-ip",
		HealthCheck:    cluster + "-api-hc",
		InstanceGroup:  cluster + "-api-cp",
		BackendService: cluster + "-api-be",
		ForwardingRule: cluster + "-api-fr",
	}
	for _, name := range []string{n.Address, n.HealthCheck, n.InstanceGroup, n.BackendService, n.ForwardingRule} {
		if len(name) > 63 || !gcpResourceName.MatchString(name) {
			return n, fmt.Errorf("cluster name %q cannot name its API load balancer (%s is not a valid Compute Engine name: "+
				"lowercase letters, digits and hyphens, starting with a letter, at most 63 characters)", cluster, name)
		}
	}
	return n, nil
}

// apiLBLabels are the labels on the address and the forwarding rule.
func apiLBLabels(cluster string) map[string]string {
	return map[string]string{apiLBClusterLabel: cluster, "managed-by": "adhar"}
}

// ownedByCluster reports whether a load balancer resource is this cluster's:
// labelled for it, or marked for it in its description.
func ownedByCluster(cluster string, labels map[string]string, description string) bool {
	if labels[apiLBClusterLabel] == cluster {
		return true
	}
	name, ok := clusterNameFromMarker(description)
	return ok && name == cluster
}

// gcpAPILBCloud is the Compute Engine surface the API load balancer uses: thin
// wrappers, each Insert/Delete/Add/Remove waiting for its operation. Every
// decision (what exists, what is ours, the order) is made by the Provider
// methods below, so a fake exercises all of them.
type gcpAPILBCloud interface {
	GetAddress(ctx context.Context, name string) (*computepb.Address, error)
	InsertAddress(ctx context.Context, a *computepb.Address) error
	DeleteAddress(ctx context.Context, name string) error
	ListAddresses(ctx context.Context) ([]*computepb.Address, error)

	GetHealthCheck(ctx context.Context, name string) (*computepb.HealthCheck, error)
	InsertHealthCheck(ctx context.Context, hc *computepb.HealthCheck) error
	DeleteHealthCheck(ctx context.Context, name string) error

	GetInstanceGroup(ctx context.Context, zone, name string) (*computepb.InstanceGroup, error)
	InsertInstanceGroup(ctx context.Context, zone string, g *computepb.InstanceGroup) error
	DeleteInstanceGroup(ctx context.Context, zone, name string) error
	// InstanceGroupMembers lists the instance URLs in a group.
	InstanceGroupMembers(ctx context.Context, zone, group string) ([]string, error)
	AddInstanceGroupMember(ctx context.Context, zone, group, instanceURL string) error
	RemoveInstanceGroupMember(ctx context.Context, zone, group, instanceURL string) error

	GetBackendService(ctx context.Context, name string) (*computepb.BackendService, error)
	InsertBackendService(ctx context.Context, b *computepb.BackendService) error
	DeleteBackendService(ctx context.Context, name string) error

	GetForwardingRule(ctx context.Context, name string) (*computepb.ForwardingRule, error)
	InsertForwardingRule(ctx context.Context, r *computepb.ForwardingRule) error
	DeleteForwardingRule(ctx context.Context, name string) error
	ListForwardingRules(ctx context.Context) ([]*computepb.ForwardingRule, error)
}

// apiLB is the API load balancer surface: the test seam when set, else the
// real clients; nil when any client is missing (only a highly available
// control plane needs it, and asks for it before creating anything).
func (p *Provider) apiLB() gcpAPILBCloud {
	if p.apiLBCloud != nil {
		return p.apiLBCloud
	}
	if p.addressClient == nil || p.forwardingRulesClient == nil || p.regionHealthChecksClient == nil ||
		p.instanceGroupsClient == nil || p.regionBackendServicesClient == nil {
		return nil
	}
	return &gcpAPILBClients{
		project:         p.config.ProjectID,
		region:          p.config.Region,
		addresses:       p.addressClient,
		healthChecks:    p.regionHealthChecksClient,
		instanceGroups:  p.instanceGroupsClient,
		backendServices: p.regionBackendServicesClient,
		forwardingRules: p.forwardingRulesClient,
	}
}

// URLs the resources reference each other by.
func (p *Provider) regionalURL(kind, name string) string {
	return fmt.Sprintf("projects/%s/regions/%s/%s/%s", p.config.ProjectID, p.config.Region, kind, name)
}

func (p *Provider) zonalURL(zone, kind, name string) string {
	return fmt.Sprintf("projects/%s/zones/%s/%s/%s", p.config.ProjectID, zone, kind, name)
}

// zoneOfURL is the zone a zonal resource URL names ("" when none).
func zoneOfURL(url string) string {
	parts := strings.Split(url, "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "zones" {
			return parts[i+1]
		}
	}
	return ""
}

// isMemberAlready / isNotMember read the instance-group membership answers
// that are success for an idempotent add / remove.
func isMemberAlready(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return isAlreadyExists(err) || strings.Contains(s, "memberalreadyexists") || strings.Contains(s, "already a member")
}

func isNotMember(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return isNotFound(err) || strings.Contains(s, "membernotfound") || strings.Contains(s, "not a member")
}

// apiLBAddress reads the cluster's API address: its IP and whether this
// cluster's address exists at all. An address of that name that is NOT this
// cluster's is reported as an error, never as "found".
func (p *Provider) apiLBAddress(ctx context.Context, cluster string) (string, bool, error) {
	lb := p.apiLB()
	if lb == nil {
		return "", false, nil
	}
	names, err := apiLBNamesFor(cluster)
	if err != nil {
		return "", false, nil
	}
	a, err := lb.GetAddress(ctx, names.Address)
	if isNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("reading the API address %s: %w", names.Address, err)
	}
	if !ownedByCluster(cluster, a.GetLabels(), a.GetDescription()) {
		return "", false, fmt.Errorf("address %s exists but is not cluster %s's (no %s=%s label); refusing to use it as this cluster's API endpoint",
			names.Address, cluster, apiLBClusterLabel, cluster)
	}
	return a.GetAddress(), true, nil
}

// ensureAPIAddress reserves the cluster's static API address (or finds the one
// a previous run reserved) and returns its IP. It is reserved BEFORE any
// instance exists, so a create that stops anywhere later leaves an address
// teardown can find, and a re-run recognises the cluster as highly available.
func (p *Provider) ensureAPIAddress(ctx context.Context, cluster string) (string, error) {
	lb := p.apiLB()
	if lb == nil {
		return "", fmt.Errorf("the Compute Engine load balancer clients are unavailable, so a highly available control plane cannot be built")
	}
	names, err := apiLBNamesFor(cluster)
	if err != nil {
		return "", err
	}
	ip, found, err := p.apiLBAddress(ctx, cluster)
	if err != nil {
		return "", err
	}
	if !found {
		log.Printf("Reserving the API address %s for cluster %s", names.Address, cluster)
		err := lb.InsertAddress(ctx, &computepb.Address{
			Name:        ptrString(names.Address),
			Description: ptrString(clusterMarker(cluster, "API load balancer address")),
			AddressType: ptrString("EXTERNAL"),
			NetworkTier: ptrString("PREMIUM"),
			Labels:      apiLBLabels(cluster),
		})
		if err != nil && !isAlreadyExists(err) {
			return "", fmt.Errorf("reserving the API address %s: %w", names.Address, err)
		}
		if ip, found, err = p.apiLBAddress(ctx, cluster); err != nil {
			return "", err
		}
	}
	if !found || ip == "" {
		return "", fmt.Errorf("the API address %s has no IP", names.Address)
	}
	return ip, nil
}

// ensureAPILoadBalancer builds (or completes) the cluster's API load balancer
// in dependency order — address, health check, instance group, backend
// service, forwarding rule — and returns the address. Every step keeps what a
// previous run made. A forwarding rule of this name that serves another address
// is refused: the API certificate and every kubeconfig name the address.
func (p *Provider) ensureAPILoadBalancer(ctx context.Context, cluster, zone, network string) (string, error) {
	ip, err := p.ensureAPIAddress(ctx, cluster)
	if err != nil {
		return "", err
	}
	lb := p.apiLB()
	names, _ := apiLBNamesFor(cluster)

	if _, err := lb.GetHealthCheck(ctx, names.HealthCheck); isNotFound(err) {
		err := lb.InsertHealthCheck(ctx, &computepb.HealthCheck{
			Name:        ptrString(names.HealthCheck),
			Description: ptrString(clusterMarker(cluster, "API server health check")),
			Type:        ptrString("TCP"),
			// TCP, not HTTPS /readyz: an API server run with anonymous
			// authentication off answers /readyz 401, which would mark every
			// healthy control plane down.
			TcpHealthCheck:     &computepb.TCPHealthCheck{Port: int32Ptr(provider.APIServerPort)},
			CheckIntervalSec:   int32Ptr(5),
			TimeoutSec:         int32Ptr(5),
			HealthyThreshold:   int32Ptr(2),
			UnhealthyThreshold: int32Ptr(2),
		})
		if err != nil && !isAlreadyExists(err) {
			return "", fmt.Errorf("creating the API health check %s: %w", names.HealthCheck, err)
		}
	} else if err != nil {
		return "", fmt.Errorf("reading the API health check %s: %w", names.HealthCheck, err)
	}

	if _, err := lb.GetInstanceGroup(ctx, zone, names.InstanceGroup); isNotFound(err) {
		err := lb.InsertInstanceGroup(ctx, zone, &computepb.InstanceGroup{
			Name:        ptrString(names.InstanceGroup),
			Description: ptrString(clusterMarker(cluster, "control planes")),
			Network:     ptrString(fmt.Sprintf("projects/%s/global/networks/%s", p.config.ProjectID, network)),
		})
		if err != nil && !isAlreadyExists(err) {
			return "", fmt.Errorf("creating the control-plane instance group %s: %w", names.InstanceGroup, err)
		}
	} else if err != nil {
		return "", fmt.Errorf("reading the control-plane instance group %s: %w", names.InstanceGroup, err)
	}

	if _, err := lb.GetBackendService(ctx, names.BackendService); isNotFound(err) {
		err := lb.InsertBackendService(ctx, &computepb.BackendService{
			Name:                ptrString(names.BackendService),
			Description:         ptrString(clusterMarker(cluster, "API backend service")),
			LoadBalancingScheme: ptrString("EXTERNAL"),
			Protocol:            ptrString("TCP"),
			HealthChecks:        []string{p.regionalURL("healthChecks", names.HealthCheck)},
			Backends: []*computepb.Backend{{
				Group:         ptrString(p.zonalURL(zone, "instanceGroups", names.InstanceGroup)),
				BalancingMode: ptrString("CONNECTION"),
			}},
		})
		if err != nil && !isAlreadyExists(err) {
			return "", fmt.Errorf("creating the API backend service %s: %w", names.BackendService, err)
		}
	} else if err != nil {
		return "", fmt.Errorf("reading the API backend service %s: %w", names.BackendService, err)
	}

	fr, err := lb.GetForwardingRule(ctx, names.ForwardingRule)
	switch {
	case isNotFound(err):
		err := lb.InsertForwardingRule(ctx, &computepb.ForwardingRule{
			Name:                ptrString(names.ForwardingRule),
			Description:         ptrString(clusterMarker(cluster, "API forwarding rule")),
			IPAddress:           ptrString(ip),
			IPProtocol:          ptrString("TCP"),
			Ports:               []string{fmt.Sprint(provider.APIServerPort)},
			LoadBalancingScheme: ptrString("EXTERNAL"),
			NetworkTier:         ptrString("PREMIUM"),
			BackendService:      ptrString(p.regionalURL("backendServices", names.BackendService)),
			Labels:              apiLBLabels(cluster),
		})
		if err != nil && !isAlreadyExists(err) {
			return "", fmt.Errorf("creating the API forwarding rule %s: %w", names.ForwardingRule, err)
		}
	case err != nil:
		return "", fmt.Errorf("reading the API forwarding rule %s: %w", names.ForwardingRule, err)
	case fr.GetIPAddress() != "" && fr.GetIPAddress() != ip:
		return "", fmt.Errorf("forwarding rule %s serves %s, not the cluster's API address %s (%s); delete it or the address so they agree",
			names.ForwardingRule, fr.GetIPAddress(), ip, names.Address)
	}
	log.Printf("API load balancer for cluster %s: %s", cluster, provider.APIEndpoint(ip))
	return ip, nil
}

// apiBackendMember reports whether an instance is in the control-plane group.
func (p *Provider) apiBackendMember(ctx context.Context, lb gcpAPILBCloud, zone, group, instance string) (bool, error) {
	members, err := lb.InstanceGroupMembers(ctx, zone, group)
	if err != nil {
		return false, err
	}
	for _, m := range members {
		if lastSegment(m) == instance {
			return true, nil
		}
	}
	return false, nil
}

// addAPIBackend puts a control-plane instance behind the API load balancer.
// Idempotent: a member already in the group is success, whether the listing
// or the add says so.
func (p *Provider) addAPIBackend(ctx context.Context, cluster, zone, instance string) error {
	lb := p.apiLB()
	if lb == nil {
		return fmt.Errorf("the Compute Engine load balancer clients are unavailable")
	}
	names, err := apiLBNamesFor(cluster)
	if err != nil {
		return err
	}
	member, err := p.apiBackendMember(ctx, lb, zone, names.InstanceGroup, instance)
	if err != nil {
		return fmt.Errorf("listing %s: %w", names.InstanceGroup, err)
	}
	if member {
		return nil
	}
	if err := lb.AddInstanceGroupMember(ctx, zone, names.InstanceGroup, p.zonalURL(zone, "instances", instance)); err != nil && !isMemberAlready(err) {
		return fmt.Errorf("adding %s to %s: %w", instance, names.InstanceGroup, err)
	}
	log.Printf("Control plane %s is behind the API load balancer", instance)
	return nil
}

// removeAPIBackend takes a control-plane instance out of the API load
// balancer. Idempotent: an instance (or a group) that is already gone is
// success.
func (p *Provider) removeAPIBackend(ctx context.Context, cluster, zone, instance string) error {
	lb := p.apiLB()
	if lb == nil {
		return fmt.Errorf("the Compute Engine load balancer clients are unavailable")
	}
	names, err := apiLBNamesFor(cluster)
	if err != nil {
		return err
	}
	member, err := p.apiBackendMember(ctx, lb, zone, names.InstanceGroup, instance)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("listing %s: %w", names.InstanceGroup, err)
	}
	if !member {
		return nil
	}
	if err := lb.RemoveInstanceGroupMember(ctx, zone, names.InstanceGroup, p.zonalURL(zone, "instances", instance)); err != nil && !isNotMember(err) {
		return fmt.Errorf("removing %s from %s: %w", instance, names.InstanceGroup, err)
	}
	return nil
}

// apiLBRemnant reports whether anything of the cluster's API load balancer is
// left that discovery should count: its address or its forwarding rule. Read
// errors count as "nothing found" — discovery is best effort, and DeleteCluster
// runs deleteAPILoadBalancer regardless.
func (p *Provider) apiLBRemnant(ctx context.Context, cluster string) (ip string, found bool) {
	lb := p.apiLB()
	if lb == nil {
		return "", false
	}
	if ip, ok, err := p.apiLBAddress(ctx, cluster); err == nil && ok {
		return ip, true
	}
	names, err := apiLBNamesFor(cluster)
	if err != nil {
		return "", false
	}
	if fr, err := lb.GetForwardingRule(ctx, names.ForwardingRule); err == nil && ownedByCluster(cluster, fr.GetLabels(), fr.GetDescription()) {
		return fr.GetIPAddress(), true
	}
	return "", false
}

// zonedName is an instance group: a zonal resource.
type zonedName struct{ zone, name string }

// deleteAPILoadBalancer removes the cluster's API load balancer in the order
// its references allow — forwarding rules, backend services, health checks,
// instance groups, addresses — and returns what could not be removed. It must
// run before the network goes: the instance group belongs to the network.
//
// Each piece is found by its NAME and, for the two that take labels, by the
// adhar-cluster label as well; the backend services, health checks and
// instance groups the found pieces REFERENCE are followed too, so a load
// balancer whose names drifted is still removed whole. Nothing is deleted that
// is not marked as this cluster's. Absent is success.
func (p *Provider) deleteAPILoadBalancer(ctx context.Context, cluster, zone string) []string {
	lb := p.apiLB()
	if lb == nil {
		return nil
	}
	names, err := apiLBNamesFor(cluster)
	if err != nil {
		return nil
	}
	var errs []string
	fail := func(format string, a ...interface{}) { errs = append(errs, fmt.Sprintf(format, a...)) }

	var rules, backends, checks, addresses []string
	var groups []zonedName
	seen := map[string]bool{}
	add := func(list *[]string, kind, name string) {
		if name != "" && !seen[kind+"/"+name] {
			seen[kind+"/"+name] = true
			*list = append(*list, name)
		}
	}
	addGroup := func(z zonedName) {
		if z.name != "" && !seen["ig/"+z.zone+"/"+z.name] {
			seen["ig/"+z.zone+"/"+z.name] = true
			groups = append(groups, z)
		}
	}

	// Forwarding rules: by name, then by label. Each names its backend service.
	frRefs := map[string]string{}
	if fr, err := lb.GetForwardingRule(ctx, names.ForwardingRule); err == nil {
		if ownedByCluster(cluster, fr.GetLabels(), fr.GetDescription()) {
			add(&rules, "fr", fr.GetName())
			frRefs[fr.GetName()] = fr.GetBackendService()
		}
	} else if !isNotFound(err) {
		fail("reading forwarding rule %s: %v", names.ForwardingRule, err)
	}
	if list, err := lb.ListForwardingRules(ctx); err == nil {
		for _, fr := range list {
			if fr.GetLabels()[apiLBClusterLabel] == cluster {
				add(&rules, "fr", fr.GetName())
				frRefs[fr.GetName()] = fr.GetBackendService()
			}
		}
	} else {
		fail("listing forwarding rules: %v", err)
	}

	// Backend services: by name and as referenced. Each names its health
	// checks and instance groups.
	candidates := []string{names.BackendService}
	for _, ref := range frRefs {
		if ref != "" {
			candidates = append(candidates, lastSegment(ref))
		}
	}
	hcCandidates := []string{names.HealthCheck}
	igCandidates := []zonedName{{zone, names.InstanceGroup}}
	for _, name := range candidates {
		if seen["be/"+name] {
			continue
		}
		be, err := lb.GetBackendService(ctx, name)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			fail("reading backend service %s: %v", name, err)
			continue
		}
		if !ownedByCluster(cluster, nil, be.GetDescription()) {
			log.Printf("Keeping backend service %s: it is not marked as cluster %s's", name, cluster)
			continue
		}
		add(&backends, "be", name)
		for _, hc := range be.GetHealthChecks() {
			hcCandidates = append(hcCandidates, lastSegment(hc))
		}
		for _, b := range be.GetBackends() {
			if g := b.GetGroup(); g != "" {
				z := zoneOfURL(g)
				if z == "" {
					z = zone
				}
				igCandidates = append(igCandidates, zonedName{z, lastSegment(g)})
			}
		}
	}
	for _, name := range hcCandidates {
		if seen["hc/"+name] {
			continue
		}
		hc, err := lb.GetHealthCheck(ctx, name)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			fail("reading health check %s: %v", name, err)
			continue
		}
		if ownedByCluster(cluster, nil, hc.GetDescription()) {
			add(&checks, "hc", name)
		}
	}
	for _, z := range igCandidates {
		if seen["ig/"+z.zone+"/"+z.name] {
			continue
		}
		g, err := lb.GetInstanceGroup(ctx, z.zone, z.name)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			fail("reading instance group %s: %v", z.name, err)
			continue
		}
		if ownedByCluster(cluster, nil, g.GetDescription()) {
			addGroup(z)
		}
	}

	// Addresses: by name and by label.
	if a, err := lb.GetAddress(ctx, names.Address); err == nil {
		if ownedByCluster(cluster, a.GetLabels(), a.GetDescription()) {
			add(&addresses, "ip", names.Address)
		}
	} else if !isNotFound(err) {
		fail("reading address %s: %v", names.Address, err)
	}
	if list, err := lb.ListAddresses(ctx); err == nil {
		for _, a := range list {
			if a.GetLabels()[apiLBClusterLabel] == cluster {
				add(&addresses, "ip", a.GetName())
			}
		}
	} else {
		fail("listing addresses: %v", err)
	}

	// Delete, referrers before referents.
	gone := func(kind, name string, err error) {
		if err != nil && !isNotFound(err) {
			fail("deleting %s %s: %v", kind, name, err)
			return
		}
		log.Printf("Deleted API load balancer %s: %s", kind, name)
	}
	for _, n := range rules {
		gone("forwarding rule", n, lb.DeleteForwardingRule(ctx, n))
	}
	for _, n := range backends {
		gone("backend service", n, lb.DeleteBackendService(ctx, n))
	}
	for _, n := range checks {
		gone("health check", n, lb.DeleteHealthCheck(ctx, n))
	}
	for _, g := range groups {
		gone("instance group", g.name, lb.DeleteInstanceGroup(ctx, g.zone, g.name))
	}
	for _, n := range addresses {
		gone("address", n, lb.DeleteAddress(ctx, n))
	}
	return errs
}

func int32Ptr(v int32) *int32 { return &v }

// isIteratorDone reports the end of a listing.
func isIteratorDone(err error) bool { return errors.Is(err, iterator.Done) }

// gcpAPILBClients is gcpAPILBCloud over the Compute Engine clients.
type gcpAPILBClients struct {
	project, region string
	addresses       *compute.AddressesClient
	healthChecks    *compute.RegionHealthChecksClient
	instanceGroups  *compute.InstanceGroupsClient
	backendServices *compute.RegionBackendServicesClient
	forwardingRules *compute.ForwardingRulesClient
}

// wait finishes a mutating call: its error, or its operation's.
func wait(ctx context.Context, op *compute.Operation, err error) error {
	if err != nil {
		return err
	}
	return op.Wait(ctx)
}

func (c *gcpAPILBClients) GetAddress(ctx context.Context, name string) (*computepb.Address, error) {
	return c.addresses.Get(ctx, &computepb.GetAddressRequest{Project: c.project, Region: c.region, Address: name})
}

func (c *gcpAPILBClients) InsertAddress(ctx context.Context, a *computepb.Address) error {
	op, err := c.addresses.Insert(ctx, &computepb.InsertAddressRequest{Project: c.project, Region: c.region, AddressResource: a})
	return wait(ctx, op, err)
}

func (c *gcpAPILBClients) DeleteAddress(ctx context.Context, name string) error {
	op, err := c.addresses.Delete(ctx, &computepb.DeleteAddressRequest{Project: c.project, Region: c.region, Address: name})
	return wait(ctx, op, err)
}

func (c *gcpAPILBClients) ListAddresses(ctx context.Context) ([]*computepb.Address, error) {
	it := c.addresses.List(ctx, &computepb.ListAddressesRequest{Project: c.project, Region: c.region})
	var out []*computepb.Address
	for {
		a, err := it.Next()
		if err != nil {
			if isIteratorDone(err) {
				return out, nil
			}
			return out, err
		}
		out = append(out, a)
	}
}

func (c *gcpAPILBClients) GetHealthCheck(ctx context.Context, name string) (*computepb.HealthCheck, error) {
	return c.healthChecks.Get(ctx, &computepb.GetRegionHealthCheckRequest{Project: c.project, Region: c.region, HealthCheck: name})
}

func (c *gcpAPILBClients) InsertHealthCheck(ctx context.Context, hc *computepb.HealthCheck) error {
	op, err := c.healthChecks.Insert(ctx, &computepb.InsertRegionHealthCheckRequest{Project: c.project, Region: c.region, HealthCheckResource: hc})
	return wait(ctx, op, err)
}

func (c *gcpAPILBClients) DeleteHealthCheck(ctx context.Context, name string) error {
	op, err := c.healthChecks.Delete(ctx, &computepb.DeleteRegionHealthCheckRequest{Project: c.project, Region: c.region, HealthCheck: name})
	return wait(ctx, op, err)
}

func (c *gcpAPILBClients) GetInstanceGroup(ctx context.Context, zone, name string) (*computepb.InstanceGroup, error) {
	return c.instanceGroups.Get(ctx, &computepb.GetInstanceGroupRequest{Project: c.project, Zone: zone, InstanceGroup: name})
}

func (c *gcpAPILBClients) InsertInstanceGroup(ctx context.Context, zone string, g *computepb.InstanceGroup) error {
	op, err := c.instanceGroups.Insert(ctx, &computepb.InsertInstanceGroupRequest{Project: c.project, Zone: zone, InstanceGroupResource: g})
	return wait(ctx, op, err)
}

func (c *gcpAPILBClients) DeleteInstanceGroup(ctx context.Context, zone, name string) error {
	op, err := c.instanceGroups.Delete(ctx, &computepb.DeleteInstanceGroupRequest{Project: c.project, Zone: zone, InstanceGroup: name})
	return wait(ctx, op, err)
}

func (c *gcpAPILBClients) InstanceGroupMembers(ctx context.Context, zone, group string) ([]string, error) {
	it := c.instanceGroups.ListInstances(ctx, &computepb.ListInstancesInstanceGroupsRequest{
		Project: c.project, Zone: zone, InstanceGroup: group,
		InstanceGroupsListInstancesRequestResource: &computepb.InstanceGroupsListInstancesRequest{InstanceState: ptrString("ALL")},
	})
	var out []string
	for {
		m, err := it.Next()
		if err != nil {
			if isIteratorDone(err) {
				return out, nil
			}
			return out, err
		}
		out = append(out, m.GetInstance())
	}
}

func (c *gcpAPILBClients) AddInstanceGroupMember(ctx context.Context, zone, group, instanceURL string) error {
	op, err := c.instanceGroups.AddInstances(ctx, &computepb.AddInstancesInstanceGroupRequest{
		Project: c.project, Zone: zone, InstanceGroup: group,
		InstanceGroupsAddInstancesRequestResource: &computepb.InstanceGroupsAddInstancesRequest{
			Instances: []*computepb.InstanceReference{{Instance: ptrString(instanceURL)}},
		},
	})
	return wait(ctx, op, err)
}

func (c *gcpAPILBClients) RemoveInstanceGroupMember(ctx context.Context, zone, group, instanceURL string) error {
	op, err := c.instanceGroups.RemoveInstances(ctx, &computepb.RemoveInstancesInstanceGroupRequest{
		Project: c.project, Zone: zone, InstanceGroup: group,
		InstanceGroupsRemoveInstancesRequestResource: &computepb.InstanceGroupsRemoveInstancesRequest{
			Instances: []*computepb.InstanceReference{{Instance: ptrString(instanceURL)}},
		},
	})
	return wait(ctx, op, err)
}

func (c *gcpAPILBClients) GetBackendService(ctx context.Context, name string) (*computepb.BackendService, error) {
	return c.backendServices.Get(ctx, &computepb.GetRegionBackendServiceRequest{Project: c.project, Region: c.region, BackendService: name})
}

func (c *gcpAPILBClients) InsertBackendService(ctx context.Context, b *computepb.BackendService) error {
	op, err := c.backendServices.Insert(ctx, &computepb.InsertRegionBackendServiceRequest{Project: c.project, Region: c.region, BackendServiceResource: b})
	return wait(ctx, op, err)
}

func (c *gcpAPILBClients) DeleteBackendService(ctx context.Context, name string) error {
	op, err := c.backendServices.Delete(ctx, &computepb.DeleteRegionBackendServiceRequest{Project: c.project, Region: c.region, BackendService: name})
	return wait(ctx, op, err)
}

func (c *gcpAPILBClients) GetForwardingRule(ctx context.Context, name string) (*computepb.ForwardingRule, error) {
	return c.forwardingRules.Get(ctx, &computepb.GetForwardingRuleRequest{Project: c.project, Region: c.region, ForwardingRule: name})
}

func (c *gcpAPILBClients) InsertForwardingRule(ctx context.Context, r *computepb.ForwardingRule) error {
	op, err := c.forwardingRules.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: c.project, Region: c.region, ForwardingRuleResource: r})
	return wait(ctx, op, err)
}

func (c *gcpAPILBClients) DeleteForwardingRule(ctx context.Context, name string) error {
	op, err := c.forwardingRules.Delete(ctx, &computepb.DeleteForwardingRuleRequest{Project: c.project, Region: c.region, ForwardingRule: name})
	return wait(ctx, op, err)
}

func (c *gcpAPILBClients) ListForwardingRules(ctx context.Context) ([]*computepb.ForwardingRule, error) {
	it := c.forwardingRules.List(ctx, &computepb.ListForwardingRulesRequest{Project: c.project, Region: c.region})
	var out []*computepb.ForwardingRule
	for {
		r, err := it.Next()
		if err != nil {
			if isIteratorDone(err) {
				return out, nil
			}
			return out, err
		}
		out = append(out, r)
	}
}
