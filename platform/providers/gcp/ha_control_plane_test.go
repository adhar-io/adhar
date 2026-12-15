package gcp

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"

	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"golang.org/x/crypto/ssh"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// fakeLB is gcpAPILBCloud in memory: every mutating call is logged in order,
// a read of something absent is a 404 and a second insert is a 409, as the
// Compute API answers.
type fakeLB struct {
	addresses map[string]*computepb.Address
	checks    map[string]*computepb.HealthCheck
	groups    map[string]*computepb.InstanceGroup // zone/name
	members   map[string][]string                 // zone/name → instance URLs
	backends  map[string]*computepb.BackendService
	rules     map[string]*computepb.ForwardingRule
	calls     []string
	// addErr, when set, is what AddInstanceGroupMember returns.
	addErr error
}

func newFakeLB() *fakeLB {
	return &fakeLB{
		addresses: map[string]*computepb.Address{},
		checks:    map[string]*computepb.HealthCheck{},
		groups:    map[string]*computepb.InstanceGroup{},
		members:   map[string][]string{},
		backends:  map[string]*computepb.BackendService{},
		rules:     map[string]*computepb.ForwardingRule{},
	}
}

func notFound(kind, name string) error {
	return &googleapi.Error{Code: http.StatusNotFound, Message: fmt.Sprintf("The resource '%s %s' was not found", kind, name)}
}

func exists(kind, name string) error {
	return &googleapi.Error{Code: http.StatusConflict, Message: fmt.Sprintf("The resource '%s %s' already exists", kind, name)}
}

func (f *fakeLB) log(format string, a ...interface{}) {
	f.calls = append(f.calls, fmt.Sprintf(format, a...))
}

func (f *fakeLB) GetAddress(_ context.Context, name string) (*computepb.Address, error) {
	if a, ok := f.addresses[name]; ok {
		return a, nil
	}
	return nil, notFound("address", name)
}
func (f *fakeLB) InsertAddress(_ context.Context, a *computepb.Address) error {
	if _, ok := f.addresses[a.GetName()]; ok {
		f.log("conflicting insert address %s", a.GetName())
		return exists("address", a.GetName())
	}
	f.log("insert address %s", a.GetName())
	c := proto.Clone(a).(*computepb.Address)
	if c.Address == nil {
		c.Address = ptrString("203.0.113.10")
	}
	f.addresses[a.GetName()] = c
	return nil
}
func (f *fakeLB) DeleteAddress(_ context.Context, name string) error {
	if _, ok := f.addresses[name]; !ok {
		return notFound("address", name)
	}
	f.log("delete address %s", name)
	delete(f.addresses, name)
	return nil
}
func (f *fakeLB) ListAddresses(context.Context) ([]*computepb.Address, error) {
	var out []*computepb.Address
	for _, a := range f.addresses {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetName() < out[j].GetName() })
	return out, nil
}

func (f *fakeLB) GetHealthCheck(_ context.Context, name string) (*computepb.HealthCheck, error) {
	if hc, ok := f.checks[name]; ok {
		return hc, nil
	}
	return nil, notFound("healthCheck", name)
}
func (f *fakeLB) InsertHealthCheck(_ context.Context, hc *computepb.HealthCheck) error {
	if _, ok := f.checks[hc.GetName()]; ok {
		f.log("conflicting insert healthCheck %s", hc.GetName())
		return exists("healthCheck", hc.GetName())
	}
	f.log("insert health check %s", hc.GetName())
	f.checks[hc.GetName()] = hc
	return nil
}
func (f *fakeLB) DeleteHealthCheck(_ context.Context, name string) error {
	if _, ok := f.checks[name]; !ok {
		return notFound("healthCheck", name)
	}
	f.log("delete health check %s", name)
	delete(f.checks, name)
	return nil
}

func (f *fakeLB) GetInstanceGroup(_ context.Context, zone, name string) (*computepb.InstanceGroup, error) {
	if g, ok := f.groups[zone+"/"+name]; ok {
		return g, nil
	}
	return nil, notFound("instanceGroup", name)
}
func (f *fakeLB) InsertInstanceGroup(_ context.Context, zone string, g *computepb.InstanceGroup) error {
	if _, ok := f.groups[zone+"/"+g.GetName()]; ok {
		f.log("conflicting insert instanceGroup %s", g.GetName())
		return exists("instanceGroup", g.GetName())
	}
	f.log("insert instance group %s/%s", zone, g.GetName())
	f.groups[zone+"/"+g.GetName()] = g
	return nil
}
func (f *fakeLB) DeleteInstanceGroup(_ context.Context, zone, name string) error {
	if _, ok := f.groups[zone+"/"+name]; !ok {
		return notFound("instanceGroup", name)
	}
	f.log("delete instance group %s/%s", zone, name)
	delete(f.groups, zone+"/"+name)
	delete(f.members, zone+"/"+name)
	return nil
}
func (f *fakeLB) InstanceGroupMembers(_ context.Context, zone, group string) ([]string, error) {
	if _, ok := f.groups[zone+"/"+group]; !ok {
		return nil, notFound("instanceGroup", group)
	}
	return f.members[zone+"/"+group], nil
}
func (f *fakeLB) AddInstanceGroupMember(_ context.Context, zone, group, url string) error {
	f.log("add member %s %s", group, lastSegment(url))
	if f.addErr != nil {
		return f.addErr
	}
	f.members[zone+"/"+group] = append(f.members[zone+"/"+group], url)
	return nil
}
func (f *fakeLB) RemoveInstanceGroupMember(_ context.Context, zone, group, url string) error {
	f.log("remove member %s %s", group, lastSegment(url))
	var kept []string
	for _, m := range f.members[zone+"/"+group] {
		if m != url {
			kept = append(kept, m)
		}
	}
	f.members[zone+"/"+group] = kept
	return nil
}

func (f *fakeLB) GetBackendService(_ context.Context, name string) (*computepb.BackendService, error) {
	if b, ok := f.backends[name]; ok {
		return b, nil
	}
	return nil, notFound("backendService", name)
}
func (f *fakeLB) InsertBackendService(_ context.Context, b *computepb.BackendService) error {
	if _, ok := f.backends[b.GetName()]; ok {
		f.log("conflicting insert backendService %s", b.GetName())
		return exists("backendService", b.GetName())
	}
	f.log("insert backend service %s", b.GetName())
	f.backends[b.GetName()] = b
	return nil
}
func (f *fakeLB) DeleteBackendService(_ context.Context, name string) error {
	if _, ok := f.backends[name]; !ok {
		return notFound("backendService", name)
	}
	f.log("delete backend service %s", name)
	delete(f.backends, name)
	return nil
}

