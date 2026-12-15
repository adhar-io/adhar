package azure

import (
	"reflect"
	"strings"
	"testing"

	provider "adhar-io/adhar/platform/providers"
)

func tags(kv ...string) map[string]*string {
	m := map[string]*string{"managedBy": strptr("adhar-platform")}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = strptr(kv[i+1])
	}
	return m
}

// A new cluster's VMs, and the nodes on them, carry the simple names. Node
// name == VM name is what cloud-provider-azure (vmType standard) needs: it maps
// a node to its VM by name for the LB backend pool and every disk attach.
func TestANewClusterGetsSimpleVMAndNodeNames(t *testing.T) {
	n := namingFor("adhar", nil)
	if n.legacy {
		t.Fatal("a cluster with no VMs is new and must get simple names")
	}
	for got, want := range map[string]string{
		n.controlPlane(0):      "adhar-cp-0",
		n.worker("workers", 0): "adhar-workers-0",
		n.worker("models", 0):  "adhar-models-0",
		n.worker("batch", 1):   "adhar-batch-1",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	vm := n.worker("workers", 0)
	if !reflect.DeepEqual(n.identity(vm), []provider.NodeIdentity{{Name: vm}}) {
		t.Errorf("the kubelet must register as the VM name: %v", n.identity(vm))
	}
	if !reflect.DeepEqual(n.nodeName(vm), []string{vm}) {
		t.Errorf("kubeadm must be given the VM name: %v", n.nodeName(vm))
	}
	// A pool VM is still recognised as one under the simple name.
	if !reflect.DeepEqual(provider.WorkerRegistration(n.worker("models", 0)), provider.ModelPoolRegistration()) {
		t.Error("adhar-models-0 must register with the models pool's label and taint")
	}
	if !provider.IsModelPoolMachine(n.worker("models", 0)) {
		t.Error("azureModelPoolDisk keys off IsModelPoolMachine; the simple name must match")
	}
}

// An existing cluster keeps its legacy names for every VM it adds, and its
// nodes keep registering under the machine's hostname — byte-identical to
// before, so a re-run of `adhar up` never builds `<c>-cp-0` beside
// `<c>-master-0` and a scale-up never starts a second naming scheme.
func TestAnExistingClusterKeepsTheNamesItWasBuiltWith(t *testing.T) {
	for _, vms := range [][]string{
		{"adhar-master-0", "adhar-worker-workers-0", "adhar-worker-workers-1"},
		{"adhar-worker-workers-0"}, // control plane gone, workers left
		{"adhar-dev-cp-0", "adhar-master-0"},
	} {
		n := namingFor("adhar", vms)
		if !n.legacy {
			t.Errorf("%v: an existing legacy cluster must stay legacy", vms)
			continue
		}
		if got := n.controlPlane(0); got != "adhar-master-0" {
			t.Errorf("legacy control plane = %q", got)
		}
		if got := n.worker("workers", 3); got != "adhar-worker-workers-3" {
			t.Errorf("legacy worker = %q", got)
		}
		if n.identity("adhar-worker-workers-3") != nil || n.nodeName("adhar-worker-workers-3") != nil {
			t.Error("a legacy cluster's nodes must register exactly as before: no override, no node name")
		}
	}
	for _, vms := range [][]string{
		{"adhar-cp-0", "adhar-workers-0"},
		// A simple cluster with a group whose name looks like the legacy form.
		{"adhar-cp-0", "adhar-worker-x-0"},
		// Another cluster's legacy VMs in a shared group are not this one's.
		{"adhar-dev-master-0", "adhar-dev-worker-workers-0"},
	} {
		if namingFor("adhar", vms).legacy {
			t.Errorf("%v: must be simple", vms)
		}
	}
}

// The scale plan counts the group under BOTH name forms and names new VMs in
// the cluster's own form.
func TestScalePlansCountBothNameForms(t *testing.T) {
	legacyVMs := []string{"adhar-master-0", "adhar-worker-workers-0", "adhar-worker-workers-1", "adhar-worker-workers-2", "adhar-worker-models-0"}
	n := namingFor("adhar", legacyVMs)
	add, remove := n.group("workers").Plan(legacyVMs, 4)
	if !reflect.DeepEqual(add, []string{"adhar-worker-workers-3"}) || remove != nil {
		t.Errorf("legacy scale-up: add=%v remove=%v", add, remove)
	}

	simpleVMs := []string{"adhar-cp-0", "adhar-workers-0", "adhar-workers-1", "adhar-models-0"}
	n = namingFor("adhar", simpleVMs)
	add, _ = n.group("workers").Plan(simpleVMs, 3)
	if !reflect.DeepEqual(add, []string{"adhar-workers-2"}) {
		t.Errorf("simple scale-up: add=%v", add)
	}
	if add, _ = n.group("models").Plan(simpleVMs, 1); add != nil {
		t.Errorf("the models pool is already at 1: add=%v", add)
	}

	// Mixed group: both forms are members, the highest index goes first, and a
	// new VM never reuses an index either form holds.
	mixed := []string{"adhar-master-0", "adhar-worker-workers-0", "adhar-worker-workers-1", "adhar-workers-2"}
	n = namingFor("adhar", mixed)
	if add, remove = n.group("workers").Plan(mixed, 3); add != nil || remove != nil {
		t.Errorf("three members under two forms are three workers: add=%v remove=%v", add, remove)
	}
	if add, _ = n.group("workers").Plan(mixed, 4); !reflect.DeepEqual(add, []string{"adhar-worker-workers-3"}) {
		t.Errorf("mixed scale-up: add=%v", add)
	}
	if _, remove = n.group("workers").Plan(mixed, 2); !reflect.DeepEqual(remove, []string{"adhar-workers-2"}) {
		t.Errorf("mixed scale-down: remove=%v", remove)
	}

	// The other way round: a simple-named cluster holding a legacy-named worker
	// counts it too, and never hands its index to a new VM.
	mixed = []string{"adhar-cp-0", "adhar-worker-workers-0", "adhar-workers-1"}
	n = namingFor("adhar", mixed)
	if n.legacy {
		t.Fatal("a cluster with a simple control plane is simple")
	}
	if add, remove = n.group("workers").Plan(mixed, 2); add != nil || remove != nil {
		t.Errorf("two members under two forms are two workers: add=%v remove=%v", add, remove)
	}
	if add, _ = n.group("workers").Plan(mixed, 3); !reflect.DeepEqual(add, []string{"adhar-workers-2"}) {
		t.Errorf("simple scale-up over a mixed group: add=%v", add)
	}
}

// A VM the control plane does not list is an orphan under either form; one it
// does list is never one — however the node's name is spelled.
func TestUnjoinedVMsUnderBothNameForms(t *testing.T) {
	joined := provider.JoinedNodes{Names: map[string]bool{
		"adhar-master-0": true, "adhar-worker-workers-0": true, "adhar-workers-2": true,
		"adhar-worker-workers-1.internal.cloudapp.net": true,
	}}
	vms := []string{"adhar-master-0", "adhar-worker-workers-0", "adhar-worker-workers-1", "adhar-workers-2", "adhar-workers-3", "adhar-worker-workers-4", "adhar-models-0"}
	got := unjoinedVMs(vms, namingFor("adhar", vms).group("workers"), joined)
	if want := []string{"adhar-worker-workers-4", "adhar-workers-3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("orphans = %v, want %v", got, want)
	}
}

// Attribution of a VM to its cluster, under both schemes and between a
// cluster and its sibling (`adhar` vs `adhar-dev`) in one resource group.
func TestVMAttributionUnderBothNameForms(t *testing.T) {
	cases := []struct {
		vm      string
		tags    map[string]*string
		cluster string
		want    bool
	}{
		{"adhar-cp-0", tags(azureClusterTag, "adhar"), "adhar", true},
		{"adhar-workers-0", tags(azureClusterTag, "adhar"), "adhar", true},
		{"adhar-dev-cp-0", tags(azureClusterTag, "adhar-dev"), "adhar", false},
		{"adhar-dev-cp-0", tags(azureClusterTag, "adhar-dev"), "adhar-dev", true},
		// The tag decides even when the name would say otherwise: cluster
		// `adhar`'s group `dev-cp`.
		{"adhar-dev-cp-0", tags(azureClusterTag, "adhar"), "adhar", true},
		{"adhar-dev-cp-0", tags(azureClusterTag, "adhar"), "adhar-dev", false},
		// Untagged simple control plane: exact name.
		{"adhar-cp-0", tags(), "adhar", true},
		{"adhar-dev-cp-0", tags(), "adhar", false},
		// Legacy, untagged: the role markers, as before.
		{"adhar-master-0", tags(), "adhar", true},
		{"adhar-worker-workers-3", tags(), "adhar", true},
		{"adhar-dev-master-0", tags(), "adhar", false},
		// Not Adhar's at all.
		{"adhar-cp-0", map[string]*string{azureClusterTag: strptr("adhar")}, "adhar", false},
	}
	for _, c := range cases {
		if got := vmBelongsToCluster(c.vm, c.tags, c.cluster); got != c.want {
			t.Errorf("vmBelongsToCluster(%s, %v, %s) = %v, want %v", c.vm, c.tags[azureClusterTag] != nil, c.cluster, got, c.want)
		}
	}
	for name, want := range map[string]string{
		"adhar-cp-0":             "adhar",
		"adhar-master-0":         "adhar",
		"adhar-worker-workers-1": "adhar",
		"adhar-dev-cp-2":         "adhar-dev",
		"adhar-workers-0":        "", // untagged simple worker: never guessed
	} {
		if got := vmCluster(name, nil); got != want {
			t.Errorf("vmCluster(%s) = %q, want %q", name, got, want)
		}
	}
	if got := vmCluster("adhar-workers-0", map[string]*string{azureClusterTag: strptr("adhar")}); got != "adhar" {
		t.Errorf("the tag names the cluster: %q", got)
	}
}

// Leftover NICs and public IPs are named after their VM; a cluster with no VMs
// left is still found (and deleted) through them under both schemes.
func TestLeftoverNodeResourcesNameTheirCluster(t *testing.T) {
	for name, want := range map[string]string{
		"adhar-master-0-pip":         "adhar",
		"adhar-worker-workers-1-nic": "adhar",
		"adhar-cp-0-pip":             "adhar",
		"adhar-cp-0-nic":             "adhar",
		"adhar-dev-cp-0-pip":         "adhar-dev",
		"adhar-workers-0-nic":        "",
		"something-else":             "",
	} {
		if got := nodeResourceCluster(name, nil); got != want {
			t.Errorf("nodeResourceCluster(%s) = %q, want %q", name, got, want)
		}
	}
	if got := nodeResourceCluster("adhar-workers-0-nic", map[string]*string{azureClusterTag: strptr("adhar")}); got != "adhar" {
		t.Errorf("a tagged simple worker NIC names its cluster: %q", got)
	}
}

// The by-prefix search the teardown and the scale path trust must not take a
// sibling cluster's resources in a shared resource group.
func TestPrefixSearchLeavesASiblingClustersResources(t *testing.T) {
	sibs := siblingClusters("adhar", []string{"adhar", "adhar-dev", "adhar-dev", "other", "", "adharx"})
	if !reflect.DeepEqual(sibs, []string{"adhar-dev"}) {
		t.Fatalf("siblings = %v", sibs)
	}
	for _, c := range []struct {
		name string
		tags map[string]*string
		want bool
	}{
		{"adhar-vnet", nil, true},
		{"adhar-cp-0-pip", nil, true},
		{"adhar-worker-workers-0-nic", nil, true},
		{"adhar-dev-vnet", nil, false},
		{"adhar-dev-master-0", nil, false},
		{"adhar-dev-cp-0-nic", nil, false},
		// Cluster `adhar`'s own group `dev`, tagged: the tag beats the sibling rule.
		{"adhar-dev-0", map[string]*string{azureClusterTag: strptr("adhar")}, true},
		{"adhar-workers-0", map[string]*string{azureClusterTag: strptr("adhar-dev")}, false},
		{"other-vnet", nil, false},
	} {
		if got := ownsByPrefix(c.name, c.tags, "adhar", sibs); got != c.want {
			t.Errorf("ownsByPrefix(%s) = %v, want %v", c.name, got, c.want)
		}
	}
}

// Roles of a discovered cluster's VMs, under both schemes.
func TestDiscoveredRolesUnderBothNameForms(t *testing.T) {
	n := vmNaming{cluster: "adhar"}
	for _, vm := range []string{"adhar-cp-0", "adhar-master-0"} {
		if !n.isControlPlane(vm) || n.isWorker(vm) {
			t.Errorf("%s is the control plane", vm)
		}
	}
	for _, vm := range []string{"adhar-workers-0", "adhar-models-1", "adhar-worker-workers-2"} {
		if n.isControlPlane(vm) || !n.isWorker(vm) {
			t.Errorf("%s is a worker", vm)
		}
	}
	for _, vm := range []string{"adhar-dev-cp-0", "adhar-vnet", "other-workers-0"} {
		if n.isControlPlane(vm) {
			t.Errorf("%s is not adhar's control plane", vm)
		}
	}
}

// The create path decides the scheme from what the resource group HOLDS before
// any VM is created, refuses to guess when it cannot list, names every VM
// through that decision, and registers every node under its VM name.
func TestCreateAndJoinPathsUseTheClustersNaming(t *testing.T) {
	src := azureFile(t, "provider.go")
	infra := funcBody(t, src, "createClusterInfrastructure")
	i, j := strings.Index(infra, "p.existingNaming(ctx, resourceGroupName, clusterName)"), strings.Index(infra, "p.createMasterNodes(")
	if i < 0 || j < 0 || i > j {
		t.Error("createClusterInfrastructure must decide the naming before it creates the control plane")
	}
	if !strings.Contains(funcBody(t, src, "createMasterNodes"), "naming.controlPlane(i)") {
		t.Error("control-plane VMs must be named through the cluster's naming")
	}
	if !strings.Contains(funcBody(t, src, "createWorkerNodes"), "naming.worker(nodeGroup.Name, i)") {
		t.Error("worker VMs must be named through the cluster's naming")
	}
	create := funcBody(t, src, "CreateCluster")
	for _, want := range []string{
		"naming.identity(master.VMName)...",
		"naming.nodeName(master.VMName)...",
		"naming.identity(w.VMName)...",
		"naming.nodeName(w.VMName)...",
	} {
		if !strings.Contains(create, want) {
			t.Errorf("CreateCluster lost %q: kubeadm and the kubelet must both use the VM name", want)
		}
	}
	join := funcBody(t, src, "prepareAndJoinWorker")
	for _, want := range []string{"naming.identity(nodeInfo.VMName)...", "naming.nodeName(nodeInfo.VMName)..."} {
		if !strings.Contains(join, want) {
			t.Errorf("prepareAndJoinWorker lost %q", want)
		}
	}
	vm := funcBody(t, src, "createVirtualMachine")
	for _, want := range []string{"ComputerName:  &vmName", "Tags: clusterTags(clusterName,", "p.createPublicIP(ctx, resourceGroupName, clusterName,", "p.createNetworkInterface(ctx, resourceGroupName, clusterName,"} {
		if !strings.Contains(vm, want) {
			t.Errorf("createVirtualMachine lost %q", want)
		}
	}
	scale := funcBody(t, src, "ScaleNodeGroup")
	if !strings.Contains(scale, "naming := namingFor(cluster.Name, tracker.VirtualMachines)") || !strings.Contains(scale, "add, remove := group.Plan(workerVMs(naming, tracker.VirtualMachines), replicas)") {
		t.Error("ScaleNodeGroup must plan under the cluster's own naming, counting both forms")
	}
	existing := funcBody(t, azureFile(t, "node_names.go"), "existingNaming")
	if !strings.Contains(existing, "return vmNaming{}, fmt.Errorf(") {
		t.Error("existingNaming must fail, not guess \"new\", when it cannot list the group's VMs")
	}
	kc := funcBody(t, src, "GetKubeconfig")
	if !strings.Contains(kc, "provider.ControlPlaneNodeName(clusterName, 0)") || !strings.Contains(kc, "legacyControlPlanePrefix(clusterName)") {
		t.Error("GetKubeconfig must find the control plane's address under both names")
	}
}

// Every tag a cluster's VM, NIC and public IP carries.
func TestClusterTagsNameTheCluster(t *testing.T) {
	got := clusterTags("adhar", map[string]*string{"role": strptr("worker")})
	for k, want := range map[string]string{"managedBy": "adhar-platform", azureClusterTag: "adhar", "role": "worker"} {
		if tagValue(got, k) != want {
			t.Errorf("tag %s = %q, want %q", k, tagValue(got, k), want)
		}
	}
	if strings.Contains(azureClusterTag, "/") {
		t.Error("Azure tag names cannot contain '/'")
	}
}

// The teardown's and the scale path's by-prefix search goes through
// ownsByPrefix for every kind it collects, with the group's sibling clusters.
func TestTheResourceGroupSearchAttributesThroughOwnsByPrefix(t *testing.T) {
	merge := funcBody(t, azureFile(t, "teardown.go"), "mergeDiscoveredResources")
	if !strings.Contains(merge, "siblings := p.siblingClustersIn(ctx, rg, clusterName)") {
		t.Error("mergeDiscoveredResources must learn the group's sibling clusters")
	}
	if strings.Contains(merge, "strings.HasPrefix(") {
		t.Error("a bare prefix test claims a sibling cluster's resources")
	}
	if n := strings.Count(merge, "ownsByPrefix("); n < 6 {
		t.Errorf("ownsByPrefix used %d times; want VMs, NICs, NSGs, VNets, subnets and public IPs", n)
	}
}
