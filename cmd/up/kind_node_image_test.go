package up

import (
	"context"
	"errors"
	"testing"

	"adhar-io/adhar/globals"
)

// The platform default is a Kubernetes minor Kind may have no node image for
// yet (v1.38.0 on 2026-12-17). `adhar up` must refuse that BEFORE it sets up
// certificate trust, registry caches and the checklist — but only when it is
// about to create the cluster: a running cluster is not refused for the image
// it would have been created from.
func TestLocalKindVersionChecksTheNodeImageOnlyWhenCreating(t *testing.T) {
	prevV, prevR, prevE, prevX, prevExp := kubeVersion, recreateCluster, ensureKindNodeImage, kindClusterExists, kubeVersionExplicit
	t.Cleanup(func() {
		kubeVersion, recreateCluster, ensureKindNodeImage, kindClusterExists, kubeVersionExplicit = prevV, prevR, prevE, prevX, prevExp
	})
	kubeVersionExplicit = true

	unpublished := errors.New("kindest/node:v1.38.0 is not published")
	var checked []string
	ensureKindNodeImage = func(_ context.Context, v string) (string, error) {
		checked = append(checked, v)
		return "", unpublished
	}
	kubeVersion = globals.DefaultKubernetesVersion

	for _, tc := range []struct {
		name             string
		exists, recreate bool
		wantChecked      bool
	}{
		{"no cluster yet", false, false, true},
		{"--recreate", true, true, true},
		{"existing cluster", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checked = nil
			recreateCluster = tc.recreate
			kindClusterExists = func(string) (bool, error) { return tc.exists, nil }
			v, err := localKindVersion(t.Context(), globals.DefaultClusterName)
			if tc.wantChecked {
				if !errors.Is(err, unpublished) || len(checked) != 1 || checked[0] != globals.DefaultKubernetesVersion {
					t.Fatalf("got %q, %v (checked %v); want the node-image refusal", v, err, checked)
				}
				return
			}
			if err != nil || v != globals.DefaultKubernetesVersion || len(checked) != 0 {
				t.Fatalf("existing cluster: got %q, %v (checked %v); want the version, unchecked", v, err, checked)
			}
		})
	}
}

// The DEFAULT is strict like any other version: a node image that cannot be
// had (not published, and the build failed) is a refusal, never the newest
// image Kind has published. From 2026-12-17 to 2026-12-31 the default ran
// v1.37.0 on Kind while every cloud ran v1.38.
func TestTheDefaultKindVersionIsNeverSwappedForAnother(t *testing.T) {
	prevV, prevR, prevE, prevX, prevExp := kubeVersion, recreateCluster, ensureKindNodeImage, kindClusterExists, kubeVersionExplicit
	t.Cleanup(func() {
		kubeVersion, recreateCluster, ensureKindNodeImage, kindClusterExists, kubeVersionExplicit = prevV, prevR, prevE, prevX, prevExp
	})
	kubeVersion, kubeVersionExplicit, recreateCluster = "", false, true
	kindClusterExists = func(string) (bool, error) { return true, nil }

	refused := errors.New("no node image for " + globals.DefaultKubernetesVersion)
	var asked []string
	ensureKindNodeImage = func(_ context.Context, v string) (string, error) {
		asked = append(asked, v)
		return "", refused
	}
	if v, err := localKindVersion(t.Context(), globals.DefaultClusterName); !errors.Is(err, refused) || v != "" {
		t.Fatalf("default with no node image: got %q, %v; want the refusal", v, err)
	}
	if len(asked) != 1 || asked[0] != globals.DefaultKubernetesVersion {
		t.Errorf("asked for %v; want exactly the default %s", asked, globals.DefaultKubernetesVersion)
	}

	ensureKindNodeImage = func(_ context.Context, v string) (string, error) { return v, nil }
	if v, err := localKindVersion(t.Context(), globals.DefaultClusterName); err != nil || v != globals.DefaultKubernetesVersion {
		t.Fatalf("default with a node image: got %q, %v; want %s", v, err, globals.DefaultKubernetesVersion)
	}
	if globals.DefaultKubernetesVersion != "v1.38.0" {
		t.Errorf("the platform default is %s; it is v1.38.0", globals.DefaultKubernetesVersion)
	}
}
