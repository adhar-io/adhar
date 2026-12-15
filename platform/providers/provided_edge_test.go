package provider

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"adhar-io/adhar/platform/config"
)

// A provided cluster's edge is the operator's decision: the platform cannot
// tell a cluster with a load-balancer implementation from one without, and
// guessing wrong either leaves every URL unreachable or reconfigures someone
// else's data path. So provided mode follows `edge:` and nothing else — and
// `type: custom` (no cloud at all, the shipped provided example) no longer
// forces the host network on a cluster that was only handed over.
func TestProvidedEdgeFollowsTheOperatorsChoice(t *testing.T) {
	for _, tc := range []struct {
		provider, exposure string
		want               bool
	}{
		{"custom", GatewayExposureHostNetwork, true},
		{"custom", GatewayExposureLoadBalancer, false},
		{"custom", "", false},
		{"civo", GatewayExposureHostNetwork, true},
		{"aws", "", false},
	} {
		if got := GatewayHostNetworkFor(tc.provider, ClusterModeProvided, tc.exposure); got != tc.want {
			t.Errorf("provided on %s with edge %q: host network %v, want %v", tc.provider, tc.exposure, got, tc.want)
		}
	}
	// Clusters the platform builds keep the provider rule, whatever `edge:` says.
	if !GatewayHostNetworkFor("custom", ClusterModeCompute, GatewayExposureLoadBalancer) {
		t.Error("bring-your-own hosts have no load balancer; the edge must stay on the host network")
	}
	if GatewayHostNetworkFor("aws", ClusterModeCompute, GatewayExposureHostNetwork) {
		t.Error("an AWS compute cluster has a real load balancer; `edge:` is a provided-mode setting")
	}
}