func (f *fakeLB) GetForwardingRule(_ context.Context, name string) (*computepb.ForwardingRule, error) {
	if r, ok := f.rules[name]; ok {
		return r, nil
	}
	return nil, notFound("forwardingRule", name)
}
func (f *fakeLB) InsertForwardingRule(_ context.Context, r *computepb.ForwardingRule) error {
	if _, ok := f.rules[r.GetName()]; ok {
		f.log("conflicting insert forwardingRule %s", r.GetName())
		return exists("forwardingRule", r.GetName())
	}
	f.log("insert forwarding rule %s", r.GetName())
	f.rules[r.GetName()] = r
	return nil
}
func (f *fakeLB) DeleteForwardingRule(_ context.Context, name string) error {
	if _, ok := f.rules[name]; !ok {
		return notFound("forwardingRule", name)
	}
	f.log("delete forwarding rule %s", name)
	delete(f.rules, name)
	return nil
}
func (f *fakeLB) ListForwardingRules(context.Context) ([]*computepb.ForwardingRule, error) {
	var out []*computepb.ForwardingRule
	for _, r := range f.rules {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetName() < out[j].GetName() })
	return out, nil
}

func (f *fakeLB) inserts() []string {
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, "insert ") {
			out = append(out, c)
		}
	}
	return out
}

func haTestProvider(lb gcpAPILBCloud) *Provider {
	return &Provider{
		config:           &Config{ProjectID: "proj", Region: "us-central1", Zone: "us-central1-a", VPCName: "adhar-vpc", SubnetName: "adhar-subnet", SubnetCIDR: "10.0.0.0/24"},
		apiLBCloud:       lb,
		clusters:         map[string]*ClusterInfrastructure{},
		resourceTrackers: map[string]*ResourceTracker{},
	}
}

// The load balancer is built in the order its references require, with the
// shape a passthrough API load balancer needs.
func TestAPILoadBalancerIsBuiltInDependencyOrder(t *testing.T) {
	lb := newFakeLB()
	p := haTestProvider(lb)
	ip, err := p.ensureAPILoadBalancer(context.Background(), "adhar", "us-central1-a", "adhar-vpc")
	if err != nil {
		t.Fatal(err)
	}
	if ip != "203.0.113.10" {
		t.Errorf("returned %q, not the reserved address", ip)
	}
	want := []string{
		"insert address adhar-api-ip",
		"insert health check adhar-api-hc",
		"insert instance group us-central1-a/adhar-api-cp",
		"insert backend service adhar-api-be",
		"insert forwarding rule adhar-api-fr",
	}
	if got := lb.inserts(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("creation order\n got %v\nwant %v", got, want)
	}
	fr := lb.rules["adhar-api-fr"]
	if fr.GetIPAddress() != ip || fr.GetIPProtocol() != "TCP" || strings.Join(fr.GetPorts(), ",") != "6443" ||
		fr.GetLoadBalancingScheme() != "EXTERNAL" || !strings.HasSuffix(fr.GetBackendService(), "/backendServices/adhar-api-be") {
		t.Errorf("forwarding rule is not a passthrough rule for 6443 on the API address: %v", fr)
	}
	if fr.GetLabels()[apiLBClusterLabel] != "adhar" || lb.addresses["adhar-api-ip"].GetLabels()[apiLBClusterLabel] != "adhar" {
		t.Error("the address and the forwarding rule must carry the cluster label teardown finds them by")
	}
	be := lb.backends["adhar-api-be"]
	if be.GetLoadBalancingScheme() != "EXTERNAL" || be.GetProtocol() != "TCP" || len(be.GetBackends()) != 1 ||
		be.GetBackends()[0].GetBalancingMode() != "CONNECTION" ||
		be.GetBackends()[0].GetGroup() != "projects/proj/zones/us-central1-a/instanceGroups/adhar-api-cp" ||
		strings.Join(be.GetHealthChecks(), ",") != "projects/proj/regions/us-central1/healthChecks/adhar-api-hc" {
		t.Errorf("backend service is not an external TCP service over the control-plane group: %v", be)
	}
	hc := lb.checks["adhar-api-hc"]
	if hc.GetType() != "TCP" || hc.GetTcpHealthCheck().GetPort() != 6443 {
		t.Errorf("health check must be TCP 6443: %v", hc)
	}
	for _, d := range []string{hc.GetDescription(), be.GetDescription(), lb.groups["us-central1-a/adhar-api-cp"].GetDescription()} {
		if n, ok := clusterNameFromMarker(d); !ok || n != "adhar" {
			t.Errorf("unlabelled resource carries no cluster marker: %q", d)
		}
	}
	if lb.groups["us-central1-a/adhar-api-cp"].GetNetwork() != "projects/proj/global/networks/adhar-vpc" {
		t.Error("the instance group must be in the cluster's network")
	}
}

