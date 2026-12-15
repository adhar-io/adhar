/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package azure

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// fakeAPILB is the Azure the API load balancer talks to.
type fakeAPILB struct {
	ips       map[string]*armnetwork.PublicIPAddress
	lbs       map[string]*armnetwork.LoadBalancer
	nics      map[string]*armnetwork.Interface
	ipCreates []string
	lbCreates []string
	nicPuts   []string
	readErr   error
}

func newFakeAPILB() *fakeAPILB {
	return &fakeAPILB{
		ips:  map[string]*armnetwork.PublicIPAddress{},
		lbs:  map[string]*armnetwork.LoadBalancer{},
		nics: map[string]*armnetwork.Interface{},
	}
}

func notFound() error { return &azcore.ResponseError{StatusCode: http.StatusNotFound} }

func (f *fakeAPILB) getPublicIP(_ context.Context, rg, name string) (*armnetwork.PublicIPAddress, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	if ip, ok := f.ips[rg+"/"+name]; ok {
		return ip, nil
	}
	return nil, notFound()
}

func (f *fakeAPILB) createPublicIP(_ context.Context, rg, name string, ip armnetwork.PublicIPAddress) error {
	f.ipCreates = append(f.ipCreates, name)
	ip.Properties.IPAddress = to.Ptr("20.0.0.10")
	f.ips[rg+"/"+name] = &ip
	return nil
}

func (f *fakeAPILB) getLoadBalancer(_ context.Context, rg, name string) (*armnetwork.LoadBalancer, error) {
	if lb, ok := f.lbs[rg+"/"+name]; ok {
		return lb, nil
	}
	return nil, notFound()
}

func (f *fakeAPILB) createLoadBalancer(_ context.Context, rg, name string, lb armnetwork.LoadBalancer) error {
	f.lbCreates = append(f.lbCreates, name)
	f.lbs[rg+"/"+name] = &lb
	return nil
}

func (f *fakeAPILB) getNIC(_ context.Context, rg, name string) (*armnetwork.Interface, error) {
	if n, ok := f.nics[rg+"/"+name]; ok {
		return n, nil
	}
	return nil, notFound()
}

func (f *fakeAPILB) updateNIC(_ context.Context, rg, name string, nic armnetwork.Interface) error {
	f.nicPuts = append(f.nicPuts, name)
	f.nics[rg+"/"+name] = &nic
	return nil
}

func haProvider(f *fakeAPILB) *Provider {
	return &Provider{config: &Config{Location: "centralindia", SubscriptionID: "sub"}, apiLBAPI: f}
}

func nodeNIC(pools ...string) *armnetwork.Interface {
	cfg := &armnetwork.InterfaceIPConfiguration{
		Name:       to.Ptr("internal"),
		Properties: &armnetwork.InterfaceIPConfigurationPropertiesFormat{},
	}
	for _, p := range pools {
		cfg.Properties.LoadBalancerBackendAddressPools = append(cfg.Properties.LoadBalancerBackendAddressPools,
			&armnetwork.BackendAddressPool{ID: to.Ptr(p)})
	}
	return &armnetwork.Interface{Properties: &armnetwork.InterfacePropertiesFormat{
		IPConfigurations: []*armnetwork.InterfaceIPConfiguration{cfg},
	}}
}

func poolIDs(nic *armnetwork.Interface) []string {
	var out []string
	for _, p := range apiIPConfig(nic).Properties.LoadBalancerBackendAddressPools {
		out = append(out, *p.ID)
	}
	return out
}

