package cluster

import (
	"testing"

	"adhar-io/adhar/cmd/helpers"
)

// The GKE credential plugin's stdout is parsed by client-go as an
// ExecCredential. The root command prints its banner on every other command,
// and with that line in front the credential did not decode, so every kubectl
// call against the cluster failed.
func TestTheGKETokenCommandPrintsOnlyTheCredential(t *testing.T) {
	if !helpers.IsMachineReadableOutput(gkeTokenCmd) {
		t.Fatal("`adhar cluster gke-token` must be machine-readable output: no banner or footer on stdout")
	}
	if !gkeTokenCmd.Hidden {
		t.Error("the credential plugin is for kubeconfigs, not people; keep it out of `adhar cluster --help`")
	}
	found := false
	for _, c := range ClusterCmd.Commands() {
		found = found || c == gkeTokenCmd
	}
	if !found {
		t.Error("gke-token is not registered under `adhar cluster`, the path GKE kubeconfigs run")
	}
}
