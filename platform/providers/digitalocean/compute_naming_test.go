package digitalocean

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/digitalocean/godo"

	provider "adhar-io/adhar/platform/providers"
)

func tagged(d godo.Droplet, tags ...string) godo.Droplet {
	d.Tags = append([]string{computeClusterTag("adhar")}, tags...)
	return d
}

// A new cluster takes the simple names; one built before them keeps its own.
// The decision is made from the droplets the cloud holds, so the in-cluster
// autoscaler (no state file) decides exactly as the CLI does.
func TestComputeNamingIsDecidedFromTheClustersDroplets(t *testing.T) {
	const created = "2026-12-01T06:00:00Z"
	legacy := []godo.Droplet{
		tagged(droplet(1, "adhar-adhar-master-1", "10.3.0.2", created), computeMasterTag),
		tagged(droplet(2, "adhar-adhar-workers-1", "10.3.0.3", created), computeWorkerTag),
	}
	simple := []godo.Droplet{
		tagged(droplet(1, "adhar-cp-0", "10.3.0.2", created), computeMasterTag),
		tagged(droplet(2, "adhar-workers-0", "10.3.0.3", created), computeWorkerTag),
		// A group literally called `adhar` starts like a legacy name; the
		// control plane decides, not the workers.
		tagged(droplet(3, "adhar-adhar-0", "10.3.0.4", created), computeWorkerTag),
	}
	for _, c := range []struct {
		name     string
		droplets []godo.Droplet
		legacy   bool
	}{
		{"no droplets: a new cluster", nil, false},
		{"legacy control plane", legacy, true},
		{"simple control plane", simple, false},
		{"legacy workers, control plane gone", legacy[1:], true},
		{"simple workers, control plane gone", simple[1:2], false},
		{"both forms, no control plane", []godo.Droplet{legacy[1], simple[1]}, false},
	} {
		if got := computeNamingFor("adhar", c.droplets).legacy; got != c.legacy {
			t.Errorf("%s: legacy = %v, want %v", c.name, got, c.legacy)
		}
	}
}

func TestSimpleComputeNames(t *testing.T) {
	n := computeNaming{cluster: "adhar"}
	if got := n.masterName(); got != "adhar-cp-0" {
		t.Errorf("control plane = %q", got)
	}
	if got := n.createNames("workers", 3); !reflect.DeepEqual(got, []string{"adhar-workers-0", "adhar-workers-1", "adhar-workers-2"}) {
		t.Errorf("workers = %v", got)
	}
	if got := n.createNames("models", 1); !reflect.DeepEqual(got, []string{"adhar-models-0"}) {
		t.Errorf("models = %v", got)
	}
	if got := n.defaultWorkers(); !reflect.DeepEqual(got, []string{"adhar-workers-0", "adhar-workers-1"}) {
		t.Errorf("default workers = %v", got)
	}
	// The node registers under exactly the droplet's name, which is what the DO
	// CCM finds it by.
	if got := n.identity("adhar-workers-0"); !reflect.DeepEqual(got, []provider.NodeIdentity{{Name: "adhar-workers-0"}}) {
		t.Errorf("identity = %+v", got)
	}
	if got := n.nodeName("adhar-cp-0"); !reflect.DeepEqual(got, []string{"adhar-cp-0"}) {
		t.Errorf("kubeadm node name = %v", got)
	}
}

// A legacy cluster's names, kubelet arguments and kubeadm flags are what they
// were, so a re-run adopts every droplet it already has.
func TestLegacyComputeNamesAreUnchanged(t *testing.T) {
	n := computeNaming{cluster: "adhar", legacy: true}
	if got := n.masterName(); got != "adhar-adhar-master-1" {
		t.Errorf("control plane = %q", got)
	}
	if got := n.createNames("workers", 2); !reflect.DeepEqual(got, []string{"adhar-adhar-workers-1", "adhar-adhar-workers-2"}) {
		t.Errorf("workers = %v", got)
	}
	if got := n.defaultWorkers(); !reflect.DeepEqual(got, []string{"adhar-adhar-worker-1", "adhar-adhar-worker-2"}) {
		t.Errorf("default workers = %v", got)
	}
	if n.identity("adhar-adhar-workers-1") != nil || n.nodeName("adhar-adhar-master-1") != nil {
		t.Error("a legacy node must register exactly as before: no override, no --node-name")
	}
}

// A scale-up never hands out an index either form of the group holds.
func TestScaleNamesSpanBothForms(t *testing.T) {
	simple := computeNaming{cluster: "adhar"}
	legacy := computeNaming{cluster: "adhar", legacy: true}
	if got := nextWorkerNames(simple.group("workers"), nil, 2); !reflect.DeepEqual(got, []string{"adhar-workers-0", "adhar-workers-1"}) {
		t.Errorf("simple from nothing: %v", got)
	}
	mixed := []string{"adhar-adhar-workers-1", "adhar-adhar-workers-3", "adhar-workers-2", "adhar-adhar-master-1", "adhar-models-7"}
	if got := nextWorkerNames(simple.group("workers"), mixed, 1); !reflect.DeepEqual(got, []string{"adhar-workers-4"}) {
		t.Errorf("simple after mixed: %v", got)
	}
	if got := nextWorkerNames(legacy.group("workers"), mixed, 1); !reflect.DeepEqual(got, []string{"adhar-adhar-workers-4"}) {
		t.Errorf("legacy after mixed: %v", got)
	}
	if got := nextWorkerNames(legacy.group("workers"), []string{"adhar-adhar-workers-1"}, 1); !reflect.DeepEqual(got, []string{"adhar-adhar-workers-2"}) {
		t.Errorf("legacy unchanged: %v", got)
	}
}