// A re-run keeps everything a previous run made.
func TestAPILoadBalancerEnsureIsIdempotent(t *testing.T) {
	lb := newFakeLB()
	p := haTestProvider(lb)
	ctx := context.Background()
	if _, err := p.ensureAPILoadBalancer(ctx, "adhar", "us-central1-a", "adhar-vpc"); err != nil {
		t.Fatal(err)
	}
	lb.calls = nil
	ip, err := p.ensureAPILoadBalancer(ctx, "adhar", "us-central1-a", "adhar-vpc")
	if err != nil || ip != "203.0.113.10" {
		t.Fatalf("re-run: %q, %v", ip, err)
	}
	if len(lb.calls) != 0 {
		t.Errorf("a re-run created or changed something: %v", lb.calls)
	}
	// A create interrupted after the address: the rest is completed.
	delete(lb.rules, "adhar-api-fr")
	delete(lb.backends, "adhar-api-be")
	if _, err := p.ensureAPILoadBalancer(ctx, "adhar", "us-central1-a", "adhar-vpc"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(lb.inserts(), "|"); got != "insert backend service adhar-api-be|insert forwarding rule adhar-api-fr" {
		t.Errorf("an interrupted load balancer was completed with %s", got)
	}
}

// Another cluster's address, or a rule serving another address, is refused —
// never adopted as this cluster's endpoint.
func TestAPILoadBalancerRefusesWhatIsNotItsOwn(t *testing.T) {
	lb := newFakeLB()
	lb.addresses["adhar-api-ip"] = &computepb.Address{Name: ptrString("adhar-api-ip"), Address: ptrString("198.51.100.1"),
		Labels: map[string]string{apiLBClusterLabel: "other"}}
	p := haTestProvider(lb)
	if _, err := p.ensureAPILoadBalancer(context.Background(), "adhar", "us-central1-a", "adhar-vpc"); err == nil || !strings.Contains(err.Error(), "not cluster adhar's") {
		t.Errorf("a foreign address was not refused: %v", err)
	}
	if len(lb.calls) != 0 {
		t.Errorf("created %v beside a foreign address", lb.calls)
	}

	lb = newFakeLB()
	p = haTestProvider(lb)
	lb.rules["adhar-api-fr"] = &computepb.ForwardingRule{Name: ptrString("adhar-api-fr"), IPAddress: ptrString("198.51.100.7"),
		Labels: map[string]string{apiLBClusterLabel: "adhar"}}
	if _, err := p.ensureAPILoadBalancer(context.Background(), "adhar", "us-central1-a", "adhar-vpc"); err == nil || !strings.Contains(err.Error(), "198.51.100.7") {
		t.Errorf("a forwarding rule on another address was accepted: %v", err)
	}
}

func TestAPILoadBalancerNamesAreValid(t *testing.T) {
	if _, err := apiLBNamesFor("adhar"); err != nil {
		t.Errorf("adhar: %v", err)
	}
	for _, bad := range []string{strings.Repeat("a", 57), "Adhar", "9lives"} {
		if _, err := apiLBNamesFor(bad); err == nil {
			t.Errorf("%q names an invalid load balancer and was accepted", bad)
		}
	}
	if _, err := apiLBNamesFor(strings.Repeat("a", 56)); err != nil {
		t.Errorf("a 56-character name fits 63 with -api-ip: %v", err)
	}
}

// AddBackend is called for every member on every run: a member already there
// is success, whether the listing or the add says so; removal is the same.
func TestAPIBackendMembershipIsIdempotent(t *testing.T) {
	lb := newFakeLB()
	p := haTestProvider(lb)
	ctx := context.Background()
	if _, err := p.ensureAPILoadBalancer(ctx, "adhar", "us-central1-a", "adhar-vpc"); err != nil {
		t.Fatal(err)
	}
	lb.calls = nil
	for i := 0; i < 2; i++ {
		if err := p.addAPIBackend(ctx, "adhar", "us-central1-a", "adhar-cp-0"); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(lb.calls, "|") != "add member adhar-api-cp adhar-cp-0" {
		t.Errorf("a second add was not a no-op: %v", lb.calls)
	}
	lb.addErr = &googleapi.Error{Code: http.StatusBadRequest, Message: "memberAlreadyExists: adhar-cp-1 is already a member of adhar-api-cp"}
	if err := p.addAPIBackend(ctx, "adhar", "us-central1-a", "adhar-cp-1"); err != nil {
		t.Errorf("the API saying the member already exists is success: %v", err)
	}
	lb.addErr = &googleapi.Error{Code: http.StatusForbidden, Message: "permission denied"}
	if err := p.addAPIBackend(ctx, "adhar", "us-central1-a", "adhar-cp-2"); err == nil {
		t.Error("a real add failure was swallowed")
	}

	lb.calls = nil
	if err := p.removeAPIBackend(ctx, "adhar", "us-central1-a", "adhar-cp-4"); err != nil || len(lb.calls) != 0 {
		t.Errorf("removing a non-member: %v %v", err, lb.calls)
	}
	if err := p.removeAPIBackend(ctx, "adhar", "us-central1-a", "adhar-cp-0"); err != nil || strings.Join(lb.calls, "|") != "remove member adhar-api-cp adhar-cp-0" {
		t.Errorf("removing a member: %v %v", err, lb.calls)
	}
	if err := p.removeAPIBackend(ctx, "gone", "us-central1-a", "gone-cp-0"); err != nil {
		t.Errorf("removing from a group that does not exist is success: %v", err)
	}
}

// Teardown removes every piece, referrers before referents, found by name and
// by label (a renamed forwarding rule and what it references included) — and
// nothing that is not marked as this cluster's.
func TestAPILoadBalancerTeardownOrderAndOwnership(t *testing.T) {
	lb := newFakeLB()
	p := haTestProvider(lb)
	ctx := context.Background()
	if _, err := p.ensureAPILoadBalancer(ctx, "adhar", "us-central1-a", "adhar-vpc"); err != nil {
		t.Fatal(err)
	}
	// A drifted set: a labelled rule under another name, its backend service
	// in another zone's group, and a labelled second address.
	lb.rules["adhar-api-old"] = &computepb.ForwardingRule{Name: ptrString("adhar-api-old"), Labels: map[string]string{apiLBClusterLabel: "adhar"},
		BackendService: ptrString("projects/proj/regions/us-central1/backendServices/adhar-api-be-old")}
	lb.backends["adhar-api-be-old"] = &computepb.BackendService{Name: ptrString("adhar-api-be-old"), Description: ptrString(clusterMarker("adhar", "x")),
		HealthChecks: []string{"projects/proj/regions/us-central1/healthChecks/adhar-api-hc-old"},
		Backends:     []*computepb.Backend{{Group: ptrString("projects/proj/zones/us-central1-b/instanceGroups/adhar-api-cp-old")}}}
	lb.checks["adhar-api-hc-old"] = &computepb.HealthCheck{Name: ptrString("adhar-api-hc-old"), Description: ptrString(clusterMarker("adhar", "x"))}
	lb.groups["us-central1-b/adhar-api-cp-old"] = &computepb.InstanceGroup{Name: ptrString("adhar-api-cp-old"), Description: ptrString(clusterMarker("adhar", "x"))}
	lb.addresses["adhar-api-ip-old"] = &computepb.Address{Name: ptrString("adhar-api-ip-old"), Labels: map[string]string{apiLBClusterLabel: "adhar"}}
	// Not this cluster's: another cluster's labelled rule, and a same-pattern
	// health check nobody marked.
	lb.rules["adhar-dev-api-fr"] = &computepb.ForwardingRule{Name: ptrString("adhar-dev-api-fr"), Labels: map[string]string{apiLBClusterLabel: "adhar-dev"}}
	lb.checks["adhar-api-hc-x"] = &computepb.HealthCheck{Name: ptrString("adhar-api-hc-x")}
	lb.backends["adhar-api-be"].HealthChecks = append(lb.backends["adhar-api-be"].HealthChecks, "projects/proj/regions/us-central1/healthChecks/adhar-api-hc-x")
	lb.rules["adhar-api-stray"] = &computepb.ForwardingRule{Name: ptrString("adhar-api-stray"), Labels: map[string]string{apiLBClusterLabel: "adhar"},
		BackendService: ptrString("projects/proj/regions/us-central1/backendServices/someone-elses-be")}
	lb.backends["someone-elses-be"] = &computepb.BackendService{Name: ptrString("someone-elses-be")}
	lb.calls = nil

	if errs := p.deleteAPILoadBalancer(ctx, "adhar", "us-central1-a"); len(errs) != 0 {
		t.Fatalf("teardown errors: %v", errs)
	}
	rank := map[string]int{"forwarding": 0, "backend": 1, "health": 2, "instance": 3, "address": 4}
	last := -1
	for _, c := range lb.calls {
		r, ok := rank[strings.Fields(c)[1]]
		if !ok {
			continue
		}
		if r < last {
			t.Errorf("%q after a resource that depends on it: %v", c, lb.calls)
		}
		last = r
	}
	if len(lb.rules) != 1 || lb.rules["adhar-dev-api-fr"] == nil {
		t.Errorf("forwarding rules left: %v (only adhar-dev's should remain)", keys(lb.rules))
	}
	if len(lb.backends) != 1 || lb.backends["someone-elses-be"] == nil {
		t.Errorf("backend services left: %v (only the unmarked one should remain)", keys(lb.backends))
	}
	if len(lb.groups) != 0 || len(lb.addresses) != 0 {
		t.Errorf("left behind: groups %v addresses %v", keys(lb.groups), keys(lb.addresses))
	}
	if len(lb.checks) != 1 || lb.checks["adhar-api-hc-x"] == nil {
		t.Errorf("health checks left: %v (only the unmarked one should remain)", keys(lb.checks))
	}

	// An address of this cluster's name that another cluster labelled is kept.
	foreign := newFakeLB()
	foreign.addresses["adhar-api-ip"] = &computepb.Address{Name: ptrString("adhar-api-ip"), Labels: map[string]string{apiLBClusterLabel: "other"}}
	if errs := haTestProvider(foreign).deleteAPILoadBalancer(ctx, "adhar", "us-central1-a"); len(errs) != 0 || foreign.addresses["adhar-api-ip"] == nil {
		t.Errorf("another cluster's address was deleted: %v %v", errs, foreign.calls)
	}

	// Again, with nothing left: success, nothing deleted.
	lb.calls = nil
	if errs := p.deleteAPILoadBalancer(ctx, "adhar", "us-central1-a"); len(errs) != 0 || len(lb.calls) != 0 {
		t.Errorf("a second teardown: %v %v", errs, lb.calls)
	}
}

func keys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// A cluster whose only remnant is its API address — a create that stopped
// right after reserving it — is still discovered, so teardown can remove it.
func TestDiscoveryFindsALeftoverAPILoadBalancer(t *testing.T) {
	lb := newFakeLB()
	p := haTestProvider(lb)
	ctx := context.Background()
	if _, err := p.discoverClusterResources(ctx, "gcp/proj/adhar"); err == nil {
		t.Fatal("nothing exists, and discovery found something")
	}
	if _, err := p.ensureAPIAddress(ctx, "adhar"); err != nil {
		t.Fatal(err)
	}
	tr, err := p.discoverClusterResources(ctx, "gcp/proj/adhar")
	if err != nil {
		t.Fatalf("a cluster with only its API address left was not discovered: %v", err)
	}
	if tr.APIAddress != "203.0.113.10" {
		t.Errorf("discovered API address %q", tr.APIAddress)
	}
	// Only the forwarding rule left (its address deleted by hand).
	lb2 := newFakeLB()
	lb2.rules["adhar-api-fr"] = &computepb.ForwardingRule{Name: ptrString("adhar-api-fr"), IPAddress: ptrString("203.0.113.10"),
		Labels: map[string]string{apiLBClusterLabel: "adhar"}}
	if tr2, err := haTestProvider(lb2).discoverClusterResources(ctx, "gcp/proj/adhar"); err != nil || tr2.APIAddress != "203.0.113.10" {
		t.Errorf("a cluster with only its API forwarding rule left was not discovered: %v", err)
	}
	dst := &ResourceTracker{}
	mergeTracker(dst, tr)
	if dst.APIAddress != tr.APIAddress {
		t.Error("mergeTracker drops the API address")
	}
}

// DeleteCluster removes the API load balancer after the instances and before
// the firewall rules, subnet and network, whatever the tracker remembers.
func TestDeleteClusterRemovesTheAPILoadBalancerBeforeTheNetwork(t *testing.T) {
	body := gcpFunc(t, "DeleteCluster")
	lbAt := strings.Index(body, "p.deleteAPILoadBalancer(ctx, extractClusterName(clusterID)")
	for _, before := range []string{"wg.Wait()"} {
		if i := strings.Index(body, before); i < 0 || lbAt < i {
			t.Errorf("the API load balancer must go after %s", before)
		}
	}
	for _, after := range []string{"p.deleteFirewallRule(ctx, ruleName)", "p.deleteSubnet(ctx", "p.deleteNetwork(ctx"} {
		if i := strings.Index(body, after); i < 0 || lbAt < 0 || lbAt > i {
			t.Errorf("the API load balancer must go before %s (its instance group belongs to the network)", after)
		}
	}
	if strings.Contains(body[max(lbAt-200, 0):max(lbAt, 0)], "APIAddress") {
		t.Error("the load balancer teardown must not be gated on the tracker remembering it")
	}
}

func TestCheckHAControlPlaneRefusals(t *testing.T) {
	spec := func(n int) *types.ClusterSpec {
		return withName("adhar", &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: n}})
	}
	ok := haTestProvider(newFakeLB())
	if err := ok.checkHAControlPlane(spec(3)); err != nil {
		t.Errorf("3 control planes: %v", err)
	}
	for _, n := range []int{2, 4, 9} {
		if err := ok.checkHAControlPlane(spec(n)); err == nil {
			t.Errorf("%d control planes accepted", n)
		}
	}
	restricted := haTestProvider(newFakeLB())
	restricted.config.AdminSourceRanges = []string{"203.0.113.0/24"}
	if err := restricted.checkHAControlPlane(spec(3)); err == nil || !strings.Contains(err.Error(), "admin_source_ranges") {
		t.Errorf("restricted admin ranges were accepted: %v", err)
	}
	restricted.config.AdminSourceRanges = []string{"203.0.113.0/24", "0.0.0.0/0"}
	if err := restricted.checkHAControlPlane(spec(3)); err != nil {
		t.Errorf("admin ranges including 0.0.0.0/0 are open: %v", err)
	}
	noLB := haTestProvider(nil)
	if err := noLB.checkHAControlPlane(spec(3)); err == nil || !strings.Contains(err.Error(), "load balancer clients") {
		t.Errorf("no load balancer clients was accepted: %v", err)
	}
	long := spec(3)
	long.Name = strings.Repeat("a", 60)
	if err := ok.checkHAControlPlane(long); err == nil {
		t.Error("a cluster name too long for its load balancer was accepted")
	}
}