func TestAPILoadBalancerForwards6443ToTheControlPlanes(t *testing.T) {
	t.Parallel()
	lb := apiLoadBalancerSpec("centralindia", "sub", "adhar-rg", "adhar")
	lbID := "/subscriptions/sub/resourceGroups/adhar-rg/providers/Microsoft.Network/loadBalancers/adhar-api-lb"

	if lb.SKU == nil || *lb.SKU.Name != armnetwork.LoadBalancerSKUNameStandard || *lb.SKU.Tier != armnetwork.LoadBalancerSKUTierRegional {
		t.Errorf("the API load balancer must be Standard/Regional (a Standard public IP refuses anything else): %+v", lb.SKU)
	}
	if tagValue(lb.Tags, azureClusterTag) != "adhar" {
		t.Error("the API load balancer must name its cluster, or a sibling cluster's teardown claims it")
	}
	p := lb.Properties
	if len(p.FrontendIPConfigurations) != 1 ||
		*p.FrontendIPConfigurations[0].Properties.PublicIPAddress.ID !=
			"/subscriptions/sub/resourceGroups/adhar-rg/providers/Microsoft.Network/publicIPAddresses/adhar-api-pip" {
		t.Errorf("the frontend must be the API public IP: %+v", p.FrontendIPConfigurations)
	}
	if len(p.BackendAddressPools) != 1 || *p.BackendAddressPools[0].Name != apiLBBackendPoolName {
		t.Errorf("one backend pool expected: %+v", p.BackendAddressPools)
	}
	if len(p.Probes) != 1 || *p.Probes[0].Properties.Protocol != armnetwork.ProbeProtocolTCP || *p.Probes[0].Properties.Port != 6443 {
		t.Errorf("the probe must check TCP 6443, or a control plane whose API server is down keeps receiving connections: %+v", p.Probes)
	}
	if len(p.LoadBalancingRules) != 1 {
		t.Fatalf("one rule expected, got %d", len(p.LoadBalancingRules))
	}
	r := p.LoadBalancingRules[0].Properties
	if *r.Protocol != armnetwork.TransportProtocolTCP || *r.FrontendPort != 6443 || *r.BackendPort != 6443 {
		t.Errorf("the rule must forward TCP 6443 → 6443: %+v", r)
	}
	if *r.FrontendIPConfiguration.ID != lbID+"/frontendIPConfigurations/"+apiLBFrontendName ||
		*r.BackendAddressPool.ID != lbID+"/backendAddressPools/"+apiLBBackendPoolName ||
		*r.Probe.ID != lbID+"/probes/"+apiLBProbeName {
		t.Errorf("the rule must reference this load balancer's own frontend, pool and probe: %s %s %s",
			*r.FrontendIPConfiguration.ID, *r.BackendAddressPool.ID, *r.Probe.ID)
	}
	if !*r.DisableOutboundSnat {
		t.Error("the API rule must not claim outbound SNAT: the nodes leave through their own public IPs")
	}
	if *r.EnableFloatingIP {
		t.Error("floating IP must stay off: the API server listens on the machine's own address")
	}
	if *r.BackendAddressPool.ID != apiBackendPoolID("sub", "adhar-rg", "adhar") {
		t.Error("the pool the rule names must be the pool NICs are added to")
	}

	ip := apiPublicIPSpec("centralindia", "adhar")
	if *ip.SKU.Name != armnetwork.PublicIPAddressSKUNameStandard || *ip.Properties.PublicIPAllocationMethod != armnetwork.IPAllocationMethodStatic {
		t.Error("the API address must be a Standard, Static public IP")
	}
	if tagValue(ip.Tags, azureClusterTag) != "adhar" {
		t.Error("the API public IP must name its cluster")
	}
}

func TestEnsureAPILoadBalancerCreatesOnceAndRepairs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFakeAPILB()
	p := haProvider(f)

	addr, err := p.ensureAPILoadBalancer(ctx, "adhar-rg", "adhar")
	if err != nil {
		t.Fatal(err)
	}
	if addr != "20.0.0.10" {
		t.Errorf("address = %q, want the API public IP's", addr)
	}
	if !reflect.DeepEqual(f.ipCreates, []string{"adhar-api-pip"}) || !reflect.DeepEqual(f.lbCreates, []string{"adhar-api-lb"}) {
		t.Fatalf("created ips %v, lbs %v", f.ipCreates, f.lbCreates)
	}
	// A re-run finds both and creates nothing.
	if _, err := p.ensureAPILoadBalancer(ctx, "adhar-rg", "adhar"); err != nil {
		t.Fatal(err)
	}
	if len(f.ipCreates) != 1 || len(f.lbCreates) != 1 {
		t.Errorf("a re-run re-created resources: ips %v, lbs %v", f.ipCreates, f.lbCreates)
	}
	// A load balancer that lost its rule is re-applied.
	f.lbs["adhar-rg/adhar-api-lb"].Properties.LoadBalancingRules = nil
	if _, err := p.ensureAPILoadBalancer(ctx, "adhar-rg", "adhar"); err != nil {
		t.Fatal(err)
	}
	if len(f.lbCreates) != 2 {
		t.Error("an incomplete API load balancer was left as it was")
	}
	// A read that FAILS is not "missing": nothing may be created on a guess.
	g := newFakeAPILB()
	g.readErr = errors.New("403 forbidden")
	if _, err := haProvider(g).ensureAPILoadBalancer(ctx, "adhar-rg", "adhar"); err == nil || len(g.ipCreates) != 0 {
		t.Errorf("a failed read must be an error with nothing created (err=%v, created %v)", err, g.ipCreates)
	}
	// An address resource with no address allocated is an error, not an endpoint.
	h := newFakeAPILB()
	h.ips["adhar-rg/adhar-api-pip"] = &armnetwork.PublicIPAddress{Properties: &armnetwork.PublicIPAddressPropertiesFormat{}}
	if _, err := haProvider(h).ensureAPILoadBalancer(ctx, "adhar-rg", "adhar"); err == nil {
		t.Error("an API public IP without an address must not become the endpoint")
	}
}

