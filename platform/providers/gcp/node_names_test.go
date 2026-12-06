package gcp

import (
	"errors"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/googleapi"
	"google.golang.org/protobuf/proto"

	provider "adhar-io/adhar/platform/providers"
)

// A NEW GCP cluster names its instances, and its nodes, simply. The live cluster
// of 2026-12-07 had adhar-master-0.asia-southeast1-a.c.adhar-cloud.internal and
// adhar-worker-workers-0.asia-southeast1-a.c.adhar-cloud.internal.
func TestANewGCPClusterGetsSimpleNames(t *testing.T) {
	n := gcpNamingFor("adhar", nil)
	if n.legacy {
		t.Fatal("a cluster with no control plane yet must take the simple scheme")
	}
	for got, want := range map[string]string{
		n.controlPlane(0):         "adhar-cp-0",
		n.worker("workers", 0):    "adhar-workers-0",
		n.worker("models", 0):     "adhar-models-0",
		n.worker("batch", 1):      "adhar-batch-1",
		n.group("workers").Prefix: "adhar-workers-",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	// The node takes the instance's name: kubelet and kubeadm both. The GCE
	// CCM's load balancer maps nodes to instances by that name.
	if got := n.identity("adhar-workers-0"); !reflect.DeepEqual(got, []provider.NodeIdentity{{Name: "adhar-workers-0"}}) {
		t.Errorf("identity = %+v", got)
	}
	if got := n.kubeadmName("adhar-cp-0"); !reflect.DeepEqual(got, []string{"adhar-cp-0"}) {
		t.Errorf("kubeadm node name = %v", got)
	}
	if g := n.group("workers"); g.First != 0 {
		t.Errorf("a simple group plans from index 0, as create names it: %+v", g)
	}
	// Still a cluster built under the simple scheme once it has its control plane.
	if gcpNamingFor("adhar", []NodeInfo{{InstanceName: "adhar-cp-0"}}).legacy {
		t.Error("adhar-cp-0 is the simple scheme")
	}
}

// An EXISTING cluster keeps the names and the kubelet/kubeadm arguments it was
// built with, for every machine added to it.
func TestALegacyGCPClusterKeepsItsScheme(t *testing.T) {
	n := gcpNamingFor("adhar", []NodeInfo{{InstanceName: "adhar-master-0"}})
	if !n.legacy {
		t.Fatal("a cluster whose control plane is adhar-master-0 is legacy")
	}
	if n.controlPlane(0) != "adhar-master-0" || n.worker("workers", 6) != "adhar-worker-workers-6" {
		t.Errorf("legacy names changed: %s %s", n.controlPlane(0), n.worker("workers", 6))
	}
	if n.identity("adhar-worker-workers-6") != nil || n.kubeadmName("adhar-worker-workers-6") != nil {
		t.Error("a legacy node must register under its hostname, exactly as its siblings did")
	}
	g := n.group("workers")
	if g.Prefix != "adhar-worker-workers-" || g.First != 1 {
		t.Errorf("legacy group naming = %+v", g)
	}
	// The scale-up the autoscaler runs on the live cluster: six legacy workers,
	// all joined under their FQDN, one more wanted → one more LEGACY name.
	var vms []NodeInfo
	var lines []string
	for i, ip := range []string{"10.20.0.3", "10.20.0.4", "10.20.0.5", "10.20.0.6", "10.20.0.8", "10.20.0.9"} {
		name := n.worker("workers", i)
		vms = append(vms, NodeInfo{InstanceName: name, PrivateIP: ip, CreatedAt: time.Now().Add(-48 * time.Hour)})
		lines = append(lines, name+".asia-southeast1-a.c.adhar-cloud.internal "+ip)
	}
	vms = append(vms, NodeInfo{InstanceName: "adhar-worker-models-0", PrivateIP: "10.20.0.7"})
	lines = append(lines, "adhar-master-0.asia-southeast1-a.c.adhar-cloud.internal 10.20.0.2",
		"adhar-worker-models-0.asia-southeast1-a.c.adhar-cloud.internal 10.20.0.7")
	joined := joinedFrom(lines)
	plan := provider.PlanJoinedGroup(g, gcpWorkerVMs(g, vms, time.Now()), joined, 7)
	if !reflect.DeepEqual(plan, provider.JoinedScalePlan{Add: []string{"adhar-worker-workers-6"}}) {
		t.Errorf("legacy scale-up plan = %+v", plan)
	}
	// And a scale-down drains the FQDN node, not the instance name.
	plan = provider.PlanJoinedGroup(g, gcpWorkerVMs(g, vms, time.Now()), joined, 5)
	if !reflect.DeepEqual(plan.Remove, []string{"adhar-worker-workers-5"}) {
		t.Fatalf("legacy scale-down plan = %+v", plan)
	}
	if got := retireNodeName(joined, "adhar-worker-workers-5", vms); got != "adhar-worker-workers-5.asia-southeast1-a.c.adhar-cloud.internal" {
		t.Errorf("legacy node drained as %q", got)
	}
}

// A group carrying both forms (built under one scheme, extended under the
// other) counts each machine once and never reuses an index.
func TestAMixedGCPGroupIsCountedOnce(t *testing.T) {
	nodes := []NodeInfo{
		{InstanceName: "adhar-worker-workers-0", PrivateIP: "10.20.0.3"},
		{InstanceName: "adhar-worker-workers-1", PrivateIP: "10.20.0.4"},
		{InstanceName: "adhar-workers-2", PrivateIP: "10.20.0.9"},
		{InstanceName: "adhar-models-0", PrivateIP: "10.20.0.7"},
		{InstanceName: "adhar-worker-models-1", PrivateIP: "10.20.0.11"},
	}
	joined := joinedFrom([]string{
		"adhar-worker-workers-0.z.c.p.internal 10.20.0.3",
		"adhar-worker-workers-1.z.c.p.internal 10.20.0.4",
		"adhar-workers-2 10.20.0.9",
		"adhar-models-0 10.20.0.7",
		"adhar-worker-models-1.z.c.p.internal 10.20.0.11",
	})
	for _, legacy := range []bool{false, true} {
		n := gcpNaming{cluster: "adhar", legacy: legacy}
		g := n.group("workers")
		vms := gcpWorkerVMs(g, nodes, time.Now())
		if len(vms) != 3 {
			t.Errorf("legacy=%t: the workers group has 3 machines under two forms, got %+v", legacy, vms)
		}
		plan := provider.PlanJoinedGroup(g, vms, joined, 4)
		if len(plan.Add) != 1 || plan.Add[0] != n.worker("workers", 3) {
			t.Errorf("legacy=%t: scale-up plan = %+v, want one new machine at index 3", legacy, plan)
		}
		if got := len(gcpWorkerVMs(n.group("models"), nodes, time.Now())); got != 2 {
			t.Errorf("legacy=%t: the models group has 2 machines, got %d", legacy, got)
		}
	}
	if got := retireNodeName(joined, "adhar-workers-2", nodes); got != "adhar-workers-2" {
		t.Errorf("a simple node is drained under its own name, got %q", got)
	}
	if got := retireNodeName(joined, "adhar-workers-9", nil); got != "" {
		t.Errorf("an instance that never joined has no node to drain, got %q", got)
	}
}

// Rediscovery (the in-cluster autoscaler, teardown) sees both schemes and never
// claims another cluster's machines: cluster `adhar` is not `adhar-dev`.
func TestGCPDiscoveryFindsBothSchemesAndOnlyItsOwn(t *testing.T) {
	inst := func(name string, tags ...string) *computepb.Instance {
		return &computepb.Instance{Name: proto.String(name), Tags: &computepb.Tags{Items: tags}}
	}
	own, dev := instanceTag("adhar"), instanceTag("adhar-dev")
	got := workerNodesFromInstances("adhar", "z", []*computepb.Instance{
		inst("adhar-cp-0", own),
		inst("adhar-master-0"),
		inst("adhar-workers-0", own),
		inst("adhar-models-0", own),
		inst("adhar-worker-workers-1"),
		inst("adhar-worker-batch-0", own),
		inst("adhar-dev-cp-0", dev),
		inst("adhar-dev-workers-0", dev),
		inst("adhar-dev-workers-1"), // untagged simple name: not claimable by name
	})
	var names []string
	for _, n := range got {
		names = append(names, n.InstanceName)
	}
	want := []string{"adhar-models-0", "adhar-worker-batch-0", "adhar-worker-workers-1", "adhar-workers-0"}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("workers = %v, want %v", names, want)
	}

	for _, c := range []struct {
		instance string
		tags     []string
		want     bool
	}{
		{"adhar-cp-0", nil, true},
		{"adhar-cp-0", []string{own}, true},
		{"adhar-workers-0", []string{own}, true},
		{"adhar-workers-0", nil, false}, // a simple worker is claimed by its tag only
		{"adhar-master-0", nil, true},
		{"adhar-worker-workers-0", nil, true},
		{"adhar-dev-cp-0", nil, false},
		{"adhar-dev-cp-0", []string{dev}, false},
		{"adhar-cp-0", []string{dev}, false},
	} {
		if got := instanceBelongsToCluster("adhar", c.instance, c.tags); got != c.want {
			t.Errorf("instanceBelongsToCluster(adhar, %s, %v) = %t, want %t", c.instance, c.tags, got, c.want)
		}
	}

	for _, c := range []struct {
		instance string
		tags     []string
		want     string
	}{
		{"adhar-workers-0", []string{own}, "adhar"},
		{"adhar-dev-cp-0", []string{dev}, "adhar-dev"},
		{"adhar-dev-cp-0", nil, "adhar-dev"},
		{"adhar-cp-0", nil, "adhar"},
		{"adhar-master-0", nil, "adhar"},
		{"adhar-worker-workers-3", nil, "adhar"},
		{"adhar-workers-0", nil, ""}, // ambiguous without a tag
		{"unrelated", nil, ""},
	} {
		if got := discoveredClusterName(c.instance, c.tags); got != c.want {
			t.Errorf("discoveredClusterName(%s, %v) = %q, want %q", c.instance, c.tags, got, c.want)
		}
	}
}