// CreateCluster refuses an impossible highly available control plane before
// it creates anything at all.
func TestCreateClusterRefusesBeforeCreatingAnything(t *testing.T) {
	for name, mutate := range map[string]func(*Provider, *types.ClusterSpec){
		"even count":   func(_ *Provider, s *types.ClusterSpec) { s.ControlPlane.Replicas = 2 },
		"admin ranges": func(p *Provider, _ *types.ClusterSpec) { p.config.AdminSourceRanges = []string{"203.0.113.0/24"} },
	} {
		lb := newFakeLB()
		p := haTestProvider(lb)
		spec := withName("adhar", &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 3}})
		mutate(p, spec)
		if _, err := p.CreateCluster(context.Background(), spec); err == nil {
			t.Errorf("%s: CreateCluster succeeded", name)
		}
		if len(lb.calls) != 0 {
			t.Errorf("%s: created %v before refusing", name, lb.calls)
		}
	}
	create := gcpFunc(t, "CreateCluster")
	order := []string{"p.checkHAControlPlane(spec)", "p.resolveAutoDiskType(ctx, spec)", "p.ensureAPIAddress(ctx, spec.Name)",
		"p.createClusterInfrastructure(ctx, spec.Name, spec, naming)", "p.ensureAPILoadBalancer(ctx, spec.Name",
		"bootstrapHAControlPlane(ctx, signer", "provider.APIEndpointURL(apiIP)"}
	last := -1
	for _, s := range order {
		i := strings.Index(create, s)
		if i < 0 || i < last {
			t.Errorf("CreateCluster must call %s after %v", s, order[:max(0, indexOf(order, s))])
		}
		last = i
	}
}