func TestAPILoadBalancerAddressIsEmptyForASingleControlPlane(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFakeAPILB()
	p := haProvider(f)
	if addr, err := p.apiLoadBalancerAddress(ctx, "adhar-rg", "adhar"); err != nil || addr != "" {
		t.Errorf("no API public IP = (%q, %v), want (\"\", nil)", addr, err)
	}
	f.readErr = errors.New("throttled")
	if _, err := p.apiLoadBalancerAddress(ctx, "adhar-rg", "adhar"); err == nil {
		t.Error("a failed read must not read as a single control plane")
	}
}

func TestControlPlaneNICsJoinTheAPIPoolOnceAndKeepOtherPools(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFakeAPILB()
	p := haProvider(f)
	ccmPool := "/subscriptions/sub/resourceGroups/adhar-rg/providers/Microsoft.Network/loadBalancers/adhar/backendAddressPools/adhar"
	f.nics["adhar-rg/adhar-cp-0-nic"] = nodeNIC(ccmPool)
	ours := apiBackendPoolID("sub", "adhar-rg", "adhar")

	if err := p.addAPIBackend(ctx, "adhar-rg", "adhar", "adhar-cp-0"); err != nil {
		t.Fatal(err)
	}
	if got := poolIDs(f.nics["adhar-rg/adhar-cp-0-nic"]); !reflect.DeepEqual(got, []string{ccmPool, ours}) {
		t.Errorf("pools = %v, want the existing pool kept and the API pool added", got)
	}
	if err := p.addAPIBackend(ctx, "adhar-rg", "adhar", "adhar-cp-0"); err != nil {
		t.Fatal(err)
	}
	if len(f.nicPuts) != 1 {
		t.Errorf("a NIC already in the pool was rewritten (%d PUTs)", len(f.nicPuts))
	}
	// Case-insensitive: ARM returns ids in whatever case it likes.
	f.nics["adhar-rg/adhar-cp-1-nic"] = nodeNIC(strings.ToUpper(ours))
	if err := p.addAPIBackend(ctx, "adhar-rg", "adhar", "adhar-cp-1"); err != nil || len(f.nicPuts) != 1 {
		t.Errorf("an upper-cased pool id was not recognised (err=%v, PUTs %v)", err, f.nicPuts)
	}
	if err := p.addAPIBackend(ctx, "adhar-rg", "adhar", "adhar-cp-9"); err == nil {
		t.Error("a missing NIC must fail the add: the control plane would never receive API traffic")
	}

	if err := p.removeAPIBackend(ctx, "adhar-rg", "adhar", "adhar-cp-0"); err != nil {
		t.Fatal(err)
	}
	if got := poolIDs(f.nics["adhar-rg/adhar-cp-0-nic"]); !reflect.DeepEqual(got, []string{ccmPool}) {
		t.Errorf("after removal pools = %v, want only the CCM's", got)
	}
	if err := p.removeAPIBackend(ctx, "adhar-rg", "adhar", "adhar-cp-9"); err != nil {
		t.Errorf("removing a NIC that is gone must not fail: %v", err)
	}
}

