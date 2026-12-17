package azure

import (
	"context"
	"strings"
	"testing"

	"adhar-io/adhar/platform/types"
)

// A managed AKS create asked for a minor AKS does not offer is refused before
// the resource group is created, naming the newest it does. The provider here
// has no Azure clients, so reaching them panics.
func TestAKSRefusesAnUnofferedVersionBeforeBuildingAnything(t *testing.T) {
	prev := listAKSVersions
	t.Cleanup(func() { listAKSVersions = prev })
	listAKSVersions = func(context.Context, *Provider) ([]string, error) { return []string{"1.36", "1.37"}, nil }

	p := &Provider{config: &Config{Location: "centralindia", ResourceGroup: "rg"}}
	spec := &types.ClusterSpec{Version: "v1.38.0"}
	spec.Name = "adhar"
	_, err := p.createManagedCluster(t.Context(), spec)
	if err == nil || !strings.Contains(err.Error(), "AKS does not offer Kubernetes 1.38") || !strings.Contains(err.Error(), "1.37") {
		t.Fatalf("got %v; want a refusal naming 1.37", err)
	}
	if err := p.checkAKSVersion(t.Context(), "v1.37.0"); err != nil {
		t.Errorf("1.37 refused: %v", err)
	}
}