// The control plane is found under both names, from index 0. Discovery probed
// <cluster>-master-1..3 and stopped at the first miss while the provider names
// it from 0, so a cluster seen only from the cloud had no control plane.
func TestGCPControlPlaneIsFoundUnderBothNames(t *testing.T) {
	c := controlPlaneCandidates("adhar")
	if len(c) == 0 || c[0] != "adhar-cp-0" {
		t.Errorf("the simple name comes first: %v", c)
	}
	for _, want := range []string{"adhar-cp-0", "adhar-master-0", "adhar-master-1"} {
		found := false
		for _, n := range c {
			found = found || n == want
		}
		if !found {
			t.Errorf("%s is never looked for: %v", want, c)
		}
	}
	if !strings.Contains(gcpFunc(t, "getClusterInfrastructure"), "controlPlaneCandidates(clusterName)") {
		t.Error("getClusterInfrastructure must look for the control plane under both names")
	}
}

// Both models-pool forms get the pool's disk and are kept out of the general
// workers' disk inheritance.
func TestGCPModelsPoolIsRecognisedUnderBothNames(t *testing.T) {
	for _, name := range []string{"adhar-models-0", "adhar-worker-models-0"} {
		if _, _, ok := gcpModelPoolDisk(name, "n2-highmem-8"); !ok {
			t.Errorf("%s did not get the models-pool disk", name)
		}
		if got := workersDiskType([]NodeInfo{{InstanceName: name, DiskType: "pd-balanced"}}, ""); got != "" {
			t.Errorf("%s's disk leaked into the general workers' type: %q", name, got)
		}
	}
}

