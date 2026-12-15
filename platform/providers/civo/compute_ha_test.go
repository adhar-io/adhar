package civo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/civo/civogo"
	"golang.org/x/crypto/ssh"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// fakeHACivo is the slice of Civo's API a highly available compute create
// touches: instances, load balancers and the quota. It records, in order,
// every create, backend update and delete, so the tests can assert what the
// create did and — just as much — what it did NOT do before refusing.
type fakeHACivo struct {
	mu        sync.Mutex
	instances []civogo.Instance // what the cluster already has (listing)
	lbs       []civogo.LoadBalancer
	quota     civogo.Quota
	failLBs   bool // the load-balancer listing fails
	lbPending int  // GETs of a new load balancer before it reports a public IP
	lbFailed  bool // a new load balancer reports state "failed"

	events       []string
	lbCreate     *civogo.LoadBalancerConfig
	lbUpdates    [][]string
	deleted      []string
	nextInstance int
}

func (f *fakeHACivo) record(e string) { f.events = append(f.events, e) }

func (f *fakeHACivo) lbByID(id string) *civogo.LoadBalancer {
	for i := range f.lbs {
		if f.lbs[i].ID == id {
			return &f.lbs[i]
		}
	}
	return nil
}

func newHACivo(t *testing.T, f *fakeHACivo) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		path := r.URL.Path
		body, _ := io.ReadAll(r.Body)
		write := func(v interface{}) {
			b, _ := json.Marshal(v)
			_, _ = w.Write(b)
		}
		switch {
		case r.Method == http.MethodGet && path == "/v2/loadbalancers":
			if f.failLBs {
				http.Error(w, `{"code":"internal_error"}`, http.StatusInternalServerError)
				return
			}
			write(f.lbs)
		case r.Method == http.MethodPost && path == "/v2/loadbalancers":
			var cfg civogo.LoadBalancerConfig
			_ = json.Unmarshal(body, &cfg)
			f.lbCreate = &cfg
			f.record("lb-create")
			lb := civogo.LoadBalancer{ID: "lb-1", Name: cfg.Name, Algorithm: cfg.Algorithm, FirewallID: cfg.FirewallID, NetworkID: cfg.NetworkID, State: "pending"}
			for _, b := range cfg.Backends {
				lb.Backends = append(lb.Backends, civogo.LoadBalancerBackend{IP: b.IP, Protocol: b.Protocol, SourcePort: b.SourcePort, TargetPort: b.TargetPort})
			}
			f.lbs = append(f.lbs, lb)
			write(lb)
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/v2/loadbalancers/"):
			lb := f.lbByID(strings.TrimPrefix(path, "/v2/loadbalancers/"))
			if lb == nil {
				http.Error(w, `{"code":"database_loadbalancer_not_found"}`, http.StatusNotFound)
				return
			}
			switch {
			case f.lbFailed:
				lb.State = "failed"
			case f.lbPending > 0:
				f.lbPending--
			default:
				lb.State, lb.PublicIP = "available", "203.0.113.10"
			}
			write(lb)
		case r.Method == http.MethodPut && strings.HasPrefix(path, "/v2/loadbalancers/"):
			lb := f.lbByID(strings.TrimPrefix(path, "/v2/loadbalancers/"))
			var cfg civogo.LoadBalancerUpdateConfig
			_ = json.Unmarshal(body, &cfg)
			var ips []string
			lb.Backends = nil
			for _, b := range cfg.Backends {
				ips = append(ips, b.IP)
				lb.Backends = append(lb.Backends, civogo.LoadBalancerBackend{IP: b.IP})
			}
			f.lbUpdates = append(f.lbUpdates, ips)
			f.record("lb-backends:" + strings.Join(ips, ","))
			write(lb)
		case r.Method == http.MethodGet && path == "/v2/quota":
			write(f.quota)
		case r.Method == http.MethodGet && path == "/v2/instances":
			write(map[string]interface{}{"page": 1, "per_page": 100, "pages": 1, "items": f.instances})
		case r.Method == http.MethodPost && path == "/v2/instances":
			var cfg civogo.InstanceConfig
			_ = json.Unmarshal(body, &cfg)
			f.record("create:" + cfg.Hostname)
			f.nextInstance++
			inst := civogo.Instance{ID: "i-" + cfg.Hostname, Hostname: cfg.Hostname, Tags: cfg.Tags, Status: "ACTIVE",
				PublicIP: "198.51.100." + itoa(f.nextInstance), PrivateIP: "192.168.1." + itoa(f.nextInstance)}
			f.instances = append(f.instances, inst)
			write(inst)
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/v2/instances/"):
			id := strings.TrimPrefix(path, "/v2/instances/")
			for _, inst := range f.instances {
				if inst.ID == id {
					write(inst)
					return
				}
			}
			http.Error(w, `{"code":"database_instance_not_found"}`, http.StatusNotFound)
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/v2/instances/"):
			id := strings.TrimPrefix(path, "/v2/instances/")
			f.deleted = append(f.deleted, id)
			f.record("delete:" + id)
			_, _ = w.Write([]byte(`{"result":"success"}`))
		default:
			http.Error(w, "unexpected "+r.Method+" "+path, http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	return &Provider{client: client, config: &Config{Region: "mum1", ClusterMode: "compute"}}
}

func fastAPILBWait(t *testing.T) {
	t.Helper()
	interval, wait := civoAPILBPollInterval, civoAPILBWait
	civoAPILBPollInterval, civoAPILBWait = time.Millisecond, 2*time.Second
	t.Cleanup(func() { civoAPILBPollInterval, civoAPILBWait = interval, wait })
}

func haMaster(host, public, private string) civogo.Instance {
	return civogo.Instance{ID: "i-" + host, Hostname: host, PublicIP: public, PrivateIP: private, Status: "ACTIVE",
		Tags: []string{computeClusterTag("c"), computeMasterTag}}
}

func haWorker(host, public string) civogo.Instance {
	return civogo.Instance{ID: "i-" + host, Hostname: host, PublicIP: public, Status: "ACTIVE",
		Tags: []string{computeClusterTag("c"), computeWorkerTag}}
}

func haSpec(n int) *types.ClusterSpec {
	s := &types.ClusterSpec{ObjectMeta: types.ObjectMeta{Name: "c"}}
	s.ControlPlane.Replicas = n
	return s
}

// ---------------------------------------------------------------------------
// The API load balancer
// ---------------------------------------------------------------------------

// The API load balancer is created once, in the cluster's network and behind
// its firewall, forwarding TCP 6443 to the FIRST control plane's private
// address only — `kubeadm init` on it goes through the load balancer, and the
// others are added once they serve.
func TestTheAPILoadBalancerFrontsTheFirstControlPlaneOnly(t *testing.T) {
	fastAPILBWait(t)
	f := &fakeHACivo{lbPending: 2}
	p := newHACivo(t, f)

	lb, err := p.ensureComputeAPILB(context.Background(), "c", "net-1", "fw-1", "192.168.1.5")
	if err != nil {
		t.Fatal(err)
	}
	if lb.PublicIP != "203.0.113.10" {
		t.Fatalf("returned before the load balancer had a public IP: %+v", lb)
	}
	c := f.lbCreate
	if c == nil || c.Name != "adhar-c-api" || c.NetworkID != "net-1" || c.FirewallID != "fw-1" || c.Region != "mum1" {
		t.Fatalf("create = %+v", c)
	}
	want := []civogo.LoadBalancerBackendConfig{{IP: "192.168.1.5", Protocol: "TCP", SourcePort: 6443, TargetPort: 6443, HealthCheckPort: 6443}}
	if !reflect.DeepEqual(c.Backends, want) {
		t.Fatalf("backends = %+v, want %+v", c.Backends, want)
	}

	// A second call adopts it by name.
	if _, err := p.ensureComputeAPILB(context.Background(), "c", "net-1", "fw-1", "192.168.1.5"); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(strings.Join(f.events, " "), "lb-create"); n != 1 {
		t.Fatalf("created %d load balancers, want 1: %v", n, f.events)
	}
}

// A load-balancer listing that fails is an error, never "there is none": a
// guess would give the cluster a second load balancer of the same name.
func TestAFailedListingCreatesNoSecondAPILoadBalancer(t *testing.T) {
	fastAPILBWait(t)
	f := &fakeHACivo{failLBs: true}
	p := newHACivo(t, f)
	if _, err := p.ensureComputeAPILB(context.Background(), "c", "net-1", "fw-1", "192.168.1.5"); err == nil {
		t.Fatal("expected the listing failure to stop the create")
	}
	if f.lbCreate != nil {
		t.Fatal("created a load balancer on a failed listing")
	}
}

func TestAnAPILoadBalancerThatFailsOrNeverGetsAnAddressStopsTheCreate(t *testing.T) {
	fastAPILBWait(t)
	f := &fakeHACivo{lbFailed: true}
	if _, err := newHACivo(t, f).ensureComputeAPILB(context.Background(), "c", "n", "fw", "192.168.1.5"); err == nil || !strings.Contains(err.Error(), "failed") {
		t.Fatalf("err = %v, want a provisioning failure", err)
	}
	civoAPILBWait = 20 * time.Millisecond
	f = &fakeHACivo{lbPending: 1 << 30}
	if _, err := newHACivo(t, f).ensureComputeAPILB(context.Background(), "c", "n", "fw", "192.168.1.5"); err == nil || !strings.Contains(err.Error(), "no public IP") {
		t.Fatalf("err = %v, want a timeout", err)
	}
	f = &fakeHACivo{}
	if _, err := newHACivo(t, f).ensureComputeAPILB(context.Background(), "c", "n", "fw", ""); err == nil || f.lbCreate != nil {
		t.Fatalf("created a load balancer with no backend address (err %v)", err)
	}
}

// Backends are added and removed idempotently: a control plane already
// behind it costs no API call, and removal keeps the others.
func TestAPIBackendsAreAddedAndRemovedIdempotently(t *testing.T) {
	f := &fakeHACivo{lbs: []civogo.LoadBalancer{{ID: "lb-1", Name: "adhar-c-api", Algorithm: "round_robin", FirewallID: "fw-1",
		PublicIP: "203.0.113.10", Backends: []civogo.LoadBalancerBackend{{IP: "192.168.1.5"}}}}}
	p := newHACivo(t, f)

	if err := p.addComputeAPIBackend("c", "192.168.1.5"); err != nil {
		t.Fatal(err)
	}
	if len(f.lbUpdates) != 0 {
		t.Fatalf("re-added a backend already present: %v", f.lbUpdates)
	}
	if err := p.addComputeAPIBackend("c", "192.168.1.6"); err != nil {
		t.Fatal(err)
	}
	if err := p.removeComputeAPIBackend("c", "192.168.1.5"); err != nil {
		t.Fatal(err)
	}
	if err := p.removeComputeAPIBackend("c", "192.168.1.99"); err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"192.168.1.5", "192.168.1.6"}, {"192.168.1.6"}}
	if !reflect.DeepEqual(f.lbUpdates, want) {
		t.Fatalf("updates = %v, want %v", f.lbUpdates, want)
	}

	// Adding to a cluster with no load balancer is an error, not a create.
	if err := p.addComputeAPIBackend("other", "192.168.1.7"); err == nil {
		t.Fatal("added a backend to a load balancer that does not exist")
	}
}

