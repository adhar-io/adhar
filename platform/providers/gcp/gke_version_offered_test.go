package gcp

import (
	"context"
	"strings"
	"testing"

	"adhar-io/adhar/platform/types"
)

// A managed GKE create asked for a minor GKE does not offer is refused before
// the network is created, naming the newest it does. The provider here has no
// Google clients, so reaching them panics.
func TestGKERefusesAnUnofferedVersionBeforeBuildingAnything(t *testing.T) {
	prev := listGKEVersions
	t.Cleanup(func() { listGKEVersions = prev })
	listGKEVersions = func(context.Context, *Provider) ([]string, error) {
		return []string{"1.37.2-gke.1100", "1.36.6-gke.500"}, nil
	}

	p := &Provider{config: &Config{ProjectID: "p", Zone: "asia-south1-a"}}
	spec := &types.ClusterSpec{Version: "v1.38.0"}
	spec.Name = "adhar"
	_, err := p.createManagedCluster(t.Context(), spec)
	if err == nil || !strings.Contains(err.Error(), "GKE does not offer Kubernetes 1.38") || !strings.Contains(err.Error(), "1.37") {
		t.Fatalf("got %v; want a refusal naming 1.37", err)
	}
	if err := p.checkGKEVersion(t.Context(), "v1.37.0"); err != nil {
		t.Errorf("1.37 refused: %v", err)
	}
}