func indexOf(list []string, s string) int {
	for i, x := range list {
		if x == s {
			return i
		}
	}
	return -1
}

// A bare highAvailability flag builds — and is counted as — three.
func TestValidateClusterSpecCountsEveryControlPlane(t *testing.T) {
	p := haTestProvider(newFakeLB())
	for _, tc := range []struct {
		spec types.ControlPlaneSpec
		want int
	}{
		{types.ControlPlaneSpec{}, 1},
		{types.ControlPlaneSpec{Replicas: 1}, 1},
		{types.ControlPlaneSpec{HighAvailability: true}, 3},
		{types.ControlPlaneSpec{Replicas: 5, HighAvailability: true}, 5},
	} {
		s := withName("adhar", &types.ClusterSpec{ControlPlane: tc.spec})
		if err := p.validateClusterSpec(s); err != nil {
			t.Fatal(err)
		}
		if s.ControlPlane.Replicas != tc.want {
			t.Errorf("%+v: %d control planes, want %d", tc.spec, s.ControlPlane.Replicas, tc.want)
		}
	}
}

// Quota counts every control plane, and a highly available spec also needs its
// API address.
func TestQuotaCountsEveryControlPlane(t *testing.T) {
	c := &Config{MachineType: "e2-standard-4", DiskSize: 50, DiskType: "pd-standard"}
	spec := func(cp types.ControlPlaneSpec) *types.ClusterSpec {
		return withName("adhar", &types.ClusterSpec{ControlPlane: cp, NodeGroups: []types.NodeGroupSpec{{Name: "workers", Replicas: 2, InstanceType: "e2-standard-4"}}})
	}
	cpType := c.controlPlaneSize(spec(types.ControlPlaneSpec{Replicas: 1}))
	perCP, ok := machineTypeCPUs(cpType)
	if !ok {
		t.Fatalf("cannot read vCPUs of %s", cpType)
	}
	single := c.regionalCPUs(spec(types.ControlPlaneSpec{Replicas: 1}))
	for _, cp := range []types.ControlPlaneSpec{{Replicas: 3}, {HighAvailability: true}} {
		if got := c.regionalCPUs(spec(cp)); got != single+2*perCP {
			t.Errorf("%+v: %d regional vCPUs, want %d (three control planes)", cp, got, single+2*perCP)
		}
		total, _, _ := c.plannedCPUs(spec(cp))
		if total != single+2*perCP {
			t.Errorf("%+v: planned %d vCPUs, want %d", cp, total, single+2*perCP)
		}
	}
	// Room for one control plane, not three.
	limits := map[string]float64{"CPUS": float64(single + perCP)}
	if p := c.quotaProblems(spec(types.ControlPlaneSpec{Replicas: 1}), limits, map[string]float64{}); len(p) != 0 {
		t.Errorf("a single control plane fits: %v", p)
	}
	if p := c.quotaProblems(spec(types.ControlPlaneSpec{Replicas: 3}), limits, map[string]float64{}); len(p) == 0 {
		t.Error("three control planes do not fit and the quota check passed")
	}
	if dn := gcpDiskNeeds(spec(types.ControlPlaneSpec{HighAvailability: true}), 100, 50, "pd-standard", "pd-standard"); dn["DISKS_TOTAL_GB"] != 3*100+2*50 {
		t.Errorf("disk need %v does not count three control-plane disks", dn)
	}
	// The API address.
	addr := map[string]float64{"STATIC_ADDRESSES": 0, "IN_USE_ADDRESSES": 6}
	if p := c.quotaProblems(spec(types.ControlPlaneSpec{Replicas: 1}), addr, map[string]float64{}); len(p) != 0 {
		t.Errorf("a single control plane needs no address quota: %v", p)
	}
	p := c.quotaProblems(spec(types.ControlPlaneSpec{Replicas: 3}), addr, map[string]float64{})
	if j := strings.Join(p, "\n"); !strings.Contains(j, "STATIC_ADDRESSES") || !strings.Contains(j, "IN_USE_ADDRESSES: need 7") {
		t.Errorf("a highly available spec's addresses were not counted: %v", p)
	}
	if p := c.quotaProblems(spec(types.ControlPlaneSpec{Replicas: 3}), map[string]float64{"STATIC_ADDRESSES": 1, "IN_USE_ADDRESSES": 7}, map[string]float64{}); len(p) != 0 {
		t.Errorf("enough addresses: %v", p)
	}
}

// Every control plane is recognised as one, under both schemes and at every
// index a control plane may have — so no worker path ever counts one.
func TestControlPlanesAreNeverWorkers(t *testing.T) {
	cand := map[string]bool{}
	for _, n := range controlPlaneCandidates("adhar") {
		cand[n] = true
	}
	for i := 0; i < provider.MaxControlPlanes; i++ {
		for _, n := range []string{fmt.Sprintf("adhar-cp-%d", i), fmt.Sprintf("adhar-master-%d", i)} {
			if !cand[n] {
				t.Errorf("%s is never looked for as a control plane", n)
			}
		}
	}
	tags := &computepb.Tags{Items: []string{instanceTag("adhar")}}
	var insts []*computepb.Instance
	for _, n := range []string{"adhar-cp-0", "adhar-cp-4", "adhar-cp-6", "adhar-master-5", "adhar-workers-0", "adhar-workers-1"} {
		insts = append(insts, &computepb.Instance{Name: ptrString(n), Tags: tags})
	}
	var got []string
	for _, w := range workerNodesFromInstances("adhar", "us-central1-a", insts) {
		got = append(got, w.InstanceName)
	}
	if strings.Join(got, ",") != "adhar-workers-0,adhar-workers-1" {
		t.Errorf("workers from a listing with five control planes: %v", got)
	}
	nodes := []NodeInfo{{InstanceName: "adhar-cp-3"}, {InstanceName: "adhar-workers-0"}}
	for _, vm := range gcpWorkerVMs(gcpNaming{cluster: "adhar"}.group("workers"), nodes, nodes[0].CreatedAt) {
		if vm.Name == "adhar-cp-3" {
			t.Error("a control plane is a member of the workers group")
		}
	}
}

