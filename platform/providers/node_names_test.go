package provider

import (
	"reflect"
	"regexp"
	"strings"
	"testing"

	"adhar-io/adhar/globals"
)

// A compute-mode node is named <cluster>-<role or group>-<n>: no DNS domain,
// no `master`, no `worker-workers`. The live GCP cluster of 2026-12-07 had
// adhar-master-0.asia-southeast1-a.c.adhar-cloud.internal and
// adhar-worker-workers-0.asia-southeast1-a.c.adhar-cloud.internal.
func TestSimpleNodeNames(t *testing.T) {
	dns1123 := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	for got, want := range map[string]string{
		ControlPlaneNodeName("adhar", 0):                       "adhar-cp-0",
		WorkerNodeName("adhar", "workers", 0):                  "adhar-workers-0",
		WorkerNodeName("adhar", globals.ModelNodeGroupName, 0): "adhar-models-0",
		WorkerNodeName("adhar", globals.BatchNodeGroupName, 2): "adhar-batch-2",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
		if !dns1123.MatchString(got) || strings.Contains(got, ".") {
			t.Errorf("%q is not a bare DNS-1123 label", got)
		}
	}
}

// The pools are recognised by machine name; both schemes must keep working,
// or a scaled models/batch node joins as a general worker with no taint.
func TestPoolRegistrationReadsBothNamingSchemes(t *testing.T) {
	for _, name := range []string{
		"adhar-models-0",        // simple
		"adhar-worker-models-0", // legacy GCP/Azure
		"adhar-adhar-models-1",  // legacy DigitalOcean/Civo
	} {
		if !reflect.DeepEqual(WorkerRegistration(name), ModelPoolRegistration()) {
			t.Errorf("%s did not register as a models-pool node", name)
		}
	}
	for _, name := range []string{"adhar-batch-0", "adhar-worker-batch-3", "adhar-adhar-batch-1"} {
		if !reflect.DeepEqual(WorkerRegistration(name), BatchPoolRegistration()) {
			t.Errorf("%s did not register as a batch-pool node", name)
		}
	}
	for _, name := range []string{"adhar-workers-0", "adhar-cp-0", "adhar-worker-workers-0", "adhar-master-0"} {
		if !reflect.DeepEqual(WorkerRegistration(name), NodeRegistration{}) {
			t.Errorf("%s must register as a general node", name)
		}
	}
}

func TestControlPlaneMachinesUnderBothSchemes(t *testing.T) {
	legacy := "adhar-master-"
	for _, n := range []string{"adhar-cp-0", "adhar-master-0"} {
		if !IsControlPlaneMachine("adhar", n, legacy) {
			t.Errorf("%s is the control plane", n)
		}
	}
	for _, n := range []string{"adhar-workers-0", "adhar-cp-x", "adhar-dev-cp-0", "adhar-master-0.zone.internal"} {
		if IsControlPlaneMachine("adhar", n, legacy) {
			t.Errorf("%s is not cluster adhar's control plane", n)
		}
	}
	if IsControlPlaneMachine("adhar", "adhar-master-0") {
		t.Error("the legacy form is recognised only when the provider names it")
	}
}

// A group whose machines carry both forms is counted once per machine, and no
// new machine reuses an index either form holds.
func TestGroupNamingSpansLegacyAndSimpleNames(t *testing.T) {
	g := GroupNaming{Prefix: "adhar-workers-", First: 0, Also: []string{"adhar-worker-workers-"}}
	current := []string{
		"adhar-worker-workers-0", "adhar-worker-workers-1", "adhar-worker-workers-2",
		"adhar-workers-3",
		"adhar-worker-models-0", "adhar-models-0", "adhar-cp-0", "adhar-master-0", // not members
	}
	add, remove := g.Plan(current, 6)
	if !reflect.DeepEqual(add, []string{"adhar-workers-4", "adhar-workers-5"}) || remove != nil {
		t.Errorf("scale up: add=%v remove=%v", add, remove)
	}
	add, remove = g.Plan(current, 2)
	if add != nil || !reflect.DeepEqual(remove, []string{"adhar-workers-3", "adhar-worker-workers-2"}) {
		t.Errorf("scale down takes the highest index across both forms: add=%v remove=%v", add, remove)
	}
	if add, remove = g.Plan(current, 4); add != nil || remove != nil {
		t.Errorf("four members under two forms are four workers: add=%v remove=%v", add, remove)
	}
	// From nothing a simple group starts at 0, which is what create names.
	if add, _ = (GroupNaming{Prefix: "c-workers-"}).Plan(nil, 2); !reflect.DeepEqual(add, []string{"c-workers-0", "c-workers-1"}) {
		t.Errorf("from nothing: %v", add)
	}
}

