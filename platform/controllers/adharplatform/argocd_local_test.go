package adharplatform

import (
	"os"
	"strings"
	"testing"

	"adhar-io/adhar/api/v1alpha1"
)

// A local (Kind) platform runs Argo CD with the local concurrency, from either
// rendering of the install; every other provider keeps the generated values.
func TestLocalArgoCDRunsWithLocalConcurrency(t *testing.T) {
	for _, f := range []string{"resources/argocd/install.yaml", "resources/argocd/install-ha.yaml"} {
		raw, err := argoCDFS.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		local, err := withLocalArgoCDParams(raw)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, p := range localArgoCDParams {
			if !strings.Contains(string(local), "\n  "+p.key+": "+p.local+"\n") {
				t.Errorf("%s: local %s is not %s", f, p.key, p.local)
			}
			if p.local == p.generated {
				t.Errorf("%s: local value equals the generated one; the entry does nothing", p.key)
			}
		}
		if len(local) != len(raw)-sizeDelta() {
			t.Errorf("%s: the rewrite changed more than the %d parameters", f, len(localArgoCDParams))
		}
	}
	// A regenerated chart whose value moved stops the local install loudly.
	if _, err := withLocalArgoCDParams([]byte("data:\n  controller.status.processors: \"20\"\n")); err == nil {
		t.Error("withLocalArgoCDParams accepted a manifest without the generated values")
	}
	for p, want := range map[v1alpha1.EnvironmentProvider]bool{"": true, v1alpha1.ProviderKind: true, v1alpha1.ProviderAWS: false, v1alpha1.ProviderAzure: false, v1alpha1.ProviderGKE: false, v1alpha1.ProviderDO: false, v1alpha1.ProviderCivo: false, v1alpha1.ProviderCustom: false} {
		if got := isLocalPlatform(&v1alpha1.AdharPlatform{Spec: v1alpha1.AdharPlatformSpec{Provider: p}}); got != want {
			t.Errorf("isLocalPlatform(%q) = %v, want %v", p, got, want)
		}
	}
	// ReconcileArgo must actually apply it, after rendering and only locally.
	src, err := os.ReadFile("argocd.go")
	if err != nil {
		t.Fatal(err)
	}
	code := string(src)
	render := strings.Index(code, "r.renderEmbedded(manifestBytes)")
	rewrite := strings.Index(code, "if isLocalPlatform(resource) {\n\t\tif manifestBytes, err = withLocalArgoCDParams(manifestBytes); err != nil {")
	apply := strings.Index(code, `r.applyManifest(ctx, manifestBytes, resource, "ArgoCD install")`)
	if render < 0 || rewrite < 0 || apply < 0 || !(render < rewrite && rewrite < apply) {
		t.Error("ReconcileArgo no longer rewrites the rendered install with withLocalArgoCDParams before applying it on a local platform")
	}
}

func sizeDelta() int {
	d := 0
	for _, p := range localArgoCDParams {
		d += len(p.generated) - len(p.local)
	}
	return d
}