func TestAPILoadBalancerQuota(t *testing.T) {
	cases := []struct {
		q    *civogo.Quota
		fail bool
	}{
		{nil, false},
		{&civogo.Quota{}, false}, // no limit reported
		{&civogo.Quota{LoadBalancerCountLimit: 2, LoadBalancerCountUsage: 1}, false},
		{&civogo.Quota{LoadBalancerCountLimit: 2, LoadBalancerCountUsage: 2}, true},
	}
	for _, c := range cases {
		if got := apiLBQuotaShortfall(c.q) != ""; got != c.fail {
			t.Errorf("apiLBQuotaShortfall(%+v) refuses = %v, want %v", c.q, got, c.fail)
		}
	}
}

// The preflight refuses a highly available compute cluster the account has no
// load balancer for — and only that: one control plane needs none, a re-run
// already has its own, and managed mode is refused elsewhere.
func TestThePreflightCountsTheAPILoadBalancer(t *testing.T) {
	full := civogo.Quota{LoadBalancerCountLimit: 1, LoadBalancerCountUsage: 1}
	status := func(p *Provider, spec *types.ClusterSpec) string {
		var out []string
		for _, c := range p.apiLoadBalancerChecks(spec, &full) {
			out = append(out, string(c.Status))
		}
		return strings.Join(out, ",")
	}
	p := newHACivo(t, &fakeHACivo{})
	if got := status(p, haSpec(3)); got != string(provider.CheckFail) {
		t.Errorf("HA on a full account: %q, want fail", got)
	}
	ha := &types.ClusterSpec{ObjectMeta: types.ObjectMeta{Name: "c"}}
	ha.ControlPlane.HighAvailability = true
	if got := status(p, ha); got != string(provider.CheckFail) {
		t.Errorf("highAvailability alone on a full account: %q, want fail", got)
	}
	if got := status(p, haSpec(1)); got != "" {
		t.Errorf("one control plane: %q, want no check", got)
	}
	if got := status(p, nil); got != "" {
		t.Errorf("nil spec: %q, want no check", got)
	}
	existing := newHACivo(t, &fakeHACivo{lbs: []civogo.LoadBalancer{{ID: "lb-1", Name: "adhar-c-api"}}})
	if got := status(existing, haSpec(3)); got != "" {
		t.Errorf("load balancer already exists: %q, want no check", got)
	}
	managed := newHACivo(t, &fakeHACivo{})
	managed.config.ClusterMode = "managed"
	if got := status(managed, haSpec(3)); got != "" {
		t.Errorf("managed mode: %q, want no check", got)
	}
	room := civogo.Quota{LoadBalancerCountLimit: 3, LoadBalancerCountUsage: 1}
	if cs := p.apiLoadBalancerChecks(haSpec(3), &room); len(cs) != 1 || cs[0].Status != provider.CheckPass {
		t.Errorf("room for it: %+v, want one pass", cs)
	}
}