// Mixed cluster, legacy GCP nodes registered under their FQDN: members are
// found by address, the orphan is discarded, the new machine takes the simple
// name at a free index.
func TestJoinedPlanOverAMixedCluster(t *testing.T) {
	g := GroupNaming{Prefix: "adhar-workers-", First: 0, Also: []string{"adhar-worker-workers-"}}
	vms := []WorkerVM{
		{Name: "adhar-worker-workers-0", Addrs: []string{"10.20.0.3"}},
		{Name: "adhar-worker-workers-1", Addrs: []string{"10.20.0.4"}},
		{Name: "adhar-workers-2", Addrs: []string{"10.20.0.9"}},
		{Name: "adhar-workers-3", Addrs: []string{"10.20.0.10"}}, // never joined, old
	}
	joined := parseJoinedNodes(strings.Join([]string{
		"adhar-master-0.asia-southeast1-a.c.adhar-cloud.internal 10.20.0.2",
		"adhar-worker-workers-0.asia-southeast1-a.c.adhar-cloud.internal 10.20.0.3 adhar-worker-workers-0.asia-southeast1-a.c.adhar-cloud.internal",
		"adhar-worker-workers-1.asia-southeast1-a.c.adhar-cloud.internal 10.20.0.4",
		"adhar-workers-2 10.20.0.9",
	}, "\n"))
	got := PlanJoinedGroup(g, vms, joined, 4)
	want := JoinedScalePlan{Add: []string{"adhar-workers-4"}, Discard: []string{"adhar-workers-3"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	got = PlanJoinedGroup(g, vms, joined, 2)
	if !reflect.DeepEqual(got.Remove, []string{"adhar-workers-2"}) {
		t.Errorf("scale down: %+v", got)
	}
}

// A machine is drained under the name its node REALLY has: a legacy GCP node is
// its FQDN, a legacy EC2 node its private DNS name, a new node its instance name.
func TestJoinedNodesNameTheRegisteredNode(t *testing.T) {
	j := parseJoinedNodes(strings.Join([]string{
		"adhar-worker-workers-0.asia-southeast1-a.c.adhar-cloud.internal 10.20.0.3",
		"ip-10-0-1-5.ap-southeast-1.compute.internal 10.0.1.5",
		"adhar-workers-1 10.20.0.8",
		"twin.a.internal 10.9.0.1",
		"twin.b.internal 10.9.0.2",
	}, "\n"))
	for _, c := range []struct {
		name  string
		addrs []string
		want  string
	}{
		{"adhar-worker-workers-0", []string{"10.20.0.3"}, "adhar-worker-workers-0.asia-southeast1-a.c.adhar-cloud.internal"},
		{"adhar-worker-workers-0", nil, "adhar-worker-workers-0.asia-southeast1-a.c.adhar-cloud.internal"},
		{"dev-workers-1", []string{"10.0.1.5"}, "ip-10-0-1-5.ap-southeast-1.compute.internal"},
		{"adhar-workers-1", nil, "adhar-workers-1"},
		{"adhar-workers-1", []string{"10.20.0.8"}, "adhar-workers-1"},
		{"adhar-workers-9", nil, ""},
		{"twin", nil, ""}, // ambiguous: never guess which node to drain
	} {
		if got := j.NodeName(c.name, c.addrs...); got != c.want {
			t.Errorf("NodeName(%q, %v) = %q, want %q", c.name, c.addrs, got, c.want)
		}
	}
}

// The identity a node registers under reaches the kubelet: the simple name as
// --hostname-override and, for AWS, the providerID the CCM resolves it by.
func TestKubeletFlagsCarryTheNodeIdentity(t *testing.T) {
	got := kubeletFlags(true, true, "10.0.1.5", WorkerRegistration("adhar-workers-0"),
		NodeIdentity{Name: "adhar-workers-0", ProviderID: "aws:///ap-southeast-1a/i-0abc"})
	for _, want := range []string{"--hostname-override=adhar-workers-0", "--provider-id=aws:///ap-southeast-1a/i-0abc"} {
		if !strings.Contains(got, want) {
			t.Errorf("kubelet args missing %q: %s", want, got)
		}
	}
	if got := kubeletFlags(true, true, "10.0.1.5", NodeRegistration{}, NodeIdentity{Name: "adhar-cp-0"}); strings.Contains(got, "provider-id") {
		t.Errorf("no providerID was asked for: %s", got)
	}
	// The marker writeKubeletArgs greps for stays the first flag, so an existing
	// node's file is still recognised and the node is never re-registered.
	if !strings.HasPrefix(got, ExternalCloudProviderFlag) {
		t.Errorf("the CCM flag must stay first: %s", got)
	}
}

// kubeadm and the kubelet must agree on the node name, or init dies at
// mark-control-plane looking for a node that registered under another name.
func TestKubeadmIsGivenTheSimpleNodeName(t *testing.T) {
	name := ControlPlaneNodeName("adhar", 0)
	if cmd := kubeadmInitCommand("1.2.3.4", "10.0.0.2", "", name, map[string]string{"oidc-issuer-url": "x"}); !strings.Contains(cmd, "--node-name="+name) {
		t.Errorf("flag-form init lacks the node name: %s", cmd)
	}
	if y := kubeadmInitConfigYAML("1.2.3.4", "10.0.0.2", "10.0.0.0/16", name); !strings.Contains(y, "nodeRegistration:\n  name: \""+name+"\"") {
		t.Errorf("config-form init lacks nodeRegistration.name:\n%s", y)
	}
}

func TestShortNodeName(t *testing.T) {
	for in, want := range map[string]string{
		"adhar-master-0.asia-southeast1-a.c.adhar-cloud.internal": "adhar-master-0",
		"adhar-cp-0":   "adhar-cp-0",
		" adhar-cp-0 ": "adhar-cp-0",
		".weird":       ".weird",
	} {
		if got := ShortNodeName(in); got != want {
			t.Errorf("ShortNodeName(%q) = %q, want %q", in, got, want)
		}
	}
}
