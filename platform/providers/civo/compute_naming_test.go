package civo

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/civo/civogo"

	provider "adhar-io/adhar/platform/providers"
)

func civoTagged(host string, tags ...string) civogo.Instance {
	return civogo.Instance{Hostname: host, Tags: append([]string{computeClusterTag("adhar")}, tags...)}
}

// A new cluster takes the simple names; one built before them keeps its own,
// decided from the instances the cloud holds (the in-cluster autoscaler has no
// state file).
func TestCivoComputeNamingIsDecidedFromTheClustersInstances(t *testing.T) {
	legacy := []civogo.Instance{civoTagged("adhar-adhar-master-1", computeMasterTag), civoTagged("adhar-adhar-workers-1", computeWorkerTag)}
	simple := []civogo.Instance{civoTagged("adhar-cp-0", computeMasterTag), civoTagged("adhar-workers-0", computeWorkerTag), civoTagged("adhar-adhar-0", computeWorkerTag)}
	for _, c := range []struct {
		name      string
		instances []civogo.Instance
		legacy    bool
	}{
		{"no instances: a new cluster", nil, false},
		{"legacy control plane", legacy, true},
		{"simple control plane (and a group called adhar)", simple, false},
		{"legacy workers, control plane gone", legacy[1:], true},
		{"both forms, no control plane", []civogo.Instance{legacy[1], simple[1]}, false},
	} {
		if got := computeNamingFor("adhar", c.instances).legacy; got != c.legacy {
			t.Errorf("%s: legacy = %v, want %v", c.name, got, c.legacy)
		}
	}
}

func TestCivoSimpleAndLegacyNames(t *testing.T) {
	n := computeNaming{cluster: "adhar"}
	if n.masterName() != "adhar-cp-0" || n.defaultGroup() != "workers" {
		t.Errorf("simple: %q / %q", n.masterName(), n.defaultGroup())
	}
	if got := n.createNames("models", 2); !reflect.DeepEqual(got, []string{"adhar-models-0", "adhar-models-1"}) {
		t.Errorf("simple models = %v", got)
	}
	if !reflect.DeepEqual(n.identity("adhar-cp-0"), []provider.NodeIdentity{{Name: "adhar-cp-0"}}) || !reflect.DeepEqual(n.nodeName("adhar-cp-0"), []string{"adhar-cp-0"}) {
		t.Error("a simple node must be named explicitly to kubeadm and the kubelet")
	}
	l := computeNaming{cluster: "adhar", legacy: true}
	if l.masterName() != "adhar-adhar-master-1" || l.defaultGroup() != "worker" {
		t.Errorf("legacy: %q / %q", l.masterName(), l.defaultGroup())
	}
	if got := l.createNames("worker", 2); !reflect.DeepEqual(got, []string{"adhar-adhar-worker-1", "adhar-adhar-worker-2"}) {
		t.Errorf("legacy default workers = %v", got)
	}
	if l.identity("x") != nil || l.nodeName("x") != nil {
		t.Error("a legacy node must register exactly as before")
	}
}

// Both forms count as the group's members and hold their index; a new
// instance takes the cluster's own scheme. A legacy cluster's scale-up stays
// legacy.
func TestCivoScaleOverBothForms(t *testing.T) {
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	old := now.Add(-48 * time.Hour)
	workers := []civogo.Instance{
		civoWorker("a", "adhar-adhar-workers-1", "192.168.1.11", old),
		civoWorker("b", "adhar-workers-2", "192.168.1.12", old),
		civoWorker("c", "adhar-models-0", "192.168.1.13", old), // another group
	}
	joined := provider.JoinedNodes{
		Names:     map[string]bool{"adhar-adhar-workers-1": true, "adhar-workers-2": true, "adhar-models-0": true},
		Addresses: map[string]bool{"192.168.1.11": true, "192.168.1.12": true, "192.168.1.13": true},
	}
	simple := computeNaming{cluster: "adhar"}.group("workers")
	vms := civoWorkerVMs(simple, workers, now)
	if len(vms) != 2 {
		t.Fatalf("both forms are members, the models node is not: %+v", vms)
	}
	if plan := provider.PlanJoinedGroup(simple, vms, joined, 3); !reflect.DeepEqual(plan.Add, []string{"adhar-workers-0"}) {
		t.Errorf("simple scale-up: %+v", plan)
	}
	legacy := computeNaming{cluster: "adhar", legacy: true}.group("workers")
	if plan := provider.PlanJoinedGroup(legacy, civoWorkerVMs(legacy, workers, now), joined, 4); !reflect.DeepEqual(plan.Add, []string{"adhar-adhar-workers-3", "adhar-adhar-workers-4"}) {
		t.Errorf("legacy scale-up stays legacy and skips index 2: %+v", plan)
	}
	if plan := provider.PlanJoinedGroup(simple, vms, joined, 1); !reflect.DeepEqual(plan.Remove, []string{"adhar-workers-2"}) {
		t.Errorf("scale-down takes the highest index across forms: %+v", plan)
	}
}