func TestReappliedNICKeepsItsLoadBalancerPools(t *testing.T) {
	t.Parallel()
	pool := apiBackendPoolID("sub", "adhar-rg", "adhar")
	desired := nodeNIC()
	keepBackendPools(desired, nodeNIC(pool))
	if got := poolIDs(desired); !reflect.DeepEqual(got, []string{pool}) {
		t.Errorf("re-applied NIC pools = %v: a re-run would take every control plane out of the API load balancer", got)
	}
	keepBackendPools(desired, nil) // a NIC that does not exist yet changes nothing
	if got := poolIDs(desired); len(got) != 1 {
		t.Errorf("pools = %v", got)
	}
	body := funcBody(t, azureFile(t, "provider.go"), "createNetworkInterface")
	keep, put := strings.Index(body, "keepBackendPools(&nic, &existing.Interface)"), strings.Index(body, "BeginCreateOrUpdate(")
	if keep < 0 || keep > put {
		t.Error("createNetworkInterface must carry the existing NIC's pools into its PUT")
	}
}

func TestAzureAcceptsOddHighlyAvailableControlPlanes(t *testing.T) {
	t.Parallel()
	p := &Provider{config: &Config{}}
	for _, tc := range []struct {
		replicas int
		ha       bool
		want     int
		err      bool
	}{
		{replicas: 0, want: 1},
		{replicas: 1, want: 1},
		{replicas: 3, want: 3},
		{replicas: 5, want: 5},
		{replicas: 0, ha: true, want: 3},
		{replicas: 2, err: true},
		{replicas: 4, err: true},
		{replicas: 9, err: true},
	} {
		spec := &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: tc.replicas, HighAvailability: tc.ha}}
		spec.Name = "adhar"
		err := p.validateClusterSpec(spec)
		if tc.err {
			if err == nil {
				t.Errorf("replicas %d accepted", tc.replicas)
			}
			continue
		}
		if err != nil {
			t.Errorf("replicas %d (ha=%v) refused: %v", tc.replicas, tc.ha, err)
		} else if spec.ControlPlane.Replicas != tc.want {
			t.Errorf("replicas %d (ha=%v) → %d, want %d", tc.replicas, tc.ha, spec.ControlPlane.Replicas, tc.want)
		}
	}
}

func TestControlPlanePlanGrowsShrinksWithinQuorumAndRefusesConversion(t *testing.T) {
	t.Parallel()
	simple := vmNaming{cluster: "adhar"}
	legacy := vmNaming{cluster: "adhar", legacy: true}
	cps := func(n int, naming vmNaming) []string {
		var out []string
		for i := 0; i < n; i++ {
			out = append(out, naming.controlPlane(i))
		}
		return append(out, "adhar-workers-0", "adhar-workers-1")
	}
	for _, tc := range []struct {
		name     string
		naming   vmNaming
		existing []string
		desired  int
		ha       bool
		remove   []string
		err      string
	}{
		{name: "new HA cluster", naming: simple, desired: 3, ha: true},
		{name: "new single", naming: simple, desired: 1},
		{name: "re-run single", naming: simple, existing: cps(1, simple), desired: 1},
		{name: "re-run HA", naming: simple, existing: cps(3, simple), desired: 3, ha: true},
		{name: "grow 3 to 5", naming: simple, existing: cps(3, simple), desired: 5, ha: true},
		{name: "HA create that stopped after cp-0", naming: simple, existing: cps(1, simple), desired: 3, ha: true},
		{name: "single to HA", naming: simple, existing: cps(1, simple), desired: 3, err: "cannot be made highly available in place"},
		{name: "legacy single to HA", naming: legacy, existing: cps(1, legacy), desired: 3, err: "cannot be made highly available in place"},
		{name: "shrink 5 to 3", naming: simple, existing: cps(5, simple), desired: 3, ha: true, remove: []string{"adhar-cp-4", "adhar-cp-3"}},
		{name: "shrink 3 to 1", naming: simple, existing: cps(3, simple), desired: 1, ha: true, err: "quorum"},
		{name: "shrink 7 to 3", naming: simple, existing: cps(7, simple), desired: 3, ha: true, err: "quorum"},
		{name: "legacy shrink 5 to 3", naming: legacy, existing: cps(5, legacy), desired: 3, ha: true, remove: []string{"adhar-master-4", "adhar-master-3"}},
	} {
		remove, err := planControlPlanes(tc.naming, tc.existing, tc.desired, tc.ha)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if !reflect.DeepEqual(remove, tc.remove) {
			t.Errorf("%s: remove = %v, want %v", tc.name, remove, tc.remove)
		}
	}
}