// Every control plane counts against the quota, including the three that
// highAvailability alone asks for.
func TestTheQuotaCountsEveryControlPlane(t *testing.T) {
	ha := &types.ClusterSpec{ObjectMeta: types.ObjectMeta{Name: "c"}, NodeGroups: []types.NodeGroupSpec{{Name: "workers", Replicas: 2, InstanceType: "w"}}}
	ha.ControlPlane.HighAvailability = true
	got := plannedInstanceSizes(ha, "cp", "w", 2)
	if want := []string{"cp", "cp", "cp", "w", "w"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("plan = %v, want %v", got, want)
	}
	got = plannedInstanceSizes(haSpec(5), "cp", "w", 0)
	if n := strings.Count(strings.Join(got, " "), "cp"); n != 5 {
		t.Fatalf("plan = %v, want five control planes", got)
	}
}

// Teardown finds the API load balancer by its exact name — and not a
// neighbouring cluster's whose name merely starts the same way.
func TestTeardownFindsTheAPILoadBalancerByName(t *testing.T) {
	id := clusterIdentity{name: "c", tag: computeClusterTag("c")}
	if !loadBalancerBelongsToCluster(civogo.LoadBalancer{Name: "adhar-c-api"}, id) {
		t.Error("adhar-c-api not attributed to cluster c")
	}
	for _, other := range []string{"adhar-c-x-api", "adhar-cc-api", "adhar-c-api2"} {
		if loadBalancerBelongsToCluster(civogo.LoadBalancer{Name: other}, id) {
			t.Errorf("%s attributed to cluster c", other)
		}
	}
}

