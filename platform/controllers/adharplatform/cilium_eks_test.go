package adharplatform

import (
	"bytes"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// EKS's control plane reaches pods by routing to their IPs, so managed EKS
// must run ENI IPAM with native routing and the AWS operator; the rewrite must
// land on the REAL embedded manifest, and keep masquerading on (the workers
// are in a public subnet).
func TestTheEmbeddedCiliumManifestSwitchesToENIIPAM(t *testing.T) {
	manifest, err := ciliumFS.ReadFile("resources/cilium/install.yaml")
	if err != nil {
		t.Fatal(err)
	}
	patched, ok := withCiliumENIIPAM(manifest)
	if !ok {
		t.Fatal("the embedded Cilium manifest lost an ENI anchor (routing-mode, ipam, operator image or command)")
	}
	var config map[string]string
	var operator struct {
		Spec struct {
			Template struct {
				Spec struct {
					HostNetwork bool `json:"hostNetwork"`
					Containers  []struct {
						Name    string   `json:"name"`
						Image   string   `json:"image"`
						Command []string `json:"command"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	for _, doc := range bytes.Split(patched, []byte("\n---")) {
		var obj struct {
			Kind     string                `json:"kind"`
			Metadata struct{ Name string } `json:"metadata"`
			Data     map[string]string     `json:"data"`
		}
		if yaml.Unmarshal(doc, &obj) != nil {
			continue
		}
		switch {
		case obj.Kind == "ConfigMap" && obj.Metadata.Name == "cilium-config":
			config = obj.Data
		case obj.Kind == "Deployment" && obj.Metadata.Name == "cilium-operator":
			if err := yaml.Unmarshal(doc, &operator); err != nil {
				t.Fatal(err)
			}
		}
	}
	if config == nil {
		t.Fatal("no cilium-config ConfigMap in the patched manifest")
	}
	for k, want := range map[string]string{
		"ipam":                             "eni",
		"routing-mode":                     "native",
		"enable-endpoint-routes":           "true",
		"auto-create-cilium-node-resource": "true",
		"egress-masquerade-interfaces":     "ens+",
		"enable-ipv4-masquerade":           "true",
		"kube-proxy-replacement":           "true",
	} {
		if config[k] != want {
			t.Errorf("cilium-config %s = %q, want %q", k, config[k], want)
		}
	}
	cs := operator.Spec.Template.Spec.Containers
	if len(cs) == 0 || !strings.HasPrefix(cs[0].Image, "quay.io/cilium/operator-aws:") || len(cs[0].Command) == 0 || cs[0].Command[0] != "cilium-operator-aws" {
		t.Fatalf("cilium-operator is not the AWS build: %+v", cs)
	}
	if !operator.Spec.Template.Spec.HostNetwork {
		t.Fatal("cilium-operator must run on the host network to reach EC2 as the node role")
	}
	if _, ok := withCiliumENIIPAM(patched); ok {
		t.Fatal("a manifest already switched to ENI was switched again")
	}
}
