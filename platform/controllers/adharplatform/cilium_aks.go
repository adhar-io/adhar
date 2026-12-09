package adharplatform

import (
	"bytes"
	"context"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
	provider "adhar-io/adhar/platform/providers"
)

// AKS built with `networkPlugin: none` (bring-your-own CNI, which is how the
// platform asks for it so that Cilium is the data path) gives its nodes NO
// spec.podCIDR: the managed kube-controller-manager allocates node ranges only
// for kubenet. The generated manifest uses `ipam: kubernetes`, which reads
// exactly that field, so on the first AKS run every agent waited for a PodCIDR
// that never came and all five nodes stayed NotReady (2026-12-09).
//
// Cilium's own AKS BYOCNI install uses cluster-pool IPAM in tunnel mode, and
// that is what this applies: the operator carves a /24 per node out of
// aksPodCIDR, and the manifest already runs VXLAN. The overlay is fine on AKS
// because its control plane reaches pods (webhooks, `kubectl exec`) through its
// own konnectivity tunnel, not by routing to pod IPs. aksPodCIDR stays clear of
// the AKS-managed VNet (10.224.0.0/12) and the default service range
// (10.0.0.0/16).
const (
	aksPodCIDR         = "10.244.0.0/16"
	aksPodCIDRMaskSize = "24"
)

var ciliumKubernetesIPAM = []byte("\n  ipam: \"kubernetes\"\n")

// ciliumIPAMFor is the IPAM mode a cluster needs when it is not the
// manifest's `kubernetes`, or "" when it is.
func ciliumIPAMFor(providerName, clusterMode string) string {
	mode, err := provider.NormalizeClusterMode(clusterMode)
	if err != nil || mode != provider.ClusterModeManaged {
		return ""
	}
	switch provider.CanonicalProviderName(providerName) {
	case string(v1alpha1.ProviderAzure):
		return "cluster-pool"
	case string(v1alpha1.ProviderAWS):
		return "eni"
	}
	return ""
}

// withCiliumClusterPoolIPAM switches the manifest to cluster-pool IPAM over
// cidr. False, unchanged, when the anchor is gone or the manifest already sets
// a pool: a regenerated chart must be looked at, not half-patched.
func withCiliumClusterPoolIPAM(manifest []byte, cidr, maskSize string) ([]byte, bool) {
	if bytes.Count(manifest, ciliumKubernetesIPAM) != 1 || bytes.Contains(manifest, []byte("cluster-pool-ipv4-cidr:")) {
		return manifest, false
	}
	return bytes.Replace(manifest, ciliumKubernetesIPAM, []byte("\n  ipam: \"cluster-pool\"\n"+
		"  cluster-pool-ipv4-cidr: \""+cidr+"\"\n"+
		"  cluster-pool-ipv4-mask-size: \""+maskSize+"\"\n"), 1), true
}

// clusterCiliumIPAM reads provider and mode from the cluster-spec ConfigMap
// the CLI records at bootstrap, falling back to the AdharPlatform's provider.
func (r *AdharPlatformReconciler) clusterCiliumIPAM(ctx context.Context, resource *v1alpha1.AdharPlatform) string {
	providerName := string(resource.Spec.Provider)
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Name: globals.ClusterSpecConfigMapName, Namespace: globals.AdharSystemNamespace}, cm); err != nil {
		return ""
	}
	if p := cm.Data["provider"]; p != "" {
		providerName = p
	}
	return ciliumIPAMFor(providerName, cm.Data[globals.ClusterSpecClusterModeKey])
}