// ---------------------------------------------------------------------------
// Control-plane membership
// ---------------------------------------------------------------------------

func TestHAShrinkPlanKeepsQuorum(t *testing.T) {
	five := []civogo.Instance{haMaster("c-cp-0", "", ""), haMaster("c-cp-1", "", ""), haMaster("c-cp-2", "", ""), haMaster("c-cp-3", "", ""), haMaster("c-cp-4", "", "")}
	keep3 := map[string]bool{"c-cp-0": true, "c-cp-1": true, "c-cp-2": true}
	extra, err := haShrinkPlan(five, keep3)
	if err != nil {
		t.Fatal(err)
	}
	if len(extra) != 2 || extra[0].Hostname != "c-cp-4" || extra[1].Hostname != "c-cp-3" {
		t.Fatalf("extra = %v, want c-cp-4 then c-cp-3", extra)
	}
	if extra, err := haShrinkPlan(five[:3], keep3); err != nil || extra != nil {
		t.Fatalf("no change: %v %v", extra, err)
	}
	// 3 → 1 loses quorum (two of three at once).
	if _, err := haShrinkPlan(five[:3], map[string]bool{"c-cp-0": true}); err == nil {
		t.Fatal("3 → 1 accepted")
	}
}

// A single-control-plane create over a cluster that has several is refused:
// adopting only the first would leave the others voting in etcd.
func TestASingleControlPlaneCreateRefusesAClusterWithSeveral(t *testing.T) {
	three := []civogo.Instance{haMaster("c-cp-0", "", ""), haMaster("c-cp-1", "", ""), haMaster("c-cp-2", "", ""), haWorker("c-workers-0", "")}
	if err := singleControlPlaneShrinkRefusal("c", three); err == nil {
		t.Fatal("3 → 1 accepted")
	}
	if err := singleControlPlaneShrinkRefusal("c", three[:1]); err != nil {
		t.Fatalf("one control plane refused: %v", err)
	}
	if err := singleControlPlaneShrinkRefusal("c", nil); err != nil {
		t.Fatalf("new cluster refused: %v", err)
	}
}

