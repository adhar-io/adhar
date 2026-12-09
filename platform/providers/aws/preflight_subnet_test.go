package aws

import (
	"testing"

	provider "adhar-io/adhar/platform/providers"
)

// On EKS every pod is an address in the node subnet (Cilium ENI IPAM), so the
// managed defaults are /20s and the preflight refuses a subnet that cannot hold
// the platform's pods. Compute mode keeps its /24s and is not checked.
func TestEKSNodeSubnetMustHoldThePlatformsPods(t *testing.T) {
	compute := &Config{ClusterMode: provider.ClusterModeCompute}
	if pub, _ := compute.subnetCIDRs(); pub != defaultPublicSubnetCIDR {
		t.Fatalf("compute default changed to %s", pub)
	}
	if _, ok := managedSubnetCheck(compute); ok {
		t.Fatal("a compute cluster's subnet was checked for pod addresses")
	}

	managed := &Config{ClusterMode: provider.ClusterModeManaged}
	if pub, priv := managed.subnetCIDRs(); pub != "10.0.0.0/20" || priv != "10.0.16.0/20" {
		t.Fatalf("managed defaults = %s, %s", pub, priv)
	}
	if c, ok := managedSubnetCheck(managed); !ok || c.Failed() {
		t.Fatalf("the managed default subnet was refused: %+v", c)
	}

	small := &Config{ClusterMode: provider.ClusterModeManaged}
	small.VPCConfig.SubnetCIDRs = []string{"10.0.1.0/24", "10.0.2.0/24"}
	if c, ok := managedSubnetCheck(small); !ok || !c.Failed() {
		t.Fatalf("a /24 EKS node subnet passed: %+v", c)
	}
	edge := &Config{ClusterMode: provider.ClusterModeManaged}
	edge.VPCConfig.SubnetCIDRs = []string{"10.0.0.0/22"}
	if c, _ := managedSubnetCheck(edge); c.Failed() {
		t.Fatalf("a /22 was refused: %+v", c)
	}
}