func TestExistingControlPlanesAreThisClustersOnly(t *testing.T) {
	t.Parallel()
	vm := func(name, cluster string) *armcompute.VirtualMachine {
		v := &armcompute.VirtualMachine{Name: to.Ptr(name)}
		if cluster != "" {
			v.Tags = clusterTags(cluster, nil)
		}
		return v
	}
	f := &fakeAzure{vms: map[string][]*armcompute.VirtualMachine{"rg": {
		vm("adhar-cp-0", "adhar"),
		vm("adhar-cp-1", ""), // untagged, read from its name
		vm("adhar-workers-0", "adhar"),
		vm("adhar-dev-cp-0", "adhar-dev"),
		vm("adhar-cp-2", "adhar-dev"), // a tag naming another cluster wins over the name
	}}}
	got, err := azureWith(f).existingControlPlanes(context.Background(), "rg", vmNaming{cluster: "adhar"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"adhar-cp-0", "adhar-cp-1"}) {
		t.Errorf("control planes = %v", got)
	}
}

func TestHAMachinesStartWithTheFirstControlPlane(t *testing.T) {
	t.Parallel()
	nodes := []NodeInfo{
		{VMName: "adhar-cp-2", PublicIP: "3", PrivateIP: "10.0.0.6"},
		{VMName: "adhar-cp-0", PublicIP: "1", PrivateIP: "10.0.0.4"},
		{VMName: "adhar-cp-1", PublicIP: "2", PrivateIP: "10.0.0.5"},
	}
	m := haMachines(nodes, vmNaming{cluster: "adhar"})
	if m[0].Name != "adhar-cp-0" || m[1].Name != "adhar-cp-1" || m[2].Name != "adhar-cp-2" {
		t.Fatalf("order = %v; cp-0 must run kubeadm init", m)
	}
	if m[0].NodeName != "adhar-cp-0" || m[0].PrivateIP != "10.0.0.4" || m[0].PublicIP != "1" {
		t.Errorf("machine = %+v: it must advertise its private address and register under its VM name", m[0])
	}
	if l := haMachines([]NodeInfo{{VMName: "adhar-master-0"}}, vmNaming{cluster: "adhar", legacy: true}); l[0].NodeName != "" {
		t.Errorf("a legacy control plane keeps its hostname, got node name %q", l[0].NodeName)
	}
}

func TestPreflightAndTeardownCountEveryControlPlane(t *testing.T) {
	t.Parallel()
	spec := &types.ClusterSpec{
		ControlPlane: types.ControlPlaneSpec{HighAvailability: true},
		NodeGroups:   []types.NodeGroupSpec{{Name: "workers", Replicas: 2}},
	}
	if got := plannedNodeCount(spec); got != 5 {
		t.Errorf("an HA spec with 2 workers plans %d VMs, want 5", got)
	}
	spec.ControlPlane = types.ControlPlaneSpec{Replicas: 5}
	if got := plannedNodeCount(spec); got != 7 {
		t.Errorf("5 control planes + 2 workers = %d, want 7", got)
	}
	p := &Provider{config: &Config{Location: "centralindia", ControlPlaneVMSize: "Standard_E4bds_v5"}}
	if _, shape := p.plannedVCPUs(context.Background(), spec); !strings.HasPrefix(shape, "5 × Standard_E4bds_v5") {
		t.Errorf("quota shape = %q, want all 5 control planes costed", shape)
	}
	spec.ControlPlane = types.ControlPlaneSpec{HighAvailability: true}
	if _, shape := p.plannedVCPUs(context.Background(), spec); !strings.HasPrefix(shape, "3 × ") {
		t.Errorf("quota shape = %q, want the default 3 control planes costed", shape)
	}
	// The maxWorkers hint subtracts the control planes from the limit; it
	// needs live VM sizes to compute, so its count is pinned at the source.
	if !strings.Contains(funcBody(t, azureFile(t, "preflight.go"), "quotaFitHint"), "cpReplicas := provider.ControlPlaneCount(spec)") {
		t.Error("quotaFitHint must cost every control plane before naming a maxWorkers that fits")
	}
}

