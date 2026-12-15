package digitalocean

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/digitalocean/godo"
	"golang.org/x/crypto/ssh"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

func ok200() *godo.Response { return &godo.Response{Response: &http.Response{StatusCode: 200}} }

// fakeLBs is DigitalOcean's load balancer service: the load balancers that
// exist, and every change made to them.
type fakeLBs struct {
	godo.LoadBalancersService
	lbs      []godo.LoadBalancer
	created  []*godo.LoadBalancerRequest
	added    []string // "<lb>:<droplet>"
	removed  []string
	deleted  []string
	listErr  error
	listHook func()
	// getSeq, when set, is what successive Gets return: a load balancer
	// stepping through its provisioning states.
	getSeq []godo.LoadBalancer
}

func (f *fakeLBs) List(context.Context, *godo.ListOptions) ([]godo.LoadBalancer, *godo.Response, error) {
	if f.listHook != nil {
		f.listHook()
	}
	if f.listErr != nil {
		return nil, nil, f.listErr
	}
	return append([]godo.LoadBalancer(nil), f.lbs...), ok200(), nil
}

func (f *fakeLBs) Get(_ context.Context, id string) (*godo.LoadBalancer, *godo.Response, error) {
	if len(f.getSeq) > 0 {
		lb := f.getSeq[0]
		f.getSeq = f.getSeq[1:]
		return &lb, ok200(), nil
	}
	for i := range f.lbs {
		if f.lbs[i].ID == id {
			lb := f.lbs[i]
			lb.DropletIDs = append([]int(nil), lb.DropletIDs...)
			return &lb, ok200(), nil
		}
	}
	return nil, notFound(), errors.New("404 not found")
}

func (f *fakeLBs) Create(_ context.Context, r *godo.LoadBalancerRequest) (*godo.LoadBalancer, *godo.Response, error) {
	f.created = append(f.created, r)
	id := fmt.Sprintf("lb-%d", len(f.lbs)+1)
	// Provisioning: no address yet; the next Get finds it active.
	f.lbs = append(f.lbs, godo.LoadBalancer{ID: id, Name: r.Name, Status: "active", IP: "203.0.113.10", Tags: r.Tags, VPCUUID: r.VPCUUID})
	return &godo.LoadBalancer{ID: id, Name: r.Name, Status: "new"}, ok200(), nil
}

func (f *fakeLBs) AddDroplets(_ context.Context, id string, ids ...int) (*godo.Response, error) {
	for i := range f.lbs {
		if f.lbs[i].ID == id {
			for _, d := range ids {
				f.added = append(f.added, fmt.Sprintf("%s:%d", id, d))
				f.lbs[i].DropletIDs = append(f.lbs[i].DropletIDs, d)
			}
		}
	}
	return ok200(), nil
}

func (f *fakeLBs) RemoveDroplets(_ context.Context, id string, ids ...int) (*godo.Response, error) {
	for _, d := range ids {
		f.removed = append(f.removed, fmt.Sprintf("%s:%d", id, d))
	}
	return ok200(), nil
}

func (f *fakeLBs) Delete(_ context.Context, id string) (*godo.Response, error) {
	f.deleted = append(f.deleted, id)
	for i := range f.lbs {
		if f.lbs[i].ID == id {
			f.lbs = append(f.lbs[:i], f.lbs[i+1:]...)
			break
		}
	}
	return ok200(), nil
}

// haDroplets is the droplet service for the HA tests: droplets by tag,
// creation (active at once), deletion.
type haDroplets struct {
	godo.DropletsService
	droplets []godo.Droplet
	created  []string
	deleted  []int
	log      *[]string
}

func (f *haDroplets) ListByTag(context.Context, string, *godo.ListOptions) ([]godo.Droplet, *godo.Response, error) {
	return append([]godo.Droplet(nil), f.droplets...), ok200(), nil
}

func (f *haDroplets) Create(_ context.Context, r *godo.DropletCreateRequest) (*godo.Droplet, *godo.Response, error) {
	f.created = append(f.created, r.Name)
	d := haDroplet(100+len(f.droplets), r.Name, len(f.droplets), r.Tags...)
	f.droplets = append(f.droplets, d)
	return &d, ok200(), nil
}