func TestUpgradeTargetsEveryControlPlaneFirstMemberFirst(t *testing.T) {
	instances := []civogo.Instance{
		haWorker("c-workers-0", "10.0.0.9"),
		haMaster("c-cp-2", "10.0.0.3", ""),
		haMaster("c-cp-0", "10.0.0.1", ""),
		haMaster("c-cp-1", "10.0.0.2", ""),
	}
	first, others, workers, err := computeUpgradeTargets("c", instances)
	if err != nil {
		t.Fatal(err)
	}
	if first != "10.0.0.1" || !reflect.DeepEqual(others, []string{"10.0.0.2", "10.0.0.3"}) || !reflect.DeepEqual(workers, []string{"10.0.0.9"}) {
		t.Fatalf("first=%s others=%v workers=%v", first, others, workers)
	}
	// A control plane that cannot be reached stops the upgrade.
	instances[1].PublicIP = ""
	if _, _, _, err := computeUpgradeTargets("c", instances); err == nil {
		t.Fatal("upgraded around an unreachable control plane")
	}
	if _, _, _, err := computeUpgradeTargets("c", instances[:1]); err == nil {
		t.Fatal("no control plane accepted")
	}
}

// ---------------------------------------------------------------------------
// The create
// ---------------------------------------------------------------------------

func haInfra(existing []civogo.Instance) haComputeInfra {
	return haComputeInfra{name: "c", tag: computeClusterTag("c"), networkID: "net-1", firewallID: "fw-1",
		naming: computeNamingFor("c", existing), existing: existing}
}

func stubInitialisedEndpoint(t *testing.T, ep string, err error) *[]string {
	t.Helper()
	var asked []string
	orig := initialisedEndpoint
	initialisedEndpoint = func(_ ssh.Signer, _ string, ip string) (string, error) {
		asked = append(asked, ip)
		return ep, err
	}
	t.Cleanup(func() { initialisedEndpoint = orig })
	return &asked
}

// A fresh highly available create makes cp-0, then the load balancer in front
// of it, then the other control planes.
func TestAnHACreateMakesTheFirstControlPlaneThenTheLoadBalancerThenTheRest(t *testing.T) {
	fastAPILBWait(t)
	asked := stubInitialisedEndpoint(t, "", nil)
	f := &fakeHACivo{}
	p := newHACivo(t, f)

	ha, err := p.provisionHAControlPlane(context.Background(), haSpec(3), haInfra(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"create:c-cp-0", "lb-create", "create:c-cp-1", "create:c-cp-2"}
	if !reflect.DeepEqual(f.events, want) {
		t.Fatalf("events = %v, want %v", f.events, want)
	}
	if len(ha.cps) != 3 || ha.cps[0].Hostname != "c-cp-0" || ha.lb.PublicIP == "" || len(ha.extra) != 0 {
		t.Fatalf("ha = %+v", ha)
	}
	if f.lbCreate.Backends[0].IP != ha.cps[0].PrivateIP {
		t.Fatalf("load balancer fronts %s, want cp-0's private %s", f.lbCreate.Backends[0].IP, ha.cps[0].PrivateIP)
	}
	if len(*asked) != 0 {
		t.Fatalf("asked a machine for its endpoint on a fresh create: %v", *asked)
	}
}

// A cluster built with ONE control plane cannot become highly available in
// place: refused before anything is created.
func TestASingleControlPlaneClusterIsNotConvertedInPlace(t *testing.T) {
	fastAPILBWait(t)
	asked := stubInitialisedEndpoint(t, "198.51.100.1:6443", nil)
	existing := []civogo.Instance{haMaster("c-cp-0", "198.51.100.1", "192.168.1.1"), haWorker("c-workers-0", "198.51.100.2")}
	f := &fakeHACivo{instances: existing}
	_, err := newHACivo(t, f).provisionHAControlPlane(context.Background(), haSpec(3), haInfra(existing))
	if err == nil || !strings.Contains(err.Error(), "single control plane") {
		t.Fatalf("err = %v, want the in-place conversion refused", err)
	}
	if len(f.events) != 0 {
		t.Fatalf("created %v before refusing", f.events)
	}
	if !reflect.DeepEqual(*asked, []string{"198.51.100.1"}) {
		t.Fatalf("asked %v, want cp-0", *asked)
	}

	// Not being able to ask is not a yes.
	stubInitialisedEndpoint(t, "", errors.New("ssh: unreachable"))
	f = &fakeHACivo{instances: existing}
	if _, err := newHACivo(t, f).provisionHAControlPlane(context.Background(), haSpec(3), haInfra(existing)); err == nil || len(f.events) != 0 {
		t.Fatalf("err = %v, events = %v: proceeded without knowing", err, f.events)
	}
}

// A highly available create that stopped after cp-0 (no load balancer yet,
// nothing initialised) resumes: cp-0 is adopted, nothing else is asked.
func TestAnInterruptedHACreateResumes(t *testing.T) {
	fastAPILBWait(t)
	stubInitialisedEndpoint(t, "", nil)
	existing := []civogo.Instance{haMaster("c-cp-0", "198.51.100.1", "192.168.1.1")}
	f := &fakeHACivo{instances: existing}
	ha, err := newHACivo(t, f).provisionHAControlPlane(context.Background(), haSpec(3), haInfra(existing))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"lb-create", "create:c-cp-1", "create:c-cp-2"}
	if !reflect.DeepEqual(f.events, want) {
		t.Fatalf("events = %v, want %v", f.events, want)
	}
	if ha.cps[0].ID != "i-c-cp-0" {
		t.Fatalf("cp-0 not adopted: %+v", ha.cps[0])
	}
}