// What a re-run does to a cluster's control plane.
func TestPlanControlPlaneChange(t *testing.T) {
	simple := gcpNaming{cluster: "adhar"}
	cps := func(idx ...int) []NodeInfo {
		var out []NodeInfo
		for _, i := range idx {
			out = append(out, NodeInfo{InstanceName: simple.controlPlane(i), PublicIP: fmt.Sprintf("198.51.100.%d", i+1)})
		}
		return out
	}
	names := func(ns []NodeInfo) string {
		var out []string
		for _, n := range ns {
			out = append(out, n.InstanceName)
		}
		return strings.Join(out, ",")
	}
	for _, tc := range []struct {
		name              string
		naming            gcpNaming
		masters           []NodeInfo
		desired           int
		ha                bool
		err               string
		keep, create, ret string
		bootstrap         bool
	}{
		{name: "single stays single", naming: simple, masters: cps(0), desired: 1},
		{name: "pre-HA multi-master left alone", naming: simple, masters: cps(0, 1, 2), desired: 3},
		{name: "single cannot become HA", naming: simple, masters: cps(0), desired: 3, err: "single control plane"},
		{name: "HA re-run finishes and re-adds", naming: simple, masters: cps(0, 1, 2), desired: 3, ha: true, keep: "adhar-cp-0,adhar-cp-1,adhar-cp-2", bootstrap: true},
		{name: "interrupted create", naming: simple, masters: cps(0, 1), desired: 3, ha: true, keep: "adhar-cp-0,adhar-cp-1", create: "adhar-cp-2", bootstrap: true},
		{name: "grow 3 to 5", naming: simple, masters: cps(2, 0, 1), desired: 5, ha: true, keep: "adhar-cp-0,adhar-cp-1,adhar-cp-2", create: "adhar-cp-3,adhar-cp-4", bootstrap: true},
		{name: "shrink 5 to 3", naming: simple, masters: cps(0, 1, 2, 3, 4), desired: 3, ha: true, keep: "adhar-cp-0,adhar-cp-1,adhar-cp-2", ret: "adhar-cp-4,adhar-cp-3"},
		{name: "3 to 1 breaks quorum", naming: simple, masters: cps(0, 1, 2), desired: 1, ha: true, err: "quorum"},
		{name: "7 to 3 breaks quorum", naming: simple, masters: cps(0, 1, 2, 3, 4, 5, 6), desired: 3, ha: true, err: "quorum"},
		{name: "even", naming: simple, masters: cps(0, 1, 2), desired: 4, ha: true, err: "even"},
		{name: "gap", naming: simple, masters: cps(0, 1, 5), desired: 3, ha: true, err: "not numbered"},
		{name: "legacy grows legacy", naming: gcpNaming{cluster: "adhar", legacy: true},
			masters: []NodeInfo{{InstanceName: "adhar-master-0"}, {InstanceName: "adhar-master-1"}, {InstanceName: "adhar-master-2"}}, desired: 5, ha: true,
			keep: "adhar-master-0,adhar-master-1,adhar-master-2", create: "adhar-master-3,adhar-master-4", bootstrap: true},
		{name: "HA asked for one with one left", naming: simple, masters: cps(0), desired: 1, ha: true, keep: "adhar-cp-0"},
	} {
		plan, err := planControlPlaneChange(tc.naming, tc.masters, tc.desired, tc.ha)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: error %v, want %q", tc.name, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if names(plan.Keep) != tc.keep || strings.Join(plan.Create, ",") != tc.create || names(plan.Retire) != tc.ret || plan.Bootstrap != tc.bootstrap {
			t.Errorf("%s: keep %q create %q retire %q bootstrap %v; want %q %q %q %v", tc.name,
				names(plan.Keep), strings.Join(plan.Create, ","), names(plan.Retire), plan.Bootstrap, tc.keep, tc.create, tc.ret, tc.bootstrap)
		}
	}
}

// A retirement goes member by member: etcd and node out through a survivor,
// then out of the load balancer, then the machine. A growth builds the load
// balancer first and hands the existing members to the bootstrap before the
// new ones, so `kubeadm init` can only ever run on a machine that was there.
func TestApplyControlPlaneChangeOrder(t *testing.T) {
	var log []string
	rec := func(format string, a ...interface{}) { log = append(log, fmt.Sprintf(format, a...)) }
	ops := controlPlaneOps{
		ensureLB: func(context.Context) (string, error) { rec("lb"); return "203.0.113.10", nil },
		create: func(_ context.Context, name string) (NodeInfo, error) {
			rec("create %s", name)
			return NodeInfo{InstanceName: name}, nil
		},
		bootstrap: func(_ context.Context, ip string, ms []NodeInfo) error {
			var n []string
			for _, m := range ms {
				n = append(n, m.InstanceName)
			}
			rec("bootstrap %s %s", ip, strings.Join(n, ","))
			return nil
		},
		joined: func(ip string) provider.JoinedNodes {
			rec("joined %s", ip)
			return provider.JoinedNodes{Names: map[string]bool{"adhar-cp-4.zone.internal": true},
				NodeAt: map[string]string{"10.0.0.14": "adhar-cp-4.zone.internal"}}
		},
		retire: func(s, d, node string) error { rec("retire via %s %s %s", s, d, node); return nil },
		removeBackend: func(_ context.Context, i string) error {
			rec("unbackend %s", i)
			return nil
		},
		destroy: func(_ context.Context, m NodeInfo) error { rec("delete %s", m.InstanceName); return nil },
	}
	keep := []NodeInfo{{InstanceName: "adhar-cp-0", PublicIP: "198.51.100.1"}, {InstanceName: "adhar-cp-1"}, {InstanceName: "adhar-cp-2"}}
	shrink := controlPlaneChange{Keep: keep, Retire: []NodeInfo{
		{InstanceName: "adhar-cp-4", PublicIP: "198.51.100.5", PrivateIP: "10.0.0.14"},
		{InstanceName: "adhar-cp-3", PublicIP: "198.51.100.4"},
	}}
	if err := applyControlPlaneChange(context.Background(), shrink, ops); err != nil {
		t.Fatal(err)
	}
	want := "joined 198.51.100.1|" +
		"retire via 198.51.100.1 198.51.100.5 adhar-cp-4.zone.internal|unbackend adhar-cp-4|delete adhar-cp-4|" +
		"retire via 198.51.100.1 198.51.100.4 adhar-cp-3|unbackend adhar-cp-3|delete adhar-cp-3"
	if got := strings.Join(log, "|"); got != want {
		t.Errorf("shrink\n got %s\nwant %s", got, want)
	}

	// A failed retirement stops before the machine is touched.
	log = nil
	failing := ops
	failing.retire = func(string, string, string) error { rec("retire"); return fmt.Errorf("etcd unreachable") }
	if err := applyControlPlaneChange(context.Background(), shrink, failing); err == nil {
		t.Error("a failed retirement was not reported")
	}
	if strings.Contains(strings.Join(log, "|"), "delete") || strings.Contains(strings.Join(log, "|"), "unbackend") {
		t.Errorf("a control plane still in etcd was removed: %v", log)
	}

	log = nil
	grow := controlPlaneChange{Keep: keep, Create: []string{"adhar-cp-3", "adhar-cp-4"}, Bootstrap: true}
	if err := applyControlPlaneChange(context.Background(), grow, ops); err != nil {
		t.Fatal(err)
	}
	want = "lb|create adhar-cp-3|create adhar-cp-4|bootstrap 203.0.113.10 adhar-cp-0,adhar-cp-1,adhar-cp-2,adhar-cp-3,adhar-cp-4"
	if got := strings.Join(log, "|"); got != want {
		t.Errorf("grow\n got %s\nwant %s", got, want)
	}

	log = nil
	noLB := ops
	noLB.ensureLB = func(context.Context) (string, error) { return "", fmt.Errorf("quota") }
	if err := applyControlPlaneChange(context.Background(), grow, noLB); err == nil || len(log) != 0 {
		t.Errorf("machines were created without a load balancer: %v %v", err, log)
	}

	log = nil
	if err := applyControlPlaneChange(context.Background(), controlPlaneChange{Keep: keep}, ops); err != nil || len(log) != 0 {
		t.Errorf("an empty plan did something: %v %v", err, log)
	}
}

