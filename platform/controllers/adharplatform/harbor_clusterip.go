package adharplatform

import (
	"context"
	"encoding/binary"
	"net/netip"
	"path/filepath"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// harborCorePinnedClusterIP is the harbor-core ClusterIP the stack ships
// (application/harbor: generate-manifests.sh pins it onto the Service and the
// internal-TLS Job puts it in the core certificate's SANs), and the one Kind's
// containerd certs.d names (kind.HarborCorePinnedClusterIP). Nodes dial Harbor
// at that address because they have no cluster DNS.
const harborCorePinnedClusterIP = "10.96.222.222"

// harborPackageDir is where the only files naming the pinned address live.
const harborPackageDir = "application/harbor/"

var serviceCIDRGVK = schema.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "ServiceCIDR"}

// The pinned address is inside Kind's and kubeadm's Service range
// (10.96.0.0/16, /12) and nowhere else. A managed cluster picks its own range
// — GKE allocated 34.118.224.0/20 on the first run — and the apiserver refused
// the Service outright: `failed to allocate IP 10.96.222.222: the provided
// network does not match the current range`. With no harbor-core Service,
// Harbor's nginx and jobservice crash-looped on `host not found`, and the
// registry every build pushes to never came up.
//
// Where the cluster's Service range does not hold the pinned address, the stack
// is staged with an address in the range instead: the .222 of its static band
// (the low addresses KEP-3070 keeps for Services that ask for a fixed IP, so a
// dynamically allocated Service cannot take it first). The Service, the
// certificate SAN and the node trust DaemonSet (which reads the Service) then
// agree on it. Guard: TestHarborCoreGetsAClusterIPInTheClustersServiceRange.
func harborCoreClusterIPFor(cidrs []string) string {
	pinned := netip.MustParseAddr(harborCorePinnedClusterIP)
	var v4 netip.Prefix
	for _, c := range cidrs {
		p, err := netip.ParsePrefix(strings.TrimSpace(c))
		if err != nil {
			continue
		}
		if p.Contains(pinned) {
			return ""
		}
		if p.Addr().Is4() && !v4.IsValid() {
			v4 = p.Masked()
		}
	}
	if !v4.IsValid() || v4.Bits() > 28 {
		return ""
	}
	size := uint32(1) << (32 - v4.Bits())
	// KEP-3070's static band is min(max(16, size/16), 256) addresses; .222
	// is inside it from a /20 up, and a smaller range takes its last-but-one.
	band := size / 16
	if band < 16 {
		band = 16
	}
	offset := uint32(222)
	if offset > band-2 {
		offset = band - 2
	}
	base := v4.Addr().As4()
	var ip [4]byte
	binary.BigEndian.PutUint32(ip[:], binary.BigEndian.Uint32(base[:])+offset)
	return netip.AddrFrom4(ip).String()
}

// harborCoreClusterIP reads the cluster's Service ranges (the ServiceCIDR
// `kubernetes`, Kubernetes 1.33+) and returns the address harbor-core needs
// there, or "" to keep the pinned one (it fits, or the range cannot be read).
func (r *AdharPlatformReconciler) harborCoreClusterIP(ctx context.Context) string {
	if r.Client == nil {
		return ""
	}
	sc := &unstructured.Unstructured{}
	sc.SetGroupVersionKind(serviceCIDRGVK)
	if err := r.Get(ctx, client.ObjectKey{Name: "kubernetes"}, sc); err != nil {
		return ""
	}
	cidrs, _, _ := unstructured.NestedStringSlice(sc.Object, "spec", "cidrs")
	return harborCoreClusterIPFor(cidrs)
}

// withHarborCoreClusterIP moves the pinned address to ip in a Harbor package
// file; any other file, or an empty ip, is returned unchanged.
func withHarborCoreClusterIP(rel, content, ip string) string {
	if ip == "" || !strings.HasPrefix(filepath.ToSlash(rel), harborPackageDir) {
		return content
	}
	return strings.ReplaceAll(content, harborCorePinnedClusterIP, ip)
}
