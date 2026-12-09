package adharplatform

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// A managed cluster's Service range does not hold 10.96.222.222 (GKE gave
// 34.118.224.0/20), and the apiserver refuses a Service pinned outside it:
// harbor-core never existed and Harbor crash-looped. Where the range holds
// the pinned address nothing changes; elsewhere Harbor is staged with an
// address in the cluster's own range, in its static band.
func TestHarborCoreGetsAClusterIPInTheClustersServiceRange(t *testing.T) {
	for _, tc := range []struct {
		cidrs []string
		want  string
	}{
		{[]string{"10.96.0.0/12"}, ""},                  // kubeadm
		{[]string{"10.96.0.0/16"}, ""},                  // Kind
		{[]string{"34.118.224.0/20"}, "34.118.224.222"}, // GKE
		{[]string{"10.100.0.0/16"}, "10.100.0.222"},     // EKS
		{[]string{"10.0.0.0/16"}, "10.0.0.222"},         // AKS
		{[]string{"fd00::/108", "172.20.0.0/16"}, "172.20.0.222"},
		{[]string{"192.168.10.0/24"}, "192.168.10.14"}, // static band of a /24 is 16 addresses
		{[]string{"fd00::/108"}, ""},
		{nil, ""},
	} {
		if got := harborCoreClusterIPFor(tc.cidrs); got != tc.want {
			t.Errorf("harborCoreClusterIPFor(%v) = %q, want %q", tc.cidrs, got, tc.want)
		}
	}

	// Read from the cluster's ServiceCIDR.
	sc := &unstructured.Unstructured{}
	sc.SetGroupVersionKind(serviceCIDRGVK)
	sc.SetName("kubernetes")
	_ = unstructured.SetNestedStringSlice(sc.Object, []string{"34.118.224.0/20"}, "spec", "cidrs")
	r := &AdharPlatformReconciler{Client: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(sc).Build()}
	if got := r.harborCoreClusterIP(context.Background()); got != "34.118.224.222" {
		t.Errorf("harborCoreClusterIP on a GKE range = %q, want 34.118.224.222", got)
	}
	if got := (&AdharPlatformReconciler{Client: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()}).harborCoreClusterIP(context.Background()); got != "" {
		t.Errorf("an unreadable range must keep the pinned address, got %q", got)
	}
	if serviceCIDRGVK.String() != "networking.k8s.io/v1, Kind=ServiceCIDR" {
		t.Errorf("the Service range is read as %s, not the real ServiceCIDR", serviceCIDRGVK)
	}

	// Staging moves every mention inside the Harbor package and nothing else.
	src := t.TempDir()
	harbor := filepath.Join(src, filepath.FromSlash(harborPackageDir))
	if err := os.CopyFS(harbor, os.DirFS(filepath.Join("..", "..", "stack", "packages", filepath.FromSlash(harborPackageDir)))); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(src, "core", "x", "note.yaml")
	_ = os.MkdirAll(filepath.Dir(other), 0o755)
	_ = os.WriteFile(other, []byte("ip: "+harborCorePinnedClusterIP+"\n"), 0o644)
	out, cleanup, err := stageStackWith(src, stackTemplateData{harborCoreClusterIP: "34.118.224.222"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	install, _ := os.ReadFile(filepath.Join(out, "application", "harbor", "manifests", "install.yaml"))
	if !strings.Contains(string(install), "clusterIP: 34.118.224.222") {
		t.Error("the staged harbor-core Service is not pinned to the cluster's address")
	}
	certs, _ := os.ReadFile(filepath.Join(out, "application", "harbor", "manifests", "10-internal-tls-certs.yaml"))
	if !strings.Contains(string(certs), `value: "34.118.224.222"`) {
		t.Error("the core certificate's IP SAN does not follow the Service address")
	}
	_ = filepath.Walk(filepath.Join(out, "application", "harbor"), func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			if b, _ := os.ReadFile(p); strings.Contains(string(b), harborCorePinnedClusterIP) {
				t.Errorf("%s still names %s", p, harborCorePinnedClusterIP)
			}
		}
		return nil
	})
	if b, _ := os.ReadFile(filepath.Join(out, "core", "x", "note.yaml")); !strings.Contains(string(b), harborCorePinnedClusterIP) {
		t.Error("a file outside the Harbor package was rewritten")
	}

	// The pinned constant is the one Kind's containerd and the generator use,
	// and the reconciler's staging asks the cluster for it.
	for f, want := range map[string]string{
		filepath.Join("..", "..", "providers", "kind", "config.go"):                                      `HarborCorePinnedClusterIP = "` + harborCorePinnedClusterIP + `"`,
		filepath.Join("..", "..", "stack", "packages", "application", "harbor", "generate-manifests.sh"): `HARBOR_CORE_CLUSTERIP="` + harborCorePinnedClusterIP + `"`,
		"controller.go": "harborCoreClusterIP:    r.harborCoreClusterIP(ctx),",
	} {
		if b, _ := os.ReadFile(f); !strings.Contains(string(b), want) {
			t.Errorf("%s no longer carries %s", f, want)
		}
	}
}