func TestAnHACreateRefusesAFullLoadBalancerQuotaBeforeCreatingAnything(t *testing.T) {
	fastAPILBWait(t)
	stubInitialisedEndpoint(t, "", nil)
	f := &fakeHACivo{quota: civogo.Quota{LoadBalancerCountLimit: 1, LoadBalancerCountUsage: 1}}
	if _, err := newHACivo(t, f).provisionHAControlPlane(context.Background(), haSpec(3), haInfra(nil)); err == nil {
		t.Fatal("expected the load-balancer quota to refuse")
	}
	if len(f.events) != 0 {
		t.Fatalf("created %v before refusing", f.events)
	}
}

// A shrink that would cost etcd its quorum is refused before anything is
// touched; one that keeps it names the members to retire.
func TestAnHACreateRefusesAQuorumBreakingShrink(t *testing.T) {
	fastAPILBWait(t)
	stubInitialisedEndpoint(t, "", nil)
	lb := civogo.LoadBalancer{ID: "lb-1", Name: "adhar-c-api", PublicIP: "203.0.113.10"}
	five := []civogo.Instance{
		haMaster("c-cp-0", "198.51.100.1", "192.168.1.1"), haMaster("c-cp-1", "198.51.100.2", "192.168.1.2"),
		haMaster("c-cp-2", "198.51.100.3", "192.168.1.3"), haMaster("c-cp-3", "198.51.100.4", "192.168.1.4"),
		haMaster("c-cp-4", "198.51.100.5", "192.168.1.5"),
	}
	f := &fakeHACivo{instances: five, lbs: []civogo.LoadBalancer{lb}}
	ha, err := newHACivo(t, f).provisionHAControlPlane(context.Background(), haSpec(3), haInfra(five))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.events) != 0 || len(ha.extra) != 2 || ha.extra[0].Hostname != "c-cp-4" {
		t.Fatalf("events=%v extra=%v", f.events, ha.extra)
	}

	f = &fakeHACivo{instances: five[:3], lbs: []civogo.LoadBalancer{lb}}
	if _, err := newHACivo(t, f).provisionHAControlPlane(context.Background(), haSpec(3), haInfra(five[:3])); err != nil {
		t.Fatalf("3 → 3 refused: %v", err)
	}
	seven := append(append([]civogo.Instance{}, five...), haMaster("c-cp-5", "x", "y"), haMaster("c-cp-6", "x", "y"))
	f = &fakeHACivo{instances: seven, lbs: []civogo.LoadBalancer{lb}}
	if _, err := newHACivo(t, f).provisionHAControlPlane(context.Background(), haSpec(3), haInfra(seven)); err == nil {
		t.Fatal("7 → 3 accepted: four of seven at once loses quorum")
	}
	if len(f.events) != 0 {
		t.Fatalf("created %v before refusing", f.events)
	}
}