// The wiring: every path that names or joins a machine goes through the
// cluster's scheme, and a create decides that scheme from the cloud first.
func TestGCPPathsUseTheClustersScheme(t *testing.T) {
	create := gcpFunc(t, "CreateCluster")
	d, c := strings.Index(create, "p.clusterUsesLegacyNames(ctx, spec.Name"), strings.Index(create, "p.createClusterInfrastructure(ctx, spec.Name, spec, naming)")
	if d < 0 || c < 0 || d > c {
		t.Error("CreateCluster must read the existing scheme from the cloud BEFORE creating anything; a re-run on a legacy cluster would create a second control plane")
	}
	for _, want := range []string{
		"naming.identity(master.InstanceName)...",
		"naming.kubeadmName(master.InstanceName)...",
		"naming.identity(w.InstanceName)...",
		"naming.kubeadmName(w.InstanceName)...",
	} {
		if !strings.Contains(create, want) {
			t.Errorf("CreateCluster does not pass %s", want)
		}
	}
	if !strings.Contains(gcpFunc(t, "createMasterNodes"), "naming.controlPlane(i)") {
		t.Error("createMasterNodes must name the control plane by the cluster's scheme")
	}
	if !strings.Contains(gcpFunc(t, "createWorkerNodes"), "naming.worker(nodeGroup.Name, i)") {
		t.Error("createWorkerNodes must name workers by the cluster's scheme")
	}
	scale := gcpFunc(t, "scaleWorkers")
	for _, want := range []string{"gcpNamingFor(clusterName, infra.MasterNodes)", "prepareAndJoinGCPWorker(ctx, signer, nodeInfo, joinCmd, naming)", "retireNodeName(joined, name, infra.WorkerNodes)"} {
		if !strings.Contains(scale, want) {
			t.Errorf("scaleWorkers lacks %s", want)
		}
	}
	if strings.Contains(scale, "RetireWorker(signer, gcpSSHUser, masterIP, name)") {
		t.Error("scaleWorkers drains by instance name; a legacy node is named by its FQDN")
	}
	if !strings.Contains(gcpFunc(t, "GetNodeGroup"), "group.IsMember(w.InstanceName)") {
		t.Error("GetNodeGroup must count members under both forms")
	}
	if !strings.Contains(gcpFunc(t, "UpdateCluster"), "naming.kubeadmName(nodeName)...") {
		t.Error("UpdateCluster must join under the cluster's scheme")
	}
}