func (f *haDroplets) Get(_ context.Context, id int) (*godo.Droplet, *godo.Response, error) {
	for i := range f.droplets {
		if f.droplets[i].ID == id {
			d := f.droplets[i]
			return &d, ok200(), nil
		}
	}
	return nil, notFound(), errors.New("404")
}

func (f *haDroplets) Delete(_ context.Context, id int) (*godo.Response, error) {
	f.deleted = append(f.deleted, id)
	if f.log != nil {
		*f.log = append(*f.log, fmt.Sprintf("delete droplet %d", id))
	}
	return ok200(), nil
}

// droplet is an active droplet with public 198.51.100.<n> and private 10.10.0.<n>.
func haDroplet(id int, name string, n int, tags ...string) godo.Droplet {
	return godo.Droplet{ID: id, Name: name, Status: "active", Tags: tags, Networks: &godo.Networks{V4: []godo.NetworkV4{
		{IPAddress: fmt.Sprintf("198.51.100.%d", n), Type: "public"},
		{IPAddress: fmt.Sprintf("10.10.0.%d", n), Type: "private"},
	}}}
}

func master(id int, name string, n int) godo.Droplet {
	return haDroplet(id, name, n, "adhar-cluster-c", computeMasterTag)
}

func worker(id int, name string, n int) godo.Droplet {
	return haDroplet(id, name, n, "adhar-cluster-c", computeWorkerTag)
}

func TestAPILoadBalancerRequestIsATCPPassthroughOn6443(t *testing.T) {
	r := apiLoadBalancerRequest("c", "blr1", "vpc-1")
	if r.Name != "adhar-c-api" || r.Region != "blr1" || r.VPCUUID != "vpc-1" {
		t.Errorf("request = %+v", r)
	}
	if len(r.ForwardingRules) != 1 || r.ForwardingRules[0] != (godo.ForwardingRule{EntryProtocol: "tcp", EntryPort: 6443, TargetProtocol: "tcp", TargetPort: 6443}) {
		t.Errorf("forwarding rules = %+v, want plain TCP 6443 → 6443 (the API server terminates TLS)", r.ForwardingRules)
	}
	if r.HealthCheck == nil || r.HealthCheck.Protocol != "tcp" || r.HealthCheck.Port != 6443 {
		t.Errorf("health check = %+v", r.HealthCheck)
	}
	if strings.Join(r.Tags, ",") != "adhar-cluster-c" {
		t.Errorf("tags = %v: teardown finds the load balancer by the cluster tag", r.Tags)
	}
	// Control planes are added one by one as they may serve, never by tag.
	if r.Tag != "" || len(r.DropletIDs) != 0 {
		t.Errorf("the load balancer must start empty: tag %q droplets %v", r.Tag, r.DropletIDs)
	}
}

func TestPlanHAControlPlanes(t *testing.T) {
	naming := computeNaming{cluster: "c"}
	names := func(ds []godo.Droplet) string {
		var out []string
		for _, d := range ds {
			out = append(out, d.Name)
		}
		return strings.Join(out, ",")
	}
	for _, tc := range []struct {
		name     string
		existing []godo.Droplet
		desired  int
		haveLB   bool
		create   string
		retire   string
		err      string
	}{
		{name: "fresh", desired: 3, create: "c-cp-0,c-cp-1,c-cp-2"},
		{name: "fresh five", desired: 5, create: "c-cp-0,c-cp-1,c-cp-2,c-cp-3,c-cp-4"},
		{name: "workers are not control planes", existing: []godo.Droplet{worker(5, "c-workers-0", 5)}, desired: 3, create: "c-cp-0,c-cp-1,c-cp-2"},
		{name: "single control plane on its own address", existing: []godo.Droplet{master(1, "c-cp-0", 1)}, desired: 3, err: "cannot become highly available in place"},
		{name: "an interrupted HA create", existing: []godo.Droplet{master(1, "c-cp-0", 1)}, desired: 3, haveLB: true, create: "c-cp-1,c-cp-2"},
		{name: "grow", existing: []godo.Droplet{master(1, "c-cp-0", 1), master(2, "c-cp-1", 2), master(3, "c-cp-2", 3)}, desired: 5, haveLB: true, create: "c-cp-3,c-cp-4"},
		{name: "shrink within tolerance", existing: []godo.Droplet{master(1, "c-cp-0", 1), master(2, "c-cp-1", 2), master(3, "c-cp-2", 3), master(4, "c-cp-3", 4), master(5, "c-cp-4", 5)}, desired: 3, haveLB: true, retire: "c-cp-4,c-cp-3"},
		{name: "shrink that breaks quorum", existing: []godo.Droplet{master(1, "c-cp-0", 1), master(2, "c-cp-1", 2), master(3, "c-cp-2", 3)}, desired: 1, haveLB: true, err: "quorum"},
		{name: "even", desired: 2, err: "even"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := planHAControlPlanes("c", naming, tc.existing, tc.desired, tc.haveLB)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(plan.Create, ","); got != tc.create {
				t.Errorf("create %s, want %s", got, tc.create)
			}
			if got := names(plan.Retire); got != tc.retire {
				t.Errorf("retire %s, want %s", got, tc.retire)
			}
		})
	}
}