// Reusing a single-control-plane cluster changes nothing; asking it to become
// highly available is refused before anything is created.
func TestCompleteExistingCluster(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// No SSH in a unit test: any bootstrap or retirement here is a step the
	// re-run should not have reached.
	var reached []string
	origBoot, origRetire := bootstrapHAControlPlane, retireControlPlane
	defer func() { bootstrapHAControlPlane, retireControlPlane = origBoot, origRetire }()
	bootstrapHAControlPlane = func(context.Context, ssh.Signer, string, provider.HAControlPlaneBootstrap) (string, error) {
		reached = append(reached, "bootstrap")
		return "", fmt.Errorf("bootstrap reached")
	}
	retireControlPlane = func(ssh.Signer, string, string, string, string) error {
		reached = append(reached, "retire")
		return fmt.Errorf("retire reached")
	}
	defer func() {
		if len(reached) != 0 {
			t.Errorf("reached %v", reached)
		}
	}()
	lb := newFakeLB()
	p := haTestProvider(lb)
	p.clusters["gcp/proj/adhar"] = &ClusterInfrastructure{MasterNodes: []NodeInfo{{InstanceName: "adhar-cp-0", PublicIP: "198.51.100.1"}}}
	ctx := context.Background()
	one := withName("adhar", &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 1}})
	if err := p.CompleteExistingCluster(ctx, one, &types.Cluster{Name: "adhar"}); err != nil {
		t.Errorf("single: %v", err)
	}
	// A single cluster this machine has no record of: nothing is asked of it.
	if err := haTestProvider(newFakeLB()).CompleteExistingCluster(ctx, one, &types.Cluster{Name: "adhar"}); err != nil {
		t.Errorf("single, unrecorded: %v", err)
	}
	three := withName("adhar", &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 3}})
	if err := p.CompleteExistingCluster(ctx, three, &types.Cluster{Name: "adhar"}); err == nil || !strings.Contains(err.Error(), "single control plane") {
		t.Errorf("a single-control-plane cluster asked for three: %v", err)
	}
	if len(lb.calls) != 0 {
		t.Errorf("reuse created %v", lb.calls)
	}
	// Built highly available with three; the configuration now says one.
	if _, err := p.ensureAPIAddress(ctx, "adhar"); err != nil {
		t.Fatal(err)
	}
	p.clusters["gcp/proj/adhar"].MasterNodes = []NodeInfo{{InstanceName: "adhar-cp-0"}, {InstanceName: "adhar-cp-1"}, {InstanceName: "adhar-cp-2"}}
	if err := p.CompleteExistingCluster(ctx, one, &types.Cluster{Name: "adhar"}); err == nil || !strings.Contains(err.Error(), "quorum") {
		t.Errorf("3 → 1 was not refused: %v", err)
	}
	// Finishing a highly available cluster needs what creating one needs.
	p.clusters["gcp/proj/adhar"].MasterNodes = []NodeInfo{{InstanceName: "adhar-cp-0"}, {InstanceName: "adhar-cp-1"}, {InstanceName: "adhar-cp-2"}}
	p.config.AdminSourceRanges = []string{"203.0.113.0/24"}
	if err := p.CompleteExistingCluster(ctx, three, &types.Cluster{Name: "adhar"}); err == nil || !strings.Contains(err.Error(), "admin_source_ranges") {
		t.Errorf("a highly available re-run with a restricted API: %v", err)
	}
	p.config.AdminSourceRanges = nil
	// Without the load balancer clients a highly available cluster cannot be
	// told from a single one: refused, never called single.
	blind := haTestProvider(nil)
	blind.clusters["gcp/proj/adhar"] = p.clusters["gcp/proj/adhar"]
	if err := blind.CompleteExistingCluster(ctx, three, &types.Cluster{Name: "adhar"}); err == nil || !strings.Contains(err.Error(), "load balancer clients") {
		t.Errorf("no load balancer clients: %v", err)
	}
	// Managed clusters are the cloud's.
	p.config.ClusterMode = "managed"
	if err := p.CompleteExistingCluster(ctx, one, &types.Cluster{Name: "adhar"}); err != nil {
		t.Errorf("managed: %v", err)
	}
}

// haBootstrap hands the core each control plane under its kubeadm node name
// and adds members to the API load balancer's instance group.
func TestHABootstrapWiring(t *testing.T) {
	lb := newFakeLB()
	p := haTestProvider(lb)
	ctx := context.Background()
	if _, err := p.ensureAPILoadBalancer(ctx, "adhar", "us-central1-a", "adhar-vpc"); err != nil {
		t.Fatal(err)
	}
	spec := withName("adhar", &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 3}})
	masters := []NodeInfo{{InstanceName: "adhar-cp-0", PublicIP: "198.51.100.1", PrivateIP: "10.0.0.2"}, {InstanceName: "adhar-cp-1"}, {InstanceName: "adhar-cp-2"}}
	b := p.haBootstrap(nil, spec, "us-central1-a", "203.0.113.10", gcpNaming{cluster: "adhar"}, masters)
	if b.Endpoint != "203.0.113.10" || len(b.Machines) != 3 || b.Machines[0].NodeName != "adhar-cp-0" || b.Machines[0].PrivateIP != "10.0.0.2" {
		t.Errorf("bootstrap: %+v", b)
	}
	if b.PodCIDR == "" || b.Prepare == nil {
		t.Error("the bootstrap needs the pod CIDR and the kubelet preparation")
	}
	if err := b.AddBackend(ctx, b.Machines[1]); err != nil {
		t.Fatal(err)
	}
	if m := lb.members["us-central1-a/adhar-api-cp"]; len(m) != 1 || lastSegment(m[0]) != "adhar-cp-1" {
		t.Errorf("AddBackend did not add the machine to the control-plane group: %v", m)
	}
	legacy := p.haBootstrap(nil, spec, "us-central1-a", "203.0.113.10", gcpNaming{cluster: "adhar", legacy: true},
		[]NodeInfo{{InstanceName: "adhar-master-0"}})
	if legacy.Machines[0].NodeName != "" {
		t.Error("a legacy machine registers under its own hostname, as it always has")
	}
}