func TestHAControlPlaneTrafficIsAdmittedByTheNSG(t *testing.T) {
	t.Parallel()
	api, internal := false, false
	for _, r := range clusterSecurityRules() {
		p := r.Properties
		if *p.Direction != armnetwork.SecurityRuleDirectionInbound {
			continue
		}
		if *p.Access == armnetwork.SecurityRuleAccessDeny {
			// Azure's AllowAzureLoadBalancerInBound (65001) is what admits the
			// API probe; a deny rule of ours ahead of it would mark every
			// control plane down.
			t.Errorf("rule %s denies traffic; the API load balancer's health probe could be refused", *r.Name)
		}
		if *p.DestinationPortRange == "6443" && *p.SourceAddressPrefix == "*" {
			api = true
		}
		if *p.DestinationPortRange == "*" && *p.SourceAddressPrefix == "VirtualNetwork" && *p.DestinationAddressPrefix == "VirtualNetwork" {
			internal = true
		}
	}
	if !api {
		t.Error("6443 must be open to the load balancer's clients")
	}
	if !internal {
		t.Error("control planes must reach each other's etcd (2379-2380) and kubelets (10250) inside the VNet")
	}
}

func TestWorkerPathsNeverTakeAControlPlane(t *testing.T) {
	t.Parallel()
	for _, g := range []string{"cp", "CP", "master", " master "} {
		if refuseControlPlaneGroup(g) == nil {
			t.Errorf("node group %q would scale the control planes as workers", g)
		}
	}
	if err := refuseControlPlaneGroup("workers"); err != nil {
		t.Errorf("an ordinary group refused: %v", err)
	}
	src := azureFile(t, "provider.go")
	for _, fn := range []string{"ScaleNodeGroup", "AddNodeGroup"} {
		if !strings.Contains(funcBody(t, src, fn), "refuseControlPlaneGroup(") {
			t.Errorf("%s must refuse a node group named after the control plane", fn)
		}
	}
	naming := vmNaming{cluster: "adhar"}
	vms := []string{"adhar-cp-0", "adhar-cp-1", "adhar-cp-2", "adhar-workers-0", "adhar-workers-1", "adhar-master-0"}
	if got := workerVMs(naming, vms); !reflect.DeepEqual(got, []string{"adhar-workers-0", "adhar-workers-1"}) {
		t.Errorf("workers = %v", got)
	}
	add, remove := naming.group("workers").Plan(workerVMs(naming, vms), 0)
	if len(add) != 0 || !reflect.DeepEqual(remove, []string{"adhar-workers-1", "adhar-workers-0"}) {
		t.Errorf("scaling workers to 0 plans add %v remove %v", add, remove)
	}
	joined := provider.JoinedNodes{Names: map[string]bool{"adhar-workers-0": true}}
	if got := unjoinedVMs(vms, naming.group("workers"), joined); !reflect.DeepEqual(got, []string{"adhar-workers-1"}) {
		t.Errorf("unjoined = %v: a control plane must never be joined as a worker", got)
	}
	size := pickWorkerVMSize(vms, naming.group("workers"), "fallback", func(vm string) string {
		if naming.isControlPlane(vm) {
			return "Standard_E2bds_v5"
		}
		return ""
	})
	if size != "fallback" {
		t.Errorf("a worker took a control plane's size %q", size)
	}
}

func TestTeardownClaimsTheAPILoadBalancerForItsOwnClusterOnly(t *testing.T) {
	t.Parallel()
	mine := apiLoadBalancerSpec("l", "s", "rg", "adhar")
	sibling := apiLoadBalancerSpec("l", "s", "rg", "adhar-dev")
	if !azureResourceBelongsToCluster(apiLoadBalancerName("adhar"), mine.Tags, "adhar") {
		t.Error("the teardown of adhar must delete adhar-api-lb")
	}
	if azureResourceBelongsToCluster(apiLoadBalancerName("adhar-dev"), sibling.Tags, "adhar") {
		t.Error("the teardown of adhar must not delete its sibling adhar-dev's API load balancer")
	}
	ip := apiPublicIPSpec("l", "adhar")
	if !ownsByPrefix(apiPublicIPName("adhar"), ip.Tags, "adhar", nil) {
		t.Error("the by-prefix sweep must find adhar-api-pip")
	}
	if ownsByPrefix(apiPublicIPName("adhar-dev"), apiPublicIPSpec("l", "adhar-dev").Tags, "adhar", nil) {
		t.Error("the by-prefix sweep took a sibling's API public IP")
	}

	// NICs (which hold the backend pool) go before the load balancer, which
	// goes before its frontend address, which goes before the network.
	body := funcBody(t, azureFile(t, "teardown.go"), "deleteClusterResources")
	order := []string{"p.networkInterfaceClient.BeginDelete", "p.sweepLoadBalancers(", "p.sweepPublicIPs(", "p.virtualNetworkClient.BeginDelete"}
	last := -1
	for _, step := range order {
		i := strings.Index(body, step)
		if i < 0 || i < last {
			t.Fatalf("teardown order broken at %s: Azure refuses to delete a load balancer whose pool a NIC still holds, or an address a frontend still uses", step)
		}
		last = i
	}
}