// The bootstrap hands kubeadm the load balancer as the endpoint and every
// control plane with its private address and node name, puts each behind the
// load balancer as it joins, then retires the extra members one at a time —
// out of etcd, out of the load balancer, then deleted.
func TestTheHABootstrapUsesTheLoadBalancerAndRetiresExtrasInOrder(t *testing.T) {
	lb := civogo.LoadBalancer{ID: "lb-1", Name: "adhar-c-api", Algorithm: "round_robin", PublicIP: "203.0.113.10",
		Backends: []civogo.LoadBalancerBackend{{IP: "192.168.1.1"}, {IP: "192.168.1.4"}}}
	cps := []civogo.Instance{haMaster("c-cp-0", "198.51.100.1", "192.168.1.1"), haMaster("c-cp-1", "198.51.100.2", "192.168.1.2"), haMaster("c-cp-2", "198.51.100.3", "192.168.1.3")}
	extra := haMaster("c-cp-3", "198.51.100.4", "192.168.1.4")
	f := &fakeHACivo{lbs: []civogo.LoadBalancer{lb}}
	p := newHACivo(t, f)

	var got provider.HAControlPlaneBootstrap
	origB, origR := bootstrapHA, retireControlPlane
	t.Cleanup(func() { bootstrapHA, retireControlPlane = origB, origR })
	bootstrapHA = func(ctx context.Context, _ ssh.Signer, _ string, b provider.HAControlPlaneBootstrap) (string, error) {
		got = b
		for _, m := range b.Machines[1:] {
			if err := b.AddBackend(ctx, m); err != nil {
				return "", err
			}
		}
		return "kubeadm join 203.0.113.10:6443 --token t", nil
	}
	retireControlPlane = func(_ ssh.Signer, _ string, survivor, departing, node string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.record("retire:" + survivor + ">" + departing + ":" + node)
		return nil
	}

	all := append(append([]civogo.Instance{}, cps...), extra)
	ha := &haControlPlane{lb: &lb, extra: []civogo.Instance{extra}}
	for i := range cps {
		ha.cps = append(ha.cps, &cps[i])
	}
	join, err := p.bootstrapHAControlPlane(context.Background(), haSpec(3), haInfra(all), ha)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(join, "203.0.113.10:6443") {
		t.Fatalf("join = %q", join)
	}
	if got.Endpoint != "203.0.113.10" || len(got.Machines) != 3 {
		t.Fatalf("bootstrap = %+v", got)
	}
	for i, m := range got.Machines {
		if m.Name != cps[i].Hostname || m.NodeName != cps[i].Hostname || m.PrivateIP != cps[i].PrivateIP || m.PublicIP != cps[i].PublicIP {
			t.Fatalf("machine %d = %+v", i, m)
		}
	}
	want := []string{
		"lb-backends:192.168.1.1,192.168.1.4,192.168.1.2",
		"lb-backends:192.168.1.1,192.168.1.4,192.168.1.2,192.168.1.3",
		"retire:198.51.100.1>198.51.100.4:c-cp-3",
		"lb-backends:192.168.1.1,192.168.1.2,192.168.1.3",
		"delete:i-c-cp-3",
	}
	if !reflect.DeepEqual(f.events, want) {
		t.Fatalf("events =\n%v\nwant\n%v", strings.Join(f.events, "\n"), strings.Join(want, "\n"))
	}

	// A member etcd would not let go of stays: in the load balancer and running.
	f.events = nil
	retireControlPlane = func(ssh.Signer, string, string, string, string) error { return errors.New("etcd refused") }
	if _, err := p.bootstrapHAControlPlane(context.Background(), haSpec(3), haInfra(all), ha); err == nil {
		t.Fatal("retire failure swallowed")
	}
	for _, e := range f.events {
		if strings.HasPrefix(e, "delete:") {
			t.Fatalf("deleted a member etcd still holds: %v", f.events)
		}
	}
}

// ---------------------------------------------------------------------------
// Day 2
// ---------------------------------------------------------------------------

