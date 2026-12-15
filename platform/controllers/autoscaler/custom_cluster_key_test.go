package autoscaler

import "testing"

// A bring-your-own cluster's provider finds the cluster's own SSH key by the
// cluster's name; inside the cluster the operator's key path names nothing.
// Only the custom provider is given it: the cloud providers read clusterName
// with meanings of their own.
func TestTheCustomProviderIsToldWhichClustersKeyToUse(t *testing.T) {
	cfg := providerMapFor(&clusterSpec{Provider: "custom", ClusterName: "adhar",
		ProviderConfig: map[string]interface{}{"config": map[string]interface{}{"masterIPs": []interface{}{"192.0.2.10"}}}})
	if cfg["clusterName"] != "adhar" {
		t.Errorf("custom: clusterName = %v, want adhar", cfg["clusterName"])
	}
	for _, p := range []string{"aws", "gcp", "azure", "digitalocean", "civo"} {
		if v, set := providerMapFor(&clusterSpec{Provider: p, ClusterName: "adhar", ProviderConfig: map[string]interface{}{}})["clusterName"]; set {
			t.Errorf("%s: clusterName = %v leaked into a cloud provider's map", p, v)
		}
	}
}
