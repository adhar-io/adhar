package aws

import (
	"os"
	"regexp"
	"testing"

	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
)

// The first live EKS bring-up timed out because cluster creation waited for
// the node group to be ACTIVE, which EKS reports only once the nodes are
// Ready — and they cannot be Ready before Cilium, which the controller
// installs after the provider returns.
func TestEKSCreationWaitsForLaunchedNodesNotForReadyOnes(t *testing.T) {
	cases := []struct {
		name    string
		status  ekstypes.NodegroupStatus
		desired int32
		running int
		done    bool
		err     bool
	}{
		{"creating with every instance running goes on", ekstypes.NodegroupStatusCreating, 2, 2, true, false},
		{"creating with one of two running waits", ekstypes.NodegroupStatusCreating, 2, 1, false, false},
		{"creating with nothing running waits", ekstypes.NodegroupStatusCreating, 2, 0, false, false},
		{"an unknown desired size never counts as launched", ekstypes.NodegroupStatusCreating, 0, 3, false, false},
		{"updating with every instance running goes on", ekstypes.NodegroupStatusUpdating, 3, 3, true, false},
		{"active goes on", ekstypes.NodegroupStatusActive, 2, 0, true, false},
		{"create failed is an error", ekstypes.NodegroupStatusCreateFailed, 2, 2, false, true},
		{"degraded is an error", ekstypes.NodegroupStatusDegraded, 2, 2, false, true},
		{"deleting is an error", ekstypes.NodegroupStatusDeleting, 2, 2, false, true},
		{"not yet described waits", "", 2, 0, false, false},
	}
	for _, c := range cases {
		done, err := eksNodegroupLaunched(c.status, c.desired, c.running)
		if done != c.done || (err != nil) != c.err {
			t.Errorf("%s: got done=%v err=%v, want done=%v err=%v", c.name, done, err, c.done, c.err)
		}
	}

	src, err := os.ReadFile("managed.go")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`func \(p \*Provider\) createManagedCluster[\s\S]*?ensureEKSNodegroup\([^)]*&ng, true\)`).Match(src) {
		t.Error("createManagedCluster must ask ensureEKSNodegroup for launched instances (true), not ACTIVE: the nodes cannot be Ready before Cilium")
	}
}
