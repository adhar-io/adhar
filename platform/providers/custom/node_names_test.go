package custom

import (
	"os"
	"reflect"
	"strings"
	"testing"

	provider "adhar-io/adhar/platform/providers"
)

func joinedFrom(lines ...string) provider.JoinedNodes {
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

// A fresh custom cluster's nodes take the simple names, whatever the
// operator's hosts are called.
func TestAFreshCustomClusterTakesSimpleNodeNames(t *testing.T) {
	master, workers := hostNodeNames("lab", "10.0.0.1", []string{"10.0.0.2", "10.0.0.3"}, provider.JoinedNodes{})
	if master != "lab-cp-0" {
		t.Errorf("master = %q", master)
	}
	if want := map[string]string{"10.0.0.2": "lab-workers-0", "10.0.0.3": "lab-workers-1"}; !reflect.DeepEqual(workers, want) {
		t.Errorf("workers = %v, want %v", workers, want)
	}
}

// A host added to a simple cluster takes the lowest index no node holds, and a
// joined host is never renamed.
func TestAHostAddedLaterNeverReusesANodeName(t *testing.T) {
	j := joinedFrom("lab-cp-0 10.0.0.1", "lab-workers-0 10.0.0.2", "lab-workers-2 10.0.0.4")
	master, workers := hostNodeNames("lab", "10.0.0.1", []string{"10.0.0.2", "10.0.0.4", "10.0.0.5", "10.0.0.6"}, j)
	if master != "lab-cp-0" {
		t.Errorf("master = %q", master)
	}
	if want := map[string]string{"10.0.0.5": "lab-workers-1", "10.0.0.6": "lab-workers-3"}; !reflect.DeepEqual(workers, want) {
		t.Errorf("workers = %v, want %v", workers, want)
	}
}

// A cluster built before simple names keeps its hostnames: nothing joined to
// it later is given a name, so kubeadm keeps the host's own (no half-renamed
// cluster).
func TestALegacyCustomClusterKeepsItsHostnames(t *testing.T) {
	j := joinedFrom("rack1-node1 10.0.0.1", "rack1-node2 10.0.0.2")
	master, workers := hostNodeNames("lab", "10.0.0.1", []string{"10.0.0.2", "10.0.0.3"}, j)
	if master != "" || len(workers) != 0 {
		t.Errorf("legacy cluster renamed: master=%q workers=%v", master, workers)
	}
}

// The names reach kubeadm on both the create and the scale path.
func TestCustomJoinPathsPassTheNodeName(t *testing.T) {
	src, err := os.ReadFile("provider.go")
	if err != nil {
		t.Fatal(err)
	}
	code := string(src)
	if !strings.Contains(code, "spec.ControlPlane.APIServer.ExtraArgs, masterNode)") {
		t.Error("kubeadm init is not given the control plane's node name")
	}
	if n := strings.Count(code, "provider.KubeadmJoinWorker(signer, p.config.SSHUser, ip, joinCmd, workerNodes[ip])"); n != 2 {
		t.Errorf("want the create and the scale join to pass the node name, found %d", n)
	}
	if n := strings.Count(code, "hostNodeNames("); n != 3 {
		t.Errorf("want names decided before init, at create and at scale; found %d hostNodeNames calls", n)
	}
}