// Upgrades reach every control plane of a highly available cluster.
func TestUpgradeTargets(t *testing.T) {
	first, others, err := upgradeTargets([]NodeInfo{{InstanceName: "adhar-cp-0", PublicIP: "198.51.100.1"}})
	if err != nil || first != "198.51.100.1" || len(others) != 0 {
		t.Errorf("single: %q %v %v", first, others, err)
	}
	first, others, err = upgradeTargets([]NodeInfo{
		{InstanceName: "adhar-cp-2", PublicIP: "198.51.100.3"},
		{InstanceName: "adhar-cp-0", PublicIP: "198.51.100.1"},
		{InstanceName: "adhar-cp-1", PublicIP: "198.51.100.2"},
	})
	if err != nil || first != "198.51.100.1" || strings.Join(others, ",") != "198.51.100.2,198.51.100.3" {
		t.Errorf("three: %q %v %v", first, others, err)
	}
	if _, _, err := upgradeTargets([]NodeInfo{{InstanceName: "adhar-cp-0", PublicIP: "198.51.100.1"}, {InstanceName: "adhar-cp-1"}, {InstanceName: "adhar-cp-2", PublicIP: "198.51.100.3"}}); err == nil {
		t.Error("an upgrade that would leave a control plane behind was accepted")
	}
	if _, _, err := upgradeTargets(nil); err == nil {
		t.Error("no control plane at all was accepted")
	}
	body := gcpFunc(t, "UpgradeCluster")
	if !strings.Contains(body, "upgradeTargets(infrastructure.MasterNodes)") ||
		!strings.Contains(body, "provider.KubeadmUpgradeCluster(ctx, signer, gcpSSHUser, masterIP, workerIPs, version, otherControlPlaneIPs...)") {
		t.Error("UpgradeCluster must pass the other control planes to KubeadmUpgradeCluster")
	}
}

// The firewall already carries everything a highly available control plane
// needs: 6443 from the internet and from Google's health checkers, and etcd and
// kubelet ports between control planes on the private network.
func TestFirewallCarriesTheHAControlPlane(t *testing.T) {
	p := haTestProvider(newFakeLB())
	rules := p.firewallRuleSpecs("adhar", "adhar-vpc")
	admits := func(port int, source string) bool {
		src := net.ParseIP(source)
		for _, r := range rules {
			inRange := false
			for _, cidr := range r.GetSourceRanges() {
				if _, n, err := net.ParseCIDR(cidr); err == nil && n.Contains(src) {
					inRange = true
				}
			}
			if !inRange {
				continue
			}
			for _, a := range r.GetAllowed() {
				if a.GetIPProtocol() != "tcp" {
					continue
				}
				for _, pr := range a.GetPorts() {
					lo, hi := pr, pr
					if i := strings.Index(pr, "-"); i > 0 {
						lo, hi = pr[:i], pr[i+1:]
					}
					var l, h int
					fmt.Sscan(lo, &l)
					fmt.Sscan(hi, &h)
					if port >= l && port <= h {
						return true
					}
				}
			}
		}
		return false
	}
	for _, tc := range []struct {
		port   int
		source string
		why    string
	}{
		{6443, "198.51.100.77", "a worker's public address through the load balancer"},
		{6443, "130.211.0.5", "the health checker"},
		{6443, "35.191.10.1", "the health checker"},
		{2379, "10.0.0.3", "etcd client between control planes"},
		{2380, "10.0.0.3", "etcd peers"},
		{10250, "10.0.0.3", "the kubelet"},
	} {
		if !admits(tc.port, tc.source) {
			t.Errorf("%d from %s (%s) is not admitted", tc.port, tc.source, tc.why)
		}
	}
	if admits(2380, "198.51.100.77") {
		t.Error("etcd is open to the internet")
	}
}

func TestPreflightAsksForTheLoadBalancerPermissions(t *testing.T) {
	has := func(ps []gcpPermission, name string) bool {
		for _, p := range ps {
			if p.name == name {
				return true
			}
		}
		return false
	}
	if !has(requiredPermissionsFor(false, true), "compute.forwardingRules.create") || !has(requiredPermissionsFor(false, true), "compute.instanceGroups.create") {
		t.Error("a highly available create does not ask for its load balancer permissions")
	}
	if has(requiredPermissionsFor(false, false), "compute.forwardingRules.create") || has(requiredPermissionsFor(true, true), "compute.forwardingRules.create") {
		t.Error("a single-control-plane or managed create asks for load balancer permissions it does not use")
	}
	if !strings.Contains(gcpPreflightSource(t), "requiredPermissionsFor(managed, spec != nil && provider.IsHAControlPlane(spec))") {
		t.Error("the permission check does not depend on the spec's control-plane count")
	}
}

func gcpPreflightSource(t *testing.T) string {
	t.Helper()
	b, err := osReadFile("preflight.go")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// GetCluster reports the API load balancer as a highly available cluster's
// endpoint.
func TestGetClusterEndpointIsTheAPILoadBalancer(t *testing.T) {
	p := haTestProvider(nil)
	p.clusters["gcp/proj/adhar"] = &ClusterInfrastructure{MasterNodes: []NodeInfo{{InstanceName: "adhar-cp-0", PublicIP: "198.51.100.1"}}}
	p.resourceTrackers["gcp/proj/adhar"] = &ResourceTracker{ClusterName: "adhar", APIAddress: "203.0.113.10"}
	c, err := p.GetCluster(context.Background(), "gcp/proj/adhar")
	if err != nil {
		t.Fatal(err)
	}
	if c.Endpoint != "https://203.0.113.10:6443" {
		t.Errorf("endpoint %s", c.Endpoint)
	}
	p.resourceTrackers["gcp/proj/adhar"].APIAddress = ""
	if c, _ := p.GetCluster(context.Background(), "gcp/proj/adhar"); c.Endpoint != "https://198.51.100.1:6443" {
		t.Errorf("a single control plane's endpoint is its own address: %s", c.Endpoint)
	}
}

var osReadFile = os.ReadFile

func withName(name string, s *types.ClusterSpec) *types.ClusterSpec {
	s.Name = name
	return s
}

// A legacy control plane at any index a highly available cluster may have is
// found before a create names anything: a re-run must not build <cluster>-cp-0
// beside <cluster>-master-5.
func TestLegacyNamesAreDetectedAtEveryControlPlaneIndex(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/instances/adhar-master-5") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"adhar-master-5"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"not found"}}`))
	}))
	defer srv.Close()
	client, err := compute.NewInstancesRESTClient(context.Background(), option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	p := haTestProvider(nil)
	p.instanceClient = client
	legacy, err := p.clusterUsesLegacyNames(context.Background(), "adhar", "us-central1-a")
	if err != nil || !legacy {
		t.Errorf("adhar-master-5 was not found: legacy=%v err=%v", legacy, err)
	}
}
