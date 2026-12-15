package aws

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	provider "adhar-io/adhar/platform/providers"
)

// A new self-managed AWS cluster is named like every other compute-mode
// cluster: <c>-cp-0 and <c>-<group>-<n> from 0 (it was <c>-master-1 and
// workers from 1, with nodes named ip-10-0-1-80.<region>.compute.internal).
func TestAWSNewClusterGetsSimpleNames(t *testing.T) {
	n := awsSimpleNaming("adhar")
	for got, want := range map[string]string{
		n.controlPlaneName(0):          "adhar-cp-0",
		n.workerName("workers", 0):     "adhar-workers-0",
		n.workerName("workers", 2):     "adhar-workers-2",
		n.workerName("models", 0):      "adhar-models-0",
		n.workerName("batch", 0):       "adhar-batch-0",
		n.group("workers").Prefix + "": "adhar-workers-",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	if n.group("workers").First != 0 {
		t.Error("a simple-named group numbers from 0, as the create path does")
	}
}

// The AWS CCM resolves a node by spec.providerID first and by private DNS name
// only without one (cloud-provider-aws instances_v2.go getProviderID). A node
// named adhar-workers-0 with no providerID is "instance not found" and stays
// uninitialized, so a simple name and the providerID travel together.
func TestAWSSimpleNodeRegistersUnderItsNameWithAProviderID(t *testing.T) {
	node := NodeInfo{Name: "adhar-workers-0", InstanceId: "i-0abc", AvailabilityZone: "ap-southeast-1a",
		PrivateDNSName: "ip-10-0-1-80.ap-southeast-1.compute.internal"}
	id, nodeName, err := awsSimpleNaming("adhar").identity(node)
	if err != nil {
		t.Fatal(err)
	}
	if want := (provider.NodeIdentity{Name: "adhar-workers-0", ProviderID: "aws:///ap-southeast-1a/i-0abc"}); id != want {
		t.Errorf("identity = %+v, want %+v", id, want)
	}
	if nodeName != "adhar-workers-0" {
		t.Errorf("kubeadm must be given the same name as the kubelet; got %q", nodeName)
	}
	// Without the zone (or the id) there is no providerID: refuse, never join a
	// node the CCM can never initialise.
	for _, broken := range []NodeInfo{
		{Name: "adhar-workers-0", InstanceId: "i-0abc"},
		{Name: "adhar-workers-0", AvailabilityZone: "ap-southeast-1a"},
		{InstanceId: "i-0abc", AvailabilityZone: "ap-southeast-1a"},
	} {
		if _, _, err := awsSimpleNaming("adhar").identity(broken); err == nil {
			t.Errorf("%+v: a simple-named node without a providerID (or a name) must be refused", broken)
		}
	}
	// And the refusal comes before any SSH: prepareAndJoinAWSWorker asks for
	// the identity before it waits for node prep, so nothing is prepared or
	// joined. (Pinned at the source: calling it would dial SSH.)
	body, err := os.ReadFile("scale_joined.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(body)
	fn := src[strings.Index(src, "func prepareAndJoinAWSWorker("):]
	ident, prep := strings.Index(fn, "naming.identity(*node)"), strings.Index(fn, "provider.WaitForNodePrep(")
	if ident < 0 || prep < 0 || ident > prep || !strings.Contains(fn[ident:prep], "return err") {
		t.Error("prepareAndJoinAWSWorker must resolve (and refuse on) the node identity before any SSH")
	}
}

// A cluster built before simple names keeps registering nodes exactly as the
// old release did: private DNS name, no providerID, workers numbered from 1.
func TestAWSLegacyClusterKeepsItsNames(t *testing.T) {
	for _, masters := range [][]NodeInfo{
		{{Name: "adhar-master-1"}},
		{{Name: ""}},               // no Name tag at all: change nothing
		nil,                        // no control plane found: change nothing
		{{Name: "adhar-dev-cp-0"}}, // another cluster's name pattern is not ours
		{{Name: "adhar-cp-x"}},
	} {
		if n := awsNamingFromMasters("adhar", masters); !n.legacy {
			t.Errorf("masters %+v: want the legacy scheme", masters)
		}
	}
	n := awsNamingFromMasters("adhar", []NodeInfo{{Name: "adhar-master-1"}})
	if n.controlPlaneName(0) != "adhar-master-1" || n.workerName("workers", 0) != "adhar-workers-1" || n.group("workers").First != 1 {
		t.Errorf("legacy names changed: cp=%s worker=%s first=%d", n.controlPlaneName(0), n.workerName("workers", 0), n.group("workers").First)
	}
	node := NodeInfo{Name: "adhar-workers-4", InstanceId: "i-4", AvailabilityZone: "ap-southeast-1a", PrivateDNSName: "ip-10-0-1-84.ap-southeast-1.compute.internal"}
	id, nodeName, err := n.identity(node)
	if err != nil {
		t.Fatal(err)
	}
	if id != (provider.NodeIdentity{Name: node.PrivateDNSName}) || nodeName != node.PrivateDNSName {
		t.Errorf("a legacy node registers under its private DNS name with no providerID; got %+v / %q", id, nodeName)
	}
	// Detected as simple only from its own control plane's Name tag.
	if awsNamingFromMasters("adhar", []NodeInfo{{Name: "adhar-cp-0"}}).legacy {
		t.Error("a control plane tagged adhar-cp-0 is a simple-named cluster")
	}
}

// A scale-up of a legacy cluster: its nodes are EC2 hostnames, found by
// address; the new worker continues the legacy numbering (from 1).
func TestAWSLegacyClusterScaleUpContinuesItsNumbering(t *testing.T) {
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	old := now.Add(-48 * time.Hour)
	n := awsNamingFromMasters("dev", []NodeInfo{{Name: "dev-master-1"}})
	g := n.group("workers")
	members := map[string]NodeInfo{
		"dev-workers-1": {Name: "dev-workers-1", PrivateIP: "10.0.1.81", PrivateDNSName: "ip-10-0-1-81.ap-southeast-1.compute.internal", CreatedAt: old},
		"dev-workers-2": {Name: "dev-workers-2", PrivateIP: "10.0.1.82", PrivateDNSName: "ip-10-0-1-82.ap-southeast-1.compute.internal", CreatedAt: old},
	}
	joined := provider.JoinedNodes{
		Names:     map[string]bool{"ip-10-0-1-81.ap-southeast-1.compute.internal": true, "ip-10-0-1-82.ap-southeast-1.compute.internal": true},
		Addresses: map[string]bool{"10.0.1.81": true, "10.0.1.82": true},
		NodeAt:    map[string]string{"10.0.1.81": "ip-10-0-1-81.ap-southeast-1.compute.internal", "10.0.1.82": "ip-10-0-1-82.ap-southeast-1.compute.internal"},
	}
	plan := provider.PlanJoinedGroup(g, awsWorkerVMs(g.Prefix, members, now), joined, 3)
	if !reflect.DeepEqual(plan, provider.JoinedScalePlan{Add: []string{"dev-workers-3"}}) {
		t.Errorf("legacy scale-up: got %+v", plan)
	}
	plan = provider.PlanJoinedGroup(g, awsWorkerVMs(g.Prefix, members, now), joined, 1)
	if !reflect.DeepEqual(plan.Remove, []string{"dev-workers-2"}) {
		t.Fatalf("legacy scale-down: got %+v", plan)
	}
	if got := awsRegisteredNodeName(joined, n, members["dev-workers-2"]); got != "ip-10-0-1-82.ap-southeast-1.compute.internal" {
		t.Errorf("the removed worker must be drained under its registered name; got %s", got)
	}

	// The same group in a simple-named cluster: nodes ARE the Name tags.
	s := awsSimpleNaming("dev")
	gs := s.group("workers")
	simpleMembers := map[string]NodeInfo{
		"dev-workers-0": {Name: "dev-workers-0", PrivateIP: "10.0.1.90", CreatedAt: old},
		"dev-workers-1": {Name: "dev-workers-1", PrivateIP: "10.0.1.91", CreatedAt: old},
	}
	sj := provider.JoinedNodes{
		Names:     map[string]bool{"dev-cp-0": true, "dev-workers-0": true, "dev-workers-1": true},
		Addresses: map[string]bool{"10.0.1.90": true, "10.0.1.91": true},
		NodeAt:    map[string]string{"10.0.1.90": "dev-workers-0", "10.0.1.91": "dev-workers-1"},
	}
	if plan := provider.PlanJoinedGroup(gs, awsWorkerVMs(gs.Prefix, simpleMembers, now), sj, 3); !reflect.DeepEqual(plan.Add, []string{"dev-workers-2"}) {
		t.Errorf("simple scale-up: got %+v", plan)
	}
}

// Every path that finds, scales or deletes this cluster's instances reads the
// Cluster/Role/NodeGroup TAGS, never the Name tag: so it finds instances built
// under either naming scheme, and cluster "adhar" never claims "adhar-dev"'s
// (the Cluster tag is matched exactly; a name prefix would not be).
func TestAWSDiscoveryAndTeardownFindInstancesByTagNotName(t *testing.T) {
	for _, c := range []struct{ file, fn string }{
		{"provider_compute.go", "getClusterInfrastructure"},
		{"provider_compute.go", "deleteClusterInstances"},
		{"provider_compute.go", "discoverInstances"},
		{"provider_compute.go", "nodeGroupInstances"},
		{"provider_compute.go", "getClusterMasterNodes"},
	} {
		body := awsMethodSource(t, c.file, c.fn)
		if !strings.Contains(body, `"tag:Cluster"`) {
			t.Errorf("%s must select instances by the exact Cluster tag", c.fn)
		}
		for _, bad := range []string{`"tag:Name"`, "HasPrefix(", "-master-", "-cp-"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s selects instances by name (%s); an instance built under the other naming scheme would be missed — or another cluster's claimed", c.fn, bad)
			}
		}
	}
	if !strings.Contains(awsMethodSource(t, "provider_compute.go", "getClusterInfrastructure"), `case "Role":`) {
		t.Error("getClusterInfrastructure must tell masters from workers by the Role tag, not the name")
	}
}

// The scheme is decided from what is in the cloud, on every path that adds a
// machine; the zone a providerID needs is recorded wherever a NodeInfo is built
// from EC2; the master's Name tag (the scheme's evidence) is read back.
func TestAWSNamingIsWiredThroughEveryPath(t *testing.T) {
	scale := awsMethodSource(t, "provider_compute.go", "ScaleNodeGroup")
	for _, want := range []string{
		"naming := awsNamingFromMasters(clusterName, infra.MasterNodes)",
		"group := naming.group(nodeGroupName)",
		"prepareAndJoinAWSWorker(ctx, signer, node, joinCmd, naming)",
	} {
		if !strings.Contains(scale, want) {
			t.Errorf("ScaleNodeGroup lacks %q", want)
		}
	}
	for _, c := range []struct{ file, fn string }{
		{"ha_control_plane_ops.go", "scaleControlPlanes"},
		{"provider_compute.go", "scaleUpWorkerNodes"},
	} {
		if !strings.Contains(awsMethodSource(t, c.file, c.fn), "awsNamingFromMasters(clusterName, infrastructure.MasterNodes)") {
			t.Errorf("%s adds machines to an EXISTING cluster and must keep its scheme", c.fn)
		}
	}
	infra := awsMethodSource(t, "provider_cluster.go", "createClusterInfrastructure")
	if !strings.Contains(infra, "naming := awsSimpleNaming(clusterName)") ||
		!strings.Contains(infra, "createMasterNodes(ctx, publicSubnetID, sgID, clusterName, spec, naming)") ||
		!strings.Contains(infra, "createWorkerNodes(ctx, publicSubnetID, sgID, clusterName, spec, naming)") {
		t.Error("a new cluster's instances must be created with simple names")
	}
	setup := awsMethodSource(t, "provider_cluster.go", "setupKubernetesCluster")
	for _, want := range []string{
		"masterID, masterNode, err := naming.identity(primaryMaster)",
		"true, false, masterID)",
		"spec.ControlPlane.APIServer.ExtraArgs, masterNode)",
		"p.joinWorkers(ctx, signer, naming, primaryMaster.PublicIP, infrastructure.WorkerNodes, joinCmd)",
	} {
		if !strings.Contains(setup, want) {
			t.Errorf("setupKubernetesCluster lacks %q: kubelet and kubeadm must register the node under the scheme's name", want)
		}
	}
	workers := awsMethodSource(t, "provider_cluster.go", "joinWorkers")
	for _, want := range []string{
		"workerID, workerNode, err := naming.identity(worker)",
		"provider.WorkerRegistration(worker.Name), workerID)",
		"joinCmd, workerNode)",
	} {
		if !strings.Contains(workers, want) {
			t.Errorf("joinWorkers lacks %q: kubelet and kubeadm must register the node under the scheme's name", want)
		}
	}
	for _, fn := range []string{"runWorkerInstance", "createNamedMasterNodes", "getClusterInfrastructure", "nodeGroupInstances", "getClusterMasterNodes"} {
		if !strings.Contains(awsMethodSource(t, "provider_compute.go", fn), "instanceZone(") {
			t.Errorf("%s builds NodeInfo without the availability zone; a simple-named node joined from it has no providerID", fn)
		}
	}
	if !strings.Contains(awsMethodSource(t, "provider_compute.go", "createNamedMasterNodes"), "Name:             nodeName,") {
		t.Error("createNamedMasterNodes must record the master's Name tag, the identity its node registers under")
	}
	if !strings.Contains(awsMethodSource(t, "provider_compute.go", "createMasterNodes"), "naming.controlPlaneName(i)") {
		t.Error("createMasterNodes must name control planes by the cluster's scheme")
	}
	if m := awsMethodSource(t, "provider_compute.go", "getClusterMasterNodes"); !strings.Contains(m, `aws.ToString(tag.Key) == "Name"`) ||
		!strings.Contains(m, "node.Name = aws.ToString(tag.Value)") {
		t.Error("getClusterMasterNodes must read the Name tag")
	}
}