func TestControlPlaneSSHAddressIsNeverTheLoadBalancer(t *testing.T) {
	t.Parallel()
	ha := &types.Cluster{Endpoint: "https://20.0.0.10:6443", Metadata: map[string]interface{}{controlPlaneIPKey: "20.0.0.4"}}
	if got := controlPlaneSSHIP(ha); got != "20.0.0.4" {
		t.Errorf("HA SSH target = %q: the API load balancer forwards 6443 only", got)
	}
	discover := funcBody(t, azureFile(t, "provider.go"), "discoverExistingClusters")
	for _, want := range []string{"p.apiLoadBalancerAddress(", "endpoint = provider.APIEndpointURL(addr)", "cluster.Metadata[controlPlaneIPKey] = masterIP"} {
		if !strings.Contains(discover, want) {
			t.Errorf("discovery lost %q: a rediscovered HA cluster would be reached (and SSHed) on the wrong address", want)
		}
	}
	single := &types.Cluster{Endpoint: "https://20.0.0.4:6443"}
	if got := controlPlaneSSHIP(single); got != "20.0.0.4" {
		t.Errorf("single SSH target = %q", got)
	}
	src := azureFile(t, "provider.go")
	for _, fn := range []string{"AddNodeGroup", "ScaleNodeGroup", "UpgradeCluster", "GetKubeconfig"} {
		body := funcBody(t, src, fn)
		if strings.Contains(body, "masterIPFromEndpoint(cluster.Endpoint)") || !strings.Contains(body, "controlPlaneSSHIP(cluster)") {
			t.Errorf("%s must reach the control plane through controlPlaneSSHIP, never the endpoint", fn)
		}
	}
}

func TestUpgradeMovesEveryControlPlane(t *testing.T) {
	t.Parallel()
	naming := vmNaming{cluster: "adhar"}
	vms := []string{"adhar-cp-2", "adhar-workers-0", "adhar-cp-0", "adhar-cp-1"}
	if got := otherControlPlanes(naming, vms, "adhar-cp-0"); !reflect.DeepEqual(got, []string{"adhar-cp-1", "adhar-cp-2"}) {
		t.Errorf("other control planes = %v", got)
	}
	body := funcBody(t, azureFile(t, "provider.go"), "UpgradeCluster")
	if !strings.Contains(body, "provider.KubeadmUpgradeCluster(ctx, signer, azureSSHUser, masterIP, workerIPs, version, otherCPIPs...)") {
		t.Error("UpgradeCluster must pass the other control planes, or their API servers stay a version behind")
	}
}

func TestCreateBuildsTheLoadBalancerBeforeTheControlPlanes(t *testing.T) {
	t.Parallel()
	src := azureFile(t, "provider.go")
	infra := funcBody(t, src, "createClusterInfrastructure")
	plan := strings.Index(infra, "planControlPlanes(")
	lb := strings.Index(infra, "p.ensureAPILoadBalancer(")
	vms := strings.Index(infra, "p.createMasterNodes(")
	if plan < 0 || lb < 0 || vms < 0 || plan > lb || lb > vms {
		t.Error("createClusterInfrastructure must refuse an impossible change, then build the API load balancer, before any control-plane VM")
	}
	if !strings.Contains(infra, `spec.ControlPlane.Replicas > 1 || apiAddress != ""`) {
		t.Error("a cluster built highly available must keep its API load balancer whatever a later spec says")
	}
	create := funcBody(t, src, "CreateCluster")
	for _, want := range []string{
		"p.bootstrapHAControlPlanes(ctx, signer, spec, infrastructure)",
		"p.retireControlPlanes(",
		"cluster.Endpoint = provider.APIEndpointURL(infrastructure.APIAddress)",
		"resourceTracker.LoadBalancers = append(",
	} {
		if !strings.Contains(create, want) {
			t.Errorf("CreateCluster lost %q", want)
		}
	}
}