func joinedFrom(lines []string) provider.JoinedNodes {
	j := provider.JoinedNodes{Names: map[string]bool{}, Addresses: map[string]bool{}, NodeAt: map[string]string{}}
	for _, l := range lines {
		f := strings.Fields(l)
		j.Names[f[0]] = true
		for _, a := range f[1:] {
			j.Addresses[a] = true
			j.NodeAt[a] = f[0]
		}
	}
	return j
}

func TestGCPScaledWorkerJoinsUnderTheClustersScheme(t *testing.T) {
	b, err := os.ReadFile("scale_joined.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	for _, want := range []string{"naming.identity(n.InstanceName)...", "naming.kubeadmName(n.InstanceName)..."} {
		if !strings.Contains(src, want) {
			t.Errorf("prepareAndJoinGCPWorker does not pass %s", want)
		}
	}
}

// Deciding the scheme fails CLOSED: an unanswered lookup (expired credential,
// timeout) must stop a create, not read as "no legacy control plane" and build
// `<c>-cp-0` beside a running `<c>-master-0`.
func TestLegacyControlPlaneLookupFailsClosed(t *testing.T) {
	if found, err := controlPlaneLookup("adhar-master-0", nil); !found || err != nil {
		t.Errorf("an answered lookup is a legacy control plane: %v %v", found, err)
	}
	if found, err := controlPlaneLookup("adhar-master-0", &googleapi.Error{Code: http.StatusNotFound}); found || err != nil {
		t.Errorf("404 is 'not there': %v %v", found, err)
	}
	if found, err := controlPlaneLookup("adhar-master-0", &googleapi.Error{Code: http.StatusUnauthorized}); found || err == nil {
		t.Errorf("401 must be an error, not 'not there': %v %v", found, err)
	}
	if found, err := controlPlaneLookup("adhar-master-0", errors.New("context deadline exceeded")); found || err == nil {
		t.Errorf("a timeout must be an error: %v %v", found, err)
	}
	// …and the create path returns that error instead of reading on.
	src, err := os.ReadFile("node_names.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "found || ferr != nil {\n\t\t\treturn found, ferr") {
		t.Error("clusterUsesLegacyNames must stop at the first lookup it could not answer and return its error")
	}
}

// With no node list at all (control plane unreachable) a removal drains by the
// instance name, as before, rather than skipping the drain.
func TestRetireWithoutANodeListDrainsByInstanceName(t *testing.T) {
	if got := retireNodeName(provider.JoinedNodes{}, "adhar-workers-3", nil); got != "adhar-workers-3" {
		t.Errorf("got %q", got)
	}
}
