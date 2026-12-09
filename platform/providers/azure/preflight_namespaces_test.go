package azure

import (
	"slices"
	"testing"
)

// The first managed (AKS) bring-up died after preflight passed: the subscription
// had never registered Microsoft.ContainerService, and the create failed with a
// 403 on the provider's register action. Preflight must ask for it in managed
// mode, and must not demand it of a kubeadm cluster that never touches AKS.
func TestPreflightRequiresTheAKSResourceProviderOnlyInManagedMode(t *testing.T) {
	managed := requiredNamespacesFor(true)
	if !slices.Contains(managed, "Microsoft.ContainerService") {
		t.Fatalf("managed mode must require Microsoft.ContainerService, got %v", managed)
	}
	compute := requiredNamespacesFor(false)
	if slices.Contains(compute, "Microsoft.ContainerService") {
		t.Fatalf("compute mode builds no AKS cluster and must not require Microsoft.ContainerService, got %v", compute)
	}
	for _, ns := range requiredNamespaces {
		if !slices.Contains(managed, ns) || !slices.Contains(compute, ns) {
			t.Fatalf("%s is required in every mode", ns)
		}
	}
	// The shared list must not be mutated by the managed variant.
	if slices.Contains(requiredNamespaces, "Microsoft.ContainerService") {
		t.Fatal("requiredNamespacesFor(true) appended into the shared slice")
	}
}
