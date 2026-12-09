package adharplatform

import "bytes"

// EKS created without its self-managed add-ons (no aws-node, no kube-proxy:
// Cilium is the CNI and replaces kube-proxy) has the same gap AKS has — nodes
// carry no spec.podCIDR — and one AKS does not: the EKS control plane reaches
// a pod by ROUTING to its IP from the cluster's VPC. Admission webhooks
// (cert-manager, Kyverno, CNPG, ESO, Crossplane…) and `kubectl exec`/logs all
// depend on that, so the overlay AKS uses would leave every webhook timing out.
//
// Cilium's documented EKS mode is ENI IPAM: the operator (the AWS build,
// cilium-operator-aws) attaches ENIs to each node and hands pods secondary VPC
// addresses, and the datapath routes natively. Masquerading stays ON: the
// workers sit in a PUBLIC subnet, where the internet gateway translates only a
// node's primary address, so pod traffic leaving the VPC must be SNAT'd to it
// (with masquerading on, Cilium sends only in-VPC traffic out the pod's own
// ENI). The operator runs on the host network and calls EC2 as the node role,
// which carries AmazonEKS_CNI_Policy and AmazonEKSWorkerNodePolicy.
//
// The values are what the 1.20.5 chart renders for eni.enabled=true,
// ipam.mode=eni, routingMode=native, egressMasqueradeInterfaces=ens+ (AL2023
// names its interfaces ens5, ens6, …), except enable-ipv4-masquerade, which
// the chart turns off and this keeps on for the reason above.
var ciliumENIRewrites = []struct{ old, new string }{
	{"\n  routing-mode: \"tunnel\"\n", "\n  routing-mode: \"native\"\n"},
	{"\n  ipam: \"kubernetes\"\n", "\n  ipam: \"eni\"\n" +
		"  enable-endpoint-routes: \"true\"\n" +
		"  auto-create-cilium-node-resource: \"true\"\n" +
		"  egress-masquerade-interfaces: \"ens+\"\n"},
	{`image: "quay.io/cilium/operator-generic:`, `image: "quay.io/cilium/operator-aws:`},
	{"\n        - cilium-operator-generic\n", "\n        - cilium-operator-aws\n"},
}

// withCiliumENIIPAM switches the manifest to ENI IPAM with native routing and
// the AWS operator. False, unchanged, unless every anchor occurs exactly once
// and nothing ENI-shaped is already there: a regenerated chart must be looked
// at, not half-patched.
func withCiliumENIIPAM(manifest []byte) ([]byte, bool) {
	if bytes.Contains(manifest, []byte("enable-endpoint-routes:")) || bytes.Contains(manifest, []byte("egress-masquerade-interfaces:")) {
		return manifest, false
	}
	out := manifest
	for _, rw := range ciliumENIRewrites {
		if bytes.Count(out, []byte(rw.old)) != 1 {
			return manifest, false
		}
		out = bytes.Replace(out, []byte(rw.old), []byte(rw.new), 1)
	}
	return out, true
}
