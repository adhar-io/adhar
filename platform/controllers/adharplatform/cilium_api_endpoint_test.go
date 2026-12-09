package adharplatform

import (
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// A managed control plane (GKE, EKS, AKS) is published as https://<endpoint>
// with no port, i.e. 443. Cilium runs with kube-proxy replacement and must
// dial the API server directly, so the port in the manifest has to follow the
// endpoint, not stay at the Kind control plane's 6443.
func TestCiliumDialsTheManagedAPIServerPort(t *testing.T) {
	for _, tc := range []struct{ server, port string }{
		{"https://34.87.1.2", "443"},                                // GKE
		{"https://ABC.gr7.ap-southeast-1.eks.amazonaws.com", "443"}, // EKS
		{"https://10.20.0.5:6443", "6443"},                          // kubeadm
	} {
		u, err := url.Parse(tc.server)
		if err != nil {
			t.Fatal(err)
		}
		if got := apiServerPort(u); got != tc.port {
			t.Errorf("apiServerPort(%s) = %s, want %s", tc.server, got, tc.port)
		}
	}

	install := ciliumRepoFile(t, ciliumInstallRel)
	envs := regexp.MustCompile(`- name: KUBERNETES_SERVICE_PORT\n\s+value: "(\d+)"`)
	before := envs.FindAllStringSubmatch(install, -1)
	if len(before) == 0 {
		t.Fatal(`install.yaml carries no KUBERNETES_SERVICE_PORT env for withCiliumAPIEndpoint to rewrite`)
	}

	out := string(withCiliumAPIEndpoint([]byte(install), "34.87.1.2", "443"))
	after := envs.FindAllStringSubmatch(out, -1)
	if len(after) != len(before) {
		t.Fatalf("rewrite changed the number of KUBERNETES_SERVICE_PORT envs: %d -> %d", len(before), len(after))
	}
	for _, m := range after {
		if m[1] != "443" {
			t.Errorf("a Cilium workload still dials port %s after pointing at a managed endpoint", m[1])
		}
	}
	if strings.Contains(out, `value: "adhar-control-plane"`) {
		t.Error("a Cilium workload still dials the Kind node name")
	}
	if n := strings.Count(out, `value: "34.87.1.2"`); n != len(before) {
		t.Errorf("%d workloads point at the endpoint host, want one per port env (%d)", n, len(before))
	}
}