// A drain uses the name the node really carries.
func TestCivoRetireDrainsTheRegisteredNodeName(t *testing.T) {
	inst := civoWorker("a", "adhar-workers-1", "192.168.1.11", time.Time{})
	joined := provider.JoinedNodes{NodeAt: map[string]string{"192.168.1.11": "adhar-workers-1"}}
	if got := civoInstanceNodeName(inst, joined); got != "adhar-workers-1" {
		t.Errorf("got %q", got)
	}
	// A node registered under another name (a hostname with a domain) is found
	// at its address, and drained under THAT name.
	other := provider.JoinedNodes{NodeAt: map[string]string{"192.168.1.11": "adhar-workers-1.civo.internal"}}
	if got := civoInstanceNodeName(inst, other); got != "adhar-workers-1.civo.internal" {
		t.Errorf("by address: %q", got)
	}
	if got := civoInstanceNodeName(inst, provider.JoinedNodes{}); got != "adhar-workers-1" {
		t.Errorf("fallback: %q", got)
	}
}

// The create path adopts what exists (control plane by tag, workers by
// hostname) and names through the cluster's scheme; scale and retire do too;
// teardown is by tag, never by name.
func TestCivoComputePathsUseTheClustersNaming(t *testing.T) {
	create := civoFunc(t, "compute.go", "createComputeCluster")
	for _, want := range []string{
		"naming := computeNamingFor(name, existing)",
		"isComputeMaster(&existing[i])",
		"if master == nil {",
		"if inst := existingByName[w.name]; inst != nil {\n\t\t\tlog.Printf(\"Adopting existing worker instance %s\", w.name)\n\t\t\tworkerInstances = append(workerInstances, inst)\n\t\t\tcontinue",
		"naming.identity(master.Hostname)...",
		"naming.nodeName(master.Hostname)...",
		"naming.identity(instance.Hostname)...",
		"naming.nodeName(instance.Hostname)...",
	} {
		if !strings.Contains(create, want) {
			t.Errorf("createComputeCluster lacks %q", want)
		}
	}
	if strings.Contains(create, `"adhar-%s-`) {
		t.Error("createComputeCluster builds a machine name outside computeNaming")
	}
	scale := civoFunc(t, "compute.go", "scaleComputeWorkers")
	for _, want := range []string{
		"naming := computeNamingFor(name, instances)",
		"group := naming.group(nodeGroupName)",
		"prepareAndJoinCivoWorker(ctx, signer, inst, joinCmd, naming)",
		"provider.RetireWorker(signer, computeSSHUser, masterIP, civoInstanceNodeName(byName[host], joined))",
	} {
		if !strings.Contains(scale, want) {
			t.Errorf("scaleComputeWorkers lacks %q", want)
		}
	}
	del := civoFunc(t, "compute.go", "deleteComputeCluster")
	if !strings.Contains(del, "p.computeClusterInstances(name)") || !strings.Contains(del, "p.client.DeleteInstance(instances[i].ID)") {
		t.Error("teardown no longer deletes every instance the cluster tag holds; names alone would miss one of the two schemes")
	}
}