// A misspelt edge is refused, never read as the default: the default asks for
// a LoadBalancer, which on a cluster without one is a platform nobody reaches.
func TestProvidedEdgeRefusesAnUnknownValue(t *testing.T) {
	for in, want := range map[string]string{"": GatewayExposureLoadBalancer, "hostNetwork": GatewayExposureHostNetwork,
		"host-network": GatewayExposureHostNetwork, "LoadBalancer": GatewayExposureLoadBalancer} {
		if got, err := ParseGatewayExposure(in); err != nil || got != want {
			t.Errorf("ParseGatewayExposure(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ParseGatewayExposure("hostnet"); err == nil {
		t.Error("a misspelt edge was accepted")
	}
	kc := writeKubeconfig(t)
	if _, err := NewProvidedProvider("custom", "", map[string]interface{}{"kubeconfig": kc, "edge": "hostnet"}); err == nil {
		t.Error("the provider was built with a misspelt edge")
	}
	p, err := NewProvidedProvider("custom", "", map[string]interface{}{"kubeconfig": kc,
		"config": map[string]interface{}{"edge": "hostNetwork", "edgeAddresses": []interface{}{"203.0.113.7", "203.0.113.8"}}})
	if err != nil {
		t.Fatal(err)
	}
	if p.GatewayExposure() != GatewayExposureHostNetwork {
		t.Errorf("nested edge: %q", p.GatewayExposure())
	}
	if got, _ := p.GatewayAddresses(context.Background(), ""); strings.Join(got, ",") != "203.0.113.7,203.0.113.8" {
		t.Errorf("configured edgeAddresses not returned: %v", got)
	}
}

// Without configured addresses the edge is the nodes' ExternalIPs; with
// neither there is nothing to publish, and that is an error, not an empty list
// that quietly leaves every hostname unresolvable.
func TestProvidedEdgeAddressesComeFromTheNodes(t *testing.T) {
	node := func(name string, addrs ...corev1.NodeAddress) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{Addresses: addrs}}
	}
	p := &ProvidedProvider{edge: GatewayExposureHostNetwork, client: fake.NewSimpleClientset(
		node("a", corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.1"}, corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: "198.51.100.1"}),
		node("b", corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.2"}))}
	got, err := p.GatewayAddresses(context.Background(), "")
	if err != nil || strings.Join(got, ",") != "198.51.100.1" {
		t.Errorf("GatewayAddresses = %v, %v; want only the ExternalIP", got, err)
	}
	p = &ProvidedProvider{edge: GatewayExposureHostNetwork, client: fake.NewSimpleClientset(
		node("a", corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.1"}))}
	if _, err := p.GatewayAddresses(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "edgeAddresses") {
		t.Errorf("no public address anywhere must be an error naming edgeAddresses, got %v", err)
	}
}

// edge: hostNetwork on the operator's own Cilium: the platform does not
// reconfigure a Cilium it did not install, so that Cilium must already serve
// Gateways on the host network. On a bare cluster the platform's own Cilium
// does it.
func TestProvidedHostNetworkEdgeNeedsTheirCiliumToServeIt(t *testing.T) {
	edgeCheck := func(checks []Check) *Check {
		for i := range checks {
			if checks[i].Name == "platform edge" {
				return &checks[i]
			}
		}
		return nil
	}
	cm := ciliumConfig("kube-system", "true")
	p := &ProvidedProvider{edge: GatewayExposureHostNetwork, client: fake.NewSimpleClientset(ciliumDaemonSet("kube-system"), cm)}
	if c := edgeCheck(p.cniChecks(context.Background(), p.client)); c == nil || c.Status != CheckFail {
		t.Errorf("their Cilium without host-network Gateways: %+v, want a failing edge check", c)
	}
	hostNet := func() *corev1.ConfigMap {
		cm := ciliumConfig("kube-system", "true")
		cm.Data["gateway-api-hostnetwork-enabled"] = "true"
		return cm
	}
	// The setting is on: what decides is whether Envoy may bind :80/:443.
	for _, tc := range []struct {
		name    string
		objects []runtimeObject
		fail    string // "" = must not fail; else a phrase the detail names
	}{
		{"cilium-envoy granted and kept", []runtimeObject{ciliumDaemonSet("kube-system"), hostNet(), envoyDaemonSet("kube-system", true, true)}, ""},
		{"cilium-envoy not granted NET_BIND_SERVICE", []runtimeObject{ciliumDaemonSet("kube-system"), hostNet(), envoyDaemonSet("kube-system", false, true)}, "not granted NET_BIND_SERVICE"},
		{"the starter drops it", []runtimeObject{ciliumDaemonSet("kube-system"), hostNet(), envoyDaemonSet("kube-system", true, false)}, "keep-cap-net-bind-service"},
		{"embedded Envoy, agent granted", []runtimeObject{agentDaemonSet("kube-system", true), hostNet()}, ""},
		{"embedded Envoy, agent not granted", []runtimeObject{agentDaemonSet("kube-system", false), hostNet()}, "embedded in cilium-agent"},
	} {
		p = &ProvidedProvider{edge: GatewayExposureHostNetwork, client: fake.NewSimpleClientset(tc.objects...)}
		c := edgeCheck(p.cniChecks(context.Background(), p.client))
		switch {
		case tc.fail == "" && c != nil && c.Status == CheckFail:
			t.Errorf("%s: %+v, want no failing edge check", tc.name, c)
		case tc.fail != "" && (c == nil || c.Status != CheckFail || !strings.Contains(c.Detail, tc.fail)):
			t.Errorf("%s: %+v, want a failing edge check naming %q", tc.name, c, tc.fail)
		case tc.fail != "" && !strings.Contains(c.Fix, "keepCapNetBindService=true") || tc.fail != "" && !strings.Contains(c.Fix, "NET_BIND_SERVICE}"):
			t.Errorf("%s: the fix must carry the capability pair: %s", tc.name, c.Fix)
		}
	}
	p = &ProvidedProvider{edge: GatewayExposureHostNetwork, client: fake.NewSimpleClientset()}
	if c := edgeCheck(p.cniChecks(context.Background(), p.client)); c == nil || c.Status != CheckPass {
		t.Errorf("a bare cluster gets the platform's own Cilium on the host network: %+v", c)
	}
	p = &ProvidedProvider{client: fake.NewSimpleClientset(ciliumDaemonSet("kube-system"), ciliumConfig("kube-system", "true"))}
	if c := edgeCheck(p.cniChecks(context.Background(), p.client)); c != nil {
		t.Errorf("the default (loadBalancer) edge needs no host-network check: %+v", c)
	}
}

// `edge:` and `edgeAddresses:` written at the provider level reach the provider
// through the real config path. A key with no struct field is dropped by
// mapstructure without a word — `clusterMode` was once read as the default
// that way — so the route from the file is what is pinned here.
func TestProvidedEdgeSurvivesTheConfigFile(t *testing.T) {
	block := config.ConfigProviderConfig{Type: "custom", ClusterMode: ClusterModeProvided,
		Edge: "hostNetwork", EdgeAddresses: []string{"198.51.100.4"}}
	m := block.ToProviderMap()
	m["kubeconfig"] = writeKubeconfig(t)
	p, err := NewProvidedProvider("custom", "", m)
	if err != nil {
		t.Fatal(err)
	}
	if p.GatewayExposure() != GatewayExposureHostNetwork {
		t.Errorf("edge from the provider block: %q", p.GatewayExposure())
	}
	if got, _ := p.GatewayAddresses(context.Background(), ""); strings.Join(got, ",") != "198.51.100.4" {
		t.Errorf("edgeAddresses from the provider block: %v", got)
	}
}

func envoyDaemonSet(namespace string, granted, kept bool) *appsv1.DaemonSet {
	c := corev1.Container{Name: "cilium-envoy", Command: []string{"/usr/bin/cilium-envoy-starter"}, Args: []string{"--", "-c /var/run/cilium/envoy/bootstrap-config.json"}}
	caps := []corev1.Capability{"NET_ADMIN", "SYS_ADMIN"}
	if granted {
		caps = append(caps, "NET_BIND_SERVICE")
	}
	c.SecurityContext = &corev1.SecurityContext{Capabilities: &corev1.Capabilities{Add: caps}}
	if kept {
		c.Command = append(c.Command, "--keep-cap-net-bind-service")
	}
	return &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "cilium-envoy", Namespace: namespace},
		Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{c}}}}}
}

func agentDaemonSet(namespace string, granted bool) *appsv1.DaemonSet {
	ds := ciliumDaemonSet(namespace)
	c := corev1.Container{Name: "cilium-agent", SecurityContext: &corev1.SecurityContext{Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"NET_ADMIN"}}}}
	if granted {
		c.SecurityContext.Capabilities.Add = append(c.SecurityContext.Capabilities.Add, "NET_BIND_SERVICE")
	}
	ds.Spec.Template.Spec.Containers = []corev1.Container{c}
	return ds
}