// The kubeconfig of a highly available cluster comes from any member that
// answers, first control plane first.
func TestTheKubeconfigFallsBackToTheNextControlPlane(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, _, err := provider.EnsureClusterSSHKey("c"); err != nil {
		t.Fatal(err)
	}
	f := &fakeHACivo{instances: []civogo.Instance{
		haMaster("c-cp-1", "10.0.0.2", ""), haMaster("c-cp-0", "10.0.0.1", ""), haWorker("c-workers-0", "10.0.0.9"),
	}}
	p := newHACivo(t, f)
	var asked []string
	orig := fetchAdminKubeconfig
	t.Cleanup(func() { fetchAdminKubeconfig = orig })
	fetchAdminKubeconfig = func(_ ssh.Signer, _ string, ip string) (string, error) {
		asked = append(asked, ip)
		if ip == "10.0.0.1" {
			return "", errors.New("down")
		}
		return "kubeconfig from " + ip, nil
	}
	kc, err := p.computeGetKubeconfig("c")
	if err != nil || kc != "kubeconfig from 10.0.0.2" {
		t.Fatalf("kc=%q err=%v", kc, err)
	}
	if !reflect.DeepEqual(asked, []string{"10.0.0.1", "10.0.0.2"}) {
		t.Fatalf("asked %v", asked)
	}
	fetchAdminKubeconfig = func(ssh.Signer, string, string) (string, error) { return "", errors.New("down") }
	if _, err := p.computeGetKubeconfig("c"); err == nil {
		t.Fatal("no member answered and no error")
	}
}

// Discovery reports a highly available cluster at its load balancer, and a
// single-control-plane cluster at its control plane, as before.
func TestDiscoveryReportsTheAPILoadBalancerAsTheEndpoint(t *testing.T) {
	single := civogo.Instance{ID: "i-s", Hostname: "s-cp-0", PublicIP: "10.0.1.1", Status: "ACTIVE", Tags: []string{computeClusterTag("s"), computeMasterTag}}
	f := &fakeHACivo{
		instances: []civogo.Instance{haMaster("c-cp-0", "10.0.0.1", ""), haMaster("c-cp-1", "10.0.0.2", ""), haMaster("c-cp-2", "10.0.0.3", ""), single},
		lbs: []civogo.LoadBalancer{
			{ID: "lb-1", Name: "adhar-c-api", PublicIP: "203.0.113.10"},
			{ID: "lb-2", Name: "adhar-s-api", PublicIP: "203.0.113.99"}, // not consulted: s has one control plane
		},
	}
	clusters, err := newHACivo(t, f).listComputeClusters()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range clusters {
		got[c.Name] = c.Endpoint
	}
	want := map[string]string{"c": "https://203.0.113.10:6443", "s": "https://10.0.1.1:6443"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("endpoints = %v, want %v", got, want)
	}
}

// A re-run of a highly available cluster adopts it: its load balancer exists,
// so no member is asked whether it was built with one control plane (it
// answers with the load balancer's endpoint, which is not a refusal).
func TestARerunOfAnHAClusterAdoptsIt(t *testing.T) {
	fastAPILBWait(t)
	asked := stubInitialisedEndpoint(t, "203.0.113.10:6443", nil)
	three := []civogo.Instance{haMaster("c-cp-0", "198.51.100.1", "192.168.1.1"), haMaster("c-cp-1", "198.51.100.2", "192.168.1.2"), haMaster("c-cp-2", "198.51.100.3", "192.168.1.3")}
	f := &fakeHACivo{instances: three, lbs: []civogo.LoadBalancer{{ID: "lb-1", Name: "adhar-c-api", PublicIP: "203.0.113.10"}}}
	ha, err := newHACivo(t, f).provisionHAControlPlane(context.Background(), haSpec(3), haInfra(three))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.events) != 0 || len(ha.cps) != 3 || len(*asked) != 0 {
		t.Fatalf("events=%v cps=%d asked=%v", f.events, len(ha.cps), *asked)
	}
}

// The quota preflight counts every control plane's cores, the three that
// highAvailability alone asks for included.
func TestThePreflightSizeCountsEveryControlPlane(t *testing.T) {
	p := newHACivo(t, &fakeHACivo{})
	one := p.fullSize(haSpec(1))
	ha := &types.ClusterSpec{ObjectMeta: types.ObjectMeta{Name: "c"}}
	ha.ControlPlane.HighAvailability = true
	three := p.fullSize(ha)
	if one.fixedCPU == 0 || three.fixedCPU != 3*one.fixedCPU || three.fixedRAM != 3*one.fixedRAM {
		t.Fatalf("one control plane = %d cores / %d MB, highly available = %d / %d", one.fixedCPU, one.fixedRAM, three.fixedCPU, three.fixedRAM)
	}
}