// The autoscaler names the node it drained; under either scheme that is the
// droplet's name.
func TestRemoveWorkerNodeFindsTheDropletUnderBothSchemes(t *testing.T) {
	for _, c := range []struct{ droplet, node string }{
		{"adhar-workers-3", "adhar-workers-3"},
		{"adhar-adhar-workers-3", "adhar-adhar-workers-3"},
		{"adhar-adhar-workers-3", "adhar-adhar-workers-3.example.internal"},
	} {
		if !removalTarget(godo.Droplet{Name: c.droplet}, c.node) {
			t.Errorf("node %s did not resolve to droplet %s", c.node, c.droplet)
		}
	}
	if removalTarget(godo.Droplet{Name: "adhar-workers-3"}, "adhar-adhar-workers-3") {
		t.Error("a legacy node must not resolve to the simple droplet of the same index")
	}
}

// A drain uses the name the node really carries.
func TestRetireDrainsTheRegisteredNodeName(t *testing.T) {
	d := droplet(4, "adhar-workers-1", "10.3.0.6", "2026-12-01T06:00:00Z")
	joined := provider.JoinedNodes{
		Names:     map[string]bool{"adhar-workers-1": true},
		Addresses: map[string]bool{"10.3.0.6": true},
		NodeAt:    map[string]string{"10.3.0.6": "adhar-workers-1"},
	}
	if got := dropletNodeName(d, joined); got != "adhar-workers-1" {
		t.Errorf("got %q", got)
	}
	// Two droplets named alike: the one at another address drains its own node.
	joined.NodeAt["10.3.0.9"] = "adhar-workers-1-other"
	if got := dropletNodeName(droplet(5, "adhar-workers-1", "10.3.0.9", ""), joined); got != "adhar-workers-1-other" {
		t.Errorf("by address: %q", got)
	}
	// An unreadable control plane falls back to the droplet's name.
	if got := dropletNodeName(d, provider.JoinedNodes{}); got != "adhar-workers-1" {
		t.Errorf("fallback: %q", got)
	}
}

// The create, scale and remove paths go through the naming, and the control
// plane is adopted by its role tag; discovery and teardown never parse names.
func TestComputePathsUseTheClustersNaming(t *testing.T) {
	b, err := os.ReadFile("compute.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	fn := func(name string) string {
		i := strings.Index(src, "func (p *Provider) "+name+"(")
		if i < 0 {
			t.Fatalf("%s has moved", name)
		}
		j := strings.Index(src[i:], "\n}\n")
		return src[i : i+j]
	}
	create := fn("createComputeCluster")
	for _, want := range []string{
		"naming := computeNamingFor(name, existing)",
		"master := existingMaster",
		"naming.identity(master.Name)...",
		"naming.nodeName(master.Name)...",
		"p.ensureComputeWorkers(ctx, spec, naming,",
		"p.joinComputeWorkers(ctx, signer, masterIP, joinCmd, workerDroplets, naming)",
	} {
		if !strings.Contains(create, want) {
			t.Errorf("createComputeCluster lacks %q", want)
		}
	}
	// The workers are created and joined by helpers the HA path shares.
	join := fn("joinComputeWorkers")
	for _, want := range []string{"naming.identity(d.Name)...", "naming.nodeName(d.Name)..."} {
		if !strings.Contains(join, want) {
			t.Errorf("joinComputeWorkers lacks %q", want)
		}
	}
	scale := fn("scaleComputeWorkers")
	for _, want := range []string{"naming := computeNamingFor(name, droplets)", "nextWorkerNames(naming.group(nodeGroup)"} {
		if !strings.Contains(scale, want) {
			t.Errorf("scaleComputeWorkers lacks %q", want)
		}
	}
	if !strings.Contains(fn("retireComputeWorker"), "provider.RetireWorker(signer, computeSSHUser, masterIP, nodeName)") {
		t.Error("retireComputeWorker drains by the droplet name instead of the node's")
	}
	if !strings.Contains(fn("deleteComputeCluster"), "p.client.Droplets.DeleteByTag(ctx, tag)") {
		t.Error("teardown no longer deletes by the cluster tag; names alone would miss one of the two schemes")
	}
	if strings.Contains(src, `"adhar-%s-master-`) || strings.Contains(src, `"adhar-%s-%s-%d"`) {
		t.Error("compute.go builds a machine name outside computeNaming")
	}
}