func haProvider(lbs *fakeLBs, ds *haDroplets) *Provider {
	return &Provider{config: &Config{Region: "blr1", Image: "ubuntu-22-04-x64"}, clusters: map[string]*types.Cluster{},
		client: &godo.Client{LoadBalancers: lbs, Droplets: ds}}
}

func shortLBWait(t *testing.T) {
	old := apiLBPollInterval
	apiLBPollInterval = time.Millisecond
	t.Cleanup(func() { apiLBPollInterval = old })
}

func TestHAControlPlaneCreatesTheLoadBalancerAndAddsEachMemberWhenAsked(t *testing.T) {
	shortLBWait(t)
	lbs, ds := &fakeLBs{}, &haDroplets{}
	p := haProvider(lbs, ds)
	var got provider.HAControlPlaneBootstrap
	old := bootstrapHAControlPlane
	bootstrapHAControlPlane = func(ctx context.Context, _ ssh.Signer, user string, b provider.HAControlPlaneBootstrap) (string, error) {
		got = b
		if len(lbs.added) != 0 {
			t.Error("a control plane was behind the load balancer before the bootstrap asked")
		}
		for _, m := range b.Machines {
			if err := b.AddBackend(ctx, m); err != nil {
				return "", err
			}
		}
		// A re-run adds every member again: nothing changes.
		for _, m := range b.Machines {
			if err := b.AddBackend(ctx, m); err != nil {
				return "", err
			}
		}
		return "kubeadm join 203.0.113.10:6443 --token t", nil
	}
	t.Cleanup(func() { bootstrapHAControlPlane = old })

	h, err := p.provisionHAControlPlane(context.Background(), "c", computeNaming{cluster: "c"}, nil, 3, "vpc-1", 7, "s-4vcpu-8gb", "#!/bin/bash")
	if err != nil {
		t.Fatal(err)
	}
	if len(lbs.created) != 1 || h.endpoint() != "203.0.113.10" {
		t.Fatalf("load balancers created %d, endpoint %q", len(lbs.created), h.endpoint())
	}
	if strings.Join(ds.created, ",") != "c-cp-0,c-cp-1,c-cp-2" {
		t.Errorf("droplets created: %v", ds.created)
	}
	join, err := p.bootstrapHA(context.Background(), nil, h, provider.KubeadmPodCIDR, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(join, "203.0.113.10:6443") {
		t.Errorf("worker join = %s", join)
	}
	if got.Endpoint != "203.0.113.10" || len(got.Machines) != 3 {
		t.Fatalf("bootstrap = %+v", got)
	}
	for i, m := range got.Machines {
		if m.Name != fmt.Sprintf("c-cp-%d", i) || m.NodeName != m.Name || m.PrivateIP != fmt.Sprintf("10.10.0.%d", i) || m.PublicIP != fmt.Sprintf("198.51.100.%d", i) {
			t.Errorf("machine %d = %+v: etcd peers must be advertised on the VPC address", i, m)
		}
	}
	if strings.Join(lbs.added, ",") != "lb-1:100,lb-1:101,lb-1:102" {
		t.Errorf("backends added: %v (each once, by droplet id)", lbs.added)
	}

	// A second run adopts the load balancer and the droplets.
	h2, err := p.provisionHAControlPlane(context.Background(), "c", computeNaming{cluster: "c"}, ds.droplets, 3, "vpc-1", 7, "s", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(lbs.created) != 1 || len(ds.created) != 3 || h2.endpoint() != "203.0.113.10" {
		t.Errorf("a re-run created load balancers %d, droplets %v", len(lbs.created), ds.created)
	}
}

func TestHAControlPlaneRefusesASingleControlPlaneBeforeCreatingAnything(t *testing.T) {
	lbs, ds := &fakeLBs{}, &haDroplets{}
	p := haProvider(lbs, ds)
	_, err := p.provisionHAControlPlane(context.Background(), "c", computeNaming{cluster: "c"}, []godo.Droplet{master(1, "c-cp-0", 1)}, 3, "vpc", 7, "s", "")
	if err == nil || !strings.Contains(err.Error(), "in place") {
		t.Fatalf("err = %v", err)
	}
	if len(lbs.created) != 0 || len(ds.created) != 0 {
		t.Errorf("created load balancers %d, droplets %v before refusing", len(lbs.created), ds.created)
	}
	// A failed listing is not "no load balancer".
	lbs.listErr = errors.New("503")
	if _, err := p.provisionHAControlPlane(context.Background(), "c", computeNaming{cluster: "c"}, nil, 3, "vpc", 7, "s", ""); err == nil {
		t.Error("a failed load balancer listing was read as none")
	}
	if len(lbs.created) != 0 {
		t.Error("created a load balancer on a failed listing")
	}
}

func TestShrinkingRetiresEachControlPlaneBeforeItsDropletGoes(t *testing.T) {
	var log []string
	lbs := &fakeLBs{lbs: []godo.LoadBalancer{{ID: "lb-1", Name: "adhar-c-api", Status: "active", IP: "203.0.113.10", DropletIDs: []int{1, 2, 3, 4, 5}}}}
	ds := &haDroplets{log: &log, droplets: []godo.Droplet{master(1, "c-cp-0", 0), master(2, "c-cp-1", 1), master(3, "c-cp-2", 2), master(4, "c-cp-3", 3), master(5, "c-cp-4", 4)}}
	p := haProvider(lbs, ds)
	oldB, oldR := bootstrapHAControlPlane, retireControlPlane
	bootstrapHAControlPlane = func(context.Context, ssh.Signer, string, provider.HAControlPlaneBootstrap) (string, error) {
		return "join", nil
	}
	retireControlPlane = func(_ ssh.Signer, _, survivor, departing, node string) error {
		log = append(log, fmt.Sprintf("retire %s via %s (%s)", node, survivor, departing))
		return nil
	}
	t.Cleanup(func() { bootstrapHAControlPlane, retireControlPlane = oldB, oldR })

	h, err := p.provisionHAControlPlane(context.Background(), "c", computeNaming{cluster: "c"}, ds.droplets, 3, "vpc", 7, "s", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.bootstrapHA(context.Background(), nil, h, "", nil); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"retire c-cp-4 via 198.51.100.0 (198.51.100.4)", "delete droplet 5",
		"retire c-cp-3 via 198.51.100.0 (198.51.100.3)", "delete droplet 4",
	}
	if strings.Join(log, "|") != strings.Join(want, "|") {
		t.Errorf("order:\n%s\nwant\n%s", strings.Join(log, "\n"), strings.Join(want, "\n"))
	}
	if strings.Join(lbs.removed, ",") != "lb-1:5,lb-1:4" {
		t.Errorf("removed from the load balancer: %v", lbs.removed)
	}

	// Asked to retire more than etcd tolerates, nothing is touched.
	log = nil
	if err := p.retireHAControlPlanes(context.Background(), nil, "198.51.100.0", "lb-1", 3, ds.droplets[1:3]); err == nil || len(log) != 0 {
		t.Errorf("retired 2 of 3: err %v, log %v", err, log)
	}
}

func TestTeardownDeletesTheAPILoadBalancerByNameAndTagOnly(t *testing.T) {
	lbs := &fakeLBs{lbs: []godo.LoadBalancer{
		{ID: "api", Name: "adhar-c-api"},                                   // a rediscovered cluster: no droplets left
		{ID: "tagged", Name: "renamed", Tags: []string{"adhar-cluster-c"}}, // ours by its tag
		{ID: "other-api", Name: "adhar-c-x-api", Tags: []string{"adhar-cluster-c-x"}},
		{ID: "gateway", Name: "a1b2", DropletIDs: []int{9}}, // the CCM's, behind another cluster's droplet
		{ID: "ours-gateway", Name: "a3b4", DropletIDs: []int{1, 2}},
	}}
	p := haProvider(lbs, &haDroplets{})
	p.deleteComputeLoadBalancers(context.Background(), "c", map[int]bool{1: true, 2: true})
	sort.Strings(lbs.deleted)
	if strings.Join(lbs.deleted, ",") != "api,ours-gateway,tagged" {
		t.Errorf("deleted %v", lbs.deleted)
	}
	// With no droplet known at all, the API load balancer still goes.
	lbs2 := &fakeLBs{lbs: []godo.LoadBalancer{{ID: "api", Name: "adhar-c-api"}}}
	haProvider(lbs2, &haDroplets{}).deleteComputeLoadBalancers(context.Background(), "c", nil)
	if strings.Join(lbs2.deleted, ",") != "api" {
		t.Errorf("rediscovered cluster: deleted %v", lbs2.deleted)
	}
}

func TestUpgradeTargetsSeparateTheControlPlanes(t *testing.T) {
	ds := []godo.Droplet{worker(9, "c-workers-0", 9), master(3, "c-cp-2", 2), master(1, "c-cp-0", 0), master(2, "c-cp-1", 1)}
	first, others, workers := upgradeTargets(ds)
	if first != "198.51.100.0" || strings.Join(others, ",") != "198.51.100.1,198.51.100.2" || strings.Join(workers, ",") != "198.51.100.9" {
		t.Errorf("first %s others %v workers %v", first, others, workers)
	}
	first, others, workers = upgradeTargets([]godo.Droplet{master(1, "c-cp-0", 0), worker(9, "c-workers-0", 9)})
	if first != "198.51.100.0" || len(others) != 0 || len(workers) != 1 {
		t.Errorf("single control plane: first %s others %v workers %v", first, others, workers)
	}
}

func TestUpgradePassesTheOtherControlPlanes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, _, err := provider.EnsureClusterSSHKey("c"); err != nil {
		t.Fatal(err)
	}
	ds := &haDroplets{droplets: []godo.Droplet{master(1, "c-cp-0", 0), master(2, "c-cp-1", 1), master(3, "c-cp-2", 2), worker(9, "c-workers-0", 9)}}
	p := haProvider(&fakeLBs{}, ds)
	var gotFirst string
	var gotOthers, gotWorkers []string
	old := kubeadmUpgradeCluster
	kubeadmUpgradeCluster = func(_ context.Context, _ ssh.Signer, _, first string, workers []string, _ string, others ...string) error {
		gotFirst, gotWorkers, gotOthers = first, workers, others
		return nil
	}
	t.Cleanup(func() { kubeadmUpgradeCluster = old })
	if err := p.upgradeComputeCluster(context.Background(), "c", "v1.37.2"); err != nil {
		t.Fatal(err)
	}
	if gotFirst != "198.51.100.0" || strings.Join(gotOthers, ",") != "198.51.100.1,198.51.100.2" || strings.Join(gotWorkers, ",") != "198.51.100.9" {
		t.Errorf("upgrade first %s others %v workers %v", gotFirst, gotOthers, gotWorkers)
	}
}

func TestQuotaCountsEveryControlPlane(t *testing.T) {
	workers := []types.NodeGroupSpec{{Name: "workers", Replicas: 2}}
	for _, tc := range []struct {
		cp   types.ControlPlaneSpec
		want int
	}{
		{types.ControlPlaneSpec{Replicas: 1}, 3},
		{types.ControlPlaneSpec{Replicas: 3, HighAvailability: true}, 5},
		{types.ControlPlaneSpec{HighAvailability: true}, 5},
		{types.ControlPlaneSpec{}, 3},
	} {
		if got := specDroplets(&types.ClusterSpec{ControlPlane: tc.cp, NodeGroups: workers}, false); got != tc.want {
			t.Errorf("%+v: %d droplets, want %d", tc.cp, got, tc.want)
		}
	}
}

func TestAnHAClusterIsReachedThroughItsLoadBalancer(t *testing.T) {
	lbs := &fakeLBs{lbs: []godo.LoadBalancer{{ID: "lb-1", Name: "adhar-c-api", IP: "203.0.113.10"}}}
	p := haProvider(lbs, &haDroplets{})
	c := p.computeClusterFromDroplets("c", []godo.Droplet{master(1, "c-cp-0", 0), master(2, "c-cp-1", 1), master(3, "c-cp-2", 2)})
	if c.Endpoint != "https://203.0.113.10:6443" {
		t.Errorf("endpoint = %s", c.Endpoint)
	}
	// A single control plane: its own address, and no load balancer lookup.
	lbs.listHook = func() { t.Error("a single-control-plane cluster looked for an API load balancer") }
	c = p.computeClusterFromDroplets("c", []godo.Droplet{master(1, "c-cp-0", 0)})
	if c.Endpoint != "https://198.51.100.0:6443" {
		t.Errorf("endpoint = %s", c.Endpoint)
	}
}

func TestRemoveWorkerNodeNeverRemovesAControlPlane(t *testing.T) {
	ds := &haDroplets{droplets: []godo.Droplet{master(1, "c-cp-0", 0), master(2, "c-cp-1", 1), master(3, "c-cp-2", 2), worker(9, "c-workers-0", 9)}}
	p := haProvider(&fakeLBs{}, ds)
	if err := p.RemoveWorkerNode(context.Background(), "c", "c-cp-1"); err != nil {
		t.Fatal(err)
	}
	if len(ds.deleted) != 0 {
		t.Errorf("deleted %v for a control-plane node name", ds.deleted)
	}
}

func TestWhichCreatesTakeTheHAPath(t *testing.T) {
	three := []godo.Droplet{master(1, "c-cp-0", 0), master(2, "c-cp-1", 1), master(3, "c-cp-2", 2)}
	for _, tc := range []struct {
		name     string
		cp       types.ControlPlaneSpec
		existing []godo.Droplet
		want     bool
	}{
		{"single, fresh", types.ControlPlaneSpec{Replicas: 1}, nil, false},
		{"unset, fresh", types.ControlPlaneSpec{}, nil, false},
		{"single, with workers", types.ControlPlaneSpec{Replicas: 1}, []godo.Droplet{master(1, "c-cp-0", 0), worker(9, "c-workers-0", 9), worker(8, "c-workers-1", 8)}, false},
		{"three asked", types.ControlPlaneSpec{Replicas: 3, HighAvailability: true}, nil, true},
		{"HA flag alone", types.ControlPlaneSpec{HighAvailability: true}, nil, true},
		{"three existing, one asked", types.ControlPlaneSpec{Replicas: 1}, three, true},
	} {
		if got := wantsHAControlPlane(&types.ClusterSpec{ControlPlane: tc.cp}, tc.existing); got != tc.want {
			t.Errorf("%s: HA path %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestTheAPILoadBalancerIsUsedOnlyOnceActiveWithAnAddress(t *testing.T) {
	shortLBWait(t)
	lbs := &fakeLBs{getSeq: []godo.LoadBalancer{
		{ID: "lb-1", Status: "new"},
		{ID: "lb-1", Status: "new", IP: "203.0.113.9"}, // addressed, not yet forwarding
		{ID: "lb-1", Status: "active"},                 // active, address not yet reported
		{ID: "lb-1", Status: "active", IP: "203.0.113.10"},
	}}
	lb, err := haProvider(lbs, &haDroplets{}).ensureAPILoadBalancer(context.Background(), "c", "vpc-1")
	if err != nil {
		t.Fatal(err)
	}
	if lb.Status != "active" || lb.IP != "203.0.113.10" || len(lbs.getSeq) != 0 {
		t.Errorf("used the load balancer at %+v (%d states unread)", lb, len(lbs.getSeq))
	}
	// One that never becomes active is an error, not an endpoint.
	old := apiLBReadyTimeout
	apiLBReadyTimeout = 20 * time.Millisecond
	t.Cleanup(func() { apiLBReadyTimeout = old })
	stuck := &fakeLBs{lbs: []godo.LoadBalancer{{ID: "lb-1", Name: "adhar-c-api", Status: "errored"}}}
	if _, err := haProvider(stuck, &haDroplets{}).ensureAPILoadBalancer(context.Background(), "c", "vpc-1"); err == nil {
		t.Error("an errored load balancer was used")
	}
}
