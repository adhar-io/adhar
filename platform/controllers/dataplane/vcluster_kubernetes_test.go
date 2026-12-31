package dataplane

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Every vcluster the platform installs runs ONE Kubernetes, pinned in three
// places: the DataPlane controller (mode=vcluster), the Cluster composition
// (provider VCLUSTER) and the stack's core/vcluster package. All three used
// the chart's default, v1.36.8, against a v1.38 platform until 2026-12-31.
// The pin may be at most one minor behind the platform (loft publishes the
// image after a Kubernetes release) and never ahead.
func TestVclusterKubernetesIsPinnedEverywhere(t *testing.T) {
	minor := func(v string) int {
		parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
		n, err := strconv.Atoi(parts[1])
		if len(parts) < 3 || err != nil {
			t.Fatalf("%q is not a version", v)
		}
		return n
	}
	if p, v := minor(globals.DefaultKubernetesVersion), minor(vclusterKubernetesImageTag); v > p || v < p-1 {
		t.Errorf("vclusters run Kubernetes %s against the platform's %s; same minor or one behind", vclusterKubernetesImageTag, globals.DefaultKubernetesVersion)
	}

	app := (&DataPlaneReconciler{}).vclusterFor(&v1alpha1.DataPlane{ObjectMeta: metav1.ObjectMeta{Name: "p"}})
	tag, _, _ := unstructured.NestedString(app.Object, "spec", "source", "helm", "valuesObject", "controlPlane", "distro", "k8s", "image", "tag")
	if tag == "" {
		// The values may be carried as a YAML string instead of an object.
		vals, _, _ := unstructured.NestedString(app.Object, "spec", "source", "helm", "values")
		if strings.Contains(vals, "tag: "+vclusterKubernetesImageTag) {
			tag = vclusterKubernetesImageTag
		}
	}
	if tag != vclusterKubernetesImageTag {
		t.Errorf("a mode=vcluster plane installs Kubernetes %q; want %s", tag, vclusterKubernetesImageTag)
	}

	root := filepath.Join("..", "..", "..")
	for _, f := range []struct{ path, want string }{
		{"platform/stack/packages/core/vcluster/values.yaml", `tag: "` + vclusterKubernetesImageTag + `"`},
		{"platform/stack/packages/core/vcluster/manifests/install.yaml", "ghcr.io/loft-sh/kubernetes:" + vclusterKubernetesImageTag + `"`},
		{"platform/controlplane/configuration/compositions/cluster/vcluster.yaml", `dig "version" "` + vclusterKubernetesImageTag + `" $params | default "` + vclusterKubernetesImageTag + `"`},
	} {
		b, err := os.ReadFile(filepath.Join(root, f.path))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), f.want) {
			t.Errorf("%s does not pin vcluster Kubernetes to %s (want %q)", f.path, vclusterKubernetesImageTag, f.want)
		}
	}
}
