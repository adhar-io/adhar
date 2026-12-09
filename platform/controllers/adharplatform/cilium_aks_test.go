package adharplatform

import (
	"bytes"
	"testing"

	"sigs.k8s.io/yaml"
)

// AKS with no CNI gives its nodes no podCIDR, so `ipam: kubernetes` left every
// node NotReady on the first managed AKS run (2026-12-09). Only managed AKS
// switches to cluster-pool: every other cluster keeps the manifest's IPAM,
// GKE included, whose nodes do carry a podCIDR.
func TestOnlyManagedAKSRunsCiliumClusterPoolIPAM(t *testing.T) {
	for _, c := range []struct{ provider, mode, want string }{
		{"azure", "managed", "cluster-pool"},
		{"azure", "compute", ""},
		{"azure", "", ""},
		{"azure", "provided", ""},
		{"gcp", "managed", ""},
		{"aws", "managed", "eni"},
		{"aws", "compute", ""},
		{"kind", "", ""},
	} {
		if got := ciliumIPAMFor(c.provider, c.mode); got != c.want {
			t.Errorf("ciliumIPAMFor(%q, %q) = %q, want %q", c.provider, c.mode, got, c.want)
		}
	}
}

// The rewrite must land on the REAL embedded manifest — once, in cilium-config,
// with a pool that does not overlap AKS's own VNet or service range.
func TestTheEmbeddedCiliumManifestSwitchesToClusterPoolIPAM(t *testing.T) {
	manifest, err := ciliumFS.ReadFile("resources/cilium/install.yaml")
	if err != nil {
		t.Fatal(err)
	}
	patched, ok := withCiliumClusterPoolIPAM(manifest, aksPodCIDR, aksPodCIDRMaskSize)
	if !ok {
		t.Fatal("the embedded Cilium manifest lost the `ipam: \"kubernetes\"` anchor")
	}
	var config map[string]string
	for _, doc := range bytes.Split(patched, []byte("\n---")) {
		var obj struct {
			Kind     string                `json:"kind"`
			Metadata struct{ Name string } `json:"metadata"`
			Data     map[string]string     `json:"data"`
		}
		if yaml.Unmarshal(doc, &obj) == nil && obj.Kind == "ConfigMap" && obj.Metadata.Name == "cilium-config" {
			config = obj.Data
		}
	}
	if config == nil {
		t.Fatal("no cilium-config ConfigMap in the patched manifest")
	}
	if config["ipam"] != "cluster-pool" || config["cluster-pool-ipv4-cidr"] != "10.244.0.0/16" || config["cluster-pool-ipv4-mask-size"] != "24" {
		t.Fatalf("cilium-config ipam=%q cidr=%q mask=%q", config["ipam"], config["cluster-pool-ipv4-cidr"], config["cluster-pool-ipv4-mask-size"])
	}
	if config["routing-mode"] != "tunnel" {
		t.Fatalf("cluster-pool on AKS relies on the overlay, got routing-mode %q", config["routing-mode"])
	}
	// Patching twice must refuse rather than stack a second pool.
	if _, ok := withCiliumClusterPoolIPAM(patched, aksPodCIDR, aksPodCIDRMaskSize); ok {
		t.Fatal("a manifest that already carries a pool was patched again")
	}
}
